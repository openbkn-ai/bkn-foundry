// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.

package query_control

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestOpenResourceTableCursor(t *testing.T) {
	t.Run("reads the count before returning the stream for the first page", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		connector := vmock.NewMockTableConnector(ctrl)
		reader := vmock.NewMockTableReadSessionConnector(ctrl)
		session := &interfaces.CursorSession{PageLimit: 1}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}}
		params := &interfaces.ResourceDataQueryParams{NeedTotal: true}
		readParams := *params
		readParams.Timeout = time.Minute
		total := int64(2)
		stream := vmock.NewMockQueryPageSession(ctrl)
		gomock.InOrder(
			reader.EXPECT().OpenTableRead(gomock.Any(), resource, &readParams).Return(stream, nil),
			stream.EXPECT().ReadTotal(gomock.Any()).Return(&total, nil),
			stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{TotalCount: &total,
				Entries: []map[string]any{{"id": int64(1)}}, HasMore: true}, nil),
			stream.EXPECT().Close().Return(nil),
			connector.EXPECT().Close(gomock.Any()).Return(nil),
		)
		require.NoError(t, OpenResourceTableCursor(t.Context(), session, connector, reader, resource, params))
		defer closeCursorResources(session)
		assert.Zero(t, params.Timeout)
		page, err := ReadResourceCursorPage(t.Context(), session)
		require.NoError(t, err)
		assert.Equal(t, &total, page.TotalCount)
		assert.Equal(t, []map[string]any{{"id": int64(1)}}, page.Entries)
		assert.True(t, page.HasMore)
	})

	t.Run("a count failure reopens the stream without counting", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		connector := vmock.NewMockTableConnector(ctrl)
		reader := vmock.NewMockTableReadSessionConnector(ctrl)
		session := &interfaces.CursorSession{PageLimit: 1}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}}
		params := &interfaces.ResourceDataQueryParams{NeedTotal: true, Timeout: 5 * time.Second}
		ctx := t.Context()
		cause := errors.New("source count failed")
		stream := vmock.NewMockQueryPageSession(ctrl)
		rows := vmock.NewMockQueryPageSession(ctrl)
		readParams := *params
		readParams.NeedTotal = false
		gomock.InOrder(
			reader.EXPECT().OpenTableRead(ctx, resource, params).Return(stream, nil),
			stream.EXPECT().ReadTotal(ctx).Return(nil, cause),
			stream.EXPECT().Close().Return(nil),
			reader.EXPECT().OpenTableRead(ctx, resource, &readParams).Return(rows, nil),
			rows.EXPECT().ReadPage(ctx, 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": 1}}}, nil),
			rows.EXPECT().Close().Return(nil),
			connector.EXPECT().Close(gomock.Any()).Return(nil),
		)
		require.NoError(t, OpenResourceTableCursor(ctx, session, connector, reader, resource, params))
		defer closeCursorResources(session)
		page, err := ReadResourceCursorPage(ctx, session)
		require.NoError(t, err)
		assert.Nil(t, page.TotalCount)
		assert.Equal(t, []map[string]any{{"id": 1}}, page.Entries)
	})
}

func TestIsStructuredResourceCursor(t *testing.T) {
	previousManager := sharedCursorSessions
	manager := NewCursorSessionManager(10, 9)
	sharedCursorSessions = manager
	t.Cleanup(func() { sharedCursorSessions = previousManager })

	ctx := cursorTestContext(t.Context(), "account-1")
	view := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view-1"},
		Category:       interfaces.ResourceCategoryLogicalView,
		CatalogID:      "catalog-1",
	}
	owner := cursorTestAccount("account-1")
	structured, err := manager.createResourceData(owner, view, nil,
		&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}})
	require.NoError(t, err)
	sql, err := manager.create(owner, view.CatalogID, []string{view.ID}, 1, 0, 60)
	require.NoError(t, err)
	sql.Lock()
	sql.EntryPoint = interfaces.CursorEntryPointResourceData
	sql.ResourceStates[view.ID] = interfaces.CursorResourceState{UpdateTime: view.UpdateTime}
	sql.Unlock()

	otherAccount := cursorTestContext(t.Context(), "account-2")
	otherAccountType := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: owner.ID, Type: "app"})
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		resourceID string
		token      string
		want       bool
	}{
		{name: "matching structured cursor", ctx: ctx, resourceID: view.ID, token: structured.ID, want: true},
		{name: "SQL session for the same view", ctx: ctx, resourceID: view.ID, token: sql.ID},
		{name: "different account", ctx: otherAccount, resourceID: view.ID, token: structured.ID},
		{name: "same account ID and different type", ctx: otherAccountType, resourceID: view.ID, token: structured.ID},
		{name: "different resource", ctx: ctx, resourceID: "view-2", token: structured.ID},
		{name: "unknown cursor", ctx: ctx, resourceID: view.ID, token: "missing-cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsStructuredResourceCursor(tc.ctx, tc.resourceID, tc.token))
		})
	}
}

func TestInvalidateBoundResourceDataCursor(t *testing.T) {
	previousManager := sharedCursorSessions
	manager := NewCursorSessionManager(10, 9)
	sharedCursorSessions = manager
	t.Cleanup(func() { sharedCursorSessions = previousManager })

	owner := cursorTestAccount("owner")
	ctx := cursorTestContext(t.Context(), owner.ID)
	view := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LocalIndexName: "view-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
	}
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		resourceID string
		status     int
		unbound    bool
		ownIndex   bool
		noReader   bool
		wantClosed bool
	}{
		{name: "forbidden", ctx: ctx, resourceID: view.ID, status: http.StatusForbidden, wantClosed: true},
		{name: "missing", ctx: ctx, resourceID: view.ID, status: http.StatusNotFound, wantClosed: true},
		{name: "no longer queryable", ctx: ctx, resourceID: view.ID, status: http.StatusConflict, wantClosed: true},
		{name: "wrong owner", ctx: cursorTestContext(t.Context(), "other"), resourceID: view.ID, status: http.StatusForbidden},
		{name: "wrong resource", ctx: ctx, resourceID: "other-view", status: http.StatusNotFound},
		{name: "transient failure", ctx: ctx, resourceID: view.ID, status: http.StatusServiceUnavailable},
		{name: "direct cursor", ctx: ctx, resourceID: view.ID, status: http.StatusConflict, unbound: true},
		{name: "view's own index", ctx: ctx, resourceID: view.ID, status: http.StatusConflict, unbound: true, ownIndex: true, wantClosed: true},
		{name: "without retained session", ctx: ctx, resourceID: view.ID, status: http.StatusConflict, noReader: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var source *interfaces.Resource
			if !tc.unbound {
				source = &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}}
			}
			session, err := manager.createResourceData(owner, view, source,
				&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}})
			require.NoError(t, err)
			session.Lock()
			closed := false
			if !tc.noReader {
				stream := vmock.NewMockQueryPageSession(gomock.NewController(t))
				stream.EXPECT().Close().DoAndReturn(func() error {
					closed = true
					return nil
				})
				if tc.ownIndex {
					BindResourceDataIndexRead(session, stream, nil, &interfaces.Catalog{}, view.LocalIndexName, view.LocalIndexStatus)
				} else {
					session.ReadSession = stream
				}
			}
			session.Unlock()
			t.Cleanup(func() { manager.Remove(session.ID) })

			cause := &httperrors.HTTPError{HTTPCode: tc.status}
			InvalidateBoundResourceDataCursor(tc.ctx, tc.resourceID, session.ID, cause)
			assert.Equal(t, tc.wantClosed, closed)
			assert.Equal(t, !tc.wantClosed, IsStructuredResourceCursor(ctx, view.ID, session.ID))
		})
	}

	for _, tc := range []struct {
		name             string
		permissionDenied bool
		indexReplaced    bool
		hasMore          bool
		ownIndex         bool
	}{
		{name: "permission denied on intermediate page", permissionDenied: true, hasMore: true},
		{name: "permission denied on final page", permissionDenied: true},
		{name: "source revision changed on intermediate page", hasMore: true},
		{name: "source revision changed on final page"},
		{name: "opened dataset index replaced during a read", indexReplaced: true, hasMore: true},
		{name: "view's own index invalidated during a read", permissionDenied: true, hasMore: true, ownIndex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, Category: interfaces.ResourceCategoryDataset,
				LocalIndexName: "dataset-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			}
			indexedResource := source
			if tc.ownIndex {
				indexedResource = view
				source = nil
			}
			ctrl := gomock.NewController(t)
			stream := vmock.NewMockQueryPageSession(ctrl)
			var cursor string
			closed := false
			gomock.InOrder(
				stream.EXPECT().ReadPage(ctx, 1).Return(&interfaces.QueryPage{
					Entries: []map[string]any{{"id": 1}}, HasMore: true,
				}, nil),
				stream.EXPECT().ReadPage(ctx, 1).DoAndReturn(func(context.Context, int) (*interfaces.QueryPage, error) {
					if tc.permissionDenied {
						InvalidateBoundResourceDataCursor(ctx, view.ID, cursor, &httperrors.HTTPError{HTTPCode: http.StatusForbidden})
					} else {
						changed := *source
						if tc.indexReplaced {
							changed.LocalIndexName = "replacement-index"
						} else {
							changed.UpdateTime++
						}
						page, err := ExecuteResourceDataCursorContinuation(ctx, view, &changed, cursor, nil)
						assertHTTPError(t, err, http.StatusNotFound)
						assert.Nil(t, page)
					}
					assert.False(t, closed)
					return &interfaces.QueryPage{Entries: []map[string]any{{"id": 2}}, HasMore: tc.hasMore}, nil
				}),
				stream.EXPECT().Close().DoAndReturn(func() error {
					closed = true
					return nil
				}),
			)
			execute := testutil.ResourceDataPageRunnerFunc(func(ctx context.Context, _ *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				if session.ReadSession == nil {
					BindResourceDataIndexRead(session, stream, nil, &interfaces.Catalog{}, indexedResource.LocalIndexName, indexedResource.LocalIndexStatus)
				}
				return ReadResourceCursorPage(ctx, session)
			})
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
			first, err := ExecuteInitialResourceDataCursor(ctx, view, source, interfaces.ResourceCategoryIndex, params, execute)
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			cursor = *first.Paging.NextCursor
			result, err := ExecuteResourceDataCursorContinuation(ctx, view, source, cursor, execute)
			if result != nil && result.Paging.NextCursor != nil {
				t.Cleanup(func() { manager.Remove(*result.Paging.NextCursor) })
			}
			assertHTTPError(t, err, http.StatusNotFound)
			assert.Nil(t, result)
			assert.True(t, closed)
			assert.Zero(t, manager.accountSessionCounts[owner])
		})
	}

	for _, tc := range []struct {
		name   string
		source *interfaces.Resource
	}{
		{name: "separate data source", source: &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}}},
		{name: "view's own index"},
	} {
		t.Run("releasing an invalidated snapshot without reading: "+tc.name, func(t *testing.T) {
			session, err := manager.createResourceData(owner, view, tc.source,
				&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}})
			require.NoError(t, err)
			cursor := session.ID
			t.Cleanup(func() { manager.Remove(cursor) })
			acquired, err := sharedCursorSessions.Acquire(ctx, cursor)
			require.NoError(t, err)
			stream := vmock.NewMockQueryPageSession(gomock.NewController(t))
			stream.EXPECT().Close().Return(nil)
			if tc.source == nil {
				BindResourceDataIndexRead(acquired, stream, nil, &interfaces.Catalog{}, view.LocalIndexName, view.LocalIndexStatus)
			} else {
				acquired.ReadSession = stream
			}
			InvalidateBoundResourceDataCursor(ctx, view.ID, cursor, &httperrors.HTTPError{HTTPCode: http.StatusConflict})
			manager.Release(acquired)
			assert.False(t, IsStructuredResourceCursor(ctx, view.ID, cursor))
			assert.Zero(t, manager.accountSessionCounts[owner])
		})
	}
}

func TestInvalidateBoundResourceDataSessionAfterRotation(t *testing.T) {
	previousManager := sharedCursorSessions
	sharedCursorSessions = NewCursorSessionManager(10, 9)
	t.Cleanup(func() { sharedCursorSessions = previousManager })

	ctx := cursorTestContext(t.Context(), "owner")
	view := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LocalIndexName: "view-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
	}
	stream := vmock.NewMockQueryPageSession(gomock.NewController(t))
	stream.EXPECT().ReadPage(ctx, 1).Return(&interfaces.QueryPage{
		Entries: []map[string]any{{"id": 1}}, HasMore: true,
	}, nil).Times(2)
	stream.EXPECT().Close().Return(nil)
	runner := testutil.ResourceDataPageRunnerFunc(func(ctx context.Context, _ *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
		if session.ReadSession == nil {
			BindResourceDataIndexRead(session, stream, nil, &interfaces.Catalog{}, view.LocalIndexName, view.LocalIndexStatus)
		}
		return ReadResourceCursorPage(ctx, session)
	})
	params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 1}}
	first, err := ExecuteInitialResourceDataCursor(ctx, view, nil, interfaces.ResourceCategoryIndex, params, runner)
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	firstToken := *first.Paging.NextCursor
	captured := LookupStructuredResourceCursor(ctx, view.ID, firstToken)
	require.NotNil(t, captured)

	second, err := ExecuteResourceDataCursorContinuation(ctx, view, nil, firstToken, runner)
	require.NoError(t, err)
	require.NotNil(t, second.Paging.NextCursor)
	secondToken := *second.Paging.NextCursor
	t.Cleanup(func() { sharedCursorSessions.Remove(secondToken) })
	assert.Nil(t, LookupStructuredResourceCursor(ctx, view.ID, firstToken))
	require.Same(t, captured, LookupStructuredResourceCursor(ctx, view.ID, secondToken))

	cause := &httperrors.HTTPError{HTTPCode: http.StatusConflict}
	InvalidateBoundResourceDataSession(cursorTestContext(t.Context(), "other"), view.ID, captured, cause)
	InvalidateBoundResourceDataSession(ctx, "other-view", captured, cause)
	InvalidateBoundResourceDataSession(ctx, view.ID, captured, &httperrors.HTTPError{HTTPCode: http.StatusServiceUnavailable})
	require.True(t, IsStructuredResourceCursor(ctx, view.ID, secondToken))

	InvalidateBoundResourceDataSession(ctx, view.ID, captured, cause)
	assert.False(t, IsStructuredResourceCursor(ctx, view.ID, secondToken))
	assert.Zero(t, sharedCursorSessions.ActiveCount())
}

func TestExecuteResourceDataCursorContinuation(t *testing.T) {
	t.Run("busy cursor can be retried after a failure before source consumption", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, Category: interfaces.ResourceCategoryAPI}
		params := &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		}
		execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			return &interfaces.ResourceDataQueryResult{
				Entries:    []map[string]any{{"id": page.Paging.Offset + 1}},
				TotalCount: new(int64(2)),
			}, nil
		})
		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(ctx, "account-1"), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		cursor := *first.Paging.NextCursor

		entered := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan error, 1)
		readErr := errors.New("source read did not start")
		go func() {
			_, err := ExecuteResourceDataCursorContinuation(cursorTestContext(ctx, "account-1"), resource, nil, cursor,
				testutil.ResourceDataPageRunnerFunc(func(context.Context, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					close(entered)
					select {
					case <-release:
						return nil, readErr
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}))
			finished <- err
		}()
		select {
		case <-entered:
		case err := <-finished:
			t.Fatalf("continuation returned early: %v", err)
		case <-ctx.Done():
			t.Fatalf("continuation did not start: %v", <-finished)
		}

		_, busyErr := ExecuteResourceDataCursorContinuation(cursorTestContext(ctx, "account-1"), resource, nil, cursor, execute)
		_, wrongAccountErr := ExecuteResourceDataCursorContinuation(cursorTestContext(ctx, "account-2"), resource, nil, cursor, execute)
		otherResource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-2"}, Category: interfaces.ResourceCategoryAPI}
		_, wrongResourceErr := ExecuteResourceDataCursorContinuation(cursorTestContext(ctx, "account-1"), otherResource, nil, cursor, execute)
		close(release)
		require.ErrorIs(t, <-finished, readErr)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, busyErr, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_CursorInUse, httpErr.ErrorCode)
		assertHTTPError(t, wrongAccountErr, http.StatusForbidden)
		assertHTTPError(t, wrongResourceErr, http.StatusNotFound)

		last, err := ExecuteResourceDataCursorContinuation(cursorTestContext(ctx, "account-1"), resource, nil, cursor, execute)
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": 2}}, last.Entries)
		assert.Nil(t, last.Paging.NextCursor)
	})

	t.Run("API cursor uses the exact requested page size and freezes total", func(t *testing.T) {
		for _, test := range []struct {
			name                string
			needTotal, hasTotal bool
		}{
			{name: "total omitted from the request"},
			{name: "requested total unavailable", needTotal: true},
			{name: "requested total available", needTotal: true, hasTotal: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				previousManager := sharedCursorSessions
				sharedCursorSessions = NewCursorSessionManager(10, 9)
				t.Cleanup(func() { sharedCursorSessions = previousManager })

				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI}
				params := &interfaces.ResourceDataQueryParams{
					Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2},
					NeedTotal: test.needTotal, OutputFields: []string{"id"},
					FilterCondition: map[string]any{"field": "id"},
					Sort:            []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
				}
				var offsets []int
				execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					offsets = append(offsets, page.Paging.Offset)
					assert.Equal(t, interfaces.PagingModeSingle, page.Paging.Mode)
					assert.Equal(t, 2, page.Paging.Limit)
					assert.Equal(t, params.OutputFields, page.OutputFields)
					assert.Equal(t, params.FilterCondition, page.FilterCondition)
					assert.Equal(t, test.needTotal && (!test.hasTotal || page.Paging.Offset == 0), page.NeedTotal)
					result := &interfaces.ResourceDataQueryResult{IsSorted: false, Warnings: []string{"sort was ignored"}}
					switch page.Paging.Offset {
					case 0:
						if test.hasTotal {
							result.TotalCount = new(int64(4))
						}
						result.Entries = []map[string]any{{"id": 1}, {"id": 2}}
					case 2:
						result.Entries = []map[string]any{{"id": 3}, {"id": 4}}
					}
					return result, nil
				})
				first, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
				require.NoError(t, err)
				require.NotNil(t, first.Paging.NextCursor)
				assert.False(t, first.IsSorted)
				assert.Equal(t, []string{"sort was ignored"}, first.Warnings)
				token := *first.Paging.NextCursor
				_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "wrong-account"), resource, nil, token, execute)
				assertHTTPError(t, err, http.StatusForbidden)
				assert.Equal(t, []int{0}, offsets)

				readErr := errors.New("source failed before reading a page")
				_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token,
					testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
						assert.Equal(t, 2, page.Paging.Offset)
						return nil, readErr
					}))
				require.ErrorIs(t, err, readErr)

				second, err := ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"id": 3}, {"id": 4}}, second.Entries)
				assert.False(t, second.IsSorted)
				if test.hasTotal {
					assert.Equal(t, new(int64(4)), second.TotalCount)
					assert.Nil(t, second.Paging.NextCursor)
					assert.Equal(t, []int{0, 2}, offsets)
				} else {
					assert.Nil(t, first.TotalCount)
					assert.Nil(t, second.TotalCount)
					require.NotNil(t, second.Paging.NextCursor)
					// A caller that fails after reading the source page still holds the old token.
					_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
					assertHTTPError(t, err, http.StatusNotFound)
					require.Equal(t, []int{0, 2}, offsets)
					assert.NotEqual(t, token, *second.Paging.NextCursor)
					assertHTTPError(t, CloseCursorSession(cursorTestContext(t.Context(), "account-1"), token), http.StatusNotFound)

					final, err := ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, *second.Paging.NextCursor, execute)
					require.NoError(t, err)
					assert.Empty(t, final.Entries)
					assert.False(t, final.IsSorted)
					assert.Nil(t, final.Paging.NextCursor)
					assert.Equal(t, []int{0, 2, 4}, offsets)
				}
				_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
				assertHTTPError(t, err, http.StatusNotFound)
			})
		}
	})

	t.Run("API cursor continues nonempty short pages when total is known", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			mode      string
			needTotal bool
			total     int64
			offsets   []int
			rowIDs    []int
		}{
			{name: "offset requested total", mode: "offset", needTotal: true, total: 5, offsets: []int{2, 3, 4}, rowIDs: []int{3, 4, 5}},
			{name: "offset reported total", mode: "offset", total: 5, offsets: []int{2, 3, 4}, rowIDs: []int{3, 4, 5}},
			{name: "page requested total from nonzero offset", mode: "page", needTotal: true, total: 4, offsets: []int{2, 4, 6, 8}, rowIDs: []int{2, 3, 4}},
			{name: "page reported total from nonzero offset", mode: "page", total: 4, offsets: []int{2, 4, 6, 8}, rowIDs: []int{2, 3, 4}},
			{name: "page reported total from zero offset", mode: "page", total: 3, offsets: []int{0, 2, 4}, rowIDs: []int{1, 2, 3}},
		} {
			t.Run(test.name, func(t *testing.T) {
				previousManager := sharedCursorSessions
				sharedCursorSessions = NewCursorSessionManager(10, 9)
				t.Cleanup(func() { sharedCursorSessions = previousManager })

				zero := 0
				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI,
					APIDefinition: &interfaces.APIDefinition{PagingRule: &interfaces.APIPagingRule{Mode: test.mode, PageBase: &zero}},
				}
				params := &interfaces.ResourceDataQueryParams{
					Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: test.offsets[0], Limit: 2},
					NeedTotal: test.needTotal,
				}
				calls := 0
				execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					require.Less(t, calls, len(test.offsets))
					assert.Equal(t, interfaces.PagingModeSingle, page.Paging.Mode)
					assert.Equal(t, 2, page.Paging.Limit)
					assert.Equal(t, test.offsets[calls], page.Paging.Offset)
					assert.Equal(t, test.needTotal && calls == 0, page.NeedTotal)
					result := &interfaces.ResourceDataQueryResult{}
					if calls < len(test.rowIDs) {
						result.Entries = []map[string]any{{"id": test.rowIDs[calls]}}
					}
					if calls == 0 {
						result.TotalCount = new(test.total)
					}
					calls++
					return result, nil
				})

				result, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
				for i := range test.offsets {
					require.NoError(t, err)
					if i < len(test.rowIDs) {
						assert.Equal(t, []map[string]any{{"id": test.rowIDs[i]}}, result.Entries)
					} else {
						assert.Empty(t, result.Entries)
					}
					if test.needTotal {
						assert.Equal(t, new(test.total), result.TotalCount)
					} else {
						assert.Nil(t, result.TotalCount)
					}
					if i == len(test.offsets)-1 {
						assert.Nil(t, result.Paging.NextCursor)
						break
					}
					require.NotNil(t, result.Paging.NextCursor, "missing continuation after source offset %d", test.offsets[i])
					result, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, *result.Paging.NextCursor, execute)
				}
				assert.Equal(t, len(test.offsets), calls)
			})
		}
	})

	t.Run("API cursor closes when an empty page contradicts known total", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			mode   string
			offset int
		}{
			{name: "offset", mode: "offset"},
			{name: "page from zero offset", mode: "page"},
			{name: "page from nonzero offset", mode: "page", offset: 2},
		} {
			t.Run(test.name, func(t *testing.T) {
				previousManager := sharedCursorSessions
				sharedCursorSessions = NewCursorSessionManager(10, 9)
				t.Cleanup(func() { sharedCursorSessions = previousManager })

				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI,
					APIDefinition: &interfaces.APIDefinition{PagingRule: &interfaces.APIPagingRule{Mode: test.mode}},
				}
				params := &interfaces.ResourceDataQueryParams{
					Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: test.offset, Limit: 2},
					NeedTotal: true,
				}
				calls := 0
				execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					calls++
					if calls == 1 {
						return &interfaces.ResourceDataQueryResult{
							Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(test.offset + 3)),
						}, nil
					}
					return &interfaces.ResourceDataQueryResult{}, nil
				})
				first, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
				require.NoError(t, err)
				require.NotNil(t, first.Paging.NextCursor)
				token := *first.Paging.NextCursor
				_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
				assertHTTPError(t, err, http.StatusBadGateway)
				_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
				assertHTTPError(t, err, http.StatusNotFound)
				assert.Equal(t, 2, calls)
			})
		}
	})

	t.Run("API cursor ends when the next offset cannot be represented", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{
			Mode: interfaces.PagingModeCursor, Offset: math.MaxInt, Limit: 1,
		}}
		result, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params,
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, math.MaxInt, page.Paging.Offset)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}}, nil
			}))
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		assert.Nil(t, result.Paging.NextCursor)
	})

	t.Run("API page cursor fails when the known total requires an unrepresentable offset", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryAPI,
			APIDefinition: &interfaces.APIDefinition{PagingRule: &interfaces.APIPagingRule{Mode: "page"}},
		}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{
			Mode: interfaces.PagingModeCursor, Offset: math.MaxInt - 3, Limit: 2,
		}}
		calls := 0
		execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, page *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			require.Less(t, calls, 2)
			assert.Equal(t, math.MaxInt-3+calls*2, page.Paging.Offset)
			calls++
			return &interfaces.ResourceDataQueryResult{
				Entries: []map[string]any{{"id": calls}}, TotalCount: new(int64(math.MaxInt)),
			}, nil
		})
		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		token := *first.Paging.NextCursor
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
		assertHTTPError(t, err, http.StatusBadGateway)
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, token, execute)
		assertHTTPError(t, err, http.StatusNotFound)
		assert.Equal(t, 2, calls)
	})

	t.Run("API cursor rejects expired and changed resources before requesting another page", func(t *testing.T) {
		previousManager := sharedCursorSessions
		manager := NewCursorSessionManager(10, 9)
		sharedCursorSessions = manager
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-1"}, UpdateTime: 1, Category: interfaces.ResourceCategoryAPI}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}
		calls := 0
		execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			calls++
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}}, nil
		})
		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		changed := *resource
		changed.UpdateTime++
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), &changed, nil, *first.Paging.NextCursor, execute)
		assertHTTPError(t, err, http.StatusNotFound)

		second, err := ExecuteInitialResourceDataCursor(cursorTestContext(t.Context(), "account-1"), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, second.Paging.NextCursor)
		session, ok := manager.acquire(*second.Paging.NextCursor)
		require.True(t, ok)
		atomic.StoreInt64(&session.ExpiresAtSec, 0)
		manager.Release(session)
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(t.Context(), "account-1"), resource, nil, *second.Paging.NextCursor, execute)
		assertHTTPError(t, err, http.StatusNotFound)
		assert.Equal(t, 2, calls)
	})

	t.Run("pages and closes", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable}
		params := &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 2},
			Sort:   []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
		}
		var offsets []int
		executor := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, pageParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			offsets = append(offsets, pageParams.Paging.Offset)
			assert.Equal(t, params.Sort, pageParams.Sort)
			pageParams.Sort = nil
			if pageParams.Paging.Offset == 0 {
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}, {"id": 3}}, TotalCount: new(int64(3)), IsApproximate: true, IsSorted: true}, nil
			}
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 3}}, TotalCount: new(int64(3)), IsSorted: true}, nil
		})

		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource, nil, resource.Category, params, executor)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		assert.Len(t, first.Entries, 2)
		assert.True(t, first.IsApproximate)
		assert.True(t, first.IsSorted)

		final, err := ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), resource, nil, *first.Paging.NextCursor, executor)
		require.NoError(t, err)
		assert.Len(t, final.Entries, 1)
		assert.False(t, final.IsApproximate)
		assert.True(t, final.IsSorted)
		assert.Nil(t, final.Paging.NextCursor)
		assert.Equal(t, []int{0, 2}, offsets)
	})

	t.Run("preserves need total", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable}
		params := &interfaces.ResourceDataQueryParams{
			NeedTotal: true,
			Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		}
		executor := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, pageParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			if pageParams.Paging.Offset == 0 {
				assert.True(t, pageParams.NeedTotal)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2)), IsSorted: false}, nil
			}
			assert.False(t, pageParams.NeedTotal)
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 2}}, TotalCount: new(int64(99)), IsSorted: false}, nil
		})

		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource, nil, resource.Category, params, executor)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		assert.Equal(t, new(int64(2)), first.TotalCount)
		assert.False(t, first.IsSorted)

		continuation, err := ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), resource, nil, *first.Paging.NextCursor, executor)
		require.NoError(t, err)
		assert.False(t, continuation.IsSorted)
		assert.Equal(t, new(int64(2)), continuation.TotalCount)
	})

	t.Run("rejects wrong resource", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1"}
		result, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource,
			nil, resource.Category, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}},
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2))}, nil
			}))
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)

		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-2"}}, nil, *result.Paging.NextCursor,
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				return &interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil
			}))
		assertHTTPError(t, err, 404)
	})

	t.Run("preserves opensearch search after", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "index-1"}, CatalogID: "catalog-1"}
		var continuationSearchAfter []any
		executor := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, pageParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			var resultSearchAfter []any

			if pageParams.Paging.Offset == 0 {
				resultSearchAfter = []any{"sort-2"}
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2)), SearchAfter: resultSearchAfter}, nil
			}
			continuationSearchAfter = append([]any(nil), pageParams.SearchAfter...)
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{}, TotalCount: new(int64(2)), SearchAfter: resultSearchAfter}, nil
		})

		first, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource,
			nil, resource.Category, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}, executor)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), resource, nil, *first.Paging.NextCursor, executor)
		require.NoError(t, err)
		assert.Equal(t, []any{"sort-2"}, continuationSearchAfter)
	})

	t.Run("uses last returned hit for search after", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "index-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryIndex}
		pages := []struct {
			entries     []map[string]any
			searchAfter []any
		}{
			{entries: []map[string]any{{"id": 1}}, searchAfter: []any{"sort-1"}},
			{entries: []map[string]any{{"id": 2}}, searchAfter: []any{"sort-2"}},
			{entries: []map[string]any{{"id": 3}}, searchAfter: []any{"sort-3"}},
		}
		pageIndex := 0
		executor := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, pageParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			var resultSearchAfter2 []any

			require.Equal(t, 1, pageParams.Paging.Limit)
			if pageIndex > 0 {
				require.Equal(t, pages[pageIndex-1].searchAfter, pageParams.SearchAfter)
			}
			page := pages[pageIndex]
			pageIndex++
			resultSearchAfter2 = append([]any(nil), page.searchAfter...)
			return &interfaces.ResourceDataQueryResult{Entries: page.entries, TotalCount: new(int64(len(pages))), SearchAfter: resultSearchAfter2}, nil
		})

		result, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource,
			nil, resource.Category, &interfaces.ResourceDataQueryParams{NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}, executor)
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": 1}}, result.Entries)
		for expectedID := 2; result.Paging.NextCursor != nil; expectedID++ {
			result, err = ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), resource, nil, *result.Paging.NextCursor, executor)
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": expectedID}}, result.Entries)
		}
		assert.Equal(t, 3, pageIndex)
	})

	t.Run("rejects updated resource", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, CatalogID: "catalog-1", UpdateTime: 100}
		result, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource,
			nil, resource.Category, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}},
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2))}, nil
			}))
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)

		updatedResource := *resource
		updatedResource.UpdateTime++
		executed := false
		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), &updatedResource, nil, *result.Paging.NextCursor,
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				executed = true
				return &interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil
			}))
		assertHTTPError(t, err, http.StatusNotFound)
		assert.False(t, executed)

		_, err = ExecuteResourceDataCursorContinuation(cursorTestContext(context.Background(), "account-1"), resource, nil, *result.Paging.NextCursor,
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				return &interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(0))}, nil
			}))
		assertHTTPError(t, err, http.StatusNotFound)
	})
}

func TestExecuteInitialResourceDataCursorPaginationCategory(t *testing.T) {
	t.Run("uses physical pagination category", func(t *testing.T) {
		previousManager := sharedCursorSessions
		sharedCursorSessions = NewCursorSessionManager(10, 9)
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, Category: interfaces.ResourceCategoryLogicalView, CatalogID: "catalog-1"}
		result, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource,
			nil, interfaces.ResourceCategoryIndex,
			&interfaces.ResourceDataQueryParams{NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}},
			testutil.ResourceDataPageRunnerFunc(func(_ context.Context, pageParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				var resultSearchAfter3 []any

				assert.Equal(t, 1, pageParams.Paging.Limit)
				assert.True(t, pageParams.NeedTotal)
				resultSearchAfter3 = []any{"sort-1"}
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}, TotalCount: new(int64(2)), SearchAfter: resultSearchAfter3}, nil
			}))
		require.NoError(t, err)
		require.NotNil(t, result.Paging.NextCursor)
	})
}

func TestExecuteResourceDataCursorContinuationSourceBinding(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sourceRead bool
		sourceGone bool
		change     func(*interfaces.Resource)
		wantStatus int
	}{
		{name: "source revision", wantStatus: http.StatusNotFound, change: func(source *interfaces.Resource) {
			source.UpdateTime++
		}},
		{name: "source identity changes", wantStatus: http.StatusNotFound, change: func(source *interfaces.Resource) {
			source.ID = "replacement-source"
		}},
		{name: "source disappears", sourceGone: true, wantStatus: http.StatusNotFound},
		{name: "opened index is replaced", wantStatus: http.StatusNotFound, change: func(source *interfaces.Resource) {
			source.LocalIndexName = "replacement"
		}},
		{name: "opened index is unavailable", wantStatus: http.StatusNotFound, change: func(source *interfaces.Resource) {
			source.LocalIndexStatus = interfaces.ResourceLocalIndexStatusUnavailable
		}},
		{name: "opened index is stale", wantStatus: http.StatusNotFound, change: func(source *interfaces.Resource) {
			source.LocalIndexStatus = interfaces.ResourceLocalIndexStatusStale
		}},
		{name: "opened index status changes while readable", change: func(source *interfaces.Resource) {
			source.LocalIndexStatus = interfaces.ResourceLocalIndexStatusReadOnly
		}},
		{name: "unused local index changes", sourceRead: true, change: func(source *interfaces.Resource) {
			source.LocalIndexName = "replacement"
			source.LocalIndexStatus = interfaces.ResourceLocalIndexStatusStale
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousManager := sharedCursorSessions
			manager := NewCursorSessionManager(10, 9)
			sharedCursorSessions = manager
			t.Cleanup(func() {
				manager.CloseIdleSessions()
				sharedCursorSessions = previousManager
			})

			ctx := cursorTestContext(t.Context(), "account-1")
			view := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, Category: interfaces.ResourceCategoryLogicalView, UpdateTime: 10}
			source := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "source-1"}, Category: interfaces.ResourceCategoryTable,
				UpdateTime: 20, LocalIndexName: "source-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable}
			category := interfaces.ResourceCategoryIndex
			var reader interfaces.QueryPageSession
			if tc.sourceRead {
				category = interfaces.ResourceCategoryTable
			} else {
				stream := vmock.NewMockQueryPageSession(gomock.NewController(t))
				stream.EXPECT().Close().Return(nil)
				reader = stream
			}

			calls := 0
			executor := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				calls++
				if calls == 1 && reader != nil {
					BindResourceDataIndexRead(session, reader, nil, &interfaces.Catalog{}, source.LocalIndexName, source.LocalIndexStatus)
				}
				entries := []map[string]any{{"id": calls}}
				if tc.sourceRead && calls < 3 {
					entries = append(entries, map[string]any{"id": calls + 1})
				}
				return &interfaces.ResourceDataQueryResult{Entries: entries, HasMore: calls < 3}, nil
			})
			first, err := ExecuteInitialResourceDataCursor(ctx, view, source, category,
				&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}, executor)
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			second, err := ExecuteResourceDataCursorContinuation(ctx, view, source, *first.Paging.NextCursor, executor)
			require.NoError(t, err)
			require.NotNil(t, second.Paging.NextCursor)

			var currentSource *interfaces.Resource
			if !tc.sourceGone {
				changed := *source
				tc.change(&changed)
				currentSource = &changed
			}
			final, err := ExecuteResourceDataCursorContinuation(ctx, view, currentSource, *second.Paging.NextCursor, executor)
			if tc.wantStatus != 0 {
				assertHTTPError(t, err, tc.wantStatus)
				assert.Nil(t, final)
				assert.Equal(t, 2, calls)
			} else {
				require.NoError(t, err)
				assert.Nil(t, final.Paging.NextCursor)
				assert.Equal(t, 3, calls)
			}
			assert.Zero(t, manager.ActiveCount())
		})
	}
}

func TestExecuteInitialResourceDataCursor(t *testing.T) {
	t.Run("a proxy account alone cannot open a cursor", func(t *testing.T) {
		ctx := interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"})
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable}
		result, err := ExecuteInitialResourceDataCursor(ctx, resource, nil, resource.Category, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		}, testutil.ResourceDataPageRunnerFunc(func(context.Context, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			t.Error("cursor without the original account must fail before reading data")
			return nil, errors.New("unexpected data read")
		}))
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusForbidden)
	})

	t.Run("shares quota across proxies and binds cursor to caller ID and type", func(t *testing.T) {
		previousManager := sharedCursorSessions
		manager := NewCursorSessionManager(4, 1)
		sharedCursorSessions = manager
		t.Cleanup(func() { sharedCursorSessions = previousManager })
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1"}
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}
		execute := testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2))}, nil
		})
		caller := cursorTestContext(t.Context(), "caller")
		proxy := interfaces.AccountInfo{ID: "proxy-a", Type: "app"}
		first, err := ExecuteInitialResourceDataCursor(interfaces.WithProxyAccount(caller, proxy), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		token := *first.Paging.NextCursor
		_, err = ExecuteInitialResourceDataCursor(caller, resource, nil, resource.Category, params, execute)
		assertHTTPError(t, err, http.StatusTooManyRequests)
		otherType := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller", Type: "app"})
		second, err := ExecuteInitialResourceDataCursor(interfaces.WithProxyAccount(otherType, proxy), resource, nil, resource.Category, params, execute)
		require.NoError(t, err)
		require.NotNil(t, second.Paging.NextCursor)
		_, err = ExecuteResourceDataCursorContinuation(otherType, resource, nil, token, execute)
		assertHTTPError(t, err, http.StatusForbidden)
		assertHTTPError(t, CloseCursorSession(otherType, token), http.StatusForbidden)
		otherProxy := interfaces.AccountInfo{ID: "proxy-b", Type: "app"}
		_, err = ExecuteResourceDataCursorContinuation(interfaces.WithProxyAccount(caller, otherProxy), resource, nil, token, execute)
		require.NoError(t, err)

	})

	t.Run("active initial page is not reclaimed", func(t *testing.T) {
		previousManager := sharedCursorSessions
		manager := NewCursorSessionManager(10, 9)
		sharedCursorSessions = manager
		t.Cleanup(func() { sharedCursorSessions = previousManager })

		started := make(chan struct{})
		finish := make(chan struct{})
		resultCh := make(chan *interfaces.ResourceDataQueryResult, 1)
		errCh := make(chan error, 1)
		go func() {
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable}
			result, err := ExecuteInitialResourceDataCursor(cursorTestContext(context.Background(), "account-1"), resource, nil, resource.Category,
				&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}},
				testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
					close(started)
					<-finish
					return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(2))}, nil
				}))
			resultCh <- result
			errCh <- err
		}()
		<-started

		manager.mu.Lock()
		var session *interfaces.CursorSession
		for _, candidate := range manager.sessions {
			session = candidate
		}
		manager.mu.Unlock()
		require.NotNil(t, session)
		atomic.StoreInt64(&session.ExpiresAtSec, time.Now().Add(-time.Second).Unix())
		manager.closeExpiredSessions(time.Now().Unix())
		manager.mu.Lock()
		_, ok := manager.sessions[session.ID]
		manager.mu.Unlock()
		assert.True(t, ok)

		close(finish)
		require.NoError(t, <-errCh)
		result := <-resultCh
		require.NotNil(t, result.Paging.NextCursor)
		assert.Equal(t, session.ID, *result.Paging.NextCursor)
	})
}
