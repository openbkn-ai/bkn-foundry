// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package driven declares what the domain needs from the outside: notification
// storage and token verification.
package driven

import (
	"context"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

// KeyLock describes the dedup key record a publish or close writes first. The
// write takes the record's row lock, so publishes and closes of one key run one
// after another.
type KeyLock struct {
	Source   string
	DedupKey string
	// ExpireAt extends the record's expiry; an existing later expiry is kept.
	ExpireAt time.Time
	// CloseAt sets the record's close time when it has none. Nil leaves the
	// record as it is.
	CloseAt *time.Time
}

// KeyTx is the work done while holding a dedup key's row lock.
type KeyTx interface {
	// ClosedAt is the key's close time as seen under the lock; nil when open.
	ClosedAt() *time.Time
	// Existing returns those of the recipients that already have a
	// notification under this source and key. Under the key's lock no other
	// publish can add one.
	Existing(ctx context.Context, recipients []string) (map[string]bool, error)
	// LockLatest takes the merge lock of (recipient, mergeKey) for each
	// recipient and holds it for the rest of the transaction, so the publishes
	// that may merge into one recipient's notification run one after another
	// even under different dedup keys. It returns each recipient's newest
	// notification under mergeKey as committed before the lock was granted,
	// with that row locked too; a recipient without one is absent. expireAt
	// extends the lock record's expiry.
	LockLatest(ctx context.Context, mergeKey string, recipients []string, expireAt time.Time) (map[string]entity.Notification, error)
	// Insert writes the notifications, none of whose recipients has one under
	// this source and key yet, and returns each new id by recipient. A
	// recipient that has one after all is skipped and absent from the result.
	Insert(ctx context.Context, notifications []entity.Notification) (map[string]uint64, error)
	// Supersede hides each notification (the map key) behind the later
	// occurrence that replaced it (the value). Sends still pending for a hidden
	// one move to its replacement.
	Supersede(ctx context.Context, replaced map[uint64]uint64) error
	// Close marks the key's notifications seen, read and closed at now, keeping
	// earlier seen and read times, hidden ones included. Empty recipients means
	// every recipient. It returns how many notifications changed.
	Close(ctx context.Context, recipients []string, now time.Time) (int64, error)
	// ChannelModesOf returns the channels each recipient has set.
	ChannelModesOf(ctx context.Context, recipients []string) (map[string]map[entity.Channel]entity.ChannelMode, error)
	// Enqueue writes outbound sends.
	Enqueue(ctx context.Context, deliveries []entity.Delivery) error
}

// Store keeps notifications and dedup key records.
type Store interface {
	Outbox

	// WithKey writes the key record, holds its row lock for the rest of the
	// transaction and runs fn in it. On a deadlock or lock wait timeout the
	// whole transaction runs once more, so fn must be safe to run twice.
	WithKey(ctx context.Context, lock KeyLock, fn func(KeyTx) error) error

	// List returns one page of a recipient's view, newest first.
	List(ctx context.Context, recipient string, query entity.ListQuery) (entity.Page, error)
	// Counts returns the unseen count (todo reminders excluded) and the unread
	// count of a recipient's notifications outside the trash, each stopping at
	// limit.
	Counts(ctx context.Context, recipient string, limit int) (entity.Summary, error)

	// List and Counts leave out hidden notifications (superseded by a later
	// occurrence). The batch operations below only touch the recipient's
	// visible notifications that are in the state the operation applies to,
	// and return how many changed.
	MarkSeen(ctx context.Context, recipient string, untilID uint64, now time.Time) (int64, error)
	MarkRead(ctx context.Context, recipient string, selection entity.Selection, now time.Time) (int64, error)
	MarkUnread(ctx context.Context, recipient string, ids []uint64) (int64, error)
	// Delete moves notifications to the trash, marks them seen and sets their
	// expiry to expireAt.
	Delete(ctx context.Context, recipient string, ids []uint64, now, expireAt time.Time) (int64, error)
	// Restore takes notifications out of the trash. Their expiry becomes the
	// later of creation plus retention and minExpireAt.
	Restore(ctx context.Context, recipient string, ids []uint64, retention time.Duration, minExpireAt time.Time) (int64, error)
	// Purge deletes notifications in the trash for good: the given ids, or the
	// whole trash when selection.All is set.
	Purge(ctx context.Context, recipient string, selection entity.Selection) (int64, error)

	// DeleteExpired deletes up to batch expired notifications, key records,
	// merge lock records and outbound sends each, oldest expiry first.
	DeleteExpired(ctx context.Context, now time.Time, batch int) (entity.CleanResult, error)
}

// TokenVerifier resolves a bearer token to the account it was issued for. It
// returns entity.ErrUnauthenticated when the token is not active.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (entity.Caller, error)
}
