// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
)

// occurrence is one run of the same failing task: a new dedup key, params
// and link fragment each time, the same title and link otherwise.
func occurrence(run string, recipients ...string) entity.Publication {
	p := publication("task-7:failed:"+run, recipients...)
	p.Link = "/task-management?tab=index-build&task_id=7#run-" + run
	p.Params = map[string]string{"task_name": "orders", "run": run}
	return p
}

// visible lists a recipient's inbox (all view), newest first.
func visible(t *testing.T, svc *service.Service, recipient string) []entity.Notification {
	t.Helper()
	page, err := svc.List(context.Background(), caller(recipient), entity.ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != len(page.Entries) {
		t.Fatalf("total %d, %d entries", page.Total, len(page.Entries))
	}
	return page.Entries
}

func counts(t *testing.T, svc *service.Service, recipient string) entity.Summary {
	t.Helper()
	summary, err := svc.Summary(context.Background(), caller(recipient))
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func repeatCounts(entries []entity.Notification) []int {
	out := make([]int, len(entries))
	for i, n := range entries {
		out[i] = n.RepeatCount
	}
	return out
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRepeatsMergeIntoOneVisibleNotification(t *testing.T) {
	svc, store, c := newService()
	for _, run := range []string{"r1", "r2", "r3"} {
		if got := mustPublish(t, svc, occurrence(run, "u1")); got.Created != 1 {
			t.Fatalf("publish %s: %+v", run, got)
		}
		c.add(5 * time.Minute)
	}
	entries := visible(t, svc, "u1")
	if len(entries) != 1 {
		t.Fatalf("visible: %+v", entries)
	}
	head := entries[0]
	if head.RepeatCount != 3 || head.Params["run"] != "r3" || head.DedupKey != "task-7:failed:r3" || head.SeenAt != nil {
		t.Fatalf("head: %+v", head)
	}
	if summary := counts(t, svc, "u1"); summary != (entity.Summary{Unseen: 1, Unread: 1, UnreadNonTodo: 1}) {
		t.Fatalf("summary: %+v", summary)
	}
	// Every occurrence is still its own row; the older ones point at the
	// one that replaced them.
	all := store.All()
	if len(all) != 3 || all[0].SupersededBy != all[1].ID || all[1].SupersededBy != all[2].ID || all[2].SupersededBy != 0 {
		t.Fatalf("rows: %+v", all)
	}
	if !sameInts(repeatCounts(all), []int{1, 2, 3}) {
		t.Fatalf("repeat counts: %v", repeatCounts(all))
	}
}

func TestWhatDoesNotMerge(t *testing.T) {
	cases := []struct {
		name   string
		change func(*entity.Publication)
	}{
		{"another kind", func(p *entity.Publication) { p.Kind = "vega-backend.build_task.completed" }},
		{"another source", func(p *entity.Publication) { p.Source, p.Kind = "bkn-safe", "bkn-safe.build_task.failed" }},
		{"another title", func(p *entity.Publication) { p.FallbackTitle = "Index build failed: customers" }},
		{"another link path", func(p *entity.Publication) { p.Link = "/task-management/x?tab=index-build&task_id=7" }},
		{"another link query", func(p *entity.Publication) { p.Link = "/task-management?tab=index-build&task_id=8" }},
		{"the query in another order", func(p *entity.Publication) { p.Link = "/task-management?task_id=7&tab=index-build" }},
		{"no link", func(p *entity.Publication) { p.Link = "" }},
		{"a todo reminder", func(p *entity.Publication) { p.TodoReminder = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _ := newService()
			mustPublish(t, svc, occurrence("r1", "u1"))
			p := occurrence("r2", "u1")
			tc.change(&p)
			mustPublish(t, svc, p)
			if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{1, 1}) {
				t.Fatalf("visible repeat counts: %v", got)
			}
		})
	}
}

func TestTodoReminderIsNeverMergedInto(t *testing.T) {
	svc, _, _ := newService()
	p := occurrence("r1", "u1")
	p.TodoReminder = true
	mustPublish(t, svc, p)
	mustPublish(t, svc, occurrence("r2", "u1"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{1, 1}) {
		t.Fatalf("visible repeat counts: %v", got)
	}
}

func TestReadOrDeleteStartsANewCount(t *testing.T) {
	ctx := context.Background()
	steps := []struct {
		name string
		end  func(svc *service.Service, id uint64) error
	}{
		{"read", func(svc *service.Service, id uint64) error {
			_, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(id)})
			return err
		}},
		{"read all", func(svc *service.Service, id uint64) error {
			_, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: id})
			return err
		}},
		{"delete", func(svc *service.Service, id uint64) error {
			_, err := svc.Delete(ctx, caller("u1"), ids(id))
			return err
		}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			svc, _, _ := newService()
			mustPublish(t, svc, occurrence("r1", "u1"))
			mustPublish(t, svc, occurrence("r2", "u1"))
			head := visible(t, svc, "u1")[0]
			if err := step.end(svc, head.ID); err != nil {
				t.Fatal(err)
			}
			mustPublish(t, svc, occurrence("r3", "u1"))
			mustPublish(t, svc, occurrence("r4", "u1"))
			entries := visible(t, svc, "u1")
			if entries[0].RepeatCount != 2 || entries[0].Params["run"] != "r4" {
				t.Fatalf("new chain: %+v", entries[0])
			}
			if step.name != "delete" && (len(entries) != 2 || entries[1].ID != head.ID || entries[1].RepeatCount != 2) {
				t.Fatalf("the read chain is no longer visible as it was: %+v", entries)
			}
			if summary := counts(t, svc, "u1"); summary != (entity.Summary{Unseen: 1, Unread: 1, UnreadNonTodo: 1}) {
				t.Fatalf("summary: %+v", summary)
			}
		})
	}
}

func TestSeenDoesNotEndTheCount(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	head := visible(t, svc, "u1")[0]
	if _, err := svc.MarkSeen(ctx, caller("u1"), head.ID); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("r2", "u1"))
	entries := visible(t, svc, "u1")
	if len(entries) != 1 || entries[0].RepeatCount != 2 || entries[0].SeenAt != nil {
		t.Fatalf("after seen: %+v", entries)
	}
	if summary := counts(t, svc, "u1"); summary.Unseen != 1 {
		t.Fatalf("the bell does not light again: %+v", summary)
	}
}

func TestMarkUnreadResumesTheCount(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	head := visible(t, svc, "u1")[0]
	if _, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(head.ID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MarkUnread(ctx, caller("u1"), ids(head.ID)); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("r2", "u1"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{2}) {
		t.Fatalf("visible repeat counts: %v", got)
	}
}

func TestEachRecipientCountsOnItsOwn(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1", "u2"))
	if _, err := svc.MarkRead(ctx, caller("u2"), entity.Selection{All: true, UntilID: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("r2", "u1", "u2", "u3"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{2}) {
		t.Fatalf("u1: %v", got)
	}
	if got := repeatCounts(visible(t, svc, "u2")); !sameInts(got, []int{1, 1}) {
		t.Fatalf("u2: %v", got)
	}
	if got := repeatCounts(visible(t, svc, "u3")); !sameInts(got, []int{1}) {
		t.Fatalf("u3: %v", got)
	}
}

func TestRepublishedKeyIsStillADuplicate(t *testing.T) {
	svc, store, _ := newService()
	mustPublish(t, svc, occurrence("r1", "u1"))
	mustPublish(t, svc, occurrence("r2", "u1"))
	// r1 is hidden; publishing it again must not bring it back or count.
	if got := mustPublish(t, svc, occurrence("r1", "u1")); got != (entity.PublishResult{Duplicates: 1}) {
		t.Fatalf("republish of a hidden key: %+v", got)
	}
	if got := mustPublish(t, svc, occurrence("r2", "u1")); got != (entity.PublishResult{Duplicates: 1}) {
		t.Fatalf("republish of the visible key: %+v", got)
	}
	if len(store.All()) != 2 {
		t.Fatalf("rows: %+v", store.All())
	}
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{2}) {
		t.Fatalf("visible repeat counts: %v", got)
	}
}

func TestHiddenNotificationsAreLeftOut(t *testing.T) {
	svc, store, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	mustPublish(t, svc, occurrence("r2", "u1"))
	hidden, head := store.All()[0], store.All()[1]

	for _, q := range []entity.ListQuery{
		{Filter: entity.FilterUnread, Limit: 10},
		{Filter: entity.FilterAll, Limit: 10, Keyword: "orders"},
		{Filter: entity.FilterAll, Limit: 10, Source: "vega-backend"},
	} {
		page, err := svc.List(ctx, caller("u1"), q)
		if err != nil || page.Total != 1 || len(page.Entries) != 1 || page.Entries[0].ID != head.ID {
			t.Fatalf("list %+v: %+v %v", q, page, err)
		}
	}
	// A keyword only the hidden occurrence has finds nothing.
	if page, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Limit: 10, Keyword: "r1"}); page.Total != 0 {
		t.Fatalf("search found a hidden notification: %+v", page)
	}

	// Operations by id leave a hidden notification alone: a client that still
	// shows it acts on nothing, and the newer occurrence stays unread.
	if n, _ := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(hidden.ID)}); n != 0 {
		t.Fatalf("read a hidden notification: %d", n)
	}
	if n, _ := svc.Delete(ctx, caller("u1"), ids(hidden.ID)); n != 0 {
		t.Fatalf("deleted a hidden notification: %d", n)
	}
	if n, _ := svc.MarkSeen(ctx, caller("u1"), head.ID); n != 1 {
		t.Fatalf("mark seen changed %d, want only the visible one", n)
	}
	if n, _ := svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: head.ID}); n != 1 {
		t.Fatalf("read all changed %d, want only the visible one", n)
	}
	if got, _ := store.Notification(hidden.ID); got.ReadAt != nil || got.SeenAt != nil || got.DeletedAt != nil || got.SupersededBy != head.ID {
		t.Fatalf("hidden notification changed: %+v", got)
	}
}

func TestDeleteRestoreAndPurgeOfTheVisibleOne(t *testing.T) {
	svc, store, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	mustPublish(t, svc, occurrence("r2", "u1"))
	hidden, head := store.All()[0], store.All()[1]

	if n, _ := svc.Delete(ctx, caller("u1"), ids(head.ID)); n != 1 {
		t.Fatalf("delete changed %d", n)
	}
	trash, _ := svc.List(ctx, caller("u1"), entity.ListQuery{Filter: entity.FilterTrash, Limit: 10})
	if trash.Total != 1 || trash.Entries[0].ID != head.ID || trash.Entries[0].RepeatCount != 2 {
		t.Fatalf("trash: %+v", trash)
	}
	if len(visible(t, svc, "u1")) != 0 {
		t.Fatal("deleting the visible one brought back the hidden one")
	}
	// Restored, it comes back with its count and takes repeats again.
	if n, _ := svc.Restore(ctx, caller("u1"), ids(head.ID)); n != 1 {
		t.Fatalf("restore changed %d", n)
	}
	mustPublish(t, svc, occurrence("r3", "u1"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{3}) {
		t.Fatalf("after restore: %v", got)
	}
	newest := visible(t, svc, "u1")[0]

	// Purged for good, the visible one leaves the hidden ones hidden, and the
	// next occurrence starts a new count.
	if _, err := svc.Delete(ctx, caller("u1"), ids(newest.ID)); err != nil {
		t.Fatal(err)
	}
	if n, _ := svc.Purge(ctx, caller("u1"), entity.Selection{All: true}); n != 1 {
		t.Fatalf("purge removed %d", n)
	}
	if len(visible(t, svc, "u1")) != 0 {
		t.Fatal("purging the visible one brought back a hidden one")
	}
	if got, ok := store.Notification(hidden.ID); !ok || got.SupersededBy == 0 {
		t.Fatalf("hidden notification: %+v %v", got, ok)
	}
	mustPublish(t, svc, occurrence("r4", "u1"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{1}) {
		t.Fatalf("after purge: %v", got)
	}
}

func TestRestoredOlderChainStaysBesideTheNewOne(t *testing.T) {
	svc, _, _ := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	old := visible(t, svc, "u1")[0]
	if _, err := svc.Delete(ctx, caller("u1"), ids(old.ID)); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("r2", "u1"))
	if _, err := svc.Restore(ctx, caller("u1"), ids(old.ID)); err != nil {
		t.Fatal(err)
	}
	// The newest of the merge key is r2's; r3 merges into it, not into the
	// restored r1.
	mustPublish(t, svc, occurrence("r3", "u1"))
	entries := visible(t, svc, "u1")
	if len(entries) != 2 || entries[0].RepeatCount != 2 || entries[1].ID != old.ID || entries[1].RepeatCount != 1 {
		t.Fatalf("visible: %+v", entries)
	}
}

func TestCloseOfHiddenAndVisibleKeys(t *testing.T) {
	ctx := context.Background()
	closeKey := func(t *testing.T, svc *service.Service, run string) int64 {
		t.Helper()
		n, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "task-7:failed:" + run})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	t.Run("hidden key", func(t *testing.T) {
		svc, store, _ := newService()
		mustPublish(t, svc, occurrence("r1", "u1"))
		mustPublish(t, svc, occurrence("r2", "u1"))
		if n := closeKey(t, svc, "r1"); n != 1 {
			t.Fatalf("close changed %d", n)
		}
		if got, _ := store.Notification(store.All()[0].ID); got.ClosedAt == nil || got.SupersededBy == 0 {
			t.Fatalf("closed hidden notification: %+v", got)
		}
		// The later occurrence is not closed and still takes repeats.
		entries := visible(t, svc, "u1")
		if len(entries) != 1 || entries[0].ClosedAt != nil || entries[0].ReadAt != nil {
			t.Fatalf("visible: %+v", entries)
		}
		mustPublish(t, svc, occurrence("r3", "u1"))
		if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{3}) {
			t.Fatalf("after closing a hidden key: %v", got)
		}
	})
	t.Run("visible key", func(t *testing.T) {
		svc, _, _ := newService()
		mustPublish(t, svc, occurrence("r1", "u1"))
		mustPublish(t, svc, occurrence("r2", "u1"))
		if n := closeKey(t, svc, "r2"); n != 1 {
			t.Fatalf("close changed %d", n)
		}
		entries := visible(t, svc, "u1")
		if len(entries) != 1 || entries[0].ClosedAt == nil || entries[0].ReadAt == nil || entries[0].RepeatCount != 2 {
			t.Fatalf("visible: %+v", entries)
		}
		mustPublish(t, svc, occurrence("r3", "u1"))
		if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{1, 2}) {
			t.Fatalf("after closing the visible key: %v", got)
		}
	})
	t.Run("publication of a closed key", func(t *testing.T) {
		svc, _, _ := newService()
		mustPublish(t, svc, occurrence("r1", "u1"))
		closeKey(t, svc, "r2")
		mustPublish(t, svc, occurrence("r2", "u1"))
		// Written closed and read, it does not hide the unread r1.
		entries := visible(t, svc, "u1")
		if len(entries) != 2 || entries[0].ClosedAt == nil || entries[0].RepeatCount != 1 || entries[1].ReadAt != nil {
			t.Fatalf("visible: %+v", entries)
		}
		if summary := counts(t, svc, "u1"); summary.Unread != 1 {
			t.Fatalf("summary: %+v", summary)
		}
		// Nor does it break the count: the next occurrence still merges
		// with the unread r1, leaving one unread notification.
		mustPublish(t, svc, occurrence("r3", "u1"))
		entries = visible(t, svc, "u1")
		if got := repeatCounts(entries); !sameInts(got, []int{2, 1}) {
			t.Fatalf("after the closed publication: %v", got)
		}
		if summary := counts(t, svc, "u1"); summary.Unread != 1 {
			t.Fatalf("summary after r3: %+v", summary)
		}
	})
}

func TestHiddenRowsExpireOnTheirOwn(t *testing.T) {
	svc, store, c := newService()
	ctx := context.Background()
	mustPublish(t, svc, occurrence("r1", "u1"))
	c.add(days(10))
	mustPublish(t, svc, occurrence("r2", "u1"))
	c.add(days(81))
	result, err := svc.CleanExpired(ctx)
	if err != nil || result.Notifications != 1 {
		t.Fatalf("clean: %+v %v", result, err)
	}
	left := store.All()
	if len(left) != 1 || left[0].Params["run"] != "r2" || left[0].RepeatCount != 2 {
		t.Fatalf("left: %+v", left)
	}
	// The dangling superseded_by of nothing does not matter: the visible one
	// still takes repeats.
	mustPublish(t, svc, occurrence("r3", "u1"))
	if got := repeatCounts(visible(t, svc, "u1")); !sameInts(got, []int{3}) {
		t.Fatalf("after clean: %v", got)
	}
}
