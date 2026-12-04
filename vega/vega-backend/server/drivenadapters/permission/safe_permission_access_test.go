// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permission

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func newSafeTestClient(t *testing.T, handler http.HandlerFunc) *safeClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newSafeClient(server.URL)
}

func TestNewSafeClientAllowsLongRunningCleanupRequests(t *testing.T) {
	client := newSafeClient("http://bkn-safe")

	assert.Equal(t, 30*time.Second, client.http.Timeout)
}

func TestSafeClientDo(t *testing.T) {
	const diagnostic = "synthetic private response body"
	for _, test := range []struct {
		name          string
		contentLength string
	}{
		{name: "complete body"},
		{name: "truncated body", contentLength: "128"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newSafeTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if test.contentLength != "" {
					w.Header().Set("Content-Length", test.contentLength)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(diagnostic))
			})

			err := client.do(t.Context(), http.MethodPost, "/api/safe/v1/authz/checks", nil, nil)

			var statusErr interface{ HTTPStatusCode() int }
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, http.StatusServiceUnavailable, statusErr.HTTPStatusCode())
			assert.NotContains(t, err.Error(), diagnostic)
		})
	}

	t.Run("rejects invalid JSON", func(t *testing.T) {
		client := newSafeTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(diagnostic))
		})
		var result interfaces.PermissionChecksResponse

		err := client.do(t.Context(), http.MethodPost, "/api/safe/v1/authz/checks", nil, &result)

		require.ErrorIs(t, err, interfaces.ErrInvalidSafeResponse)
		assert.NotContains(t, err.Error(), diagnostic)
	})
}

// TestSafeClientReusesConnectionsUnderConcurrency guards #1907: concurrent
// authorization calls must return their connections to the pool instead of
// opening a new one per request.
func TestSafeClientReusesConnectionsUnderConcurrency(t *testing.T) {
	const workers, rounds = 32, 5
	ctx, cancel := context.WithTimeout(t.Context(), safeHTTPTimeout)
	defer cancel()
	arrived := make(chan struct{}, workers)
	release := make(chan struct{})
	var opened atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	client := newSafeClient(server.URL)
	t.Cleanup(client.http.CloseIdleConnections)

	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NoError(t, client.do(ctx, http.MethodPost, "/api/safe/v1/authz/checks", map[string]any{}, nil))
			}()
		}
		// 每轮先占满连接，再释放响应，避免初始拨号与连接复用交错。
		for range workers {
			select {
			case <-arrived:
			case <-ctx.Done():
				t.Fatal("concurrent requests did not all reach the server: ", ctx.Err())
			}
		}
		for range workers {
			select {
			case release <- struct{}{}:
			case <-ctx.Done():
				t.Fatal("concurrent responses did not finish: ", ctx.Err())
			}
		}
		wg.Wait()
	}
	assert.LessOrEqual(t, opened.Load(), int64(workers),
		"%d concurrent callers over %d rounds opened %d connections", workers, rounds, opened.Load())
}

func TestSafeClientIdleConnectionLimitIsConfigurable(t *testing.T) {
	idle := func() int {
		return newSafeClient("http://bkn-safe").http.Transport.(*http.Transport).MaxIdleConnsPerHost
	}
	assert.Equal(t, defaultSafeMaxIdleConns, idle())
	t.Setenv("BKN_SAFE_MAX_IDLE_CONNS", "16")
	assert.Equal(t, 16, idle())
	t.Setenv("BKN_SAFE_MAX_IDLE_CONNS", "not-a-number")
	assert.Equal(t, defaultSafeMaxIdleConns, idle())
}

func TestSafePermissionAccessResourceParents(t *testing.T) {
	requests := make([]string, 0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"items":[{"resource_id":"resource-1","parent_id":"catalog-1"}],"total":1}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	access := NewPermissionAccess(&common.AppSetting{BknSafeURL: server.URL})
	require.NoError(t, access.UpsertResourceParents(context.Background(), "resource", "catalog", []interfaces.PermissionResourceParent{{
		ResourceID: "resource-1", ParentID: "catalog-1",
	}}))
	require.NoError(t, access.DeleteResourceParents(context.Background(), "resource", []string{"resource-1"}))
	parents, err := access.GetResourceParents(context.Background(), "resource", []string{"resource-1"})
	require.NoError(t, err)
	assert.Equal(t, interfaces.PermissionResourceParent{ResourceID: "resource-1", ParentID: "catalog-1"}, parents["resource-1"])
	assert.Equal(t, []string{
		"PUT /api/safe/v1/authz/resource-parents",
		"DELETE /api/safe/v1/authz/resource-parents",
		"GET /api/safe/v1/authz/resource-parents",
	}, requests)
}

func TestSafePermissionAccessResourceParentsBatches(t *testing.T) {
	putBatchSizes := make([]int, 0, 3)
	deleteBatchSizes := make([]int, 0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			var body struct {
				Items []interfaces.PermissionResourceParent `json:"items"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			putBatchSizes = append(putBatchSizes, len(body.Items))
		case http.MethodDelete:
			var body struct {
				ResourceIDs []string `json:"resource_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			deleteBatchSizes = append(deleteBatchSizes, len(body.ResourceIDs))
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	items := make([]interfaces.PermissionResourceParent, resourceParentBatchSize*2+1)
	ids := make([]string, len(items), len(items)+1)
	for i := range items {
		id := fmt.Sprintf("resource-%d", i)
		items[i] = interfaces.PermissionResourceParent{ResourceID: id, ParentID: "catalog-1"}
		ids[i] = id
	}
	ids = append(ids, ids[0]) // Duplicate IDs must not consume another batch slot.

	access := NewPermissionAccess(&common.AppSetting{BknSafeURL: server.URL})
	require.NoError(t, access.UpsertResourceParents(context.Background(), "resource", "catalog", items))
	require.NoError(t, access.DeleteResourceParents(context.Background(), "resource", ids))

	assert.Equal(t, []int{resourceParentBatchSize, resourceParentBatchSize, 1}, putBatchSizes)
	assert.Equal(t, []int{resourceParentBatchSize, resourceParentBatchSize, 1}, deleteBatchSizes)
}
