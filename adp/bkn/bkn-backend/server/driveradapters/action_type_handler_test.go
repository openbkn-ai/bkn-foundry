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
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

func TestActionTypeNullConstantsReadback(t *testing.T) {
	handler, _, engine, ats, kns := newActionTypeTestHandler(t)
	handler.as.(*bmock.MockAuthService).EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

	const knID, actionID, branch = "kn1", "notify", "main"
	const collection = "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types"
	const detail = collection + "/" + actionID
	kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, branch).AnyTimes().Return(knID, true, nil)
	ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, branch, actionID).Return("Notify", true, nil)

	// Round-trip through the existing parameter storage representation in the service mock.
	var saved *interfaces.ActionType
	ats.EXPECT().UpdateActionType(gomock.Any(), gomock.Any(), gomock.Any(), false).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, action *interfaces.ActionType, _ bool) error {
			data, err := jsoncodec.Marshal(action.Parameters)
			if err != nil {
				return err
			}
			stored := *action
			stored.Parameters = nil
			saved = &stored
			return common.UnmarshalStoredJSON(data, &saved.Parameters)
		})
	payload := `{
		"name":"Notify","action_type":"add","operation_config":{"type":"tool"},
		"parameters":[
			{"name":"nullable","type":"boolean","value_from":"const","value":null},
			{"name":"legacy","type":"object","value_from":"const"},
			{"name":"disabled","type":"boolean","value_from":"const","value":false},
			{"name":"zero","type":"integer","value_from":"const","value":0},
			{"name":"large","type":"integer","value_from":"const","value":9007199254740993},
			{"name":"empty","type":"string","value_from":"const","value":""},
			{"name":"literal","type":"string","value_from":"const","value":"null"},
			{"name":"items","type":"array","value_from":"const","value":[1]},
			{"name":"options","type":"object","value_from":"const","value":{"enabled":false}},
			{"name":"recipient","type":"string","value_from":"input"}
		]
	}`
	put := httptest.NewRequest(http.MethodPut, detail+"?branch=main&strict_mode=false", bytes.NewBufferString(payload))
	put.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
	update := httptest.NewRecorder()
	engine.ServeHTTP(update, put)
	if update.Code != http.StatusNoContent {
		t.Fatalf("PUT status = %d, body = %s", update.Code, update.Body)
	}

	assertValues := func(t *testing.T, req *http.Request, expectedInput string) {
		t.Helper()
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("read status = %d, body = %s", response.Code, response.Body)
		}
		var result struct {
			Entries []struct {
				Parameters []struct {
					Name  string         `json:"name"`
					Value jsontext.Value `json:"value"`
				} `json:"parameters"`
			} `json:"entries"`
		}
		if err := jsoncodec.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"nullable": "null", "legacy": "null", "disabled": "false", "zero": "0",
			"large": "9007199254740993", "empty": `""`, "literal": `"null"`,
			"items": "[1]", "options": `{"enabled":false}`, "recipient": expectedInput,
		}
		if len(result.Entries) != 1 || len(result.Entries[0].Parameters) != len(want) {
			t.Fatalf("unexpected response: %s", response.Body)
		}
		for _, parameter := range result.Entries[0].Parameters {
			expected, exists := want[parameter.Name]
			if !exists || string(parameter.Value) != expected {
				t.Errorf("%s value = %q, want %q (empty means omitted)", parameter.Name, string(parameter.Value), expected)
			}
			delete(want, parameter.Name)
		}
	}

	t.Run("detail after save", func(t *testing.T) {
		ats.EXPECT().GetActionTypesByIDs(gomock.Any(), knID, branch, []string{actionID}).Return([]*interfaces.ActionType{saved}, nil)
		assertValues(t, httptest.NewRequest(http.MethodGet, detail+"?branch=main", nil), "")
	})
	t.Run("list and search", func(t *testing.T) {
		entries := []*interfaces.ActionType{saved}
		ats.EXPECT().ListActionTypeSummaries(gomock.Any(), gomock.Any()).Return(entries, 1, nil)
		assertValues(t, httptest.NewRequest(http.MethodGet, collection+"?branch=main", nil), "")

		ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{Entries: entries}, nil)
		search := httptest.NewRequest(http.MethodPost, collection+"?branch=main", bytes.NewBufferString("{}"))
		search.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
		search.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
		assertValues(t, search, "")
	})
	t.Run("detail after BKN archive round trip", func(t *testing.T) {
		if saved.Parameters[0].Value != nil || saved.Parameters[1].Value != nil {
			t.Fatal("HTTP read mutated the saved action parameters")
		}
		doc := &bknsdk.BknNetwork{
			BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{Type: "network", ID: knID, Name: "Null constants"},
			ActionTypes:           []*bknsdk.BknActionType{logics.ToBKNActionType(saved)},
		}
		var archive bytes.Buffer
		if err := bknsdk.WriteNetworkToTar(doc, &archive); err != nil {
			t.Fatal(err)
		}
		imported, err := bknsdk.LoadNetworkFromTar(&archive)
		if err != nil {
			t.Fatal(err)
		}
		if len(imported.ActionTypes) != 1 {
			t.Fatalf("imported %d action types, want 1", len(imported.ActionTypes))
		}
		restored := logics.ToADPActionType(knID, branch, imported.ActionTypes[0])
		ats.EXPECT().GetActionTypesByIDs(gomock.Any(), knID, branch, []string{actionID}).Return([]*interfaces.ActionType{restored}, nil)
		// BKN imports the blank input parameter cell as an empty string.
		assertValues(t, httptest.NewRequest(http.MethodGet, detail+"?branch=main", nil), `""`)
	})
}

func MockNewActionTypeRestHandler(appSetting *common.AppSetting,
	as interfaces.AuthService,
	ats interfaces.ActionTypeService,
	kns interfaces.KNService) (r *restHandler) {

	r = &restHandler{
		appSetting: appSetting,
		as:         as,
		ats:        ats,
		kns:        kns,
	}
	return r
}

func Test_ActionTypeRestHandler_CreateActionTypes(t *testing.T) {
	Convey("Test ActionTypeHandler CreateActionTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types"

		actionType := &interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID:         "at1",
				ATName:       "action1",
				ObjectTypeID: "ot1",
				ActionType:   interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
			},
		}
		requestData := struct {
			Entries []*interfaces.ActionType `json:"entries"`
		}{
			Entries: []*interfaces.ActionType{actionType},
		}

		Convey("Success CreateActionTypes \n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"at1"}, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("Failed CreateActionTypes ShouldBind Error\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			reqParamByte, _ := jsoncodec.Marshal([]interfaces.ActionType{*actionType})
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Empty entries\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			emptyRequestData := struct {
				Entries []*interfaces.ActionType `json:"entries"`
			}{
				Entries: []*interfaces.ActionType{},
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
					ErrorCode: berrors.BknBackend_ActionType_InternalError,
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

		Convey("CreateActionTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ActionType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, err)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("CreateActionTypesByIn - Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"at1"}, nil)

			urlIn := "/api/bkn-backend/in/v1/knowledge-networks/" + knID + "/action-types"
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, urlIn, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})
	})
}

func Test_ActionTypeRestHandler_UpdateActionType(t *testing.T) {
	Convey("Test ActionTypeHandler UpdateActionType\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		atID := "at1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types/" + atID

		actionType := interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID:         atID,
				ATName:       "action1",
				ObjectTypeID: "ot1",
				ActionType:   interfaces.ACTION_TYPE_MODIFY, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
			},
		}

		Convey("Success UpdateActionType\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_action1", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return("", false, nil)
			ats.EXPECT().UpdateActionType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("Failed UpdateActionType ShouldBind Error\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)

			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte("invalid json")))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ActionType not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("UpdateActionTypeByIn - Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_action1", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return("", false, nil)
			ats.EXPECT().UpdateActionType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			urlIn := "/api/bkn-backend/in/v1/knowledge-networks/" + knID + "/action-types/" + atID
			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, urlIn, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})
	})
}

func Test_ActionTypeRestHandler_DeleteActionTypes(t *testing.T) {
	Convey("Test ActionTypeHandler DeleteActionTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		atIDs := "at1,at2"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types/" + atIDs

		Convey("Success DeleteActionTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at1").Return("action1", true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at2").Return("action2", true, nil)
			ats.EXPECT().DeleteActionTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("ActionType not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at1").Return("action1", true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at2").Return("", false, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func Test_ActionTypeRestHandler_ListActionTypes(t *testing.T) {
	Convey("Test ActionTypeHandler ListActionTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types"

		Convey("Success ListActionTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().ListActionTypeSummaries(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("An excluded operation kind reaches the query\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			var got interfaces.ActionTypesQueryParams
			ats.EXPECT().ListActionTypeSummaries(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, query interfaces.ActionTypesQueryParams) ([]*interfaces.ActionType, int, error) {
					got = query
					return []*interfaces.ActionType{}, 0, nil
				})

			req := httptest.NewRequest(http.MethodGet, url+"?exclude_operation_kind=event", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			So(got.ExcludeOperationKind, ShouldEqual, "event")
		})

		Convey("An unknown excluded operation kind is refused\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).AnyTimes().Return(knID, true, nil)

			req := httptest.NewRequest(http.MethodGet, url+"?exclude_operation_kind=recognition", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})

	})
}

func Test_ActionTypeRestHandler_GetActionTypes(t *testing.T) {
	Convey("Test ActionTypeHandler GetActionTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		atIDs := "at1,at2"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types/" + atIDs

		Convey("Success GetActionTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().GetActionTypesByIDs(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:       "at1",
						ATName:     "action1",
						ActionType: interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
					},
				},
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:       "at2",
						ATName:     "action2",
						ActionType: interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
					},
				},
			}, nil)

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

		Convey("GetActionTypesByIDs failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ActionType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().GetActionTypesByIDs(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, err)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

	})
}

func Test_ActionTypeRestHandler_SearchActionTypes(t *testing.T) {
	Convey("Test ActionTypeHandler SearchActionTypes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types"

		query := interfaces.ConceptsQuery{
			Limit: 10,
		}

		Convey("Success SearchActionTypes\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Failed SearchActionTypes ShouldBind Error\n", func() {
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

		Convey("SearchActionTypes failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_ActionType_InternalError,
				},
			}

			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{}, err)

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

func Test_ActionTypeRestHandler_HandleActionTypeGetOverride(t *testing.T) {
	Convey("Test ActionTypeHandler HandleActionTypeGetOverrideByEx\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		urlEx := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types"

		actionType := &interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID:         "at1",
				ATName:       "action1",
				ObjectTypeID: "ot1",
				ActionType:   interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
			},
		}
		requestData := struct {
			Entries []*interfaces.ActionType `json:"entries"`
		}{
			Entries: []*interfaces.ActionType{actionType},
		}

		Convey("HandleActionTypeGetOverrideByEx - Success with POST method (default)\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"at1"}, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, urlEx, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("HandleActionTypeGetOverrideByEx - Success with GET override method\n", func() {
			query := interfaces.ConceptsQuery{
				Limit: 10,
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, urlEx, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("HandleActionTypeGetOverrideByEx - Failed with invalid override method\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, urlEx, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "PUT")
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}

func newActionTypeTestHandler(t *testing.T) (*restHandler, *gomock.Controller, *gin.Engine, *bmock.MockActionTypeService, *bmock.MockKNService) {
	t.Helper()
	mockCtrl := gomock.NewController(t)
	engine := gin.New()
	engine.Use(gin.Recovery())
	appSetting := &common.AppSetting{}
	as := bmock.NewMockAuthService(mockCtrl)
	ats := bmock.NewMockActionTypeService(mockCtrl)
	kns := bmock.NewMockKNService(mockCtrl)
	handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
	handler.RegisterPublic(engine)
	return handler, mockCtrl, engine, ats, kns
}

func Test_ActionTypeRestHandler_CreateActionTypesByIn(t *testing.T) {
	Convey("Test ActionTypeHandler CreateActionTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"at1"}, nil)

			actionType := &interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         "at1",
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			requestData := struct {
				Entries []*interfaces.ActionType `json:"entries"`
			}{
				Entries: []*interfaces.ActionType{actionType},
			}
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/action-types", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})
	})
}

func Test_ActionTypeRestHandler_UpdateActionTypeByIn(t *testing.T) {
	Convey("Test ActionTypeHandler UpdateActionTypeByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		atID := "at1"

		Convey("Success\n", func() {
			actionType := interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         atID,
					ATName:       "action1",
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_action1", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return("", false, nil)
			ats.EXPECT().UpdateActionType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/action-types/"+atID, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})
	})
}

func Test_ActionTypeRestHandler_ListActionTypesByIn(t *testing.T) {
	Convey("Test ActionTypeHandler ListActionTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().ListActionTypeSummaries(gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/action-types", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ActionTypeRestHandler_GetActionTypesByIn(t *testing.T) {
	Convey("Test ActionTypeHandler GetActionTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		atIDs := "at1,at2"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().GetActionTypesByIDs(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return([]*interfaces.ActionType{}, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/action-types/"+atIDs, nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ActionTypeRestHandler_SearchActionTypesByIn(t *testing.T) {
	Convey("Test ActionTypeHandler SearchActionTypesByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{}, nil)

			query := interfaces.ConceptsQuery{Limit: 10}
			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/action-types", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_ActionTypeRestHandler_HandleActionTypeGetOverrideByIn(t *testing.T) {
	Convey("Test ActionTypeHandler HandleActionTypeGetOverrideByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, ats, kns := newActionTypeTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		urlIn := "/api/bkn-backend/in/v1/knowledge-networks/" + knID + "/action-types"

		actionType := &interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID:         "at1",
				ATName:       "action1",
				ObjectTypeID: "ot1",
				ActionType:   interfaces.ACTION_TYPE_ADD, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
			},
		}
		requestData := struct {
			Entries []*interfaces.ActionType `json:"entries"`
		}{
			Entries: []*interfaces.ActionType{actionType},
		}

		Convey("HandleActionTypeGetOverrideByIn - Success with POST method (default)\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CreateActionTypes(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"at1"}, nil)

			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, urlIn, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("HandleActionTypeGetOverrideByIn - Success with GET override method\n", func() {
			query := interfaces.ConceptsQuery{
				Limit: 10,
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().SearchActionTypes(gomock.Any(), gomock.Any()).Return(interfaces.ActionTypes{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, urlIn, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("HandleActionTypeGetOverrideByIn - Failed with invalid override method\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(requestData)
			req := httptest.NewRequest(http.MethodPost, urlIn, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "PUT")
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})
	})
}

func Test_ActionTypeRestHandler_UpdateActionType_extraCases(t *testing.T) {
	Convey("Test ActionTypeHandler UpdateActionType extra cases\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		atID := "at1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types/" + atID

		actionType := interfaces.ActionType{
			ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
				ATID:         atID,
				ATName:       "action1",
				ObjectTypeID: "ot1",
				ActionType:   interfaces.ACTION_TYPE_MODIFY, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
			},
		}

		Convey("Failed when CheckKNExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, httpErr)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when CheckActionTypeExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("", false, httpErr)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed ValidateActionType with empty ATName\n", func() {
			atNoName := interfaces.ActionType{
				ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
					ATID:         atID,
					ObjectTypeID: "ot1",
					ActionType:   interfaces.ACTION_TYPE_MODIFY, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
				},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_action1", true, nil)

			reqParamByte, _ := jsoncodec.Marshal(atNoName)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when CheckActionTypeExistByName returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_name", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return("", false, httpErr)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when action type name already exists\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_name", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return(atID, true, nil)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusForbidden)
		})

		Convey("Failed when UpdateActionType service returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), atID).Return("old_name", true, nil)
			ats.EXPECT().CheckActionTypeExistByName(gomock.Any(), knID, gomock.Any(), actionType.ATName).Return("", false, nil)
			ats.EXPECT().UpdateActionType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(httpErr)

			reqParamByte, _ := jsoncodec.Marshal(actionType)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func Test_ActionTypeRestHandler_DeleteActionTypes_extraCases(t *testing.T) {
	Convey("Test ActionTypeHandler DeleteActionTypes extra cases\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		ats := bmock.NewMockActionTypeService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewActionTypeRestHandler(appSetting, as, ats, kns)
		handler.RegisterPublic(engine)

		knID := "kn1"
		atIDs := "at1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/action-types/" + atIDs

		Convey("Failed when VerifyToken returns error\n", func() {
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, fmt.Errorf("token invalid"))

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusUnauthorized)
		})

		Convey("Failed when CheckKNExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, nil)
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, httpErr)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when CheckActionTypeExistByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, nil)
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at1").Return("", false, httpErr)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when DeleteActionTypesByIDs service returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_ActionType_InternalError},
			}
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, nil)
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return(knID, true, nil)
			ats.EXPECT().CheckActionTypeExistByID(gomock.Any(), knID, gomock.Any(), "at1").Return("action1", true, nil)
			ats.EXPECT().DeleteActionTypesByIDs(gomock.Any(), gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(httpErr)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}
