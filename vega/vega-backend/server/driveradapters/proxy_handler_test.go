// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/raw_query"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type capturedProxyAudit struct {
	events []proxyReadAuditEvent
}

func (a *capturedProxyAudit) RecordProxyRead(_ context.Context, event proxyReadAuditEvent) {
	a.events = append(a.events, event)
}

func setupProxyReadHandlerTest(t *testing.T, expectManagedProxyLookup bool) (*gin.Engine, *restHandler, *vmock.MockResourceService, *vmock.MockResourceDataService, *capturedProxyAudit) {
	t.Helper()
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	rds := vmock.NewMockResourceDataService(ctrl)
	audit := &capturedProxyAudit{}
	pas := vmock.NewMockProxyAuthorizationService(ctrl)
	if expectManagedProxyLookup {
		pas.EXPECT().GetManagedProxy(gomock.Any(), "proxy-1").Return(&interfaces.ManagedProxyAccount{
			ProxyAccountID: "proxy-1", AccountType: interfaces.ProxyAccountTypeApp,
			ManagedBy: interfaces.ProxyManagerBKN, ManagedResourceType: interfaces.ProxyManagedResourceTypeKN,
			ManagedResourceID: "kn-1", LifecycleStatus: interfaces.ProxyLifecycleActive, Enabled: true,
		}, nil)
	}
	handler := &restHandler{rs: rs, rds: rds, proxyAuditRecorder: audit, pas: pas}
	engine := gin.New()
	engine.Use(gin.Recovery(), handler.TraceContextMiddleware())
	engine.GET("/api/vega-backend/in/v1/proxy/resources/:id/schema", handler.GetResourceSchemaByProxy)
	engine.POST("/api/vega-backend/in/v1/proxy/resources/:id/data", handler.PostResourceDataByProxy)
	return engine, handler, rs, rds, audit
}

func setProxyReadHeaders(req *http.Request) {
	req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, "proxy-1")
	req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ProxyAccountTypeApp)
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller-1")
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
}

func TestRestHandlerGetResourceSchemaByProxy(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	engine, _, rs, _, audit := setupProxyReadHandlerTest(t, true)
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1", Name: "secret-name"},
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
	}
	rs.EXPECT().InternalGetByID(gomock.Any(), gomock.Nil(), "resource-1").
		DoAndReturn(func(ctx context.Context, _ any, _ string) (*interfaces.Resource, error) {
			account, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
			require.True(t, ok)
			assert.Equal(t, interfaces.AccountInfo{ID: "caller-1", Type: "user"}, account)
			return resource, nil
		})

	rs.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL).
		DoAndReturn(func(ctx context.Context, _, _ string) error {
			assert.Equal(t, interfaces.AccountInfo{ID: "proxy-1", Type: "app"}, interfaces.AuthorizationAccount(ctx))
			return nil
		})
	req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/proxy/resources/resource-1/schema?operation=view_detail", nil)
	setProxyReadHeaders(req)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"schema_definition"`)
	assert.Contains(t, w.Body.String(), `"name":"secret-name"`)
	require.Len(t, audit.events, 1)
	assert.Equal(t, "allow", audit.events[0].Decision)
	assert.Equal(t, "caller-1", audit.events[0].CallerID)
	assert.Equal(t, "proxy-1", audit.events[0].ProxyAccountID)
	assert.Equal(t, "resource-1", audit.events[0].ResourceID)
	assert.Equal(t, interfaces.OPERATION_TYPE_VIEW_DETAIL, audit.events[0].Operation)
}

func TestRestHandlerPostResourceDataByProxy(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	t.Run("queries data after final proxy PEP", func(t *testing.T) {
		engine, _, _, rds, audit := setupProxyReadHandlerTest(t, true)
		resource := sampleDatasetResource()
		resource.ID = "resource-1"
		rds.EXPECT().QueryByID(gomock.Any(), resource.ID, gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ string, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, string, error) {
				account := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
				assert.Equal(t, "caller-1", account.ID)
				assert.Equal(t, interfaces.AccountInfo{ID: "proxy-1", Type: "app"}, interfaces.AuthorizationAccount(ctx))
				assert.Equal(t, 2, params.Paging.Limit)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": "row-1"}}, TotalCount: new(int64(1))}, resource.Category, nil
			})

		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/resource-1/data", strings.NewReader(`{"paging":{"limit":2},"need_total":true}`))
		setProxyReadHeaders(req)
		req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"id":"row-1"`)
		require.Len(t, audit.events, 1)
		assert.Equal(t, "allow", audit.events[0].Decision)
	})

	t.Run("rejects a missing proxy account before authorization or physical read", func(t *testing.T) {
		engine, _, _, _, audit := setupProxyReadHandlerTest(t, false)
		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/resource-2/data", strings.NewReader(`{}`))
		setProxyReadHeaders(req)
		req.Header.Del(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID)
		req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusForbidden, w.Code)
		require.Len(t, audit.events, 1)
		assert.Equal(t, "caller-1", audit.events[0].CallerID)
		assert.Equal(t, "resource-2", audit.events[0].ResourceID)
		assert.Equal(t, interfaces.OPERATION_TYPE_QUERY_DATA, audit.events[0].Operation)
		assert.Equal(t, "deny", audit.events[0].Decision)
	})

	t.Run("rejects an unsupported override through the ordinary handler", func(t *testing.T) {
		engine, _, _, _, audit := setupProxyReadHandlerTest(t, true)
		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/resource-1/data", strings.NewReader(`{}`))
		setProxyReadHeaders(req)
		req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodPatch)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		assert.Empty(t, audit.events)
	})

	t.Run("allows a managed proxy with data_write to create a document", func(t *testing.T) {
		engine, handler, rs, _, _ := setupProxyReadHandlerTest(t, true)
		ds := vmock.NewMockDatasetService(gomock.NewController(t))
		handler.ds = ds
		resource := sampleDatasetResource()
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).
			DoAndReturn(func(ctx context.Context, _, _ string) error {
				assert.Equal(t, "caller-1", ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo).ID)
				assert.Equal(t, "proxy-1", interfaces.AuthorizationAccount(ctx).ID)
				return nil
			})
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
		ds.EXPECT().CreateDocument(gomock.Any(), resource, map[string]any{"id": "row-1"}).Return("doc-1", nil)
		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/"+resource.ID+"/data",
			strings.NewReader(`{"id":"row-1"}`))
		setProxyReadHeaders(req)
		req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodPost)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusCreated, w.Code)
		assert.JSONEq(t, `{"id":"doc-1"}`, w.Body.String())
	})

	for _, test := range []struct {
		name       string
		status     int
		code       string
		wantStatus int
		wantReason string
	}{
		{"proxy or policy denied", http.StatusForbidden, httperrors.PublicError_Forbidden, http.StatusForbidden, "proxy_or_policy_denied"},
		{"source read forbidden", http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden, http.StatusForbidden, "source_read_forbidden"},
		{"connector entitlement denied", http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied, http.StatusForbidden, "request_failed"},
		{"bkn-safe unavailable", http.StatusInternalServerError, verrors.VegaBackend_InternalError_CheckPermissionFailed, http.StatusServiceUnavailable, "authorization_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine, _, _, rds, audit := setupProxyReadHandlerTest(t, true)
			rds.EXPECT().QueryByID(gomock.Any(), "resource-1", gomock.Any()).
				Return(nil, "", httperrors.NewHTTPError(t.Context(), test.status, test.code))
			req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/resource-1/data", strings.NewReader(`{}`))
			setProxyReadHeaders(req)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			require.Equal(t, test.wantStatus, w.Code)
			require.Len(t, audit.events, 1)
			assert.Equal(t, "deny", audit.events[0].Decision)
			assert.Equal(t, test.wantReason, audit.events[0].Reason)
		})
	}
}

func TestProxyResourceReadAudit(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	resourceIDs := []string{"resource-1", "resource-2"}
	denied := httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden)
	unavailable := httperrors.NewHTTPError(t.Context(), http.StatusInternalServerError, verrors.VegaBackend_InternalError_CheckPermissionFailed)
	filterUnavailable := httperrors.NewHTTPError(t.Context(), http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed)
	sourceDenied := httperrors.NewHTTPError(t.Context(), http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden)
	cursorOwnerMismatch := httperrors.NewHTTPError(t.Context(), http.StatusForbidden, verrors.VegaBackend_Query_InvalidParameter)

	for _, tc := range []struct {
		name      string
		method    string
		path      string
		operation string
		decision  string
		reason    string
		status    int
		resultErr error
	}{
		{"batch allow", http.MethodGet, "/resource-1,resource-2", interfaces.OPERATION_TYPE_VIEW_DETAIL, "allow", "", http.StatusOK, nil},
		{"batch deny", http.MethodGet, "/resource-1,resource-2", interfaces.OPERATION_TYPE_VIEW_DETAIL, "deny", "proxy_or_policy_denied", http.StatusForbidden, denied},
		{"batch authorization unavailable", http.MethodGet, "/resource-1,resource-2", interfaces.OPERATION_TYPE_VIEW_DETAIL, "deny", "authorization_unavailable", http.StatusServiceUnavailable, filterUnavailable},
		{"batch missing resource", http.MethodGet, "/resource-1,resource-2", interfaces.OPERATION_TYPE_VIEW_DETAIL, "deny", "request_failed", http.StatusNotFound, nil},
		{"raw query allow", http.MethodPost, "/query", interfaces.OPERATION_TYPE_QUERY_DATA, "allow", "", http.StatusOK, nil},
		{"raw query deny", http.MethodPost, "/query", interfaces.OPERATION_TYPE_QUERY_DATA, "deny", "proxy_or_policy_denied", http.StatusForbidden, denied},
		{"raw query source read forbidden", http.MethodPost, "/query", interfaces.OPERATION_TYPE_QUERY_DATA, "deny", "source_read_forbidden", http.StatusForbidden, sourceDenied},
		{"raw query cursor owner mismatch", http.MethodPost, "/query", interfaces.OPERATION_TYPE_QUERY_DATA, "deny", "request_failed", http.StatusForbidden, cursorOwnerMismatch},
		{"raw query authorization unavailable", http.MethodPost, "/query", interfaces.OPERATION_TYPE_QUERY_DATA, "deny", "authorization_unavailable", http.StatusServiceUnavailable, unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, handler, rs, _, audit := setupProxyReadHandlerTest(t, true)
			var body string
			if tc.method == http.MethodGet {
				engine.GET("/api/vega-backend/in/v1/proxy/resources/:id", handler.GetResourcesByProxy)
				resources := []*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: resourceIDs[0]}}, {EntityMetadata: interfaces.EntityMetadata{ID: resourceIDs[1]}}}
				if tc.status == http.StatusNotFound {
					resources = resources[:1]
				}
				rs.EXPECT().GetByIDs(gomock.Any(), resourceIDs, true).Return(resources, tc.resultErr)
			} else {
				engine.POST("/api/vega-backend/in/v1/proxy/resources/query", handler.RawQueryByProxy)
				service := vmock.NewMockRawQueryService(gomock.NewController(t))
				var response *interfaces.ResourceDataQueryResult
				if tc.resultErr == nil {
					response = &interfaces.ResourceDataQueryResult{ResourceIDs: resourceIDs}
				}
				service.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(
					func(ctx context.Context, _ *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
						assert.Equal(t, interfaces.AccountInfo{ID: "caller-1", Type: interfaces.ACCESSOR_TYPE_USER}, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
						return response, tc.resultErr
					})
				patches := gomonkey.ApplyFunc(raw_query.NewRawQueryService, func(*common.AppSetting) interfaces.RawQueryService {
					return service
				})
				defer patches.Reset()
				body = `{"query_format":"sql","query":"select 1"}`
				if errors.Is(tc.resultErr, cursorOwnerMismatch) {
					body = `{"paging":{"cursor":"cursor-1"}}`
				}
			}
			req := httptest.NewRequest(tc.method, "/api/vega-backend/in/v1/proxy/resources"+tc.path, strings.NewReader(body))
			setProxyReadHeaders(req)
			if tc.name == "raw query allow" {
				req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, " caller-1 ")
				req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, " user ")
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Len(t, audit.events, 1)
			event := audit.events[0]
			assert.Equal(t, "caller-1", event.CallerID)
			assert.Equal(t, interfaces.ACCESSOR_TYPE_USER, event.CallerType)
			assert.Equal(t, "proxy-1", event.ProxyAccountID)
			assert.Equal(t, interfaces.ProxyAccountTypeApp, event.ProxyAccountType)
			assert.Equal(t, tc.operation, event.Operation)
			assert.Equal(t, tc.decision, event.Decision)
			assert.Equal(t, tc.reason, event.Reason)
			if tc.status == http.StatusServiceUnavailable {
				assert.Contains(t, w.Body.String(), httperrors.PublicError_ServiceUnavailable)
			}
			if tc.method == http.MethodGet || tc.resultErr == nil {
				assert.Equal(t, resourceIDs, event.ResourceIDs)
			}
		})
	}

	t.Run("raw query with invalid body", func(t *testing.T) {
		engine, handler, _, _, audit := setupProxyReadHandlerTest(t, true)
		const path = "/api/vega-backend/in/v1/proxy/resources/query"
		engine.POST(path, handler.RawQueryByProxy)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"query":`))
		setProxyReadHeaders(req)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Len(t, audit.events, 1)
		event := audit.events[0]
		assert.Equal(t, "caller-1", event.CallerID)
		assert.Equal(t, "proxy-1", event.ProxyAccountID)
		assert.Equal(t, interfaces.OPERATION_TYPE_QUERY_DATA, event.Operation)
		assert.Equal(t, "deny", event.Decision)
		assert.Equal(t, "request_failed", event.Reason)
		assert.Empty(t, event.ResourceIDs)
	})
}

func TestRestHandlerProxyReadRejectsInternalResource(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	for _, test := range []struct {
		name      string
		method    string
		url       string
		operation string
		body      string
	}{
		{
			name:      "schema",
			method:    http.MethodGet,
			url:       "/api/vega-backend/in/v1/proxy/resources/resource-1/schema?operation=view_detail",
			operation: interfaces.OPERATION_TYPE_VIEW_DETAIL,
		},
		{
			name:      "data",
			method:    http.MethodPost,
			url:       "/api/vega-backend/in/v1/proxy/resources/resource-1/data",
			operation: interfaces.OPERATION_TYPE_QUERY_DATA,
			body:      `{}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine, _, rs, rds, audit := setupProxyReadHandlerTest(t, true)
			denied := httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden)
			if test.method == http.MethodGet {
				rs.EXPECT().InternalGetByID(gomock.Any(), gomock.Nil(), "resource-1").
					Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, Builtin: true}, nil)
				rs.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", test.operation).Return(denied)
			} else {
				rds.EXPECT().QueryByID(gomock.Any(), "resource-1", gomock.Any()).Return(nil, "", denied)
			}

			req := httptest.NewRequest(test.method, test.url, strings.NewReader(test.body))
			setProxyReadHeaders(req)
			if test.operation == interfaces.OPERATION_TYPE_QUERY_DATA {
				req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			require.Len(t, audit.events, 1)
			assert.Equal(t, "deny", audit.events[0].Decision)
			assert.Equal(t, "proxy_or_policy_denied", audit.events[0].Reason)
		})
	}
}

func TestRestHandlerProxyRouteWhitelist(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	engine := gin.New()
	(&restHandler{}).RegisterPublic(engine)

	routes := map[string]bool{}
	for _, route := range engine.Routes() {
		if strings.Contains(route.Path, "/in/v1/proxy/") {
			routes[route.Method+" "+route.Path] = true
			handlerName := strings.TrimSuffix(route.Handler, "-fm")
			assert.True(t, strings.HasSuffix(handlerName, "ByProxy"), "%s %s uses %s", route.Method, route.Path, handlerName)
		}
	}
	assert.Equal(t, map[string]bool{
		"GET /api/vega-backend/in/v1/proxy/resources/:id":                true,
		"GET /api/vega-backend/in/v1/proxy/resources/:id/schema":         true,
		"POST /api/vega-backend/in/v1/proxy/resources/:id/data":          true,
		"POST /api/vega-backend/in/v1/proxy/resources/query":             true,
		"DELETE /api/vega-backend/in/v1/proxy/resources/cursors/:cursor": true,
		"PUT /api/vega-backend/in/v1/proxy/resources/:id/data/:docid":    true,
		"DELETE /api/vega-backend/in/v1/proxy/resources/:id/data/:docid": true,
	}, routes)
}

func TestRestHandlerPublicAPIPreservesAuthenticatedCallerAndStripsProxyContext(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	rs := vmock.NewMockResourceService(ctrl)
	as := vmock.NewMockAuthService(ctrl)
	handler := &restHandler{as: as, rs: rs}
	engine := gin.New()
	public := engine.Group("/api/vega-backend/v1", handler.stripProxyInternalHeaders())
	public.GET("/resources/:id", handler.GetResourcesByEx)
	as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).
		Return(hydra.Visitor{ID: "caller-1", Type: "user"}, nil)

	rs.EXPECT().GetByIDs(gomock.Any(), []string{"resource-1"}, true).
		DoAndReturn(func(ctx context.Context, _ []string, _ bool) ([]*interfaces.Resource, error) {
			account := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
			assert.Equal(t, interfaces.AccountInfo{ID: "caller-1", Type: "user"}, account)
			return []*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}}}, nil
		})

	req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/v1/resources/resource-1", nil)
	setProxyReadHeaders(req)
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller-1")
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "caller-1", req.Header.Get(interfaces.HTTP_HEADER_ACCOUNT_ID))
	assert.Equal(t, "user", req.Header.Get(interfaces.HTTP_HEADER_ACCOUNT_TYPE))
	for _, header := range trustedProxyContextHeaders {
		assert.Empty(t, req.Header.Get(header), header)
	}
}

func TestAuthorizeProxyAccount(t *testing.T) {
	for _, tt := range []struct {
		name, callerID, proxyID, proxyType string
		allowed                            bool
	}{
		{"managed application", "caller", "proxy", interfaces.ProxyAccountTypeApp, true},
		{"user", "caller", "grantor", interfaces.ACCESSOR_TYPE_USER, true},
		{"administrator", "caller", interfaces.ADMIN_ACCOUNT_ID, interfaces.ACCESSOR_TYPE_USER, true},
		{"missing caller", "", "grantor", interfaces.ACCESSOR_TYPE_USER, false},
		{"missing proxy ID", "caller", "", interfaces.ACCESSOR_TYPE_USER, false},
		{"missing proxy type", "caller", "proxy", "", false},
		{"unknown proxy type", "caller", "proxy", "unknown", false},
		{"administrator with wrong type", "caller", interfaces.ADMIN_ACCOUNT_ID, interfaces.ProxyAccountTypeApp, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			callerAccount := interfaces.AccountInfo{ID: tt.callerID, Type: interfaces.ACCESSOR_TYPE_USER}
			proxy := interfaces.AccountInfo{ID: tt.proxyID, Type: tt.proxyType}
			pas := vmock.NewMockProxyAuthorizationService(gomock.NewController(t))
			if tt.allowed && tt.proxyType == interfaces.ProxyAccountTypeApp {
				pas.EXPECT().GetManagedProxy(gomock.Any(), tt.proxyID).DoAndReturn(
					func(ctx context.Context, id string) (*interfaces.ManagedProxyAccount, error) {
						require.Equal(t, callerAccount, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
						return &interfaces.ManagedProxyAccount{
							ProxyAccountID: id, AccountType: interfaces.ProxyAccountTypeApp, ManagedBy: interfaces.ProxyManagerBKN,
							ManagedResourceType: interfaces.ProxyManagedResourceTypeKN, ManagedResourceID: "kn",
							LifecycleStatus: interfaces.ProxyLifecycleActive, Enabled: true,
						}, nil
					},
				)
			}
			audit := &capturedProxyAudit{}
			handler := &restHandler{pas: pas, proxyAuditRecorder: audit}
			ctx, err := handler.authorizeProxyAccount(t.Context(), callerAccount, proxy)
			assert.Empty(t, audit.events)
			if !tt.allowed {
				require.ErrorIs(t, err, interfaces.ErrProxyAuthorizationDenied)
				assert.Nil(t, ctx)
				return
			}
			require.NoError(t, err)
			require.Equal(t, callerAccount, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
			account, ok := interfaces.ProxyAccountFromContext(ctx)
			require.True(t, ok)
			assert.Equal(t, proxy, account)
		})
	}
}

func TestInternalResourceRoutesSeparateCallerAndProxy(t *testing.T) {
	engine := gin.New()
	(&restHandler{}).RegisterPublic(engine)
	for _, tc := range []struct {
		method    string
		path      string
		sendProxy bool
	}{
		{http.MethodGet, "/resources/resource-1", true},
		{http.MethodGet, "/resources/resource-1/schema", true},
		{http.MethodPost, "/resources/query", true},
		{http.MethodPost, "/resources/resource-1/data", true},
		{http.MethodPut, "/resources/resource-1/data/doc-1", true},
		{http.MethodDelete, "/resources/resource-1/data/doc-1", true},
		{http.MethodDelete, "/resources/cursors/cursor-1", true},
		{http.MethodGet, "/proxy/resources/resource-1", false},
		{http.MethodGet, "/proxy/resources/resource-1/schema", false},
		{http.MethodPost, "/proxy/resources/query", false},
		{http.MethodPost, "/proxy/resources/resource-1/data", false},
		{http.MethodPut, "/proxy/resources/dataset-1/data/doc-1", false},
		{http.MethodDelete, "/proxy/resources/dataset-1/data/doc-1", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/vega-backend/in/v1"+tc.path, nil)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			if tc.sendProxy {
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, "proxy")
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ProxyAccountTypeApp)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		})
	}
}

func TestManagedProxyResourceDataRechecksResourcePermission(t *testing.T) {
	for _, tc := range []struct {
		name, override string
		proxyErr       error
		withProxy      bool
		check          bool
		status         int
	}{
		{"authorized proxy", http.MethodGet, nil, true, true, http.StatusOK},
		{"no query permission", http.MethodGet, nil, true, true, http.StatusForbidden},
		{"disabled proxy", http.MethodGet, interfaces.ErrProxyAuthorizationDenied, true, false, http.StatusForbidden},
		{"proxy state unavailable", http.MethodGet, interfaces.ErrProxyAuthorizationUnavailable, true, false, http.StatusServiceUnavailable},
		{"missing proxy", http.MethodGet, nil, false, false, http.StatusForbidden},
		{"missing override", "", nil, true, false, http.StatusBadRequest},
		{"create requires write permission", http.MethodPost, nil, true, true, http.StatusForbidden},
		{"delete requires write permission", http.MethodDelete, nil, true, true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := vmock.NewMockResourceService(ctrl)
			data := vmock.NewMockResourceDataService(ctrl)
			var checked bool
			pas := vmock.NewMockProxyAuthorizationService(ctrl)
			if tc.withProxy {
				var account *interfaces.ManagedProxyAccount
				if tc.proxyErr == nil {
					account = &interfaces.ManagedProxyAccount{
						ProxyAccountID: "proxy-1", AccountType: interfaces.ProxyAccountTypeApp,
						ManagedBy: interfaces.ProxyManagerBKN, ManagedResourceType: interfaces.ProxyManagedResourceTypeKN,
						ManagedResourceID: "kn-1", LifecycleStatus: interfaces.ProxyLifecycleActive, Enabled: true,
					}
				}
				pas.EXPECT().GetManagedProxy(gomock.Any(), "proxy-1").Return(account, tc.proxyErr)
			}
			audit := &capturedProxyAudit{}
			handler := &restHandler{rs: resources, rds: data, pas: pas, proxyAuditRecorder: audit}
			checkAccounts := func(ctx context.Context) {
				checked = true
				require.Equal(t, "caller-1", ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo).ID)
				require.Equal(t, "proxy-1", interfaces.AuthorizationAccount(ctx).ID)
			}
			if tc.check && tc.override == http.MethodGet {
				data.EXPECT().QueryByID(gomock.Any(), "resource-1", gomock.Any()).
					DoAndReturn(func(ctx context.Context, _ string, _ *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, string, error) {
						checkAccounts(ctx)
						if tc.status == http.StatusForbidden {
							return nil, "", httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
						}
						return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{}}, interfaces.ResourceCategoryDataset, nil
					})
			} else if tc.check {
				resources.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_DATA_WRITE).
					DoAndReturn(func(ctx context.Context, _, _ string) error {
						checkAccounts(ctx)
						return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
					})
			}
			engine := gin.New()
			handler.RegisterPublic(engine)
			req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/resource-1/data",
				strings.NewReader(`{"paging":{"mode":"single","limit":2}}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.withProxy {
				setProxyReadHeaders(req)
			} else {
				req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller-1")
				req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			}
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, tc.override)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			require.Equal(t, tc.check, checked)
			if tc.proxyErr != nil {
				require.Len(t, audit.events, 1)
				event := audit.events[0]
				assert.Equal(t, "deny", event.Decision)
				assert.Equal(t, "proxy-1", event.ProxyAccountID)
				assert.Equal(t, "resource-1", event.ResourceID)
				reason := "proxy_or_policy_denied"
				if tc.status == http.StatusServiceUnavailable {
					reason = "authorization_unavailable"
				}
				assert.Equal(t, reason, event.Reason)
			}
		})
	}
}

func TestUserProxyDataQueryUsesResourcePermission(t *testing.T) {
	for _, tc := range []struct {
		proxyID  string
		category string
	}{
		{interfaces.ADMIN_ACCOUNT_ID, interfaces.ResourceCategoryDataset},
		{"user-proxy", interfaces.ResourceCategoryTable},
	} {
		t.Run(tc.category, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := vmock.NewMockResourceService(ctrl)
			data := vmock.NewMockResourceDataService(ctrl)
			resource := sampleDatasetResource()
			resource.ID, resource.Category = "other-dataset", tc.category
			data.EXPECT().QueryByID(gomock.Any(), resource.ID, gomock.Any()).
				DoAndReturn(func(ctx context.Context, _ string, _ *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, string, error) {
					require.Equal(t, "caller", ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo).ID)
					require.Equal(t, tc.proxyID, interfaces.AuthorizationAccount(ctx).ID)
					return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{}}, resource.Category, nil
				})
			engine := gin.New()
			(&restHandler{rs: resources, rds: data}).RegisterPublic(engine)
			req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/proxy/resources/"+resource.ID+"/data",
				strings.NewReader(`{"paging":{"mode":"single","limit":2}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, tc.proxyID)
			req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		})
	}
}
