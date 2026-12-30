// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package raw_query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index/opensearch"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

type cursorIndexConnector struct {
	*vmock.MockIndexConnector
	*vmock.MockIndexReadSessionConnector
}

type rawDSLTestBinding struct {
	viewID string
}

func projectRawDSLTestResult(_ context.Context, _ any, result *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
	projected := *result
	projected.Columns = []interfaces.ColumnInfo{{Name: "status", Type: "string"}}
	projected.Entries = make([]map[string]any, len(result.Entries))
	for i, row := range result.Entries {
		projected.Entries[i] = map[string]any{"status": row["source_status"]}
	}
	return &projected, nil
}

func rawDSLViewResources() (view, source *interfaces.Resource, catalog *interfaces.Catalog) {
	catalog = &interfaces.Catalog{
		EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, Enabled: true, ConnectorType: "opensearch",
	}
	view = &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		CatalogID: catalog.ID, Enabled: true, LogicalType: "derived", UpdateTime: 7,
		SchemaDefinition: []*interfaces.Property{{Name: "status", Type: "string"}},
	}
	source = &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "index"}, Category: interfaces.ResourceCategoryIndex,
		CatalogID: catalog.ID, Enabled: true, SourceIdentifier: "source_index", UpdateTime: 4,
		SchemaDefinition: []*interfaces.Property{{Name: "source_status", Type: "string"}},
	}
	return view, source, catalog
}

func mockRawDSLViewPreparer(t *testing.T, ctrl *gomock.Controller) *vmock.MockLogicalViewService {
	t.Helper()
	preparer := vmock.NewMockLogicalViewService(ctrl)
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(preparer)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
	return preparer
}

func TestRawQueryServiceExecuteInitialDSLView(t *testing.T) {
	for _, aggregation := range []bool{false, true} {
		name := "filtered document search"
		if aggregation {
			name = "filtered aggregation"
		}
		t.Run(name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			ctrl := gomock.NewController(t)
			preparer := mockRawDSLViewPreparer(t, ctrl)
			view, source, catalog := rawDSLViewResources()
			mapping := map[string]interfaces.IndexFieldMeta{"source_status": {Name: "source_status", Type: "keyword"}}
			source.SourceMetadata = map[string]any{"mapping": mapping}
			expectRawQueryResource(rs, view.ID, view)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			userQuery := map[string]any{"bool": map[string]any{"should": []any{
				map[string]any{"term": map[string]any{"status": "open"}},
			}}}
			rewrittenQuery := map[string]any{"bool": map[string]any{"should": []any{
				map[string]any{"term": map[string]any{"source_status": "open"}},
			}}}
			callerDSL := map[string]any{"query": userQuery}
			rewritten := map[string]any{"query": rewrittenQuery}
			if aggregation {
				callerDSL["aggs"] = map[string]any{"by_status": map[string]any{"terms": map[string]any{"field": "status"}}}
				rewritten["aggs"] = map[string]any{"by_status": map[string]any{"terms": map[string]any{"field": "source_status"}}}
			}
			fixedFilter := &filter_condition.EqualCond{}
			fixed := map[string]any{"term": map[string]any{"row_type": "current"}}
			binding := rawDSLTestBinding{viewID: view.ID}
			connector := vmock.NewMockIndexConnector(ctrl)
			var outputKeys []string
			row := map[string]any{"source_status": "open", "row_type": "current"}
			if aggregation {
				outputKeys = []string{"group", "count"}
				row = map[string]any{"group": "open", "count": 1}
			}
			prepared := &interfaces.PreparedDSLQuery{
				Source: source, Query: rewritten, AggregationOutputKeys: outputKeys, ViewBinding: binding, FixedFilter: fixedFilter,
			}
			execute := func(_ context.Context, _ *interfaces.Resource, query map[string]any, _ []string) (*interfaces.ResourceDataQueryResult, error) {
				assert.Same(t, view, prepared.Resource)
				assert.Same(t, catalog, prepared.Catalog)
				assert.Same(t, connector, prepared.Conn)
				assert.Nil(t, prepared.FixedFilter)
				assert.Equal(t, map[string]any{"bool": map[string]any{
					"must": []any{rewrittenQuery}, "filter": []any{fixed},
				}}, query["query"])
				assert.Equal(t, true, query["track_total_hits"])
				assert.NotContains(t, query, "resource_id")
				assert.NotContains(t, query, "post_filter")
				if aggregation {
					assert.Equal(t, rewritten["aggs"], query["aggs"])
					assert.Equal(t, 0, query["size"])
					assert.Len(t, query, 4)
				} else {
					assert.Equal(t, 2, query["size"])
				}
				return &interfaces.ResourceDataQueryResult{
					Entries:    []map[string]any{row},
					Columns:    []interfaces.ColumnInfo{{Name: "source_status"}, {Name: "row_type"}},
					Warnings:   []string{"source_index warning"},
					TotalCount: int64Pointer(1),
				}, nil
			}
			gomock.InOrder(
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
				preparer.EXPECT().PrepareDSLQuery(gomock.Any(), callerDSL, view, interfaces.PagingModeSingle).
					Return(prepared, nil),
				cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil),
				connector.EXPECT().ConvertFilterCondition(fixedFilter, source.SchemaDefinition, mapping).Return(fixed, nil),
				connector.EXPECT().Connect(gomock.Any()).Return(nil),
				connector.EXPECT().ExecuteRawQuery(gomock.Any(), source, gomock.Any(), outputKeys).DoAndReturn(execute),
				preparer.EXPECT().ProjectRawDSLResult(gomock.Any(), binding, gomock.Any()).DoAndReturn(
					func(ctx context.Context, binding any, result *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
						if aggregation {
							assert.Equal(t, []map[string]any{row}, result.Entries)
							projected := *result
							projected.Entries = []map[string]any{{"status": result.Entries[0]["group"]}}
							projected.Columns = []interfaces.ColumnInfo{{Name: "status", Type: "string"}}
							return &projected, nil
						}
						return projectRawDSLTestResult(ctx, binding, result)
					}),
				connector.EXPECT().Close(gomock.Any()).Return(nil),
			)
			request := map[string]any{"resource_id": view.ID, "query": userQuery, "size": 500}
			if aggregation {
				request["aggs"] = callerDSL["aggs"]
			}
			result, err := svc.Execute(t.Context(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL, Query: request, NeedTotal: true,
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
			})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"status": "open"}}, result.Entries)
			assert.Equal(t, []interfaces.ColumnInfo{{Name: "status", Type: "string"}}, result.Columns)
			assert.Equal(t, []string{view.ID}, result.ResourceIDs)
			assert.Empty(t, result.Warnings)
			assert.Equal(t, int64Pointer(1), result.TotalCount)
			assert.Equal(t, userQuery, request["query"])
			assert.Equal(t, rewrittenQuery, rewritten["query"])
		})
	}
}

func TestRawQueryServiceRejectsMissingViewAggregationOutputKeys(t *testing.T) {
	svc, rs, cs, cf := mysqlRawServices(t)
	preparer := mockRawDSLViewPreparer(t, gomock.NewController(t))
	view, source, catalog := rawDSLViewResources()
	callerDSL := map[string]any{
		"aggs": map[string]any{"groups": map[string]any{"terms": map[string]any{"field": "status"}}},
	}
	rewritten := map[string]any{
		"aggs": map[string]any{"groups": map[string]any{"terms": map[string]any{"field": "source_status"}}},
	}
	expectRawQueryResource(rs, view.ID, view)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
	cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
	preparer.EXPECT().PrepareDSLQuery(gomock.Any(), callerDSL, view, interfaces.PagingModeSingle).
		Return(&interfaces.PreparedDSLQuery{
			Source: source, Query: rewritten, ViewBinding: rawDSLTestBinding{viewID: view.ID},
		}, nil)

	result, err := svc.Execute(t.Context(), &interfaces.RawQueryRequest{
		QueryFormat: interfaces.QueryFormatDSL,
		Query:       map[string]any{"resource_id": view.ID, "aggs": callerDSL["aggs"]},
		Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
	})
	require.Nil(t, result)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
	require.Equal(t, verrors.VegaBackend_Query_ExecuteFailed, failure.ErrorCode)
}

func TestRawQueryServiceOpenSearchRequestErrors(t *testing.T) {
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	for _, tc := range []struct {
		name        string
		mode        interfaces.PagingMode
		view        bool
		status      int
		errorBody   string
		pitOpenFail bool
		wantStatus  int
		wantCode    string
	}{
		{name: "view single", mode: interfaces.PagingModeSingle, view: true, status: http.StatusBadRequest,
			wantStatus: http.StatusBadRequest, wantCode: verrors.VegaBackend_Query_InvalidParameter},
		{name: "view PIT", mode: interfaces.PagingModeCursor, view: true, status: http.StatusBadRequest,
			wantStatus: http.StatusBadRequest, wantCode: verrors.VegaBackend_Query_InvalidParameter},
		{name: "native single", mode: interfaces.PagingModeSingle, status: http.StatusBadRequest,
			wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed},
		{name: "native PIT", mode: interfaces.PagingModeCursor, status: http.StatusBadRequest,
			wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed},
		{name: "view PIT creation fails", mode: interfaces.PagingModeCursor, view: true, status: http.StatusBadRequest, pitOpenFail: true,
			wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed},
		{name: "view PIT expired", mode: interfaces.PagingModeCursor, view: true, status: http.StatusNotFound,
			wantStatus: http.StatusNotFound, wantCode: verrors.VegaBackend_Query_InvalidParameter},
		{name: "view permission denied", mode: interfaces.PagingModeSingle, view: true, status: http.StatusForbidden,
			wantStatus: http.StatusForbidden, wantCode: verrors.VegaBackend_Resource_SourceReadForbidden},
		{name: "view backend failure", mode: interfaces.PagingModeSingle, view: true, status: http.StatusInternalServerError,
			wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed},
		{name: "view unclassified bad request", mode: interfaces.PagingModeSingle, view: true, status: http.StatusBadRequest,
			errorBody: `{"error":"private driver message","status":400}`, wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			view, source, catalog := rawDSLViewResources()
			var searches, deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "POST /source_index/_search/point_in_time":
					assert.Equal(t, interfaces.PagingModeCursor, tc.mode)
					if !tc.pitOpenFail {
						_, _ = io.WriteString(w, `{"pit_id":"snapshot","_shards":{"failed":0}}`)
						return
					}
				case "DELETE /_search/point_in_time":
					deletes.Add(1)
					_, _ = io.WriteString(w, `{"pits":[{"pit_id":"snapshot","successful":true}]}`)
					return
				case "POST /source_index/_search", "POST /_search":
					searches.Add(1)
					assert.Equal(t, tc.mode == interfaces.PagingModeCursor, r.URL.Path == "/_search")
				default:
					t.Errorf("unexpected OpenSearch request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				if tc.errorBody != "" {
					_, _ = io.WriteString(w, tc.errorBody)
					return
				}
				_, _ = fmt.Fprintf(w, `{"error":{"type":"query_shard_exception","reason":"private driver message for source_status","index":"source_index"},"status":%d}`, tc.status)
			}))
			t.Cleanup(server.Close)
			host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(portText)
			require.NoError(t, err)
			connector, err := opensearch.NewOpenSearchConnector().New(interfaces.ConnectorConfig{"host": host, "port": port})
			require.NoError(t, err)

			target := source
			callerSort := []any{"source_status"}
			if tc.view {
				target = view
				callerSort = []any{"status"}
				preparer := mockRawDSLViewPreparer(t, gomock.NewController(t))
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
				preparer.EXPECT().PrepareDSLQuery(gomock.Any(), map[string]any{"sort": callerSort}, view, tc.mode).
					Return(&interfaces.PreparedDSLQuery{
						Source: source, Query: map[string]any{"sort": []any{"source_status"}}, ViewBinding: rawDSLTestBinding{viewID: view.ID},
					}, nil)
			}
			expectRawQueryResource(rs, target.ID, target)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), catalog.ConnectorType, gomock.Any()).Return(connector, nil)

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL,
				Query:       map[string]any{"resource_id": target.ID, "sort": callerSort},
				Paging:      interfaces.PagingRequest{Mode: tc.mode, Limit: 2},
			})
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.wantStatus, failure.HTTPCode)
			assert.Equal(t, tc.wantCode, failure.ErrorCode)
			if tc.wantStatus == http.StatusBadRequest {
				assert.Equal(t, "invalid source query parameter", failure.ErrorDetails)
			}
			assert.NotContains(t, err.Error(), "private driver message")
			assert.NotContains(t, err.Error(), "source_status")
			assert.NotContains(t, err.Error(), "source_index")
			assert.Empty(t, failure.Metadata)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
			if tc.pitOpenFail {
				assert.Zero(t, searches.Load())
			} else {
				assert.EqualValues(t, 1, searches.Load())
			}
			if tc.mode == interfaces.PagingModeCursor && !tc.pitOpenFail {
				assert.EqualValues(t, 1, deletes.Load())
			} else {
				assert.Zero(t, deletes.Load())
			}
		})
	}
}

func TestRawQueryServiceOpenSearchViewCursor(t *testing.T) {
	svc, rs, cs, cf := mysqlRawServices(t)
	ctrl := gomock.NewController(t)
	preparer := mockRawDSLViewPreparer(t, ctrl)
	view, source, catalog := rawDSLViewResources()
	expectRawQueryResource(rs, view.ID, view)
	expectRawQueryResources(rs, []string{view.ID}, view)
	expectRawQueryResources(rs, []string{view.ID}, view)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
	ctx := compileTestContext()
	binding := rawDSLTestBinding{viewID: view.ID}
	fixedFilter := &filter_condition.EqualCond{}
	callerQuery := map[string]any{"range": map[string]any{"recorded_at": map[string]any{"gte": "now-1h"}}}
	callerDSL := map[string]any{"sort": []any{"status"}, "query": callerQuery}
	base := vmock.NewMockIndexConnector(ctrl)
	opener := vmock.NewMockIndexReadSessionConnector(ctrl)
	session := vmock.NewMockQueryPageSession(ctrl)
	fixed := map[string]any{"term": map[string]any{"row_type": "current"}}
	boundRange := map[string]any{"range": map[string]any{"source_recorded_at": map[string]any{
		"gte": "2026-12-22T10:00:00.000Z||-1h",
	}}}
	expectedOpenQuery := map[string]any{
		"sort":             []any{"source_status"},
		"size":             1,
		"track_total_hits": true,
		"query": map[string]any{"bool": map[string]any{
			"must": []any{boundRange}, "filter": []any{fixed},
		}},
	}
	total := int64(3)
	prepared := &interfaces.PreparedDSLQuery{
		Source: source, Query: map[string]any{"sort": []any{"source_status"}, "query": boundRange},
		ViewBinding: binding, FixedFilter: fixedFilter,
	}
	connector := &cursorIndexConnector{base, opener}
	gomock.InOrder(
		cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
		preparer.EXPECT().PrepareDSLQuery(gomock.Any(), callerDSL, view, interfaces.PagingModeCursor).
			Return(prepared, nil),
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
			Return(connector, nil),
		base.EXPECT().ConvertFilterCondition(fixedFilter, source.SchemaDefinition, nil).Return(fixed, nil),
		base.EXPECT().Connect(gomock.Any()).Return(nil),
		opener.EXPECT().OpenRawIndexRead(gomock.Any(), source, expectedOpenQuery, 60*time.Second).Return(session, nil),
		session.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
			Entries: []map[string]any{{"source_status": "open"}}, HasMore: true, TotalCount: &total,
		}, nil),
		preparer.EXPECT().ProjectRawDSLResult(gomock.Any(), binding, gomock.Any()).DoAndReturn(projectRawDSLTestResult),
		preparer.EXPECT().ValidateRawDSLCursor(gomock.Any(), view, binding).Return(nil),
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
		cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
		preparer.EXPECT().ValidateRawDSLCursorSource(gomock.Any(), view, binding).Return(nil),
		cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil),
		session.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
			Entries: []map[string]any{{"source_status": "pending"}}, HasMore: true, TotalCount: &total,
		}, nil),
		preparer.EXPECT().ProjectRawDSLResult(gomock.Any(), binding, gomock.Any()).DoAndReturn(projectRawDSLTestResult),
		preparer.EXPECT().ValidateRawDSLCursor(gomock.Any(), view, binding).Return(sqlBuilderCursorChanged(ctx)),
		session.EXPECT().Close().Return(nil),
		base.EXPECT().Close(gomock.Any()).Return(nil),
	)
	first, err := svc.Execute(ctx, &interfaces.RawQueryRequest{
		QueryFormat: interfaces.QueryFormatDSL, Query: map[string]any{"resource_id": view.ID, "sort": []any{"status"}, "query": callerQuery},
		NeedTotal: true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 60},
	})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"status": "open"}}, first.Entries)
	assert.Equal(t, []string{view.ID}, first.ResourceIDs)
	require.NotNil(t, first.Paging.NextCursor)
	token := *first.Paging.NextCursor
	cursor, err := rawQueryCursorSessions.Acquire(ctx, token)
	require.NoError(t, err)
	assert.Same(t, connector, cursor.ReadConnector)
	assert.Nil(t, prepared.Conn)
	assert.Nil(t, prepared.FixedFilter)
	assert.Equal(t, binding, cursor.ViewCursorBinding)
	rawQueryCursorSessions.Release(cursor)

	req := &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: token}}
	next, err := svc.Execute(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"status": "pending"}}, next.Entries)
	assert.Equal(t, []string{view.ID}, next.ResourceIDs)
	_, err = svc.Execute(ctx, req)
	assertHTTPError(t, err, http.StatusConflict)
	assert.Equal(t, []string{view.ID}, RawQueryErrorResourceIDs(err))
	_, err = svc.Execute(ctx, req)
	assertHTTPError(t, err, http.StatusNotFound)
}

func TestRawQueryServiceContinueOpenSearch(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		availability          interfaces.ConnectorAvailability
		unreadableCredentials bool
		sourceUnavailable     bool
		status                int
		code                  string
	}{
		{
			name:         "connector disabled",
			availability: interfaces.ConnectorAvailability{Available: true},
			status:       http.StatusConflict,
			code:         verrors.VegaBackend_Connector_Disabled,
		},
		{
			name:                  "connector disabled with unreadable credentials",
			availability:          interfaces.ConnectorAvailability{Available: true},
			unreadableCredentials: true,
			status:                http.StatusConflict,
			code:                  verrors.VegaBackend_Connector_Disabled,
		},
		{
			name:              "connector disabled while source metadata is unavailable",
			availability:      interfaces.ConnectorAvailability{Available: true},
			sourceUnavailable: true,
			status:            http.StatusConflict,
			code:              verrors.VegaBackend_Connector_Disabled,
		},
		{
			name:         "connector unavailable for current edition",
			availability: interfaces.ConnectorAvailability{Enabled: true},
			status:       http.StatusForbidden,
			code:         verrors.VegaBackend_Connector_EntitlementDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := compileTestContext()
			svc, rs, cs, cf := mysqlRawServices(t)
			ctrl := gomock.NewController(t)
			preparer := mockRawDSLViewPreparer(t, ctrl)
			view, _, catalog := rawDSLViewResources()
			binding := rawDSLTestBinding{viewID: view.ID}
			session, err := query_control.NewQueryCursor(ctx, catalog.ID, interfaces.PagingRequest{Limit: 1}, 0)
			require.NoError(t, err)
			session.QueryFormat = interfaces.QueryFormatDSL
			session.RequestedResourceIDs = []string{view.ID}
			session.ResourceStates[view.ID] = interfaces.CursorResourceState{}
			session.ViewCursorBinding = binding
			session.CatalogUpdateTime = catalog.UpdateTime
			session.ConnectorType = catalog.ConnectorType
			reader := vmock.NewMockQueryPageSession(ctrl)
			connector := vmock.NewMockIndexConnector(ctrl)
			session.ReadSession = reader
			session.ReadConnector = connector
			require.NoError(t, rawQueryCursorSessions.RegisterQueryCursor(ctx, session))

			expectRawQueryResources(rs, []string{view.ID}, view)
			if tc.unreadableCredentials {
				credentialErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted)
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(nil, credentialErr).AnyTimes()
			}
			var calls []any
			if tc.sourceUnavailable {
				expectRawQueryResources(rs, []string{view.ID}, view)
				sourceErr := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed)
				calls = append(calls,
					preparer.EXPECT().ValidateRawDSLCursor(gomock.Any(), view, binding).Return(nil),
					cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
					cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					preparer.EXPECT().ValidateRawDSLCursorSource(gomock.Any(), view, binding).Return(sourceErr),
				)
			}
			calls = append(calls,
				preparer.EXPECT().ValidateRawDSLCursor(gomock.Any(), view, binding).Return(nil),
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(tc.availability),
				reader.EXPECT().Close().Return(nil),
				connector.EXPECT().Close(gomock.Any()).Return(nil),
			)
			gomock.InOrder(calls...)
			req := &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: session.ID}}
			if tc.sourceUnavailable {
				result, err := svc.Execute(ctx, req)
				assert.Nil(t, result)
				assertHTTPError(t, err, http.StatusInternalServerError)
			}

			result, err := svc.Execute(ctx, req)
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Equal(t, tc.code, failure.ErrorCode)
			assert.Equal(t, []string{view.ID}, RawQueryErrorResourceIDs(err))
			assertCursorUnavailable(t, ctx, session.ID)
		})
	}
}

func TestReadOpenSearchCursorPage(t *testing.T) {
	denied := interfaces.NewSourceReadForbiddenError(errors.New("cannot search source_status"))
	for _, tc := range []struct {
		name          string
		projectionErr error
		readErr       error
		nativeIndex   bool
		wantStatus    int
		wantCode      string
	}{
		{name: "projection failed", projectionErr: errors.New("projection failed for source_status"), wantStatus: http.StatusInternalServerError},
		{name: "projection returned no result", wantStatus: http.StatusInternalServerError},
		{
			name:          "projection entitlement denied",
			projectionErr: httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden),
			wantStatus:    http.StatusForbidden,
		},
		{
			name: "view source denied", readErr: denied,
			wantStatus: http.StatusForbidden, wantCode: verrors.VegaBackend_Resource_SourceReadForbidden,
		},
		{
			name: "native index source denied", readErr: denied, nativeIndex: true,
			wantStatus: http.StatusInternalServerError, wantCode: verrors.VegaBackend_Query_ExecuteFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := cursorTestContext(t.Context(), "account-1")
			ctrl := gomock.NewController(t)
			lvs := mockRawDSLViewPreparer(t, ctrl)
			binding := rawDSLTestBinding{viewID: "view"}
			previous := rawQueryCursorSessions
			rawQueryCursorSessions = query_control.NewCursorSessionManager(10, 9)
			t.Cleanup(func() {
				rawQueryCursorSessions.CloseIdleSessions()
				rawQueryCursorSessions = previous
			})
			session, err := rawQueryCursorSessions.Create(ctx, "catalog", []string{binding.viewID}, 1, 60, 0)
			require.NoError(t, err)
			if !tc.nativeIndex {
				session.ViewCursorBinding = binding
			}
			reader := vmock.NewMockQueryPageSession(ctrl)
			connector := vmock.NewMockIndexConnector(ctrl)
			session.ReadSession = reader
			session.ReadConnector = connector
			last := reader.EXPECT().ReadPage(ctx, 1)
			if tc.readErr != nil {
				last.Return(nil, tc.readErr)
			} else {
				last.Return(&interfaces.QueryPage{Entries: []map[string]any{{"source_status": "open"}}, HasMore: true}, nil)
				last = lvs.EXPECT().ProjectRawDSLResult(ctx, binding, gomock.Any()).Return(nil, tc.projectionErr).After(last)
			}
			readerClosed := reader.EXPECT().Close().Return(nil).After(last)
			connector.EXPECT().Close(gomock.Any()).Return(nil).After(readerClosed)

			session.Lock()
			result, err := readOpenSearchCursorPage(ctx, session, nil)
			session.Unlock()
			assert.Nil(t, result)
			assertHTTPError(t, err, tc.wantStatus)
			if tc.wantCode != "" {
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, tc.wantCode, failure.ErrorCode)
			}
			assert.NotContains(t, err.Error(), "source_status")
			assertCursorUnavailable(t, ctx, session.ID)
		})
	}
}

func TestRawQueryServiceRejectsDSLViewBeforePreparation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		paging       interfaces.PagingMode
		aggregation  string
		availability interfaces.ConnectorAvailability
		status       int
		code         string
	}{
		{
			name: "cursor aggregation", paging: interfaces.PagingModeCursor, aggregation: "aggs",
			status: http.StatusBadRequest, code: verrors.VegaBackend_Query_InvalidParameter,
		},
		{
			name: "cursor aggregation alias", paging: interfaces.PagingModeCursor, aggregation: "aggregations",
			status: http.StatusBadRequest, code: verrors.VegaBackend_Query_InvalidParameter,
		},
		{
			name: "disabled connector for single query", paging: interfaces.PagingModeSingle,
			availability: interfaces.ConnectorAvailability{Available: true},
			status:       http.StatusConflict, code: verrors.VegaBackend_Connector_Disabled,
		},
		{
			name: "unavailable connector for cursor query", paging: interfaces.PagingModeCursor,
			availability: interfaces.ConnectorAvailability{Enabled: true},
			status:       http.StatusForbidden, code: verrors.VegaBackend_Connector_EntitlementDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			mockRawDSLViewPreparer(t, gomock.NewController(t))
			view, _, catalog := rawDSLViewResources()
			expectRawQueryResource(rs, view.ID, view)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			query := map[string]any{"resource_id": view.ID, "sort": []any{"status"}}
			if tc.aggregation != "" {
				query[tc.aggregation] = map[string]any{
					"by_status": map[string]any{"terms": map[string]any{"field": "status"}},
				}
			} else {
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(tc.availability)
			}

			result, err := svc.Execute(t.Context(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL, Query: query,
				Paging: interfaces.PagingRequest{Mode: tc.paging, Limit: 1},
			})
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Equal(t, tc.code, failure.ErrorCode)
		})
	}
}

func TestPrepareOpenSearchViewQuery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		catalogID        string
		rejectAtPreparer bool
		wantDetail       string
	}{
		{name: "source belongs to another catalog", catalogID: "other", wantDetail: "same catalog"},
		{name: "preparer rejects unpublished fields", catalogID: "catalog", rejectAtPreparer: true, wantDetail: "unknown view field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			preparer := mockRawDSLViewPreparer(t, gomock.NewController(t))
			view, source, catalog := rawDSLViewResources()
			source.CatalogID = tc.catalogID
			expectRawQueryResource(rs, view.ID, view)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			available := cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).
				Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
			call := preparer.EXPECT().PrepareDSLQuery(gomock.Any(), map[string]any{}, view, interfaces.PagingModeSingle).After(available)
			if tc.rejectAtPreparer {
				call.Return(nil, sqlBuilderQueryInvalid(t.Context(), tc.wantDetail))
			} else {
				call.Return(&interfaces.PreparedDSLQuery{
					Source: source, Query: map[string]any{}, ViewBinding: rawDSLTestBinding{viewID: view.ID},
				}, nil)
			}

			_, err := svc.Execute(t.Context(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL, Query: map[string]any{"resource_id": view.ID},
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
			})
			var publicErr *httperrors.HTTPError
			require.ErrorAs(t, err, &publicErr)
			assert.Equal(t, http.StatusBadRequest, publicErr.HTTPCode)
			assert.Contains(t, publicErr.ErrorDetails, tc.wantDetail)
			assert.Equal(t, []string{view.ID}, RawQueryErrorResourceIDs(err))
		})
	}
}

func TestApplyRawDSLViewFilter(t *testing.T) {
	field := &interfaces.Property{Name: "category", OriginalName: "physical_category", Type: interfaces.DataType_Text}
	source := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{field}}
	condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
		Field: field.Name, Operation: filter_condition.OperationEqual,
		ValueFrom: interfaces.ValueFrom_Const, Value: "travel",
	}, map[string]*interfaces.Property{field.Name: field})
	require.NoError(t, err)

	t.Run("corrupt mapping fails before fixed filter conversion", func(t *testing.T) {
		source := &interfaces.Resource{
			Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{field},
			SourceMetadata: map[string]any{"mapping": "corrupt"},
		}
		connector := vmock.NewMockIndexConnector(gomock.NewController(t))
		query := map[string]any{}
		err := applyRawDSLViewFilter(t.Context(), &interfaces.PreparedDSLQuery{Source: source, Query: query, FixedFilter: condition}, connector)
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_ExecuteFailed, failure.ErrorCode)
		assert.Equal(t, "query execution failed", failure.ErrorDetails)
		assert.Empty(t, query)
	})

	t.Run("text field lost the keyword feature", func(t *testing.T) {
		query := map[string]any{}
		err := applyRawDSLViewFilter(t.Context(), &interfaces.PreparedDSLQuery{Source: source, Query: query, FixedFilter: condition}, &opensearch.OpenSearchConnector{})
		var failure *httperrors.HTTPError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
		assert.NotContains(t, failure.Error(), field.OriginalName)
		assert.Empty(t, query)
	})

	t.Run("checks a fixed filter against the saved alias target", func(t *testing.T) {
		alias := &interfaces.Property{
			Name: "category", OriginalName: "category_alias", OriginalType: "alias", Type: interfaces.DataType_String,
			Attributes: map[string]any{"path": "physical_category.keyword"},
		}
		source := &interfaces.Resource{
			Category:         interfaces.ResourceCategoryIndex,
			SchemaDefinition: []*interfaces.Property{alias},
			SourceMetadata: map[string]any{"mapping": map[string]interfaces.IndexFieldMeta{
				"category_alias": {Type: "alias", Attributes: alias.Attributes},
				"physical_category": {Type: "text", SubFields: []interfaces.IndexSubFieldMeta{
					{Name: "keyword", Type: "keyword", Attributes: map[string]any{"ignore_above": 4}},
				}},
			}},
		}
		fixed, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
			Field: alias.Name, Operation: filter_condition.OperationEqual, ValueFrom: interfaces.ValueFrom_Const, Value: "travel",
		}, map[string]*interfaces.Property{alias.Name: alias})
		require.NoError(t, err)
		query := map[string]any{}
		err = applyRawDSLViewFilter(t.Context(), &interfaces.PreparedDSLQuery{Source: source, Query: query, FixedFilter: fixed},
			&opensearch.OpenSearchConnector{})
		assertHTTPError(t, err, http.StatusBadRequest)
		assert.Empty(t, query)
	})

	for _, tc := range []struct {
		name   string
		cause  error
		status int
		code   string
	}{
		{name: "keyword limit", cause: interfaces.NewKeywordLimitError(field.OriginalName, 8),
			status: http.StatusBadRequest, code: verrors.VegaBackend_Query_InvalidParameter},
		{name: "time window exceeds source range", cause: interfaces.NewTemporalRangeError(field.OriginalName, interfaces.DataType_Date, 2, "day"),
			status: http.StatusBadRequest, code: verrors.VegaBackend_Query_InvalidParameter},
		{name: "source forbidden", cause: interfaces.NewSourceReadForbiddenError(errors.New(field.OriginalName)),
			status: http.StatusForbidden, code: verrors.VegaBackend_Resource_SourceReadForbidden},
		{name: "unknown failure", cause: errors.New(field.OriginalName),
			status: http.StatusInternalServerError, code: verrors.VegaBackend_Query_ExecuteFailed},
		{name: "empty conversion", status: http.StatusInternalServerError, code: verrors.VegaBackend_Query_ExecuteFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := vmock.NewMockIndexConnector(gomock.NewController(t))
			connector.EXPECT().ConvertFilterCondition(condition, source.SchemaDefinition, nil).Return(nil, tc.cause)
			query := map[string]any{}
			prepared := &interfaces.PreparedDSLQuery{Source: source, Query: query, FixedFilter: condition}
			err := applyRawDSLViewFilter(t.Context(), prepared, connector)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Equal(t, tc.code, failure.ErrorCode)
			assert.NotContains(t, failure.Error(), field.OriginalName)
			assert.Empty(t, failure.Metadata)
			assert.Empty(t, query)
			assert.Same(t, condition, prepared.FixedFilter)
		})
	}
}

func TestRawDSLViewExecutionError(t *testing.T) {
	err := interfaces.NewRawAggregationValidationError("aggs.group.field", "invalid field source_status")
	publicErr := rawDSLViewExecutionError(t.Context(), err)
	assertHTTPError(t, publicErr, http.StatusBadRequest)
	assert.NotContains(t, publicErr.Error(), "source_status")

	publicErr = rawDSLViewExecutionError(t.Context(), interfaces.NewSourceReadForbiddenError(errors.New("cannot search source_index")))
	assertHTTPError(t, publicErr, http.StatusForbidden)
	assert.NotContains(t, publicErr.Error(), "source_index")

	publicErr = rawDSLViewExecutionError(t.Context(), errors.New("index source_index rejected the request"))
	assertHTTPError(t, publicErr, http.StatusInternalServerError)
	assert.NotContains(t, publicErr.Error(), "source_index")
}

func TestRawQueryServiceExecuteInitialDSLQuery(t *testing.T) {
	withoutLogicalViewService(t)

	t.Run("applies timeout totals and aggregation paging", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexConnector := vmock.NewMockIndexConnector(ctrl)
		expectIndexConnectorClose(indexConnector)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{cs: mockCS, rs: mockRS}

		mockRS.EXPECT().GetAuthorizedResource(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).DoAndReturn(
			func(ctx context.Context, _ string, _ ...string) (*interfaces.Resource, error) {
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline)
				return &interfaces.Resource{
					EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
					Enabled:          true,
					CatalogID:        "catalog-1",
					SourceIdentifier: "events",
					SchemaDefinition: []*interfaces.Property{{Name: "id"}},
				}, nil
			}).Times(4)
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).DoAndReturn(
			func(ctx context.Context, _ string, _ bool) (*interfaces.Catalog, error) {
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline)
				return &interfaces.Catalog{
					EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"},
					Enabled:        true,
					ConnectorType:  "opensearch",
				}, nil
			}).Times(4)

		connectorFactory := vmock.NewMockConnectorFactory(ctrl)
		connectorFactory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
			Return(indexConnector, nil).Times(4)
		svc.cf = connectorFactory
		indexConnector.EXPECT().Connect(gomock.Any()).Return(nil).Times(4)

		callCount := 0
		indexConnector.EXPECT().ExecuteRawQuery(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any(), nil).
			DoAndReturn(func(ctx context.Context, resource *interfaces.Resource, query map[string]any, _ []string) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, "events", resource.SourceIdentifier)
				callCount++
				_, ok := ctx.Deadline()
				assert.True(t, ok)
				switch callCount {
				case 1:
					assert.NotContains(t, query, "track_total_hits")
				case 2:
					assert.Equal(t, true, query["track_total_hits"])
				default:
					assert.Equal(t, 0, query["size"])
					assert.NotContains(t, query, "from")
				}
				if callCount == 3 {
					return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}, {"id": 3}}}, nil
				}
				if callCount == 4 {
					return nil, interfaces.NewRawAggregationValidationError("aggs", "exactly one aggregation is required")
				}
				return &interfaces.ResourceDataQueryResult{}, nil
			}).Times(4)

		result, err := svc.Execute(context.Background(), &interfaces.RawQueryRequest{
			QueryFormat:     interfaces.QueryFormatDSL,
			Query:           map[string]any{"resource_id": "resource-1", "track_total_hits": true},
			QueryTimeoutSec: 1,
			Paging:          interfaces.PagingRequest{Limit: 10},
		})
		require.NoError(t, err)

		assert.False(t, result.IsSorted)

		result, err = svc.executeInitialDSLQuery(context.Background(), &interfaces.RawQueryRequest{
			Query:           map[string]any{"resource_id": "resource-1", "track_total_hits": false, "sort": []any{"id"}},
			QueryTimeoutSec: 1,
			NeedTotal:       true,
			Paging:          interfaces.PagingRequest{Limit: 10},
		})
		require.NoError(t, err)

		assert.True(t, result.IsSorted)

		result, err = svc.executeInitialDSLQuery(context.Background(), &interfaces.RawQueryRequest{
			Query: map[string]any{
				"resource_id": "resource-1",
				"sort":        []any{"id"},
				"aggs":        map[string]any{"by_status": map[string]any{"terms": map[string]any{"field": "status"}}},
			},
			QueryTimeoutSec: 1,
			Paging:          interfaces.PagingRequest{Limit: 1, Offset: 1},
		})
		require.NoError(t, err)
		assert.False(t, result.IsSorted)
		assert.Equal(t, []map[string]any{{"id": 2}}, result.Entries)

		_, err = svc.executeInitialDSLQuery(context.Background(), &interfaces.RawQueryRequest{
			Query: map[string]any{
				"resource_id": "resource-1",
				"aggs": map[string]any{
					"by_status": map[string]any{"terms": map[string]any{"field": "status"}},
					"by_type":   map[string]any{"terms": map[string]any{"field": "type"}},
				},
			},
			QueryTimeoutSec: 1,
			Paging:          interfaces.PagingRequest{Limit: 2},
		})
		assertHTTPError(t, err, http.StatusBadRequest)
	})

	t.Run("fails before executing DSL when connector connection fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexConnector := vmock.NewMockIndexConnector(ctrl)
		expectIndexConnectorClose(indexConnector)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{cs: mockCS, rs: mockRS}
		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			SourceIdentifier: "events",
			Status:           interfaces.ResourceStatusActive,
			SchemaDefinition: []*interfaces.Property{{Name: "id"}},
		}
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true, ConnectorType: "opensearch"}
		expectRawQueryResource(mockRS, "resource-1", resource)
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).Return(catalog, nil)
		connectorFactory := vmock.NewMockConnectorFactory(ctrl)
		connectorFactory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
			Return(indexConnector, nil)
		svc.cf = connectorFactory
		indexConnector.EXPECT().Connect(gomock.Any()).Return(errors.New("connection refused"))

		_, err := svc.Execute(context.Background(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatDSL,
			Query:       map[string]any{"resource_id": "resource-1"},
			Paging:      interfaces.PagingRequest{Limit: 10},
		})

		assertHTTPError(t, err, http.StatusInternalServerError)
		assert.Equal(t, []string{"resource-1"}, RawQueryErrorResourceIDs(err))
	})
}

func TestRawQueryServicePrepareOpenSearchQuery(t *testing.T) {
	t.Run("requires a stable sort", func(t *testing.T) {
		svc := &rawQueryService{}
		_, err := svc.prepareOpenSearchQuery(context.Background(), &interfaces.RawQueryRequest{
			Query:  map[string]any{"resource_id": "resource-1"},
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 10},
		})

		assertHTTPError(t, err, http.StatusBadRequest)
		assert.ErrorContains(t, err, "sort is required")
	})

	t.Run("requires query data permission independently from view detail", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{rs: mockRS}
		permissionErr := httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)

		mockRS.EXPECT().GetAuthorizedResource(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).
			Return(nil, permissionErr)

		_, err := svc.prepareOpenSearchQuery(context.Background(), &interfaces.RawQueryRequest{
			Query: map[string]any{
				"resource_id": "resource-1",
				"sort":        []any{"timestamp"},
			},
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 10},
		})

		require.ErrorIs(t, err, permissionErr)
	})

	t.Run("drops client search after and freezes first page paging", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{cs: mockCS, rs: mockRS}
		clientSearchAfter := []any{"client-cursor"}
		requestQuery := map[string]any{
			"resource_id":  "resource-1",
			"sort":         []any{"timestamp"},
			"search_after": clientSearchAfter,
			"size":         999,
		}

		mockRS.EXPECT().GetAuthorizedResource(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(&interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			SourceIdentifier: "events",
			SchemaDefinition: []*interfaces.Property{{Name: "id"}},
		}, nil)
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).Return(&interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"},
			Enabled:        true,
			ConnectorType:  "opensearch",
		}, nil)

		prepared, err := svc.prepareOpenSearchQuery(context.Background(), &interfaces.RawQueryRequest{
			Query:     requestQuery,
			NeedTotal: true,
			Paging: interfaces.PagingRequest{
				Mode:   interfaces.PagingModeCursor,
				Limit:  25,
				Offset: 50,
			},
		})

		require.NoError(t, err)
		assert.Equal(t, "events", prepared.Source.SourceIdentifier)
		assert.Same(t, prepared.Resource, prepared.Source)
		assert.Nil(t, prepared.Conn)
		assert.Nil(t, prepared.FixedFilter)
		assert.Equal(t, "catalog-1", prepared.Catalog.ID)
		assert.Empty(t, prepared.Warning)
		assert.Equal(t, []any{"timestamp"}, prepared.Query["sort"])
		assert.Equal(t, 25, prepared.Query["size"])
		assert.Equal(t, 50, prepared.Query["from"])
		assert.Equal(t, true, prepared.Query["track_total_hits"])
		assert.NotContains(t, prepared.Query, "resource_id")
		assert.NotContains(t, prepared.Query, "search_after")
		assert.Equal(t, clientSearchAfter, requestQuery["search_after"])
	})
}

func TestRawQueryServiceExecuteInitialOpenSearchCursor(t *testing.T) {
	t.Run("requires point-in-time support", func(t *testing.T) {
		withoutLogicalViewService(t)
		svc, rs, cs, cf := mysqlRawServices(t)
		resource := builderTestResource()
		resource.Category = interfaces.ResourceCategoryIndex
		resource.SourceIdentifier = "events"
		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true, ConnectorType: "opensearch"}
		expectRawQueryResource(rs, resource.ID, resource)
		cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
		connector := vmock.NewMockIndexConnector(gomock.NewController(t))
		expectIndexConnectorClose(connector)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)

		result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
			QueryFormat: interfaces.QueryFormatDSL,
			Query:       map[string]any{"resource_id": resource.ID, "sort": []any{"id"}},
			Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
		})
		assert.Nil(t, result)
		assertHTTPError(t, err, http.StatusInternalServerError)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})

	t.Run("closes cursor when initial page reaches total", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexConnector := vmock.NewMockIndexConnector(ctrl)
		expectIndexConnectorClose(indexConnector)
		mockCS := vmock.NewMockCatalogService(ctrl)
		mockRS := vmock.NewMockResourceService(ctrl)
		svc := &rawQueryService{cs: mockCS, rs: mockRS}

		mockRS.EXPECT().GetAuthorizedResource(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).DoAndReturn(
			func(ctx context.Context, _ string, _ ...string) (*interfaces.Resource, error) {
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline)
				return &interfaces.Resource{
					EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
					Enabled:          true,
					CatalogID:        "catalog-1",
					SourceIdentifier: "events",
					SchemaDefinition: []*interfaces.Property{{Name: "id"}},
				}, nil
			})
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).DoAndReturn(
			func(ctx context.Context, _ string, _ bool) (*interfaces.Catalog, error) {
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline)
				return &interfaces.Catalog{
					EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"},
					Enabled:        true,
					ConnectorType:  "opensearch",
				}, nil
			})

		connectorFactory := vmock.NewMockConnectorFactory(ctrl)
		opener := vmock.NewMockIndexReadSessionConnector(ctrl)
		stream := vmock.NewMockQueryPageSession(ctrl)
		connectorFactory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
			Return(&cursorIndexConnector{indexConnector, opener}, nil)
		svc.cf = connectorFactory
		indexConnector.EXPECT().Connect(gomock.Any()).Return(nil)

		opener.EXPECT().OpenRawIndexRead(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, resource *interfaces.Resource, query map[string]any, _ time.Duration) (interfaces.QueryPageSession, error) {
				assert.Equal(t, 1, rawQueryCursorSessions.ActiveCount())
				assert.Equal(t, "events", resource.SourceIdentifier)
				assert.Equal(t, 90, query["from"])
				assert.Equal(t, true, query["track_total_hits"])
				_, hasDeadline := ctx.Deadline()
				assert.True(t, hasDeadline)
				return stream, nil
			})
		gomock.InOrder(
			stream.EXPECT().ReadPage(gomock.Any(), 2).Return(&interfaces.QueryPage{
				Entries: []map[string]any{{"id": "91"}, {"id": "92"}}, TotalCount: int64Pointer(92),
			}, nil),
			stream.EXPECT().Close().Return(nil),
		)

		result, err := svc.executeInitialOpenSearchCursor(compileTestContext(), &interfaces.RawQueryRequest{
			Query: map[string]any{
				"resource_id": "resource-1",
				"sort":        []any{"timestamp"},
			},
			NeedTotal:       true,
			QueryTimeoutSec: 1,
			Paging:          interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: 90, Limit: 2},
		})

		require.NoError(t, err)
		assert.Nil(t, result.Paging.NextCursor)
		require.NotNil(t, result.TotalCount)
		assert.Equal(t, int64(92), *result.TotalCount)
		assert.Zero(t, rawQueryCursorSessions.ActiveCount())
	})

	for _, tc := range []struct {
		name       string
		global     int
		viewBacked bool
		details    string
	}{
		{name: "account quota prevents opening native PIT", global: 2, details: "per-account cursor session limit reached"},
		{name: "global quota prevents opening view PIT", global: 1, viewBacked: true, details: "global cursor session limit reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, rs, cs, cf := mysqlRawServices(t)
			ctx := cursorTestContext(t.Context(), "caller")
			manager := query_control.NewCursorSessionManager(tc.global, 1)
			previous := rawQueryCursorSessions
			rawQueryCursorSessions = manager
			t.Cleanup(func() {
				manager.CloseIdleSessions()
				rawQueryCursorSessions = previous
			})

			owner := ctx
			if tc.viewBacked {
				owner = cursorTestContext(t.Context(), "another-account")
			}
			_, err := manager.Create(owner, "existing-catalog", nil, 1, 60, 0)
			require.NoError(t, err)

			view, source, catalog := rawDSLViewResources()
			target := source
			sort := []any{"source_status"}
			if tc.viewBacked {
				target = view
				sort = []any{"status"}
				preparer := mockRawDSLViewPreparer(t, gomock.NewController(t))
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).
					Return(interfaces.ConnectorAvailability{Available: true, Enabled: true})
				preparer.EXPECT().PrepareDSLQuery(gomock.Any(),
					map[string]any{"sort": sort}, view, interfaces.PagingModeCursor).
					Return(&interfaces.PreparedDSLQuery{
						Source: source, Query: map[string]any{"sort": []any{"source_status"}}, ViewBinding: rawDSLTestBinding{viewID: view.ID},
					}, nil)
			}
			expectRawQueryResource(rs, target.ID, target)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

			result, err := svc.Execute(ctx, &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL,
				Query:       map[string]any{"resource_id": target.ID, "sort": sort},
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 60},
			})
			assert.Nil(t, result)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, http.StatusTooManyRequests, failure.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_CursorSessionLimitExceeded, failure.ErrorCode)
			assert.Equal(t, tc.details, failure.ErrorDetails)
			assert.Equal(t, 1, manager.ActiveCount())
		})
	}
}

func TestRawQueryServiceOpenSearchReadSession(t *testing.T) {
	withoutLogicalViewService(t)

	svc, rs, cs, cf := mysqlRawServices(t)
	resource := builderTestResource()
	resource.Category = interfaces.ResourceCategoryIndex
	resource.SourceIdentifier = "events"
	catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true, ConnectorType: "opensearch"}
	expectRawQueryResource(rs, resource.ID, resource)
	expectRawQueryResources(rs, []string{resource.ID}, resource)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
	cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
	ctrl := gomock.NewController(t)
	base := vmock.NewMockIndexConnector(ctrl)
	opener := vmock.NewMockIndexReadSessionConnector(ctrl)
	session := vmock.NewMockQueryPageSession(ctrl)
	cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
		Return(&cursorIndexConnector{base, opener}, nil)
	total := int64(2)
	gomock.InOrder(
		base.EXPECT().Connect(gomock.Any()).Return(nil),
		opener.EXPECT().OpenRawIndexRead(gomock.Any(), resource, gomock.Any(), 60*time.Second).Return(session, nil),
		session.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
			Entries: []map[string]any{{"id": int64(1)}}, HasMore: true, TotalCount: &total,
		}, nil),
		cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
		cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil),
		session.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
			Entries: []map[string]any{{"id": int64(2)}}, TotalCount: &total,
		}, nil),
		session.EXPECT().Close().Return(nil),
		base.EXPECT().Close(gomock.Any()).Return(nil),
	)
	ctx := compileTestContext()
	first, err := svc.Execute(ctx, &interfaces.RawQueryRequest{
		QueryFormat: interfaces.QueryFormatDSL,
		Query:       map[string]any{"resource_id": resource.ID, "sort": []any{"id"}},
		NeedTotal:   true, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 60},
	})
	require.NoError(t, err)
	assert.True(t, first.IsSorted)
	require.NotNil(t, first.Paging.NextCursor)
	require.NotNil(t, first.TotalCount)
	assert.Equal(t, total, *first.TotalCount)
	cursor, err := rawQueryCursorSessions.Acquire(ctx, *first.Paging.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, resource.UpdateTime, cursor.ResourceStates[resource.ID].UpdateTime)
	assert.Equal(t, resource.Category, cursor.ResourceStates[resource.ID].Category)
	assert.Equal(t, resource.SourceIdentifier, cursor.ReadIndexName)
	rawQueryCursorSessions.Release(cursor)
	last, err := svc.Execute(ctx, &interfaces.RawQueryRequest{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}})
	require.NoError(t, err)
	assert.True(t, last.IsSorted)
	assert.Equal(t, []map[string]any{{"id": int64(2)}}, last.Entries)
	assert.Nil(t, last.Paging.NextCursor)
}

func TestRawQueryServiceInitialOpenSearchCursorReleasesFailedConnector(t *testing.T) {
	for _, tc := range []struct {
		name       string
		connectErr error
	}{
		{name: "connection fails before opening a PIT", connectErr: errors.New("connection refused")},
		{name: "PIT opening fails"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withoutLogicalViewService(t)
			svc, resources, catalogs, factory := mysqlRawServices(t)
			resource := builderTestResource()
			resource.Category = interfaces.ResourceCategoryIndex
			resource.SourceIdentifier = "events"
			catalog := &interfaces.Catalog{
				EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID},
				ConnectorType:  "opensearch",
				Enabled:        true,
			}
			expectRawQueryResource(resources, resource.ID, resource)
			catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)

			ctrl := gomock.NewController(t)
			base := vmock.NewMockIndexConnector(ctrl)
			opener := vmock.NewMockIndexReadSessionConnector(ctrl)
			factory.EXPECT().CreateConnectorInstance(gomock.Any(), catalog.ConnectorType, catalog.ConnectorCfg).
				DoAndReturn(func(context.Context, string, interfaces.ConnectorConfig) (interfaces.Connector, error) {
					assert.Equal(t, 1, rawQueryCursorSessions.ActiveCount())
					return &cursorIndexConnector{base, opener}, nil
				})
			connect := base.EXPECT().Connect(gomock.Any()).Return(tc.connectErr)
			if tc.connectErr == nil {
				connect = opener.EXPECT().OpenRawIndexRead(gomock.Any(), resource, gomock.Any(), time.Minute).
					After(connect).Return(nil, errors.New("PIT unavailable"))
			}
			base.EXPECT().Close(gomock.Any()).After(connect).Return(nil)

			result, err := svc.Execute(compileTestContext(), &interfaces.RawQueryRequest{
				QueryFormat: interfaces.QueryFormatDSL,
				Query:       map[string]any{"resource_id": resource.ID, "sort": []any{"timestamp"}},
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 60},
			})
			assertHTTPError(t, err, http.StatusInternalServerError)
			assert.Nil(t, result)
			assert.Zero(t, rawQueryCursorSessions.ActiveCount())
		})
	}
}

func TestHasOpenSearchAggregation(t *testing.T) {
	tests := []struct {
		name  string
		query map[string]any
		want  bool
	}{
		{name: "aggs", query: map[string]any{"aggs": map[string]any{"by_category": map[string]any{}}}, want: true},
		{name: "aggregations", query: map[string]any{"aggregations": map[string]any{"by_category": map[string]any{}}}, want: true},
		{name: "without aggregation", query: map[string]any{"query": map[string]any{"match_all": map[string]any{}}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, hasOpenSearchAggregation(test.query))
		})
	}
}
