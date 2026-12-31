// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package entity holds the notification model and its rules. It depends on the
// standard library only.
package entity

import "time"

// Notification is one recipient's copy of one published occurrence. Its
// content never changes after it is written; only the recipient's own states
// (seen, read, deleted), the publisher's close and, when a later occurrence
// merges into it, SupersededBy change.
type Notification struct {
	ID            uint64
	RecipientID   string
	Source        string
	Kind          string
	DedupKey      string
	Params        map[string]string
	FallbackTitle string
	Link          string
	Actions       []Action
	TodoReminder  bool
	// MergeKey groups the occurrences that merge: see MergeKey. Empty for a
	// todo reminder, which never merges.
	MergeKey string
	// RepeatCount is how many occurrences this notification stands for: one,
	// or one more than the notification it superseded.
	RepeatCount int
	// SupersededBy is the id of the later occurrence that merged into this
	// notification and replaced it; zero while it is visible. A superseded
	// notification is hidden from every view and count until it expires.
	SupersededBy uint64
	CreatedAt    time.Time
	SeenAt       *time.Time
	ReadAt       *time.Time
	ClosedAt     *time.Time
	DeletedAt    *time.Time
	ExpireAt     time.Time
}

// Action is a follow-up the recipient can take. It only navigates inside
// Studio; it never carries a call to execute.
type Action struct {
	ID            string `json:"id"`
	FallbackLabel string `json:"fallback_label"`
	Link          string `json:"link"`
}

// Publication is one publish request: the same notification for every
// recipient, deduplicated by (recipient, source, dedup key).
type Publication struct {
	Source        string
	Kind          string
	DedupKey      string
	Recipients    []string
	Params        map[string]string
	FallbackTitle string
	Link          string
	Actions       []Action
	TodoReminder  bool
	// Channels names the outbound channels the publisher asks for. It adds to a
	// recipient's "todo" setting and never turns on a channel that is off.
	Channels []Channel
}

// PublishResult counts what a publication wrote.
type PublishResult struct {
	Created    int
	Duplicates int
}

// Closing ends a reminder by (source, dedup key). With no recipients it closes
// the key for everyone, including later publications; with recipients it only
// closes those recipients' notifications and leaves the key open.
type Closing struct {
	Source     string
	DedupKey   string
	Recipients []string
}

// Caller is the account a user API request acts for.
type Caller struct {
	AccountID   string
	AccountType string
}

// Filter is one of the three fixed views of a recipient's notifications.
type Filter string

const (
	FilterAll    Filter = "all"
	FilterUnread Filter = "unread"
	FilterTrash  Filter = "trash"
)

// ListQuery asks for one page of a view, newest first. Before is the id the
// previous page ended at; zero starts from the newest. A non-empty Keyword
// keeps the notifications that contain it, ignoring case, in a param value or
// the fallback title; a non-empty Source keeps one publisher's.
type ListQuery struct {
	Filter  Filter
	Limit   int
	Before  uint64
	Keyword string
	Source  string
}

// Page is one page of a view. Next is the id to continue before; zero when
// there is no further page.
type Page struct {
	Entries []Notification
	Total   int
	Next    uint64
}

// Summary holds the counts the bell polls. Each stops at CountCap. Unseen and
// UnreadNonTodo leave out todo reminders, Unread includes them.
type Summary struct {
	Unseen        int
	Unread        int
	UnreadNonTodo int
}

// Selection names the notifications a batch operation applies to: either IDs,
// or every notification up to and including UntilID (All).
type Selection struct {
	IDs     []uint64
	All     bool
	UntilID uint64
}

// CleanResult counts what one cleanup run deleted.
type CleanResult struct {
	Notifications int64
	Keys          int64
	MergeLocks    int64
	Deliveries    int64
}
