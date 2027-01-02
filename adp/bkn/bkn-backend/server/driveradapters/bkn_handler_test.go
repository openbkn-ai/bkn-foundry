// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func MockNewBKNRestHandler(
	appSetting *common.AppSetting,
	as interfaces.AuthService,
	kns interfaces.KNService,
	bs interfaces.BKNService,
) *restHandler {
	return &restHandler{
		appSetting: appSetting,
		as:         as,
		kns:        kns,
		bs:         bs,
	}
}

// newValidBKNTar creates a minimal valid BKN tar archive for tests.
func newValidBKNTar(t *testing.T) []byte {
	net := &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{
			Type:    "network",
			ID:      "test-net",
			Name:    "Test Network",
			Version: "1.0.0",
		},
	}
	var buf bytes.Buffer
	if err := bknsdk.WriteNetworkToTar(net, &buf); err != nil {
		t.Fatalf("failed to create test BKN tar: %v", err)
	}
	return buf.Bytes()
}

func newObjectMetricBKNTar(t *testing.T) []byte {
	t.Helper()
	net := &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{Type: "network", ID: "test-net", Name: "Test Network"},
		ObjectTypes:           []*bknsdk.BknObjectType{{BknObjectTypeFrontmatter: bknsdk.BknObjectTypeFrontmatter{Type: "object_type", ID: "draft-object", Name: "Draft Object"}}},
		ObjectMetrics:         []json.RawMessage{json.RawMessage(`{"definition":{"id":"metric-1","version":2,"code":"metric_one","name":"Metric One","owner_object_type_id":"draft-object","metric_type":"atomic","specification":{"measure":{"expression":{"node_type":"literal","value_type":"decimal","value":0.1234567890123456789012345}}},"lifecycle":{"status":"draft"}},"kn_id":"source","branch":"old"}`)},
	}
	var buf bytes.Buffer
	if err := bknsdk.WriteNetworkToTar(net, &buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newRemovedObjectMetricFieldBKNTar(t *testing.T) []byte {
	t.Helper()
	net := &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{Type: "network", ID: "test-net", Name: "Test Network"},
		ObjectTypes:           []*bknsdk.BknObjectType{{BknObjectTypeFrontmatter: bknsdk.BknObjectTypeFrontmatter{Type: "object_type", ID: "draft-object", Name: "Draft Object"}}},
		ObjectMetrics: []json.RawMessage{json.RawMessage(
			`{"definition":{"id":"metric-1","version":1,"code":"metric_one","name":"Metric One","owner_object_type_id":"draft-object","metric_type":"atomic","calculation_scope":"object_instance","specification":{"measure":{"aggregation":"identity","property_name":"amount"}},"lifecycle":{"status":"draft"}}}`,
		)},
	}
	var buf bytes.Buffer
	if err := bknsdk.WriteNetworkToTar(net, &buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newLegacyMetricBKNTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for path, content := range map[string]string{
		"network.bkn":        "---\ntype: network\nid: test-net\nname: Test Network\n---\n",
		"metrics/legacy.bkn": "---\ntype: metric\nid: legacy\nname: Legacy\n---\n",
	} {
		if err := w.WriteHeader(&tar.Header{Name: path, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newUnsupportedSpecBKNTar creates an archive that declares a bkn_spec this parser does not read.
func newUnsupportedSpecBKNTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	content := "---\ntype: knowledge_network\nid: test-net\nname: Test Network\nbkn_spec: \"4.0\"\n---\n"
	if err := w.WriteHeader(&tar.Header{Name: "network.bkn", Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newV3BKNTar creates a bkn_spec 3.0 archive whose name property carries the given Required cell,
// with the extra files added.
func newV3BKNTar(t *testing.T, required string, extra map[string]string) []byte {
	t.Helper()
	files := map[string]string{
		"network.bkn": "---\ntype: knowledge_network\nid: test-net\nname: Test Network\ntags: []\nbkn_spec: \"3.0\"\n---\n\n# Test Network\n",
		"object_types/pod.bkn": "---\ntype: object_type\nid: pod\nname: Pod\ntags: []\n---\n\n## ObjectType: Pod\n\n" +
			"### Data Properties\n\n| Name | Display Name | Type | Required | Description | Mapped Field |\n" +
			"|------|--------------|------|----------|-------------|--------------|\n" +
			"| id | ID | string | | | id |\n| name | 名称 | string | " + required + " | | name |\n\n" +
			"### Keys\n\nPrimary Keys: id\nDisplay Key: name\n",
	}
	paths := []string{"network.bkn", "object_types/pod.bkn"}
	for path, content := range extra {
		files[path] = content
		paths = append(paths, path)
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, path := range paths {
		content := files[path]
		if err := w.WriteHeader(&tar.Header{Name: path, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newDraftBKNTar creates an archive whose object type is valid only when strict validation is disabled.
func newDraftBKNTar(t *testing.T) []byte {
	net := &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{
			Type:    "network",
			ID:      "test-net",
			Name:    "Test Network",
			Version: "1.0.0",
		},
		ObjectTypes: []*bknsdk.BknObjectType{{
			BknObjectTypeFrontmatter: bknsdk.BknObjectTypeFrontmatter{
				Type: "object_type",
				ID:   "draft-object",
				Name: "Draft Object",
			},
		}},
	}
	var buf bytes.Buffer
	if err := bknsdk.WriteNetworkToTar(net, &buf); err != nil {
		t.Fatalf("failed to create draft BKN tar: %v", err)
	}
	return buf.Bytes()
}

// newBKNTarWithCapabilities builds a tar whose frontmatter declares one Skill, so a test can tell
// "the section was passed through" apart from "the file never had one".
func newBKNTarWithCapabilities(t *testing.T) []byte {
	net := &bknsdk.BknNetwork{
		BknNetworkFrontmatter: bknsdk.BknNetworkFrontmatter{
			Type:    "network",
			ID:      "test-net",
			Name:    "Test Network",
			Version: "1.0.0",
			Capabilities: &bknsdk.BknCapabilities{
				Skills: []*bknsdk.BknCapabilitySkill{{ID: "skill-1", Name: "交期评估"}},
			},
		},
	}
	var buf bytes.Buffer
	if err := bknsdk.WriteNetworkToTar(net, &buf); err != nil {
		t.Fatalf("failed to create test BKN tar: %v", err)
	}
	return buf.Bytes()
}

// newMultipartRequestWithContentType builds a file-upload request with the specified Content-Type for extension-validation tests.
func newMultipartRequestWithContentType(t *testing.T, url, filename, contentType string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	h.Set("Content-Type", contentType)
	fw, err := mw.CreatePart(h)
	if err != nil {
		t.Fatalf("failed to create form part: %v", err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// newMultipartRequest builds a multipart/form-data request containing a file.
func newMultipartRequest(t *testing.T, url, filename string, content []byte) *http.Request {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func Test_BKNRestHandler_UploadBKN(t *testing.T) {
	Convey("Test BKNHandler UploadBKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		bs := bmock.NewMockBKNService(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)

		handler := MockNewBKNRestHandler(appSetting, as, kns, bs)
		handler.cbs = cbs
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)
		cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Any()).AnyTimes().
			Return(&interfaces.CapabilityImportReport{}, nil, nil)

		url := "/api/bkn-backend/v1/bkns"

		Convey("Preserves the archive compatibility defaults when import options are omitted\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url, "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Passes overwrite and non-strict options to CreateKN\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?import_mode=overwrite&strict_mode=false", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Imports object metric V1 records without changing their version", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
					if len(kn.ObjectMetrics) != 1 || kn.ObjectMetrics[0].Definition.Version != 2 ||
						kn.ObjectMetrics[0].KNID != "test-net" || kn.ObjectMetrics[0].Branch != interfaces.MAIN_BRANCH {
						t.Fatalf("unexpected object metric import: %#v", kn.ObjectMetrics)
					}
					value := kn.ObjectMetrics[0].Definition.Specification.Measure.Expression.Value
					if got, ok := value.(json.Number); !ok || got.String() != "0.1234567890123456789012345" {
						t.Fatalf("imported literal = %#v, want exact json.Number", value)
					}
					return "kn1", nil
				})
			req := newMultipartRequest(t, url, "test.tar", newObjectMetricBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("Rejects removed single-instance fields in object metric records", func() {
			req := newMultipartRequest(t, url, "test.tar", newRemovedObjectMetricFieldBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusBadRequest)
			So(w.Body.String(), ShouldContainSubstring, "calculation_scope")
		})

		Convey("Rejects old metric archives with an explicit error", func() {
			req := newMultipartRequest(t, url, "test.tar", newLegacyMetricBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusBadRequest)
			So(w.Body.String(), ShouldContainSubstring, "legacy metrics")
		})

		Convey("Names the reason when the declared bkn_spec refuses the archive", func() {
			req := newMultipartRequest(t, url, "test.tar", newUnsupportedSpecBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusBadRequest)
			So(w.Body.String(), ShouldContainSubstring, "unsupported bkn_spec")
		})

		Convey("Imports the property declarations of a 3.0 package", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
					props := kn.ObjectTypes[0].DataProperties
					if len(props) != 2 || props[1].Name != "name" || !props[1].Required {
						t.Fatalf("Required of the name property did not reach the import: %#v", props)
					}
					return "kn1", nil
				})
			req := newMultipartRequest(t, url, "test.tar", newV3BKNTar(t, "true", nil))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("Imports the value types and aliases of a 3.0 package", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
					if len(kn.ValueTypes) != 1 || kn.ValueTypes[0].VTID != "phase" || kn.ValueTypes[0].BaseType != "keyword" {
						t.Fatalf("the value type did not reach the import: %#v", kn.ValueTypes)
					}
					var node *interfaces.ObjectType
					for _, ot := range kn.ObjectTypes {
						if ot.OTID == "node" {
							node = ot
						}
					}
					if node == nil || len(node.Aliases) != 1 || node.Aliases[0] != "主机" ||
						len(node.DataProperties) != 1 || len(node.DataProperties[0].Aliases) != 1 {
						t.Fatalf("the object type aliases did not reach the import: %#v", node)
					}
					if len(kn.ActionTypes) != 1 || len(kn.ActionTypes[0].Aliases) != 1 || kn.ActionTypes[0].Aliases[0] != "重启容器组" {
						t.Fatalf("the action type aliases did not reach the import: %#v", kn.ActionTypes)
					}
					return "kn1", nil
				})
			req := newMultipartRequest(t, url, "test.tar", newV3BKNTar(t, "", map[string]string{
				"value_types/phase.bkn": "---\ntype: value_type\nid: phase\nname: 阶段\ntags: []\n---\n\n## ValueType: 阶段\n\n### Definition\n\n```yaml\nbase_type: keyword\n```\n",
				"object_types/node.bkn": "---\ntype: object_type\nid: node\nname: 节点\ntags: []\naliases: [主机]\n---\n\n## ObjectType: 节点\n\n" +
					"### Data Properties\n\n| Name | Display Name | Type | Aliases | Mapped Field |\n|------|--------------|------|---------|--------------|\n" +
					"| host | 主机名 | string | 主机地址 | host |\n\n### Keys\n\nPrimary Keys: host\nDisplay Key: host\n",
				"action_types/restart.bkn": "---\ntype: action_type\nid: restart\nname: 重启\ntags: []\naction_intent: modify\naliases: [重启容器组]\n---\n\n## ActionType: 重启\n\n### Operation Config\n\n```yaml\noperation_config:\n  type: tool\n```\n",
			}))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("Imports the lifecycles and relation declarations of a 3.0 package", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
					var node *interfaces.ObjectType
					for _, ot := range kn.ObjectTypes {
						if ot.OTID == "node" {
							node = ot
						}
					}
					if node == nil || node.Lifecycle == nil || node.Lifecycle.Status != interfaces.LIFECYCLE_DEPRECATED || node.Lifecycle.Reason != "改用主机" {
						t.Fatalf("the object type lifecycle did not reach the import: %#v", node)
					}
					var peer *interfaces.RelationType
					for _, rt := range kn.RelationTypes {
						if rt.RTID == "pod_peer" {
							peer = rt
						}
					}
					if peer == nil || peer.Verification != "confirmed" || peer.Cardinality != "many_to_many" || peer.ReverseName != "" {
						t.Fatalf("the relation declarations did not reach the import: %#v", peer)
					}
					return "kn1", nil
				})
			req := newMultipartRequest(t, url, "test.tar", newV3BKNTar(t, "", map[string]string{
				"object_types/node.bkn": "---\ntype: object_type\nid: node\nname: 节点\ntags: []\nlifecycle: {status: deprecated, reason: 改用主机}\n---\n\n## ObjectType: 节点\n",
				"relation_types/pod_peer.bkn": "---\ntype: relation_type\nid: pod_peer\nname: 同组\ntags: []\nverification: confirmed\n---\n\n## RelationType: 同组\n\n" +
					"### Endpoint\n\n| Source | Target | Type | Cardinality |\n|--------|--------|------|-------------|\n| pod | pod | direct | many_to_many |\n\n" +
					"### Mapping Rules\n\n| Source Property | Target Property |\n|-----------------|-----------------|\n| name | name |\n",
			}))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("Imports a 3.0 package without property declarations", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)
			req := newMultipartRequest(t, url, "test.tar", newV3BKNTar(t, "", nil))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Code, ShouldEqual, http.StatusOK)
		})

		Convey("Passes ignore mode to CreateKN\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Ignore, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?import_mode=ignore", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Passes explicit normal mode to CreateKN\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Normal, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?import_mode=normal", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Supports the deprecated validate_dependency option\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?validate_dependency=false", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("strict_mode takes precedence over validate_dependency\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, true).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?strict_mode=true&validate_dependency=false", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Detach skips persistence dependency checks after strict archive validation\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?binding_policy=detach", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Rejects an invalid import mode\n", func() {
			req := newMultipartRequest(t, url+"?import_mode=bogus", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Rejects an invalid strict mode\n", func() {
			req := newMultipartRequest(t, url+"?strict_mode=notabool", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Explicit strict validation rejects an incomplete archive\n", func() {
			req := newMultipartRequest(t, url+"?strict_mode=true", "test.tar", newDraftBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Non-strict validation accepts an incomplete archive\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url+"?strict_mode=false", "test.tar", newDraftBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Default non-strict validation accepts an incomplete archive\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).Return("kn1", nil)

			req := newMultipartRequest(t, url, "test.tar", newDraftBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Failed when no file uploaded\n", func() {
			req := httptest.NewRequest(http.MethodPost, url, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when file has invalid extension\n", func() {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, _ := mw.CreateFormFile("file", "test.json")
			_, _ = fw.Write([]byte(`{"invalid": "content"}`))
			_ = mw.Close()

			req := httptest.NewRequest(http.MethodPost, url, &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when tar content is invalid\n", func() {
			req := newMultipartRequest(t, url, "test.tar", []byte("this is not a valid tar"))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("An upload asks to keep stored bindings and to create Datasets\n", func() {
			for query, want := range map[string]struct {
				keep   bool
				create *interfaces.KNNewDatasets
			}{
				"":                                         {keep: true},
				"?import_mode=replace":                     {},
				"?binding_policy=detach":                   {},
				"?new_datasets=true":                       {keep: true, create: &interfaces.KNNewDatasets{}},
				"?new_datasets=true&catalog_id=cat1":       {keep: true, create: &interfaces.KNNewDatasets{CatalogID: "cat1"}},
				"?new_datasets=true&import_mode=replace":   {keep: true, create: &interfaces.KNNewDatasets{}},
				"?new_datasets=true&binding_policy=detach": {create: &interfaces.KNNewDatasets{}},
				"?new_datasets=false":                      {keep: true},
			} {
				var got *interfaces.KN
				kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
					DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
						got = kn
						return "kn1", nil
					})
				cbs.EXPECT().BindingIDs(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(nil, nil)
				cbs.EXPECT().ReplaceCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Any()).AnyTimes().
					Return(&interfaces.CapabilityImportReport{}, nil, nil)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, newMultipartRequest(t, url+query, "test.tar", newDraftBKNTar(t)))

				So(w.Code, ShouldEqual, http.StatusOK)
				So(got.KeepDataBindings, ShouldEqual, want.keep)
				So(got.NewDatasets, ShouldResemble, want.create)
				var body map[string]any
				So(json.Unmarshal(w.Body.Bytes(), &body), ShouldBeNil)
				_, listed := body["datasets"]
				So(listed, ShouldEqual, want.create != nil)
			}
		})

		Convey("Lists the Datasets an upload created\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, kn *interfaces.KN, _ string, _ bool) (string, error) {
					kn.NewDatasets.Created = []*interfaces.NewDataset{{ID: "ds1", Name: "采购单", CatalogID: "cat1",
						CatalogName: "采购", ObjectTypeID: "draft-object", ObjectTypeName: "Draft Object"}}
					return "kn1", nil
				})
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, newMultipartRequest(t, url+"?new_datasets=true", "test.tar", newDraftBKNTar(t)))

			So(w.Code, ShouldEqual, http.StatusOK)
			So(w.Body.String(), ShouldContainSubstring, `"datasets":[{"id":"ds1","name":"采购单","catalog_id":"cat1",`+
				`"catalog_name":"采购","object_type_id":"draft-object","object_type_name":"Draft Object"}]`)
		})

		Convey("Refuses unclear requests for new Datasets\n", func() {
			for query, want := range map[string]string{
				"?new_datasets=maybe":                 "new_datasets",
				"?catalog_id=cat1":                    "new_datasets=true",
				"?new_datasets=false&catalog_id=cat1": "new_datasets=true",
			} {
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, newMultipartRequest(t, url+query, "test.tar", newValidBKNTar(t)))
				So(w.Code, ShouldEqual, http.StatusBadRequest)
				So(w.Body.String(), ShouldContainSubstring, want)
			}
		})

		Convey("Failed when binding_policy is invalid\n", func() {
			req := newMultipartRequest(t, url+"?binding_policy=copy", "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Failed when CreateKN returns error\n", func() {
			err := &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError,
				},
			}
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", err)

			req := newMultipartRequest(t, url, "test.tar", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func TestDetachBKNExternalBindingsPreservesTopology(t *testing.T) {
	relation := &interfaces.RelationType{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
		RTID: "rt-1", SourceObjectTypeID: "ot-1", TargetObjectTypeID: "ot-2",
		MappingRules: &interfaces.InDirectMapping{
			BackingDataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "relation-resource-1"},
			SourceMappingRules: []interfaces.Mapping{{
				SourceProp: interfaces.SimpleProperty{Name: "source-id"},
				TargetProp: interfaces.SimpleProperty{Name: "bridge-source-id"},
			}},
		},
	}}
	metric := &interfaces.ObjectMetricRecordV1{Definition: interfaces.ObjectMetricDefinitionV1{
		ID: "metric-1", Version: 1, OwnerObjectTypeID: "ot-1",
	}}
	kn := &interfaces.KN{
		ObjectTypes: []*interfaces.ObjectType{{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "ot-1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
			LogicProperties: []*interfaces.LogicProperty{{
				Name: "forecast", Type: interfaces.LOGIC_PROPERTY_TYPE_TOOL,
				DataSource: &interfaces.ResourceInfo{Type: interfaces.LOGIC_PROPERTY_TYPE_TOOL, BoxID: "box-1", ToolID: "tool-1"},
			}},
		}}},
		RelationTypes: []*interfaces.RelationType{relation},
		ObjectMetrics: []*interfaces.ObjectMetricRecordV1{metric},
		ActionTypes: []*interfaces.ActionType{{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
			ATID: "at-1", ObjectTypeID: "ot-1",
			ActionSource: interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_MCP, McpID: "mcp-1", ToolName: "run"}, OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
		}}, {ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
			ATID: "at-2", ObjectTypeID: "ot-1", ActionSource: interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_ASSIGNMENT},
		}}, {ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
			ATID: "at-3", ObjectTypeID: "ot-1", ActionSource: interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_CYPHER, Statement: "..."},
		}}},
	}

	detachBKNExternalBindings(kn)

	// What the platform writes by itself refers to nothing outside the network, so it arrives ready
	// to run.
	if !kn.ActionTypes[1].IsAssignment() || kn.ActionTypes[2].ActionSource.Statement != "..." {
		t.Fatalf("detached: %#v, %#v", kn.ActionTypes[1].ActionSource, kn.ActionTypes[2].ActionSource)
	}

	if kn.ObjectTypes[0].DataSource != nil || kn.ObjectTypes[0].LogicProperties[0].DataSource != nil {
		t.Fatalf("object bindings were not detached: %#v", kn.ObjectTypes[0])
	}
	if kn.ActionTypes[0].ActionSource != (interfaces.ActionSource{}) {
		t.Fatalf("action source was not detached: %#v", kn.ActionTypes[0].ActionSource)
	}
	if kn.RelationTypes[0] != relation || relation.SourceObjectTypeID != "ot-1" || relation.TargetObjectTypeID != "ot-2" {
		t.Fatalf("relation topology changed: %#v", kn.RelationTypes)
	}
	indirect, ok := relation.MappingRules.(*interfaces.InDirectMapping)
	if !ok || indirect.BackingDataSource != nil || len(indirect.SourceMappingRules) != 1 {
		t.Fatalf("relation binding was not detached or mapping topology changed: %#v", relation.MappingRules)
	}
	if kn.ObjectMetrics[0] != metric || metric.Definition.OwnerObjectTypeID != "ot-1" {
		t.Fatalf("metric topology changed: %#v", kn.ObjectMetrics)
	}
	if kn.ActionTypes[0].ObjectTypeID != "ot-1" {
		t.Fatalf("action object binding changed: %#v", kn.ActionTypes[0])
	}
}

func Test_BKNRestHandler_DownloadBKN(t *testing.T) {
	Convey("Test BKNHandler DownloadBKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		bs := bmock.NewMockBKNService(mockCtrl)

		handler := MockNewBKNRestHandler(appSetting, as, kns, bs)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		Convey("Success downloading BKN tar\n", func() {
			bs.EXPECT().ExportToTar(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, interfaces.BKN_EXPORT_SPEC_AUTO).Return([]byte("tar-content"), nil)

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			So(w.Result().Header.Get("Content-Type"), ShouldEqual, "application/octet-stream")
		})

		Convey("Failed when ExportToTar returns error\n", func() {
			bs.EXPECT().ExportToTar(gomock.Any(), "kn1", gomock.Any(), gomock.Any()).Return(nil, &httperrors.HTTPError{
				HTTPCode: http.StatusInternalServerError,
				Lang:     i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{
					ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError,
				},
			})

			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusInternalServerError)
		})

		Convey("Passes the bkn_spec it is asked for to the export\n", func() {
			for _, spec := range []string{interfaces.BKN_EXPORT_SPEC_2, interfaces.BKN_EXPORT_SPEC_3} {
				bs.EXPECT().ExportToTar(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, spec).Return([]byte("tar-content"), nil)
				req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1?bkn_spec="+spec, nil)
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)
				So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			}
		})

		Convey("Refuses a bkn_spec it cannot write\n", func() {
			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1?bkn_spec=3", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
			So(w.Body.String(), ShouldContainSubstring, berrors.BknBackend_KnowledgeNetwork_InvalidParameter_BknSpec)
		})
	})
}

// The internal routes serve background work that outlives the caller's sign-in: they take the
// account from the request headers and never ask for a token. The mock auth service expects no
// call, so verifying one would fail the test.
func Test_BKNRestHandler_InternalArchive(t *testing.T) {
	Convey("Test BKNHandler internal archive routes\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		bs := bmock.NewMockBKNService(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)

		handler := MockNewBKNRestHandler(&common.AppSetting{}, as, kns, bs)
		handler.cbs = cbs
		handler.RegisterPublic(engine)

		account := interfaces.AccountInfo{ID: "user-1", Type: "user"}
		withAccount := func(req *http.Request) *http.Request {
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, account.ID)
			req.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, account.Type)
			return req
		}

		Convey("Imports as the account in the headers\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				DoAndReturn(func(ctx context.Context, _ *interfaces.KN, _ string, _ bool) (string, error) {
					So(ctx.Value(interfaces.ACCOUNT_INFO_KEY), ShouldResemble, account)
					return "kn1", nil
				})
			cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Any()).
				Return(&interfaces.CapabilityImportReport{}, nil, nil)

			req := withAccount(newMultipartRequest(t, "/api/bkn-backend/in/v1/bkns", "test.tar", newValidBKNTar(t)))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Exports as the account in the headers\n", func() {
			bs.EXPECT().ExportToTar(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, interfaces.BKN_EXPORT_SPEC_AUTO).
				DoAndReturn(func(ctx context.Context, _, _, _ string) ([]byte, error) {
					So(ctx.Value(interfaces.ACCOUNT_INFO_KEY), ShouldResemble, account)
					return []byte("tar-content"), nil
				})

			req := withAccount(httptest.NewRequest(http.MethodGet, "/api/bkn-backend/in/v1/bkns/kn1", nil))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			So(w.Body.String(), ShouldEqual, "tar-content")
		})
	})
}

func Test_BKNRestHandler_CheckBKN(t *testing.T) {
	Convey("Test BKNHandler CheckBKN\n", t, func() {
		test := setGinMode()
		defer test()

		engine := gin.New()
		engine.Use(gin.Recovery())

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		bs := bmock.NewMockBKNService(mockCtrl)
		handler := MockNewBKNRestHandler(&common.AppSetting{}, as, kns, bs)
		handler.RegisterPublic(engine)
		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		Convey("Returns what the check finds\n", func() {
			bs.EXPECT().CheckNetwork(gomock.Any(), "kn1", "dev").Return(&interfaces.NetworkCheckResult{
				MisplacedParameters: []interfaces.NetworkCheckParameter{{
					ActionTypeID: "restart_pod", Parameter: "pod",
					Current:   interfaces.NetworkCheckParameterValue{Source: "property", ValueFrom: "pod_name"},
					Suggested: interfaces.NetworkCheckParameterValue{ValueFrom: "property", Value: "pod_name"},
				}},
			}, nil)
			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1/check?branch=dev", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
			var body interfaces.NetworkCheckResult
			So(json.Unmarshal(w.Body.Bytes(), &body), ShouldBeNil)
			So(body.MisplacedParameters, ShouldHaveLength, 1)
			So(body.MisplacedParameters[0].Suggested.ValueFrom, ShouldEqual, "property")
		})

		Convey("Passes a classified error through\n", func() {
			bs.EXPECT().CheckNetwork(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(nil, &httperrors.HTTPError{
				HTTPCode:  http.StatusForbidden,
				Lang:      i18n.DefaultLanguage,
				BaseError: httperrors.BaseError{ErrorCode: berrors.BknBackend_KnowledgeNetwork_InternalError},
			})
			req := httptest.NewRequest(http.MethodGet, "/api/bkn-backend/v1/bkns/kn1/check", nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			So(w.Result().StatusCode, ShouldEqual, http.StatusForbidden)
		})
	})
}

func Test_BKNRestHandler_UploadBKN_AuthFail(t *testing.T) {
	Convey("Test BKNHandler UploadBKN returns 401 when auth fails\n", t, func() {
		test := setGinMode()
		defer test()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		engine := gin.New()
		engine.Use(gin.Recovery())

		as := bmock.NewMockAuthService(mockCtrl)
		handler := MockNewBKNRestHandler(&common.AppSetting{}, as, nil, nil)
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).Return(hydra.Visitor{}, errors.New("invalid token"))

		req := newMultipartRequest(t, "/api/bkn-backend/v1/bkns", "test.tar", newValidBKNTar(t))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)

		So(w.Result().StatusCode, ShouldEqual, http.StatusUnauthorized)
	})
}

func Test_BKNRestHandler_UploadBKN_ExtensionCheck(t *testing.T) {
	Convey("Test BKNHandler UploadBKN extension validation (non-octet-stream content type)\n", t, func() {
		test := setGinMode()
		defer test()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		engine := gin.New()
		engine.Use(gin.Recovery())

		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)
		handler := MockNewBKNRestHandler(&common.AppSetting{}, as, kns, nil)
		handler.cbs = cbs
		handler.RegisterPublic(engine)

		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)
		cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Any()).AnyTimes().
			Return(&interfaces.CapabilityImportReport{}, nil, nil)

		url := "/api/bkn-backend/v1/bkns"

		Convey("Failed when invalid extension with non-octet-stream content type\n", func() {
			req := newMultipartRequestWithContentType(t, url, "test.json", "application/json", []byte("content"))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		Convey("Success when .tgz extension with non-octet-stream content type\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			req := newMultipartRequestWithContentType(t, url, "test.tgz", "application/gzip", newValidBKNTar(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		// filepath.Ext of "test.tar.gz" is ".gz", so this name used to be refused before the
		// archive was even read; the content was not decompressed either.
		Convey("Success when a gzip compressed tar is uploaded as .tar.gz\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			req := newMultipartRequestWithContentType(t, url, "test.tar.gz", "application/gzip", gzipBytes(t, newValidBKNTar(t)))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("Success when a zip archive is uploaded\n", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("kn1", nil)

			req := newMultipartRequestWithContentType(t, url, "test.zip", "application/zip", tarToZip(t, newValidBKNTar(t)))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

// Test_BKNRestHandler_UploadBKN_BindingPolicyCapabilities pins the capability section to the
// binding policy. detach asks for the topology without this environment's local identifiers, and
// a Skill or tool id is exactly that: mounting them anyway would leave behind the one kind of
// binding the caller asked to drop.
func Test_BKNRestHandler_UploadBKN_BindingPolicyCapabilities(t *testing.T) {
	Convey("导入的能力段跟随 binding_policy", t, func() {
		test := setGinMode()
		defer test()

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		as := bmock.NewMockAuthService(mockCtrl)
		kns := bmock.NewMockKNService(mockCtrl)
		bs := bmock.NewMockBKNService(mockCtrl)
		cbs := bmock.NewMockCapabilityBindingService(mockCtrl)
		as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)

		engine := gin.New()
		engine.Use(gin.Recovery())
		handler := &restHandler{appSetting: &common.AppSetting{}, as: as, kns: kns, bs: bs, cbs: cbs}
		handler.RegisterPublic(engine)
		url := "/api/bkn-backend/v1/bkns"

		Convey("preserve 时把声明交给解析", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				Return("kn1", nil)
			cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Not(gomock.Nil())).
				Return(&interfaces.CapabilityImportReport{}, nil, nil)

			req := newMultipartRequest(t, url+"?binding_policy=preserve", "test.tar",
				newBKNTarWithCapabilities(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("detach 时不带任何声明", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Overwrite, false).
				Return("kn1", nil)
			cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Nil()).
				Return(&interfaces.CapabilityImportReport{}, nil, nil)

			req := newMultipartRequest(t, url+"?binding_policy=detach", "test.tar",
				newBKNTarWithCapabilities(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})

		Convey("ignore 只跳过模型，仍解析能力声明", func() {
			kns.EXPECT().CreateKN(gomock.Any(), gomock.Any(), interfaces.ImportMode_Ignore, false).
				Return("kn1", nil)
			cbs.EXPECT().ImportCapabilitiesTx(gomock.Any(), nil, "kn1", gomock.Any(), gomock.Not(gomock.Nil())).
				Return(&interfaces.CapabilityImportReport{}, nil, nil)

			req := newMultipartRequest(t, url+"?import_mode=ignore", "test.tar",
				newBKNTarWithCapabilities(t))
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			So(w.Result().StatusCode, ShouldEqual, http.StatusOK)
		})
	})
}

// gzipBytes compresses data the way `tar czf` does.
func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarToZip repacks a tar archive's regular files into a zip archive.
func tarToZip(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		w, err := zw.Create(header.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
