// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package service implements the use cases: publish, close, the recipient's
// own operations, and cleanup.
package service

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

// Defaults of the retention settings.
const (
	DefaultRetention      = 90 * 24 * time.Hour
	DefaultTrashRetention = 30 * 24 * time.Hour
	DefaultCleanBatch     = 1000
	DefaultCleanPause     = 200 * time.Millisecond
)

// Service implements every use case of the port/driver package.
type Service struct {
	Store driven.Store
	// Verifier checks every user API request; CachedVerifier may answer from a
	// short-lived cache and serves only the summary. Nil uses Verifier.
	Verifier       driven.TokenVerifier
	CachedVerifier driven.TokenVerifier

	// Channels are the configured outbound channels; none means nothing leaves
	// the platform. Directory and StudioURL, the public address links start
	// with, are needed once there is one.
	Channels  []driven.Channel
	Directory driven.Directory
	StudioURL string
	// DefaultLocale is their language for a user with none stored.
	DefaultLocale string

	// Retention is how long a notification is kept after it is created;
	// TrashRetention how long after it is deleted.
	Retention      time.Duration
	TrashRetention time.Duration
	CleanBatch     int
	CleanPause     time.Duration

	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

var (
	_ driver.Publishing = (*Service)(nil)
	_ driver.Inbox      = (*Service)(nil)
	_ driver.Cleaning   = (*Service)(nil)
	_ driver.Delivering = (*Service)(nil)
)

// now is the current UTC time at the database's microsecond precision, so a
// time written and read back compares equal.
func (s *Service) now() time.Time {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	return now().UTC().Truncate(time.Microsecond)
}

func (s *Service) retention() time.Duration {
	if s.Retention > 0 {
		return s.Retention
	}
	return DefaultRetention
}

func (s *Service) trashRetention() time.Duration {
	if s.TrashRetention > 0 {
		return s.TrashRetention
	}
	return DefaultTrashRetention
}

// Publish writes one notification per recipient. A recipient that already has
// a notification under the same source and dedup key is counted as a
// duplicate. When the key has been closed, the notifications are written as
// seen, read and closed.
//
// A new notification merges with the recipient's newest one under the same
// merge key (entity.MergeKey) while that one takes repeats
// (Notification.TakesRepeat): it counts one repeat more, and the older one is
// hidden behind it. A notification written closed stays out of the count
// altogether: it is read from the start and would otherwise hide an unread
// one, and as the newest one it would keep the next occurrence from merging
// with that unread one.
func (s *Service) Publish(ctx context.Context, publication entity.Publication) (entity.PublishResult, error) {
	if err := publication.Validate(); err != nil {
		return entity.PublishResult{}, err
	}
	recipients := entity.UniqueRecipients(publication.Recipients)
	now := s.now()
	expireAt := now.Add(s.retention())
	mergeKey := entity.MergeKey(publication)
	var result entity.PublishResult
	lock := driven.KeyLock{Source: publication.Source, DedupKey: publication.DedupKey, ExpireAt: expireAt}
	// Everything is computed inside fn: on a retry it runs again from the
	// start, on what the retried transaction sees.
	err := s.Store.WithKey(ctx, lock, func(tx driven.KeyTx) error {
		existing, err := tx.Existing(ctx, recipients)
		if err != nil {
			return err
		}
		fresh := make([]string, 0, len(recipients))
		for _, recipient := range recipients {
			if !existing[recipient] {
				fresh = append(fresh, recipient)
			}
		}
		// One order for every lock a publish takes per recipient, so two
		// publishes of one merge key cannot wait for each other in a cycle.
		slices.Sort(fresh)
		closed := tx.ClosedAt() != nil
		rowMergeKey := mergeKey
		if closed {
			rowMergeKey = ""
		}
		var latest map[string]entity.Notification
		if rowMergeKey != "" && len(fresh) > 0 {
			if latest, err = tx.LockLatest(ctx, rowMergeKey, fresh, expireAt); err != nil {
				return err
			}
		}
		notifications := make([]entity.Notification, 0, len(fresh))
		previous := make(map[string]uint64, len(latest))
		for _, recipient := range fresh {
			notification := entity.Notification{
				RecipientID:   recipient,
				Source:        publication.Source,
				Kind:          publication.Kind,
				DedupKey:      publication.DedupKey,
				Params:        publication.Params,
				FallbackTitle: publication.FallbackTitle,
				Link:          publication.Link,
				Actions:       publication.Actions,
				TodoReminder:  publication.TodoReminder,
				MergeKey:      rowMergeKey,
				RepeatCount:   1,
				CreatedAt:     now,
				ExpireAt:      expireAt,
			}
			if closed {
				notification.SeenAt, notification.ReadAt, notification.ClosedAt = &now, &now, &now
			} else if last, ok := latest[recipient]; ok && last.TakesRepeat() {
				notification.RepeatCount = last.RepeatCount + 1
				previous[recipient] = last.ID
			}
			notifications = append(notifications, notification)
		}
		ids, err := tx.Insert(ctx, notifications)
		if err != nil {
			return err
		}
		replaced := make(map[uint64]uint64, len(previous))
		for recipient, old := range previous {
			if id, ok := ids[recipient]; ok {
				replaced[old] = id
			}
		}
		if err := tx.Supersede(ctx, replaced); err != nil {
			return err
		}
		// A closed notification is read already, and a repeat that merged is
		// not sent again.
		if !closed {
			unmerged := maps.Clone(ids)
			for recipient := range previous {
				delete(unmerged, recipient)
			}
			if err := s.enqueue(ctx, tx, publication, unmerged, now, expireAt); err != nil {
				return err
			}
		}
		result = entity.PublishResult{Created: len(ids), Duplicates: len(publication.Recipients) - len(ids)}
		return nil
	})
	if err != nil {
		return entity.PublishResult{}, err
	}
	return result, nil
}

// Close ends a reminder. Without recipients it records the key's close time,
// so later publications of the key are written closed, and closes every
// recipient's notification; with recipients it closes only theirs.
func (s *Service) Close(ctx context.Context, closing entity.Closing) (int64, error) {
	if err := closing.Validate(); err != nil {
		return 0, err
	}
	now := s.now()
	lock := driven.KeyLock{Source: closing.Source, DedupKey: closing.DedupKey, ExpireAt: now.Add(s.retention())}
	var recipients []string
	if closing.Recipients == nil {
		lock.CloseAt = &now
	} else {
		recipients = entity.UniqueRecipients(closing.Recipients)
	}
	var changed int64
	err := s.Store.WithKey(ctx, lock, func(tx driven.KeyTx) error {
		var err error
		changed, err = tx.Close(ctx, recipients, now)
		return err
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

// Identify resolves the caller of a user API request.
func (s *Service) Identify(ctx context.Context, token string, cached bool) (entity.Caller, error) {
	if token == "" {
		return entity.Caller{}, entity.ErrUnauthenticated
	}
	verifier := s.Verifier
	if cached && s.CachedVerifier != nil {
		verifier = s.CachedVerifier
	}
	caller, err := verifier.Verify(ctx, token)
	if err != nil {
		return entity.Caller{}, err
	}
	if caller.AccountID == "" {
		return entity.Caller{}, entity.ErrUnauthenticated
	}
	return caller, nil
}

// List returns one page of the caller's notifications.
func (s *Service) List(ctx context.Context, caller entity.Caller, query entity.ListQuery) (entity.Page, error) {
	switch query.Filter {
	case "":
		query.Filter = entity.FilterAll
	case entity.FilterAll, entity.FilterUnread, entity.FilterTrash:
	default:
		return entity.Page{}, &entity.ValidationError{Field: "filter", Reason: entity.ReasonMalformed}
	}
	switch {
	case query.Limit == 0:
		query.Limit = entity.DefaultPageLimit
	case query.Limit < 0:
		return entity.Page{}, &entity.ValidationError{Field: "limit", Reason: entity.ReasonMalformed}
	case query.Limit > entity.MaxPageLimit:
		return entity.Page{}, &entity.ValidationError{Field: "limit", Reason: entity.ReasonTooMany}
	}
	if !utf8.ValidString(query.Keyword) {
		return entity.Page{}, &entity.ValidationError{Field: "q", Reason: entity.ReasonCharset}
	}
	query.Keyword = strings.TrimSpace(query.Keyword)
	if utf8.RuneCountInString(query.Keyword) > entity.MaxKeyword {
		return entity.Page{}, &entity.ValidationError{Field: "q", Reason: entity.ReasonTooLong}
	}
	if query.Source != "" {
		if err := entity.ValidateSource(query.Source); err != nil {
			return entity.Page{}, err
		}
	}
	return s.Store.List(ctx, caller.AccountID, query)
}

// Summary returns the caller's unseen and unread counts, each capped.
func (s *Service) Summary(ctx context.Context, caller entity.Caller) (entity.Summary, error) {
	return s.Store.Counts(ctx, caller.AccountID, entity.CountCap)
}

// MarkSeen marks every unseen notification up to untilID as seen.
func (s *Service) MarkSeen(ctx context.Context, caller entity.Caller, untilID uint64) (int64, error) {
	if untilID == 0 {
		return 0, &entity.ValidationError{Field: "until_id", Reason: entity.ReasonRequired}
	}
	return s.Store.MarkSeen(ctx, caller.AccountID, untilID, s.now())
}

// MarkRead marks the selected unread notifications as read and seen.
func (s *Service) MarkRead(ctx context.Context, caller entity.Caller, selection entity.Selection) (int64, error) {
	if err := entity.ValidateSelection(selection, true, true); err != nil {
		return 0, err
	}
	return s.Store.MarkRead(ctx, caller.AccountID, selection, s.now())
}

// MarkUnread marks read notifications that are not closed as unread again.
func (s *Service) MarkUnread(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error) {
	if err := entity.ValidateSelection(entity.Selection{IDs: ids}, false, false); err != nil {
		return 0, err
	}
	return s.Store.MarkUnread(ctx, caller.AccountID, ids)
}

// Delete moves notifications to the trash, where they stay for the trash
// retention.
func (s *Service) Delete(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error) {
	if err := entity.ValidateSelection(entity.Selection{IDs: ids}, false, false); err != nil {
		return 0, err
	}
	now := s.now()
	return s.Store.Delete(ctx, caller.AccountID, ids, now, now.Add(s.trashRetention()))
}

// Restore takes notifications out of the trash. A restored notification is
// kept at least the trash retention from now, so it is not cleaned right away.
func (s *Service) Restore(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error) {
	if err := entity.ValidateSelection(entity.Selection{IDs: ids}, false, false); err != nil {
		return 0, err
	}
	return s.Store.Restore(ctx, caller.AccountID, ids, s.retention(), s.now().Add(s.trashRetention()))
}

// Purge deletes notifications in the trash for good.
func (s *Service) Purge(ctx context.Context, caller entity.Caller, selection entity.Selection) (int64, error) {
	if selection.All && selection.UntilID != 0 {
		return 0, &entity.ValidationError{Field: "until_id", Reason: entity.ReasonConflict}
	}
	if err := entity.ValidateSelection(selection, true, false); err != nil {
		return 0, err
	}
	return s.Store.Purge(ctx, caller.AccountID, selection)
}

// CleanExpired deletes expired notifications, key records and merge lock
// records in batches until none are left, pausing between batches so the
// database is not held busy.
func (s *Service) CleanExpired(ctx context.Context) (entity.CleanResult, error) {
	batch := s.CleanBatch
	if batch <= 0 {
		batch = DefaultCleanBatch
	}
	pause := s.CleanPause
	if pause <= 0 {
		pause = DefaultCleanPause
	}
	now := s.now()
	var total entity.CleanResult
	for {
		result, err := s.Store.DeleteExpired(ctx, now, batch)
		total.Notifications += result.Notifications
		total.Keys += result.Keys
		total.MergeLocks += result.MergeLocks
		total.Deliveries += result.Deliveries
		if err != nil {
			return total, err
		}
		if result.Notifications < int64(batch) && result.Keys < int64(batch) && result.MergeLocks < int64(batch) &&
			result.Deliveries < int64(batch) {
			return total, nil
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(pause):
		}
	}
}
