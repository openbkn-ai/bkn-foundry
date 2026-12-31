// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

func MockNewObjectTypeRestHandler(appSetting *common.AppSetting,
	as interfaces.AuthService,
	ots interfaces.ObjectTypeService,
	rts interfaces.RelationTypeService,
	ats interfaces.ActionTypeService,
	kns interfaces.KNService) (r *restHandler) {

	r = &restHandler{
		appSetting: appSetting,
		as:         as,
		ots:        ots,
		rts:        rts,
		ats:        ats,
		kns:        kns,
	}
	return r
}

func Test_ObjectTypeRestHandler_CreateObjectTypes(t *testing.T) {
	Convey("Test ObjectTypeHandler CreateObjectTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types"

		objectType := &interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:   "ot1",
				OTName: "object1",
				DataProperties: []*interfaces.DataProperty{
					{
						Name:        "prop1",
						Type:        "string",
						DisplayName: "prop1",
					},
				},
				PrimaryKeys: []string{"prop1"},
				DisplayKey:  "prop1",
			},
		}
		requestData := struct {
			Entries []*interfaces.ObjectType `json:"entries"`
		}{
			Entries: []*interfaces.ObjectType{objectType},
		}

		Convey("Success CreateObjectTypes \n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)

			objectType.OTName = "北美工厂 (Line 1)"
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("Rejects names containing line breaks or control characters before creation", func() {
			for _, name := range []string{"Line1\nLine2", "Line1\r\nLine2", "Line1\rLine2", "Line1\n", "Line1\u2028Line2", "Line1\x00Line2"} {
				for _, mode := range []string{"true", "false"} {
					kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
					objectType.OTName = name
					reqParamByte, err := jsoncodec.Marshal(requestData)
					So(err, ShouldBeNil)
					req := httptest.NewRequest(http.MethodPost, url+"?strict_mode="+mode, bytes.NewReader(reqParamByte))
					req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
					req.Header.Set(i18n.AcceptLanguageHeader, "en-US")
					w := httptest.NewRecorder()
					engine.ServeHTTP(w, req)

					So(w.Code, ShouldEqual, http.StatusBadRequest)
					So(w.Body.String(), ShouldContainSubstring, berrors.BknBackend_InvalidParameter_RequestBody)
					So(w.Body.String(), ShouldContainSubstring, "Resource names cannot contain line breaks or control characters.")
				}
			}
		})

		Convey("Failed CreateObjectTypes ShouldBind Error\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			reqParamByte, _ := jsoncodec.Marshal([]interfaces.ObjectType{*objectType})
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Empty entries\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			emptyRequestData := struct {
				Entries []*interfaces.ObjectType `json:"entries"`
			}{
				Entries: []*interfaces.ObjectType{},
			}
			reqParamByte, _ := jsoncodec.Marshal(emptyRequestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("CheckKNExistByID failed\n", func() {
			expectedErr := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, expectedErr)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("CreateObjectTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, err)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

	})
}

func Test_ObjectTypeRestHandler_UpdateObjectType(t *testing.T) {
	Convey("Test ObjectTypeHandler UpdateObjectType\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		otID := "ot1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types/" + otID

		objectType := &interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:   otID,
				OTName: "object1",
				DataProperties: []*interfaces.DataProperty{
					{
						Name:        "prop1",
						Type:        "string",
						DisplayName: "prop1",
					},
				},
				PrimaryKeys: []string{"prop1"},
				DisplayKey:  "prop1",
			},
		}

		Convey("Success UpdateObjectType\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), otID).Return("object2", true, nil)
			ots.EXPECT().CheckObjectTypeExistByName(gomock.Any(), knID, gomock.Any(), objectType.OTName).Return("", false, nil)
			ots.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("Failed UpdateObjectType ShouldBind Error\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte("invalid json")))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ObjectType not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), otID).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ObjectType name already exists\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), otID).Return("oldname", true, nil)
			ots.EXPECT().CheckObjectTypeExistByName(gomock.Any(), knID, gomock.Any(), objectType.OTName).Return("object1", true, nil)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusForbidden)
		})

		Convey("UpdateObjectType failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), otID).Return("object1", true, nil)
			ots.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(err)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func Test_ObjectTypeRestHandler_DeleteObjectTypes(t *testing.T) {
	Convey("Test ObjectTypeHandler DeleteObjectTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		otIDs := "ot1,ot2"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types/" + otIDs

		Convey("Success DeleteObjectTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("object1", true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot2").Return("object2", true, nil)
			ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("Success without an action type service", func() {
			handler.ats = nil
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("object1", true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot2").Return("object2", true, nil)
			ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Code, ShouldEqual, http.StatusNoContent)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ObjectType not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("", false, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("DeleteObjectTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("object1", true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot2").Return("object2", true, nil)
			ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(err)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		// When a downstream service such as Vega returns a plain error, the handler must not use an unchecked type assertion:
		// A panic closes the connection before response headers are written, leaving the gateway to return 502. Map it to a diagnosable 500 instead.
		Convey("DeleteObjectTypes maps plain downstream error without panic\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("object1", true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot2").Return("object2", true, nil)
			ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).
				Return(errors.New("DeleteDatasetDocumentByID returned HTTP 403"))
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
			// Assert that an error code exists to distinguish a standard error response from a panic recovered by middleware.
			So(w.Body.String(), ShouldContainSubstring, berrors.BknBackend_ObjectType_InternalError)
		})
	})
}

func TestDataPropertyMaskRule(t *testing.T) {
	handler, ctrl, engine, ots, _, _, _ := newObjectTypeTestHandler(t)
	defer ctrl.Finish()
	handler.as.(*bmock.MockAuthService).EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{ID: "editor", Type: hydra.VisitorType_User}, nil)
	field := &interfaces.DataProperty{Name: "code", DisplayName: "Code", Type: "string", MappedField: &interfaces.Field{Name: "source_code"}, MaskRule: &maskrule.Rule{Kind: maskrule.KindFixed, Replacement: "*"}}
	object := &interfaces.ObjectType{KNID: "kn1", OTID: "ot1", DataProperties: []*interfaces.DataProperty{field}}
	ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn1", gomock.Any(), []string{"ot1"}).AnyTimes().Return([]*interfaces.ObjectType{object}, nil)
	request := func(method, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/bkn-backend/v1/knowledge-networks/kn1/object-types/ot1/data_properties/code/mask-rule", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", method, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	request(http.MethodGet, "", http.StatusForbidden)
	request(http.MethodPut, `{"type":"string","mask_rule":null}`, http.StatusForbidden)
	object.Operations = []string{interfaces.OPERATION_TYPE_MODIFY}
	response := request(http.MethodGet, "", http.StatusOK)
	if !strings.Contains(response, `"mask_rule"`) || strings.Contains(response, "source_code") {
		t.Fatal(response)
	}
	ots.EXPECT().GetObjectTypeByID(gomock.Any(), nil, "kn1", gomock.Any(), "ot1").AnyTimes().Return(object, nil)
	request(http.MethodPut, `{"type":"string"}`, http.StatusBadRequest)
	request(http.MethodPut, `{"type":"integer","mask_rule":null}`, http.StatusBadRequest)
	request(http.MethodPut, `{"type":"string","mask_rule":{"kind":"round","step":1}}`, http.StatusBadRequest)
	updated := *field
	updated.MaskRule = nil
	ots.EXPECT().UpdateDataProperties(gomock.Any(), object, []*interfaces.DataProperty{&updated}, true).Return(nil)
	request(http.MethodPut, `{"type":"string","mask_rule":null}`, http.StatusNoContent)
}

func Test_ObjectTypeRestHandler_UpdateDataProperties(t *testing.T) {
	Convey("Test ObjectTypeHandler UpdateDataProperties\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		otID := "ot1"
		propertyNames := "prop1,prop2"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types/" + otID + "/data_properties/" + propertyNames

		dataProperties := []*interfaces.DataProperty{
			{
				Name:        "prop1",
				Type:        "string",
				DisplayName: "prop1",
			},
			{
				Name:        "prop2",
				Type:        "integer",
				DisplayName: "prop2",
			},
		}
		requestData := struct {
			Entries []*interfaces.DataProperty `json:"entries"`
		}{
			Entries: dataProperties,
		}

		Convey("Success UpdateDataProperties\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), knID, gomock.Any(), otID).Return(&interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   otID,
					OTName: "object1",
				},
			}, nil)
			ots.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("Success UpdateDataProperties with strict_mode=false\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), knID, gomock.Any(), otID).Return(&interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   otID,
					OTName: "object1",
				},
			}, nil)
			ots.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPut, url+"?strict_mode=false", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("Invalid strict_mode returns 400\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPut, url+"?strict_mode=maybe", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ObjectType not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), knID, gomock.Any(), otID).Return(nil, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func Test_ObjectTypeRestHandler_ListObjectTypes(t *testing.T) {
	Convey("Test ObjectTypeHandler ListObjectTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types"

		Convey("Success ListObjectTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().ListObjectTypeSummaries(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("ListObjectTypes keeps or leaves out the event classes\n", func() {
			for query, want := range map[string][2]string{
				"?kind=event":         {interfaces.ObjectTypeKindEvent, ""},
				"?exclude_kind=event": {"", interfaces.ObjectTypeKindEvent},
			} {
				kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
				ots.EXPECT().ListObjectTypeSummaries(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, params interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, int, error) {
						So([2]string{params.Kind, params.ExcludeKind}, ShouldResemble, want)
						return []*interfaces.ObjectType{}, 0, nil
					})

				w := httptest.NewRecorder()
				engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url+query, nil))
				So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			}
		})

		Convey("ListObjectTypes refuses a kind no module provides\n", func() {
			for _, query := range []string{"?kind=metric", "?exclude_kind=metric"} {
				kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

				w := httptest.NewRecorder()
				engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url+query, nil))
				So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
			}
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ListObjectTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().ListObjectTypeSummaries(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, 0, err)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

	})
}

func TestObjectTypeMappingSchemaRoute(t *testing.T) {
	restore := setGinMode()
	defer restore()
	ctrl := gomock.NewController(t)
	as := bmock.NewMockAuthService(ctrl)
	ots := bmock.NewMockObjectTypeService(ctrl)
	engine := gin.New()
	handler := MockNewObjectTypeRestHandler(&common.AppSetting{}, as, ots, nil, nil, nil)
	handler.RegisterPublic(engine)
	as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).
		Return(hydra.Visitor{ID: "editor", Type: hydra.VisitorType_User}, nil)
	ots.EXPECT().GetObjectTypeMappingSchema(gomock.Cond(func(ctx context.Context) bool {
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == (interfaces.AccountInfo{ID: "editor", Type: string(hydra.VisitorType_User)})
	}), "kn1", interfaces.DRAFT_BRANCH, "ot1").Return(&interfaces.ObjectTypeMappingSchema{
		ResourceID: "bound", Fields: []interfaces.ObjectTypeMappingField{{Name: "order_id", Type: "string"}},
	}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/knowledge-networks/kn1/object-types/ot1/mapping-schema?branch=draft&resource_id=other", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	var result interfaces.ObjectTypeMappingSchema
	if w.Code != http.StatusOK || jsoncodec.Unmarshal(w.Body.Bytes(), &result) != nil ||
		result.ResourceID != "bound" || len(result.Fields) != 1 || result.Fields[0].Name != "order_id" {
		t.Fatalf("unexpected response %d: %s", w.Code, w.Body.String())
	}
}

func Test_ObjectTypeRestHandler_GetObjectTypes(t *testing.T) {
	Convey("Test ObjectTypeHandler GetObjectTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		otIDs := "ot1,ot2"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types/" + otIDs

		Convey("Success GetObjectTypes\n", func() {
			objectTypes := []*interfaces.ObjectType{}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(objectTypes, nil)
			ots.EXPECT().FilterObjectTypesForRead(gomock.Any(), knID, objectTypes).Return(objectTypes, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("GetObjectTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, err)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

	})
}

func Test_ObjectTypeRestHandler_SearchObjectTypes(t *testing.T) {
	Convey("Test ObjectTypeHandler SearchObjectTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types"

		query := interfaces.ConceptsQuery{
			Limit: 10,
		}

		Convey("Success SearchObjectTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().SearchObjectTypes(gomock.Any(), gomock.Any()).Return(interfaces.ObjectTypes{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Failed SearchObjectTypes ShouldBind Error\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader([]byte("invalid json")))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("SearchObjectTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ObjectType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().SearchObjectTypes(gomock.Any(), gomock.Any()).Return(interfaces.ObjectTypes{}, err)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func newObjectTypeTestHandler(t *testing.T) (*restHandler, *gomock.Controller, *gin.Engine, *bmock.MockObjectTypeService, *bmock.MockRelationTypeService, *bmock.MockActionTypeService, *bmock.MockKNService) {
	t.Helper()
	mockCtrl := gomock.NewController(t)
	engine := gin.New()
	engine.Use(gin.Recovery())
	appSetting := &common.AppSetting{}
	as := bmock.NewMockAuthService(mockCtrl)
	ots := bmock.NewMockObjectTypeService(mockCtrl)
	rts := bmock.NewMockRelationTypeService(mockCtrl)
	ats := bmock.NewMockActionTypeService(mockCtrl)
	kns := bmock.NewMockKNService(mockCtrl)
	handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
	handler.RegisterPublic(engine)
	return handler, mockCtrl, engine, ots, rts, ats, kns
}

func Test_ObjectTypeRestHandler_CreateObjectTypesByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler CreateObjectTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		requestData := struct {
			Entries []*interfaces.ObjectType `json:"entries"`
		}{
			Entries: []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object1",
						DataProperties: []*interfaces.DataProperty{
							{Name: "prop1", Type: "string", DisplayName: "prop1"},
						},
						PrimaryKeys: []string{"prop1"},
						DisplayKey:  "prop1",
					},
				},
			},
		}

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})
	})
}

func Test_ObjectTypeRestHandler_UpdateObjectTypeByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler UpdateObjectTypeByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		otID := "ot1"
		objectType := &interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:   otID,
				OTName: "object1",
				DataProperties: []*interfaces.DataProperty{
					{Name: "prop1", Type: "string", DisplayName: "prop1"},
				},
				PrimaryKeys: []string{"prop1"},
				DisplayKey:  "prop1",
			},
		}

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), otID).Return("object2", true, nil)
			ots.EXPECT().CheckObjectTypeExistByName(gomock.Any(), knID, gomock.Any(), objectType.OTName).Return("", false, nil)
			ots.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(objectType)
			req := httptest.NewRequest(http.MethodPut, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types/"+otID, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})
	})
}

func Test_ObjectTypeRestHandler_ListObjectTypesByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler ListObjectTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().ListObjectTypeSummaries(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ObjectTypeRestHandler_GetObjectTypesByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler GetObjectTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		otIDs := "ot1,ot2"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{}, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types/"+otIDs, nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Internal metric reads select query authorization for the original caller", func() {
			account := interfaces.AccountInfo{ID: "user1", Type: "user"}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, interfaces.MAIN_BRANCH).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypesByIDs(gomock.Cond(func(ctx context.Context) bool {
				return permission.IsMetricExecutionModelRead(ctx) && ctx.Value(interfaces.ACCOUNT_INFO_KEY) == account
			}), nil, knID, interfaces.MAIN_BRANCH, []string{"ot1"}).Return([]*interfaces.ObjectType{}, nil)

			req := httptest.NewRequest(http.MethodGet,
				"/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types/ot1?branch=main", nil)
			req.Header.Set("X-Bkn-Model-Purpose", "metric-execution")
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, account.ID)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, account.Type)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ObjectTypeRestHandler_GetObjectTypesFiltersExternalProperties(t *testing.T) {
	Convey("Test ObjectTypeHandler GetObjectTypes filters external properties\n", t, func() {
		test := setGinMode()
		defer test()
		handler, mockCtrl, _, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		objectTypes := []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1"},
		}}
		filteredObjectTypes := []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1"},
		}}

		kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, interfaces.MAIN_BRANCH).Return(knID, true, nil)
		ots.EXPECT().GetObjectTypesByIDs(gomock.Cond(func(ctx context.Context) bool {
			return !permission.IsMetricExecutionModelRead(ctx)
		}), nil, knID, interfaces.MAIN_BRANCH, []string{"ot1"}).Return(objectTypes, nil)
		ots.EXPECT().FilterObjectTypesForRead(gomock.Any(), knID, objectTypes).Return(filteredObjectTypes, nil)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/knowledge-networks/kn1/object-types/ot1", nil)
		c.Request.Header.Set("X-Bkn-Model-Purpose", "metric-execution")
		c.Params = gin.Params{{Key: "kn_id", Value: knID}, {Key: "ot_ids", Value: "ot1"}}

		handler.GetObjectTypes(c, hydra.Visitor{ID: "user1", Type: hydra.VisitorType_User}, true)

		So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
	})
}

func Test_ObjectTypeRestHandler_SearchObjectTypesByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler SearchObjectTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		query := interfaces.ConceptsQuery{Limit: 10}

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().SearchObjectTypes(gomock.Any(), gomock.Any()).Return(interfaces.ObjectTypes{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/object-types", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ObjectTypeRestHandler_GetObjectTypeSampleDataByIn(t *testing.T) {
	Convey("Test ObjectTypeHandler GetObjectTypeSampleDataByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ots, _, _, kns := newObjectTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		otID := "ot1"
		baseURL := "/api/bkn-backend/in/v1/knowledge-networks/" + knID + "/object-types/" + otID + "/sample-data"

		Convey("Success with search_after\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, interfaces.MAIN_BRANCH).Return(knID, true, nil)
			ots.EXPECT().GetObjectTypeSampleData(gomock.Any(), knID, interfaces.MAIN_BRANCH, otID, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, _ string, _ string, query interfaces.ObjectTypeSampleDataQueryParams) (*interfaces.ObjectTypeSampleData, error) {
					So(query.Limit, ShouldEqual, 10)
					So(query.Offset, ShouldEqual, 0)
					So(query.NeedTotal, ShouldBeFalse)
					So(query.SearchAfter, ShouldResemble, []any{"cursor-1", float64(2)})
					return &interfaces.ObjectTypeSampleData{}, nil
				})

			req := httptest.NewRequest(http.MethodGet, baseURL+"?limit=10&need_total=false&search_after="+url.QueryEscape(`["cursor-1",2]`), nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Failed when search_after is not JSON array\n", func() {
			req := httptest.NewRequest(http.MethodGet, baseURL+"?search_after=cursor-1", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}

func Test_ObjectTypeRestHandler_HandleObjectTypeGetOverride_default(t *testing.T) {
	Convey("Test HandleObjectTypeGetOverride default method branch\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		knID := "kn1"

		Convey("HandleObjectTypeGetOverrideByIn returns 400 for invalid method override\n", func() {
			url := "/api/bkn-backend/in/v1/knowledge-networks/" + knID + "/object-types"
			req := httptest.NewRequest(http.MethodPost, url, nil)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodPut)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("HandleObjectTypeGetOverrideByEx returns 400 for invalid method override\n", func() {
			url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types"
			req := httptest.NewRequest(http.MethodPost, url, nil)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodPut)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}

func Test_ObjectTypeRestHandler_DeleteObjectTypes_extraCases(t *testing.T) {
	Convey("Test ObjectTypeHandler DeleteObjectTypes extra cases\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ots := bmock.NewMockObjectTypeService(mockCtrl)
		rts := bmock.NewMockRelationTypeService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewObjectTypeRestHandler(appSetting, as, ots, rts, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		otIDs := "ot1"
		baseURL := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/object-types/" + otIDs

		Convey("Failed when CheckKNExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, httpErr)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when force_delete has invalid value\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			req := httptest.NewRequest(http.MethodDelete, baseURL+"?force_delete=notbool", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when CheckObjectTypeExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ObjectType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("", false, httpErr)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when ListRelationTypes returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ObjectType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("ot1", true, nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return(nil, 0, httpErr)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when object type is bound by relation type\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("ot1", true, nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{
				{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTName: "rt1"}},
			}, 1, nil)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when ListActionTypes returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ObjectType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("ot1", true, nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, 0, httpErr)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when object type is bound by action type\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), knID, gomock.Any(), "ot1").Return("ot1", true, nil)
			rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{}, 0, nil)
			ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{
				{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATName: "at1", OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"}}},
			}, 1, nil)
			req := httptest.NewRequest(http.MethodDelete, baseURL, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}
