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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/mariadb"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// The tests need a disposable schema: BKN_NOTIFY_TEST_MYSQL_DSN, for example
// root:pass@tcp(127.0.0.1:3306)/notify_test. They create the tables from the
// migration, without its USE statement, and empty them before each test.
const dsnEnv = "BKN_NOTIFY_TEST_MYSQL_DSN"

var t0 = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s is not set", dsnEnv)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse %s: %v", dsnEnv, err)
	}
	cfg.ParseTime, cfg.Loc, cfg.ClientFoundRows, cfg.MultiStatements = true, time.UTC, false, false
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	createTables(t, db)
	for _, table := range []string{"bkn_notify_notification", "bkn_notify_key"} {
		if _, err := db.Exec("TRUNCATE TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func createTables(t *testing.T, db *sql.DB) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "../../../../migrations/bkn-notify/mariadb/0.3.1/init.sql")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(script), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") || strings.HasPrefix(strings.ToUpper(trimmed), "USE ") {
			continue
		}
		lines = append(lines, line)
	}
	for _, statement := range strings.Split(strings.Join(lines, "\n"), ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("create tables: %v", err)
		}
	}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newService(t *testing.T) (*service.Service, *mariadb.Store, *sql.DB, *clock) {
	db := openTestDB(t)
	store := mariadb.New(db)
	c := &clock{now: t0}
	return &service.Service{Store: store, Now: c.Now, CleanPause: time.Millisecond}, store, db, c
}

func publication(key string, recipients ...string) entity.Publication {
	return entity.Publication{
		Source:        "bkn-safe",
		Kind:          "bkn-safe.permission_request.created",
		DedupKey:      key,
		Recipients:    recipients,
		Params:        map[string]string{"resource": "订单 <b>"},
		FallbackTitle: "新的权限申请",
		Link:          "/account/permission-requests?id=1",
		Actions:       []entity.Action{{ID: "review", FallbackLabel: "去审批", Link: "/account/permission-requests?id=1&review=1"}},
		TodoReminder:  true,
	}
}

func caller(id string) entity.Caller { return entity.Caller{AccountID: id} }

func mustPublish(t *testing.T, svc *service.Service, p entity.Publication) entity.PublishResult {
	t.Helper()
	result, err := svc.Publish(context.Background(), p)
	if err != nil {
		t.Fatalf("publish %s: %v", p.DedupKey, err)
	}
	return result
}

func list(t *testing.T, svc *service.Service, recipient string, q entity.ListQuery) entity.Page {
	t.Helper()
	page, err := svc.List(context.Background(), caller(recipient), q)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestPublishDedupAndRoundTrip(t *testing.T) {
	svc, _, _, _ := newService(t)
	if got := mustPublish(t, svc, publication("req-1", "u1", "u2", "u1")); got != (entity.PublishResult{Created: 2, Duplicates: 1}) {
		t.Fatalf("first publish: %+v", got)
	}
	if got := mustPublish(t, svc, publication("req-1", "u1", "u2", "u3")); got != (entity.PublishResult{Created: 1, Duplicates: 2}) {
		t.Fatalf("second publish: %+v", got)
	}
	page := list(t, svc, "u1", entity.ListQuery{})
	if page.Total != 1 {
		t.Fatalf("u1 has %d notifications", page.Total)
	}
	n := page.Entries[0]
	want := publication("req-1")
	if n.Source != want.Source || n.Kind != want.Kind || n.DedupKey != want.DedupKey ||
		n.Params["resource"] != "订单 <b>" || n.FallbackTitle != want.FallbackTitle || n.Link != want.Link ||
		len(n.Actions) != 1 || n.Actions[0] != want.Actions[0] || !n.TodoReminder ||
		!n.CreatedAt.Equal(t0) || !n.ExpireAt.Equal(t0.Add(service.DefaultRetention)) ||
		n.SeenAt != nil || n.ReadAt != nil || n.ClosedAt != nil || n.DeletedAt != nil {
		t.Fatalf("round trip: %+v", n)
	}
	// Optional fields left out come back empty.
	bare := publication("req-2", "u1")
	bare.Link, bare.Actions, bare.Params = "", nil, nil
	mustPublish(t, svc, bare)
	n = list(t, svc, "u1", entity.ListQuery{Limit: 1}).Entries[0]
	if n.Link != "" || n.Actions != nil || len(n.Params) != 0 {
		t.Fatalf("bare notification: %+v", n)
	}
}

func TestListFiltersAndPages(t *testing.T) {
	svc, _, _, _ := newService(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), "u1"))
	}
	mustPublish(t, svc, publication("other", "u2"))
	all := list(t, svc, "u1", entity.ListQuery{Limit: 100}).Entries
	ids := func(entries []entity.Notification) []uint64 {
		var out []uint64
		for _, n := range entries {
			out = append(out, n.ID)
		}
		return out
	}
	first := list(t, svc, "u1", entity.ListQuery{Limit: 2})
	second := list(t, svc, "u1", entity.ListQuery{Limit: 2, Before: first.Next})
	last := list(t, svc, "u1", entity.ListQuery{Limit: 2, Before: second.Next})
	got := append(append(ids(first.Entries), ids(second.Entries)...), ids(last.Entries)...)
	if fmt.Sprint(got) != fmt.Sprint(ids(all)) || first.Total != 5 || last.Next != 0 || first.Next != all[1].ID {
		t.Fatalf("pages %v, want %v; next %d/%d", got, ids(all), first.Next, last.Next)
	}
	if _, err := svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: []uint64{all[0].ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Delete(ctx, caller("u1"), []uint64{all[1].ID, all[2].ID}); err != nil {
		t.Fatal(err)
	}
	unread := list(t, svc, "u1", entity.ListQuery{Filter: entity.FilterUnread})
	trash := list(t, svc, "u1", entity.ListQuery{Filter: entity.FilterTrash, Limit: 1})
	inbox := list(t, svc, "u1", entity.ListQuery{})
	if unread.Total != 2 || trash.Total != 2 || len(trash.Entries) != 1 || trash.Next == 0 || inbox.Total != 3 {
		t.Fatalf("filters: unread %d, trash %d (%d, next %d), all %d", unread.Total, trash.Total, len(trash.Entries), trash.Next, inbox.Total)
	}
	if trash.Entries[0].ID != all[1].ID {
		t.Fatalf("trash is not newest first: %d", trash.Entries[0].ID)
	}
}

func TestCounts(t *testing.T) {
	svc, _, _, _ := newService(t)
	ctx := context.Background()
	plain := publication("plain", "u1")
	plain.TodoReminder = false
	mustPublish(t, svc, plain)
	mustPublish(t, svc, publication("todo", "u1"))
	gone := publication("gone", "u1")
	gone.TodoReminder = false
	mustPublish(t, svc, gone)
	page := list(t, svc, "u1", entity.ListQuery{Limit: 1})
	if _, err := svc.Delete(ctx, caller("u1"), []uint64{page.Entries[0].ID}); err != nil {
		t.Fatal(err)
	}
	summary, err := svc.Summary(ctx, caller("u1"))
	if err != nil || summary != (entity.Summary{Unseen: 1, Unread: 2}) {
		t.Fatalf("summary: %+v %v", summary, err)
	}
	for i := 0; i < entity.CountCap+3; i++ {
		p := publication(fmt.Sprintf("many-%d", i), "u2")
		p.TodoReminder = false
		mustPublish(t, svc, p)
	}
	if summary, _ = svc.Summary(ctx, caller("u2")); summary != (entity.Summary{Unseen: entity.CountCap, Unread: entity.CountCap}) {
		t.Fatalf("capped summary: %+v", summary)
	}
}

func TestStateChanges(t *testing.T) {
	svc, _, db, c := newService(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), "u1"))
	}
	entries := list(t, svc, "u1", entity.ListQuery{}).Entries
	newest, middle, oldest := entries[0].ID, entries[1].ID, entries[2].ID
	c.add(time.Hour)

	expect := func(name string, got int64, err error, want int64) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("%s: changed %d (%v), want %d", name, got, err, want)
		}
	}
	n, err := svc.MarkSeen(ctx, caller("u1"), middle)
	expect("seen up to middle", n, err, 2)
	n, err = svc.MarkSeen(ctx, caller("u2"), newest)
	expect("seen by another user", n, err, 0)
	n, err = svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: []uint64{newest, 999999}})
	expect("read with an unknown id", n, err, 1)
	n, err = svc.MarkUnread(ctx, caller("u1"), []uint64{newest})
	expect("unread", n, err, 1)
	n, err = svc.MarkRead(ctx, caller("u1"), entity.Selection{All: true, UntilID: middle})
	expect("read all up to middle", n, err, 2)
	n, err = svc.Delete(ctx, caller("u1"), []uint64{oldest})
	expect("delete", n, err, 1)
	c.add(time.Hour)
	n, err = svc.Delete(ctx, caller("u1"), []uint64{oldest})
	expect("delete again", n, err, 0)
	n, err = svc.MarkUnread(ctx, caller("u1"), []uint64{oldest})
	expect("unread in trash", n, err, 0)

	var expireAt time.Time
	if err := db.QueryRow("SELECT expire_at FROM bkn_notify_notification WHERE id = ?", oldest).Scan(&expireAt); err != nil {
		t.Fatal(err)
	}
	if want := t0.Add(time.Hour).Add(service.DefaultTrashRetention); !expireAt.Equal(want) {
		t.Fatalf("trash expiry %v, want %v", expireAt, want)
	}
	// Restored early, the original expiry is later and stays.
	n, err = svc.Restore(ctx, caller("u1"), []uint64{oldest, newest})
	expect("restore", n, err, 1)
	if err := db.QueryRow("SELECT expire_at FROM bkn_notify_notification WHERE id = ?", oldest).Scan(&expireAt); err != nil {
		t.Fatal(err)
	}
	if want := t0.Add(service.DefaultRetention); !expireAt.Equal(want) {
		t.Fatalf("restored expiry %v, want %v", expireAt, want)
	}
	// Restored late, it moves to the trash retention from now.
	n, err = svc.Delete(ctx, caller("u1"), []uint64{oldest})
	expect("delete for late restore", n, err, 1)
	c.add(85 * 24 * time.Hour)
	n, err = svc.Restore(ctx, caller("u1"), []uint64{oldest})
	expect("late restore", n, err, 1)
	if err := db.QueryRow("SELECT expire_at FROM bkn_notify_notification WHERE id = ?", oldest).Scan(&expireAt); err != nil {
		t.Fatal(err)
	}
	if want := c.Now().Add(service.DefaultTrashRetention); !expireAt.Equal(want) {
		t.Fatalf("late restored expiry %v, want %v", expireAt, want)
	}
	n, err = svc.Delete(ctx, caller("u1"), []uint64{oldest, middle})
	expect("delete two", n, err, 2)
	n, err = svc.Purge(ctx, caller("u1"), entity.Selection{IDs: []uint64{newest}})
	expect("purge outside the trash", n, err, 0)
	n, err = svc.Purge(ctx, caller("u2"), entity.Selection{All: true})
	expect("purge another user's trash", n, err, 0)
	n, err = svc.Purge(ctx, caller("u1"), entity.Selection{All: true})
	expect("purge all", n, err, 2)
}

// hookStore runs a hook inside WithKey, after the key row is locked and
// before the use case writes, to interleave two transactions.
type hookStore struct {
	*mariadb.Store
	hook func(driven.KeyLock)
}

func (h hookStore) WithKey(ctx context.Context, lock driven.KeyLock, fn func(driven.KeyTx) error) error {
	return h.Store.WithKey(ctx, lock, func(tx driven.KeyTx) error {
		h.hook(lock)
		return fn(tx)
	})
}

// interleave runs first and, once first holds the key row, second; first
// keeps the lock a while so that second has to wait for it.
func interleave(t *testing.T, store *mariadb.Store, c *clock, first, second func(*service.Service) error) {
	t.Helper()
	locked := make(chan struct{})
	var once sync.Once
	firstSvc := &service.Service{Store: hookStore{store, func(driven.KeyLock) {
		once.Do(func() { close(locked) })
		time.Sleep(300 * time.Millisecond)
	}}, Now: c.Now}
	secondSvc := &service.Service{Store: store, Now: c.Now}
	errs := make(chan error, 2)
	go func() { errs <- first(firstSvc) }()
	go func() {
		<-locked
		errs <- second(secondSvc)
	}()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublishAndCloseInEitherOrder(t *testing.T) {
	ctx := context.Background()
	publish := func(key string) func(*service.Service) error {
		return func(s *service.Service) error {
			_, err := s.Publish(ctx, publication(key, "u1", "u2"))
			return err
		}
	}
	closeKey := func(key string) func(*service.Service) error {
		return func(s *service.Service) error {
			_, err := s.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: key})
			return err
		}
	}
	cases := []struct {
		name          string
		first, second func(string) func(*service.Service) error
	}{
		{"publish holds the key while close waits", publish, closeKey},
		{"close holds the key while publish waits", closeKey, publish},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _, c := newService(t)
			interleave(t, store, c, tc.first("req-1"), tc.second("req-1"))
			for _, recipient := range []string{"u1", "u2"} {
				page := list(t, svc, recipient, entity.ListQuery{})
				if page.Total != 1 {
					t.Fatalf("%s has %d notifications", recipient, page.Total)
				}
				if n := page.Entries[0]; n.ClosedAt == nil || n.ReadAt == nil || n.SeenAt == nil {
					t.Fatalf("%s's notification is left open: %+v", recipient, n)
				}
			}
		})
	}
}

func TestCloseForSomeRecipients(t *testing.T) {
	svc, _, db, _ := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, publication("req-1", "u1", "u2"))
	changed, err := svc.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: "req-1", Recipients: []string{"u1"}})
	if err != nil || changed != 1 {
		t.Fatalf("close for u1: %d %v", changed, err)
	}
	var closedAt sql.NullTime
	if err := db.QueryRow("SELECT closed_at FROM bkn_notify_key WHERE source = 'bkn-safe' AND dedup_key = 'req-1'").Scan(&closedAt); err != nil {
		t.Fatal(err)
	}
	if closedAt.Valid {
		t.Fatal("closing for some recipients wrote the key's close time")
	}
	if list(t, svc, "u1", entity.ListQuery{}).Entries[0].ClosedAt == nil || list(t, svc, "u2", entity.ListQuery{}).Entries[0].ClosedAt != nil {
		t.Fatal("closing for u1 did not close only u1")
	}
	mustPublish(t, svc, publication("req-1", "u3"))
	if list(t, svc, "u3", entity.ListQuery{}).Entries[0].ClosedAt != nil {
		t.Fatal("a later publication was written closed")
	}
}

// Concurrent first writes of one key, and closes racing read-all, may
// deadlock; the retry must absorb it.
func TestConcurrentWritesSucceed(t *testing.T) {
	svc, _, _, _ := newService(t)
	ctx := context.Background()
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*3)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.Publish(ctx, publication("shared", fmt.Sprintf("u%d", i), "everyone"))
			errs <- err
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := svc.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: "shared"})
			errs <- err
		}()
		go func(i int) {
			defer wg.Done()
			_, err := svc.MarkRead(ctx, caller("everyone"), entity.Selection{All: true, UntilID: 1 << 40})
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
	if page := list(t, svc, "everyone", entity.ListQuery{}); page.Total != 1 {
		t.Fatalf("shared recipient has %d notifications", page.Total)
	}
	for i := 0; i < workers; i++ {
		if n := list(t, svc, fmt.Sprintf("u%d", i), entity.ListQuery{}).Entries[0]; n.ClosedAt == nil {
			t.Fatalf("u%d left open", i)
		}
	}
}

func TestCleanExpiredInBatches(t *testing.T) {
	svc, _, db, c := newService(t)
	svc.CleanBatch = 2
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), "u1"))
	}
	if _, err := svc.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: "late"}); err != nil {
		t.Fatal(err)
	}
	first := list(t, svc, "u1", entity.ListQuery{Limit: 1}).Entries[0].ID
	c.add(80 * 24 * time.Hour)
	if _, err := svc.Delete(ctx, caller("u1"), []uint64{first}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: "late"}); err != nil {
		t.Fatal(err)
	}
	c.add(15 * 24 * time.Hour)
	result, err := svc.CleanExpired(ctx)
	// Four notifications are 95 days old; the deleted one expires 30 days
	// after deletion. Five keys are past retention; "late" was extended.
	if err != nil || result.Notifications != 4 || result.Keys != 5 {
		t.Fatalf("clean: %+v %v", result, err)
	}
	var left, keys int
	if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM bkn_notify_notification), (SELECT COUNT(*) FROM bkn_notify_key)").Scan(&left, &keys); err != nil {
		t.Fatal(err)
	}
	if left != 1 || keys != 1 {
		t.Fatalf("left %d notifications and %d keys", left, keys)
	}
}

// A deadlock rolls the use case's transaction back; it must run again and
// succeed. The other transaction is made heavier so that InnoDB picks the use
// case's transaction as the victim.
func TestDeadlockIsRetried(t *testing.T) {
	svc, store, db, c := newService(t)
	ctx := context.Background()
	mustPublish(t, svc, publication("req-1", "u1"))
	for i := 0; i < 50; i++ {
		mustPublish(t, svc, publication(fmt.Sprintf("ballast-%d", i), "u2"))
	}
	target := list(t, svc, "u1", entity.ListQuery{}).Entries[0].ID

	other, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback() }()
	if _, err := other.Exec("UPDATE bkn_notify_notification SET read_at = ? WHERE recipient_id = 'u2'", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec("UPDATE bkn_notify_notification SET seen_at = ? WHERE id = ?", t0, target); err != nil {
		t.Fatal(err)
	}

	locked := make(chan struct{})
	var once sync.Once
	closer := &service.Service{Store: hookStore{store, func(driven.KeyLock) {
		once.Do(func() { close(locked) })
	}}, Now: c.Now}
	done := make(chan error, 1)
	go func() {
		// Holds the key row, then waits for the notification row.
		_, err := closer.Close(ctx, entity.Closing{Source: "bkn-safe", DedupKey: "req-1"})
		done <- err
	}()
	<-locked
	time.Sleep(200 * time.Millisecond)
	// Holds the notification row, now waits for the key row: a deadlock.
	if _, err := other.Exec("UPDATE bkn_notify_key SET expire_at = expire_at WHERE source = 'bkn-safe' AND dedup_key = 'req-1'"); err != nil {
		t.Fatalf("the heavier transaction was chosen as the victim: %v", err)
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("close was not retried after the deadlock: %v", err)
	}
	if n := list(t, svc, "u1", entity.ListQuery{}).Entries[0]; n.ClosedAt == nil {
		t.Fatalf("not closed after the retry: %+v", n)
	}
}
