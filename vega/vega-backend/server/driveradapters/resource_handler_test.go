// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

func TestRestHandlerAPIResourceSaveErrorDetails(t *testing.T) {
	const createBody = `{"catalog_id":"catalog-1","name":"orders","category":"api","api_effect_type":"read","api_definition":{},"schema_definition":[{"name":"id","type":"integer","filterable":false}]}`
	const updateBody = `{"id":"res-1","name":"orders","api_definition":{},"schema_definition":[{"name":"id","type":"integer","filterable":false}],"expected_update_time":1}`
	const upstreamBody = `{"message":"upstream fixture details"}`
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			publicErr := httperrors.NewHTTPError(t.Context(), http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails(upstreamBody).
				WithMetadata(map[string]any{"stage": "response", "upstream_status": 503})
			url := "/api/vega-backend/in/v1/resources"
			body := createBody
			if method == http.MethodPost {
				rs.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil, publicErr)
			} else {
				url += "/res-1"
				body = updateBody
				rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).Return(publicErr)
			}
			_, traced := captureResourceFailureTelemetry(t)
			request := httptest.NewRequest(method, url, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusBadGateway, recorder.Code, recorder.Body.String())
			var response httperrors.BaseError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, upstreamBody, response.ErrorDetails)
			require.Len(t, *traced, 1)
			assert.Equal(t, http.StatusBadGateway, (*traced)[0].HTTPCode)
			assert.Equal(t, "response", (*traced)[0].Metadata["stage"])
			assert.NotContains(t, (*traced)[0].ErrorDetails, "upstream fixture details")
		})
	}
}

func TestRestHandlerResourceStatus(t *testing.T) {
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(&validatingViewService{})
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
	for _, category := range []string{"dataset", "api", "logical_view"} {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			for _, status := range []string{"", `,"status":"__unsupported__"`, `,"status":"active"`, `,"status":"stale"`, `,"status":null`, `,"status":42`, `,"status":true`, `,"status":{}`} {
				t.Run(category+"/"+method+"/"+status, func(t *testing.T) {
					engine, _, rs := setupResourceHandlerTest(t)
					check := func(req any) {
						encoded, err := json.Marshal(req)
						require.NoError(t, err)
						var fields map[string]any
						require.NoError(t, json.Unmarshal(encoded, &fields))
						assert.NotContains(t, fields, "status")
						assert.NotContains(t, fields, "unknown_field")
					}
					url, want := "/api/vega-backend/in/v1/resources", http.StatusCreated
					if method == http.MethodPost {
						rs.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
							assert.Equal(t, "resource", req.Name)
							assert.Equal(t, category, req.Category)
							check(req)
							return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}}, nil
						})
					} else {
						url, want = url+"/res-1", http.StatusNoContent
						rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
							assert.Equal(t, "resource", req.Name)
							check(req)
							return nil
						})
					}
					api := ""
					if category == "api" {
						api = `,"api_effect_type":"read","api_definition":{}`
					}
					body := fmt.Sprintf(`{"id":"res-1","catalog_id":"catalog-1","name":"resource","category":%q,"expected_update_time":1,"unknown_field":{"ignored":true},"schema_definition":[{"name":"id","type":"integer","filterable":false}]%s%s}`, category, api, status)
					request := httptest.NewRequest(method, url, strings.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					recorder := httptest.NewRecorder()
					engine.ServeHTTP(recorder, request)
					assert.Equal(t, want, recorder.Code, recorder.Body.String())
				})
			}
		}
	}
}

func TestRestHandlerAPIResourceInvalidBody(t *testing.T) {
	const fixtureValue = "fixture-only"
	const body = `{"category":"api","api_definition":{"variables":{"key":{"sensitive":true,"value":"` + fixtureValue + `" ?}}}}`
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			engine, _, _ := setupResourceHandlerTest(t)
			_, traced := captureResourceFailureTelemetry(t)
			url := "/api/vega-backend/in/v1/resources"
			if method == http.MethodPut {
				url += "/res-1"
			}
			request := httptest.NewRequest(method, url, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response httperrors.BaseError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, verrors.VegaBackend_InvalidParameter_RequestBody, response.ErrorCode)
			assert.NotContains(t, recorder.Body.String(), fixtureValue)
			assert.Equal(t, "invalid resource request body", response.ErrorDetails)
			require.Len(t, *traced, 1)
			assert.Equal(t, "invalid resource request body", (*traced)[0].ErrorDetails)
		})
	}
}

func TestRestHandlerAPIValidationInput(t *testing.T) {
	const apiValidation = `{"filter_condition":{"field":"id","operation":"eq","value":9007199254740993},"paging":{"offset":2,"limit":1}}`
	const body = `{"catalog_id":"catalog-1","name":"orders","category":"api","api_effect_type":"read","api_definition":{},"schema_definition":[{"name":"id","type":"integer","filterable":true}],"expected_update_time":1,"validation":[],"api_validation":` + apiValidation + `}`
	for _, operation := range []struct {
		name, method, suffix string
		status               int
	}{
		{name: "create", method: http.MethodPost, status: http.StatusCreated},
		{name: "update", method: http.MethodPut, suffix: "/res-1", status: http.StatusNoContent},
		{name: "preview", method: http.MethodPost, suffix: "/preview", status: http.StatusOK},
	} {
		t.Run(operation.name, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			check := func(validation *interfaces.APIValidation) {
				require.NotNil(t, validation)
				filter, ok := validation.FilterCondition.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, json.Number("9007199254740993"), filter["value"])
				assert.Equal(t, interfaces.PagingRequest{Offset: 2, Limit: 1}, validation.Paging)
			}
			url := "/api/vega-backend/in/v1/resources" + operation.suffix
			switch operation.name {
			case "create":
				rs.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
					check(req.APIValidation)
					return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}}, nil
				})
			case "update":
				rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
					check(req.APIValidation)
					return nil
				})
			case "preview":
				rs.EXPECT().Preview(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
					check(req.APIValidation)
					return &interfaces.ResourcePreview{}, nil
				})
			}
			payload := body
			if operation.method == http.MethodPut {
				payload = `{"id":"res-1",` + strings.TrimPrefix(body, "{")
			}
			request := httptest.NewRequest(operation.method, url, strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, operation.status, recorder.Code, recorder.Body.String())

			invalidPayload := strings.Replace(payload, apiValidation, `[]`, 1)
			request = httptest.NewRequest(operation.method, url, strings.NewReader(invalidPayload))
			request.Header.Set("Content-Type", "application/json")
			recorder = httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			var response httperrors.BaseError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, verrors.VegaBackend_InvalidParameter_RequestBody, response.ErrorCode)
		})
	}
}

func matchResourceUpdateID(id string) gomock.Matcher {
	return gomock.Cond(func(req *interfaces.UpdateResourceRequest) bool {
		return req != nil && req.ID == id
	})
}

func setupResourceHandlerTest(t *testing.T) (*gin.Engine, *vmock.MockCatalogService, *vmock.MockResourceService) {
	t.Helper()

	engine := gin.New()
	engine.Use(gin.Recovery())

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	cs := vmock.NewMockCatalogService(mockCtrl)
	rs := vmock.NewMockResourceService(mockCtrl)
	handler := MockNewRestHandler(&common.AppSetting{}, nil, cs, rs, nil, nil, nil, nil, nil, nil)
	handler.RegisterPublic(engine)
	return engine, cs, rs
}

func Test_ResourceRestHandler_ListResources(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	setup := func(t *testing.T) (*gin.Engine, *vmock.MockResourceService) {
		t.Helper()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		rs := vmock.NewMockResourceService(mockCtrl)
		handler := MockNewRestHandler(&common.AppSetting{}, nil, nil, rs, nil, nil, nil, nil, nil, nil)
		handler.RegisterPublic(engine)
		return engine, rs
	}

	const url = "/api/vega-backend/in/v1/resources"

	t.Run("invalid category", func(t *testing.T) {
		engine, _ := setup(t)
		req := httptest.NewRequest(http.MethodGet, url+"?category=unknown", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.InvalidParameter")
		assert.Contains(t, w.Body.String(), "invalid category: unknown")
	})

	t.Run("invalid status", func(t *testing.T) {
		engine, _ := setup(t)
		req := httptest.NewRequest(http.MethodGet, url+"?status=unknown", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.InvalidParameter")
		assert.Contains(t, w.Body.String(), "invalid status: unknown")
	})

	t.Run("invalid enabled", func(t *testing.T) {
		engine, _ := setup(t)
		req := httptest.NewRequest(http.MethodGet, url+"?enabled=abc", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.InvalidParameter")
		assert.Contains(t, w.Body.String(), "invalid enabled: abc")
	})

	t.Run("invalid last discover status", func(t *testing.T) {
		engine, _ := setup(t)
		req := httptest.NewRequest(http.MethodGet, url+"?last_discover_status=unknown", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.InvalidParameter")
		assert.Contains(t, w.Body.String(), "invalid last_discover_status: unknown")
	})

	t.Run("success list resources with schema", func(t *testing.T) {
		engine, rs := setup(t)
		rs.EXPECT().List(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.ResourcesQueryParams) ([]*interfaces.Resource, int64, error) {
				assert.Equal(t, "orders", params.Name)
				assert.Equal(t, interfaces.ResourceCategoryDataset, params.Category)
				assert.Equal(t, interfaces.ResourceStatusActive, params.Status)
				assert.Equal(t, "external_data", params.Schema)
				require.NotNil(t, params.Enabled)
				assert.True(t, *params.Enabled)
				assert.Equal(t, interfaces.DiscoverStatusUpdated, params.LastDiscoverStatus)
				assert.Equal(t, "update_time", params.Sort)
				assert.Equal(t, "DESC", params.Direction)
				return []*interfaces.Resource{}, int64(0), nil
			})

		req := httptest.NewRequest(http.MethodGet, url+"?name=orders&category=dataset&status=active&enabled=true&last_discover_status=updated&schema=external_data", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
	})

	t.Run("keeps API sort field for data access mapping", func(t *testing.T) {
		engine, rs := setup(t)
		rs.EXPECT().List(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params interfaces.ResourcesQueryParams) ([]*interfaces.Resource, int64, error) {
				assert.Equal(t, "name", params.Sort)
				assert.Equal(t, "ASC", params.Direction)
				return []*interfaces.Resource{}, int64(0), nil
			})

		req := httptest.NewRequest(http.MethodGet, url+"?sort=name&direction=asc", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
	})
}

func Test_ResourceRestHandler_SetResourceEnabled(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	setup := func(t *testing.T) (*gin.Engine, *vmock.MockResourceService) {
		t.Helper()

		engine := gin.New()
		engine.Use(gin.Recovery())
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		rs := vmock.NewMockResourceService(mockCtrl)
		handler := MockNewRestHandler(&common.AppSetting{}, nil, nil, rs, nil, nil, nil, nil, nil, nil)
		handler.RegisterPublic(engine)
		return engine, rs
	}

	t.Run("enables disabled resource without changing discovery state", func(t *testing.T) {
		engine, rs := setup(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "res-1",
				Name: "orders",
			},
			Enabled:            false,
			Status:             interfaces.ResourceStatusStale,
			LastDiscoverStatus: interfaces.DiscoverStatusMissing,
		}
		rs.EXPECT().SetEnabled(gomock.Any(), "res-1", true).
			DoAndReturn(func(_ context.Context, id string, enabled bool) (*interfaces.Resource, error) {
				assert.Equal(t, "res-1", id)
				assert.True(t, enabled)
				return resource, nil
			})

		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/resources/res-1/enable", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
		assert.False(t, resource.Enabled)
		assert.Equal(t, interfaces.ResourceStatusStale, resource.Status)
		assert.Equal(t, interfaces.DiscoverStatusMissing, resource.LastDiscoverStatus)
	})

	t.Run("disable is idempotent", func(t *testing.T) {
		engine, rs := setup(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "orders"}, Enabled: false,
		}
		rs.EXPECT().SetEnabled(gomock.Any(), "res-1", false).Return(resource, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/resources/res-1/disable", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})
}

func Test_ResourceRestHandler_CreateResource(t *testing.T) {
	t.Run("creates a read-only POST API resource", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
			assert.Equal(t, interfaces.ResourceCategoryAPI, req.Category)
			assert.Equal(t, interfaces.APIEffectRead, req.APIEffectType)
			require.NotNil(t, req.APIDefinition)
			assert.Equal(t, "POST", req.APIDefinition.Request.Method)
			assert.Equal(t, "application/json", req.APIDefinition.Response.ContentType)
			assert.Equal(t, false, req.APIDefinition.Response.Statuses["default"].Schema)
			require.NotNil(t, req.APIDefinition.Response.Statuses["200"].ResultRows)
			assert.Equal(t, json.Number("9007199254740993"), req.APIDefinition.Request.Parameters[0]["value"])
			value, exists := req.APIDefinition.SuccessRule.BodyFilterCondition["value"]
			assert.True(t, exists)
			assert.Nil(t, value)
			return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api-resource"}}, nil
		})
		body := `{"catalog_id":"catalog-1","name":"orders","category":"api","api_effect_type":"read","schema_definition":[{"name":"id","original_name":"id","type":"integer"}],"api_definition":{"request":{"method":"POST","path":"orders","parameters":[{"name":"id","value":9007199254740993}]},"response":{"content_type":"application/json","statuses":{"200":{"description":"orders","schema":{"type":"array","items":{"type":"object"}},"result_rows":""},"default":{"description":"rejected","schema":false}}},"success_rule":{"http_status":[200],"body_filter_condition":{"field":"data","operation":"eq","value":null}}}}`
		request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/resources", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		assert.Equal(t, http.StatusCreated, response.Code)
	})

	restoreGinMode := setGinMode()
	defer restoreGinMode()

	const url = "/api/vega-backend/in/v1/resources"
	const datasetFields = `"catalog_id":"catalog-1","name":"dataset","category":"dataset","schema_definition":[{"name":"title","type":"string"}]`
	body := `{"id":"res-1",` + datasetFields + `}`

	t.Run("preserves precise numbers in dynamic definitions", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
				assert.Equal(t, json.Number("9007199254740993"), req.SchemaDefinition[0].Attributes["value"])
				return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: req.Name}}, nil
			})
		preciseBody := `{"id":"res-1","catalog_id":"catalog-1","name":"dataset","category":"dataset","schema_definition":[{"name":"title","type":"string","attributes":{"value":9007199254740993}}]}`
		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(preciseBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusCreated, w.Code)
	})

	t.Run("rejects manual physical table creation", func(t *testing.T) {
		engine, _, _ := setupResourceHandlerTest(t)
		body := `{"catalog_id":"catalog-1","name":"orders","category":"table","schema":"app","source_identifier":"app.orders"}`
		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.CategoryNotCreatable")
	})

	for _, tc := range []struct {
		name   string
		idJSON string
		wantID string
	}{
		{name: "supplied id", idJSON: `"id":"res-1",`, wantID: "res-1"},
		{name: "omitted id"},
		{name: "empty id", idJSON: `"id":"",`},
	} {
		t.Run("creates dataset with "+tc.name, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			rs.EXPECT().Create(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
					assert.Equal(t, tc.wantID, req.ID)
					assert.Equal(t, "dataset", req.Name)
					return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: req.Name}}, nil
				})

			body := `{` + tc.idJSON + datasetFields + `}`
			req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			engine.ServeHTTP(w, req)

			require.Equal(t, http.StatusCreated, w.Result().StatusCode)
			assert.JSONEq(t, `{"id":"res-1"}`, w.Body.String())
		})
	}

	t.Run("rejects missing catalog", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil,
			httperrors.NewHTTPError(context.Background(), http.StatusNotFound, verrors.VegaBackend_Resource_CatalogNotFound))

		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNotFound, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.Resource.CatalogNotFound")
	})

	t.Run("allows duplicate name", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Create(gomock.Any(), gomock.Any()).
			Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "dataset"}}, nil)

		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusCreated, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), `"id":"res-1"`)
	})
}

func TestRestHandlerGetResourceSchemaByIn(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	for _, test := range []struct {
		name    string
		prefix  string
		proxyID string
		subject string
	}{
		{"caller defaults to view_detail", "", "", "caller"},
		{"proxy defaults to view_detail", "/proxy", "schema-proxy", "schema-proxy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			rs.EXPECT().InternalGetByID(gomock.Any(), nil, "resource-1").Return(&interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "resource-1", Name: "orders"}, Category: "table",
			}, nil)
			rs.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL).
				DoAndReturn(func(ctx context.Context, _, _ string) error {
					caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
					assert.Equal(t, "caller", caller.ID)
					assert.Equal(t, test.subject, interfaces.AuthorizationAccount(ctx).ID)
					return nil
				})

			req := httptest.NewRequest(http.MethodGet,
				"/api/vega-backend/in/v1"+test.prefix+"/resources/resource-1/schema", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "caller")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			if test.proxyID != "" {
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, test.proxyID)
				req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.JSONEq(t, `{"id":"resource-1","name":"orders","category":"table","schema_definition":[]}`, w.Body.String())
		})
	}

	t.Run("checks explicit operation as the proxy", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		resources := vmock.NewMockResourceService(ctrl)
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, "resource-1").Return(&interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Category:         "table",
			SchemaDefinition: []*interfaces.Property{{Name: "order_id", Type: "integer"}},
		}, nil)
		resources.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).
			DoAndReturn(func(ctx context.Context, _ string, _ string) error {
				account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
				assert.Equal(t, interfaces.AccountInfo{ID: "publisher", Type: interfaces.ACCESSOR_TYPE_USER}, account)
				assert.Equal(t, interfaces.AccountInfo{ID: "historical-grantor", Type: interfaces.ACCESSOR_TYPE_USER}, interfaces.AuthorizationAccount(ctx))
				return nil
			})

		engine := gin.New()
		handler := &restHandler{rs: resources}
		handler.RegisterPublic(engine)
		req := httptest.NewRequest(http.MethodGet,
			"/api/vega-backend/in/v1/proxy/resources/resource-1/schema?operation=query_data", nil)
		req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, "historical-grantor")
		req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
		req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "publisher")
		req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, interfaces.ACCESSOR_TYPE_USER)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"schema_definition"`)
		assert.Contains(t, w.Body.String(), `"order_id"`)
		assert.Contains(t, w.Body.String(), `"category":"table"`)
	})

	for _, operation := range []string{"modify", ""} {
		t.Run("rejects invalid operation "+fmt.Sprintf("%q", operation), func(t *testing.T) {
			engine, _, _ := setupResourceHandlerTest(t)
			req := httptest.NewRequest(http.MethodGet,
				"/api/vega-backend/in/v1/resources/resource-1/schema?operation="+operation, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code)
		})
	}

	t.Run("returns not found for a missing resource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		resources := vmock.NewMockResourceService(ctrl)
		resources.EXPECT().InternalGetByID(gomock.Any(), nil, "missing").Return(nil, nil)

		engine := gin.New()
		engine.GET("/api/vega-backend/in/v1/resources/:id/schema", (&restHandler{rs: resources}).GetResourceSchemaByIn)
		req := httptest.NewRequest(http.MethodGet,
			"/api/vega-backend/in/v1/resources/missing/schema?operation=view_detail", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNotFound, w.Code)
	})
}

func Test_ResourceRestHandler_GetResources(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	const url = "/api/vega-backend/in/v1/resources/res-1,res-2"

	t.Run("gets resources by ids", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-1", "res-2"}, true).
			Return([]*interfaces.Resource{
				{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "one"}},
				{EntityMetadata: interfaces.EntityMetadata{ID: "res-2", Name: "two"}},
			}, nil)

		req := httptest.NewRequest(http.MethodGet, url, nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), `"id":"res-1"`)
		assert.Contains(t, w.Body.String(), `"id":"res-2"`)
	})

	t.Run("preserves empty values of public API variables", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-1"}, true).Return([]*interfaces.Resource{{
			EntityMetadata: interfaces.EntityMetadata{ID: "res-1"},
			Category:       interfaces.ResourceCategoryAPI,
			APIDefinition: &interfaces.APIDefinition{Variables: map[string]interfaces.CatalogVariable{
				"emptyText":   {Value: ""},
				"emptyArray":  {Value: []any{}},
				"emptyObject": {Value: map[string]any{}},
				"redacted":    {Sensitive: true},
			}},
		}}, nil)

		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/res-1", nil)
		engine.ServeHTTP(recorder, req)

		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var response struct {
			Entries []struct {
				APIDefinition struct {
					Variables map[string]map[string]any `json:"variables"`
				} `json:"api_definition"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		require.Len(t, response.Entries, 1)
		assert.Equal(t, map[string]map[string]any{
			"emptyText":   {"value": "", "sensitive": false},
			"emptyArray":  {"value": []any{}, "sensitive": false},
			"emptyObject": {"value": map[string]any{}, "sensitive": false},
			"redacted":    {"sensitive": true},
		}, response.Entries[0].APIDefinition.Variables)
	})

	t.Run("adds dataset row count only to resource detail responses", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rowCount := int64(7)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   "dataset-1",
				Name: "dataset",
			},
			Category:       interfaces.ResourceCategoryDataset,
			LocalIndexName: "dataset-index-1",
			RowCount:       &rowCount,
		}
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"dataset-1"}, true).Return([]*interfaces.Resource{resource}, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/dataset-1", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), `"row_count":7`)
	})
	t.Run("normalizes empty, whitespace, and duplicate ids", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-1", "res-2"}, true).
			Return([]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "one"}}, {EntityMetadata: interfaces.EntityMetadata{ID: "res-2", Name: "two"}}}, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/%20res-1%20,,res-2,res-1", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), `"id":"res-1"`)
		assert.Contains(t, w.Body.String(), `"id":"res-2"`)
	})

	t.Run("rejects ids that normalize to empty", func(t *testing.T) {
		engine, _, _ := setupResourceHandlerTest(t)

		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/,,", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
	})

	t.Run("multi-id with a missing id 404s by default", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-1", "res-2"}, true).
			Return([]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "one"}}}, nil)

		req := httptest.NewRequest(http.MethodGet, url, nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		// Default is strict all-or-nothing, same as the batch DELETE convention.
		require.Equal(t, http.StatusNotFound, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "id res-2 not found")
	})

	t.Run("ignore_missing skips missing ids in a multi-id batch", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-1", "res-2"}, true).
			Return([]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "one"}}}, nil)

		req := httptest.NewRequest(http.MethodGet, url+"?ignore_missing=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), `"id":"res-1"`)
		assert.NotContains(t, w.Body.String(), `"id":"res-2"`)
		assert.NotContains(t, w.Body.String(), "not found")
	})

	t.Run("single missing id still returns 404", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-x"}, true).
			Return([]*interfaces.Resource{}, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/res-x", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNotFound, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "id res-x not found")
	})

	t.Run("ignore_missing tolerates a missing single id", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().GetByIDs(gomock.Any(), []string{"res-x"}, true).
			Return([]*interfaces.Resource{}, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/vega-backend/in/v1/resources/res-x?ignore_missing=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Result().StatusCode)
		assert.NotContains(t, w.Body.String(), "not found")
	})
}

func Test_ResourceRestHandler_UpdateResource(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	const url = "/api/vega-backend/in/v1/resources/res-1"
	body := `{"id":"res-1","catalog_id":"catalog-1","name":"dataset-new","category":"dataset","schema_definition":[{"name":"title","type":"string"}],"expected_update_time":1}`

	t.Run("preserves precise numbers in updated dynamic definitions", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(
			func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
				assert.Equal(t, json.Number("9007199254740993"), req.SchemaDefinition[0].Attributes["value"])
				return nil
			})
		preciseBody := `{"id":"res-1","catalog_id":"catalog-1","name":"dataset-new","category":"dataset","schema_definition":[{"name":"title","type":"string","attributes":{"value":9007199254740993}}],"expected_update_time":1}`
		req := httptest.NewRequest(http.MethodPut, url, strings.NewReader(preciseBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code)
	})

	for _, tc := range []struct {
		name, bodyID, code string
		status             int
	}{
		{name: "missing body id", code: verrors.VegaBackend_InvalidParameter_ID, status: http.StatusBadRequest},
		{name: "empty body id", bodyID: `"id":"",`, code: verrors.VegaBackend_InvalidParameter_ID, status: http.StatusBadRequest},
		{name: "null body id", bodyID: `"id":null,`, code: verrors.VegaBackend_InvalidParameter_ID, status: http.StatusBadRequest},
		{name: "non-string body id", bodyID: `"id":1,`, code: verrors.VegaBackend_InvalidParameter_RequestBody, status: http.StatusBadRequest},
		{name: "mismatched body id", bodyID: `"id":"res-2",`, code: verrors.VegaBackend_InvalidParameter_ID, status: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			rs.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)
			body := "{" + tc.bodyID + `"name":"dataset-new","expected_update_time":1}`
			req := httptest.NewRequest(http.MethodPut, url, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)

			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			var response httperrors.BaseError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, tc.code, response.ErrorCode)
		})
	}

	t.Run("updates resource", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).
			DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
				assert.Equal(t, "res-1", req.ID)
				assert.Equal(t, "dataset-new", req.Name)
				return nil
			})

		req := httptest.NewRequest(http.MethodPut, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("rejects missing expected update time", func(t *testing.T) {
		engine, _, _ := setupResourceHandlerTest(t)

		req := httptest.NewRequest(http.MethodPut, url, strings.NewReader(`{"id":"res-1","catalog_id":"catalog-1","name":"dataset-new","category":"dataset","schema_definition":[{"name":"title","type":"string"}]}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "expected_update_time is required")
	})

	t.Run("allows duplicate renamed resource", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).Return(nil)

		req := httptest.NewRequest(http.MethodPut, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})
}

func Test_ResourceRestHandler_DeleteResources(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	t.Run("normalizes duplicate ids before deleting resources", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().DeleteByIDs(gomock.Any(), []string{"res-1", "res-2"}, false, false).Return(nil)

		req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/resources/res-1,res-2,res-1", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("ignores missing resources when requested", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().DeleteByIDs(gomock.Any(), []string{"res-1", "missing"}, true, false).Return(nil)

		req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/resources/res-1,missing?ignore_missing=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("requires missing state for a single resource", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().DeleteByIDs(gomock.Any(), []string{"res-1"}, false, true).Return(nil)

		req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/resources/res-1?only_if_stale=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("applies stale-state guard to a batch", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().DeleteByIDs(gomock.Any(), []string{"res-1", "res-2"}, false, true).Return(nil)
		req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/resources/res-1,res-2,res-1?only_if_stale=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("rejects incompatible missing-state options", func(t *testing.T) {
		engine, _, _ := setupResourceHandlerTest(t)
		req := httptest.NewRequest(http.MethodDelete, "/api/vega-backend/in/v1/resources/res-1?only_if_stale=true&ignore_missing=true", nil)
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Result().StatusCode)
	})
}

func TestReadResourceDiscoverStrategy(t *testing.T) {
	for _, tt := range []struct {
		body, want string
		fail       bool
	}{
		{"", "full_sync", false}, {`{}`, "full_sync", false}, {`{"strategy":"count_only"}`, "count_only", false},
		{`{"strategy":"create_only"}`, "", true}, {`{"strategy":"invalid"}`, "", true}, {`{`, "", true},
	} {
		t.Run(tt.body, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/resources/id/discover", strings.NewReader(tt.body))
			got, err := readResourceDiscoverStrategy(c)
			if tt.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func TestRestHandlerDiscoverResource(t *testing.T) {
	for _, tt := range []struct {
		category string
		status   int
	}{
		{interfaces.ResourceCategoryDataset, http.StatusBadRequest},
		{interfaces.ResourceCategoryTable, http.StatusOK},
	} {
		t.Run(tt.category, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			dts := vmock.NewMockDiscoverTaskService(ctrl)
			handler := &restHandler{rs: rs, dts: dts}
			engine := gin.New()
			engine.POST("/resources/:id/discover", handler.DiscoverResourceByIn)
			rs.EXPECT().InternalGetByID(gomock.Any(), nil, "res").Return(&interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "res"}, CatalogID: "cat", Category: tt.category,
			}, nil)
			dts.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, req *interfaces.CreateDiscoverTaskRequest) (string, error) {
				assert.Equal(t, "res", req.ResourceID)
				assert.Equal(t, "cat", req.CatalogID)
				assert.Equal(t, interfaces.DiscoverStrategyCountOnly, req.Strategy)
				if tt.status == http.StatusBadRequest {
					return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
						WithErrorDetails("resource category dataset does not support count_only")
				}
				return "task", nil
			})
			req := httptest.NewRequest(http.MethodPost, "/resources/res/discover", strings.NewReader(`{"strategy":"count_only"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			assert.Equal(t, tt.status, w.Code)
			if tt.status == http.StatusBadRequest {
				assert.Contains(t, w.Body.String(), "does not support count_only")
				assert.NotContains(t, w.Body.String(), `"id"`)
			} else {
				assert.JSONEq(t, `{"id":"task"}`, w.Body.String())
			}
		})
	}
}

func TestResourceRequestHTTPContract(t *testing.T) {
	restore := setGinMode()
	defer restore()
	urlForMethod := func(method string) string {
		const url = "/api/vega-backend/in/v1/resources"
		if method == http.MethodPut {
			return url + "/res-1"
		}
		return url
	}
	bodyForField := func(t *testing.T, edits ...string) string {
		t.Helper()
		body := map[string]json.RawMessage{
			"id":                   json.RawMessage(`"res-1"`),
			"catalog_id":           json.RawMessage(`"catalog-1"`),
			"name":                 json.RawMessage(`"resource"`),
			"category":             json.RawMessage(`"api"`),
			"api_effect_type":      json.RawMessage(`"read"`),
			"api_definition":       json.RawMessage(`{}`),
			"schema_definition":    json.RawMessage(`[{"name":"id","type":"integer","filterable":false}]`),
			"expected_update_time": json.RawMessage(`1`),
		}
		for _, field := range edits {
			key, value, _ := strings.Cut(field, ":")
			body[strings.Trim(key, `"`)] = json.RawMessage(value)
		}
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		return string(encoded)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method+"/duplicate key is rejected", func(t *testing.T) {
			engine, _, _ := setupResourceHandlerTest(t)
			body := strings.TrimSuffix(bodyForField(t, `"name":"resource"`), "}") + `,"name":"other"}`
			request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		})
		invalid := []string{
			`"name":false`, `"schema_definition":{}`, `"api_definition":[]`, `"api_validation":[]`,
			`"api_definition":{"request":{"method":false,"path":"read"}}`,
			`"api_definition":{"response":{"statuses":{"200":{"result_rows":false}}}}`,
		}
		if method == http.MethodPost {
			invalid = append(invalid, `"catalog_id":null`, `"category":null`, `"api_effect_type":123`,
				`"catalog_id":" "`, `"catalog_id":123`, `"category":"unknown"`,
				`"logical_type":false`)
		}
		for _, fields := range invalid {
			t.Run(method+"/invalid/"+fields, func(t *testing.T) {
				engine, _, rs := setupResourceHandlerTest(t)
				rs.EXPECT().Create(gomock.Any(), gomock.Any()).Times(0)
				rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).Times(0)
				request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(bodyForField(t, fields)))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			})
		}
		wrongFieldTypes := [][]string{
			{`"index_config":[]`},
			{`"category":"logical_view"`, `"logical_type":"composite"`, `"api_definition":[]`},
		}
		if method == http.MethodPost {
			wrongFieldTypes = append(wrongFieldTypes, []string{`"schema":false`}, []string{`"source_metadata":[]`}, []string{`"source_identifier":123`})
		} else {
			wrongFieldTypes = append(wrongFieldTypes, []string{`"expected_update_time":{}`})
		}
		for _, fields := range wrongFieldTypes {
			t.Run(method+"/wrong field type/"+strings.Join(fields, ","), func(t *testing.T) {
				engine, _, _ := setupResourceHandlerTest(t)
				request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(bodyForField(t, fields...)))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
				var response httperrors.BaseError
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Equal(t, verrors.VegaBackend_InvalidParameter_RequestBody, response.ErrorCode)
			})
		}
		if method == http.MethodPost {
			t.Run(method+"/active logical type is validated", func(t *testing.T) {
				engine, _, _ := setupResourceHandlerTest(t)
				body := bodyForField(t, `"category":"logical_view"`, `"logical_type":false`)
				request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			})
		}
		t.Run(method+"/returns logical view definition validation error", func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			failure := httperrors.NewHTTPError(t.Context(), http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter)
			if method == http.MethodPost {
				viewService := vmock.NewMockLogicalViewService(gomock.NewController(t))
				previous := resourcelogic.GetLogicalViewService()
				resourcelogic.SetLogicalViewService(viewService)
				t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
				viewService.EXPECT().ValidateRequest(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) error {
						assert.Equal(t, []any{}, req.LogicalViewDefinition)
						return failure
					})
			} else {
				rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).
					DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
						assert.Equal(t, []any{}, req.LogicalViewDefinition)
						return failure
					})
			}
			body := bodyForField(t, `"category":"logical_view"`, `"logical_type":"derived"`, `"logical_view_definition":[]`)
			request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			var response httperrors.BaseError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, failure.ErrorCode, response.ErrorCode)
		})
		t.Run(method+"/binds logical view draft", func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			check := func(definition any, schema []*interfaces.Property) {
				assert.Equal(t, map[string]any{"type": "union_all"}, definition)
				require.Len(t, schema, 1)
				assert.Equal(t, "id", schema[0].Name)
				assert.Equal(t, interfaces.DataType_Integer, schema[0].Type)
			}
			status := http.StatusCreated
			if method == http.MethodPost {
				viewService := vmock.NewMockLogicalViewService(gomock.NewController(t))
				previous := resourcelogic.GetLogicalViewService()
				resourcelogic.SetLogicalViewService(viewService)
				t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
				viewService.EXPECT().ValidateRequest(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) error {
						assert.Equal(t, "composite", req.LogicalType)
						check(req.LogicalViewDefinition, req.SchemaDefinition)
						return nil
					})
				rs.EXPECT().Create(gomock.Any(), gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}}, nil)
			} else {
				status = http.StatusNoContent
				rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).
					DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
						check(req.LogicalViewDefinition, req.SchemaDefinition)
						return nil
					})
			}
			body := bodyForField(t, `"category":"logical_view"`, `"logical_type":"composite"`,
				`"logical_view_definition":{"type":"union_all"}`, `"api_effect_type":"write"`, `"api_definition":{}`, `"api_validation":{}`)
			request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, status, recorder.Code, recorder.Body.String())
		})
		accepted := []string{
			`"unknown":null`, `"logic_type":"ignored"`, `"logic_definition":{"ignored":true}`, `"condition_constraints":{}`,
			`"logical_type":"derived"`, `"logical_view_definition":[]`,
			`"index_config":{}`, `"schema":"client-schema"`, `"source_metadata":{}`, `"source_identifier":"client-source"`,
			`"api_definition":{"input_schema":{}}`,
			`"schema_definition":[{"name":"id","type":"integer","filterable":false,"condition_constraints":{"operations":["eq"]}}]`,
			`"schema_definition":[{"name":"id","type":"integer","filterable":false,"foreign_property":0}]`,
		}
		if method == http.MethodPost {
			accepted = append(accepted, `"expected_update_time":-1`, `"expected_update_time":{}`)
		} else {
			accepted = append(accepted, `"schema":false`, `"source_metadata":[]`, `"source_identifier":123`,
				`"catalog_id":123`, `"category":"table"`, `"category":{}`, `"logical_type":false`, `"api_effect_type":123`,
				`"enabled":[]`, `"built_in":"invalid"`)
		}
		for _, fields := range accepted {
			t.Run(method+"/extra field is accepted/"+fields, func(t *testing.T) {
				engine, _, rs := setupResourceHandlerTest(t)
				check := func(name string, definition *interfaces.APIDefinition, schema []*interfaces.Property) {
					assert.Equal(t, "resource", name)
					assert.Equal(t, &interfaces.APIDefinition{}, definition)
					require.Len(t, schema, 1)
					assert.Equal(t, "id", schema[0].Name)
					assert.Equal(t, interfaces.DataType_Integer, schema[0].Type)
				}
				status := http.StatusCreated
				if method == http.MethodPost {
					rs.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
						check(req.Name, req.APIDefinition, req.SchemaDefinition)
						assert.Equal(t, "catalog-1", req.CatalogID)
						assert.Equal(t, interfaces.ResourceCategoryAPI, req.Category)
						assert.Equal(t, interfaces.APIEffectRead, req.APIEffectType)
						return &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}}, nil
					})
				} else {
					status = http.StatusNoContent
					rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
						check(req.Name, req.APIDefinition, req.SchemaDefinition)
						assert.Equal(t, int64(1), req.ExpectedUpdateTime)
						return nil
					})
				}
				request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(bodyForField(t, fields)))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, status, recorder.Code, recorder.Body.String())
			})
		}
	}
	t.Run("update validates the active expected version", func(t *testing.T) {
		engine, _, _ := setupResourceHandlerTest(t)
		for _, body := range []string{
			bodyForField(t, `"expected_update_time":{}`),
			bodyForField(t, `"expected_update_time":0`),
		} {
			request := httptest.NewRequest(http.MethodPut, urlForMethod(http.MethodPut), strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		}
	})
	t.Run("update accepts the target id and editable fields", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(func(_ context.Context, req *interfaces.UpdateResourceRequest) error {
			assert.Equal(t, "renamed", req.Name)
			assert.Equal(t, int64(2), req.ExpectedUpdateTime)
			require.Len(t, req.SchemaDefinition, 1)
			assert.Equal(t, "renamed_field", req.SchemaDefinition[0].Name)
			assert.Equal(t, "source_field", req.SchemaDefinition[0].OriginalName)
			return nil
		})
		body := `{"id":"res-1","name":"renamed","expected_update_time":2,"source_metadata":false,"schema_definition":[{"name":"renamed_field","original_name":"source_field","type":"integer","filterable":false}]}`
		request := httptest.NewRequest(http.MethodPut, urlForMethod(http.MethodPut), strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	})
	t.Run("API update passes null definition and mapping as absent", func(t *testing.T) {
		engine, _, rs := setupResourceHandlerTest(t)
		rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).DoAndReturn(func(_ context.Context, request *interfaces.UpdateResourceRequest) error {
			assert.Equal(t, "renamed", request.Name)
			assert.Nil(t, request.APIDefinition)
			assert.Nil(t, request.SchemaDefinition)
			return nil
		})
		body := `{"id":"res-1","catalog_id":"catalog-1","name":"renamed","category":"api","api_definition":null,"schema_definition":null,"api_effect_type":null,"logical_type":null,"logical_view_definition":null,"expected_update_time":1}`
		request := httptest.NewRequest(http.MethodPut, "/api/vega-backend/in/v1/resources/res-1", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	})
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, test := range []struct {
			name, fields string
		}{
			{"foreign null and empty values", `"api_definition":null,"api_effect_type":"","logical_view_definition":null,"logical_type":""`},
			{"foreign API fields", `"api_effect_type":"write","api_definition":{}`},
			{"foreign logical fields", `"logical_type":"unused","logical_view_definition":{"sql":"SELECT 1"}`},
		} {
			t.Run(method+"/dataset/"+test.name, func(t *testing.T) {
				engine, _, rs := setupResourceHandlerTest(t)
				status := http.StatusCreated
				if method == http.MethodPost {
					rs.EXPECT().Create(gomock.Any(), gomock.Any()).Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}}, nil)
				} else {
					status = http.StatusNoContent
					rs.EXPECT().Update(gomock.Any(), matchResourceUpdateID("res-1")).Return(nil)
				}
				body := `{"id":"res-1","catalog_id":"catalog-1","name":"dataset","category":"dataset","schema_definition":[{"name":"id","type":"integer","filterable":false}],"expected_update_time":1,` + test.fields + `}`
				request := httptest.NewRequest(method, urlForMethod(method), strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, status, recorder.Code, recorder.Body.String())
			})
		}
	}
	for _, fields := range []string{
		`"api_effect_type":null,"api_definition":null,"schema_definition":null`,
		`"api_effect_type":"read","api_definition":null,"schema_definition":[{"name":"id","type":"integer"}]`,
		`"api_effect_type":"read","api_definition":{},"schema_definition":null`,
		`"api_effect_type":null,"api_definition":{},"schema_definition":[{"name":"id","type":"integer"}]`,
	} {
		t.Run("API creation requires meaningful values/"+fields, func(t *testing.T) {
			engine, _, rs := setupResourceHandlerTest(t)
			rs.EXPECT().Create(gomock.Any(), gomock.Any()).Times(0)
			request := httptest.NewRequest(http.MethodPost, "/api/vega-backend/in/v1/resources", strings.NewReader(`{"catalog_id":"catalog-1","name":"resource","category":"api",`+fields+`}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		})
	}
}

func TestRestHandlerPreviewResource(t *testing.T) {
	engine, _, rs := setupResourceHandlerTest(t)
	const path = "/api/vega-backend/in/v1/resources/preview"
	const draft = `{"id":"view","catalog_id":"sales","category":"logical_view","logical_type":"query","name":"regions","tags":["orders"],"description":"draft","enabled":true,"logical_view_definition":{"query_format":"sql","query":"SELECT 1 AS v FROM {{orders}}"}}`
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "author")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}
	t.Run("invalid body", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, post("{").Code)
	})
	t.Run("forwards the complete draft and returns metadata for an empty page", func(t *testing.T) {
		rs.EXPECT().Preview(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, req *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
				assert.Equal(t, "author", ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo).ID)
				assert.Equal(t, "view", req.ID)
				assert.Equal(t, "sales", req.CatalogID)
				assert.Equal(t, interfaces.ResourceCategoryLogicalView, req.Category)
				assert.Equal(t, "query", req.LogicalType)
				assert.Equal(t, "regions", req.Name)
				assert.Equal(t, []string{"orders"}, req.Tags)
				assert.Equal(t, "draft", req.Description)
				assert.True(t, req.Enabled)
				assert.Equal(t, map[string]any{
					"query_format": "sql", "query": "SELECT 1 AS v FROM {{orders}}",
				}, req.LogicalViewDefinition)
				return &interfaces.ResourcePreview{SchemaDefinition: []*interfaces.Property{{Name: "v", Type: "integer"}}, Entries: []map[string]any{}}, nil
			})
		res := post(draft)
		require.Equal(t, http.StatusOK, res.Code)
		assert.Contains(t, res.Body.String(), `"schema_definition"`)
		assert.Contains(t, res.Body.String(), `"entries":[]`)
	})
	t.Run("reports unavailable preview implementation", func(t *testing.T) {
		rs.EXPECT().Preview(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(t.Context(), http.StatusNotImplemented, httperrors.PublicError_NotImplemented))
		assert.Equal(t, http.StatusNotImplemented, post(draft).Code)
	})
	t.Run("forwards derived mappings and exact fixed filter values", func(t *testing.T) {
		const derived = `{
			"catalog_id":"sales",
			"category":"logical_view",
			"logical_type":"derived",
			"logical_view_definition":{
				"source_resource_id":"orders",
				"filter_condition":{"field":"order_no","operation":"gt","value":9007199254740993}
			},
			"schema_definition":[
				{"name":"order_id","original_name":"order_no","type":"integer","display_name":"Order ID"},
				{"name":"amount","original_name":"total","type":"decimal","display_name":"Amount","filterable":false}
			]
		}`
		rs.EXPECT().Preview(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
				assert.Equal(t, interfaces.ResourceCategoryLogicalView, req.Category)
				assert.Equal(t, "derived", req.LogicalType)
				assert.Equal(t, map[string]any{
					"source_resource_id": "orders",
					"filter_condition": map[string]any{
						"field": "order_no", "operation": "gt", "value": json.Number("9007199254740993"),
					},
				}, req.LogicalViewDefinition)
				assert.Equal(t, []*interfaces.Property{
					{Name: "order_id", OriginalName: "order_no", Type: "integer", DisplayName: "Order ID"},
					{Name: "amount", OriginalName: "total", Type: "decimal", DisplayName: "Amount", Filterable: new(false)},
				}, req.SchemaDefinition)
				return &interfaces.ResourcePreview{
					SchemaDefinition: req.SchemaDefinition,
					Entries:          []map[string]any{{"order_id": int64(9007199254740994), "amount": nil}},
				}, nil
			})
		res := post(derived)
		require.Equal(t, http.StatusOK, res.Code)
		assert.Contains(t, res.Body.String(), `"order_id":9007199254740994`)
	})
}
