// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package memory is an in-memory notification store with the same rules as
// the MariaDB store. It backs the use-case and API tests.
package memory

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

type keyID struct{ source, key string }

type keyRecord struct {
	closedAt *time.Time
	expireAt time.Time
}

// Store keeps everything in maps guarded by one mutex. WithKey holds the mutex
// for the whole callback, which serialises publishes and closes like the row
// locks do, the merge locks included. It keeps no merge lock records, so its
// cleanup never counts any.
type Store struct {
	mu            sync.Mutex
	nextID        uint64
	notifications map[uint64]*entity.Notification
	keys          map[keyID]*keyRecord

	nextDeliveryID uint64
	deliveries     map[uint64]*entity.Delivery
	settings       map[settingID]entity.ChannelMode
	locales        map[settingID]string
}

var _ driven.Store = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	return &Store{notifications: map[uint64]*entity.Notification{}, keys: map[keyID]*keyRecord{},
		deliveries: map[uint64]*entity.Delivery{}, settings: map[settingID]entity.ChannelMode{},
		locales: map[settingID]string{}}
}

// Notification returns a copy of one stored notification, for tests.
func (s *Store) Notification(id uint64) (entity.Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.notifications[id]
	if !ok {
		return entity.Notification{}, false
	}
	return *n, true
}

// All returns copies of every stored notification in id order, for tests.
func (s *Store) All() []entity.Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]entity.Notification, 0, len(s.notifications))
	for _, n := range s.notifications {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// KeyClosedAt returns a key record's close time and whether the record exists.
func (s *Store) KeyClosedAt(source, key string) (*time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.keys[keyID{source, key}]
	if !ok {
		return nil, false
	}
	return record.closedAt, true
}

type keyTx struct {
	store    *Store
	source   string
	key      string
	closedAt *time.Time
}

func (s *Store) WithKey(ctx context.Context, lock driven.KeyLock, fn func(driven.KeyTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := keyID{lock.Source, lock.DedupKey}
	record, ok := s.keys[id]
	if !ok {
		record = &keyRecord{expireAt: lock.ExpireAt}
		s.keys[id] = record
	} else if lock.ExpireAt.After(record.expireAt) {
		record.expireAt = lock.ExpireAt
	}
	if lock.CloseAt != nil && record.closedAt == nil {
		at := *lock.CloseAt
		record.closedAt = &at
	}
	return fn(&keyTx{store: s, source: lock.Source, key: lock.DedupKey, closedAt: record.closedAt})
}

func (tx *keyTx) ClosedAt() *time.Time { return tx.closedAt }

func (tx *keyTx) Existing(_ context.Context, recipients []string) (map[string]bool, error) {
	existing := map[string]bool{}
	for _, recipient := range recipients {
		if tx.store.exists(recipient, tx.source, tx.key) {
			existing[recipient] = true
		}
	}
	return existing, nil
}

// LockLatest needs no lock of its own: WithKey already holds the mutex.
func (tx *keyTx) LockLatest(_ context.Context, mergeKey string, recipients []string, _ time.Time) (map[string]entity.Notification, error) {
	latest := map[string]entity.Notification{}
	for _, n := range tx.store.notifications {
		if n.MergeKey != mergeKey || !slices.Contains(recipients, n.RecipientID) {
			continue
		}
		if last, ok := latest[n.RecipientID]; !ok || n.ID > last.ID {
			latest[n.RecipientID] = *n
		}
	}
	return latest, nil
}

func (tx *keyTx) Insert(_ context.Context, notifications []entity.Notification) (map[string]uint64, error) {
	ids := map[string]uint64{}
	for _, n := range notifications {
		if tx.store.exists(n.RecipientID, n.Source, n.DedupKey) {
			continue
		}
		tx.store.nextID++
		stored := n
		stored.ID = tx.store.nextID
		tx.store.notifications[stored.ID] = &stored
		ids[n.RecipientID] = stored.ID
	}
	return ids, nil
}

func (tx *keyTx) Supersede(_ context.Context, replaced map[uint64]uint64) error {
	for old, id := range replaced {
		if n, ok := tx.store.notifications[old]; ok {
			n.SupersededBy = id
		}
		for _, d := range tx.store.deliveries {
			if d.NotificationID == old && d.Status == entity.DeliveryPending {
				d.NotificationID = id
			}
		}
	}
	return nil
}

func (s *Store) exists(recipient, source, key string) bool {
	for _, n := range s.notifications {
		if n.RecipientID == recipient && n.Source == source && n.DedupKey == key {
			return true
		}
	}
	return false
}

func (tx *keyTx) Close(_ context.Context, recipients []string, now time.Time) (int64, error) {
	var changed int64
	for _, n := range tx.store.notifications {
		if n.Source != tx.source || n.DedupKey != tx.key || n.ClosedAt != nil {
			continue
		}
		if len(recipients) > 0 && !slices.Contains(recipients, n.RecipientID) {
			continue
		}
		at := now
		if n.SeenAt == nil {
			n.SeenAt = &at
		}
		if n.ReadAt == nil {
			n.ReadAt = &at
		}
		n.ClosedAt = &at
		changed++
	}
	return changed, nil
}

func (s *Store) List(_ context.Context, recipient string, query entity.ListQuery) (entity.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []entity.Notification
	for _, n := range s.notifications {
		if n.RecipientID != recipient || n.Hidden() || !inView(n, query.Filter) || !matches(n, query) {
			continue
		}
		matched = append(matched, *n)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].ID > matched[j].ID })
	page := entity.Page{Total: len(matched)}
	for _, n := range matched {
		if query.Before != 0 && n.ID >= query.Before {
			continue
		}
		if len(page.Entries) == query.Limit {
			page.Next = page.Entries[len(page.Entries)-1].ID
			break
		}
		page.Entries = append(page.Entries, n)
	}
	return page, nil
}

// matches applies the search, as the MariaDB store does: the keyword ignores
// case and is looked for in each param value and in the fallback title. Both
// stores lower text alike for every character Unicode 14 has; MariaDB's
// table stops there, so a case pair added later, such as "Ᲊ", folds here
// only.
func matches(n *entity.Notification, query entity.ListQuery) bool {
	if query.Source != "" && n.Source != query.Source {
		return false
	}
	if query.Keyword == "" {
		return true
	}
	keyword := strings.ToLower(query.Keyword)
	if strings.Contains(strings.ToLower(n.FallbackTitle), keyword) {
		return true
	}
	for _, value := range n.Params {
		if strings.Contains(strings.ToLower(value), keyword) {
			return true
		}
	}
	return false
}

func inView(n *entity.Notification, filter entity.Filter) bool {
	switch filter {
	case entity.FilterTrash:
		return n.DeletedAt != nil
	case entity.FilterUnread:
		return n.DeletedAt == nil && n.ReadAt == nil
	default:
		return n.DeletedAt == nil
	}
}

func (s *Store) Counts(_ context.Context, recipient string, limit int) (entity.Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var summary entity.Summary
	for _, n := range s.notifications {
		if n.RecipientID != recipient || n.DeletedAt != nil || n.Hidden() {
			continue
		}
		if n.SeenAt == nil && !n.TodoReminder && summary.Unseen < limit {
			summary.Unseen++
		}
		if n.ReadAt == nil && summary.Unread < limit {
			summary.Unread++
		}
		if n.ReadAt == nil && !n.TodoReminder && summary.UnreadNonTodo < limit {
			summary.UnreadNonTodo++
		}
	}
	return summary, nil
}

// update applies change to the recipient's visible notifications that match,
// and counts those it changed.
func (s *Store) update(recipient string, match func(*entity.Notification) bool, change func(*entity.Notification)) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var changed int64
	for _, n := range s.notifications {
		if n.RecipientID == recipient && !n.Hidden() && match(n) {
			change(n)
			changed++
		}
	}
	return changed
}

func (s *Store) MarkSeen(_ context.Context, recipient string, untilID uint64, now time.Time) (int64, error) {
	return s.update(recipient,
		func(n *entity.Notification) bool { return n.ID <= untilID && n.SeenAt == nil && n.DeletedAt == nil },
		func(n *entity.Notification) { at := now; n.SeenAt = &at }), nil
}

func selected(n *entity.Notification, selection entity.Selection) bool {
	if selection.All {
		return selection.UntilID == 0 || n.ID <= selection.UntilID
	}
	return slices.Contains(selection.IDs, n.ID)
}

func (s *Store) MarkRead(_ context.Context, recipient string, selection entity.Selection, now time.Time) (int64, error) {
	return s.update(recipient,
		func(n *entity.Notification) bool {
			return selected(n, selection) && n.ReadAt == nil && n.DeletedAt == nil
		},
		func(n *entity.Notification) {
			at := now
			n.ReadAt = &at
			if n.SeenAt == nil {
				n.SeenAt = &at
			}
		}), nil
}

func (s *Store) MarkUnread(_ context.Context, recipient string, ids []uint64) (int64, error) {
	return s.update(recipient,
		func(n *entity.Notification) bool {
			return slices.Contains(ids, n.ID) && n.ReadAt != nil && n.ClosedAt == nil && n.DeletedAt == nil
		},
		func(n *entity.Notification) { n.ReadAt = nil }), nil
}

func (s *Store) Delete(_ context.Context, recipient string, ids []uint64, now, expireAt time.Time) (int64, error) {
	return s.update(recipient,
		func(n *entity.Notification) bool { return slices.Contains(ids, n.ID) && n.DeletedAt == nil },
		func(n *entity.Notification) {
			at := now
			n.DeletedAt = &at
			if n.SeenAt == nil {
				n.SeenAt = &at
			}
			n.ExpireAt = expireAt
		}), nil
}

func (s *Store) Restore(_ context.Context, recipient string, ids []uint64, retention time.Duration, minExpireAt time.Time) (int64, error) {
	return s.update(recipient,
		func(n *entity.Notification) bool { return slices.Contains(ids, n.ID) && n.DeletedAt != nil },
		func(n *entity.Notification) {
			n.DeletedAt = nil
			n.ExpireAt = n.CreatedAt.Add(retention)
			if minExpireAt.After(n.ExpireAt) {
				n.ExpireAt = minExpireAt
			}
		}), nil
}

func (s *Store) Purge(_ context.Context, recipient string, selection entity.Selection) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int64
	for id, n := range s.notifications {
		if n.RecipientID != recipient || n.DeletedAt == nil || n.Hidden() {
			continue
		}
		if selection.All || slices.Contains(selection.IDs, id) {
			delete(s.notifications, id)
			removed++
		}
	}
	return removed, nil
}

func (s *Store) DeleteExpired(_ context.Context, now time.Time, batch int) (entity.CleanResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result entity.CleanResult
	for id, n := range s.notifications {
		if result.Notifications == int64(batch) {
			break
		}
		if n.ExpireAt.Before(now) {
			delete(s.notifications, id)
			result.Notifications++
		}
	}
	for id, record := range s.keys {
		if result.Keys == int64(batch) {
			break
		}
		if record.expireAt.Before(now) {
			delete(s.keys, id)
			result.Keys++
		}
	}
	for id, d := range s.deliveries {
		if result.Deliveries == int64(batch) {
			break
		}
		if d.ExpireAt.Before(now) {
			delete(s.deliveries, id)
			result.Deliveries++
		}
	}
	return result, nil
}
