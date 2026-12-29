// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package memory

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

type settingID struct {
	recipient string
	channel   entity.Channel
}

// Deliveries returns copies of every outbound send in id order, for tests.
func (s *Store) Deliveries() []entity.Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]entity.Delivery, 0, len(s.deliveries))
	for _, d := range s.deliveries {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Store) modes(recipient string) map[entity.Channel]entity.ChannelMode {
	modes := map[entity.Channel]entity.ChannelMode{}
	for id, mode := range s.settings {
		if id.recipient == recipient {
			modes[id.channel] = mode
		}
	}
	return modes
}

func (tx *keyTx) ChannelModesOf(_ context.Context, recipients []string) (map[string]map[entity.Channel]entity.ChannelMode, error) {
	modes := map[string]map[entity.Channel]entity.ChannelMode{}
	for _, recipient := range recipients {
		modes[recipient] = tx.store.modes(recipient)
	}
	return modes, nil
}

func (tx *keyTx) Enqueue(_ context.Context, deliveries []entity.Delivery) error {
	for _, d := range deliveries {
		tx.store.nextDeliveryID++
		d.ID = tx.store.nextDeliveryID
		tx.store.deliveries[d.ID] = &d
	}
	return nil
}

func (s *Store) ChannelModes(_ context.Context, recipient string) (map[entity.Channel]entity.ChannelMode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.modes(recipient), nil
}

func (s *Store) SaveChannelMode(_ context.Context, recipient string, channel entity.Channel, mode entity.ChannelMode,
	locale string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := settingID{recipient, channel}
	s.settings[id] = mode
	if locale != "" {
		s.locales[id] = locale
	}
	return nil
}

func (s *Store) ChannelLocale(_ context.Context, recipient string, channel entity.Channel) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locales[settingID{recipient, channel}], nil
}

func (s *Store) DueDeliveries(_ context.Context, now time.Time, limit int) ([]entity.Delivery, error) {
	due := slices.DeleteFunc(s.Deliveries(), func(d entity.Delivery) bool {
		return d.Status != entity.DeliveryPending || d.NextAttemptAt.After(now)
	})
	slices.SortStableFunc(due, func(a, b entity.Delivery) int { return a.NextAttemptAt.Compare(b.NextAttemptAt) })
	return due[:min(limit, len(due))], nil
}

func (s *Store) PendingDeliveries(_ context.Context) (map[entity.Channel]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := map[entity.Channel]int{}
	for _, d := range s.deliveries {
		if d.Status == entity.DeliveryPending {
			pending[d.Channel]++
		}
	}
	return pending, nil
}

func (s *Store) ClaimDelivery(_ context.Context, id uint64, now, until time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[id]
	if !ok || d.Status != entity.DeliveryPending || d.NextAttemptAt.After(now) {
		return false, nil
	}
	d.NextAttemptAt = until
	return true, nil
}

func (s *Store) FindNotification(_ context.Context, id uint64) (entity.Notification, bool, error) {
	n, ok := s.Notification(id)
	return n, ok, nil
}

func (s *Store) SentSince(_ context.Context, recipient string, channel entity.Channel, since time.Time) (int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	var oldest time.Time
	for _, d := range s.deliveries {
		if d.RecipientID != recipient || d.Channel != channel || d.Status != entity.DeliverySent || !d.SentAt.After(since) {
			continue
		}
		if count == 0 || d.SentAt.Before(oldest) {
			oldest = *d.SentAt
		}
		count++
	}
	return count, oldest, nil
}

func (s *Store) change(id uint64, change func(*entity.Delivery)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.deliveries[id]; ok {
		change(d)
	}
	return nil
}

func (s *Store) HoldDelivery(_ context.Context, id uint64, until time.Time) error {
	return s.change(id, func(d *entity.Delivery) { d.Digest, d.NextAttemptAt = true, until })
}

func (s *Store) RetryDelivery(_ context.Context, id uint64, attempts int, next time.Time) error {
	return s.change(id, func(d *entity.Delivery) { d.Attempts, d.NextAttemptAt = attempts, next })
}

func (s *Store) FinishDelivery(_ context.Context, id uint64, status entity.DeliveryStatus, sentAt *time.Time) error {
	return s.change(id, func(d *entity.Delivery) { d.Status, d.SentAt = status, sentAt })
}
