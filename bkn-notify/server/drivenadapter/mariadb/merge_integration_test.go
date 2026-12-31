// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

//go:build integration

package mariadb_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/mariadb"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// occurrence is one failure of the same scheduled task: a new dedup key,
// params and link fragment each time, the same title and link otherwise.
func occurrence(run string, recipients ...string) entity.Publication {
	return entity.Publication{
		Source:        "vega-backend",
		Kind:          "vega-backend.build_task.failed",
		DedupKey:      "task-7:failed:" + run,
		Recipients:    recipients,
		Params:        map[string]string{"task_name": "nightly", "run": run},
		FallbackTitle: "索引构建任务失败：nightly",
		Link:          "/task-management?tab=index-build&task_id=task-7#run-" + run,
	}
}

type row struct {
	id, supersededBy uint64
	repeatCount      int
	dedupKey         string
	read, deleted    bool
}

// rows returns a recipient's rows of the occurrence merge key, oldest first.
func rows(t *testing.T, db *sql.DB, recipient string) []row {
	t.Helper()
	result, err := db.Query(`SELECT id, COALESCE(superseded_by, 0), repeat_count, dedup_key, read_at IS NOT NULL,
		deleted_at IS NOT NULL FROM bkn_notify_notification WHERE recipient_id = ? AND merge_key = ? ORDER BY id`,
		recipient, entity.MergeKey(occurrence("x")))
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	var out []row
	for result.Next() {
		var r row
		if err := result.Scan(&r.id, &r.supersededBy, &r.repeatCount, &r.dedupKey, &r.read, &r.deleted); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func visibleCounts(t *testing.T, svc *service.Service, recipient string) string {
	t.Helper()
	page := list(t, svc, recipient, entity.ListQuery{Limit: 100})
	if page.Total != len(page.Entries) {
		t.Fatalf("total %d, %d entries", page.Total, len(page.Entries))
	}
	out := make([]int, len(page.Entries))
	for i, n := range page.Entries {
		out[i] = n.RepeatCount
	}
	return fmt.Sprint(out)
}

func TestRepeatsMerge(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	for _, run := range []string{"1", "2", "3"} {
		if got := mustPublish(t, svc, occurrence(run, "u1", "u2")); got.Created != 2 {
			t.Fatalf("publish %s: %+v", run, got)
		}
	}
	page := list(t, svc, "u1", entity.ListQuery{})
	if page.Total != 1 || page.Entries[0].RepeatCount != 3 || page.Entries[0].Params["run"] != "3" ||
		page.Entries[0].MergeKey == "" || page.Entries[0].SupersededBy != 0 {
		t.Fatalf("u1: %+v", page)
	}
	got := rows(t, db, "u1")
	if len(got) != 3 || got[0].supersededBy != got[1].id || got[1].supersededBy != got[2].id || got[2].supersededBy != 0 ||
		got[0].repeatCount != 1 || got[1].repeatCount != 2 {
		t.Fatalf("u1 rows: %+v", got)
	}
	summary, err := svc.Summary(ctx, caller("u1"))
	if err != nil || summary != (entity.Summary{Unseen: 1, Unread: 1, UnreadNonTodo: 1}) {
		t.Fatalf("summary: %+v %v", summary, err)
	}
	// Search, filters and the source filter see only the visible one.
	for _, q := range []entity.ListQuery{
		{Filter: entity.FilterUnread}, {Keyword: "nightly"}, {Source: "vega-backend"}, {Keyword: "索引构建任务失败"},
	} {
		if page := list(t, svc, "u1", q); page.Total != 1 || len(page.Entries) != 1 {
			t.Fatalf("list %+v: %+v", q, page)
		}
	}
	// "1" is only in the oldest one's run param and dedup key.
	if page := list(t, svc, "u1", entity.ListQuery{Keyword: "1"}); page.Total != 0 {
		t.Fatalf("search found a hidden notification: %+v", page)
	}

	// Operations leave the hidden ones alone.
	hidden := got[0].id
	expect := func(name string, n int64, err error, want int64) {
		t.Helper()
		if err != nil || n != want {
			t.Fatalf("%s: changed %d (%v), want %d", name, n, err, want)
		}
	}
	n, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: []uint64{hidden}})
	expect("read a hidden one", n, err, 0)
	n, err = svc.Delete(ctx, caller("u1"), []uint64{hidden})
	expect("delete a hidden one", n, err, 0)
	n, err = svc.MarkSeen(ctx, caller("u1"), got[2].id)
	expect("seen", n, err, 1)
	n, err = svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: got[2].id})
	expect("read all", n, err, 1)
	for _, r := range rows(t, db, "u1")[:2] {
		if r.read || r.deleted || r.supersededBy == 0 {
			t.Fatalf("hidden row changed: %+v", r)
		}
	}
	// u2 was left alone.
	if counts := visibleCounts(t, svc, "u2"); counts != "[3]" {
		t.Fatalf("u2: %s", counts)
	}
}

func TestReadOrDeleteStartsANewChain(t *testing.T) {
	svc, _, _, _ := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, occurrence("1", "u1", "u2"))
	mustPublish(t, svc, occurrence("2", "u1", "u2"))
	read := list(t, svc, "u1", entity.ListQuery{}).Entries[0].ID
	if _, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: []uint64{read}}); err != nil {
		t.Fatal(err)
	}
	deleted := list(t, svc, "u2", entity.ListQuery{}).Entries[0].ID
	if _, err := svc.Delete(ctx, caller("u2"), []uint64{deleted}); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("3", "u1", "u2"))
	mustPublish(t, svc, occurrence("4", "u1", "u2"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[2 2]" {
		t.Fatalf("u1: %s", counts)
	}
	if counts := visibleCounts(t, svc, "u2"); counts != "[2]" {
		t.Fatalf("u2: %s", counts)
	}
	trash := list(t, svc, "u2", entity.ListQuery{Filter: entity.FilterTrash})
	if trash.Total != 1 || trash.Entries[0].ID != deleted || trash.Entries[0].RepeatCount != 2 {
		t.Fatalf("u2 trash: %+v", trash)
	}
	summary, _ := svc.Summary(ctx, caller("u1"))
	if summary != (entity.Summary{Unseen: 1, Unread: 1, UnreadNonTodo: 1}) {
		t.Fatalf("u1 summary: %+v", summary)
	}
	// Restored, the older chain stays beside the newer one, which takes the
	// next repeat.
	if _, err := svc.Restore(ctx, caller("u2"), []uint64{deleted}); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, svc, occurrence("5", "u2"))
	if counts := visibleCounts(t, svc, "u2"); counts != "[3 2]" {
		t.Fatalf("u2 after restore: %s", counts)
	}
}

func TestDifferentTitlesOrLinksDoNotMerge(t *testing.T) {
	svc, _, _, _ := newService(t)
	mustPublish(t, svc, occurrence("1", "u1"))
	other := occurrence("2", "u1")
	other.FallbackTitle = "索引构建任务失败：weekly"
	mustPublish(t, svc, other)
	other = occurrence("3", "u1")
	other.Link = "/task-management?tab=index-build&task_id=task-8"
	mustPublish(t, svc, other)
	todo := occurrence("4", "u1")
	todo.TodoReminder = true
	mustPublish(t, svc, todo)
	mustPublish(t, svc, occurrence("5", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[2 1 1 1]" {
		t.Fatalf("u1: %s", counts)
	}
}

func TestCloseOfHiddenAndVisibleKeys(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, occurrence("1", "u1"))
	mustPublish(t, svc, occurrence("2", "u1"))
	closeRun := func(run string) int64 {
		t.Helper()
		n, err := svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "task-7:failed:" + run})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Closing a hidden key closes the hidden row and leaves the visible one.
	if n := closeRun("1"); n != 1 {
		t.Fatalf("close hidden: %d", n)
	}
	var closed bool
	if err := db.QueryRow("SELECT closed_at IS NOT NULL FROM bkn_notify_notification WHERE dedup_key = 'task-7:failed:1'").Scan(&closed); err != nil || !closed {
		t.Fatalf("hidden row closed: %v %v", closed, err)
	}
	head := list(t, svc, "u1", entity.ListQuery{}).Entries
	if len(head) != 1 || head[0].ClosedAt != nil || head[0].ReadAt != nil {
		t.Fatalf("visible after closing a hidden key: %+v", head)
	}
	mustPublish(t, svc, occurrence("3", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[3]" {
		t.Fatalf("after closing a hidden key: %s", counts)
	}
	// Closing the visible key closes and reads it; the next one starts again.
	if n := closeRun("3"); n != 1 {
		t.Fatalf("close visible: %d", n)
	}
	if n := list(t, svc, "u1", entity.ListQuery{}).Entries[0]; n.ClosedAt == nil || n.ReadAt == nil || n.RepeatCount != 3 {
		t.Fatalf("closed visible: %+v", n)
	}
	mustPublish(t, svc, occurrence("4", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[1 3]" {
		t.Fatalf("after closing the visible key: %s", counts)
	}
	// A key closed before it is published is written closed and stays out
	// of the count, leaving the unread one visible.
	closeRun("5")
	mustPublish(t, svc, occurrence("5", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[1 1 3]" {
		t.Fatalf("after a closed publication: %s", counts)
	}
	// The next occurrence still merges with the unread one, not the closed
	// one written after it.
	mustPublish(t, svc, occurrence("6", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[2 1 3]" {
		t.Fatalf("after the occurrence following a closed publication: %s", counts)
	}
	// Republishing a hidden key is a duplicate.
	if got := mustPublish(t, svc, occurrence("4", "u1")); got != (entity.PublishResult{Duplicates: 1}) {
		t.Fatalf("republish of a hidden key: %+v", got)
	}
}

func TestPurgeOfTheVisibleOne(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, occurrence("1", "u1"))
	mustPublish(t, svc, occurrence("2", "u1"))
	head := list(t, svc, "u1", entity.ListQuery{}).Entries[0].ID
	if _, err := svc.Delete(ctx, caller("u1"), []uint64{head}); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Purge(ctx, caller("u1"), entity.Selection{All: true}); err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
	if got := rows(t, db, "u1"); len(got) != 1 || got[0].supersededBy != head {
		t.Fatalf("rows after purge: %+v", got)
	}
	if counts := visibleCounts(t, svc, "u1"); counts != "[]" {
		t.Fatalf("after purge: %s", counts)
	}
	mustPublish(t, svc, occurrence("3", "u1"))
	if counts := visibleCounts(t, svc, "u1"); counts != "[1]" {
		t.Fatalf("after purge and a new one: %s", counts)
	}
}

func TestCleanExpiredMergeLocks(t *testing.T) {
	svc, _, db, c := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, occurrence("1", "u1", "u2"))
	c.add(10 * 24 * time.Hour)
	mustPublish(t, svc, occurrence("2", "u1"))
	var locks int
	if err := db.QueryRow("SELECT COUNT(*) FROM bkn_notify_merge_lock").Scan(&locks); err != nil || locks != 2 {
		t.Fatalf("merge locks: %d %v", locks, err)
	}
	// Day 91: u2's lock and both first rows are past retention; u1's lock was
	// extended by the second publish.
	c.add(81 * 24 * time.Hour)
	result, err := svc.CleanExpired(ctx)
	if err != nil || result.Notifications != 2 || result.MergeLocks != 1 {
		t.Fatalf("clean: %+v %v", result, err)
	}
	if counts := visibleCounts(t, svc, "u1"); counts != "[2]" {
		t.Fatalf("u1 after clean: %s", counts)
	}
	mustPublish(t, svc, occurrence("3", "u1", "u2"))
	if counts := visibleCounts(t, svc, "u1") + visibleCounts(t, svc, "u2"); counts != "[3][1]" {
		t.Fatalf("after clean and a new one: %s", counts)
	}
}

// mergeHookStore runs a hook in the use case's transaction right after it
// holds the merge locks, to interleave two publishes of one merge key.
type mergeHookStore struct {
	*mariadb.Store
	hook func()
}

type mergeHookTx struct {
	driven.KeyTx
	hook func()
}

func (h mergeHookStore) WithKey(ctx context.Context, lock driven.KeyLock, fn func(driven.KeyTx) error) error {
	return h.Store.WithKey(ctx, lock, func(tx driven.KeyTx) error {
		return fn(mergeHookTx{tx, h.hook})
	})
}

func (tx mergeHookTx) LockLatest(ctx context.Context, mergeKey string, recipients []string, expireAt time.Time) (map[string]entity.Notification, error) {
	latest, err := tx.KeyTx.LockLatest(ctx, mergeKey, recipients, expireAt)
	if err == nil {
		tx.hook()
	}
	return latest, err
}

// Two occurrences with different dedup keys do not share a key row. The
// second must wait for the first's merge lock and then see its row, at READ
// COMMITTED, although the row did not exist when the second began.
func TestSecondOccurrenceWaitsForTheFirst(t *testing.T) {
	_, store, db, c := newService(t)
	ctx := context.Background()
	svc := &service.Service{Store: store, Now: c.Now}
	mustPublish(t, svc, occurrence("1", "u1"))

	locked := make(chan struct{})
	var once sync.Once
	first := &service.Service{Store: mergeHookStore{store, func() {
		once.Do(func() { close(locked) })
		time.Sleep(300 * time.Millisecond)
	}}, Now: c.Now}
	errs := make(chan error, 2)
	go func() {
		_, err := first.Publish(ctx, occurrence("2", "u1", "u2"))
		errs <- err
	}()
	go func() {
		<-locked
		_, err := svc.Publish(ctx, occurrence("3", "u2", "u1"))
		errs <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	u1, u2 := rows(t, db, "u1"), rows(t, db, "u2")
	if len(u1) != 3 || u1[2].dedupKey != "task-7:failed:3" || u1[2].repeatCount != 3 {
		t.Fatalf("u1 rows: %+v", u1)
	}
	if len(u2) != 2 || u2[1].dedupKey != "task-7:failed:3" || u2[1].repeatCount != 2 {
		t.Fatalf("u2 rows: %+v", u2)
	}
	if counts := visibleCounts(t, svc, "u1") + visibleCounts(t, svc, "u2"); counts != "[3][2]" {
		t.Fatalf("visible: %s", counts)
	}
}

// A user reading the newest one while a publish merges into it: either the
// read comes first and the publish starts a new chain, or the publish comes
// first and the read finds the row hidden and changes nothing. Never is an
// unread occurrence hidden behind a read one, or a read one hidden.
func TestReadRacingAMerge(t *testing.T) {
	_, store, db, c := newService(t)
	ctx := context.Background()
	svc := &service.Service{Store: store, Now: c.Now}
	mustPublish(t, svc, occurrence("1", "u1"))
	head := list(t, svc, "u1", entity.ListQuery{}).Entries[0].ID

	locked := make(chan struct{})
	var once sync.Once
	first := &service.Service{Store: mergeHookStore{store, func() {
		once.Do(func() { close(locked) })
		time.Sleep(300 * time.Millisecond)
	}}, Now: c.Now}
	errs := make(chan error, 2)
	var read int64
	go func() {
		_, err := first.Publish(ctx, occurrence("2", "u1"))
		errs <- err
	}()
	go func() {
		<-locked
		var err error
		read, err = svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: []uint64{head}})
		errs <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	// The publish held the row first, so the read waited and found it hidden.
	got := rows(t, db, "u1")
	if read != 0 || len(got) != 2 || got[0].read || got[0].supersededBy != got[1].id || got[1].repeatCount != 2 {
		t.Fatalf("read %d, rows %+v", read, got)
	}
}

// Many publishes of one merge key at once, with different dedup keys and
// recipients in any order, as two replicas or a client's lanes send them.
func TestConcurrentRepeats(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	const workers = 24
	recipients := []string{"u1", "u2", "u3", "u4"}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			order := append([]string(nil), recipients...)
			rand.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
			_, err := svc.Publish(ctx, occurrence(fmt.Sprint(i), order...))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent publish failed: %v", err)
		}
	}
	for _, recipient := range recipients {
		checkChain(t, db, recipient, workers)
		if counts := visibleCounts(t, svc, recipient); counts != fmt.Sprintf("[%d]", workers) {
			t.Fatalf("%s: %s", recipient, counts)
		}
	}
}

// checkChain checks that a recipient's rows form one chain: counts 1..n in id
// order, each row hidden behind the next one, and the last one visible.
func checkChain(t *testing.T, db *sql.DB, recipient string, n int) {
	t.Helper()
	got := rows(t, db, recipient)
	if len(got) != n {
		t.Fatalf("%s has %d rows, want %d", recipient, len(got), n)
	}
	for i, r := range got {
		next := uint64(0)
		if i+1 < len(got) {
			next = got[i+1].id
		}
		if r.repeatCount != i+1 || r.supersededBy != next {
			t.Fatalf("%s row %d: %+v; rows %+v", recipient, i, r, got)
		}
	}
}

// Publishes racing reads and deletes of the same recipient: whatever the
// order, every row ends up either visible or hidden behind a newer row that
// was unread when it took the repeat, and at most one visible row is unread.
func TestConcurrentRepeatsWithUserActions(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_, err := svc.Publish(ctx, occurrence(fmt.Sprint(i), "u1"))
			errs <- err
		}(i)
		go func(i int) {
			defer wg.Done()
			page, err := svc.List(ctx, caller("u1"), entity.ListQuery{Limit: 1})
			if err != nil || len(page.Entries) == 0 {
				errs <- err
				return
			}
			if i%3 == 0 {
				_, err = svc.Delete(ctx, caller("u1"), []uint64{page.Entries[0].ID})
			} else {
				_, err = svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: page.Entries[0].ID})
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent write failed: %v", err)
		}
	}
	got := rows(t, db, "u1")
	if len(got) != workers {
		t.Fatalf("%d rows, want %d", len(got), workers)
	}
	byID := make(map[uint64]row, len(got))
	for _, r := range got {
		byID[r.id] = r
	}
	unreadVisible := 0
	var visibleIDs []uint64
	for _, r := range got {
		if r.supersededBy == 0 {
			visibleIDs = append(visibleIDs, r.id)
			if !r.read && !r.deleted {
				unreadVisible++
			}
			continue
		}
		next, ok := byID[r.supersededBy]
		if !ok || next.id <= r.id || next.repeatCount != r.repeatCount+1 {
			t.Fatalf("row %+v hidden behind %+v", r, next)
		}
		// A row taken over was unread and in the inbox at the time, and
		// nothing changes a hidden row afterwards.
		if r.read || r.deleted {
			t.Fatalf("a read or deleted row was hidden: %+v", r)
		}
	}
	if unreadVisible > 1 {
		t.Fatalf("%d unread visible rows: %+v", unreadVisible, got)
	}
	// Every visible row starts a chain the rows behind it lead to.
	sort.Slice(visibleIDs, func(a, b int) bool { return visibleIDs[a] < visibleIDs[b] })
	total := 0
	for _, id := range visibleIDs {
		total += byID[id].repeatCount
	}
	if total != workers {
		t.Fatalf("visible counts add up to %d, want %d: %+v", total, workers, got)
	}
}
