// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package query_control

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/mariadb"
)

func TestCursorSessionManagerAcquire(t *testing.T) {
	t.Run("returns not found for an expired cursor owned by another account", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		atomic.StoreInt64(&session.ExpiresAtSec, 0)

		got, err := manager.acquireForOwner(session.ID, cursorTestAccount("account-2"))
		require.ErrorIs(t, err, errCursorSessionNotFound)
		assert.Nil(t, got)
	})

	t.Run("rejects expired session", func(t *testing.T) {
		manager := NewCursorSessionManager(10, 9)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", []string{"resource-1"}, 100, 60, 30)
		require.NoError(t, err)
		t.Cleanup(func() { manager.Remove(session.ID) })

		got, ok := manager.acquire(session.ID)
		require.True(t, ok)
		assert.Equal(t, session, got)
		manager.Release(got)
		session.ExpiresAtSec = time.Now().Add(-time.Second).Unix()
		_, ok = manager.acquire(session.ID)
		assert.False(t, ok)
	})

	t.Run("retains active expired session", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		t.Cleanup(func() { manager.Remove(session.ID) })
		atomic.StoreInt64(&session.ExpiresAtSec, time.Now().Add(-time.Second).Unix())

		session.Lock()
		defer session.Unlock()
		got, err := manager.acquireForOwner(session.ID, session.Owner)
		assert.ErrorIs(t, err, errCursorSessionNotFound)
		assert.Nil(t, got)
		assert.ErrorIs(t, manager.closeForAccount(session.Owner, session.ID), errCursorSessionNotFound)
		assert.Contains(t, manager.sessions, session.ID)
	})

	t.Run("is exclusive", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		t.Cleanup(func() { manager.Remove(session.ID) })

		acquired, ok := manager.acquire(session.ID)
		require.True(t, ok)
		assert.Equal(t, session, acquired)

		_, ok = manager.acquire(session.ID)
		assert.False(t, ok)

		manager.Release(acquired)
		reacquired, ok := manager.acquire(session.ID)
		require.True(t, ok)
		assert.Equal(t, session, reacquired)
		manager.Release(reacquired)
	})
}

func TestCursorSessionManagerRegisterQueryCursor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		accountLimit int
	}{
		{name: "at account capacity", accountLimit: 1},
		{name: "with account capacity remaining", accountLimit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewCursorSessionManager(3, tc.accountLimit)
			ctx := cursorTestContext(t.Context(), "account")
			session, err := NewQueryCursor(ctx, "catalog", interfaces.PagingRequest{Limit: 1}, 0)
			require.NoError(t, err)
			require.NoError(t, manager.RegisterQueryCursor(ctx, session))
			id := session.ID
			expiresAt := atomic.LoadInt64(&session.ExpiresAtSec)
			require.NotEmpty(t, id)

			assert.ErrorIs(t, manager.RegisterQueryCursor(ctx, session), errCursorSessionAlreadyRegistered)
			assert.Equal(t, id, session.ID)
			assert.Equal(t, expiresAt, atomic.LoadInt64(&session.ExpiresAtSec))
			assert.Equal(t, 1, manager.ActiveCount())

			acquired, err := manager.Acquire(ctx, id)
			require.NoError(t, err)
			assert.Same(t, session, acquired)
			manager.Release(acquired)
			require.NoError(t, manager.CloseCursorSession(ctx, id))
			assert.Zero(t, manager.ActiveCount())
			assert.Empty(t, manager.accountSessionCounts)
		})
	}

	t.Run("can retry a new session after quota is freed", func(t *testing.T) {
		manager := NewCursorSessionManager(1, 1)
		ctx := cursorTestContext(t.Context(), "account")
		paging := interfaces.PagingRequest{Limit: 1}
		first, err := NewQueryCursor(ctx, "catalog", paging, 0)
		require.NoError(t, err)
		require.NoError(t, manager.RegisterQueryCursor(ctx, first))
		second, err := NewQueryCursor(ctx, "catalog", paging, 0)
		require.NoError(t, err)

		var failure *httperrors.HTTPError
		require.ErrorAs(t, manager.RegisterQueryCursor(ctx, second), &failure)
		assert.Equal(t, verrors.VegaBackend_Query_CursorSessionLimitExceeded, failure.ErrorCode)
		assert.Empty(t, second.ID)
		assert.Zero(t, atomic.LoadInt64(&second.ExpiresAtSec))

		require.NoError(t, manager.CloseCursorSession(ctx, first.ID))
		require.NoError(t, manager.RegisterQueryCursor(ctx, second))
		require.NotEmpty(t, second.ID)
		require.NoError(t, manager.CloseCursorSession(ctx, second.ID))
		assert.Zero(t, manager.ActiveCount())
	})
}

func TestCursorSessionManagerCreate(t *testing.T) {
	t.Run("rejects new session at capacity", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		first, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		second, err := manager.create(cursorTestAccount("account-2"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)

		got, ok := manager.acquire(first.ID)
		require.True(t, ok)
		manager.Release(got)
		third, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorSessionLimitReached)
		assert.Nil(t, third)

		got, ok = manager.acquire(second.ID)
		assert.True(t, ok)
		manager.Release(got)
		got, ok = manager.acquire(first.ID)
		require.True(t, ok)
		assert.Equal(t, first, got)
		manager.Release(got)
	})
	t.Run("expired session counts toward capacity until reclaimed", func(t *testing.T) {
		manager := NewCursorSessionManager(1, 1)
		session, err := manager.create(cursorTestAccount("account"), "catalog", nil, 1, 60, 30)
		require.NoError(t, err)
		atomic.StoreInt64(&session.ExpiresAtSec, 0)

		_, err = manager.create(cursorTestAccount("account"), "catalog", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorSessionLimitReached)
		assert.Contains(t, manager.sessions, session.ID)
	})
	t.Run("one account cannot exhaust another account's share", func(t *testing.T) {
		manager := NewCursorSessionManager(3, 2)
		first, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		_, err = manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		_, err = manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorAccountLimitReached)
		_, err = manager.create(cursorTestAccount("account-b"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		_, err = manager.create(cursorTestAccount("account-b"), "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorSessionLimitReached)
		manager.Remove(first.ID)
		_, err = manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
	})
	t.Run("raw query and resource data share the account quota", func(t *testing.T) {
		manager := NewCursorSessionManager(4, 1)
		_, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1"}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
		_, err = manager.createResourceData(cursorTestAccount("account-a"), resource, nil, params)
		require.ErrorIs(t, err, errCursorAccountLimitReached)
		_, err = manager.createResourceData(cursorTestAccount("account-b"), resource, nil, params)
		assert.NoError(t, err)
	})
	t.Run("account quota uses ID and type", func(t *testing.T) {
		manager := NewCursorSessionManager(4, 1)
		owner := cursorTestAccount("account-a")
		owner.Name = "original display name"
		session, err := manager.create(owner, "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		assert.Equal(t, cursorTestAccount("account-a"), session.Owner)

		owner.Name = "new display name"
		_, err = manager.create(owner, "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorAccountLimitReached)

		owner.Type = interfaces.ProxyAccountTypeApp
		_, err = manager.create(owner, "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
	})
	t.Run("resource data assigns quota and ownership to the caller", func(t *testing.T) {
		manager := NewCursorSessionManager(4, 1)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1"}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
		first, err := manager.createResourceData(cursorTestAccount("caller-a"), resource, nil, params)
		require.NoError(t, err)
		assert.Equal(t, cursorTestAccount("caller-a"), first.Owner)
		_, err = manager.createResourceData(cursorTestAccount("caller-a"), resource, nil, params)
		require.ErrorIs(t, err, errCursorAccountLimitReached)
		second, err := manager.createResourceData(cursorTestAccount("caller-b"), resource, nil, params)
		require.NoError(t, err)
		assert.Equal(t, cursorTestAccount("caller-b"), second.Owner)
		assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("caller-b"), first.ID), errCursorSessionForbidden)
	})
	t.Run("concurrent requests cannot exceed the account quota", func(t *testing.T) {
		manager := NewCursorSessionManager(20, 2)
		var workers sync.WaitGroup
		results := make(chan error, 10)
		for i := 0; i < 10; i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				_, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
				results <- err
			}()
		}
		workers.Wait()
		close(results)
		created := 0
		for err := range results {
			if err == nil {
				created++
			} else {
				assert.ErrorIs(t, err, errCursorAccountLimitReached)
			}
		}
		assert.Equal(t, 2, created)
		_, err := manager.create(cursorTestAccount("account-b"), "catalog-1", nil, 1, 60, 30)
		assert.NoError(t, err)
	})
}

func TestCursorSessionManagerConfigure(t *testing.T) {
	t.Run("clamps account limit below global limit", func(t *testing.T) {
		manager := NewCursorSessionManager(3, 5)
		_, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		_, err = manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		_, err = manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorAccountLimitReached)
		_, err = manager.create(cursorTestAccount("account-2"), "catalog-1", nil, 1, 60, 30)
		assert.NoError(t, err)
	})
	t.Run("reduced capacity applies to new sessions", func(t *testing.T) {
		manager := NewCursorSessionManager(3, 2)
		first, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		second, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		third, err := manager.create(cursorTestAccount("account-2"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)

		manager.configure(1, 1)
		fourth, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorSessionLimitReached)
		assert.Nil(t, fourth)

		got, ok := manager.acquire(first.ID)
		require.True(t, ok)
		assert.Equal(t, first, got)
		manager.Release(got)
		got, ok = manager.acquire(second.ID)
		require.True(t, ok)
		assert.Equal(t, second, got)
		manager.Release(got)
		got, ok = manager.acquire(third.ID)
		require.True(t, ok)
		assert.Equal(t, third, got)
		manager.Release(got)
	})
}

func TestCursorCreationDoesNotWaitForExpiredSessionClose(t *testing.T) {
	manager := NewCursorSessionManager(1, 1)
	session, err := manager.create(cursorTestAccount("account"), "catalog", nil, 1, 60, 30)
	require.NoError(t, err)
	stream := vmock.NewMockQueryPageSession(gomock.NewController(t))
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	closed := make(chan struct{})
	resume := sync.OnceFunc(func() { close(releaseClose) })
	stream.EXPECT().Close().DoAndReturn(func() error {
		close(closeStarted)
		<-releaseClose
		close(closed)
		return nil
	})
	session.ReadSession = stream
	atomic.StoreInt64(&session.ExpiresAtSec, 0)
	ctx, cancel := context.WithCancel(t.Context())
	reclaimerDone := make(chan struct{})
	go func() {
		defer close(reclaimerDone)
		manager.reclaimExpired(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		resume()
		<-reclaimerDone
	})

	select {
	case <-closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("quota pressure did not wake up the reclaimer")
	}
	created := make(chan error, 1)
	go func() {
		_, err := manager.create(cursorTestAccount("account"), "catalog", nil, 1, 60, 30)
		created <- err
	}()
	select {
	case err := <-created:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("cursor creation waited for an expired snapshot to close")
	}
	resume()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("expired snapshot was never closed")
	}
}

func TestCursorSessionManagerReclaimThresholds(t *testing.T) {
	t.Run("global threshold rounds up and repeated requests coalesce", func(t *testing.T) {
		manager := NewCursorSessionManager(6, 5)
		for i := range 4 {
			account := "a"
			if i%2 != 0 {
				account = "b"
			}
			_, err := manager.create(cursorTestAccount(account), "catalog", nil, 1, 60, 30)
			require.NoError(t, err)
		}
		require.Empty(t, manager.reclaimRequested)

		_, err := manager.create(cursorTestAccount("a"), "catalog", nil, 1, 60, 30)
		require.NoError(t, err)
		require.Len(t, manager.reclaimRequested, 1)
		_, err = manager.create(cursorTestAccount("b"), "catalog", nil, 1, 60, 30)
		require.NoError(t, err)
		require.Len(t, manager.reclaimRequested, 1)

		<-manager.reclaimRequested
		_, err = manager.create(cursorTestAccount("b"), "catalog", nil, 1, 60, 30)
		require.ErrorIs(t, err, errCursorSessionLimitReached)
		assert.Len(t, manager.reclaimRequested, 1)
	})

	t.Run("account threshold combines raw query and resource-data cursors", func(t *testing.T) {
		manager := NewCursorSessionManager(20, 5)
		for range 3 {
			_, err := manager.create(cursorTestAccount("caller"), "catalog", nil, 1, 60, 30)
			require.NoError(t, err)
		}
		require.Empty(t, manager.reclaimRequested)

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog"}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
		_, err := manager.createResourceData(cursorTestAccount("caller"), resource, nil, params)
		require.NoError(t, err)
		require.Len(t, manager.reclaimRequested, 1)

		_, err = manager.createResourceData(cursorTestAccount("caller"), resource, nil, params)
		require.NoError(t, err)
		require.Len(t, manager.reclaimRequested, 1)
		<-manager.reclaimRequested
		_, err = manager.createResourceData(cursorTestAccount("caller"), resource, nil, params)
		require.ErrorIs(t, err, errCursorAccountLimitReached)
		assert.Len(t, manager.reclaimRequested, 1)
	})
}

func TestCursorSessionManagerReclaimsOnPeriodicTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewCursorSessionManager(10, 9)
		session, err := manager.create(cursorTestAccount("account"), "catalog", nil, 1, 60, 30)
		require.NoError(t, err)
		atomic.StoreInt64(&session.ExpiresAtSec, 0)
		require.Empty(t, manager.reclaimRequested)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go manager.reclaimExpired(ctx)
		synctest.Wait()
		manager.mu.Lock()
		_, registered := manager.sessions[session.ID]
		manager.mu.Unlock()
		assert.True(t, registered)

		time.Sleep(time.Minute)
		synctest.Wait()
		manager.mu.Lock()
		_, registered = manager.sessions[session.ID]
		manager.mu.Unlock()
		assert.False(t, registered)
	})
}

func TestCursorSessionManagerMarkPageSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)

		assert.Equal(t, time.Now().Add(time.Minute).Unix(), session.ExpiresAtSec)
		time.Sleep(20 * time.Second)
		manager.markPageSuccess(session)
		assert.Equal(t, time.Now().Add(time.Minute).Unix(), session.ExpiresAtSec)
	})
}

func TestCursorSessionManagerCompleteResourceDataPage(t *testing.T) {
	manager := NewCursorSessionManager(4, 1)
	owner := cursorTestAccount("account-a")
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1"}
	params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
	session, err := manager.createResourceData(owner, resource, nil, params)
	require.NoError(t, err)

	oldCursor := session.ID
	session.Lock()
	completed := manager.completeResourceDataPage(session, true)
	session.Unlock()

	require.True(t, completed)
	assert.NotEqual(t, oldCursor, session.ID)
	manager.Remove(oldCursor)
	_, err = manager.createResourceData(owner, resource, nil, params)
	require.ErrorIs(t, err, errCursorAccountLimitReached)
	require.NoError(t, manager.closeForAccount(owner, session.ID))

	_, err = manager.createResourceData(owner, resource, nil, params)
	require.NoError(t, err)
}

func TestCursorSessionManagerCloseSession(t *testing.T) {
	t.Run("removes the session", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)

		manager.Finish(session.ID)
		_, ok := manager.acquire(session.ID)
		assert.False(t, ok)
	})
}

func TestCursorSessionManagerCloseForAccount(t *testing.T) {
	manager := NewCursorSessionManager(2, 1)
	session, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
	require.NoError(t, err)
	assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("account-b"), session.ID), errCursorSessionForbidden)
	assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("account-a"), "missing"), errCursorSessionNotFound)
	session.Lock()
	assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("account-a"), session.ID), errCursorSessionBusy)
	session.Unlock()
	assert.NoError(t, manager.closeForAccount(cursorTestAccount("account-a"), session.ID))
	assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("account-a"), session.ID), errCursorSessionNotFound)
	_, err = manager.create(cursorTestAccount("account-b"), "catalog-1", nil, 1, 60, 30)
	assert.NoError(t, err)
}

func TestCloseCursorSession(t *testing.T) {
	previousManager := sharedCursorSessions
	manager := NewCursorSessionManager(10, 9)
	sharedCursorSessions = manager
	t.Cleanup(func() { sharedCursorSessions = previousManager })
	session, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
	require.NoError(t, err)

	err = CloseCursorSession(cursorTestContext(context.Background(), "account-b"), session.ID)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)

	session.Lock()
	err = CloseCursorSession(cursorTestContext(context.Background(), "account-a"), session.ID)
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Query_CursorInUse, httpErr.ErrorCode)
	session.Unlock()

	require.NoError(t, CloseCursorSession(cursorTestContext(context.Background(), "account-a"), session.ID))
	err = CloseCursorSession(cursorTestContext(context.Background(), "account-a"), session.ID)
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)

	expired, err := manager.create(cursorTestAccount("account-a"), "catalog-1", nil, 1, 60, 30)
	require.NoError(t, err)
	atomic.StoreInt64(&expired.ExpiresAtSec, 0)
	err = CloseCursorSession(cursorTestContext(t.Context(), "account-b"), expired.ID)
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
	assert.Contains(t, manager.sessions, expired.ID)
	assert.Len(t, manager.reclaimRequested, 1)
}

func TestCursorSessionManagerCloseExpiredSessions(t *testing.T) {
	t.Run("skips active session", func(t *testing.T) {
		manager := NewCursorSessionManager(2, 1)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
		session.ExpiresAtSec = time.Now().Add(-time.Second).Unix()

		session.Lock()
		manager.closeExpiredSessions(time.Now().Unix())
		_, ok := manager.sessions[session.ID]
		assert.True(t, ok)
		session.Unlock()

		manager.closeExpiredSessions(time.Now().Unix())
		assert.NotContains(t, manager.sessions, session.ID)
		_, err = manager.create(cursorTestAccount("account-1"), "catalog-1", nil, 1, 60, 30)
		require.NoError(t, err)
	})
}

func TestCursorPagingResponse(t *testing.T) {
	t.Run("returns cursor and expiry", func(t *testing.T) {
		manager := NewCursorSessionManager(10, 9)
		session, err := manager.create(cursorTestAccount("account-1"), "catalog-1", []string{"resource-1"}, 100, 60, 30)
		require.NoError(t, err)
		t.Cleanup(func() { manager.Remove(session.ID) })

		response := cursorPagingResponse(session)

		require.NotNil(t, response.NextCursor)
		require.NotNil(t, response.ExpiresAtSec)
		assert.Equal(t, session.ID, *response.NextCursor)
		assert.Equal(t, session.ExpiresAtSec, *response.ExpiresAtSec)
	})
}

func TestCursorSessionManagerSQLRowsLifecycle(t *testing.T) {
	for _, reason := range []string{"remove", "final page", "explicit close", "expired acquire", "expired close", "periodic expiry"} {
		t.Run(reason, func(t *testing.T) {
			manager := NewCursorSessionManager(10, 9)
			session, err := manager.create(cursorTestAccount("owner"), "catalog", nil, 1, 60, 30)
			require.NoError(t, err)
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).AddRow(2)).RowsWillBeClosed()
			rows, err := db.QueryContext(t.Context(), "SELECT id")
			require.NoError(t, err)
			defer func() { assert.NoError(t, rows.Close()) }()
			require.NoError(t, rows.Err())
			mock.ExpectClose()
			ctrl := gomock.NewController(t)
			base := vmock.NewMockTableConnector(ctrl)
			reader := vmock.NewMockTableReadSessionConnector(ctrl)
			reader.EXPECT().SupportsReadTransaction().Return(false)
			reader.EXPECT().QueryContext(gomock.Any(), (*sql.Tx)(nil), "SELECT id").Return(rows, nil)
			base.EXPECT().MapType(gomock.Any()).Return(interfaces.DataType_Integer)
			base.EXPECT().IsWallClockType(gomock.Any()).Return(false)
			options := table.PrepareQueryRowOptions([]interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}},
				nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
			reader.EXPECT().ScanQueryRow(rows, gomock.Any(), options).
				DoAndReturn(new(mariadb.MariaDBConnector).ScanQueryRow)
			connectorClosed := false
			base.EXPECT().Close(gomock.Any()).DoAndReturn(func(context.Context) error {
				connectorClosed = true
				// 关闭连接不能持有全局锁，否则一个慢连接将阻塞所有 cursor。
				unlocked := manager.mu.TryLock()
				assert.True(t, unlocked)
				if unlocked {
					manager.mu.Unlock()
				}
				return db.Close()
			})
			connector := struct {
				interfaces.TableConnector
				interfaces.TableReadSessionConnector
			}{base, reader}
			stream, err := table.OpenReadSession(t.Context(), connector, table.SQLStatement{Text: "SELECT id"}, nil, nil, nil, nil, 0)
			require.NoError(t, err)
			session.ReadConnector = connector
			session.ReadSession = stream
			page, err := session.ReadSession.ReadPage(t.Context(), session.PageLimit)
			require.NoError(t, err)
			require.True(t, page.HasMore)
			assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("foreign"), session.ID), errCursorSessionForbidden)
			assert.False(t, connectorClosed)
			session.Lock()
			atomic.StoreInt64(&session.ExpiresAtSec, 0)
			manager.closeExpiredSessions(time.Now().Unix())
			assert.Contains(t, manager.sessions, session.ID)
			assert.False(t, connectorClosed)
			session.Unlock()
			switch reason {
			case "remove":
				manager.Remove(session.ID)
			case "final page":
				manager.Finish(session.ID)
			case "explicit close":
				atomic.StoreInt64(&session.ExpiresAtSec, time.Now().Unix()+60)
				require.NoError(t, manager.closeForAccount(cursorTestAccount("owner"), session.ID))
			case "expired acquire":
				_, ok := manager.acquire(session.ID)
				assert.False(t, ok)
			case "expired close":
				assert.ErrorIs(t, manager.closeForAccount(cursorTestAccount("owner"), session.ID), errCursorSessionNotFound)
			case "periodic expiry":
				manager.closeExpiredSessions(time.Now().Unix())
			}
			if reason == "expired acquire" || reason == "expired close" {
				assert.False(t, connectorClosed, "rejecting an expired cursor must not close the connection")
				assert.Contains(t, manager.sessions, session.ID)
				assert.Len(t, manager.reclaimRequested, 1)
				manager.closeExpiredSessions(time.Now().Unix())
			}
			assert.True(t, connectorClosed)
			assert.Error(t, rows.Scan(new(any)))
			assert.NotContains(t, manager.sessions, session.ID)
			manager.Remove(session.ID) // 重复释放不能再次关闭连接。
			assert.Empty(t, manager.accountSessionCounts)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// acquire returns a session only when this request obtains exclusive ownership
// immediately. The session remains registered so it still counts toward the
// global limit and remains visible to the expiry reclaimer while in use.
func (m *CursorSessionManager) acquire(cursor string) (*interfaces.CursorSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[cursor]
	if err := m.lockActiveSession(session); err != nil {
		return nil, false
	}
	return session, true
}

func cursorTestAccount(id string) interfaces.AccountInfo {
	return interfaces.AccountInfo{ID: id, Type: "user"}
}

func cursorTestContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, cursorTestAccount(id))
}
