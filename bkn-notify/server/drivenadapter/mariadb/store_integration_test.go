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
	for _, table := range []string{"bkn_notify_notification", "bkn_notify_key", "bkn_notify_merge_lock",
		"bkn_notify_outbound", "bkn_notify_channel_setting"} {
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
		Link:          "/account/permission-requests/" + key + "?tab=todo",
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
	if err != nil || summary != (entity.Summary{Unseen: 1, Unread: 2, UnreadNonTodo: 1}) {
		t.Fatalf("summary: %+v %v", summary, err)
	}
	for i := 0; i < entity.CountCap+3; i++ {
		p := publication(fmt.Sprintf("many-%d", i), "u2")
		p.TodoReminder = false
		mustPublish(t, svc, p)
	}
	if summary, _ = svc.Summary(ctx, caller("u2")); summary != (entity.Summary{Unseen: entity.CountCap, Unread: entity.CountCap, UnreadNonTodo: entity.CountCap}) {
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
	svc, _, _, _ := newService(t)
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

// The outbound statements: queueing in the publishing transaction, moving a
// pending send to the repeat that replaces its notification, and one claim
// per due send.
func TestOutboundSends(t *testing.T) {
	svc, store, _, c := newService(t)
	ctx := context.Background()
	if err := store.SaveChannelMode(ctx, "u1", entity.ChannelEmail, entity.ModeAll, "en-US", c.Now()); err != nil {
		t.Fatal(err)
	}
	modes, err := store.ChannelModes(ctx, "u1")
	if err != nil || modes[entity.ChannelEmail] != entity.ModeAll {
		t.Fatalf("modes %v, %v", modes, err)
	}
	// A save without a language keeps the stored one.
	if err := store.SaveChannelMode(ctx, "u1", entity.ChannelEmail, entity.ModeAll, "", c.Now()); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]string{"u1": "en-US", "u2": ""} {
		if locale, err := store.ChannelLocale(ctx, user, entity.ChannelEmail); err != nil || locale != want {
			t.Fatalf("locale of %s: %q, %v", user, locale, err)
		}
	}
	svc.Channels = []driven.Channel{emailStub{}}
	p := publication("1", "u1", "u2")
	p.TodoReminder = false
	mustPublish(t, svc, p)
	p.DedupKey = "2"
	mustPublish(t, svc, p)

	due, err := store.DueDeliveries(ctx, c.Now(), 10)
	if err != nil || len(due) != 1 || due[0].RecipientID != "u1" {
		t.Fatalf("due %+v, %v", due, err)
	}
	n, found, err := store.FindNotification(ctx, due[0].NotificationID)
	if err != nil || !found || n.DedupKey != "2" {
		t.Fatalf("the pending send points at %+v, %v, %v", n, found, err)
	}
	for _, want := range []bool{true, false} {
		claimed, err := store.ClaimDelivery(ctx, due[0].ID, c.Now(), c.Now().Add(time.Minute))
		if err != nil || claimed != want {
			t.Fatalf("claimed %v, %v; want %v", claimed, err, want)
		}
	}
	if err := store.HoldDelivery(ctx, due[0].ID, c.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.RetryDelivery(ctx, due[0].ID, 2, c.Now()); err != nil {
		t.Fatal(err)
	}
	due, err = store.DueDeliveries(ctx, c.Now(), 10)
	if err != nil || len(due) != 1 || !due[0].Digest || due[0].Attempts != 2 {
		t.Fatalf("held and retried %+v, %v", due, err)
	}
	sentAt := c.Now()
	if err := store.FinishDelivery(ctx, due[0].ID, entity.DeliverySent, &sentAt); err != nil {
		t.Fatal(err)
	}
	count, oldest, err := store.SentSince(ctx, "u1", entity.ChannelEmail, sentAt.Add(-time.Hour))
	if err != nil || count != 1 || !oldest.Equal(sentAt) {
		t.Fatalf("sent since: %d at %v, %v", count, oldest, err)
	}
	if count, _, err = store.SentSince(ctx, "u2", entity.ChannelEmail, sentAt.Add(-time.Hour)); err != nil || count != 0 {
		t.Fatalf("nothing sent: %d, %v", count, err)
	}
	c.add(200 * 24 * time.Hour)
	cleaned, err := svc.CleanExpired(ctx)
	if err != nil || cleaned.Deliveries != 1 {
		t.Fatalf("cleaned %+v, %v", cleaned, err)
	}
}

type emailStub struct{}

func (emailStub) Name() entity.Channel                               { return entity.ChannelEmail }
func (emailStub) Address(entity.Contact) string                      { return "" }
func (emailStub) Send(context.Context, string, entity.Message) error { return nil }
