// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

type publishRequest struct {
	Source        string            `json:"source"`
	Kind          string            `json:"kind"`
	DedupKey      string            `json:"dedup_key"`
	Recipients    []string          `json:"recipients"`
	Params        map[string]string `json:"params"`
	FallbackTitle string            `json:"fallback_title"`
	Link          string            `json:"link"`
	Actions       []entity.Action   `json:"actions"`
	TodoReminder  bool              `json:"todo_reminder"`
	Channels      []entity.Channel  `json:"channels"`
}

type publishResponse struct {
	Created    int `json:"created"`
	Duplicates int `json:"duplicates"`
}

// closeRequest leaves Recipients nil when the field is absent or null, which
// closes the key for everyone; an empty list is rejected.
type closeRequest struct {
	Source     string   `json:"source"`
	DedupKey   string   `json:"dedup_key"`
	Recipients []string `json:"recipients"`
}

type internalHandlers struct {
	publishing driver.Publishing
	metrics    *metrics.Registry
}

// result classifies an error for the request counters, and counts a
// validation failure by its field and reason.
func (h internalHandlers) result(source string, err error) string {
	var verr *entity.ValidationError
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, &verr):
		h.metrics.Add(metrics.ValidationErrors, 1, source, verr.Field, verr.Reason)
		return "invalid"
	default:
		return "error"
	}
}

func (h internalHandlers) publish(c *gin.Context) {
	var body publishRequest
	if err := decodeJSON(c, &body); err != nil {
		h.metrics.Add(metrics.PublishRequests, 1, metrics.OtherSource, h.result(metrics.OtherSource, err))
		fail(c, err)
		return
	}
	source := h.metrics.Source(body.Source)
	result, err := h.publishing.Publish(c.Request.Context(), entity.Publication{
		Source:        body.Source,
		Kind:          body.Kind,
		DedupKey:      body.DedupKey,
		Recipients:    body.Recipients,
		Params:        body.Params,
		FallbackTitle: body.FallbackTitle,
		Link:          body.Link,
		Actions:       body.Actions,
		TodoReminder:  body.TodoReminder,
		Channels:      body.Channels,
	})
	h.metrics.Add(metrics.PublishRequests, 1, source, h.result(source, err))
	if err != nil {
		fail(c, err)
		return
	}
	h.metrics.Add(metrics.PublishedRows, float64(result.Created), source, "created")
	h.metrics.Add(metrics.PublishedRows, float64(result.Duplicates), source, "duplicate")
	c.JSON(http.StatusOK, publishResponse{Created: result.Created, Duplicates: result.Duplicates})
}

func (h internalHandlers) close(c *gin.Context) {
	var body closeRequest
	if err := decodeJSON(c, &body); err != nil {
		h.metrics.Add(metrics.CloseRequests, 1, metrics.OtherSource, h.result(metrics.OtherSource, err))
		fail(c, err)
		return
	}
	source := h.metrics.Source(body.Source)
	changed, err := h.publishing.Close(c.Request.Context(), entity.Closing{
		Source:     body.Source,
		DedupKey:   body.DedupKey,
		Recipients: body.Recipients,
	})
	h.metrics.Add(metrics.CloseRequests, 1, source, h.result(source, err))
	if err != nil {
		fail(c, err)
		return
	}
	h.metrics.Add(metrics.ClosedRows, float64(changed), source)
	c.JSON(http.StatusOK, updatedResponse{Updated: changed})
}
