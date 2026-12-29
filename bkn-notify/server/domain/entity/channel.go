// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import (
	"errors"
	"time"
)

// Channel is a way a notification reaches its recipient outside the platform.
type Channel string

const (
	ChannelEmail  Channel = "email"
	ChannelFeishu Channel = "feishu"
)

// Channels are every channel, in the order the settings list them.
var Channels = []Channel{ChannelEmail, ChannelFeishu}

// ChannelMode is what a user wants sent on a channel. A channel a user never
// set is off.
type ChannelMode string

const (
	ModeOff  ChannelMode = "off"
	ModeTodo ChannelMode = "todo"
	ModeAll  ChannelMode = "all"
)

// Why a channel cannot reach a user.
const (
	UnavailableNotConfigured = "not_configured"
	UnavailableNoAddress     = "no_address"
	UnavailableNoMapping     = "no_mapping"
	UnavailableLookupFailed  = "lookup_failed"
)

// ChannelSetting is one channel as its user sees it. Reason is empty while the
// channel is available.
type ChannelSetting struct {
	Channel   Channel
	Mode      ChannelMode
	Available bool
	Reason    string
}

// Contact is how one account is reached, as bkn-safe knows it.
type Contact struct {
	ID           string
	Email        string
	FeishuUserID string
	Enabled      bool
}

// Message is everything that leaves the platform: a title and a link, with the
// label of the button that opens it.
type Message struct {
	Title  string
	Link   string
	Button string
}

// DeliveryStatus is where one outbound send stands.
type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliverySent      DeliveryStatus = "sent"
	DeliveryFailed    DeliveryStatus = "failed"
	DeliveryCancelled DeliveryStatus = "cancelled"
	// DeliveryMerged was sent as part of one summary of several.
	DeliveryMerged DeliveryStatus = "merged"
	// DeliveryRetried is reported for a send that will be tried again; a
	// stored row stays pending.
	DeliveryRetried DeliveryStatus = "retried"
)

// Delivery is one notification to be sent on one channel.
type Delivery struct {
	ID             uint64
	NotificationID uint64
	RecipientID    string
	Channel        Channel
	Status         DeliveryStatus
	// Digest marks a send held back by the hourly limit; those due together
	// leave as one summary.
	Digest        bool
	Attempts      int
	NextAttemptAt time.Time
	CreatedAt     time.Time
	SentAt        *time.Time
	ExpireAt      time.Time
}

// DeliveryResult counts one handled send, for the metrics.
type DeliveryResult struct {
	Channel Channel
	Status  DeliveryStatus
	// Took is the time from the publication to the message; 0 unless it was sent.
	Took time.Duration
}

// ErrPermanent marks a send that would fail the same way if tried again.
var ErrPermanent = errors.New("permanent delivery failure")
