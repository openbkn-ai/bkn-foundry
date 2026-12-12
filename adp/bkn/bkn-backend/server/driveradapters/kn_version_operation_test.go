// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// slowVersions publishes once release is closed, or fails with fail.
type slowVersions struct {
	interfaces.KNVersionService
	release  chan struct{}
	fail     error
	calls    atomic.Int32
	canceled atomic.Bool
	panics   bool
}

func (v *slowVersions) Publish(ctx context.Context, _ string, req *interfaces.KNPublishRequest) (*interfaces.KNPublishResult, error) {
	v.calls.Add(1)
	if v.panics {
		panic("boom")
	}
	if v.release != nil {
		<-v.release
	}
	v.canceled.Store(ctx.Err() != nil)
	if v.fail != nil {
		return nil, v.fail
	}
	return &interfaces.KNPublishResult{KNVersion: &interfaces.KNVersion{Version: 4, Label: req.Label}}, nil
}

func (v *slowVersions) Enable(context.Context, string, *interfaces.KNEnableVersioningRequest) (*interfaces.KNVersioningView, error) {
	v.calls.Add(1)
	return &interfaces.KNVersioningView{Enabled: true, RunningVersion: 1}, nil
}

func (*slowVersions) GetState(context.Context, string) (*interfaces.KNVersioningView, error) {
	return &interfaces.KNVersioningView{Enabled: true}, nil
}

func versionOperationEngine(v *slowVersions, wait time.Duration) *gin.Engine {
	gin.SetMode(gin.TestMode)
	ops := newKNVersionOperations()
	ops.wait = wait
	r := &restHandler{kvs: v, versionOps: ops}
	engine := gin.New()
	group := engine.Group("/api/bkn-backend/v1/knowledge-networks/:kn_id")
	plain := func(handle func(*gin.Context, context.Context)) gin.HandlerFunc {
		return func(c *gin.Context) { handle(c, c.Request.Context()) }
	}
	group.POST("/versioning", plain(r.enableKNVersioning))
	group.POST("/versions", plain(r.publishKNVersion))
	group.GET("/versioning/operations/:key", plain(r.getKNVersionOperation))
	return engine
}

func publishRequest(ctx context.Context, key string, async bool) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/v1/knowledge-networks/kn1/versions",
		strings.NewReader(`{"expected_running_version":3,"expected_draft_revision":7,"label":"v4"}`)).WithContext(ctx)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if async {
		req.Header.Set("Prefer", "wait=1, respond-async")
	}
	return req
}

func serve(engine *gin.Engine, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	return recorder
}

func operationStatus(engine *gin.Engine, key string) *httptest.ResponseRecorder {
	return serve(engine, httptest.NewRequest(http.MethodGet,
		"/api/bkn-backend/v1/knowledge-networks/kn1/versioning/operations/"+key, nil))
}

func versionOf(t *testing.T, body []byte) int {
	t.Helper()
	var result struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return result.Version
}

func TestPublishWithoutAsyncPreferenceAnswersWhenDone(t *testing.T) {
	v := &slowVersions{}
	engine := versionOperationEngine(v, time.Millisecond)
	for _, req := range []*http.Request{
		publishRequest(context.Background(), "k1", false),
		publishRequest(context.Background(), "", true),
	} {
		recorder := serve(engine, req)
		if recorder.Code != http.StatusCreated || versionOf(t, recorder.Body.Bytes()) != 4 {
			t.Fatalf("code %d body %s", recorder.Code, recorder.Body)
		}
	}
}

func TestAsyncPublishThatEndsInTimeAnswersAsBefore(t *testing.T) {
	v := &slowVersions{}
	recorder := serve(versionOperationEngine(v, time.Minute), publishRequest(context.Background(), "k1", true))
	if recorder.Code != http.StatusCreated || versionOf(t, recorder.Body.Bytes()) != 4 {
		t.Fatalf("code %d body %s", recorder.Code, recorder.Body)
	}
}

// A long publish outlives the request that started it: the proxy's cancel no longer rolls it
// back, and the operation answers what the request would have.
func TestAsyncPublishOutlivesItsRequest(t *testing.T) {
	v := &slowVersions{release: make(chan struct{})}
	engine := versionOperationEngine(v, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())

	started := serve(engine, publishRequest(ctx, "k1", true))
	if started.Code != http.StatusAccepted {
		t.Fatalf("start code %d body %s", started.Code, started.Body)
	}
	if location := started.Header().Get("Location"); location != "/api/bkn-backend/v1/knowledge-networks/kn1/versioning/operations/k1" {
		t.Fatalf("Location %q", location)
	}
	cancel()
	if running := operationStatus(engine, "k1"); running.Code != http.StatusAccepted ||
		!strings.Contains(running.Body.String(), `"running"`) {
		t.Fatalf("running code %d body %s", running.Code, running.Body)
	}
	// Repeating the request with its key while it runs does not publish twice.
	if again := serve(engine, publishRequest(context.Background(), "k1", true)); again.Code != http.StatusAccepted {
		t.Fatalf("repeat code %d", again.Code)
	}

	close(v.release)
	done := waitForOperation(t, engine, "k1")
	if done.Code != http.StatusCreated || versionOf(t, done.Body.Bytes()) != 4 {
		t.Fatalf("done code %d body %s", done.Code, done.Body)
	}
	if v.canceled.Load() {
		t.Fatal("the publish saw its request canceled")
	}
	if calls := v.calls.Load(); calls != 1 {
		t.Fatalf("published %d times", calls)
	}
}

func TestAsyncPublishFailureAnswersTheErrorAndCanRunAgain(t *testing.T) {
	refused := httperrors.NewHTTPError(context.Background(), http.StatusConflict,
		berrors.BknBackend_KNVersion_DraftRevisionMismatch)
	v := &slowVersions{release: make(chan struct{}), fail: refused}
	engine := versionOperationEngine(v, 10*time.Millisecond)
	if started := serve(engine, publishRequest(context.Background(), "k1", true)); started.Code != http.StatusAccepted {
		t.Fatalf("start code %d", started.Code)
	}
	close(v.release)
	done := waitForOperation(t, engine, "k1")
	if done.Code != http.StatusConflict || !strings.Contains(done.Body.String(), berrors.BknBackend_KNVersion_DraftRevisionMismatch) {
		t.Fatalf("done code %d body %s", done.Code, done.Body)
	}
	v.fail = nil
	if again := serve(engine, publishRequest(context.Background(), "k1", true)); again.Code != http.StatusCreated {
		t.Fatalf("retry code %d body %s", again.Code, again.Body)
	}
	if calls := v.calls.Load(); calls != 2 {
		t.Fatalf("published %d times, want the failed run and the retry", calls)
	}
}

func TestAsyncPublishPanicIsAnInternalError(t *testing.T) {
	engine := versionOperationEngine(&slowVersions{panics: true}, time.Minute)
	recorder := serve(engine, publishRequest(context.Background(), "k1", true))
	if recorder.Code != http.StatusInternalServerError ||
		!strings.Contains(recorder.Body.String(), berrors.BknBackend_KNVersion_InternalError) {
		t.Fatalf("code %d body %s", recorder.Code, recorder.Body)
	}
}

func TestAsyncEnable(t *testing.T) {
	engine := versionOperationEngine(&slowVersions{}, time.Minute)
	req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/v1/knowledge-networks/kn1/versioning", nil)
	req.Header.Set("Idempotency-Key", "k1")
	req.Header.Set("Prefer", "respond-async")
	if recorder := serve(engine, req); recorder.Code != http.StatusCreated {
		t.Fatalf("code %d body %s", recorder.Code, recorder.Body)
	}
	if recorder := operationStatus(engine, "k1"); recorder.Code != http.StatusCreated {
		t.Fatalf("status code %d body %s", recorder.Code, recorder.Body)
	}
}

func TestUnknownVersionOperation(t *testing.T) {
	recorder := operationStatus(versionOperationEngine(&slowVersions{}, time.Minute), "nope")
	if recorder.Code != http.StatusNotFound ||
		!strings.Contains(recorder.Body.String(), berrors.BknBackend_KNVersion_OperationNotFound) {
		t.Fatalf("code %d body %s", recorder.Code, recorder.Body)
	}
}

func TestEndedVersionOperationsAreForgottenAfterAnHour(t *testing.T) {
	now := time.Unix(1000, 0)
	ops := newKNVersionOperations()
	ops.now = func() time.Time { return now }
	op := ops.start(context.Background(), "kn1", "k1", func(context.Context) knVersionOutcome {
		return knVersionOutcome{status: http.StatusCreated}
	})
	<-op.done
	now = now.Add(knVersionOperationKeep - time.Second)
	if ops.find("kn1", "k1") == nil {
		t.Fatal("forgotten too early")
	}
	now = now.Add(2 * time.Second)
	if ops.find("kn1", "k1") != nil {
		t.Fatal("kept past an hour")
	}
}

func TestPrefersAsync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for header, want := range map[string]bool{
		"":                             false,
		"respond-async":                true,
		"Respond-Async":                true,
		"wait=5, respond-async":        true,
		"return=minimal":               false,
		"respond-async-later":          false,
		"respond-async; foo=bar":       true,
		"return=minimal,respond-async": true,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		if header != "" {
			c.Request.Header.Set("Prefer", header)
		}
		if got := prefersAsync(c); got != want {
			t.Errorf("%q: %v, want %v", header, got, want)
		}
	}
}

func waitForOperation(t *testing.T, engine *gin.Engine, key string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		recorder := operationStatus(engine, key)
		if recorder.Code != http.StatusAccepted {
			return recorder
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s still running", key)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
