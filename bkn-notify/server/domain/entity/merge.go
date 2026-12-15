// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// A source that fails again and again, such as a scheduled task, publishes a
// new dedup key each time. bkn-notify recognises "the same thing again" on
// its own, so that the recipient sees one notification with a repeat count
// instead of one per occurrence; publishers do not take part.
//
// Two occurrences are the same thing when they have the same source, kind,
// fallback title and link, fragment aside. The link's query is compared too:
// publishers put the object id there (a task id, a request id, a run id), so
// two objects that share a title stay apart. Each occurrence is still written
// as its own notification, so the dedup by (recipient, source, dedup key) and
// the close by dedup key work as before; merging only hides the older one.

// MergeKey is the key of the occurrences that merge with each other, for
// every recipient alike: a SHA-256, in hex, of the source, the kind, the
// fallback title and the link without its fragment. It is empty for a todo
// reminder, which stands for a task of its own and never merges.
func MergeKey(p Publication) string {
	if p.TodoReminder {
		return ""
	}
	sum := sha256.New()
	for _, part := range []string{p.Source, p.Kind, p.FallbackTitle, MergeLink(p.Link)} {
		// Lengths keep the parts apart whatever they contain.
		sum.Write([]byte{byte(len(part) >> 24), byte(len(part) >> 16), byte(len(part) >> 8), byte(len(part))})
		sum.Write([]byte(part))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// MergeLink is the part of the link that tells occurrences apart: the whole
// link but its fragment, which only scrolls the target page.
func MergeLink(link string) string {
	if i := strings.IndexByte(link, '#'); i >= 0 {
		return link[:i]
	}
	return link
}

// TakesRepeat reports whether a new occurrence merges into n, the
// recipient's newest notification under the same merge key: only while n is
// still unread, in the inbox, open and visible, and is not a todo reminder.
// Once the recipient has read or deleted it, the next occurrence starts
// counting again.
func (n Notification) TakesRepeat() bool {
	return n.MergeKey != "" && !n.TodoReminder && n.ReadAt == nil && n.DeletedAt == nil &&
		n.ClosedAt == nil && n.SupersededBy == 0
}

// Hidden reports whether a later occurrence superseded n.
func (n Notification) Hidden() bool { return n.SupersededBy != 0 }
