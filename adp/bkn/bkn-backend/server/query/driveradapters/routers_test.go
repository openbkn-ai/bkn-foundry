// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/visitor"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

func TestOperationSpanAttributesUseRouteTemplate(t *testing.T) {
	attributes := operationSpanAttributes(http.MethodPost, "/api/ontology-query/v1/knowledge-networks/:kn_id/subgraph", http.StatusAccepted)
	if attributes[0].Value.AsString() != http.MethodPost ||
		attributes[1].Value.AsString() != "/api/ontology-query/v1/knowledge-networks/:kn_id/subgraph" ||
		attributes[2].Value.AsInt64() != http.StatusAccepted {
		t.Fatalf("unexpected span attributes: %#v", attributes)
	}
}

func TestBindObjectMetricRequestPreservesHighPrecisionHavingLiteral(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		`{"having":{"operator":"eq","value":0.1234567890123456789012345}}`))
	var body interfaces.ObjectMetricQueryRequestV1
	if err := bindObjectMetricRequestV1(ctx, &body); err != nil {
		t.Fatal(err)
	}
	if got, ok := body.Having.Value.(json.Number); !ok || got.String() != "0.1234567890123456789012345" {
		t.Fatalf("having = %#v, want precise json.Number", body.Having.Value)
	}
}

func TestBindObjectMetricRequestRejectsRemovedInstanceIdentityFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		`{"instance_identities":[{"id":"order-1"}]}`))
	var body interfaces.ObjectMetricQueryRequestV1
	err := bindObjectMetricRequestV1(ctx, &body)
	if !errors.Is(err, jsonv2.ErrUnknownName) {
		t.Fatalf("error = %v, want unknown-field rejection", err)
	}
}

func TestBindObjectMetricRequestRejectsLifecycleContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		`{"bkn_context":{"conversation_id":"conv-1","interaction_id":"int-1"}}`))
	var body interfaces.ObjectMetricQueryRequestV1
	err := bindObjectMetricRequestV1(ctx, &body)
	if !errors.Is(err, jsonv2.ErrUnknownName) || !strings.Contains(objectMetricBindingDetail(err), "/bkn_context") {
		t.Fatalf("error = %v, want lifecycle unknown-field rejection", err)
	}
}

func TestBindObjectMetricRequestRejectsDuplicateKeys(t *testing.T) {
	defer setGinMode()()
	for _, input := range []string{
		`{"page_size":1,"page_size":2}`,
		`{"page_size":1,"PAGE_SIZE":2}`,
		`{"having":{"operator":"eq","value":{"literal":1,"literal":2}}}`,
	} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(input))
		var body interfaces.ObjectMetricQueryRequestV1
		if err := bindObjectMetricRequestV1(ctx, &body); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("bind %s: expected duplicate-key rejection, got %v", input, err)
		}
	}
}

func TestObjectMetricBindingDetailsUseJSONFields(t *testing.T) {
	defer setGinMode()()
	for _, test := range []struct {
		body string
		want string
	}{
		{`{"group_by":"wrong"}`, `invalid type or value for JSON field "/group_by"`},
		{`{"runtime_anchor":1}`, `unknown JSON field "/runtime_anchor"`},
		{`{"time":{"start":1,"start":2}}`, `duplicate JSON field "/time/start"`},
	} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
		var body interfaces.ObjectMetricQueryRequestV1
		err := bindObjectMetricRequestV1(ctx, &body)
		if err == nil {
			t.Errorf("bind %s unexpectedly succeeded", test.body)
		} else if got := objectMetricBindingDetail(err); got != test.want {
			t.Errorf("bind %s: got %q, want %q", test.body, got, test.want)
		}
	}
}

func TestReplyObjectMetricErrorKeepsPublicContract(t *testing.T) {
	defer setGinMode()()
	ctx := context.Background()
	const unknownDetail = "private dependency detail"
	const retryDetail = "metric result changed while paging; restart from the first page"
	metricCode := oerrors.OntologyQuery_Metric_InvalidParameter
	for _, test := range []struct {
		name      string
		err       error
		status    int
		code      string
		details   string
		reason    string
		requestID bool
	}{
		{
			name: "untyped error", err: errors.New(unknownDetail),
			status: http.StatusInternalServerError, code: oerrors.OntologyQuery_Metric_InternalError_QueryFailed, requestID: true,
		},
		{
			name: "wrapped downstream 4xx",
			err: fmt.Errorf("load metric: %w", httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
				WithErrorDetails(httperrors.BaseError{ErrorDetails: unknownDetail}).WithMetadata(map[string]any{"private": true})),
			status: http.StatusForbidden, code: httperrors.PublicError_Forbidden, requestID: true,
		},
		{
			name:   "typed internal metric failure",
			err:    httperrors.NewHTTPError(ctx, http.StatusBadGateway, metricCode).WithErrorDetails(unknownDetail),
			status: http.StatusBadGateway, code: metricCode, requestID: true,
		},
		{
			name: "property unavailable",
			err: httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter).
				WithErrorDetails("the request contains an unavailable property").
				WithMetadata(map[string]any{"reason": "property_unavailable", "private": true}),
			status: http.StatusBadRequest, code: oerrors.OntologyQuery_ObjectType_InvalidParameter,
			details: "the request contains an unavailable property", reason: "property_unavailable",
		},
		{
			name: "permission denial before execution",
			err: httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
				WithErrorDetails(interfaces.ObjectMetricPublicErrorDetail("query_data with full property access was not granted for every object metric input")),
			status: http.StatusForbidden, code: httperrors.PublicError_Forbidden,
			details: "query_data with full property access was not granted for every object metric input",
		},
		{
			name:   "pagination conflict",
			err:    httperrors.NewHTTPError(ctx, http.StatusConflict, metricCode).WithErrorDetails(retryDetail),
			status: http.StatusConflict, code: metricCode, details: retryDetail,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			replyObjectMetricErrorV1(c, ctx, test.err, http.StatusInternalServerError, oerrors.OntologyQuery_Metric_InternalError_QueryFailed)
			var public httperrors.BaseError
			if err := json.Unmarshal(recorder.Body.Bytes(), &public); err != nil {
				t.Fatal(err)
			}
			reason, _ := public.Metadata["reason"].(string)
			_, hasReason := public.Metadata["reason"]
			_, hasPrivate := public.Metadata["private"]
			if recorder.Code != test.status || public.ErrorCode != test.code || public.ErrorDetails != test.details ||
				reason != test.reason || hasReason != (test.reason != "") || hasPrivate {
				t.Fatalf("unexpected metric error: status=%d body=%s", recorder.Code, recorder.Body)
			}
			if test.requestID && !common.IsValidBKNRequestID(recorder.Header().Get(common.HeaderBKNRequestID)) {
				t.Fatal("sanitized failure did not include a request ID")
			}
		})
	}
}

func TestBindObjectMetricTrialAcceptsFullDefinition(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{
		"definition":{
			"id":"", "version":1, "code":"", "name":"Orders", "description":"Order count",
			"owner_object_type_id":"order", "metric_type":"atomic",
			"result_semantics":{}, "specification":{}, "query_capabilities":{},
			"lifecycle":{
				"status":"draft", "ontology_version":"current",
				"expression_language_version":"1.0", "function_registry_version":"1.0",
				"aggregation_registry_version":"1.0", "unit_registry_version":"1.0"
			}
		}, "query":{}
	}`))
	var body interfaces.ObjectMetricTrialRequestV1
	if err := bindObjectMetricRequestV1(ctx, &body); err != nil {
		t.Fatal(err)
	}
	if body.Definition.Description != "Order count" || body.Definition.Lifecycle.UnitRegistryVersion != "1.0" {
		t.Fatalf("full definition fields were lost: %#v", body.Definition)
	}
}

func TestBindObjectMetricRequestRejectsTrailingJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{`{} {}`, `{} invalid`} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var query interfaces.ObjectMetricQueryRequestV1
		if err := bindObjectMetricRequestV1(ctx, &query); err == nil {
			t.Fatalf("body %q: expected trailing JSON to be rejected", body)
		}
	}
}

func TestAccessLogFinalizesAndPreservesPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := &restHandler{}
	router := gin.New()
	router.Use(handler.AccessLog())
	router.Use(gin.Recovery())
	router.GET("/panic", func(*gin.Context) { panic("boom") })
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected recovered 500, got %d", recorder.Code)
	}
}

// setGinMode sets Gin to test mode and returns a restore function.
func setGinMode() func() {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	return func() {
		gin.SetMode(oldMode)
	}
}

type allowQueryAuthorizationService struct{}

func (allowQueryAuthorizationService) AuthorizeObjectTypeSchema(context.Context, string, string, string) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeObjectTypeQuery(context.Context, string, string, string) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeActionTypeQuery(context.Context, string, string, string) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeObjectMetricQuery(context.Context, string, string, string) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeObjectMetricTrial(context.Context, string, string, *interfaces.ObjectMetricDefinitionV1, *interfaces.ObjectMetricQueryRequestV1) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeSubgraphBySource(context.Context, *interfaces.SubGraphQueryBaseOnSource) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeSubgraphByTypePath(context.Context, *interfaces.SubGraphQueryBaseOnTypePath) error {
	return nil
}

func (allowQueryAuthorizationService) AuthorizeSubgraphByObjects(context.Context, *interfaces.SubGraphQueryBaseOnObjects) error {
	return nil
}

// MockNewRestHandler creates a restHandler for tests.
func MockNewRestHandler(
	appSetting *common.AppSetting,
	as interfaces.AuthService,
	ats interfaces.ActionTypeService,
	kns interfaces.KnowledgeNetworkService,
	ots interfaces.ObjectTypeService,
) *restHandler {
	return &restHandler{
		appSetting: appSetting,
		as:         as,
		ats:        ats,
		kns:        kns,
		ots:        ots,
		qas:        allowQueryAuthorizationService{},
	}
}

func Test_RestHandler_HealthCheck(t *testing.T) {
	Convey("Test RestHandler HealthCheck", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := omock.NewMockAuthService(mockCtrl)
		ats := omock.NewMockActionTypeService(mockCtrl)
		kns := omock.NewMockKnowledgeNetworkService(mockCtrl)
		ots := omock.NewMockObjectTypeService(mockCtrl)

		handler := MockNewRestHandler(appSetting, as, ats, kns, ots)
		handler.RegisterPublic(engine)

		for _, path := range []string{"/api/ontology-query/v1/health"} {
			Convey("成功 - 健康检查 "+path, func() {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)

				So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
				So(w.Body.String(), ShouldContainSubstring, "ServerVersion")
			})
		}

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
	})
}

func TestObjectMetricRoutesRequireExplicitExtensionRegistration(t *testing.T) {
	restoreGin := setGinMode()
	defer restoreGin()
	engine := gin.New()
	handler := &restHandler{appSetting: &common.AppSetting{}}
	handler.RegisterPublic(engine)

	objectMetricPath := "/api/ontology-query/v1/knowledge-networks/:kn_id/object-metrics/:metric_id/data"
	for _, route := range engine.Routes() {
		if route.Path == objectMetricPath {
			t.Fatalf("community handler unexpectedly registered %q", objectMetricPath)
		}
	}

	RegisterObjectMetricRoutes(engine, &common.AppSetting{}, nil, nil)
	found := false
	for _, route := range engine.Routes() {
		if route.Path == "/api/ontology-query/v2/knowledge-networks/:kn_id/object-metrics/:metric_id/data" {
			t.Fatalf("obsolete V2 object-metric route remains registered: %q", route.Path)
		}
		if route.Method == http.MethodPost && route.Path == objectMetricPath {
			found = true
		}
	}
	if !found {
		t.Fatalf("extension registration did not mount POST %q", objectMetricPath)
	}
	for _, path := range []string{
		"/api/ontology-query/v1/knowledge-networks/:kn_id/object-metrics/:metric_id/data/drill-through",
		"/api/ontology-query/v1/knowledge-networks/:kn_id/object-metrics/trial/drill-through",
		"/api/ontology-query/in/v1/knowledge-networks/:kn_id/object-metrics/:metric_id/data/drill-through",
		"/api/ontology-query/in/v1/knowledge-networks/:kn_id/object-metrics/trial/drill-through",
	} {
		registered := false
		for _, route := range engine.Routes() {
			if route.Method == http.MethodPost && route.Path == path {
				registered = true
				break
			}
		}
		if !registered {
			t.Fatalf("extension registration did not mount POST %q", path)
		}
	}
}

func TestLegacyMetricRoutesAreNotRegistered(t *testing.T) {
	restoreGin := setGinMode()
	defer restoreGin()
	engine := gin.New()
	(&restHandler{appSetting: &common.AppSetting{}}).RegisterPublic(engine)

	for _, route := range engine.Routes() {
		if strings.Contains(route.Path, "/knowledge-networks/:kn_id/metrics") {
			t.Fatalf("legacy metric route remains registered: %s %s", route.Method, route.Path)
		}
	}
}

func Test_RestHandler_verifyJsonContentType(t *testing.T) {
	Convey("Test RestHandler verifyJsonContentType", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := omock.NewMockAuthService(mockCtrl)
		ats := omock.NewMockActionTypeService(mockCtrl)
		kns := omock.NewMockKnowledgeNetworkService(mockCtrl)
		ots := omock.NewMockObjectTypeService(mockCtrl)

		handler := MockNewRestHandler(appSetting, as, ats, kns, ots)

		// Register a test route that uses the middleware.
		engine.POST("/test", handler.verifyJsonContentType(), func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})

		Convey("成功 - Content-Type为application/json", func() {
			req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - Content-Type不是application/json", func() {
			req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, "text/plain")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotAcceptable)
		})

		Convey("失败 - Content-Type为空", func() {
			req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader([]byte(`{}`)))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotAcceptable)
		})
	})
}

func Test_RestHandler_TraceContextMiddleware(t *testing.T) {
	Convey("Test RestHandler TraceContextMiddleware", t, func() {
		test := setGinMode()
		defer test()

		handler := &restHandler{}
		engine := gin.New()
		engine.Use(handler.TraceContextMiddleware())
		engine.GET("/test", func(c *gin.Context) {
			traceCtx, ok := common.GetTraceContextFromCtx(c.Request.Context())
			So(ok, ShouldBeTrue)
			So(traceCtx.RequestID, ShouldEqual, "req_01JZVALIDREQUESTID000000015")
			So(traceCtx.Baggage, ShouldResemble, map[string]string{
				"bkn.account.type": "service",
				"bkn.runtime.env":  "test",
			})
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(common.HeaderBKNRequestID, "req_01JZVALIDREQUESTID000000015")
		req.Header.Set(common.HeaderBaggage, "bkn.account.type=service,bkn.account.id=user-1,bkn.runtime.env=test,prompt=raw")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
	})
}

func Test_RestHandler_verifyOAuth(t *testing.T) {
	Convey("Test RestHandler verifyOAuth", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := omock.NewMockAuthService(mockCtrl)
		ats := omock.NewMockActionTypeService(mockCtrl)
		kns := omock.NewMockKnowledgeNetworkService(mockCtrl)
		ots := omock.NewMockObjectTypeService(mockCtrl)

		handler := MockNewRestHandler(appSetting, as, ats, kns, ots)

		Convey("成功 - Token验证通过", func() {
			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(visitor, nil)

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = req

			resultVisitor, err := handler.verifyOAuth(c.Request.Context(), c)
			So(err, ShouldBeNil)
			So(resultVisitor.ID, ShouldEqual, "user1")
		})

		Convey("失败 - Token验证失败", func() {
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, httperrors.NewHTTPError(context.TODO(), http.StatusUnauthorized, httperrors.PublicError_Unauthorized))

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			w := httptest.NewRecorder()
			c := gin.CreateTestContextOnly(w, engine)
			c.Request = req

			_, err := handler.verifyOAuth(c.Request.Context(), c)
			So(err, ShouldNotBeNil)
			So(w.Code, ShouldEqual, http.StatusUnauthorized)
		})
	})
}

func Test_GenerateVisitor(t *testing.T) {
	Convey("Test GenerateVisitor", t, func() {
		test := setGinMode()
		defer test()

		Convey("成功 - 从header生成visitor", func() {
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set("X-Request-MAC", "mac123")
			req.Header.Set("User-Agent", "test-agent")

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = req

			visitor := visitor.GenerateVisitor(c)
			So(visitor.ID, ShouldEqual, "user1")
			So(string(visitor.Type), ShouldEqual, "user")
			So(visitor.Mac, ShouldEqual, "mac123")
			So(visitor.UserAgent, ShouldEqual, "test-agent")
		})

		Convey("成功 - header为空时生成默认visitor", func() {
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = req

			visitor := visitor.GenerateVisitor(c)
			So(visitor.ID, ShouldEqual, "")
			So(visitor.TokenID, ShouldEqual, "")
		})
	})
}

func Test_NewRestHandler(t *testing.T) {
	Convey("Test NewRestHandler", t, func() {
		appSetting := &common.AppSetting{}

		Convey("成功 - 创建RestHandler", func() {
			handler := NewRestHandler(appSetting)
			So(handler, ShouldNotBeNil)

			// Test that RegisterPublic does not panic.
			engine := gin.New()
			So(func() {
				handler.RegisterPublic(engine)
			}, ShouldNotPanic)
		})
	})
}

func TestCommunityDoesNotRegisterActionExecution(t *testing.T) {
	engine := gin.New()
	NewRestHandler(&common.AppSetting{}).RegisterPublic(engine)
	for _, prefix := range []string{"/api/ontology-query/v1", "/api/ontology-query/in/v1"} {
		req := httptest.NewRequest(http.MethodPost, prefix+"/knowledge-networks/network/action-types/action/execute", nil)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", prefix, response.Code)
		}
	}
}

func TestObjectMetricRequestBodyLimit(t *testing.T) {
	restoreGin := setGinMode()
	defer restoreGin()
	engine := objectMetricTestRouter(t)
	t.Run("exact limit", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		body := "{}" + strings.Repeat(" ", maxObjectMetricRequestBytes-2)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx.Request.ContentLength = -1
		var query interfaces.ObjectMetricQueryRequestV1
		if err := bindObjectMetricRequestV1(ctx, &query); err != nil {
			t.Fatalf("request at the limit failed to bind: %v", err)
		}
	})
	payload := "{}" + strings.Repeat(" ", maxObjectMetricRequestBytes)
	for _, prefix := range []string{"/api/ontology-query/v1", "/api/ontology-query/in/v1"} {
		for _, path := range []string{"/trial", "/metric/data?version=1", "/trial/drill-through", "/metric/data/drill-through?version=1"} {
			for _, length := range []int64{int64(len(payload)), -1} {
				request := httptest.NewRequest(http.MethodPost, prefix+"/knowledge-networks/kn/object-metrics"+path, strings.NewReader(payload))
				request.ContentLength = length
				request.Header.Set("Authorization", "Bearer active-app")
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), "Public.RequestEntityTooLarge") {
					t.Fatalf("%s %s length=%d status=%d body=%s", prefix, path, length, response.Code, response.Body.String())
				}
			}
		}
	}
}

func TestObjectMetricOAuthDistinguishesInactiveAndUnavailable(t *testing.T) {
	restoreGin := setGinMode()
	defer restoreGin()
	engine := objectMetricTestRouter(t)
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer inactive", http.StatusUnauthorized},
		{"Bearer unavailable", http.StatusServiceUnavailable},
		{"Bearer invalid-response", http.StatusServiceUnavailable},
		{"Bearer active-app", http.StatusBadRequest},
		{"Bearer active-user", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/object-metrics/trial", strings.NewReader("{"))
		req.Header.Set("Authorization", tc.token)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		engine.ServeHTTP(res, req)
		if res.Code != tc.want || strings.Contains(res.Body.String(), "internal upstream diagnostic") {
			t.Fatalf("case %q status=%d body=%s", tc.token, res.Code, res.Body.String())
		}
	}
}

func objectMetricTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	hydraServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("token") {
		case "active-app":
			_, _ = w.Write([]byte(`{"active":true,"sub":"app","client_id":"app"}`))
		case "active-user":
			_, _ = w.Write([]byte(`{"active":true,"sub":"user","client_id":"studio","ext":{"visitor_type":"realname"}}`))
		case "unavailable":
			http.Error(w, "internal upstream diagnostic", http.StatusBadGateway)
		case "invalid-response":
			_, _ = w.Write([]byte(`{"error":"internal upstream diagnostic"}`))
		default:
			_, _ = w.Write([]byte(`{"active":false}`))
		}
	}))
	t.Cleanup(hydraServer.Close)
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(hydraServer.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	RegisterObjectMetricRoutes(engine, &common.AppSetting{HydraAdminSetting: hydra.HydraAdminSetting{
		HydraAdminHost: host, HydraAdminPort: port,
	}}, nil, nil)
	return engine
}
