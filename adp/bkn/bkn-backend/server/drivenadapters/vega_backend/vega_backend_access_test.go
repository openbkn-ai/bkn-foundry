// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	rmock "github.com/openbkn-ai/bkn-foundry/comm-go/rest/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func TestResourceDataQueryRequestUsesPagingContract(t *testing.T) {
	t.Run("first page", func(t *testing.T) {
		request, err := resourceDataQueryRequest(&interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{Mode: "single", Offset: 40, Limit: 80},
		})
		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceDataPagingRequest{Mode: "single", Offset: 40, Limit: 80}, request.Paging)
	})

	t.Run("opaque cursor continuation", func(t *testing.T) {
		request, err := resourceDataQueryRequest(&interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{Cursor: "cursor-1"},
		})
		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceDataPagingRequest{Cursor: "cursor-1"}, request.Paging)
	})

	t.Run("cursor first page", func(t *testing.T) {
		request, err := resourceDataQueryRequest(&interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{Mode: "cursor", Offset: 4, Limit: 20},
			Sort:   []*interfaces.SortParams{{Field: "id", Direction: "asc"}},
		})
		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceDataPagingRequest{Mode: "cursor", Offset: 4, Limit: 20}, request.Paging)
	})

	t.Run("paging is required", func(t *testing.T) {
		_, err := resourceDataQueryRequest(&interfaces.ResourceDataQueryParams{})
		require.Error(t, err)
	})
}

func TestGetResourceSchemaUsesResolvedDelegatorAndOperation(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	var gotHeaders map[string]string
	mockHTTPClient.EXPECT().
		GetNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/schema", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, params url.Values, headers map[string]string) (int, []byte, error) {
			gotHeaders = headers
			assert.Equal(t, interfaces.OPERATION_TYPE_QUERY_DATA, params.Get("operation"))
			return http.StatusOK, []byte(`{"id":"resource-1","name":"orders","category":"table","schema_definition":[{"name":"order_id","type":"integer"}]}`), nil
		})

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "current-editor", Type: interfaces.ACCESSOR_TYPE_USER})
	ctx = interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{
		ID: "historical-grantor", Type: interfaces.ACCESSOR_TYPE_USER,
	})

	resource, err := access.GetResourceSchema(ctx, "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA, true)

	require.NoError(t, err)
	require.NotNil(t, resource)
	assert.Equal(t, "orders", resource.Name)
	assert.Equal(t, "table", resource.Category)
	assert.Equal(t, "current-editor", gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_ID])
	assert.Equal(t, "historical-grantor", gotHeaders[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
	assert.Equal(t, interfaces.ACCESSOR_TYPE_USER, gotHeaders[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE])
	assert.NotContains(t, gotHeaders, "x-bkn-verified-grantor-id")
	assert.Equal(t, interfaces.ACCESSOR_TYPE_USER, gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_TYPE])
}

func TestGetResourcesByIDsReadsBatchToleratingMissing(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	var gotHeaders map[string]string
	mockHTTPClient.EXPECT().
		GetNoUnmarshal(gomock.Any(), "http://vega/resources/r%2F1,r2,r3", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, params url.Values, headers map[string]string) (int, []byte, error) {
			gotHeaders = headers
			assert.Equal(t, "true", params.Get("ignore_missing"))
			return http.StatusOK, []byte(`{"entries":[{"id":"r/1","name":"orders","row_count":9007199254740993,"row_count_time":1790000000000},{"id":"r3","name":"items"}]}`), nil
		})

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-1", Type: interfaces.ACCESSOR_TYPE_USER})

	resources, err := access.GetResourcesByIDs(ctx, []string{"r/1", "r2", "r3"}, false)

	require.NoError(t, err)
	require.Len(t, resources, 2)
	assert.Equal(t, "orders", resources[0].Name)
	require.NotNil(t, resources[0].RowCount)
	require.NotNil(t, resources[0].RowCountTime)
	assert.Equal(t, int64(9007199254740993), *resources[0].RowCount)
	assert.Equal(t, int64(1790000000000), *resources[0].RowCountTime)
	assert.Equal(t, "items", resources[1].Name)
	assert.Equal(t, "user-1", gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_ID])
}

func resourceReadTestContext(t *testing.T) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-42", Type: interfaces.ACCESSOR_TYPE_USER})
}

func TestOrdinaryResourceReadsRejectMissingCaller(t *testing.T) {
	for _, read := range []struct {
		name string
		call func(*vegaBackendAccess, context.Context) error
	}{
		{"resource details", func(access *vegaBackendAccess, ctx context.Context) error {
			_, err := access.GetResourcesByIDs(ctx, []string{"resource-1"}, false)
			return err
		}},
		{"resource data", func(access *vegaBackendAccess, ctx context.Context) error {
			_, err := access.QueryResourceData(ctx, "resource-1", &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
			}, false)
			return err
		}},
	} {
		t.Run(read.name, func(t *testing.T) {
			access := &vegaBackendAccess{
				httpClient: rmock.NewMockHTTPClient(gomock.NewController(t)),
				baseUrl:    "http://vega",
			}
			for _, ctx := range []context.Context{
				t.Context(),
				context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "requester"}),
			} {
				var dependencyErr *interfaces.DependencyError
				require.ErrorAs(t, read.call(access, ctx), &dependencyErr)
				require.Equal(t, interfaces.DependencyForbidden, dependencyErr.Kind)
			}
		})
	}
}

func TestGetResourcesByIDsReportsNonOKStatus(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusForbidden, []byte(`{"error_code":"Public.Forbidden"}`), nil)

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	resources, err := access.GetResourcesByIDs(resourceReadTestContext(t), []string{"r1", "r2"}, false)

	require.Error(t, err)
	assert.Nil(t, resources)
}

func TestResourceReadsReportForbiddenAsTypedStatus(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/resources/r1", gomock.Any(), gomock.Any()).
		Return(http.StatusForbidden, []byte(`{"error_code":"Public.Forbidden"}`), nil)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/resources/r1,r2", gomock.Any(), gomock.Any()).
		Return(http.StatusForbidden, []byte(`{"error_code":"Public.Forbidden"}`), nil)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/resources/r3", gomock.Any(), gomock.Any()).
		Return(http.StatusInternalServerError, []byte(`{}`), nil)
	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}

	_, singleErr := access.GetResourceByID(resourceReadTestContext(t), "r1")
	_, batchErr := access.GetResourcesByIDs(resourceReadTestContext(t), []string{"r1", "r2"}, false)
	_, failedErr := access.GetResourceByID(resourceReadTestContext(t), "r3")

	assert.True(t, interfaces.IsVegaForbidden(singleErr))
	assert.True(t, interfaces.IsVegaForbidden(batchErr))
	assert.False(t, interfaces.IsVegaForbidden(failedErr), "only a refusal may switch to the proxy")
	// The text callers log and wrap is unchanged.
	assert.EqualError(t, singleErr, "GetResourceByID returned HTTP 403")
	assert.EqualError(t, batchErr, "GetResourcesByIDs returned HTTP 403")
}

func TestGetResourcesByIDsUsesProxyFromContext(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/r1,r2", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, params url.Values, headers map[string]string) (int, []byte, error) {
			assert.Equal(t, "true", params.Get("ignore_missing"))
			assert.Equal(t, "reader-1", headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
			assert.Equal(t, interfaces.ACCESSOR_TYPE_USER, headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE])
			assert.Equal(t, "proxy-1", headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
			assert.Equal(t, interfaces.KNProxyAccountTypeApp, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE])
			assert.NotContains(t, headers, "x-bkn-kn-id")
			assert.NotContains(t, headers, "x-bkn-proxy-version")
			return http.StatusOK, []byte(`{"entries":[{"id":"r1","name":"brand","local_status":"available",
				"schema_definition":[{"name":"brand_name","type":"string","features":[{"feature_type":"fulltext"}]}]}]}`), nil
		})
	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "reader-1", Type: interfaces.ACCESSOR_TYPE_USER})

	proxy := interfaces.AccountInfo{ID: "proxy-1", Type: interfaces.KNProxyAccountTypeApp}
	resources, err := access.GetResourcesByIDs(interfaces.WithProxyAccount(ctx, proxy), []string{"r1", "r2"}, true)

	require.NoError(t, err)
	require.Len(t, resources, 1)
	assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, resources[0].LocalIndexStatus)
	assert.Equal(t, interfaces.FieldFeatureType_Fulltext, resources[0].SchemaDefinition[0].Features[0].FeatureType)
}

func TestGetResourcesByIDsRejectsIncompleteProxy(t *testing.T) {
	access := &vegaBackendAccess{httpClient: rmock.NewMockHTTPClient(gomock.NewController(t)), baseUrl: "http://vega"}
	for _, proxy := range []interfaces.AccountInfo{
		{},
		{ID: "proxy-1"},
		{Type: interfaces.KNProxyAccountTypeApp},
	} {
		ctx := interfaces.WithProxyAccount(resourceReadTestContext(t), proxy)
		_, err := access.GetResourcesByIDs(ctx, []string{"r1"}, true)
		var dependencyErr *interfaces.DependencyError
		require.ErrorAs(t, err, &dependencyErr)
		require.Equal(t, interfaces.DependencyForbidden, dependencyErr.Kind)
	}
}

func TestGetResourcesByIDsSkipsRequestForNoIDs(t *testing.T) {
	access := &vegaBackendAccess{httpClient: rmock.NewMockHTTPClient(gomock.NewController(t)), baseUrl: "http://vega"}
	resources, err := access.GetResourcesByIDs(t.Context(), nil, false)
	require.NoError(t, err)
	assert.Empty(t, resources)
}

func TestGetResourceSchemaRefusesWithoutCallerIdentity(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	// No GetNoUnmarshal expectation: falling back to the platform administrator
	// and reaching Vega would bypass the resource-scoped permission check.
	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "missing identity", ctx: context.Background()},
		{name: "empty identity", ctx: context.WithValue(context.Background(),
			interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := access.GetResourceSchema(tc.ctx, "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL, false)

			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			assert.Equal(t, interfaces.DependencyForbidden, dependencyErr.Kind)
		})
	}
}

func TestGetResourceSchemaClassifiesSafeDependencyErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       []byte
		requestErr error
		kind       interfaces.DependencyErrorKind
	}{
		{name: "forbidden", status: http.StatusForbidden, body: []byte(`{"secret":"permission detail"}`), kind: interfaces.DependencyForbidden},
		{name: "not found", status: http.StatusNotFound, kind: interfaces.DependencyNotFound},
		{name: "timeout", requestErr: context.DeadlineExceeded, kind: interfaces.DependencyTimeout},
		{name: "unavailable", requestErr: errors.New("dial tcp 10.0.0.1: refused"), kind: interfaces.DependencyUnavailable},
		{name: "downstream 4xx", status: http.StatusBadRequest, body: []byte(`{"secret":"contract detail"}`), kind: interfaces.DependencyDownstreamError},
		{name: "downstream 5xx", status: http.StatusInternalServerError, body: []byte(`{"secret":"sql text"}`), kind: interfaces.DependencyDownstreamError},
		{name: "invalid response", status: http.StatusOK, body: []byte(`not-json-with-secret`), kind: interfaces.DependencyInvalidResponse},
		{name: "missing schema", status: http.StatusOK, body: []byte(`{"id":"resource-1","name":"orders"}`), kind: interfaces.DependencyInvalidResponse},
		{name: "null schema", status: http.StatusOK, body: []byte(`{"id":"resource-1","name":"orders","schema_definition":null}`), kind: interfaces.DependencyInvalidResponse},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
			mockHTTPClient.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tc.status, tc.body, tc.requestErr)
			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-1", Type: interfaces.ACCESSOR_TYPE_USER})

			_, err := access.GetResourceSchema(ctx, "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL, false)

			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			assert.Equal(t, tc.kind, dependencyErr.Kind)
			assert.NotContains(t, err.Error(), "secret")
			assert.NotContains(t, err.Error(), "10.0.0.1")
		})
	}
}

func TestQueryResourceDataClassifiesValidationErrors(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		body       string
		validation bool
		details    string
		traceCode  string
	}{
		{"known query parameter error", http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"API queries support only single paging without a cursor"}`,
			true, "API queries support only single paging without a cursor", "VegaBackend.Query.InvalidParameter"},
		{"unknown output field", http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.InvalidParameter.OutputField","error_details":"unknown output field: title"}`,
			true, "unknown output field: title", "VegaBackend.Query.InvalidParameter.OutputField"},
		{"known code without a string detail", http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":{"internal":"private"}}`,
			true, "", "VegaBackend.Query.InvalidParameter"},
		{"unknown query error", http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.OtherError","error_details":"internal details"}`, false, "", "InternalError"},
		{"gateway page", http.StatusBadRequest, "<html>gateway details</html>", false, "", "InternalError"},
		{"permission denied", http.StatusForbidden, "", false, "", "InternalError"},
		{"dependency timeout", http.StatusGatewayTimeout, "", false, "", "InternalError"},
		{"server failure", http.StatusBadGateway,
			`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"internal details"}`, false, "", "InternalError"},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			originalProvider := otel.GetTracerProvider()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			otel.SetTracerProvider(provider)
			t.Cleanup(func() {
				otel.SetTracerProvider(originalProvider)
				require.NoError(t, provider.Shutdown(context.Background()))
			})

			client := rmock.NewMockHTTPClient(gomock.NewController(t))
			client.EXPECT().
				PostNoUnmarshal(gomock.Any(), "http://vega/resources/resource-1/data", gomock.Any(), gomock.Any()).
				Return(test.status, []byte(test.body), nil)
			access := &vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}

			response, err := access.QueryResourceData(resourceReadTestContext(t), "resource-1", &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
			}, false)
			require.Error(t, err)
			assert.Nil(t, response)
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			assert.Contains(t, spans[0].Attributes(), attribute.String(oteltrace.KEY_HTTP_ERROR_CODE, test.traceCode))
			var validationErr *interfaces.VegaResourceQueryParameterError
			if test.validation {
				require.ErrorAs(t, err, &validationErr)
				assert.Equal(t, test.details, validationErr.PublicDetails)
				assert.EqualError(t, err, "QueryDatasetData returned HTTP 400")
			} else {
				var dependencyErr *interfaces.DependencyError
				require.ErrorAs(t, err, &dependencyErr)
				assert.Equal(t, test.status, dependencyErr.HTTPStatus)
				assert.NotContains(t, err.Error(), "details")
			}
		})
	}
}

func TestQueryResourceDataClassifiesTemporalFailureMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     string
		metadata string
		temporal bool
	}{
		{"resource validation", "VegaBackend.Resource.InvalidParameter", `{"reason":"invalid_temporal_format"}`, true},
		{"query validation", "VegaBackend.Query.InvalidParameter", `{"reason":"invalid_temporal_format","extra":"ignored"}`, true},
		{"unrecognized reason", "VegaBackend.Query.InvalidParameter", `{"reason":"other"}`, false},
		{"output field validation", "VegaBackend.Query.InvalidParameter.OutputField", `{"reason":"invalid_temporal_format"}`, false},
		{"unrecognized code", "VegaBackend.Query.OtherError", `{"reason":"invalid_temporal_format"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := rmock.NewMockHTTPClient(gomock.NewController(t))
			client.EXPECT().
				PostNoUnmarshal(gomock.Any(), "http://vega/resources/resource-1/data", gomock.Any(), gomock.Any()).
				Return(http.StatusBadRequest, []byte(`{"error_code":"`+tc.code+`","metadata":`+tc.metadata+`,"error_details":"public detail"}`), nil)
			access := &vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}
			_, err := access.QueryResourceData(resourceReadTestContext(t), "resource-1", &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
			}, false)
			require.Error(t, err)
			var failure *interfaces.VegaResourceQueryParameterError
			if tc.temporal {
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, interfaces.DependencyInvalidTemporalFormat, failure.Kind)
				assert.Equal(t, "public detail", failure.PublicDetails)
				assert.Equal(t, tc.code, failure.ErrorCode)
			} else if errors.As(err, &failure) {
				assert.Empty(t, failure.Kind)
				assert.Equal(t, tc.code, failure.ErrorCode)
			}
		})
	}
}

func TestQueryResourceDataPreservesLargeIntegers(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	mockHTTPClient.EXPECT().
		PostNoUnmarshal(gomock.Any(), "http://vega/resources/resource-1/data", gomock.Any(), gomock.Any()).
		Return(http.StatusOK, []byte(`{
			"entries":[{
				"int64_max":9223372036854775807,
				"int64_over":9223372036854775808,
				"uint64_max":18446744073709551615,
				"int64_min":-9223372036854775808,
				"safe":42,
				"ratio":1.5,
				"text":"00123",
				"flag":true,
				"nothing":null,
				"nested":{"uint64_max":18446744073709551615}
			}],
			"total_count":1
		}`), nil)

	access := &vegaBackendAccess{
		httpClient: mockHTTPClient,
		baseUrl:    "http://vega",
	}
	response, err := access.QueryResourceData(resourceReadTestContext(t), "resource-1", &interfaces.ResourceDataQueryParams{
		Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
	}, false)
	require.NoError(t, err)
	require.Len(t, response.Entries, 1)
	assert.Equal(t, new(int64(1)), response.TotalCount)

	expected := map[string]string{
		"int64_max":  "9223372036854775807",
		"int64_over": "9223372036854775808",
		"uint64_max": "18446744073709551615",
		"int64_min":  "-9223372036854775808",
		"safe":       "42",
		"ratio":      "1.5",
	}
	for field, literal := range expected {
		number, ok := response.Entries[0][field].(json.Number)
		require.Truef(t, ok, "%s should decode as json.Number", field)
		assert.Equal(t, literal, number.String())
	}
	assert.Equal(t, "00123", response.Entries[0]["text"])
	assert.Equal(t, true, response.Entries[0]["flag"])
	assert.Nil(t, response.Entries[0]["nothing"])
	nested, ok := response.Entries[0]["nested"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, json.Number("18446744073709551615"), nested["uint64_max"])

	wire, err := jsoncodec.Marshal(response)
	require.NoError(t, err)
	for _, literal := range expected {
		assert.Contains(t, string(wire), literal)
	}
	assert.False(t, strings.Contains(string(wire), "e+"))
}

func TestQueryResourceDataUsesExplicitProxyMode(t *testing.T) {
	tests := []struct {
		name         string
		resourceID   string
		proxyAccount interfaces.AccountInfo
		isProxyReq   bool
		path         string
	}{
		{
			name:         "explicit proxy for concept dataset",
			resourceID:   interfaces.BKN_DATASET_ID,
			proxyAccount: interfaces.AccountInfo{ID: interfaces.ADMIN_ACCOUNT_ID, Type: interfaces.ADMIN_ACCOUNT_TYPE},
			isProxyReq:   true,
			path:         "/proxy/resources/" + interfaces.BKN_DATASET_ID + "/data",
		},
		{
			name:       "concept dataset read as caller",
			resourceID: interfaces.BKN_DATASET_ID,
			path:       "/resources/" + interfaces.BKN_DATASET_ID + "/data",
		},
		{
			name:       "ordinary resource",
			resourceID: "resource-1",
			path:       "/resources/resource-1/data",
		},
		{
			name:         "ordinary request with a proxy in context",
			resourceID:   "resource-1",
			proxyAccount: interfaces.AccountInfo{ID: "kn-proxy", Type: interfaces.KNProxyAccountTypeApp},
			path:         "/resources/resource-1/data",
		},
		{
			name:         "managed proxy for resource read",
			resourceID:   "resource-1",
			proxyAccount: interfaces.AccountInfo{ID: "kn-proxy", Type: interfaces.KNProxyAccountTypeApp},
			isProxyReq:   true,
			path:         "/proxy/resources/resource-1/data",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
			mockHTTPClient.EXPECT().
				PostNoUnmarshal(gomock.Any(), "http://vega"+tc.path, gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
					assert.Equal(t, "user-42", headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
					assert.Equal(t, interfaces.ACCESSOR_TYPE_USER, headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE])
					if tc.isProxyReq {
						assert.Equal(t, tc.proxyAccount.ID, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
						assert.Equal(t, tc.proxyAccount.Type, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE])
					} else {
						assert.NotContains(t, headers, interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID)
						assert.NotContains(t, headers, interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE)
					}
					assert.Equal(t, http.MethodGet, headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE])
					for name := range headers {
						assert.False(t, strings.HasPrefix(name, "x-bkn-"), name)
					}
					return http.StatusOK, []byte(`{"entries":[],"total_count":0}`), nil
				})

			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
			ctx := resourceReadTestContext(t)
			if tc.proxyAccount.ID != "" {
				ctx = interfaces.WithProxyAccount(ctx, tc.proxyAccount)
			}
			_, err := access.QueryResourceData(ctx, tc.resourceID, &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
			}, tc.isProxyReq)
			require.NoError(t, err)
		})
	}
}

func TestQueryResourceDataPropagatesVegaProxyDenial(t *testing.T) {
	mockHTTPClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	mockHTTPClient.EXPECT().
		PostNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/ordinary-dataset/data", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
			assert.Equal(t, interfaces.ADMIN_ACCOUNT_ID, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
			assert.Equal(t, interfaces.ADMIN_ACCOUNT_TYPE, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE])
			assert.Equal(t, http.MethodGet, headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE])
			return http.StatusForbidden, nil, nil
		})
	access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: mockHTTPClient}
	ctx := interfaces.WithProxyAccount(resourceReadTestContext(t), interfaces.AccountInfo{
		ID: interfaces.ADMIN_ACCOUNT_ID, Type: interfaces.ADMIN_ACCOUNT_TYPE,
	})
	_, err := access.QueryResourceData(ctx, "ordinary-dataset", &interfaces.ResourceDataQueryParams{
		Paging: interfaces.ResourceDataPagingRequest{Mode: "single"},
	}, true)
	var dependencyErr *interfaces.DependencyError
	require.ErrorAs(t, err, &dependencyErr)
	require.Equal(t, interfaces.DependencyForbidden, dependencyErr.Kind)
}

func TestWriteDatasetDocumentPropagatesVegaProxyDenial(t *testing.T) {
	mockHTTPClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	mockHTTPClient.EXPECT().
		PutNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/"+interfaces.BKN_DATASET_ID+"/data/document-1", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
			assert.Equal(t, "kn-proxy", headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
			assert.Equal(t, interfaces.KNProxyAccountTypeApp, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE])
			return http.StatusForbidden, nil, nil
		})
	access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: mockHTTPClient}
	ctx := interfaces.WithProxyAccount(resourceReadTestContext(t), interfaces.AccountInfo{
		ID: "kn-proxy", Type: interfaces.KNProxyAccountTypeApp,
	})
	err := access.WriteDatasetDocument(ctx, interfaces.BKN_DATASET_ID, "document-1", map[string]any{"name": "one"}, true)
	require.ErrorContains(t, err, "returned HTTP 403")
}

func TestWriteDatasetDocumentUsesSingleDocumentReplace(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: mockHTTPClient}
	document := map[string]any{"_id": "document-1", "name": "one"}

	mockHTTPClient.EXPECT().
		PutNoUnmarshal(gomock.Any(), "http://vega/resources/dataset-1/data/document-1", gomock.Any(), document).
		Return(http.StatusOK, []byte(`{}`), nil)

	require.NoError(t, access.WriteDatasetDocument(resourceReadTestContext(t), "dataset-1", "document-1", document, false))
}

func TestWriteDatasetDocumentUsesExplicitDocumentID(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: mockHTTPClient}
	document := map[string]any{"name": "one"}

	mockHTTPClient.EXPECT().
		PutNoUnmarshal(gomock.Any(), "http://vega/resources/dataset-1/data/document-1", gomock.Any(), document).
		Return(http.StatusOK, []byte(`{}`), nil)

	require.NoError(t, access.WriteDatasetDocument(resourceReadTestContext(t), "dataset-1", "document-1", document, false))
}

func TestDeleteDatasetDocumentByIDIsIdempotentWhenDocumentIsMissing(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: mockHTTPClient}

	mockHTTPClient.EXPECT().
		DeleteNoUnmarshal(gomock.Any(), "http://vega/resources/dataset-1/data/document-1", gomock.Any()).
		Return(http.StatusNotFound, []byte(`{"message":"not found"}`), nil)

	require.NoError(t, access.DeleteDatasetDocumentByID(resourceReadTestContext(t), "dataset-1", "document-1", false))
}

// The admin fallback in buildHeaders would authorize a read as the platform
// instead of as the caller, turning vega's per-resource check off without any
// signal. Raw query must refuse before reaching the network.
func TestRawQueryRefusesWithoutCallerIdentity(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
	// No PostNoUnmarshal expectation: reaching the network is itself the bug.

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"no identity at all", context.Background()},
		{"identity present but empty", context.WithValue(context.Background(),
			interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := access.RawQuery(tc.ctx, &interfaces.RawQueryRequest{
				Query: "SELECT 1 FROM {{.r1}}",
			}, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "identity")
		})
	}
}

func TestRawQueryForwardsCallerIdentityAndSQLContract(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)

	var gotHeaders map[string]string
	var gotBody any
	mockHTTPClient.EXPECT().
		PostNoUnmarshal(gomock.Any(), "http://vega/resources/query", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, body any) (int, []byte, error) {
			gotHeaders, gotBody = headers, body
			return http.StatusOK, []byte(`{
				"columns":[{"name":"order_id","type":"integer"}],
				"entries":[{"order_id":9223372036854775807}],
				"total_count":1
			}`), nil
		})

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-42", Type: "user"})

	resp, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{
		Query: "SELECT o.order_id FROM {{.r1}} o",
	}, false)
	require.NoError(t, err)

	// The end user, never the admin constant.
	assert.Equal(t, "user-42", gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_ID])
	assert.Equal(t, "user", gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_TYPE])
	assert.NotEqual(t, interfaces.ADMIN_ACCOUNT_ID, gotHeaders[interfaces.HTTP_HEADER_ACCOUNT_ID])

	sent, ok := gotBody.(*interfaces.RawQueryRequest)
	require.True(t, ok)
	assert.Equal(t, interfaces.VEGA_QUERY_FORMAT_SQL, sent.QueryFormat, "query_format defaults to sql")
	assert.Equal(t, "SELECT o.order_id FROM {{.r1}} o", sent.Query)

	require.Len(t, resp.Columns, 1)
	assert.Equal(t, "order_id", resp.Columns[0].Name)
	// Ids must survive as written rather than being narrowed through float64.
	assert.Equal(t, "9223372036854775807", toJSONNumberString(t, resp.Entries[0]["order_id"]))
}

// #1545: a refusal has to stay distinguishable from a failure on its way out
// of the adapter, or the caller can only report every refusal as a failed
// query. Only the status travels; the body may quote the statement.
func TestRawQueryClassifiesRefusalWithoutDetail(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   interfaces.DependencyErrorKind
	}{
		{status: http.StatusForbidden, kind: interfaces.DependencyForbidden},
		{status: http.StatusNotFound, kind: interfaces.DependencyNotFound},
		{status: http.StatusInternalServerError, kind: interfaces.DependencyDownstreamError},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
			mockHTTPClient.EXPECT().
				PostNoUnmarshal(gomock.Any(), "http://vega/resources/query", gomock.Any(), gomock.Any()).
				Return(tc.status, []byte(`{"error_details":"Access denied for {{.r1}} orders.email"}`), nil)

			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-42", Type: "user"})

			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{
				Query: "SELECT o.email FROM {{.r1}} o",
			}, false)
			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			assert.Equal(t, tc.status, dependencyErr.HTTPStatus)
			assert.Equal(t, tc.kind, dependencyErr.Kind)
			assert.NotContains(t, err.Error(), "email")
			assert.NotContains(t, err.Error(), "r1")
		})
	}
}

// #2090: vega-backend stops a statement at its query_timeout_sec and answers
// with the same 500 as any other failure. A failure that took the whole
// timeout is that stop, and is classified as a timeout so the caller can say
// so; one that came back sooner, or a query that set no timeout, is not.
func TestRawQueryClassifiesStatementTimeoutByElapsedTime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		timeoutSec int
		elapsed    time.Duration
		kind       interfaces.DependencyErrorKind
	}{
		{"failed at the timeout", http.StatusInternalServerError, 30, 30*time.Second + 15*time.Millisecond, interfaces.DependencyTimeout},
		{"failed before the timeout", http.StatusInternalServerError, 30, 2 * time.Second, interfaces.DependencyDownstreamError},
		{"no timeout set", http.StatusInternalServerError, 0, 90 * time.Second, interfaces.DependencyDownstreamError},
		{"refused after the timeout stays a refusal", http.StatusForbidden, 30, 31 * time.Second, interfaces.DependencyForbidden},
		{"answered 504", http.StatusGatewayTimeout, 30, time.Second, interfaces.DependencyTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
			mockHTTPClient.EXPECT().
				PostNoUnmarshal(gomock.Any(), "http://vega/resources/query", gomock.Any(), gomock.Any()).
				Return(tc.status, []byte(`{"error_code":"VegaBackend.Query.ExecuteFailed","error_details":"query execution failed"}`), nil)

			start := time.Unix(1_700_000_000, 0)
			readings := []time.Time{start, start.Add(tc.elapsed)}
			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega", now: func() time.Time {
				reading := readings[0]
				readings = readings[1:]
				return reading
			}}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-42", Type: "user"})

			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{
				Query: "SELECT count(*) FROM {{.r1}} t", QueryTimeoutSec: tc.timeoutSec,
			}, false)
			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			assert.Equal(t, tc.kind, dependencyErr.Kind)
			assert.Equal(t, tc.status, dependencyErr.HTTPStatus)
		})
	}
}

func TestRawQueryUsesProxyFromContext(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)

	var gotHeaders map[string]string
	var gotBody any
	mockHTTPClient.EXPECT().
		PostNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/query", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string, body any) (int, []byte, error) {
			gotHeaders, gotBody = headers, body
			return http.StatusOK, []byte(`{"columns":[{"name":"id","type":"string"}],"entries":[{"id":"o-1"}]}`), nil
		})

	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-42", Type: "user"})
	proxy := interfaces.AccountInfo{ID: "proxy-7", Type: interfaces.KNProxyAccountTypeApp}
	resp, err := access.RawQuery(interfaces.WithProxyAccount(ctx, proxy),
		&interfaces.RawQueryRequest{Query: "SELECT t0.id FROM {{.r1}} t0"}, true)
	require.NoError(t, err)
	require.Len(t, resp.Entries, 1)

	assert.Equal(t, map[string]string{
		interfaces.CONTENT_TYPE_NAME:              interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:         "user-42",
		interfaces.HTTP_HEADER_ACCOUNT_TYPE:       "user",
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID:   "proxy-7",
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE: "app",
	}, gotHeaders)
	sent, ok := gotBody.(*interfaces.RawQueryRequest)
	require.True(t, ok)
	assert.Equal(t, interfaces.VEGA_QUERY_FORMAT_SQL, sent.QueryFormat)
}

func TestRawQueryRejectsIncompleteProxyIdentity(t *testing.T) {
	callerCtx := resourceReadTestContext(t)
	for name, ctx := range map[string]context.Context{
		"missing proxy":      callerCtx,
		"empty proxy":        interfaces.WithProxyAccount(callerCtx, interfaces.AccountInfo{}),
		"missing proxy ID":   interfaces.WithProxyAccount(callerCtx, interfaces.AccountInfo{Type: interfaces.KNProxyAccountTypeApp}),
		"missing proxy type": interfaces.WithProxyAccount(callerCtx, interfaces.AccountInfo{ID: "proxy-7"}),
	} {
		t.Run(name, func(t *testing.T) {
			access := &vegaBackendAccess{
				httpClient: rmock.NewMockHTTPClient(gomock.NewController(t)),
				baseUrl:    "http://vega",
			}
			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{Query: "SELECT 1 FROM {{.r1}}"}, true)
			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			require.Equal(t, interfaces.DependencyForbidden, dependencyErr.Kind)
		})
	}
}

func toJSONNumberString(t *testing.T, v any) string {
	t.Helper()
	n, ok := v.(json.Number)
	require.True(t, ok, "expected json.Number, got %T", v)
	return n.String()
}

func TestRawQueryRejectsIncompleteRequest(t *testing.T) {
	access := &vegaBackendAccess{baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-42", Type: "user"})

	_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{}, false)
	require.Error(t, err)
}

// Three ways the dependency can fail. In each of them the statement, which
// names physical tables and columns, must not travel back to the caller: it is
// summarised into the log instead.
func TestRawQueryDoesNotReturnDependencyDetail(t *testing.T) {
	const statement = "SELECT o.order_id FROM {{.r1}} o WHERE o.email = 'a@example.com'"

	for _, tc := range []struct {
		name     string
		respond  func() (int, []byte, error)
		leakFree []string
	}{
		{
			name:    "transport failure",
			respond: func() (int, []byte, error) { return 0, nil, errors.New("dial tcp 10.0.0.1:13014: refused") },
			// The transport's own message may quote the request it carried.
			leakFree: []string{"10.0.0.1", "order_id", "a@example.com"},
		},
		{
			name: "error status with a body",
			respond: func() (int, []byte, error) {
				return http.StatusBadRequest, []byte(`{"error_details":"syntax error near 'o.email'"}`), nil
			},
			leakFree: []string{"o.email", "syntax error", "a@example.com"},
		},
		{
			name:     "body that is not the expected shape",
			respond:  func() (int, []byte, error) { return http.StatusOK, []byte(`not json`), nil },
			leakFree: []string{"a@example.com", "order_id"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
			mockHTTPClient.EXPECT().
				PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(context.Context, string, map[string]string, any) (int, []byte, error) {
					return tc.respond()
				})

			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-42", Type: "user"})

			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{
				Query: statement,
			}, false)
			require.Error(t, err)
			for _, forbidden := range tc.leakFree {
				assert.NotContains(t, err.Error(), forbidden)
			}
		})
	}
}

// A raw query refused for where its resources live is told apart from one
// refused for what it says, by error code alone.
func TestRawQuerySourceUnsupported(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"unsupported connector type: "}`, true},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"unsupported connector type: opensearch"}`, true},
		{http.StatusNotImplemented, `{"error_code":"VegaBackend.Query.MultiCatalogNotSupported","error_details":"x"}`, true},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"syntax error near t0"}`, false},
		{http.StatusBadRequest, `not json`, false},
		{http.StatusInternalServerError, `{"error_code":"VegaBackend.Query.MultiCatalogNotSupported"}`, false},
	} {
		if got := rawQuerySourceUnsupported(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("%d %s: got %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

// A raw query refused for a column its table lacks is told apart from one
// refused for a value the source will not take, which vega-backend answers
// with the same code (openbkn-ee#1702).
func TestRawQueryUnknownColumn(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"query references an unknown column \"F_TOTAL\""}`, true},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"query references an unknown column"}`, true},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"invalid source query parameter"}`, false},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"unsupported connector type: opensearch"}`, false},
		{http.StatusBadRequest, `{"error_code":"VegaBackend.Query.ExecuteFailed","error_details":"query references an unknown column"}`, false},
		{http.StatusInternalServerError, `{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"query references an unknown column"}`, false},
		{http.StatusBadRequest, `not json`, false},
	} {
		if got := rawQueryUnknownColumn(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("%d %s: got %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}

	// RawQuery reports it by kind alone: the column belongs to the statement.
	mockHTTPClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	mockHTTPClient.EXPECT().
		PostNoUnmarshal(gomock.Any(), "http://vega/resources/query", gomock.Any(), gomock.Any()).
		Return(http.StatusBadRequest, []byte(`{"error_code":"VegaBackend.Query.InvalidParameter",`+
			`"error_details":"query references an unknown column \"F_TOTAL\""}`), nil)
	access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-42", Type: "user"})
	_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{Query: "SELECT o.F_TOTAL FROM {{.r1}} o"}, false)
	var dependencyErr *interfaces.DependencyError
	require.ErrorAs(t, err, &dependencyErr)
	assert.Equal(t, interfaces.DependencyUnknownColumn, dependencyErr.Kind)
	assert.NotContains(t, err.Error(), "F_TOTAL")
}

func TestRawQueryClassifiesFailureMetadata(t *testing.T) {
	const invalidCode = "VegaBackend.Query.InvalidParameter"
	for _, tc := range []struct {
		name     string
		code     string
		status   int
		metadata string
		wantKind interfaces.DependencyErrorKind
	}{
		{"reason only", invalidCode, 400, `{"reason":"invalid_temporal_format"}`, interfaces.DependencyInvalidTemporalFormat},
		{"extra metadata", invalidCode, 400, `{"reason":"invalid_temporal_format","private":"source secret"}`, interfaces.DependencyInvalidTemporalFormat},
		{"unsupported view source", invalidCode, 400, `{"reason":"unsupported_view_sql_source","private":"source secret"}`, interfaces.DependencyUnsupportedViewSQLSource},
		{"view across catalogs", "VegaBackend.Query.MultiCatalogNotSupported", 501, `{"reason":"unsupported_view_sql_source"}`, interfaces.DependencyUnsupportedViewSQLSource},
		{"legacy multi-catalog failure", "VegaBackend.Query.MultiCatalogNotSupported", 501, `{}`, interfaces.DependencyUnsupportedSource},
		{"missing reason", invalidCode, 400, `{}`, interfaces.DependencyDownstreamError},
		{"unrecognized reason", invalidCode, 400, `{"reason":"source secret"}`, interfaces.DependencyDownstreamError},
		{"wrong metadata shape", invalidCode, 400, `["invalid_temporal_format"]`, interfaces.DependencyDownstreamError},
		{"wrong status", invalidCode, 500, `{"reason":"invalid_temporal_format"}`, interfaces.DependencyDownstreamError},
		{"wrong code", "VegaBackend.Query.ExecuteFailed", 400, `{"reason":"invalid_temporal_format"}`, interfaces.DependencyDownstreamError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockHTTPClient := rmock.NewMockHTTPClient(gomock.NewController(t))
			mockHTTPClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tc.status, []byte(`{"error_code":"`+tc.code+`","metadata":`+tc.metadata+
					`,"error_details":"source secret"}`), nil)
			access := &vegaBackendAccess{httpClient: mockHTTPClient, baseUrl: "http://vega"}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-42", Type: "user"})
			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{Query: "SELECT 1"}, false)
			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			assert.Equal(t, tc.wantKind, dependencyErr.Kind)
			assert.NotContains(t, err.Error(), "source secret")
		})
	}
}

func TestRawQueryClassifiesSavedViewFieldMismatch(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   interfaces.DependencyErrorKind
	}{
		{"source_field_mismatch", interfaces.DependencyViewSourceFieldMismatch},
		{"source_catalog_mismatch", interfaces.DependencyDownstreamError},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
			httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(http.StatusBadRequest, []byte(`{"error_code":"VegaBackend.LogicalView.DefinitionInvalid",`+
					`"error_details":{"reason":"`+tc.reason+`","fields":["private_field"]}}`), nil)
			access := &vegaBackendAccess{httpClient: httpClient, baseUrl: "http://vega"}
			ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
				interfaces.AccountInfo{ID: "user-42", Type: "user"})
			_, err := access.RawQuery(ctx, &interfaces.RawQueryRequest{Query: "SELECT 1"}, false)
			var failure *interfaces.DependencyError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.want, failure.Kind)
			assert.NotContains(t, err.Error(), "private_field")
		})
	}
}

func TestDeleteDatasetDocumentsByIDsUsesOneRequest(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
			access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: httpClient}
			ctx := interfaces.WithConceptDatasetProxy(resourceReadTestContext(t))
			httpClient.EXPECT().DeleteNoUnmarshal(gomock.Any(),
				"http://vega/proxy/resources/"+interfaces.BKN_DATASET_ID+"/data/doc-a,doc%3Fb?ignore_missing=true",
				gomock.Any()).Return(status, nil, nil)
			err := access.DeleteDatasetDocumentsByIDs(ctx, interfaces.BKN_DATASET_ID, []string{"doc-a", "doc?b"}, true)
			if status == http.StatusNoContent {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "returned HTTP 404")
			}
		})
	}
}

// A cursor is released through the route that opened it, as the identity that
// opened it; one already gone is nothing to release.
func TestCloseResourceDataCursor(t *testing.T) {
	proxy := interfaces.AccountInfo{ID: "proxy-1", Type: interfaces.KNProxyAccountTypeApp}
	for _, tc := range []struct {
		name    string
		proxied bool
		url     string
		status  int
		wantErr bool
	}{
		{name: "caller", url: "http://vega/resources/cursors/c%2F1", status: http.StatusNoContent},
		{name: "proxy", proxied: true, url: "http://vega/proxy/resources/cursors/c%2F1", status: http.StatusNoContent},
		{name: "already gone", url: "http://vega/resources/cursors/c%2F1", status: http.StatusNotFound},
		{name: "refused", url: "http://vega/resources/cursors/c%2F1", status: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
			access := &vegaBackendAccess{baseUrl: "http://vega", httpClient: httpClient}
			ctx := resourceReadTestContext(t)
			if tc.proxied {
				ctx = interfaces.WithProxyAccount(ctx, proxy)
			}
			httpClient.EXPECT().DeleteNoUnmarshal(gomock.Any(), tc.url, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, headers map[string]string) (int, []byte, error) {
					assert.Equal(t, "user-42", headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
					if tc.proxied {
						assert.Equal(t, proxy.ID, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
					} else {
						assert.Empty(t, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
					}
					return tc.status, nil, nil
				})
			err := access.CloseResourceDataCursor(ctx, "c/1", tc.proxied)
			if tc.wantErr {
				var dependencyErr *interfaces.DependencyError
				require.ErrorAs(t, err, &dependencyErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// asIdentity is a read identity that sends fixed headers and records the span
// it was built under.
func asIdentity(proxy bool, built *trace.SpanContext) interfaces.VegaIdentity {
	return interfaces.VegaIdentity{Proxy: proxy, Headers: func(ctx context.Context) (map[string]string, error) {
		if built != nil {
			*built = trace.SpanContextFromContext(ctx)
		}
		return map[string]string{"x-as": "explicit"}, nil
	}}
}

// The ...As reads go out exactly as the identity they are given, on the route
// it names, and nothing from ctx is added to them.
func TestResourceReadsAsGivenIdentity(t *testing.T) {
	for _, proxy := range []bool{false, true} {
		base := "http://vega/resources"
		if proxy {
			base = "http://vega/proxy/resources"
		}
		t.Run(base, func(t *testing.T) {
			client := rmock.NewMockHTTPClient(gomock.NewController(t))
			access := &vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}
			ctx := context.Background()
			onlyAs := func(headers map[string]string) {
				assert.Equal(t, "explicit", headers["x-as"])
				assert.Empty(t, headers[interfaces.HTTP_HEADER_ACCOUNT_ID])
				assert.Empty(t, headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID])
			}

			client.EXPECT().GetNoUnmarshal(gomock.Any(), base+"/r%2F1/schema", url.Values{"operation": {"view_detail"}}, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, _ url.Values, headers map[string]string) (int, []byte, error) {
					onlyAs(headers)
					return http.StatusOK, []byte(`{"schema_definition":[{"name":"a"}],"effective_permissions":{"a":"read"}}`), nil
				})
			var schema struct {
				SchemaDefinition []map[string]any  `json:"schema_definition"`
				Permissions      map[string]string `json:"effective_permissions"`
			}
			require.NoError(t, access.GetResourceSchemaAs(ctx, "r/1", "view_detail", asIdentity(proxy, nil), &schema))
			assert.Equal(t, []map[string]any{{"name": "a"}}, schema.SchemaDefinition)
			assert.Equal(t, map[string]string{"a": "read"}, schema.Permissions)

			client.EXPECT().PostNoUnmarshal(gomock.Any(), base+"/r%2F1/data", gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
					onlyAs(headers)
					assert.Equal(t, http.MethodGet, headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE])
					return http.StatusOK, []byte(`{"entries":[{"id":1}],"total_count":1}`), nil
				})
			response, err := access.QueryResourceDataAs(ctx, "r/1", &interfaces.ResourceDataQueryParams{
				Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle},
			}, asIdentity(proxy, nil))
			require.NoError(t, err)
			assert.Len(t, response.Entries, 1)

			for _, status := range []int{http.StatusNoContent, http.StatusOK, http.StatusNotFound} {
				client.EXPECT().DeleteNoUnmarshal(gomock.Any(), base+"/cursors/c%2F1", gomock.Any()).
					DoAndReturn(func(_ context.Context, _ string, headers map[string]string) (int, []byte, error) {
						onlyAs(headers)
						return status, nil, nil
					})
				require.NoError(t, access.CloseResourceDataCursorAs(ctx, "c/1", asIdentity(proxy, nil)), status)
			}
		})
	}
}

// The ...As reads hand failures back unmapped: Vega's refusal with its status
// and body kept out of the error text, a request that got no answer wrapping
// its cause, and an identity that cannot be built exactly as it failed.
func TestResourceReadsAsReturnFailuresUnmapped(t *testing.T) {
	params := &interfaces.ResourceDataQueryParams{Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle}}
	reads := map[string]func(*vegaBackendAccess, *rmock.MockHTTPClient, interfaces.VegaIdentity, int, []byte, error) error{
		"schema": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, as interfaces.VegaIdentity, status int, body []byte, err error) error {
			client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, err).MaxTimes(1)
			var schema map[string]any
			return access.GetResourceSchemaAs(context.Background(), "r1", "view_detail", as, &schema)
		},
		"data": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, as interfaces.VegaIdentity, status int, body []byte, err error) error {
			client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, err).MaxTimes(1)
			_, readErr := access.QueryResourceDataAs(context.Background(), "r1", params, as)
			return readErr
		},
		"cursor": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, as interfaces.VegaIdentity, status int, body []byte, err error) error {
			client.EXPECT().DeleteNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any()).Return(status, body, err).MaxTimes(1)
			return access.CloseResourceDataCursorAs(context.Background(), "c1", as)
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			newAccess := func() (*vegaBackendAccess, *rmock.MockHTTPClient) {
				client := rmock.NewMockHTTPClient(gomock.NewController(t))
				return &vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}, client
			}

			access, client := newAccess()
			body := []byte(`{"error_code":"VegaBackend.Conflict","error_details":"secret detail"}`)
			err := read(access, client, asIdentity(false, nil), http.StatusConflict, body, nil)
			var refusal *interfaces.VegaRefusal
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, http.StatusConflict, refusal.StatusCode)
			assert.Equal(t, body, refusal.Body)
			assert.EqualError(t, err, "vega answered HTTP 409")

			access, client = newAccess()
			err = read(access, client, asIdentity(false, nil), 0, nil, context.DeadlineExceeded)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.EqualError(t, err, context.DeadlineExceeded.Error())

			access, client = newAccess()
			noIdentity := errors.New("no identity")
			err = read(access, client, interfaces.VegaIdentity{Headers: func(context.Context) (map[string]string, error) {
				return nil, noIdentity
			}}, http.StatusOK, nil, nil)
			require.Same(t, noIdentity, err)
		})
	}
}

// An identity's headers are built inside the read's own client span, so trace
// headers derived from them name that span as the parent.
func TestResourceReadAsBuildsHeadersInsideItsSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	originalProvider := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(originalProvider)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	client := rmock.NewMockHTTPClient(gomock.NewController(t))
	client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusOK, []byte(`{"entries":[]}`), nil)
	access := &vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}
	var built trace.SpanContext
	_, err := access.QueryResourceDataAs(context.Background(), "r1", &interfaces.ResourceDataQueryParams{
		Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle},
	}, asIdentity(false, &built))
	require.NoError(t, err)
	spans := recorder.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, spans[0].SpanContext().SpanID(), built.SpanID())
}

// A read whose answer broke off after Vega sent its status (a body cut short,
// a timeout while reading it) keeps that status on its DependencyError, and the
// network cause stays out of the error text.
func TestResourceReadsKeepStatusOfBrokenAnswer(t *testing.T) {
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-1", Type: interfaces.ACCESSOR_TYPE_USER})
	params := &interfaces.ResourceDataQueryParams{Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle}}
	reads := map[string]func(*vegaBackendAccess, *rmock.MockHTTPClient, error) error{
		"get_resource_schema": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, cause error) error {
			client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusOK, nil, cause)
			_, err := access.GetResourceSchema(ctx, "r1", interfaces.OPERATION_TYPE_VIEW_DETAIL, false)
			return err
		},
		"resource_data": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, cause error) error {
			client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusOK, nil, cause)
			_, err := access.QueryResourceData(ctx, "r1", params, false)
			return err
		},
		"resource_cursor": func(access *vegaBackendAccess, client *rmock.MockHTTPClient, cause error) error {
			client.EXPECT().DeleteNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusOK, nil, cause)
			return access.CloseResourceDataCursor(ctx, "c1", false)
		},
	}
	causes := map[interfaces.DependencyErrorKind]error{
		interfaces.DependencyUnavailable: fmt.Errorf("read body from 10.0.0.1: %w", io.ErrUnexpectedEOF),
		interfaces.DependencyTimeout:     fmt.Errorf("read body from 10.0.0.1: %w", context.DeadlineExceeded),
	}
	for operation, read := range reads {
		for kind, cause := range causes {
			t.Run(operation+"/"+string(kind), func(t *testing.T) {
				client := rmock.NewMockHTTPClient(gomock.NewController(t))
				err := read(&vegaBackendAccess{httpClient: client, baseUrl: "http://vega"}, client, cause)

				var dependencyErr *interfaces.DependencyError
				require.ErrorAs(t, err, &dependencyErr)
				assert.Equal(t, interfaces.DependencyError{Dependency: "vega", Operation: operation, Kind: kind, HTTPStatus: http.StatusOK}, *dependencyErr)
				assert.NotContains(t, err.Error(), "10.0.0.1")
			})
		}
	}
}

// cannedVega answers every request with one reply and records what was sent.
type cannedVega struct {
	rest.HTTPClient
	status int
	body   string
	err    error
	sent   string
}

func (c *cannedVega) reply(method, rawURL string, headers map[string]string) (int, []byte, error) {
	if override := headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE]; override != "" {
		method += " as " + override
	}
	c.sent = method + " " + rawURL + " by " + headers[interfaces.HTTP_HEADER_ACCOUNT_ID]
	return c.status, []byte(c.body), c.err
}

func (c *cannedVega) GetNoUnmarshal(_ context.Context, rawURL string, query url.Values, headers map[string]string) (int, []byte, error) {
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	return c.reply(http.MethodGet, rawURL, headers)
}

func (c *cannedVega) PostNoUnmarshal(_ context.Context, rawURL string, headers map[string]string, _ any) (int, []byte, error) {
	return c.reply(http.MethodPost, rawURL, headers)
}

func (c *cannedVega) PutNoUnmarshal(_ context.Context, rawURL string, headers map[string]string, _ any) (int, []byte, error) {
	return c.reply(http.MethodPut, rawURL, headers)
}

func (c *cannedVega) DeleteNoUnmarshal(_ context.Context, rawURL string, headers map[string]string) (int, []byte, error) {
	return c.reply(http.MethodDelete, rawURL, headers)
}

// TestCatalogAndDocumentCallsKeepTheirContract pins what the catalog, resource
// and dataset document methods send and the errors they hand back.
func TestCatalogAndDocumentCallsKeepTheirContract(t *testing.T) {
	data := "http://vega/resources/ds-1/data"
	for _, c := range []struct {
		name    string // the operation its errors name
		sent    string
		done    int  // the status Vega answers success with
		decodes bool // fails on an answer that is not JSON
		missing bool // takes a 404 as nothing there
		call    func(*vegaBackendAccess, context.Context) (any, error)
	}{
		{"GetCatalogByID", "GET http://vega/catalogs/c%2F1", http.StatusOK, true, true,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return a.GetCatalogByID(ctx, "c/1") }},
		{"CreateCatalog", "POST http://vega/catalogs", http.StatusCreated, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return a.CreateCatalog(ctx, &interfaces.CatalogRequest{Name: "c"})
			}},
		{"ListLogicalCatalogs", "GET http://vega/catalogs?limit=-1&type=logical", http.StatusOK, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return a.ListLogicalCatalogs(ctx) }},
		{"DeleteCatalog", "DELETE http://vega/catalogs/c%2F1", http.StatusNoContent, false, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return nil, a.DeleteCatalog(ctx, "c/1") }},
		{"ListDatasets", "GET http://vega/resources?category=dataset&limit=-1", http.StatusOK, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return a.ListDatasets(ctx) }},
		{"GetResourceByID", "GET http://vega/resources/r1", http.StatusOK, true, true,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return a.GetResourceByID(ctx, "r1") }},
		{"GetResourcesByIDs", "GET http://vega/resources/r1,r2?ignore_missing=true", http.StatusOK, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return a.GetResourcesByIDs(ctx, []string{"r1", "r2"}, false)
			}},
		{"HasResourceNamed", "GET http://vega/resources?catalog_id=c1&limit=-1&name=orders", http.StatusOK, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return a.HasResourceNamed(ctx, "c1", "orders")
			}},
		{"CreateResource", "POST http://vega/resources", http.StatusCreated, true, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return nil, a.CreateResource(ctx, &interfaces.VegaResource{Name: "r"})
			}},
		{"DeleteResource", "DELETE http://vega/resources/r1", http.StatusNoContent, false, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) { return nil, a.DeleteResource(ctx, "r1") }},
		{"DeleteDatasetDocumentByID", "DELETE " + data + "/d1", http.StatusNoContent, false, true,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return nil, a.DeleteDatasetDocumentByID(ctx, "ds-1", "d1", false)
			}},
		{"DeleteDatasetDocumentByID", "DELETE " + data + "/d1,d2?ignore_missing=true", http.StatusNoContent, false, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return nil, a.DeleteDatasetDocumentsByIDs(ctx, "ds-1", []string{"d1", "d2"}, false)
			}},
		{"DeleteDatasetDocumentsByQuery", "POST as DELETE " + data, http.StatusNoContent, false, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return nil, a.DeleteDatasetDocumentsByQuery(ctx, "ds-1", map[string]any{"field": "id"}, false)
			}},
		{"WriteDatasetDocument", "PUT " + data + "/d1", http.StatusOK, false, false,
			func(a *vegaBackendAccess, ctx context.Context) (any, error) {
				return nil, a.WriteDatasetDocument(ctx, "ds-1", "d1", map[string]any{"id": "d1"}, false)
			}},
	} {
		t.Run(c.sent, func(t *testing.T) {
			var sent string
			ask := func(status int, body string, failure error) (any, error) {
				vega := &cannedVega{status: status, body: body, err: failure}
				defer func() { sent = vega.sent }()
				return c.call(&vegaBackendAccess{httpClient: vega, baseUrl: "http://vega"}, resourceReadTestContext(t))
			}

			_, err := ask(c.done, `{}`, nil)
			require.NoError(t, err)
			assert.Equal(t, c.sent+" by user-42", sent)
			_, err = ask(http.StatusOK, `{}`, nil)
			require.NoError(t, err)

			_, err = ask(0, "", errors.New("dial tcp 10.0.0.1:443: connection refused"))
			assert.EqualError(t, err, "vega dependency request failed")

			_, err = ask(http.StatusForbidden, `{"error_details":"secret"}`, nil)
			assert.EqualError(t, err, c.name+" returned HTTP 403")
			assert.True(t, interfaces.IsVegaForbidden(err))

			got, err := ask(http.StatusNotFound, "not-json", nil)
			if c.missing {
				require.NoError(t, err)
				assert.Nil(t, got)
			} else {
				assert.EqualError(t, err, c.name+" returned HTTP 404")
			}

			_, err = ask(http.StatusOK, "not-json", nil)
			if c.decodes {
				assert.ErrorContains(t, err, "failed to unmarshal "+c.name+" response")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetCatalogByIDReadsCatalogEnvelope(t *testing.T) {
	mockClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	mockClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/catalogs/catalog-1", gomock.Any(), gomock.Any()).
		Return(http.StatusOK, []byte(`{"entries":[{"id":"catalog-1","connector_type":"mysql","enabled":true}]}`), nil)
	access := &vegaBackendAccess{httpClient: mockClient, baseUrl: "http://vega"}
	catalog, err := access.GetCatalogByID(resourceReadTestContext(t), "catalog-1")
	require.NoError(t, err)
	require.NotNil(t, catalog)
	assert.Equal(t, "catalog-1", catalog.ID)
	assert.Equal(t, "mysql", catalog.ConnectorType)
	assert.True(t, catalog.Enabled)
}

// Vega finds every name that contains the one asked for.
func TestHasResourceNamedComparesWholeNames(t *testing.T) {
	for body, want := range map[string]bool{
		`{"entries":[{"name":"orders_2025"},{"name":"old orders"}],"total_count":2}`: false,
		`{"entries":[{"name":"orders_2025"},{"name":"orders"}],"total_count":2}`:     true,
		`{"entries":[],"total_count":0}`:                                             false,
	} {
		access := &vegaBackendAccess{httpClient: &cannedVega{status: http.StatusOK, body: body}, baseUrl: "http://vega"}
		got, err := access.HasResourceNamed(resourceReadTestContext(t), "c1", "orders")
		require.NoError(t, err)
		assert.Equal(t, want, got, body)
	}
}

// Vega answers a read by ID with a list, also for a single catalog.
func TestGetCatalogByIDReadsTheCatalogInTheList(t *testing.T) {
	access := &vegaBackendAccess{httpClient: &cannedVega{status: http.StatusOK,
		body: `{"entries":[{"id":"c1","name":"Purchasing","type":"logical","enabled":true,"built_in":true}]}`}, baseUrl: "http://vega"}
	catalog, err := access.GetCatalogByID(resourceReadTestContext(t), "c1")
	require.NoError(t, err)
	assert.Equal(t, &interfaces.Catalog{ID: "c1", Name: "Purchasing", Type: interfaces.CatalogTypeLogical, Enabled: true, Builtin: true}, catalog)

	access.httpClient = &cannedVega{status: http.StatusOK, body: `{"entries":[]}`}
	catalog, err = access.GetCatalogByID(resourceReadTestContext(t), "c1")
	require.NoError(t, err)
	assert.Nil(t, catalog)
}

// The caller of a write reads why Vega refused it; the error's own text stays free of Vega's answer.
func TestVegaRefusalKeepsItsDetails(t *testing.T) {
	for body, want := range map[string]string{
		`{"error_code":"VegaBackend.Resource.X","error_details":"duplicate display name"}`: "duplicate display name",
		`{"error_details":{"field":"amount"}}`:                                             `{"field":"amount"}`,
		`{"error_details":""}`:                                                             "",
		`not JSON`:                                                                         "",
	} {
		access := &vegaBackendAccess{httpClient: &cannedVega{status: http.StatusBadRequest, body: body}, baseUrl: "http://vega"}
		err := access.CreateResource(resourceReadTestContext(t), &interfaces.VegaResource{ID: "r1"})
		var refusal *interfaces.VegaStatusError
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, want, refusal.Details, body)
		assert.Equal(t, "CreateResource returned HTTP 400", err.Error())
	}
}
