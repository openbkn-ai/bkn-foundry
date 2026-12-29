// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package mariadb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

const (
	outboundTable = "bkn_notify_outbound"
	settingTable  = "bkn_notify_channel_setting"
)

// ChannelModesOf is a plain read: a setting changed while a publish runs takes
// effect on the next one, and the sender checks it again.
func (k *keyTx) ChannelModesOf(ctx context.Context, recipients []string) (map[string]map[entity.Channel]entity.ChannelMode, error) {
	modes := map[string]map[entity.Channel]entity.ChannelMode{}
	args := make([]any, 0, len(recipients))
	for _, r := range recipients {
		args = append(args, r)
	}
	rows, err := k.tx.QueryContext(ctx, "SELECT recipient_id, channel, mode FROM "+settingTable+
		" WHERE recipient_id IN ("+placeholders(len(recipients))+")", args...)
	if err != nil {
		return nil, fmt.Errorf("read channel settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var recipient string
		var channel entity.Channel
		var mode entity.ChannelMode
		if err := rows.Scan(&recipient, &channel, &mode); err != nil {
			return nil, fmt.Errorf("read channel settings: %w", err)
		}
		if modes[recipient] == nil {
			modes[recipient] = map[entity.Channel]entity.ChannelMode{}
		}
		modes[recipient][channel] = mode
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read channel settings: %w", err)
	}
	return modes, nil
}

func (k *keyTx) Enqueue(ctx context.Context, deliveries []entity.Delivery) error {
	if len(deliveries) == 0 {
		return nil
	}
	args := make([]any, 0, 7*len(deliveries))
	for _, d := range deliveries {
		args = append(args, d.NotificationID, d.RecipientID, d.Channel, d.Status, d.NextAttemptAt, d.CreatedAt, d.ExpireAt)
	}
	if _, err := k.tx.ExecContext(ctx, "INSERT INTO "+outboundTable+
		" (notification_id, recipient_id, channel, status, next_attempt_at, created_at, expire_at) VALUES "+
		strings.TrimSuffix(strings.Repeat("(?, ?, ?, ?, ?, ?, ?), ", len(deliveries)), ", "), args...); err != nil {
		return fmt.Errorf("queue outbound sends: %w", err)
	}
	return nil
}

func (s *Store) ChannelModes(ctx context.Context, recipient string) (map[entity.Channel]entity.ChannelMode, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT channel, mode FROM "+settingTable+" WHERE recipient_id = ?", recipient)
	if err != nil {
		return nil, fmt.Errorf("read channel settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	modes := map[entity.Channel]entity.ChannelMode{}
	for rows.Next() {
		var channel entity.Channel
		var mode entity.ChannelMode
		if err := rows.Scan(&channel, &mode); err != nil {
			return nil, fmt.Errorf("read channel settings: %w", err)
		}
		modes[channel] = mode
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read channel settings: %w", err)
	}
	return modes, nil
}

func (s *Store) SaveChannelMode(ctx context.Context, recipient string, channel entity.Channel, mode entity.ChannelMode,
	locale string, now time.Time) error {
	_, err := s.exec(ctx, "INSERT INTO "+settingTable+" (recipient_id, channel, mode, locale, updated_at) VALUES (?, ?, ?, ?, ?) "+
		"ON DUPLICATE KEY UPDATE mode = VALUES(mode), "+
		"locale = IF(VALUES(locale) = '', locale, VALUES(locale)), updated_at = VALUES(updated_at)",
		recipient, channel, mode, locale, now)
	if err != nil {
		return fmt.Errorf("save channel setting: %w", err)
	}
	return nil
}

func (s *Store) ChannelLocale(ctx context.Context, recipient string, channel entity.Channel) (string, error) {
	var locale string
	err := s.db.QueryRowContext(ctx, "SELECT locale FROM "+settingTable+" WHERE recipient_id = ? AND channel = ?",
		recipient, channel).Scan(&locale)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read channel locale: %w", err)
	}
	return locale, nil
}

func (s *Store) DueDeliveries(ctx context.Context, now time.Time, limit int) ([]entity.Delivery, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, notification_id, recipient_id, channel, digest, attempts, created_at FROM "+
		outboundTable+" WHERE status = ? AND next_attempt_at <= ? ORDER BY next_attempt_at, id LIMIT ?",
		entity.DeliveryPending, now, limit)
	if err != nil {
		return nil, fmt.Errorf("read due sends: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var due []entity.Delivery
	for rows.Next() {
		d := entity.Delivery{Status: entity.DeliveryPending}
		if err := rows.Scan(&d.ID, &d.NotificationID, &d.RecipientID, &d.Channel, &d.Digest, &d.Attempts, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("read due sends: %w", err)
		}
		due = append(due, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read due sends: %w", err)
	}
	return due, nil
}

func (s *Store) PendingDeliveries(ctx context.Context) (map[entity.Channel]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT channel, COUNT(*) FROM "+outboundTable+" WHERE status = ? GROUP BY channel",
		entity.DeliveryPending)
	if err != nil {
		return nil, fmt.Errorf("count pending sends: %w", err)
	}
	defer func() { _ = rows.Close() }()
	pending := map[entity.Channel]int{}
	for rows.Next() {
		var channel entity.Channel
		var count int
		if err := rows.Scan(&channel, &count); err != nil {
			return nil, fmt.Errorf("count pending sends: %w", err)
		}
		pending[channel] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count pending sends: %w", err)
	}
	return pending, nil
}

func (s *Store) ClaimDelivery(ctx context.Context, id uint64, now, until time.Time) (bool, error) {
	changed, err := s.exec(ctx, "UPDATE "+outboundTable+" SET next_attempt_at = ? "+
		"WHERE id = ? AND status = ? AND next_attempt_at <= ?", until, id, entity.DeliveryPending, now)
	if err != nil {
		return false, fmt.Errorf("claim send: %w", err)
	}
	return changed == 1, nil
}

func (s *Store) FindNotification(ctx context.Context, id uint64) (entity.Notification, bool, error) {
	n, err := scanNotification(s.db.QueryRowContext(ctx,
		"SELECT "+columns+" FROM "+notificationTable+" WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return entity.Notification{}, false, nil
	}
	return n, err == nil, err
}

func (s *Store) SentSince(ctx context.Context, recipient string, channel entity.Channel, since time.Time) (int, time.Time, error) {
	var count int
	var oldest sql.NullTime
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*), MIN(sent_at) FROM "+outboundTable+
		" WHERE recipient_id = ? AND channel = ? AND status = ? AND sent_at > ?",
		recipient, channel, entity.DeliverySent, since).Scan(&count, &oldest)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("count sent messages: %w", err)
	}
	return count, oldest.Time.UTC(), nil
}

func (s *Store) HoldDelivery(ctx context.Context, id uint64, until time.Time) error {
	_, err := s.exec(ctx, "UPDATE "+outboundTable+" SET digest = 1, next_attempt_at = ? WHERE id = ?", until, id)
	return err
}

func (s *Store) RetryDelivery(ctx context.Context, id uint64, attempts int, next time.Time) error {
	_, err := s.exec(ctx, "UPDATE "+outboundTable+" SET attempts = ?, next_attempt_at = ? WHERE id = ?", attempts, next, id)
	return err
}

func (s *Store) FinishDelivery(ctx context.Context, id uint64, status entity.DeliveryStatus, sentAt *time.Time) error {
	_, err := s.exec(ctx, "UPDATE "+outboundTable+" SET status = ?, sent_at = ? WHERE id = ?", status, nullTime(sentAt), id)
	return err
}
