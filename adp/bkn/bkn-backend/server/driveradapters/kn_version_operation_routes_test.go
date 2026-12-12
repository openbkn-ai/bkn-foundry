// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

// serviceRoutes serves the routes and middleware of the paid image over HTTP, signed in as one
// user, with v as the version service.
func serviceRoutes(t *testing.T, v *slowVersions) *httptest.Server {
	t.Helper()
	restore := setGinMode()
	t.Cleanup(restore)
	ctrl := gomock.NewController(t)
	auth := bmock.NewMockAuthService(ctrl)
	auth.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).
		Return(hydra.Visitor{ID: "user-1", Type: hydra.VisitorType_User}, nil).AnyTimes()
	ops := newKNVersionOperations()
	ops.wait = 50 * time.Millisecond
	r := &restHandler{appSetting: &common.AppSetting{}, as: auth,
		ats: bmock.NewMockActionTypeService(ctrl), cbs: bmock.NewMockCapabilityBindingService(ctrl),
		kvs: v, versionOps: ops}
	engine := gin.New()
	r.RegisterPublic(engine)
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	return server
}

func postPublish(server *httptest.Server, client *http.Client, key string, async bool) (*http.Response, error) {
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/bkn-backend/v1/knowledge-networks/kn1/versions",
		strings.NewReader(`{"expected_running_version":3,"expected_draft_revision":7}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	if async {
		req.Header.Set("Prefer", "respond-async")
	}
	return client.Do(req)
}

// The failure seen in the field: a client (or proxy) that stops waiting cancels a synchronous
// publish, which then rolls back. Asked to run apart from the request, the same publish ends,
// and its result is read from the operation, through the service's own routes and middleware.
func TestAsyncPublishThroughTheServiceRoutes(t *testing.T) {
	t.Run("a synchronous publish is canceled with its connection", func(t *testing.T) {
		v := &slowVersions{release: make(chan struct{})}
		server := serviceRoutes(t, v)
		_, err := postPublish(server, &http.Client{Timeout: 100 * time.Millisecond}, "k-sync", false)
		if err == nil {
			t.Fatal("the client did not give up")
		}
		time.Sleep(100 * time.Millisecond)
		close(v.release)
		deadline := time.Now().Add(5 * time.Second)
		for v.calls.Load() == 0 || !v.canceled.Load() {
			if time.Now().After(deadline) {
				t.Fatal("the publish did not see its request canceled")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("an async publish outlives its connection", func(t *testing.T) {
		v := &slowVersions{release: make(chan struct{})}
		server := serviceRoutes(t, v)
		resp, err := postPublish(server, http.DefaultClient, "k-async", true)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted || resp.Header.Get("Location") == "" {
			t.Fatalf("start: %d, Location %q", resp.StatusCode, resp.Header.Get("Location"))
		}
		poll := func() *http.Response {
			req, _ := http.NewRequest(http.MethodGet, server.URL+resp.Header.Get("Location"), nil)
			req.Header.Set("Authorization", "Bearer token")
			got, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		running := poll()
		running.Body.Close()
		if running.StatusCode != http.StatusAccepted || running.Header.Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("running: %d, Cache-Control %q", running.StatusCode, running.Header.Get("Cache-Control"))
		}
		close(v.release)
		deadline := time.Now().Add(5 * time.Second)
		for {
			done := poll()
			body, _ := io.ReadAll(done.Body)
			done.Body.Close()
			if done.StatusCode != http.StatusAccepted {
				if done.StatusCode != http.StatusCreated || !strings.Contains(string(body), `"version":4`) {
					t.Fatalf("done: %d %s", done.StatusCode, body)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("still running")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if v.canceled.Load() || v.calls.Load() != 1 {
			t.Fatalf("canceled %v, calls %d", v.canceled.Load(), v.calls.Load())
		}
	})
}
