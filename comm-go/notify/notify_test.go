// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// fakeNotify records the requests bkn-notify would get and answers with the
// status that status returns for the n-th request (from 1).
type fakeNotify struct {
	t      *testing.T
	status func(n int) int
	block  chan struct{}
	// reply is the response body; {} when empty.
	reply string

	mu       sync.Mutex
	requests []fakeRequest
	calls    atomic.Int32
}

type fakeRequest struct {
	path   string
	header http.Header
	body   map[string]any
}

func (f *fakeNotify) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(f.calls.Add(1))
	if f.block != nil {
		select {
		case <-f.block:
		case <-r.Context().Done():
			return
		}
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		f.t.Errorf("body is not JSON: %s", raw)
	}
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{path: r.URL.Path, header: r.Header.Clone(), body: body})
	f.mu.Unlock()
	status := http.StatusOK
	if f.status != nil {
		status = f.status(n)
	}
	w.WriteHeader(status)
	reply := f.reply
	if reply == "" {
		reply = `{}`
	}
	_, _ = w.Write([]byte(reply))
}

func (f *fakeNotify) got() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

type memLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *memLog) Warnf(template string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(template, args...))
}

func (l *memLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func fastLimits() limits {
	l := defaultLimits()
	l.backoff = time.Millisecond
	l.attemptTimeout = 500 * time.Millisecond
	return l
}

func start(t *testing.T, f *fakeNotify, l limits) (*client, *memLog) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	log := &memLog{}
	c := newClient(Config{BaseURL: srv.URL + "/", Source: "vega-backend", Logger: log}, l)
	return c, log
}

func failed() Notification {
	return Notification{
		Kind:          "vega-backend.build_task.failed",
		DedupKey:      "task-1:failed:1765432100",
		Recipients:    []string{"u1"},
		Params:        map[string]string{"task_name": "orders"},
		FallbackTitle: "索引构建任务失败：orders",
		Link:          "/task-management?tab=index-build&task_id=task-1",
		Actions:       []Action{{ID: "view_failure", FallbackLabel: "查看失败原因", Link: "/task-management?tab=index-build&task_id=task-1"}},
	}
}

func TestEmptyURLDoesNothing(t *testing.T) {
	pub := NewPublisher(Config{Source: "vega-backend"})
	if _, ok := pub.(noop); !ok {
		t.Fatalf("got %T, want noop", pub)
	}
	if err := pub.Publish(context.Background(), Notification{}); err != nil {
		t.Fatalf("noop publish: %v", err)
	}
}

func TestPublishSendsTheNotification(t *testing.T) {
	f := &fakeNotify{}
	c, _ := start(t, f, fastLimits())
	if err := c.Publish(context.Background(), failed()); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.got()
	if len(got) != 1 || got[0].path != publishPath {
		t.Fatalf("requests = %+v", got)
	}
	body := got[0].body
	want := map[string]any{
		"source": "vega-backend", "kind": "vega-backend.build_task.failed", "dedup_key": "task-1:failed:1765432100",
		"fallback_title": "索引构建任务失败：orders", "link": "/task-management?tab=index-build&task_id=task-1",
	}
	for key, value := range want {
		if body[key] != value {
			t.Errorf("%s = %v, want %v", key, body[key], value)
		}
	}
	if _, ok := body["todo_reminder"]; ok {
		t.Errorf("todo_reminder sent while false")
	}
	actions := body["actions"].([]any)
	if action := actions[0].(map[string]any); action["id"] != "view_failure" || action["fallback_label"] != "查看失败原因" {
		t.Errorf("actions = %v", actions)
	}
	if got[0].header.Get("Content-Type") != "application/json" {
		t.Errorf("content type = %q", got[0].header.Get("Content-Type"))
	}
}

func TestManyRecipientsAreSplit(t *testing.T) {
	f := &fakeNotify{}
	c, _ := start(t, f, fastLimits())
	n := failed()
	n.Recipients = nil
	for i := 0; i < 150; i++ {
		n.Recipients = append(n.Recipients, fmt.Sprintf("u%d", i))
	}
	if err := c.Publish(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	_ = c.Shutdown(context.Background())
	total := 0
	for _, r := range f.got() {
		count := len(r.body["recipients"].([]any))
		if count > maxRecipients {
			t.Errorf("request with %d recipients", count)
		}
		total += count
	}
	if len(f.got()) != 2 || total != 150 {
		t.Fatalf("got %d requests with %d recipients, want 2 with 150", len(f.got()), total)
	}
}

func TestDisplayTextIsCut(t *testing.T) {
	r := NewRecorder("vega-backend")
	n := failed()
	n.FallbackTitle = strings.Repeat("任", 250)
	n.Params = map[string]string{"task_name": strings.Repeat("a", 600)}
	n.Actions[0].FallbackLabel = strings.Repeat("看", 25)
	if err := r.Publish(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	got := r.Published()[0]
	checks := []struct {
		text string
		max  int
	}{{got.FallbackTitle, maxFallbackTitle}, {got.Params["task_name"], maxParamValue}, {got.Actions[0].FallbackLabel, maxFallbackLabel}}
	for _, c := range checks {
		if utf8.RuneCountInString(c.text) != c.max || !strings.HasSuffix(c.text, "…") {
			t.Errorf("%q: %d characters, want %d ending with an ellipsis", c.text, utf8.RuneCountInString(c.text), c.max)
		}
	}
	if len(n.FallbackTitle) == len(got.FallbackTitle) || utf8.RuneCountInString(n.Params["task_name"]) != 600 {
		t.Errorf("the caller's notification was changed")
	}
}

func TestInvalidFieldsAreRefused(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*Notification)
		field string
	}{
		{"kind of another source", func(n *Notification) { n.Kind = "bkn-safe.request.created" }, "kind"},
		{"kind without event", func(n *Notification) { n.Kind = "vega-backend." }, "kind"},
		{"empty dedup key", func(n *Notification) { n.DedupKey = "" }, "dedup_key"},
		{"non-ASCII dedup key", func(n *Notification) { n.DedupKey = "任务:failed" }, "dedup_key"},
		{"no recipients", func(n *Notification) { n.Recipients = nil }, "recipients"},
		{"empty recipient", func(n *Notification) { n.Recipients = []string{""} }, "recipients"},
		{"blank title", func(n *Notification) { n.FallbackTitle = " " }, "fallback_title"},
		{"absolute link", func(n *Notification) { n.Link = "https://evil.example" }, "link"},
		{"encoded leading //", func(n *Notification) { n.Link = "/%2f%2fevil.example" }, "link"},
		{"dot segment", func(n *Notification) { n.Link = "/a/%2e%2e/b" }, "link"},
		{"three actions", func(n *Notification) { n.Actions = append(n.Actions, n.Actions[0], n.Actions[0]) }, "actions"},
		{"duplicate action", func(n *Notification) { n.Actions = append(n.Actions, n.Actions[0]) }, "actions.id"},
		{"action without link", func(n *Notification) { n.Actions[0].Link = "" }, "actions.link"},
		{"params too large", func(n *Notification) {
			n.Params = map[string]string{}
			for i := 0; i < 10; i++ {
				n.Params[fmt.Sprintf("p%d", i)] = strings.Repeat("a", maxParamValue)
			}
		}, "params"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := failed()
			n.Actions = append([]Action(nil), n.Actions...)
			tc.edit(&n)
			err := NewRecorder("vega-backend").Publish(context.Background(), n)
			if err == nil || !strings.Contains(err.Error(), "invalid "+tc.field+":") {
				t.Fatalf("err = %v, want invalid %s", err, tc.field)
			}
		})
	}
	if err := NewRecorder("Vega").Publish(context.Background(), failed()); err == nil {
		t.Errorf("an invalid source was accepted")
	}
}

func TestCloseReminder(t *testing.T) {
	f := &fakeNotify{}
	c, _ := start(t, f, fastLimits())
	ctx := context.Background()
	if err := c.CloseReminder(ctx, "req-1:created"); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseReminder(ctx, "req-1:created", OnlyFor("u2")); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseReminder(ctx, "req-1:created", OnlyFor()); err == nil {
		t.Errorf("OnlyFor without recipients was accepted")
	}
	if err := c.CloseReminder(ctx, "req-1:created", OnlyFor(nil...)); err == nil {
		t.Errorf("OnlyFor with a nil slice was accepted")
	}
	_ = c.Shutdown(ctx)
	got := f.got()
	if len(got) != 2 {
		t.Fatalf("requests = %+v", got)
	}
	everyone, some := got[0].body, got[1].body
	if got[1].body["recipients"] == nil {
		everyone, some = some, everyone
	}
	if _, ok := everyone["recipients"]; ok {
		t.Errorf("close for everyone sent recipients: %v", everyone)
	}
	if fmt.Sprint(some["recipients"]) != "[u2]" || some["source"] != "vega-backend" {
		t.Errorf("close for u2 sent %v", some)
	}
	for _, r := range got {
		if r.path != closePath {
			t.Errorf("path = %s", r.path)
		}
	}
}

// A reminder closed for one recipient right after it is published must reach
// bkn-notify after the publication, even when the publication is retried:
// bkn-notify closes only the copies already written, so a publication that
// lands later leaves that recipient's copy open.
func TestRequestsOfAKeyKeepTheirOrder(t *testing.T) {
	var (
		mu    sync.Mutex
		tried = map[string]bool{}
		order []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DedupKey string `json:"dedup_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == publishPath && !tried[body.DedupKey] {
			// The first attempt of each publication fails and is retried.
			tried[body.DedupKey] = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		order = append(order, r.URL.Path+" "+body.DedupKey)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	l := fastLimits()
	l.backoff = 20 * time.Millisecond
	c := newClient(Config{BaseURL: srv.URL, Source: "vega-backend", Logger: &memLog{}}, l)
	ctx := context.Background()
	const keys = 8
	for i := 0; i < keys; i++ {
		n := failed()
		n.DedupKey = fmt.Sprintf("req-%d:created", i)
		n.Recipients = []string{"u1", "u2"}
		if err := c.Publish(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := c.CloseReminder(ctx, n.DedupKey, OnlyFor("u1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2*keys {
		t.Fatalf("delivered %v", order)
	}
	published := map[string]bool{}
	for _, got := range order {
		path, key, _ := strings.Cut(got, " ")
		if path == publishPath {
			published[key] = true
		} else if !published[key] {
			t.Errorf("%s was closed before it was published: %v", key, order)
		}
	}
}

func TestRetriesServerErrors(t *testing.T) {
	f := &fakeNotify{status: func(n int) int {
		if n < 3 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}}
	c, log := start(t, f, fastLimits())
	_ = c.Publish(context.Background(), failed())
	_ = c.Shutdown(context.Background())
	if f.calls.Load() != 3 || len(f.got()) != 3 {
		t.Fatalf("calls = %d, want 3", f.calls.Load())
	}
	if lines := log.all(); len(lines) != 0 {
		t.Errorf("logged %v", lines)
	}
}

func TestGivesUpAfterThreeRetries(t *testing.T) {
	f := &fakeNotify{status: func(int) int { return http.StatusInternalServerError }}
	c, log := start(t, f, fastLimits())
	_ = c.Publish(context.Background(), failed())
	_ = c.Shutdown(context.Background())
	if f.calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", f.calls.Load())
	}
	if lines := log.all(); len(lines) != 1 || !strings.Contains(lines[0], "dropped 1 notification request(s): failed") {
		t.Errorf("log = %v", lines)
	}
}

func TestDoesNotRetryRejections(t *testing.T) {
	f := &fakeNotify{status: func(int) int { return http.StatusBadRequest },
		reply: `{"error_code":"Notify.InvalidParameter.Link","message":"` + strings.Repeat("x", 300) + `"}`}
	c, log := start(t, f, fastLimits())
	_ = c.Publish(context.Background(), failed())
	_ = c.Shutdown(context.Background())
	if f.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", f.calls.Load())
	}
	// The line says which notification and which rule, and keeps the
	// response short.
	lines := log.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "rejected; last: vega-backend.build_task.failed: status 400: {\"error_code\":\"Notify.InvalidParameter.Link\"") {
		t.Fatalf("log = %v", lines)
	}
	if strings.Count(lines[0], "x") > maxErrorBody {
		t.Errorf("log kept %d bytes of the body", strings.Count(lines[0], "x"))
	}
}

func TestDropCountsAreLoggedWithoutANewDrop(t *testing.T) {
	f := &fakeNotify{block: make(chan struct{})}
	l := fastLimits()
	l.queue, l.workers, l.logEvery = 1, 1, 50*time.Millisecond
	c, log := start(t, f, l)
	ctx := context.Background()
	_ = c.Publish(ctx, failed())
	waitFor(t, func() bool { return f.calls.Load() == 1 })
	_ = c.Publish(ctx, failed())
	for i := 0; i < 3; i++ {
		_ = c.CloseReminder(ctx, "req-1:created")
	}
	// The first drop is logged at once; the other two by the next interval.
	waitFor(t, func() bool { return len(log.all()) == 2 })
	lines := log.all()
	if !strings.Contains(lines[0], "dropped 1 notification request(s): queue_full; last: close req-1:created") ||
		!strings.Contains(lines[1], "dropped 2 notification request(s): queue_full") {
		t.Errorf("log = %v", lines)
	}
	close(f.block)
	_ = c.Shutdown(ctx)
	if got := len(log.all()); got != 2 {
		t.Errorf("log after shutdown = %v", log.all())
	}
}

func TestRetriesUnreachableService(t *testing.T) {
	log := &memLog{}
	c := newClient(Config{BaseURL: "http://127.0.0.1:1", Source: "vega-backend", Logger: log}, fastLimits())
	_ = c.Publish(context.Background(), failed())
	_ = c.Shutdown(context.Background())
	if lines := log.all(); len(lines) != 1 || !strings.Contains(lines[0], "failed") {
		t.Errorf("log = %v", lines)
	}
}

func TestFullQueueDropsAndLogsOncePerInterval(t *testing.T) {
	f := &fakeNotify{block: make(chan struct{})}
	l := fastLimits()
	l.queue, l.workers = 1, 1
	c, log := start(t, f, l)
	ctx := context.Background()
	_ = c.Publish(ctx, failed())
	waitFor(t, func() bool { return f.calls.Load() == 1 }) // the worker holds the first
	_ = c.Publish(ctx, failed())                           // fills the queue
	for i := 0; i < 5; i++ {
		if err := c.Publish(ctx, failed()); err != nil {
			t.Fatalf("a full queue returned %v", err)
		}
	}
	if lines := log.all(); len(lines) != 1 || !strings.Contains(lines[0], "dropped 1 notification request(s): queue_full") {
		t.Fatalf("log = %v", lines)
	}
	close(f.block)
	_ = c.Shutdown(ctx)
	lines := log.all()
	if len(lines) != 2 || !strings.Contains(lines[1], "dropped 4 notification request(s): queue_full") {
		t.Errorf("log after shutdown = %v", lines)
	}
	if len(f.got()) != 2 {
		t.Errorf("delivered %d, want 2", len(f.got()))
	}
}

func TestShutdownGivesUpOnAStuckService(t *testing.T) {
	f := &fakeNotify{block: make(chan struct{})}
	defer close(f.block)
	l := fastLimits()
	l.workers = 1
	l.attemptTimeout = time.Minute
	l.shutdownTimeout = 100 * time.Millisecond
	c, log := start(t, f, l)
	ctx := context.Background()
	_ = c.Publish(ctx, failed())
	_ = c.Publish(ctx, failed())
	waitFor(t, func() bool { return f.calls.Load() == 1 })
	began := time.Now()
	if err := c.Shutdown(ctx); err == nil {
		t.Errorf("shutdown reported no loss")
	}
	if waited := time.Since(began); waited > 2*time.Second {
		t.Errorf("shutdown took %s", waited)
	}
	if lines := strings.Join(log.all(), "\n"); !strings.Contains(lines, "shutdown") {
		t.Errorf("log = %v", lines)
	}
	if err := c.Publish(ctx, failed()); err != nil {
		t.Errorf("publish after shutdown returned %v", err)
	}
	if err := c.Shutdown(ctx); err != nil {
		t.Errorf("second shutdown returned %v", err)
	}
}

func TestTraceIsPropagated(t *testing.T) {
	previous := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer otel.SetTextMapPropagator(previous)

	traceID, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	spanID, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled,
	}))
	ctx, cancel := context.WithCancel(ctx)
	f := &fakeNotify{}
	c, _ := start(t, f, fastLimits())
	_ = c.Publish(ctx, failed())
	cancel() // the caller's request ends; delivery goes on
	_ = c.Shutdown(context.Background())
	got := f.got()
	if len(got) != 1 || !strings.Contains(got[0].header.Get("Traceparent"), "0af7651916cd43dd8448eb211c80319c") {
		t.Fatalf("requests = %+v", got)
	}
}

func TestRecorderKeepsCalls(t *testing.T) {
	r := NewRecorder("bkn-safe")
	ctx := context.Background()
	n := Notification{Kind: "bkn-safe.permission_request.created", DedupKey: "req-1:created", Recipients: []string{"u1", "u2"}, FallbackTitle: "t", TodoReminder: true}
	if err := r.Publish(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := r.CloseReminder(ctx, "req-1:created", OnlyFor("u1")); err != nil {
		t.Fatal(err)
	}
	if err := r.CloseReminder(ctx, "req-1:created"); err != nil {
		t.Fatal(err)
	}
	if got := r.Published(); len(got) != 1 || !got[0].TodoReminder {
		t.Errorf("published = %+v", got)
	}
	closed := r.Closed()
	if len(closed) != 2 || fmt.Sprint(closed[0].Recipients) != "[u1]" || closed[1].Recipients != nil {
		t.Errorf("closed = %+v", closed)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
