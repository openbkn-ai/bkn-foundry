// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/memory"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/api"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
)

func init() { gin.SetMode(gin.TestMode) }

// tokens maps a bearer token to its account; any other token is inactive.
type tokens map[string]string

func (t tokens) Verify(_ context.Context, token string) (entity.Caller, error) {
	if id, ok := t[token]; ok {
		return entity.Caller{AccountID: id}, nil
	}
	return entity.Caller{}, entity.ErrUnauthenticated
}

type fixture struct {
	handler http.Handler
	metrics *metrics.Registry
	store   *memory.Store
	logs    *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := memory.New()
	verifier := tokens{"alice-token": "alice", "bob-token": "bob"}
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	svc := &service.Service{Store: store, Verifier: verifier, CachedVerifier: verifier, Now: func() time.Time { return now }}
	registry := metrics.New([]string{"bkn-safe"})
	return &fixture{
		handler: api.New(api.Options{Inbox: svc, Publishing: svc, Metrics: registry}),
		metrics: registry,
		store:   store,
		logs:    logs,
	}
}

func (f *fixture) do(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(b))
	default:
		encoded, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Header().Get("x-trace-id") == "" || rec.Header().Get("x-request-id") == "" {
		t.Fatalf("%s %s: response without x-trace-id or x-request-id", method, path)
	}
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
	return decode(t, rec)
}

// expectError checks the platform error body and that its trace id matches
// the header.
func expectError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	body := expectStatus(t, rec, status)
	if body["error_code"] != code || body["message"] == "" || body["trace_id"] != rec.Header().Get("x-trace-id") {
		t.Fatalf("error body %v", body)
	}
	return body
}

const publishPath = "/api/notify/in/v1/notifications"

func publishBody(key string, recipients ...string) map[string]any {
	return map[string]any{
		"source":         "bkn-safe",
		"kind":           "bkn-safe.permission_request.created",
		"dedup_key":      key,
		"recipients":     recipients,
		"params":         map[string]string{"resource": "orders"},
		"fallback_title": "New permission request",
		"link":           "/account/permission-requests/" + key + "?tab=todo",
		"actions":        []map[string]string{{"id": "review", "fallback_label": "Review", "link": "/account/permission-requests?id=1"}},
		"todo_reminder":  true,
	}
}

func TestPublishAndList(t *testing.T) {
	f := newFixture(t)
	body := expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("req-1", "alice", "bob", "alice")), http.StatusOK)
	if body["created"] != 2.0 || body["duplicates"] != 1.0 {
		t.Fatalf("publish: %v", body)
	}
	body = expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("req-1", "alice")), http.StatusOK)
	if body["created"] != 0.0 || body["duplicates"] != 1.0 {
		t.Fatalf("republish: %v", body)
	}

	list := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "alice-token", nil), http.StatusOK)
	if list["total"] != 1.0 || list["next_cursor"] != nil {
		t.Fatalf("list: %v", list)
	}
	entry := list["entries"].([]any)[0].(map[string]any)
	var fields []string
	for k := range entry {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	want := "actions closed_at created_at deleted_at expire_at fallback_title id kind link params read_at repeat_count seen_at source todo_reminder"
	if strings.Join(fields, " ") != want {
		t.Fatalf("entry fields %v, want %s", fields, want)
	}
	if _, isString := entry["id"].(string); !isString || entry["created_at"] != "2026-12-01T08:00:00Z" || entry["read_at"] != nil ||
		entry["repeat_count"] != 1.0 {
		t.Fatalf("entry: %v", entry)
	}
	if f.metrics.Value(metrics.PublishRequests, "bkn-safe", "ok") != 2 ||
		f.metrics.Value(metrics.PublishedRows, "bkn-safe", "created") != 2 ||
		f.metrics.Value(metrics.PublishedRows, "bkn-safe", "duplicate") != 2 {
		t.Fatal("publish metrics did not add up")
	}
}

func TestListSearchParameters(t *testing.T) {
	f := newFixture(t)
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("req-1", "alice")), http.StatusOK)
	other := publishBody("task-1", "alice")
	other["source"], other["kind"], other["params"] = "vega-backend", "vega-backend.build_task.failed", map[string]string{"resource_name": "订单"}
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", other), http.StatusOK)
	for query, total := range map[string]float64{
		"q=ORDERS":                             1,
		"q=%E8%AE%A2%E5%8D%95":                 1,
		"source=vega-backend":                  1,
		"source=bkn-safe&q=%E8%AE%A2%E5%8D%95": 0,
		"q=&source=":                           2,
	} {
		list := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications?"+query, "alice-token", nil), http.StatusOK)
		if list["total"] != total {
			t.Errorf("%s: total %v, want %v", query, list["total"], total)
		}
	}
	for _, tc := range []struct{ query, field, reason string }{
		{"q=" + strings.Repeat("a", entity.MaxKeyword+1), "q", entity.ReasonTooLong},
		{"q=%FF", "q", entity.ReasonCharset},
		{"q=%E8%AE%A2%FF", "q", entity.ReasonCharset},
		{"source=Vega", "source", entity.ReasonCharset},
	} {
		rec := f.do(t, http.MethodGet, "/api/notify/v1/me/notifications?"+tc.query, "alice-token", nil)
		details := expectError(t, rec, http.StatusBadRequest, "INVALID_PARAMETER")["details"].([]any)[0].(map[string]any)
		if details["field"] != tc.field || details["reason"] != tc.reason {
			t.Errorf("%s: %v, want %s %s", tc.query, details, tc.field, tc.reason)
		}
	}
}

func TestEmptyListAndOptionalFields(t *testing.T) {
	f := newFixture(t)
	list := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "alice-token", nil), http.StatusOK)
	if entries, ok := list["entries"].([]any); !ok || len(entries) != 0 || list["total"] != 0.0 {
		t.Fatalf("empty list: %v", list)
	}
	bare := publishBody("req-1", "alice")
	delete(bare, "link")
	delete(bare, "actions")
	delete(bare, "params")
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", bare), http.StatusOK)
	entry := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "alice-token", nil), http.StatusOK)["entries"].([]any)[0].(map[string]any)
	if entry["link"] != nil || len(entry["actions"].([]any)) != 0 || len(entry["params"].(map[string]any)) != 0 {
		t.Fatalf("bare entry: %v", entry)
	}
}

func TestPublishRejections(t *testing.T) {
	f := newFixture(t)
	tooMany := make([]string, entity.MaxRecipients+1)
	for i := range tooMany {
		tooMany[i] = "u"
	}
	cases := []struct {
		name  string
		body  any
		field string
	}{
		{"absolute link", func() any { b := publishBody("k", "alice"); b["link"] = "https://evil.example"; return b }(), "link"},
		{"script link", func() any { b := publishBody("k", "alice"); b["link"] = "javascript:alert(1)"; return b }(), "link"},
		{"too many recipients", publishBody("k", tooMany...), "recipients"},
		{"kind of another source", func() any { b := publishBody("k", "alice"); b["kind"] = "vega-backend.x"; return b }(), "kind"},
		{"non-string param", `{"source":"bkn-safe","params":{"a":1}}`, "params"},
		{"not json", `{`, "body"},
		{"empty", ``, "body"},
		{"two objects", `{} {}`, "body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := expectError(t, f.do(t, http.MethodPost, publishPath, "", tc.body), http.StatusBadRequest, "INVALID_PARAMETER")
			details := body["details"].([]any)[0].(map[string]any)
			if details["field"] != tc.field {
				t.Fatalf("field %v, want %s", details["field"], tc.field)
			}
		})
	}
	if len(f.store.All()) != 0 {
		t.Fatal("a rejected publication wrote rows")
	}
	if f.metrics.Value(metrics.ValidationErrors, "bkn-safe", "link", "link") != 2 {
		t.Fatal("link rejections were not counted by source, field and reason")
	}
}

func TestUnknownSourceCountsAsOther(t *testing.T) {
	f := newFixture(t)
	body := publishBody("k", "alice")
	body["source"], body["kind"] = "made-up", "made-up.thing"
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", body), http.StatusOK)
	if f.metrics.Value(metrics.PublishRequests, metrics.OtherSource, "ok") != 1 {
		t.Fatal("unknown source was not counted as other")
	}
}

func TestClose(t *testing.T) {
	f := newFixture(t)
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("req-1", "alice", "bob")), http.StatusOK)
	body := expectStatus(t, f.do(t, http.MethodPost, publishPath+"/close", "", map[string]any{
		"source": "bkn-safe", "dedup_key": "req-1", "recipients": []string{"bob"},
	}), http.StatusOK)
	if body["updated"] != 1.0 {
		t.Fatalf("close for bob: %v", body)
	}
	expectError(t, f.do(t, http.MethodPost, publishPath+"/close", "", `{"source":"bkn-safe","dedup_key":"req-1","recipients":[]}`),
		http.StatusBadRequest, "INVALID_PARAMETER")
	body = expectStatus(t, f.do(t, http.MethodPost, publishPath+"/close", "", `{"source":"bkn-safe","dedup_key":"req-1","recipients":null}`), http.StatusOK)
	if body["updated"] != 1.0 {
		t.Fatalf("close for everyone: %v", body)
	}
	if closed, _ := f.store.KeyClosedAt("bkn-safe", "req-1"); closed == nil {
		t.Fatal("close without recipients did not close the key")
	}
}

func TestAuthentication(t *testing.T) {
	f := newFixture(t)
	for _, token := range []string{"", "revoked"} {
		for _, path := range []string{"/api/notify/v1/me/notifications", "/api/notify/v1/me/notifications/summary"} {
			expectError(t, f.do(t, http.MethodGet, path, token, nil), http.StatusUnauthorized, "UNAUTHORIZED")
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/notify/v1/me/notifications", nil)
	req.Header.Set("Authorization", "Basic alice-token")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-bearer credential: %d", rec.Code)
	}
}

func TestUsersOnlySeeAndChangeTheirOwn(t *testing.T) {
	f := newFixture(t)
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("req-1", "alice")), http.StatusOK)
	aliceID := f.store.All()[0].ID
	id := []string{strconv.FormatUint(aliceID, 10)}

	bob := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "bob-token", nil), http.StatusOK)
	if bob["total"] != 0.0 {
		t.Fatalf("bob sees alice's notification: %v", bob)
	}
	for _, op := range []string{"read", "unread", "delete", "restore", "purge"} {
		body := expectStatus(t, f.do(t, http.MethodPost, "/api/notify/v1/me/notifications/"+op, "bob-token", map[string]any{"ids": id}), http.StatusOK)
		if body["updated"] != 0.0 {
			t.Fatalf("bob's %s changed alice's notification", op)
		}
	}
	body := expectStatus(t, f.do(t, http.MethodPost, "/api/notify/v1/me/notifications/seen", "bob-token", map[string]any{"until_id": id[0]}), http.StatusOK)
	if body["updated"] != 0.0 {
		t.Fatal("bob's seen changed alice's notification")
	}
	if n, _ := f.store.Notification(aliceID); n.SeenAt != nil || n.ReadAt != nil || n.DeletedAt != nil {
		t.Fatalf("alice's notification changed: %+v", n)
	}
}

// Occurrences that differ only in dedup key, params and link fragment merge
// into one visible notification that counts them; another link query does
// not merge.
func TestRepeatsMerge(t *testing.T) {
	f := newFixture(t)
	for i, key := range []string{"run-1", "run-2", "run-3"} {
		b := publishBody(key, "alice")
		b["todo_reminder"] = false
		b["link"] = fmt.Sprintf("/task-management?task_id=7#run-%d", i)
		b["params"] = map[string]string{"run": key}
		body := expectStatus(t, f.do(t, http.MethodPost, publishPath, "", b), http.StatusOK)
		if body["created"] != 1.0 {
			t.Fatalf("publish %s: %v", key, body)
		}
	}
	list := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "alice-token", nil), http.StatusOK)
	entries := list["entries"].([]any)
	if list["total"] != 1.0 || len(entries) != 1 {
		t.Fatalf("list: %v", list)
	}
	entry := entries[0].(map[string]any)
	if entry["repeat_count"] != 3.0 || entry["link"] != "/task-management?task_id=7#run-2" || entry["params"].(map[string]any)["run"] != "run-3" {
		t.Fatalf("merged entry: %v", entry)
	}
	summary := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications/summary", "alice-token", nil), http.StatusOK)
	if summary["unseen_count"] != 1.0 || summary["unread_count"] != 1.0 {
		t.Fatalf("summary: %v", summary)
	}

	b := publishBody("run-4", "alice")
	b["todo_reminder"] = false
	b["link"] = "/task-management?task_id=8"
	b["params"] = map[string]string{"run": "run-4"}
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", b), http.StatusOK)
	list = expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications", "alice-token", nil), http.StatusOK)
	entries = list["entries"].([]any)
	if list["total"] != 2.0 || entries[0].(map[string]any)["repeat_count"] != 1.0 || entries[1].(map[string]any)["repeat_count"] != 3.0 {
		t.Fatalf("another task: %v", list)
	}
}

func TestInboxFlow(t *testing.T) {
	f := newFixture(t)
	for _, key := range []string{"k1", "k2", "k3"} {
		b := publishBody(key, "alice")
		b["todo_reminder"] = key == "k3"
		expectStatus(t, f.do(t, http.MethodPost, publishPath, "", b), http.StatusOK)
	}
	summary := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications/summary", "alice-token", nil), http.StatusOK)
	if summary["unseen_count"] != 2.0 || summary["unread_count"] != 3.0 || summary["unread_non_todo_count"] != 2.0 {
		t.Fatalf("summary: %v", summary)
	}
	page := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications?limit=2", "alice-token", nil), http.StatusOK)
	entries := page["entries"].([]any)
	newest := entries[0].(map[string]any)["id"].(string)
	cursor, _ := page["next_cursor"].(string)
	if len(entries) != 2 || cursor == "" || page["total"] != 3.0 {
		t.Fatalf("first page: %v", page)
	}
	rest := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications?limit=2&cursor="+cursor, "alice-token", nil), http.StatusOK)
	oldest := rest["entries"].([]any)[0].(map[string]any)["id"].(string)
	if len(rest["entries"].([]any)) != 1 || rest["next_cursor"] != nil {
		t.Fatalf("second page: %v", rest)
	}

	post := func(op string, body any) float64 {
		t.Helper()
		return expectStatus(t, f.do(t, http.MethodPost, "/api/notify/v1/me/notifications/"+op, "alice-token", body), http.StatusOK)["updated"].(float64)
	}
	if post("seen", map[string]any{"until_id": newest}) != 3 {
		t.Fatal("seen did not cover every notification up to the newest")
	}
	summary = expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications/summary", "alice-token", nil), http.StatusOK)
	if summary["unseen_count"] != 0.0 || summary["unread_count"] != 3.0 || summary["unread_non_todo_count"] != 2.0 {
		t.Fatalf("summary after seen: %v", summary)
	}
	if post("read", map[string]any{"all": true, "until_id": newest}) != 3 || post("unread", map[string]any{"ids": []string{oldest}}) != 1 {
		t.Fatal("read all or unread")
	}
	unread := expectStatus(t, f.do(t, http.MethodGet, "/api/notify/v1/me/notifications?filter=unread", "alice-token", nil), http.StatusOK)
	if unread["total"] != 1.0 {
		t.Fatalf("unread filter: %v", unread)
	}
	if post("delete", map[string]any{"ids": []string{oldest}}) != 1 || post("restore", map[string]any{"ids": []string{oldest}}) != 1 {
		t.Fatal("delete or restore")
	}
	if post("delete", map[string]any{"ids": []string{oldest, newest}}) != 2 || post("purge", map[string]any{"all": true}) != 2 {
		t.Fatal("delete or purge all")
	}
	if f.logs.Len() != 0 {
		t.Fatalf("user operations wrote logs: %s", f.logs.String())
	}
}

func TestUserRejections(t *testing.T) {
	f := newFixture(t)
	tooMany := make([]string, entity.MaxBatchIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 1)
	}
	cases := []struct {
		name, method, path string
		body               any
		field              string
	}{
		{"bad filter", http.MethodGet, "?filter=closed", nil, "filter"},
		{"limit zero", http.MethodGet, "?limit=0", nil, "limit"},
		{"limit too big", http.MethodGet, "?limit=101", nil, "limit"},
		{"bad cursor", http.MethodGet, "?cursor=%25%25", nil, "cursor"},
		{"numeric id", http.MethodPost, "/read", `{"ids":[1]}`, "ids"},
		{"bad id", http.MethodPost, "/read", map[string]any{"ids": []string{"x"}}, "ids"},
		{"no ids", http.MethodPost, "/delete", map[string]any{"ids": []string{}}, "ids"},
		{"too many ids", http.MethodPost, "/delete", map[string]any{"ids": tooMany}, "ids"},
		{"all and ids", http.MethodPost, "/read", map[string]any{"all": true, "until_id": "5", "ids": []string{"1"}}, "ids"},
		{"read all without until", http.MethodPost, "/read", map[string]any{"all": true}, "until_id"},
		{"seen without until", http.MethodPost, "/seen", map[string]any{}, "until_id"},
		{"delete all", http.MethodPost, "/delete", map[string]any{"all": true}, "all"},
		{"purge all with until", http.MethodPost, "/purge", map[string]any{"all": true, "until_id": "5"}, "until_id"},
		{"body too large", http.MethodPost, "/read", `{"ids":["` + strings.Repeat("1", 20<<10) + `"]}`, "body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.do(t, tc.method, "/api/notify/v1/me/notifications"+tc.path, "alice-token", tc.body)
			body := expectError(t, rec, http.StatusBadRequest, "INVALID_PARAMETER")
			if field := body["details"].([]any)[0].(map[string]any)["field"]; field != tc.field {
				t.Fatalf("field %v, want %s", field, tc.field)
			}
		})
	}
	if f.logs.Len() != 0 {
		t.Fatalf("rejected requests wrote logs: %s", f.logs.String())
	}
}

func TestInternalRoutesAreNotUnderTheUserPrefix(t *testing.T) {
	f := newFixture(t)
	expectError(t, f.do(t, http.MethodPost, "/api/notify/v1/notifications", "", publishBody("k", "alice")), http.StatusNotFound, "RESOURCE_NOT_FOUND")
	expectError(t, f.do(t, http.MethodPost, "/api/notify/v1/in/v1/notifications", "", publishBody("k", "alice")), http.StatusNotFound, "RESOURCE_NOT_FOUND")
	if !strings.HasPrefix(api.InternalPrefix, "/api/notify/in/") || strings.HasPrefix(api.InternalPrefix, api.UserPrefix) {
		t.Fatalf("internal prefix %s overlaps the user prefix %s", api.InternalPrefix, api.UserPrefix)
	}
}

func TestTraceIDJoinsTheCallersTrace(t *testing.T) {
	f := newFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/health/alive", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("x-request-id", "req-from-caller")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Header().Get("x-trace-id") != "4bf92f3577b34da6a3ce929d0e0e4736" || rec.Header().Get("x-request-id") != "req-from-caller" {
		t.Fatalf("headers %v", rec.Header())
	}
}

func TestMetricsEndpoint(t *testing.T) {
	f := newFixture(t)
	expectStatus(t, f.do(t, http.MethodPost, publishPath, "", publishBody("k", "alice")), http.StatusOK)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `bkn_notify_publish_requests_total{source="bkn-safe",result="ok"} 1`) {
		t.Fatalf("metrics: %s", rec.Body.String())
	}
}

func TestChannelSettings(t *testing.T) {
	f := newFixture(t)
	const path = "/api/notify/v1/settings/channels"
	expectError(t, f.do(t, http.MethodGet, path, "", nil), http.StatusUnauthorized, "UNAUTHORIZED")
	body := expectStatus(t, f.do(t, http.MethodPut, path, "alice-token",
		map[string]any{"channel": "email", "mode": "todo"}), http.StatusOK)
	got, _ := json.Marshal(body["entries"])
	want := `[{"available":false,"channel":"email","mode":"todo","reason":"not_configured"},` +
		`{"available":false,"channel":"feishu","mode":"off","reason":"not_configured"}]`
	if string(got) != want {
		t.Fatalf("entries %s", got)
	}
	expectError(t, f.do(t, http.MethodPut, path, "alice-token",
		map[string]any{"channel": "sms", "mode": "all"}), http.StatusBadRequest, "INVALID_PARAMETER")
}

func TestPublishRejectsUnknownChannel(t *testing.T) {
	f := newFixture(t)
	body := publishBody("k1", "alice")
	body["channels"] = []string{"sms"}
	expectError(t, f.do(t, http.MethodPost, publishPath, "", body), http.StatusBadRequest, "INVALID_PARAMETER")
}

func TestChannelSettingStoresTheRequestLanguage(t *testing.T) {
	for header, want := range map[string]string{
		"": "", "en-US": "en-US", "zh-CN,zh;q=0.9,en;q=0.8": "zh-CN", "fr, en;q=0.5": "en-US", "fr": "",
	} {
		f := newFixture(t)
		req := httptest.NewRequest(http.MethodPut, "/api/notify/v1/settings/channels",
			strings.NewReader(`{"channel":"email","mode":"all"}`))
		req.Header.Set("Authorization", "Bearer alice-token")
		req.Header.Set("Accept-Language", header)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		expectStatus(t, rec, http.StatusOK)
		got, err := f.store.ChannelLocale(context.Background(), "alice", entity.ChannelEmail)
		if err != nil || got != want {
			t.Errorf("%q: stored %q, %v; want %q", header, got, err, want)
		}
	}
}
