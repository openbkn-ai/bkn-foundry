// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package api

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

// notificationView is one notification as the recipient sees it: without the
// recipient, the dedup key and the merge fields, with the id as a string so
// that JavaScript keeps every digit. RepeatCount is how many occurrences it
// stands for; a hidden notification is never shown.
type notificationView struct {
	ID            string            `json:"id"`
	Source        string            `json:"source"`
	Kind          string            `json:"kind"`
	Params        map[string]string `json:"params"`
	FallbackTitle string            `json:"fallback_title"`
	Link          *string           `json:"link"`
	Actions       []entity.Action   `json:"actions"`
	TodoReminder  bool              `json:"todo_reminder"`
	RepeatCount   int               `json:"repeat_count"`
	CreatedAt     string            `json:"created_at"`
	SeenAt        *string           `json:"seen_at"`
	ReadAt        *string           `json:"read_at"`
	ClosedAt      *string           `json:"closed_at"`
	DeletedAt     *string           `json:"deleted_at"`
	ExpireAt      string            `json:"expire_at"`
}

type listResponse struct {
	Entries    []notificationView `json:"entries"`
	Total      int                `json:"total"`
	NextCursor *string            `json:"next_cursor"`
}

type summaryResponse struct {
	UnseenCount        int `json:"unseen_count"`
	UnreadCount        int `json:"unread_count"`
	UnreadNonTodoCount int `json:"unread_non_todo_count"`
}

type updatedResponse struct {
	Updated int64 `json:"updated"`
}

// selectionRequest is the body of the batch operations. Each operation reads
// only the fields it accepts.
type selectionRequest struct {
	IDs     []string `json:"ids"`
	All     bool     `json:"all"`
	UntilID string   `json:"until_id"`
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func optionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

func view(n entity.Notification) notificationView {
	v := notificationView{
		ID:            strconv.FormatUint(n.ID, 10),
		Source:        n.Source,
		Kind:          n.Kind,
		Params:        n.Params,
		FallbackTitle: n.FallbackTitle,
		Actions:       n.Actions,
		TodoReminder:  n.TodoReminder,
		RepeatCount:   max(n.RepeatCount, 1),
		CreatedAt:     formatTime(n.CreatedAt),
		SeenAt:        optionalTime(n.SeenAt),
		ReadAt:        optionalTime(n.ReadAt),
		ClosedAt:      optionalTime(n.ClosedAt),
		DeletedAt:     optionalTime(n.DeletedAt),
		ExpireAt:      formatTime(n.ExpireAt),
	}
	if v.Params == nil {
		v.Params = map[string]string{}
	}
	if v.Actions == nil {
		v.Actions = []entity.Action{}
	}
	if n.Link != "" {
		link := n.Link
		v.Link = &link
	}
	return v
}

// The cursor is opaque to clients: the id to continue below, encoded.
func encodeCursor(id uint64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatUint(id, 10)))
}

func decodeCursor(cursor string) (uint64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, invalidField("cursor", entity.ReasonMalformed)
	}
	id, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, invalidField("cursor", entity.ReasonMalformed)
	}
	return id, nil
}

func parseID(field, value string) (uint64, error) {
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil || id == 0 {
		return 0, invalidField(field, entity.ReasonMalformed)
	}
	return id, nil
}

func parseIDs(values []string) ([]uint64, error) {
	if len(values) > entity.MaxBatchIDs {
		return nil, invalidField("ids", entity.ReasonTooMany)
	}
	ids := make([]uint64, 0, len(values))
	for _, value := range values {
		id, err := parseID("ids", value)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// selection turns the request body into a selection; the use case checks the
// combination.
func (r selectionRequest) selection() (entity.Selection, error) {
	ids, err := parseIDs(r.IDs)
	if err != nil {
		return entity.Selection{}, err
	}
	sel := entity.Selection{IDs: ids, All: r.All}
	if r.UntilID != "" {
		if sel.UntilID, err = parseID("until_id", r.UntilID); err != nil {
			return entity.Selection{}, err
		}
	}
	return sel, nil
}

type userHandlers struct {
	inbox driver.Inbox
}

func (h userHandlers) list(c *gin.Context) {
	query := entity.ListQuery{Filter: entity.Filter(c.Query("filter")), Keyword: c.Query("q"), Source: c.Query("source")}
	if limit := c.Query("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 {
			fail(c, invalidField("limit", entity.ReasonMalformed))
			return
		}
		query.Limit = n
	}
	if cursor := c.Query("cursor"); cursor != "" {
		before, err := decodeCursor(cursor)
		if err != nil {
			fail(c, err)
			return
		}
		query.Before = before
	}
	page, err := h.inbox.List(c.Request.Context(), callerOf(c), query)
	if err != nil {
		fail(c, err)
		return
	}
	response := listResponse{Entries: make([]notificationView, 0, len(page.Entries)), Total: page.Total}
	for _, n := range page.Entries {
		response.Entries = append(response.Entries, view(n))
	}
	if page.Next != 0 {
		next := encodeCursor(page.Next)
		response.NextCursor = &next
	}
	c.JSON(http.StatusOK, response)
}

func (h userHandlers) summary(c *gin.Context) {
	summary, err := h.inbox.Summary(c.Request.Context(), callerOf(c))
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, summaryResponse{
		UnseenCount: summary.Unseen, UnreadCount: summary.Unread, UnreadNonTodoCount: summary.UnreadNonTodo,
	})
}

// batch decodes the body, runs one operation and answers with the count.
func batch(c *gin.Context, run func(selectionRequest) (int64, error)) {
	var body selectionRequest
	if err := decodeJSON(c, &body); err != nil {
		fail(c, err)
		return
	}
	updated, err := run(body)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, updatedResponse{Updated: updated})
}

func (h userHandlers) seen(c *gin.Context) {
	batch(c, func(body selectionRequest) (int64, error) {
		if body.UntilID == "" {
			return 0, invalidField("until_id", entity.ReasonRequired)
		}
		until, err := parseID("until_id", body.UntilID)
		if err != nil {
			return 0, err
		}
		return h.inbox.MarkSeen(c.Request.Context(), callerOf(c), until)
	})
}

func (h userHandlers) read(c *gin.Context) {
	batch(c, func(body selectionRequest) (int64, error) {
		sel, err := body.selection()
		if err != nil {
			return 0, err
		}
		return h.inbox.MarkRead(c.Request.Context(), callerOf(c), sel)
	})
}

func (h userHandlers) purge(c *gin.Context) {
	batch(c, func(body selectionRequest) (int64, error) {
		sel, err := body.selection()
		if err != nil {
			return 0, err
		}
		return h.inbox.Purge(c.Request.Context(), callerOf(c), sel)
	})
}

// byIDs runs an operation that takes listed ids only; "all" is rejected
// rather than ignored, so that a client never believes it changed everything.
func (h userHandlers) byIDs(op func(*gin.Context, entity.Caller, []uint64) (int64, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		batch(c, func(body selectionRequest) (int64, error) {
			if body.All {
				return 0, invalidField("all", entity.ReasonConflict)
			}
			if body.UntilID != "" {
				return 0, invalidField("until_id", entity.ReasonConflict)
			}
			ids, err := parseIDs(body.IDs)
			if err != nil {
				return 0, err
			}
			return op(c, callerOf(c), ids)
		})
	}
}

func (h userHandlers) unread(c *gin.Context, caller entity.Caller, ids []uint64) (int64, error) {
	return h.inbox.MarkUnread(c.Request.Context(), caller, ids)
}

func (h userHandlers) remove(c *gin.Context, caller entity.Caller, ids []uint64) (int64, error) {
	return h.inbox.Delete(c.Request.Context(), caller, ids)
}

func (h userHandlers) restore(c *gin.Context, caller entity.Caller, ids []uint64) (int64, error) {
	return h.inbox.Restore(c.Request.Context(), caller, ids)
}

type channelSettingView struct {
	Channel   entity.Channel     `json:"channel"`
	Mode      entity.ChannelMode `json:"mode"`
	Available bool               `json:"available"`
	Reason    *string            `json:"reason"`
}

func writeChannelSettings(c *gin.Context, settings []entity.ChannelSetting, err error) {
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]channelSettingView, 0, len(settings))
	for _, s := range settings {
		entry := channelSettingView{Channel: s.Channel, Mode: s.Mode, Available: s.Available}
		if s.Reason != "" {
			entry.Reason = &s.Reason
		}
		entries = append(entries, entry)
	}
	c.JSON(http.StatusOK, gin.H{"entries": entries})
}

func (h userHandlers) channelSettings(c *gin.Context) {
	settings, err := h.inbox.ChannelSettings(c.Request.Context(), callerOf(c))
	writeChannelSettings(c, settings, err)
}

// requestLocale is the first language of an Accept-Language header that
// messages are written in, or empty.
func requestLocale(header string) string {
	for _, item := range strings.Split(header, ",") {
		tag, _, _ := strings.Cut(item, ";")
		language, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		switch language {
		case "zh":
			return "zh-CN"
		case "en":
			return "en-US"
		}
	}
	return ""
}

func (h userHandlers) setChannelMode(c *gin.Context) {
	var body struct {
		Channel entity.Channel     `json:"channel"`
		Mode    entity.ChannelMode `json:"mode"`
	}
	if err := decodeJSON(c, &body); err != nil {
		fail(c, err)
		return
	}
	settings, err := h.inbox.SetChannelMode(c.Request.Context(), callerOf(c), body.Channel, body.Mode,
		requestLocale(c.GetHeader("Accept-Language")))
	writeChannelSettings(c, settings, err)
}
