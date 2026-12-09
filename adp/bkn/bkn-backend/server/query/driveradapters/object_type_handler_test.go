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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

func TestCallerRuntimeCredentialFromRequestIncludesManagedInteraction(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/action-types/at-1/execute", nil)
	request.Header.Set("Authorization", "Bearer caller-token")
	request.Header.Set(common.HeaderBKNConversationID, "conv_1")
	request.Header.Set(common.HeaderBKNInteractionID, "int_1")
	request.Header.Set(common.HeaderBKNParentOperationID, "op_registered")
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = request
	credential := callerRuntimeCredentialFromRequest(ctx)
	if credential.Authorization != "Bearer caller-token" || credential.ConversationID != "conv_1" ||
		credential.InteractionID != "int_1" || credential.ParentOperationID != "op_registered" {
		t.Fatalf("managed interaction was not captured: %+v", credential)
	}
}

func TestActionCallerRuntimeCredentialUsesVerifiedVisitor(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/action-types/at-1/execute", nil)
	request.Header.Set("X-BKN-Application-Principal-ID", "untrusted-header")
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = request
	credential := actionCallerRuntimeCredential(ctx, hydra.Visitor{ID: "user-1", ClientID: "app-1"})
	if credential.ApplicationPrincipalID != "app-1" {
		t.Fatalf("principal = %q, want verified client", credential.ApplicationPrincipalID)
	}
	credential = actionCallerRuntimeCredential(ctx, hydra.Visitor{ID: "user-1"})
	if credential.ApplicationPrincipalID != "user-1" {
		t.Fatalf("principal = %q, want verified account fallback", credential.ApplicationPrincipalID)
	}
}

func Test_RestHandler_GetObjectsInObjectTypeByIn(t *testing.T) {
	Convey("Test RestHandler GetObjectsInObjectTypeByIn", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/in/v1/knowledge-networks/" + knID + "/object-types/" + otID

		objectQuery := interfaces.ObjectQueryBaseOnObjectType{
			PageQuery: interfaces.PageQuery{
				Limit: 10,
			},
		}

		Convey("Ignore the removed search_after field", func() {
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
					So(query.Cursor, ShouldBeEmpty)
					So(query.PagingMode, ShouldBeNil)
					return interfaces.Objects{}, nil
				})
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewBufferString(`{"limit":10,"search_after":["old-position"]}`))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("成功 - 获取对象数据", func() {
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "name": "obj1"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - 参数绑定失败", func() {
			reqParamByte := []byte("invalid json")
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("失败 - Service返回错误", func() {
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(context.TODO(), http.StatusInternalServerError, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("失败 - 权限拒绝时不调用对象查询服务", func() {
			qas := omock.NewMockQueryAuthorizationService(mockCtrl)
			handler.qas = qas
			qas.EXPECT().AuthorizeObjectTypeQuery(gomock.Any(), knID, interfaces.MAIN_BRANCH, otID).
				Return(httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden))

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusForbidden)
		})
	})
}

func TestObjectTypeSchemaIgnoresForgedProxyHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	authService := omock.NewMockAuthService(ctrl)
	objectService := omock.NewMockObjectTypeService(ctrl)
	authorization := omock.NewMockQueryAuthorizationService(ctrl)
	handler := &restHandler{as: authService, ots: objectService, qas: authorization}
	engine := gin.New()
	engine.GET("/api/ontology-query/v1/knowledge-networks/:kn_id/object-types/:ot_id/schema", handler.GetObjectTypeSchemaByEx)

	authService.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(
		hydra.Visitor{ID: "oauth-user", Type: hydra.VisitorType_User}, nil)
	authorization.EXPECT().AuthorizeObjectTypeSchema(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").
		DoAndReturn(func(ctx context.Context, _, _, _ string) error {
			account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
			if account.ID != "oauth-user" || account.Type != "user" {
				t.Fatalf("forged account reached authorization: %#v", account)
			}
			if _, ok := interfaces.TrustedProxyContextFromContext(ctx); ok {
				t.Fatal("public proxy headers created a trusted proxy context")
			}
			return nil
		})
	objectService.EXPECT().GetObjectTypeSchema(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
		&interfaces.ResourceSchemaResponse{SchemaDefinition: []map[string]any{}}, nil)

	req := httptest.NewRequest(http.MethodGet,
		"/api/ontology-query/v1/knowledge-networks/kn-1/object-types/ot-1/schema", nil)
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "forged-proxy")
	req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "app")
	req.Header.Set(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID, "untrusted-proxy")
	req.Header.Set(interfaces.HTTPHeaderBKNTargetID, "unbound-resource")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestObjectTypeSampleDataOnlyAcceptsSinglePage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	objectService := omock.NewMockObjectTypeService(ctrl)
	handler := &restHandler{ots: objectService, qas: allowQueryAuthorizationService{}}
	engine := gin.New()
	engine.GET("/api/ontology-query/in/v1/knowledge-networks/:kn_id/object-types/:ot_id/sample-data",
		handler.GetObjectTypeSampleDataByIn)

	objectService.EXPECT().GetObjectTypeSampleData(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (*interfaces.ObjectTypeSampleData, error) {
			if query.PagingMode == nil || *query.PagingMode != interfaces.ResourceDataPagingModeSingle ||
				query.Cursor != "" || query.Offset != 3 || query.Limit != 5 || query.NeedTotal {
				t.Fatalf("sample query = %#v", query)
			}
			return &interfaces.ObjectTypeSampleData{Paging: &interfaces.ObjectPagingResponse{}}, nil
		})
	for _, tc := range []struct {
		query string
		code  int
	}{
		{"limit=5&offset=3&need_total=false&search_after=raw-position", http.StatusOK},
		{"cursor=opaque-cursor", http.StatusBadRequest},
	} {
		t.Run(tc.query, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet,
				"/api/ontology-query/in/v1/knowledge-networks/kn-1/object-types/ot-1/sample-data?"+tc.query, nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user-1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			if recorder.Code != tc.code {
				t.Fatalf("status = %d, want %d, body = %s", recorder.Code, tc.code, recorder.Body.String())
			}
		})
	}
}

func Test_RestHandler_GetObjectsInObjectTypeByEx(t *testing.T) {
	Convey("Test RestHandler GetObjectsInObjectTypeByEx", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/v1/knowledge-networks/" + knID + "/object-types/" + otID

		objectQuery := interfaces.ObjectQueryBaseOnObjectType{
			PageQuery: interfaces.PageQuery{
				Limit: 10,
			},
		}

		Convey("成功 - Token验证通过，获取对象数据", func() {
			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(visitor, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "name": "obj1"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - Token验证失败", func() {
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, httperrors.NewHTTPError(context.TODO(), http.StatusUnauthorized, httperrors.PublicError_Unauthorized))

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusUnauthorized)
		})
	})
}

func Test_RestHandler_GetObjectsInObjectType(t *testing.T) {
	Convey("Test RestHandler GetObjectsInObjectType", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/v1/knowledge-networks/" + knID + "/object-types/" + otID

		objectQuery := interfaces.ObjectQueryBaseOnObjectType{
			PageQuery: interfaces.PageQuery{
				Limit: 10,
			},
		}

		Convey("成功 - 参数验证通过，获取对象数据", func() {
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "name": "obj1"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url+"?branch=main", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsInObjectType(c, visitor)

			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - includeTypeInfo参数无效", func() {
			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url+"?include_type_info=invalid", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsInObjectType(c, visitor)

			So(w.Code, ShouldEqual, http.StatusBadRequest)
		})

		Convey("失败 - Limit无效", func() {
			invalidQuery := interfaces.ObjectQueryBaseOnObjectType{
				PageQuery: interfaces.PageQuery{
					Limit: 0,
				},
			}
			reqParamByte, _ := jsoncodec.Marshal(invalidQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsInObjectType(c, visitor)

			So(w.Code, ShouldEqual, http.StatusBadRequest)
		})

		Convey("失败 - Service返回错误", func() {
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(context.TODO(), http.StatusInternalServerError, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))

			reqParamByte, _ := jsoncodec.Marshal(objectQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsInObjectType(c, visitor)

			So(w.Code, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func Test_RestHandler_GetObjectsPropertiesByIn(t *testing.T) {
	Convey("Test RestHandler GetObjectsPropertiesByIn", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/in/v1/knowledge-networks/" + knID + "/object-types/" + otID + "/properties"

		propertyQuery := interfaces.ObjectPropertyValueQuery{
			InstanceIdentities: []map[string]any{
				{"id": "1"},
			},
			Properties: []string{"prop1", "prop2"},
		}

		Convey("成功 - 获取对象属性值", func() {
			ots.EXPECT().GetObjectPropertyValue(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "prop1": "value1", "prop2": "value2"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - 唯一标识为空", func() {
			invalidQuery := interfaces.ObjectPropertyValueQuery{
				InstanceIdentities: []map[string]any{},
				Properties:         []string{"prop1"},
			}
			reqParamByte, _ := jsoncodec.Marshal(invalidQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("失败 - 属性列表为空", func() {
			invalidQuery := interfaces.ObjectPropertyValueQuery{
				InstanceIdentities: []map[string]any{
					{"id": "1"},
				},
				Properties: []string{},
			}
			reqParamByte, _ := jsoncodec.Marshal(invalidQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}

func Test_RestHandler_GetObjectsPropertiesByEx(t *testing.T) {
	Convey("Test RestHandler GetObjectsPropertiesByEx", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/v1/knowledge-networks/" + knID + "/object-types/" + otID + "/properties"

		propertyQuery := interfaces.ObjectPropertyValueQuery{
			InstanceIdentities: []map[string]any{
				{"id": "1"},
			},
			Properties: []string{"prop1", "prop2"},
		}

		Convey("成功 - Token验证通过，获取对象属性值", func() {
			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(visitor, nil)
			ots.EXPECT().GetObjectPropertyValue(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "prop1": "value1", "prop2": "value2"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - Token验证失败", func() {
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, httperrors.NewHTTPError(context.TODO(), http.StatusUnauthorized, httperrors.PublicError_Unauthorized))

			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusUnauthorized)
		})
	})
}

func Test_RestHandler_GetObjectsProperties(t *testing.T) {
	Convey("Test RestHandler GetObjectsProperties", t, func() {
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

		knID := "kn1"
		otID := "ot1"
		url := "/api/ontology-query/v1/knowledge-networks/" + knID + "/object-types/" + otID + "/properties"

		propertyQuery := interfaces.ObjectPropertyValueQuery{
			InstanceIdentities: []map[string]any{
				{"id": "1"},
			},
			Properties: []string{"prop1", "prop2"},
		}

		Convey("成功 - 参数验证通过，获取对象属性值", func() {
			ots.EXPECT().GetObjectPropertyValue(gomock.Any(), gomock.Any()).Return(interfaces.Objects{
				Datas: []map[string]any{
					{"id": "1", "prop1": "value1", "prop2": "value2"},
				},
				TotalCount: new(int64(1)),
			}, nil)

			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url+"?branch=main", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsProperties(c, visitor)

			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("失败 - includeTypeInfo参数无效", func() {
			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url+"?include_type_info=invalid", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsProperties(c, visitor)

			So(w.Code, ShouldEqual, http.StatusBadRequest)
		})

		Convey("失败 - Service返回错误", func() {
			ots.EXPECT().GetObjectPropertyValue(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(context.TODO(), http.StatusInternalServerError, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))

			reqParamByte, _ := jsoncodec.Marshal(propertyQuery)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			c.Params = gin.Params{
				{Key: "kn_id", Value: knID},
				{Key: "ot_id", Value: otID},
			}

			visitor := hydra.Visitor{
				ID:   "user1",
				Type: hydra.VisitorType_User,
			}
			handler.GetObjectsProperties(c, visitor)

			So(w.Code, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func TestObjectQueryHTTPPreservesExactInputAndFinalJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	objects := omock.NewMockObjectTypeService(ctrl)
	handler := &restHandler{ots: objects, qas: allowQueryAuthorizationService{}}
	engine := gin.New()
	engine.POST("/knowledge-networks/:kn_id/object-types/:ot_id", handler.GetObjectsInObjectTypeByIn)
	objects.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
		if query.Limit != 10 || query.ActualCondition.Value != json.Number("9007199254740993") {
			t.Fatalf("unified query input changed: %#v", query)
		}
		return interfaces.Objects{Datas: []map[string]any{{"id": query.ActualCondition.Value, "amount": json.Number("1234567890123456.78")}}}, nil
	})
	body := []byte(`{"limit":10,"condition":{"field":"id","operation":"==","value_from":"const","value":9007199254740993}}`)
	request := httptest.NewRequest(http.MethodPost, "/knowledge-networks/kn-1/object-types/ot-1", bytes.NewReader(body))
	request.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
	request.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user-1")
	request.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
	request.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != 200 || !bytes.Contains(response.Body.Bytes(), []byte(`"id":9007199254740993`)) || !bytes.Contains(response.Body.Bytes(), []byte(`"amount":1234567890123456.78`)) {
		t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
	}
}
