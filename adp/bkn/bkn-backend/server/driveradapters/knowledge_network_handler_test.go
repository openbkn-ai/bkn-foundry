// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/projectiongrant"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/bkntrace"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func MockNewKnowledgeNetworkRestHandler(appSetting *common.AppSetting,
	as interfaces.AuthService,
	kns interfaces.KNService) (r *restHandler) {

	r = &restHandler{
		appSetting: appSetting,
		as:         as,
		kns:        kns,
	}
	return r
}

func TestKnowledgeNetworkProjectionReadRequiresGrantForClaimedNetwork(t *testing.T) {
	test := setGinMode()
	defer test()

	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_ISSUER", "trace-core-projection")
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_AUDIENCE", "bkn-projection-read")
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_PUBLIC_KEYS", "key-1="+base64.StdEncoding.EncodeToString(publicKey))
	verifier, err := bkntrace.NewProjectionGrantVerifierFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token, err := projectiongrant.Sign(projectiongrant.Claims{
		Version: 1, Issuer: "trace-core-projection", KeyID: "key-1", Audience: "bkn-projection-read",
		EventID: "event-1", InteractionID: "interaction-1", FactsHash: "facts-1",
		KnowledgeNetworkIDs: []string{"kn-allowed"}, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}, privateKey)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	kns := bmock.NewMockKNService(ctrl)
	handler := &restHandler{kns: kns, projectionGrantVerifier: &verifier}
	engine := gin.New()
	engine.GET("/api/bkn-backend/in/v1/trace/projection/knowledge-networks/:kn_id", handler.GetKNByProjectionGrant)

	kns.EXPECT().ExportKNForProjection(gomock.Any(), "kn-allowed").Return(&interfaces.KN{
		KNID: "kn-allowed", KNName: "Allowed",
		ObjectMetrics: []*interfaces.ObjectMetricRecordV1{
			{Definition: interfaces.ObjectMetricDefinitionV1{ID: "published", Version: 2, Lifecycle: interfaces.ObjectMetricLifecycleV1{Status: "published"}}},
			{Definition: interfaces.ObjectMetricDefinitionV1{ID: "deprecated", Version: 1, Lifecycle: interfaces.ObjectMetricLifecycleV1{Status: "deprecated"}}},
			{Definition: interfaces.ObjectMetricDefinitionV1{ID: "draft", Version: 3, Lifecycle: interfaces.ObjectMetricLifecycleV1{Status: "draft"}}},
		},
	}, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/trace/projection/knowledge-networks/kn-allowed", nil)
	request.Header.Set(projectionGrantHeader, token)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("claimed network response = %d, want 200", response.Code)
	}
	var projection struct {
		ObjectMetrics []interfaces.ObjectMetricRecordV1 `json:"object_metrics"`
	}
	if err := jsoncodec.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	if len(projection.ObjectMetrics) != 2 || projection.ObjectMetrics[0].Definition.ID != "published" ||
		projection.ObjectMetrics[0].Definition.Version != 2 || projection.ObjectMetrics[1].Definition.ID != "deprecated" {
		t.Fatalf("projection object metrics = %#v, want published and deprecated V1 only", projection.ObjectMetrics)
	}

	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/trace/projection/knowledge-networks/kn-allowed", nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/trace/projection/knowledge-networks/kn-other", nil)
			r.Header.Set(projectionGrantHeader, token)
			return r
		}(),
	} {
		response = httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("ungranted projection read response = %d, want 404", response.Code)
		}
	}

	// The ontology-manager compatibility alias must not expose this internal route.
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ontology-manager/in/v1/trace/projection/knowledge-networks/kn-allowed", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("ontology-manager projection alias response = %d, want 404", response.Code)
	}
}

func TestKnowledgeNetworkProjectionReadHidesSourceFailures(t *testing.T) {
	test := setGinMode()
	defer test()

	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_ISSUER", "trace-core-projection")
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_AUDIENCE", "bkn-projection-read")
	t.Setenv("BKN_TRACE_PROJECTION_GRANT_PUBLIC_KEYS", "key-1="+base64.StdEncoding.EncodeToString(publicKey))
	verifier, err := bkntrace.NewProjectionGrantVerifierFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	token, err := projectiongrant.Sign(projectiongrant.Claims{
		Version: 1, Issuer: "trace-core-projection", KeyID: "key-1", Audience: "bkn-projection-read",
		EventID: "event-1", InteractionID: "interaction-1", FactsHash: "facts-1",
		KnowledgeNetworkIDs: []string{"kn-allowed"}, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}, privateKey)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	kns := bmock.NewMockKNService(ctrl)
	kns.EXPECT().ExportKNForProjection(gomock.Any(), "kn-allowed").Return(nil, errors.New("database unavailable"))
	handler := &restHandler{kns: kns, projectionGrantVerifier: &verifier}
	engine := gin.New()
	engine.GET("/api/bkn-backend/in/v1/trace/projection/knowledge-networks/:kn_id", handler.GetKNByProjectionGrant)

	request := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/trace/projection/knowledge-networks/kn-allowed", nil)
	request.Header.Set(projectionGrantHeader, token)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("source failure response = %d, want 404", response.Code)
	}
	if response.Body.Len() != 0 {
		t.Fatalf("source failure body = %q, want empty", response.Body.String())
	}
}

func Test_KnowledgeNetworkRestHandler_CreateKN(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler CreateKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		url := "/api/bkn-backend/v1/knowledge-networks"

		kn := interfaces.KN{
			KNName: "kn1",
			CommonInfo: interfaces.CommonInfo{
				Comment: "test comment",
			},
			Branch: "main",
		}

		Convey("Success CreateKN \n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("Failed CreateKN ShouldBind Error\n", func() {
			reqParamByte, _ := jsoncodec.Marshal([]interfaces.KN{kn})
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Invalid binding policy\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, url+"?binding_policy=copy", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Detach policy keeps a cypher logic property whole and persists it without dependency lookups\n", func() {
			portableKN := kn
			portableKN.ObjectTypes = []*interfaces.ObjectType{{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object1",
					DataProperties: []*interfaces.DataProperty{{
						Name: "prop1", Type: "string", DisplayName: "prop1",
					}},
					PrimaryKeys: []string{"prop1"},
					DisplayKey:  "prop1",
					LogicProperties: []*interfaces.LogicProperty{{
						Name: "forecast", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER, DisplayName: "forecast",
						DataSource: &interfaces.ResourceInfo{
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER, Statement: "MATCH (n:object1) RETURN count(n)",
						},
					}},
				},
			}}
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), false).
				DoAndReturn(func(_ context.Context, imported *interfaces.KN, _ string, _ bool) (string, error) {
					So(imported.ObjectTypes[0].LogicProperties[0].DataSource.Statement, ShouldEqual, "MATCH (n:object1) RETURN count(n)")
					return "kn1", nil
				})

			reqParamByte, _ := jsoncodec.Marshal(portableKN)
			req := httptest.NewRequest(http.MethodPost, url+"?binding_policy=detach", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("KN name is null\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(interfaces.KN{})
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Request without optional headers succeeds\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})

		Convey("CreateKN failed\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError,
				},
			}

			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", err)

			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

	})
}

func Test_KnowledgeNetworkRestHandler_UpdateKN(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler UpdateKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID

		kn := interfaces.KN{
			KNID:   knID,
			KNName: "kn1",
			Branch: interfaces.MAIN_BRANCH,
		}

		Convey("Success UpdateKN\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("kn2", true, nil)
			kns.EXPECT().CheckKNExistByName(gomock.Any(), kn.KNName, gomock.Any()).Return("", false, nil)
			kns.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		// Studio saves the basic info only; that must not clear the network's skill content.
		Convey("UpdateKN keeps skill content the request leaves out\n", func() {
			for body, keep := range map[string]bool{
				`{"name":"kn1"}`:                     true,
				`{"name":"kn1","skill_content":""}`:  false,
				`{"name":"kn1","skill_content":"s"}`: false,
			} {
				kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("kn1", true, nil)
				kns.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.KN, _ bool) error {
						So(got.KeepSkillContent, ShouldEqual, keep)
						return nil
					})

				req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte(body)))
				req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)

				So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
			}
		})

		// The MCP setting is saved on its own page; saving the basic info elsewhere must not reset it.
		Convey("UpdateKN passes the MCP setting through and leaves it out when the request does\n", func() {
			on, off := true, false
			for body, want := range map[string]*bool{
				`{"name":"kn1"}`: nil,
				`{"name":"kn1","mcp_ignore_local_index":true}`:  &on,
				`{"name":"kn1","mcp_ignore_local_index":false}`: &off,
			} {
				kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("kn1", true, nil)
				kns.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.KN, _ bool) error {
						So(got.MCPIgnoreLocalIndex, ShouldResemble, want)
						return nil
					})

				req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte(body)))
				req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)

				So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
			}
		})

		Convey("UpdateKN rejects an MCP setting that is not a boolean\n", func() {
			body := `{"name":"kn1","mcp_ignore_local_index":"yes"}`
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte(body)))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed UpdateKN ShouldBind Error\n", func() {
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader([]byte("invalid json")))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("", false, nil)

			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPut, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_DeleteKN(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler DeleteKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID

		Convey("Success DeleteKN\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
			}, nil)
			kns.EXPECT().DeleteKN(gomock.Any(), gomock.Any()).Return(nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, nil)

			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_QueryKNNamesByIDs(t *testing.T) {
	Convey("Test QueryKNNamesByIDs", t, func() {
		test := setGinMode()
		defer test()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		handler := MockNewKnowledgeNetworkRestHandler(&common.AppSetting{}, as, kns)
		engine := gin.New()
		handler.RegisterPublic(engine)

		Convey("Rejects an unauthenticated request", func() {
			as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, errors.New("invalid token"))
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/v1/knowledge-networks/names",
				bytes.NewBufferString(`{"ids":["kn1"]}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusUnauthorized)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_ListKNs(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler ListKNs\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		url := "/api/bkn-backend/v1/knowledge-networks"

		Convey("Success ListKNs\n", func() {
			kns.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return([]*interfaces.KN{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, url+"", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Request without optional headers succeeds\n", func() {
			kns.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return([]*interfaces.KN{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_GetKN(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler GetKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID

		Convey("Success GetKN\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{}, nil)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Export returns JSON with a download filename\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, interfaces.MAIN_BRANCH, interfaces.Mode_Export).
				Return(&interfaces.KN{KNID: knID, KNName: "orders-network"}, nil)

			req := httptest.NewRequest(http.MethodGet, url+"?mode=export", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			So(w.Header().Get("Content-Type"), ShouldEqual, "application/json")
			So(w.Header().Get("Content-Disposition"), ShouldContainSubstring, "orders-network.json")
			So(w.Body.String(), ShouldContainSubstring, `"name":"orders-network"`)
		})

		Convey("Export returns an ASCII fallback and UTF-8 filename for a Chinese network name\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, interfaces.MAIN_BRANCH, interfaces.Mode_Export).
				Return(&interfaces.KN{KNID: knID, KNName: "订单网络"}, nil)

			req := httptest.NewRequest(http.MethodGet, url+"?mode=export", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			So(w.Header().Get("Content-Disposition"), ShouldEqual,
				`attachment; filename="kn1.json"; filename*=utf-8''%E8%AE%A2%E5%8D%95%E7%BD%91%E7%BB%9C.json`)
			So(w.Body.String(), ShouldContainSubstring, `"name":"订单网络"`)
		})

		Convey("KN not found\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusNotFound,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_KnowledgeNetwork_NotFound,
				},
			}

			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, err)

			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_GetRelationTypePaths(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler GetRelationTypePaths\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID + "/relation-type-paths"

		query := interfaces.RelationTypePathsBaseOnSource{
			SourceObjecTypeId: "ot1",
			Direction:         interfaces.DIRECTION_FORWARD,
			PathLength:        2,
		}

		Convey("Success GetRelationTypePaths\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{
				KNID:   knID,
				KNName: "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}, nil)
			kns.EXPECT().GetRelationTypePaths(gomock.Any(), gomock.Any()).Return([]interfaces.RelationTypePath{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Failed GetRelationTypePaths ShouldBind Error\n", func() {

			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader([]byte("invalid json")))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("KN not found\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNotFound)
		})
	})
}

func newKNTestHandler(t *testing.T) (*restHandler, *gomock.Controller, *gin.Engine, *bmock.MockKNService) {
	t.Helper()
	mockCtrl := gomock.NewController(t)
	engine := gin.New()
	engine.Use(gin.Recovery())
	appSetting := &common.AppSetting{}
	as := bmock.NewMockAuthService(mockCtrl)
	kns := bmock.NewMockKNService(mockCtrl)
	handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
	handler.RegisterPublic(engine)
	return handler, mockCtrl, engine, kns
}

func Test_KnowledgeNetworkRestHandler_CreateKNByIn(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler CreateKNByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, kns := newKNTestHandler(t)
		defer mockCtrl.Finish()

		Convey("Success\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			kn := interfaces.KN{
				KNName: "kn1",
				CommonInfo: interfaces.CommonInfo{
					Comment: "test comment",
				},
				Branch: "main",
			}
			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusCreated)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_UpdateKNByIn(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler UpdateKNByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, kns := newKNTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().CheckKNExistByID(gomock.Any(), knID, gomock.Any()).Return("kn2", true, nil)
			kns.EXPECT().CheckKNExistByName(gomock.Any(), "kn1", gomock.Any()).Return("", false, nil)
			kns.EXPECT().UpdateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			reqParamByte, _ := jsoncodec.Marshal(interfaces.KN{KNID: knID, KNName: "kn1", Branch: interfaces.MAIN_BRANCH})
			req := httptest.NewRequest(http.MethodPut, "/api/bkn-backend/in/v1/knowledge-networks/"+knID, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusNoContent)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_ListKNsByIn(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler ListKNsByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, kns := newKNTestHandler(t)
		defer mockCtrl.Finish()

		Convey("Success\n", func() {
			kns.EXPECT().ListKNs(gomock.Any(), gomock.Any()).Return([]*interfaces.KN{}, 0, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks", nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_ListAuthorizationResources(t *testing.T) {
	test := setGinMode()
	defer test()
	_, mockCtrl, engine, kns := newKNTestHandler(t)
	defer mockCtrl.Finish()

	kns.EXPECT().ListAuthorizationResources(gomock.Any(), interfaces.AuthorizationResourcesQuery{
		PaginationQueryParameters: interfaces.PaginationQueryParameters{
			Offset: 0, Limit: 10, Sort: "f_name", Direction: interfaces.ASC_DIRECTION,
		},
		Name:   "supply",
		Branch: interfaces.MAIN_BRANCH,
	}).Return([]*interfaces.AuthorizationResource{{ID: "kn-1", Name: "Supply"}}, 1, nil)

	req := httptest.NewRequest(http.MethodGet,
		"/api/bkn-backend/in/v1/authorization-resources?name=%20supply%20&sort=name&direction=asc", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if w.Body.String() == "" || !strings.Contains(w.Body.String(), `"id":"kn-1"`) ||
		!strings.Contains(w.Body.String(), `"total":1`) {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
}

func TestListActionAuthorizationResourcesWithoutActionTypeService(t *testing.T) {
	_, _, engine, _ := newKNTestHandler(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/bkn-backend/in/v1/authorization-resources?resource_type=action_type&parent_type=knowledge_network&parent_id=kn-1", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "response: %s", w.Body.String())
	require.JSONEq(t, `{"entries":[],"total":0}`, w.Body.String())
}

func Test_KnowledgeNetworkRestHandler_ListAuthorizationResourcesRejectsUnsupportedSort(t *testing.T) {
	test := setGinMode()
	defer test()
	_, mockCtrl, engine, _ := newKNTestHandler(t)
	defer mockCtrl.Finish()

	req := httptest.NewRequest(http.MethodGet,
		"/api/bkn-backend/in/v1/authorization-resources?sort=update_time", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestKnowledgeNetworkRestHandlerListsChildAuthorizationResourcesWithoutAccount(t *testing.T) {
	test := setGinMode()
	defer test()
	handler, mockCtrl, engine, _ := newKNTestHandler(t)
	defer mockCtrl.Finish()
	objectTypes := bmock.NewMockObjectTypeService(mockCtrl)
	handler.ots = objectTypes
	objectTypes.EXPECT().ListObjectTypes(gomock.Any(), nil, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ *sql.Tx, query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, int, error) {
			if !interfaces.IsAuthorizationResourceCatalog(ctx) {
				t.Fatal("authorization resource catalog marker is missing")
			}
			if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
				t.Fatal("internal catalog must not synthesize an account")
			}
			if query.KNID != "kn-1" || query.NamePattern != "order" {
				t.Fatalf("query = %+v", query)
			}
			return []*interfaces.ObjectType{{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "order", OTName: "Order"}}}, 1, nil
		})
	req := httptest.NewRequest(http.MethodGet,
		"/api/bkn-backend/in/v1/authorization-resources?resource_type=object_type&parent_type=knowledge_network&parent_id=kn-1&name=order&sort=name&direction=asc", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"kn-1/order"`) {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
}

func Test_KnowledgeNetworkRestHandler_GetKNByIn(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler GetKNByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, kns := newKNTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"

		Convey("Success\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{}, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/knowledge-networks/"+knID, nil)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_GetRelationTypePathsByIn(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler GetRelationTypePathsByIn\n", t, func() {
		test := setGinMode()
		defer test()
		_, mockCtrl, engine, kns := newKNTestHandler(t)
		defer mockCtrl.Finish()

		knID := "kn1"
		query := interfaces.RelationTypePathsBaseOnSource{
			SourceObjecTypeId: "ot1",
			Direction:         interfaces.DIRECTION_FORWARD,
			PathLength:        2,
		}

		Convey("Success\n", func() {
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{
				KNID: knID, KNName: "kn1", Branch: interfaces.MAIN_BRANCH,
			}, nil)
			kns.EXPECT().GetRelationTypePaths(gomock.Any(), gomock.Any()).Return([]interfaces.RelationTypePath{}, nil)

			reqParamByte, _ := jsoncodec.Marshal(query)
			req := httptest.NewRequest(http.MethodPost, "/api/bkn-backend/in/v1/knowledge-networks/"+knID+"/relation-type-paths", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			req.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, http.MethodGet)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user1")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_CreateKN_extraCases(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler CreateKN extra cases\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)

		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		url := "/api/bkn-backend/v1/knowledge-networks"
		kn := interfaces.KN{KNName: "kn1", Branch: "main"}

		Convey("Failed when validate_dependency has invalid value\n", func() {
			reqParamByte, _ := jsoncodec.Marshal(kn)
			req := httptest.NewRequest(http.MethodPost, url+"?validate_dependency=notabool", bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when ModuleType is set to non-KN value\n", func() {
			knWithBadType := interfaces.KN{KNName: "kn1", Branch: "main", ModuleType: "object_type"}
			reqParamByte, _ := jsoncodec.Marshal(knWithBadType)
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(reqParamByte))
			req.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusForbidden)
		})
	})
}

func Test_KnowledgeNetworkRestHandler_DeleteKN_extraCases(t *testing.T) {
	Convey("Test KnowledgeNetworkHandler DeleteKN extra cases\n", t, func() {
		test := setGinMode()
		defer test()
		engine := gin.New()
		engine.Use(gin.Recovery())
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		handler := MockNewKnowledgeNetworkRestHandler(appSetting, as, kns)
		handler.RegisterPublic(engine)
		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)
		knID := "kn1"
		url := "/api/bkn-backend/v1/knowledge-networks/" + knID

		Convey("Failed when GetKNByID returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError},
			}
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(nil, httpErr)
			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Failed when DeleteKN service returns error\n", func() {
			httpErr := &httperrors.HTTPError{
				HTTPCode:  http.StatusInternalServerError,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError},
			}
			kns.EXPECT().GetKNByID(gomock.Any(), knID, gomock.Any(), gomock.Any()).Return(&interfaces.KN{
				KNID: knID, KNName: "kn1",
			}, nil)
			kns.EXPECT().DeleteKN(gomock.Any(), gomock.Any()).Return(httpErr)
			req := httptest.NewRequest(http.MethodDelete, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func TestKnowledgeNetworkMutationSummaryIsBoundedAndDoesNotContainDefinitions(t *testing.T) {
	secretDefinition := "sensitive-business-definition"
	summary := knowledgeNetworkMutationSummary(&interfaces.KN{
		KNID:   "kn-1",
		KNName: secretDefinition,
		ObjectTypes: []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-1", OTName: secretDefinition},
		}},
		ConceptGroups: []*interfaces.ConceptGroup{{
			CGID: "cg-1", ObjectTypeIDs: []string{"ot-1", "ot-2"},
		}},
	}, interfaces.ImportMode_Overwrite, "preserve", 4096)

	if strings.Contains(summary, secretDefinition) {
		t.Fatalf("summary leaked a business definition: %s", summary)
	}
	for _, expected := range []string{
		"operation_kind=knowledge_network_import",
		"kn_id=kn-1",
		"branch=main",
		"request_bytes=4096",
		"import_mode=overwrite",
		"object_types=1",
		"concept_groups=1",
		"member_references=2",
	} {
		if !strings.Contains(summary, expected) {
			t.Fatalf("summary %q does not contain %q", summary, expected)
		}
	}
}
