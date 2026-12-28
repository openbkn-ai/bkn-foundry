package vega_backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	rmock "github.com/openbkn-ai/bkn-foundry/comm-go/rest/mock"
	"github.com/smartystreets/goconvey/convey"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/mock/gomock"

	bknvega "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/vega_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// newTestAccess reads through bkn-backend's own Vega client sending to
// httpClient.
func newTestAccess(httpClient rest.HTTPClient) *vegaBackendAccess {
	return &vegaBackendAccess{vega: bknvega.New("http://vega", httpClient)}
}

func TestVegaBackendAccessBuildProxyHeadersPropagatesDualPrincipalAndTraceContext(t *testing.T) {
	convey.Convey("buildProxyHeaders includes caller, proxy, and trace headers", t, func() {
		traceID := trace.TraceID{0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65}
		spanID := trace.SpanID{0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77}
		spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     spanID,
			TraceFlags: trace.FlagsSampled,
			Remote:     true,
		})
		ctx := trace.ContextWithSpanContext(context.Background(), spanCtx)
		ctx = trustedResourceProxyContext(ctx, "resource-1")
		ctx = common.SetTraceContextToCtx(ctx, common.TraceContext{
			RequestID: "req_01JZVALIDREQUESTID000000016",
			Baggage: map[string]string{
				"bkn.account.type": "user",
				"bkn.account.id":   "user-1",
			},
		})

		access := &vegaBackendAccess{}
		headers, err := access.buildProxyHeaders(ctx, "resource-1", interfaces.PermissionOperationQueryData)

		convey.So(err, convey.ShouldBeNil)
		convey.So(headers[interfaces.CONTENT_TYPE_NAME], convey.ShouldEqual, interfaces.CONTENT_TYPE_JSON)
		convey.So(headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID], convey.ShouldEqual, "proxy-1")
		convey.So(headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE], convey.ShouldEqual, "app")
		convey.So(headers[interfaces.HTTP_HEADER_ACCOUNT_ID], convey.ShouldEqual, "user-1")
		convey.So(headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE], convey.ShouldEqual, "user")
		for _, name := range []string{
			interfaces.HTTPHeaderBKNKnowledgeID, interfaces.HTTPHeaderBKNChildType, interfaces.HTTPHeaderBKNChildID,
			interfaces.HTTPHeaderBKNProxyVersion, interfaces.HTTPHeaderBKNTargetType, interfaces.HTTPHeaderBKNTargetID,
			interfaces.HTTPHeaderBKNOperation, interfaces.HTTPHeaderBKNExecutionID,
		} {
			_, exists := headers[name]
			convey.So(exists, convey.ShouldBeFalse)
		}
		convey.So(headers[common.HeaderBKNRequestID], convey.ShouldEqual, "req_01JZVALIDREQUESTID000000016")
		convey.So(headers[common.HeaderLegacyRequestID], convey.ShouldEqual, "req_01JZVALIDREQUESTID000000016")
		convey.So(headers[common.HeaderTraceparent], convey.ShouldEqual, "00-50515253545556575859606162636465-7071727374757677-01")
		convey.So(headers[common.HeaderBaggage], convey.ShouldEqual, "bkn.account.type=user")
	})
}

func TestVegaBackendAccessQueryResourceDataUsesLocalClientSpan(t *testing.T) {
	convey.Convey("QueryResourceData changes outbound parent span id while preserving trace id", t, func() {
		originalProvider := otel.GetTracerProvider()
		tp := sdktrace.NewTracerProvider()
		otel.SetTracerProvider(tp)
		defer func() {
			otel.SetTracerProvider(originalProvider)
			_ = tp.Shutdown(context.Background())
		}()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)

		traceID := trace.TraceID{0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65}
		upstreamSpanID := trace.SpanID{0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77}
		spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     upstreamSpanID,
			TraceFlags: trace.FlagsSampled,
			Remote:     true,
		})
		ctx := trace.ContextWithSpanContext(context.Background(), spanCtx)
		ctx = trustedResourceProxyContext(ctx, "resource-1")
		ctx = common.SetTraceContextToCtx(ctx, common.TraceContext{
			RequestID: "req_01JZVALIDREQUESTID000000017",
		})

		var outboundTraceparent string
		mockHTTPClient.EXPECT().
			PostNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/data", gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, headers map[string]string, _ any) (int, []byte, error) {
				outboundTraceparent = headers[common.HeaderTraceparent]
				return http.StatusOK, []byte(`{"entries":[]}`), nil
			})

		access := newTestAccess(mockHTTPClient)
		response, err := access.QueryResourceData(ctx, "resource-1", &interfaces.ResourceDataQueryParams{})
		convey.So(err, convey.ShouldBeNil)
		convey.So(response.Entries, convey.ShouldBeEmpty)
		convey.So(response.Paging, convey.ShouldBeNil)
		convey.So(outboundTraceparent, convey.ShouldNotBeEmpty)
		match := regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-01$`).FindStringSubmatch(outboundTraceparent)
		convey.So(match, convey.ShouldHaveLength, 3)
		convey.So(match[1], convey.ShouldEqual, traceID.String())
		convey.So(match[2], convey.ShouldNotEqual, upstreamSpanID.String())
		convey.So(strings.Contains(outboundTraceparent, upstreamSpanID.String()), convey.ShouldBeFalse)
	})
}

func TestNormalizeResourceDataQueryParams(t *testing.T) {
	convey.Convey("normalizeResourceDataQueryParams defaults to single paging", t, func() {
		input := &interfaces.ResourceDataQueryParams{}
		got := normalizeResourceDataQueryParams(input)
		convey.So(got.Paging.Mode, convey.ShouldEqual, interfaces.ResourceDataPagingModeSingle)
		convey.So(input.Paging.Mode, convey.ShouldBeEmpty)
	})

	convey.Convey("normalizeResourceDataQueryParams keeps explicit paging", t, func() {
		got := normalizeResourceDataQueryParams(&interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{
				Mode:  "single",
				Limit: 50,
			},
		})
		convey.So(got.Paging.Limit, convey.ShouldEqual, 50)
	})
}

func TestVegaBackendAccessRejectsMissingOrMismatchedProxyContextBeforeIO(t *testing.T) {
	access := newTestAccess(nil)
	if _, err := access.QueryResourceData(context.Background(), "resource-1", nil); err == nil {
		t.Fatal("expected missing proxy context to fail")
	}
	ctx := trustedResourceProxyContext(context.Background(), "resource-2")
	if _, err := access.QueryResourceData(ctx, "resource-1", nil); err == nil {
		t.Fatal("expected unbound resource to fail")
	}
}

func TestVegaBackendAccessClosesResourceCursorAsOriginalCaller(t *testing.T) {
	ctrl := gomock.NewController(t)
	httpClient := rmock.NewMockHTTPClient(ctrl)
	access := newTestAccess(httpClient)
	ctx := trustedResourceProxyContext(t.Context(), "resource-1")
	proxy, _ := interfaces.TrustedProxyContextFromContext(ctx)
	proxy.ProxyVersion = 0
	proxy.Binding = interfaces.TrustedProxyBinding{}
	httpClient.EXPECT().DeleteNoUnmarshal(gomock.Any(), "http://vega/resources/cursors/vega-cursor", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, headers map[string]string) (int, []byte, error) {
			if headers[interfaces.HTTP_HEADER_ACCOUNT_ID] != "user-1" ||
				headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE] != "user" ||
				headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID] != "" ||
				headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE] != "" {
				t.Fatalf("unexpected cursor owner headers: %#v", headers)
			}
			return http.StatusNoContent, nil, nil
		})
	if err := access.CloseResourceDataCursor(ctx, "vega-cursor"); err != nil {
		t.Fatal(err)
	}
}

func TestVegaBackendAccessGetResourceSchemaUsesViewDetailProxyEndpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	httpClient := rmock.NewMockHTTPClient(ctrl)
	httpClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/schema", url.Values{"operation": []string{interfaces.PermissionOperationViewDetail}}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, _ any, headers map[string]string) (int, []byte, error) {
			if headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID] != "proxy-1" {
				t.Fatalf("unexpected schema proxy headers: %#v", headers)
			}
			return http.StatusOK, []byte(`{"schema_definition":[{"name":"id","type":"string"}]}`), nil
		})
	access := newTestAccess(httpClient)
	ctx := trustedResourceProxyContext(context.Background(), "resource-1")
	trusted, _ := interfaces.TrustedProxyContextFromContext(ctx)
	trusted.Binding.Operation = interfaces.PermissionOperationViewDetail

	got, err := access.GetResourceSchema(ctx, "resource-1")
	if err != nil || len(got.SchemaDefinition) != 1 {
		t.Fatalf("GetResourceSchema() = %#v, %v", got, err)
	}
}

func TestVegaBackendAccessQueryResourceDataPreservesLargeIntegers(t *testing.T) {
	convey.Convey("QueryResourceData preserves dynamic JSON number literals", t, func() {
		mockCtrl := gomock.NewController(t)
		mockHTTPClient := rmock.NewMockHTTPClient(mockCtrl)
		mockHTTPClient.EXPECT().
			PostNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/data", gomock.Any(), gomock.Any()).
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
				"total_count":1,
				"paging":{"next_cursor":"vega-cursor","expires_at_sec":12345}
			}`), nil)

		access := newTestAccess(mockHTTPClient)
		response, err := access.QueryResourceData(trustedResourceProxyContext(context.Background(), "resource-1"),
			"resource-1", &interfaces.ResourceDataQueryParams{})
		convey.So(err, convey.ShouldBeNil)
		convey.So(response.Entries, convey.ShouldHaveLength, 1)
		convey.So(response.TotalCount, convey.ShouldNotBeNil)
		convey.So(*response.TotalCount, convey.ShouldEqual, int64(1))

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
			convey.So(ok, convey.ShouldBeTrue)
			convey.So(number.String(), convey.ShouldEqual, literal)
		}
		convey.So(response.Entries[0]["text"], convey.ShouldEqual, "00123")
		convey.So(response.Entries[0]["flag"], convey.ShouldEqual, true)
		convey.So(response.Entries[0]["nothing"], convey.ShouldBeNil)
		nested, ok := response.Entries[0]["nested"].(map[string]any)
		convey.So(ok, convey.ShouldBeTrue)
		convey.So(nested["uint64_max"], convey.ShouldResemble, json.Number("18446744073709551615"))
		convey.So(response.SearchAfter, convey.ShouldBeEmpty)
		convey.So(response.Paging, convey.ShouldNotBeNil)
		convey.So(response.Paging.NextCursor, convey.ShouldNotBeNil)
		convey.So(*response.Paging.NextCursor, convey.ShouldEqual, "vega-cursor")
		convey.So(response.Paging.ExpiresAtSec, convey.ShouldNotBeNil)
		convey.So(*response.Paging.ExpiresAtSec, convey.ShouldEqual, int64(12345))

		wire, err := jsoncodec.Marshal(response)
		convey.So(err, convey.ShouldBeNil)
		for _, literal := range expected {
			convey.So(strings.Contains(string(wire), literal), convey.ShouldBeTrue)
		}
		convey.So(strings.Contains(string(wire), "e+"), convey.ShouldBeFalse)
	})
}

func TestVegaBackendAccessQueryResourceDataErrorDetails(t *testing.T) {
	t.Run("preserves known query validation guidance", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		httpClient := rmock.NewMockHTTPClient(ctrl)
		httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(http.StatusBadRequest, []byte(`{"error_code":"VegaBackend.Resource.InvalidParameter","description":"invalid parameter","error_details":"re-save the resource configuration and rebuild the local index"}`), nil)
		access := newTestAccess(httpClient)

		_, err := access.QueryResourceData(trustedResourceProxyContext(context.Background(), "resource-1"),
			"resource-1", &interfaces.ResourceDataQueryParams{})

		downstream, ok := interfaces.AsVegaDownstreamError(err)
		if !ok {
			t.Fatalf("expected VegaDownstreamError, got %T", err)
		}
		if got := downstream.ClientMessage(); !strings.Contains(got, "re-save the resource configuration") {
			t.Fatalf("actionable query guidance was lost: %q", got)
		}
	})

	t.Run("preserves keyword limit parameters through the proxy", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		httpClient := rmock.NewMockHTTPClient(ctrl)
		httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusBadRequest, []byte(`{"error_code":"VegaBackend.Resource.QueryValueExceedsKeywordLimit","metadata":{"field":"status","limit":256}}`), nil)
		access := newTestAccess(httpClient)
		result, err := access.QueryResourceData(trustedResourceProxyContext(context.Background(), "resource-1"), "resource-1", &interfaces.ResourceDataQueryParams{})
		downstream, ok := interfaces.AsVegaDownstreamError(err)
		if result != nil || !ok || downstream.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected a typed 400 and no result, got %v, %v", result, err)
		}
		metadata := downstream.ClientMetadata()
		if metadata["field"] != "status" || metadata["limit"] != float64(256) || !strings.Contains(downstream.ClientMessage(), "256") {
			t.Fatalf("keyword limit parameters lost: %v", downstream)
		}
	})

	t.Run("redacts other proxy response bodies", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		httpClient := rmock.NewMockHTTPClient(ctrl)
		httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(http.StatusForbidden, []byte(`{"error_code":"VegaBackend.Resource.Forbidden","error_details":"catalog catalog-secret"}`), nil)
		access := newTestAccess(httpClient)

		_, err := access.QueryResourceData(trustedResourceProxyContext(context.Background(), "resource-1"),
			"resource-1", &interfaces.ResourceDataQueryParams{})

		downstream, ok := interfaces.AsVegaDownstreamError(err)
		if !ok {
			t.Fatalf("expected VegaDownstreamError, got %T", err)
		}
		if downstream.ClientMessage() != "" || strings.Contains(downstream.Error(), "catalog-secret") {
			t.Fatalf("restricted response body was exposed: %v", downstream)
		}
	})
}

func TestVegaBackendAccessQueryResourceDataCursorInUse(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		status              int
	}{
		{name: "busy cursor", code: "VegaBackend.Query.CursorInUse", message: "cursor is in use, please retry later", status: http.StatusConflict},
		{name: "ordinary conflict", code: "VegaBackend.Catalog.Disabled", status: http.StatusConflict},
		{name: "unexpected status", code: "VegaBackend.Query.CursorInUse", status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
			body := fmt.Appendf(nil, `{"error_code":%q,"description":"private-catalog","error_details":"private-token","metadata":{"cursor":"private-token"}}`, tc.code)
			httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.status, body, nil)
			access := newTestAccess(httpClient)
			_, err := access.QueryResourceData(trustedResourceProxyContext(t.Context(), "resource-1"), "resource-1",
				&interfaces.ResourceDataQueryParams{Paging: interfaces.ResourceDataPagingRequest{Cursor: "opaque"}})
			downstream, ok := interfaces.AsVegaDownstreamError(err)
			if !ok || downstream.StatusCode != tc.status || downstream.ClientMessage() != tc.message {
				t.Fatalf("downstream = %#v, err = %v", downstream, err)
			}
			if strings.Contains(downstream.Error(), "private-") || downstream.Metadata != nil {
				t.Fatalf("the downstream body leaked: %#v", downstream)
			}
			if metadata := downstream.ClientMetadata(); metadata != nil {
				t.Fatalf("public metadata = %v", metadata)
			}
			if tc.message != "" && downstream.ErrorCode != tc.code || tc.message == "" && downstream.ErrorCode != "" {
				t.Fatalf("downstream code = %q", downstream.ErrorCode)
			}
		})
	}
}

func trustedResourceProxyContext(ctx context.Context, resourceID string) context.Context {
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "user-1", Type: "user"})
	return interfaces.WithTrustedProxyContext(ctx, &interfaces.TrustedProxyContext{
		Caller:                interfaces.AccountInfo{ID: "user-1", Type: "user"},
		Proxy:                 interfaces.AccountInfo{ID: "proxy-1", Type: interfaces.ProxyAccountTypeApp},
		ProxyVersion:          3,
		PublishedModelVersion: "model-v1",
		Binding: interfaces.TrustedProxyBinding{
			KNID:       "kn-1",
			ChildType:  interfaces.PermissionResourceTypeObjectType,
			ChildID:    "ot-1",
			TargetType: interfaces.ProxyTargetTypeResource,
			TargetID:   resourceID,
			Operation:  interfaces.PermissionOperationQueryData,
		},
	})
}

func TestResourceQueryCursorContinuationEncoding(t *testing.T) {
	continuation := normalizeResourceDataQueryParams(&interfaces.ResourceDataQueryParams{
		Paging: interfaces.ResourceDataPagingRequest{Cursor: "opaque-token"},
	})
	body, err := jsoncodec.MarshalString(continuation)
	if err != nil || body != `{"paging":{"cursor":"opaque-token"}}` {
		t.Fatalf("cursor continuation included fields other than paging.cursor: %s, %v", body, err)
	}
}

func TestQueryResourceDataDecodesSortStatusAndWarnings(t *testing.T) {
	const warning = "The API resource uses its configured order."
	for _, tc := range []struct {
		name       string
		sortField  string
		wantSorted bool
	}{
		{name: "unreported"},
		{name: "false", sortField: `,"is_sorted":false`},
		{name: "true", sortField: `,"is_sorted":true`, wantSorted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := rmock.NewMockHTTPClient(gomock.NewController(t))
			client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(http.StatusOK, fmt.Appendf(nil, `{"entries":[],"warnings":[%q]%s}`, warning, tc.sortField), nil)

			access := newTestAccess(client)
			result, err := access.QueryResourceData(trustedResourceProxyContext(t.Context(), "resource-1"), "resource-1", nil)
			if err != nil || result == nil || result.IsSorted != tc.wantSorted ||
				len(result.Warnings) != 1 || result.Warnings[0] != warning {
				t.Fatalf("resource result = %#v, error = %v", result, err)
			}
		})
	}
}

func TestQueryResourceDataLocalIndexContract(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		t.Run(fmt.Sprint(ignore), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := rmock.NewMockHTTPClient(ctrl)
			params := &interfaces.ResourceDataQueryParams{}
			if err := json.Unmarshal(fmt.Appendf(nil, `{"ignore_local_index":%t}`, ignore), params); err != nil {
				t.Fatal(err)
			}
			client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _ string, _ map[string]string, request any) (int, []byte, error) {
					encoded, err := json.Marshal(request)
					if err != nil {
						t.Fatal(err)
					}
					var sent map[string]any
					if err := json.Unmarshal(encoded, &sent); err != nil {
						t.Fatal(err)
					}
					if sent["ignore_local_index"] != ignore {
						t.Errorf("ignore_local_index = %v, want %v", sent["ignore_local_index"], ignore)
					}
					return http.StatusOK, []byte(`{"entries":[],"query_source":"local_index"}`), nil
				})
			result, err := newTestAccess(client).QueryResourceData(
				trustedResourceProxyContext(context.Background(), "resource-1"), "resource-1", params)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var received map[string]any
			if err := json.Unmarshal(encoded, &received); err != nil {
				t.Fatal(err)
			}
			if received["query_source"] != "local_index" {
				t.Errorf("query_source lost: %s", encoded)
			}
		})
	}
}

// Vega refusing a read becomes a VegaDownstreamError that carries none of its
// body, a read that got no answer keeps its cause for the caller's errors.Is,
// and a cursor already gone is nothing to release.
func TestVegaBackendAccessMapsReadFailures(t *testing.T) {
	ctx := trustedResourceProxyContext(t.Context(), "resource-1")
	schemaCtx := trustedResourceProxyContext(t.Context(), "resource-1")
	trusted, _ := interfaces.TrustedProxyContextFromContext(schemaCtx)
	trusted.Binding.Operation = interfaces.PermissionOperationViewDetail

	client := rmock.NewMockHTTPClient(gomock.NewController(t))
	access := newTestAccess(client)
	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusNotFound, []byte(`{"error_details":"catalog-secret"}`), nil)
	_, err := access.GetResourceSchema(schemaCtx, "resource-1")
	downstream, ok := interfaces.AsVegaDownstreamError(err)
	if !ok || downstream.StatusCode != http.StatusNotFound || strings.Contains(err.Error(), "catalog-secret") {
		t.Fatalf("schema refusal = %#v", err)
	}

	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(0, nil, context.DeadlineExceeded)
	if _, err := access.GetResourceSchema(schemaCtx, "resource-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("schema transport failure = %v", err)
	}
	client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(0, nil, context.DeadlineExceeded)
	_, err = access.QueryResourceData(ctx, "resource-1", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("data transport failure = %v", err)
	}
	if _, ok := interfaces.AsVegaDownstreamError(err); ok {
		t.Fatalf("a read that got no answer is not a Vega refusal: %v", err)
	}

	for status, wantErr := range map[int]bool{http.StatusNoContent: false, http.StatusNotFound: false, http.StatusInternalServerError: true} {
		client.EXPECT().DeleteNoUnmarshal(gomock.Any(), "http://vega/resources/cursors/c1", gomock.Any()).Return(status, nil, nil)
		if err := access.CloseResourceDataCursor(ctx, "c1"); (err != nil) != wantErr {
			t.Fatalf("close cursor HTTP %d = %v", status, err)
		}
	}
}

// Vega answering 200 with a body that is not JSON is neither an HTTP error, a
// context failure nor a Vega refusal, the three things query callers check
// before falling back to their own 500; and the body stays out of the error.
func TestVegaBackendAccessTreatsUnreadableAnswerAsInternal(t *testing.T) {
	ctx := trustedResourceProxyContext(t.Context(), "resource-1")
	schemaCtx := trustedResourceProxyContext(t.Context(), "resource-1")
	trusted, _ := interfaces.TrustedProxyContextFromContext(schemaCtx)
	trusted.Binding.Operation = interfaces.PermissionOperationViewDetail
	body := []byte(`not-json-row-secret`)

	client := rmock.NewMockHTTPClient(gomock.NewController(t))
	access := newTestAccess(client)
	client.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusOK, body, nil)
	_, schemaErr := access.GetResourceSchema(schemaCtx, "resource-1")
	client.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(http.StatusOK, body, nil)
	_, dataErr := access.QueryResourceData(ctx, "resource-1", nil)

	for name, err := range map[string]error{"schema": schemaErr, "data": dataErr} {
		if err == nil {
			t.Fatalf("%s: an unreadable answer was accepted", name)
		}
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: an unreadable answer must not pass as a caller-facing error: %v", name, err)
		}
		if _, ok := interfaces.AsVegaDownstreamError(err); ok {
			t.Fatalf("%s: an unreadable answer is not a Vega refusal: %v", name, err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: error text carries the body: %v", name, err)
		}
	}
}

// A data read that was refused reads the schema under its own query_data binding.
func TestVegaBackendAccessGetResourceSchemaFollowsQueryDataBinding(t *testing.T) {
	httpClient := rmock.NewMockHTTPClient(gomock.NewController(t))
	httpClient.EXPECT().GetNoUnmarshal(gomock.Any(), "http://vega/proxy/resources/resource-1/schema",
		url.Values{"operation": []string{interfaces.PermissionOperationQueryData}}, gomock.Any()).
		Return(http.StatusOK, []byte(`{"category":"api","schema_definition":[{"name":"id","filterable":false}]}`), nil)

	got, err := newTestAccess(httpClient).GetResourceSchema(trustedResourceProxyContext(t.Context(), "resource-1"), "resource-1")
	if err != nil || got.Category != "api" || len(got.SchemaDefinition) != 1 {
		t.Fatalf("GetResourceSchema() = %#v, %v", got, err)
	}
}
