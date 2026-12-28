// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/raw_query"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func setupRawQueryHandlerTest(t *testing.T) *gin.Engine {
	t.Helper()

	engine := gin.New()
	engine.Use(gin.Recovery())

	handler := MockNewRestHandler(&common.AppSetting{}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	handler.RegisterPublic(engine)
	return engine
}

func Test_RawQueryRestHandler_RawQuery(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	const url = "/api/vega-backend/in/v1/resources/query"

	t.Run("executes raw query with defaults", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		service := vmock.NewMockRawQueryService(ctrl)
		service.EXPECT().
			Execute(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.RawQueryRequest{})).
			DoAndReturn(func(_ context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
				totalCount := int64(0)
				assert.Equal(t, interfaces.QueryFormatSQL, req.QueryFormat)

				assert.Equal(t, 60, req.QueryTimeoutSec)
				assert.True(t, req.NeedTotal)
				created, err := time.Parse(time.RFC3339Nano, "2026-01-02T03:04:05.123456789+05:45")
				require.NoError(t, err)
				return &interfaces.ResourceDataQueryResult{
					Columns: []interfaces.ColumnInfo{
						{Name: "id", Type: "string", NativeType: "varchar"},
						{Name: "created", Type: interfaces.DataType_Timestamp},
					},
					Entries:       []map[string]any{{"id": "1", "created": []any{common.MillisTime{Time: created}, nil}}},
					TotalCount:    &totalCount,
					IsSorted:      true,
					IsApproximate: true,
					QuerySource:   interfaces.ResourceQueryFromSource,
					ResourceIDs:   []string{"table-id"},
					SearchAfter:   []any{"1"},
					Warnings:      []string{"deprecated resource"},
					Paging:        &interfaces.PagingResponse{NextCursor: new("cursor-1"), ExpiresAtSec: new(int64(10))},
				}, nil
			})
		engine := setupRawQueryHandlerTest(t)
		patches := gomonkey.ApplyFunc(raw_query.NewRawQueryService, func(*common.AppSetting) interfaces.RawQueryService {
			return service
		})
		defer patches.Reset()

		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"query_format":"sql","query":"select 1","need_total":true}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.JSONEq(t, `{
			"columns":[{"name":"id","type":"string"},{"name":"created","type":"timestamp"}],
			"entries":[{"id":"1","created":["2026-01-02T03:04:05.123+05:45",null]}],
			"total_count":0,
			"warnings":["deprecated resource"],
			"paging":{"next_cursor":"cursor-1","expires_at_sec":10}
		}`, w.Body.String())
	})

	t.Run("omits total count when not requested", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)
		service := vmock.NewMockRawQueryService(ctrl)
		service.EXPECT().
			Execute(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.RawQueryRequest{})).
			DoAndReturn(func(_ context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
				assert.False(t, req.NeedTotal)
				return &interfaces.ResourceDataQueryResult{
					Columns: []interfaces.ColumnInfo{},
					Entries: []map[string]any{},
				}, nil
			})
		engine := setupRawQueryHandlerTest(t)
		patches := gomonkey.ApplyFunc(raw_query.NewRawQueryService, func(*common.AppSetting) interfaces.RawQueryService {
			return service
		})
		defer patches.Reset()

		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"query_format":"sql","query":"select 1"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.JSONEq(t, `{"columns":[],"entries":[]}`, w.Body.String())
	})

	t.Run("rejects invalid query timeout", func(t *testing.T) {
		engine := setupRawQueryHandlerTest(t)

		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"query_format":"sql","query":"select 1","query_timeout_sec":3601}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Query.InvalidParameter.QueryTimeout")
	})
}

func TestRestHandlerCloseCursor(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	engine := setupRawQueryHandlerTest(t)
	const path = "/api/vega-backend/in/v1/resources/cursors/cursor-1"
	patches := gomonkey.ApplyFunc(query_control.CloseCursorSession, func(ctx context.Context, cursor string) error {
		assert.Equal(t, interfaces.AccountInfo{ID: "account-a", Type: "user"}, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
		assert.Equal(t, "cursor-1", cursor)
		return nil
	})
	defer patches.Reset()
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "account-a")
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
}

func TestCloseCursorWithProxy(t *testing.T) {
	owner := interfaces.AccountInfo{ID: "caller-1", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, owner)
	ctx = interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{ID: "proxy-1", Type: interfaces.ProxyAccountTypeApp})
	first, err := query_control.ExecuteInitialResourceDataCursor(ctx, sampleDatasetResource(),
		nil, interfaces.ResourceCategoryDataset, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}},
		testutil.ResourceDataPageRunnerFunc(func(_ context.Context, _ *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
			return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}}, nil
		}))
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	cursor := *first.Paging.NextCursor
	t.Cleanup(func() { _ = query_control.CloseCursorSession(ctx, cursor) })

	engine := gin.New()
	(&restHandler{}).RegisterPublic(engine)
	for _, test := range []struct {
		name, id, accountType, proxyID string
		status                         int
	}{
		{"different owner with the same proxy", "other-caller", owner.Type, "proxy-1", http.StatusForbidden},
		{"same ID and different account type", owner.ID, interfaces.ProxyAccountTypeApp, "", http.StatusForbidden},
		{"owner without a proxy account", owner.ID, owner.Type, "", http.StatusNoContent},
		{"already closed with an unavailable proxy account", owner.ID, owner.Type, "disabled-proxy", http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/proxy/resources/cursors/"+cursor, nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, test.id)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, test.accountType)
			if test.proxyID != "" {
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, test.proxyID)
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ProxyAccountTypeApp)
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			require.Equal(t, test.status, w.Code, w.Body.String())
		})
	}
}
