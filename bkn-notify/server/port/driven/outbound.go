// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package driven

import (
	"context"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

// Channel sends messages outside the platform. An error that wraps
// entity.ErrPermanent is not tried again.
type Channel interface {
	Name() entity.Channel
	// Address is where this channel reaches the contact; empty when it cannot.
	Address(contact entity.Contact) string
	Send(ctx context.Context, address string, message entity.Message) error
}

// Directory looks up how accounts are reached. Unknown ids are absent.
type Directory interface {
	Contacts(ctx context.Context, ids []string) (map[string]entity.Contact, error)
}

// Outbox keeps the users' channel settings and the outbound sends.
type Outbox interface {
	// ChannelModes returns the channels a user has set.
	ChannelModes(ctx context.Context, recipient string) (map[entity.Channel]entity.ChannelMode, error)
	// SaveChannelMode keeps the stored locale when locale is empty.
	SaveChannelMode(ctx context.Context, recipient string, channel entity.Channel, mode entity.ChannelMode,
		locale string, now time.Time) error
	// ChannelLocale is the language saved with a channel; empty when none.
	ChannelLocale(ctx context.Context, recipient string, channel entity.Channel) (string, error)

	// DueDeliveries returns pending sends whose next attempt has come.
	DueDeliveries(ctx context.Context, now time.Time, limit int) ([]entity.Delivery, error)
	PendingDeliveries(ctx context.Context) (map[entity.Channel]int, error)
	// ClaimDelivery moves a due send's next attempt to until, in one
	// conditional update, so only one worker gets it. A claimed send that is
	// never finished is due again at until.
	ClaimDelivery(ctx context.Context, id uint64, now, until time.Time) (bool, error)
	// FindNotification returns one notification; false when it is gone.
	FindNotification(ctx context.Context, id uint64) (entity.Notification, bool, error)
	// SentSince counts a user's messages sent on a channel after since, and
	// returns when the oldest of them left.
	SentSince(ctx context.Context, recipient string, channel entity.Channel, since time.Time) (int, time.Time, error)
	// HoldDelivery holds a send for the summary due at until.
	HoldDelivery(ctx context.Context, id uint64, until time.Time) error
	RetryDelivery(ctx context.Context, id uint64, attempts int, next time.Time) error
	// FinishDelivery ends a send; sentAt is set for DeliverySent only.
	FinishDelivery(ctx context.Context, id uint64, status entity.DeliveryStatus, sentAt *time.Time) error
}
