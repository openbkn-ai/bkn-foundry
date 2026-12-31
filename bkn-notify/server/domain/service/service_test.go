// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package service_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/memory"
)

var t0 = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time      { return c.now }
func (c *clock) add(d time.Duration) { c.now = c.now.Add(d) }
func days(n int) time.Duration       { return time.Duration(n) * 24 * time.Hour }
func caller(id string) entity.Caller { return entity.Caller{AccountID: id} }
func ids(values ...uint64) []uint64  { return values }

func newService() (*service.Service, *memory.Store, *clock) {
	store := memory.New()
	c := &clock{now: t0}
	return &service.Service{Store: store, Now: c.Now, CleanPause: time.Millisecond}, store, c
}

func publication(key string, recipients ...string) entity.Publication {
	return entity.Publication{
		Source:        "vega-backend",
		Kind:          "vega-backend.build_task.failed",
		DedupKey:      key,
		Recipients:    recipients,
		Params:        map[string]string{"task_name": "orders"},
		FallbackTitle: "Index build failed",
		Link:          "/vega/build-tasks/" + key,
	}
}

func mustPublish(t *testing.T, svc *service.Service, p entity.Publication) entity.PublishResult {
	t.Helper()
	result, err := svc.Publish(context.Background(), p)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return result
}

func only(t *testing.T, store *memory.Store, recipient string) entity.Notification {
	t.Helper()
	var found []entity.Notification
	for _, n := range store.All() {
		if n.RecipientID == recipient {
			found = append(found, n)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s has %d notifications, want 1", recipient, len(found))
	}
	return found[0]
}

func TestPublishDedup(t *testing.T) {
	svc, store, _ := newService()
	if got := mustPublish(t, svc, publication("k1", "u1", "u2", "u1")); got != (entity.PublishResult{Created: 2, Duplicates: 1}) {
		t.Fatalf("first publish: %+v", got)
	}
	if got := mustPublish(t, svc, publication("k1", "u1", "u2", "u3")); got != (entity.PublishResult{Created: 1, Duplicates: 2}) {
		t.Fatalf("publish with an added recipient: %+v", got)
	}
	n := only(t, store, "u3")
	if n.ExpireAt != t0.Add(service.DefaultRetention) || n.SeenAt != nil || n.ReadAt != nil || n.ClosedAt != nil {
		t.Fatalf("new notification: %+v", n)
	}
}

func TestPublishRejectsInvalidAndWritesNothing(t *testing.T) {
	svc, store, _ := newService()
	p := publication("k1", "u1")
	p.Link = "https://evil.example"
	_, err := svc.Publish(context.Background(), p)
	var verr *entity.ValidationError
	if !errors.As(err, &verr) || verr.Field != "link" {
		t.Fatalf("want a link validation error, got %v", err)
	}
	if len(store.All()) != 0 {
		t.Fatal("an invalid publication wrote rows")
	}
	if _, ok := store.KeyClosedAt("vega-backend", "k1"); ok {
		t.Fatal("an invalid publication wrote a key record")
	}
}

func TestCloseBeforePublishWritesClosed(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	if _, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	mustPublish(t, svc, publication("k1", "u1"))
	n := only(t, store, "u1")
	if n.ClosedAt == nil || n.ReadAt == nil || n.SeenAt == nil {
		t.Fatalf("publication after close is not closed: %+v", n)
	}
	summary, _ := svc.Summary(ctx, caller("u1"))
	if summary != (entity.Summary{}) {
		t.Fatalf("closed notification counted: %+v", summary)
	}
}

func TestCloseThenAddRecipient(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	mustPublish(t, svc, publication("k1", "u1"))
	c.add(time.Minute)
	changed, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1"})
	if err != nil || changed != 1 {
		t.Fatalf("close: %d %v", changed, err)
	}
	closedAt := c.now
	c.add(time.Minute)
	mustPublish(t, svc, publication("k1", "u1", "u2"))
	if n := only(t, store, "u2"); n.ClosedAt == nil || n.ReadAt == nil {
		t.Fatalf("recipient added after close is open: %+v", n)
	}
	// Closing again keeps the first close time and changes nothing.
	changed, _ = svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1"})
	if at, _ := store.KeyClosedAt("vega-backend", "k1"); changed != 0 || !at.Equal(closedAt) {
		t.Fatalf("second close: changed %d, closed at %v", changed, at)
	}
}

func TestCloseForSomeRecipients(t *testing.T) {
	svc, store, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, publication("k1", "u1", "u2"))
	changed, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1", Recipients: []string{"u1", "u1"}})
	if err != nil || changed != 1 {
		t.Fatalf("close for u1: %d %v", changed, err)
	}
	if only(t, store, "u1").ClosedAt == nil || only(t, store, "u2").ClosedAt != nil {
		t.Fatal("close for u1 did not close only u1")
	}
	if at, ok := store.KeyClosedAt("vega-backend", "k1"); !ok || at != nil {
		t.Fatalf("close for some recipients wrote the key's close time: %v", at)
	}
	mustPublish(t, svc, publication("k1", "u3"))
	if only(t, store, "u3").ClosedAt != nil {
		t.Fatal("a later publication was written closed")
	}
}

func TestCloseKeepsDeletionAndSeenTime(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	mustPublish(t, svc, publication("k1", "u1"))
	id := only(t, store, "u1").ID
	c.add(time.Minute)
	seenAt := c.now
	if _, err := svc.MarkSeen(ctx, caller("u1"), id); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Delete(ctx, caller("u1"), ids(id)); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	if _, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	n := only(t, store, "u1")
	if n.DeletedAt == nil || !n.SeenAt.Equal(seenAt) || n.ReadAt == nil || n.ClosedAt == nil {
		t.Fatalf("close in trash: %+v", n)
	}
	// Restored, it is read and closed.
	if _, err := svc.Restore(ctx, caller("u1"), ids(id)); err != nil {
		t.Fatal(err)
	}
	n = only(t, store, "u1")
	if n.DeletedAt != nil || n.ReadAt == nil || n.ClosedAt == nil {
		t.Fatalf("restored: %+v", n)
	}
}

func TestSummaryExcludesTodoReminders(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, publication("k1", "u1"))
	todo := publication("k2", "u1")
	todo.TodoReminder = true
	mustPublish(t, svc, todo)
	summary, err := svc.Summary(ctx, caller("u1"))
	if err != nil || summary != (entity.Summary{Unseen: 1, Unread: 2, UnreadNonTodo: 1}) {
		t.Fatalf("summary: %+v %v", summary, err)
	}
	// Seeing the notifications empties Unseen only.
	if _, err := svc.MarkSeen(ctx, caller("u1"), math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	if summary, _ = svc.Summary(ctx, caller("u1")); summary != (entity.Summary{Unread: 2, UnreadNonTodo: 1}) {
		t.Fatalf("summary once seen: %+v", summary)
	}
	if other, _ := svc.Summary(ctx, caller("u2")); other != (entity.Summary{}) {
		t.Fatalf("other user's summary: %+v", other)
	}
}

func TestSummaryIsCapped(t *testing.T) {
	svc, _, _ := newService()
	for i := 0; i < entity.CountCap+5; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), "u1"))
	}
	summary, _ := svc.Summary(context.Background(), caller("u1"))
	if summary != (entity.Summary{Unseen: entity.CountCap, Unread: entity.CountCap, UnreadNonTodo: entity.CountCap}) {
		t.Fatalf("summary: %+v", summary)
	}
}

func publishN(t *testing.T, svc *service.Service, recipient string, n int) []uint64 {
	t.Helper()
	var out []uint64
	for i := 0; i < n; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), recipient))
	}
	for _, m := range svc.Store.(*memory.Store).All() {
		if m.RecipientID == recipient {
			out = append(out, m.ID)
		}
	}
	return out
}

func TestListPagesAndFilters(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	all := publishN(t, svc, "u1", 5)
	publishN(t, svc, "u2", 1)

	page, err := svc.List(ctx, caller("u1"), entity.ListQuery{Limit: 2})
	if err != nil || page.Total != 5 || len(page.Entries) != 2 || page.Entries[0].ID != all[4] || page.Next != all[3] {
		t.Fatalf("first page: %+v %v", page, err)
	}
	page, _ = svc.List(ctx, caller("u1"), entity.ListQuery{Limit: 2, Before: page.Next})
	if len(page.Entries) != 2 || page.Entries[0].ID != all[2] || page.Next != all[1] {
		t.Fatalf("second page: %+v", page)
	}
	page, _ = svc.List(ctx, caller("u1"), entity.ListQuery{Limit: 2, Before: page.Next})
	if len(page.Entries) != 1 || page.Entries[0].ID != all[0] || page.Next != 0 {
		t.Fatalf("last page: %+v", page)
	}

	if _, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(all[0])}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Delete(ctx, caller("u1"), ids(all[1])); err != nil {
		t.Fatal(err)
	}
	unread, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Filter: entity.FilterUnread})
	trash, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Filter: entity.FilterTrash})
	everything, _ := svc.List(ctx, caller("u1"), entity.ListQuery{})
	if unread.Total != 3 || trash.Total != 1 || trash.Entries[0].ID != all[1] || everything.Total != 4 {
		t.Fatalf("filters: unread %d, trash %d, all %d", unread.Total, trash.Total, everything.Total)
	}
}

// searchPublications are the notifications the search cases look through, by
// dedup key; the cases are the same for the in-memory and the MariaDB store.
func searchPublications() []entity.Publication {
	build := entity.Publication{Source: "vega-backend", Kind: "vega-backend.build_task.failed", DedupKey: "build",
		Params: map[string]string{"resource_name": "Part_Index", "catalog_name": "notify_demo"}, FallbackTitle: "Index build failed"}
	request := entity.Publication{Source: "bkn-safe", Kind: "bkn-safe.permission_request.created", DedupKey: "request",
		Params: map[string]string{"resource_name": "供应链 <演示>", "requester_name": "张三"}, FallbackTitle: "新的权限申请"}
	denied := entity.Publication{Source: "agent-retrieval", Kind: "agent-retrieval.object_type.access_denied", DedupKey: "denied",
		Params: map[string]string{"object_type_name": "100%_done"}, FallbackTitle: "Missing permission"}
	granted := entity.Publication{Source: "bkn-safe", Kind: "bkn-safe.permission_request.granted", DedupKey: "granted",
		FallbackTitle: "Request granted"}
	lines := entity.Publication{Source: "vega-backend", Kind: "vega-backend.build_task.failed", DedupKey: "lines",
		Params: map[string]string{"detail": "first row\nsecond row", "table": "orders"}, FallbackTitle: "Load stopped"}
	folding := entity.Publication{Source: "agent-retrieval", Kind: "agent-retrieval.object_type.access_denied", DedupKey: "folding",
		Params: map[string]string{"city": "İstanbul", "school": "École"}, FallbackTitle: "Moved to STRAẞE 5"}
	out := []entity.Publication{build, request, denied, granted, lines, folding}
	for i := range out {
		out[i].Recipients = []string{"u1"}
	}
	return out
}

var searchCases = []struct {
	name  string
	query entity.ListQuery
	want  string // dedup keys, newest first
}{
	{"param value, any case", entity.ListQuery{Keyword: "part_INDEX"}, "build"},
	{"underscore is literal", entity.ListQuery{Keyword: "t_i"}, "build"},
	{"underscore is not a wildcard", entity.ListQuery{Keyword: "tXi"}, ""},
	{"percent is literal", entity.ListQuery{Keyword: "100%_d"}, "denied"},
	{"percent is not a wildcard", entity.ListQuery{Keyword: "1%e"}, ""},
	{"characters JSON escapes", entity.ListQuery{Keyword: "<演示>"}, "request"},
	{"Chinese name", entity.ListQuery{Keyword: "张三"}, "request"},
	{"fallback title without params", entity.ListQuery{Keyword: "GRANTED"}, "granted"},
	{"title in one, param in another", entity.ListQuery{Keyword: "in"}, "denied,build"},
	{"param keys are not searched", entity.ListQuery{Keyword: "resource_name"}, ""},
	{"not across two values", entity.ListQuery{Keyword: `", "`}, ""},
	{"source", entity.ListQuery{Source: "bkn-safe"}, "granted,request"},
	{"source and keyword", entity.ListQuery{Source: "bkn-safe", Keyword: "张三"}, "request"},
	{"unknown source", entity.ListQuery{Source: "nobody"}, ""},
	{"keyword trimmed", entity.ListQuery{Keyword: "  张三 "}, "request"},
	{"not the comma between values", entity.ListQuery{Keyword: ","}, ""},
	{"not the opening bracket", entity.ListQuery{Keyword: "["}, ""},
	{"not the closing bracket", entity.ListQuery{Keyword: "]"}, ""},
	{"not the JSON escape of <", entity.ListQuery{Keyword: "u003c"}, ""},
	{"newline in a value", entity.ListQuery{Keyword: "ROW\nsecond"}, "lines"},
	{"not the JSON escape of a newline", entity.ListQuery{Keyword: "nsecond"}, ""},
	{"not the escaped newline typed out", entity.ListQuery{Keyword: `row\nsecond`}, ""},
	{"newline the value does not have", entity.ListQuery{Keyword: "first\nrow"}, ""},
	{"dotted capital I lowers to i", entity.ListQuery{Keyword: "istanbul"}, "folding"},
	{"capital sharp s lowers to ß", entity.ListQuery{Keyword: "straße"}, "folding"},
	{"accented capital", entity.ListQuery{Keyword: "ÉCOLE"}, "folding"},
	{"accents count", entity.ListQuery{Keyword: "ecole"}, ""},
}

func keysOf(entries []entity.Notification) string {
	keys := make([]string, 0, len(entries))
	for _, n := range entries {
		keys = append(keys, n.DedupKey)
	}
	return strings.Join(keys, ",")
}

func TestListSearch(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	for _, p := range searchPublications() {
		mustPublish(t, svc, p)
	}
	other := searchPublications()[1]
	other.DedupKey, other.Recipients = "other-user", []string{"u2"}
	mustPublish(t, svc, other)
	for _, c := range searchCases {
		t.Run(c.name, func(t *testing.T) {
			page, err := svc.List(ctx, caller("u1"), c.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := keysOf(page.Entries); got != c.want || page.Total != len(page.Entries) {
				t.Fatalf("got %q (total %d), want %q", got, page.Total, c.want)
			}
		})
	}
	first, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Keyword: "in", Limit: 1})
	second, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Keyword: "in", Limit: 1, Before: first.Next})
	if keysOf(first.Entries) != "denied" || first.Total != 2 || keysOf(second.Entries) != "build" || second.Next != 0 {
		t.Fatalf("search pages: %q (total %d), then %q (next %d)", keysOf(first.Entries), first.Total, keysOf(second.Entries), second.Next)
	}
	request, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Keyword: "张三"})
	if _, err := svc.Delete(ctx, caller("u1"), []uint64{request.Entries[0].ID}); err != nil {
		t.Fatal(err)
	}
	inbox, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Keyword: "张三"})
	trash, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Filter: entity.FilterTrash, Keyword: "张三"})
	if keysOf(inbox.Entries) != "" || keysOf(trash.Entries) != "request" {
		t.Fatalf("search with filters: inbox %q, trash %q", keysOf(inbox.Entries), keysOf(trash.Entries))
	}
}

func TestListRejectsBadQuery(t *testing.T) {
	svc, _, _ := newService()
	for _, q := range []entity.ListQuery{{Filter: "closed"}, {Limit: -1}, {Limit: entity.MaxPageLimit + 1},
		{Keyword: strings.Repeat("长", entity.MaxKeyword+1)}, {Source: "Vega"}, {Source: strings.Repeat("a", entity.MaxSource+1)}} {
		if _, err := svc.List(context.Background(), caller("u1"), q); err == nil {
			t.Errorf("%+v accepted", q)
		}
	}
	if _, err := svc.List(context.Background(), caller("u1"), entity.ListQuery{Keyword: strings.Repeat("长", entity.MaxKeyword)}); err != nil {
		t.Errorf("a keyword of %d characters: %v", entity.MaxKeyword, err)
	}
	var invalid *entity.ValidationError
	_, err := svc.List(context.Background(), caller("u1"), entity.ListQuery{Keyword: "订\xff"})
	if !errors.As(err, &invalid) || invalid.Field != "q" || invalid.Reason != entity.ReasonCharset {
		t.Errorf("a keyword that is not UTF-8: %v", err)
	}
}

func TestMarkSeenUpToID(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	all := publishN(t, svc, "u1", 3)
	c.add(time.Minute)
	changed, err := svc.MarkSeen(ctx, caller("u1"), all[1])
	if err != nil || changed != 2 {
		t.Fatalf("mark seen: %d %v", changed, err)
	}
	if n, _ := store.Notification(all[2]); n.SeenAt != nil {
		t.Fatal("a notification above until_id was marked seen")
	}
	if n, _ := store.Notification(all[0]); n.ReadAt != nil {
		t.Fatal("seen marked the notification read")
	}
	if _, err := svc.MarkSeen(ctx, caller("u1"), 0); err == nil {
		t.Fatal("until_id 0 accepted")
	}
}

func TestReadUnreadAndSkips(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	all := publishN(t, svc, "u1", 4)
	c.add(time.Minute)

	// Read marks seen as well; a second read changes nothing.
	if changed, _ := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(all[0])}); changed != 1 {
		t.Fatalf("read changed %d", changed)
	}
	if n, _ := store.Notification(all[0]); n.SeenAt == nil || n.ReadAt == nil {
		t.Fatalf("read: %+v", n)
	}
	if changed, _ := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(all[0])}); changed != 0 {
		t.Fatal("reading twice counted")
	}
	// Unread keeps seen and so does not bring the notification back to the bell.
	if changed, _ := svc.MarkUnread(ctx, caller("u1"), ids(all[0])); changed != 1 {
		t.Fatal("unread changed nothing")
	}
	if n, _ := store.Notification(all[0]); n.SeenAt == nil || n.ReadAt != nil {
		t.Fatalf("unread: %+v", n)
	}
	// Another user's ids are skipped.
	if changed, _ := svc.MarkRead(ctx, caller("u2"), entity.Selection{IDs: ids(all[1])}); changed != 0 {
		t.Fatal("another user marked u1's notification read")
	}
	// Trash: cannot be read or unread.
	if _, err := svc.Delete(ctx, caller("u1"), ids(all[1])); err != nil {
		t.Fatal(err)
	}
	if changed, _ := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(all[1])}); changed != 0 {
		t.Fatal("read a notification in the trash")
	}
	// Closed: cannot be unread.
	mustPublish(t, svc, publication("closed", "u1"))
	if _, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "closed"}); err != nil {
		t.Fatal(err)
	}
	var closedID uint64
	for _, n := range store.All() {
		if n.DedupKey == "closed" {
			closedID = n.ID
		}
	}
	if changed, _ := svc.MarkUnread(ctx, caller("u1"), ids(closedID)); changed != 0 {
		t.Fatal("a closed notification was marked unread")
	}
	// All up to an id, trash skipped.
	changed, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: all[2]})
	if err != nil || changed != 2 {
		t.Fatalf("read all up to %d: %d %v", all[2], changed, err)
	}
	if n, _ := store.Notification(all[3]); n.ReadAt != nil {
		t.Fatal("read all passed until_id")
	}
	if _, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true}); err == nil {
		t.Fatal("read all without until_id accepted")
	}
}

func TestDeleteRestorePurge(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	all := publishN(t, svc, "u1", 3)

	c.add(days(80))
	deletedAt := c.now
	if changed, _ := svc.Delete(ctx, caller("u1"), ids(all[0], all[1])); changed != 2 {
		t.Fatal("delete changed less than 2")
	}
	n, _ := store.Notification(all[0])
	if n.SeenAt == nil || n.ExpireAt != deletedAt.Add(service.DefaultTrashRetention) {
		t.Fatalf("deleted: %+v", n)
	}
	// Deleting again does not move the expiry.
	c.add(days(1))
	if changed, _ := svc.Delete(ctx, caller("u1"), ids(all[0])); changed != 0 {
		t.Fatal("deleting twice counted")
	}
	if again, _ := store.Notification(all[0]); again.ExpireAt != n.ExpireAt {
		t.Fatal("deleting twice moved the expiry")
	}
	// Restore keeps it at least the trash retention from now: 81 days after
	// creation the original 90 days leave 9, so it moves to now + 30 days.
	if changed, _ := svc.Restore(ctx, caller("u1"), ids(all[0], all[2])); changed != 1 {
		t.Fatal("restore did not skip the notification outside the trash")
	}
	restored, _ := store.Notification(all[0])
	if restored.DeletedAt != nil || restored.ExpireAt != c.now.Add(service.DefaultTrashRetention) {
		t.Fatalf("restored: %+v", restored)
	}
	// Republishing a key whose notification is in the trash neither restores it
	// nor writes another.
	inTrash, _ := store.Notification(all[1])
	p := publication(inTrash.DedupKey, "u1")
	if got := mustPublish(t, svc, p); got.Created != 0 {
		t.Fatal("republish wrote a row for a notification in the trash")
	}
	if n, _ := store.Notification(all[1]); n.DeletedAt == nil {
		t.Fatal("republish restored a notification")
	}
	// Purge skips notifications outside the trash; purge all empties the trash.
	if changed, _ := svc.Purge(ctx, caller("u1"), entity.Selection{IDs: ids(all[2])}); changed != 0 {
		t.Fatal("purged a notification outside the trash")
	}
	if changed, _ := svc.Purge(ctx, caller("u1"), entity.Selection{All: true}); changed != 1 {
		t.Fatal("purge all did not empty the trash")
	}
	if _, err := svc.Purge(ctx, caller("u1"), entity.Selection{All: true, UntilID: 5}); err == nil {
		t.Fatal("purge all with until_id accepted")
	}
	if len(store.All()) != 2 {
		t.Fatalf("%d notifications left", len(store.All()))
	}
}

func TestRestoreKeepsOriginalExpiryWhenLater(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	id := publishN(t, svc, "u1", 1)[0]
	c.add(days(10))
	if _, err := svc.Delete(ctx, caller("u1"), ids(id)); err != nil {
		t.Fatal(err)
	}
	c.add(days(1))
	if _, err := svc.Restore(ctx, caller("u1"), ids(id)); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.Notification(id); n.ExpireAt != t0.Add(service.DefaultRetention) {
		t.Fatalf("expiry %v, want creation plus retention", n.ExpireAt)
	}
}

func TestBatchLimits(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	tooMany := make([]uint64, entity.MaxBatchIDs+1)
	for i := range tooMany {
		tooMany[i] = uint64(i + 1)
	}
	checks := map[string]error{}
	_, checks["read none"] = svc.MarkRead(ctx, caller("u1"), entity.Selection{})
	_, checks["read too many"] = svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: tooMany})
	_, checks["read all and ids"] = svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: 1, IDs: ids(1)})
	_, checks["unread none"] = svc.MarkUnread(ctx, caller("u1"), nil)
	_, checks["delete too many"] = svc.Delete(ctx, caller("u1"), tooMany)
	_, checks["restore none"] = svc.Restore(ctx, caller("u1"), nil)
	_, checks["purge none"] = svc.Purge(ctx, caller("u1"), entity.Selection{})
	for name, err := range checks {
		var verr *entity.ValidationError
		if !errors.As(err, &verr) {
			t.Errorf("%s: want a validation error, got %v", name, err)
		}
	}
}

func TestCleanExpired(t *testing.T) {
	svc, store, c := newService()
	svc.CleanBatch = 2
	ctx := context.Background()
	all := publishN(t, svc, "u1", 5)
	c.add(days(70))
	if _, err := svc.Delete(ctx, caller("u1"), ids(all[0])); err != nil {
		t.Fatal(err)
	}
	// 95 days after creation: four notifications past 90 days; the deleted one
	// stays until 30 days after deletion (day 100).
	c.add(days(25))
	result, err := svc.CleanExpired(ctx)
	if err != nil || result.Notifications != 4 || result.Keys != 5 {
		t.Fatalf("clean: %+v %v", result, err)
	}
	if left := store.All(); len(left) != 1 || left[0].ID != all[0] {
		t.Fatalf("left: %+v", left)
	}
	c.add(days(6))
	if result, _ = svc.CleanExpired(ctx); result.Notifications != 1 {
		t.Fatalf("second clean: %+v", result)
	}
}

func TestCleanExpiredStopsOnCancel(t *testing.T) {
	svc, _, c := newService()
	svc.CleanBatch = 1
	svc.CleanPause = time.Hour
	publishN(t, svc, "u1", 3)
	c.add(days(91))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := svc.CleanExpired(ctx)
	if !errors.Is(err, context.Canceled) || result.Notifications != 1 {
		t.Fatalf("clean after cancel: %+v %v", result, err)
	}
}

type verifier struct {
	caller entity.Caller
	err    error
	calls  int
}

func (v *verifier) Verify(context.Context, string) (entity.Caller, error) {
	v.calls++
	return v.caller, v.err
}

func TestIdentify(t *testing.T) {
	plain := &verifier{caller: entity.Caller{AccountID: "u1"}}
	cached := &verifier{caller: entity.Caller{AccountID: "u1"}}
	svc := &service.Service{Verifier: plain, CachedVerifier: cached}
	ctx := context.Background()
	if _, err := svc.Identify(ctx, "", false); !errors.Is(err, entity.ErrUnauthenticated) {
		t.Fatalf("empty token: %v", err)
	}
	if got, err := svc.Identify(ctx, "t", true); err != nil || got.AccountID != "u1" || cached.calls != 1 || plain.calls != 0 {
		t.Fatalf("cached identify: %+v %v", got, err)
	}
	if _, err := svc.Identify(ctx, "t", false); err != nil || plain.calls != 1 {
		t.Fatalf("plain identify: %v", err)
	}
	plain.caller = entity.Caller{}
	if _, err := svc.Identify(ctx, "t", false); !errors.Is(err, entity.ErrUnauthenticated) {
		t.Fatalf("token without subject: %v", err)
	}
}
