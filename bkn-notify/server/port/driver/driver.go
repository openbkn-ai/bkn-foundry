// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package driver declares the use cases the driving adapters call: the HTTP
// API and the cleanup job.
package driver

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

// Publishing is what publishers do through the internal API.
type Publishing interface {
	Publish(ctx context.Context, publication entity.Publication) (entity.PublishResult, error)
	Close(ctx context.Context, closing entity.Closing) (int64, error)
}

// Inbox is what a signed-in user does with their own notifications.
type Inbox interface {
	// Identify resolves the caller of a user API request. cached allows a
	// short-lived cached verification and is used only for the summary.
	Identify(ctx context.Context, token string, cached bool) (entity.Caller, error)
	List(ctx context.Context, caller entity.Caller, query entity.ListQuery) (entity.Page, error)
	Summary(ctx context.Context, caller entity.Caller) (entity.Summary, error)
	MarkSeen(ctx context.Context, caller entity.Caller, untilID uint64) (int64, error)
	MarkRead(ctx context.Context, caller entity.Caller, selection entity.Selection) (int64, error)
	MarkUnread(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error)
	Delete(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error)
	Restore(ctx context.Context, caller entity.Caller, ids []uint64) (int64, error)
	Purge(ctx context.Context, caller entity.Caller, selection entity.Selection) (int64, error)
	ChannelSettings(ctx context.Context, caller entity.Caller) ([]entity.ChannelSetting, error)
	SetChannelMode(ctx context.Context, caller entity.Caller, channel entity.Channel,
		mode entity.ChannelMode, locale string) ([]entity.ChannelSetting, error)
}

// Delivering sends notifications outside the platform.
type Delivering interface {
	SendDue(ctx context.Context) ([]entity.DeliveryResult, error)
	// Backlog counts the sends of each channel that have not ended.
	Backlog(ctx context.Context) (map[entity.Channel]int, error)
}

// Cleaning removes expired notifications and key records.
type Cleaning interface {
	CleanExpired(ctx context.Context) (entity.CleanResult, error)
}
