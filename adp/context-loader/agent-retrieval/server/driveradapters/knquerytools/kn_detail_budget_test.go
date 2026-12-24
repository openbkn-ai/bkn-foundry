// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knquerytools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type detailRESTBackend struct {
	interfaces.BknBackendAccess
	detail      *interfaces.KnowledgeNetworkDetail
	detailReads []int // the number of ids in each by-id read
}

// GetKnowledgeNetworkDetail answers as bkn-backend does: the object type listing is summaries,
// without properties, and the definitions come from GetObjectTypeDetail (#3412).
func (b *detailRESTBackend) GetKnowledgeNetworkDetail(context.Context, string) (*interfaces.KnowledgeNetworkDetail, error) {
	listed := *b.detail
	listed.ObjectTypes = make([]*interfaces.ObjectType, 0, len(b.detail.ObjectTypes))
	for _, objectType := range b.detail.ObjectTypes {
		summary := *objectType
		summary.DataProperties, summary.LogicProperties, summary.PrimaryKeys = nil, nil, nil
		listed.ObjectTypes = append(listed.ObjectTypes, &summary)
	}
	return &listed, nil
}

func (b *detailRESTBackend) GetObjectTypeDetail(_ context.Context, _ string, ids []string, _ bool) ([]*interfaces.ObjectType, error) {
	b.detailReads = append(b.detailReads, len(ids))
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	var found []*interfaces.ObjectType
	for _, objectType := range b.detail.ObjectTypes {
		if wanted[objectType.ID] {
			found = append(found, objectType)
		}
	}
	return found, nil
}

type grantAll struct{ properties int }

func (g grantAll) GetObjectTypeSchema(context.Context, string, string) (*interfaces.ObjectTypeSchemaResp, error) {
	permissions := map[string]interfaces.PropertyAccessLevel{}
	for j := range g.properties {
		permissions[fmt.Sprintf("property_%02d", j)] = interfaces.PropertyAccessFull
	}
	return &interfaces.ObjectTypeSchemaResp{EffectivePermissions: permissions}, nil
}

func restNetwork(objectTypes, properties int) *interfaces.KnowledgeNetworkDetail {
	detail := &interfaces.KnowledgeNetworkDetail{ID: "kn-1", Name: "供应链", Comment: "采购、库存与交付",
		ConceptGroups: []*interfaces.ConceptGroup{{ID: "cg-1", Name: "采购"}}}
	for i := range objectTypes {
		o := &interfaces.ObjectType{ID: fmt.Sprintf("ot-%04d", i), Name: fmt.Sprintf("对象类-%04d", i),
			DataSource: &interfaces.ResourceInfo{Type: "resource", ID: "res"}}
		for j := range properties {
			o.DataProperties = append(o.DataProperties, &interfaces.DataProperty{Name: fmt.Sprintf("property_%02d", j), Type: "string"})
		}
		detail.ObjectTypes = append(detail.ObjectTypes, o)
	}
	return detail
}

func getKnDetailREST(t *testing.T, detail *interfaces.KnowledgeNetworkDetail, properties int, body string) (string, map[string]any) {
	t.Helper()
	return getKnDetailRESTFrom(t, &detailRESTBackend{detail: detail}, properties, body)
}

func getKnDetailRESTFrom(t *testing.T, backend *detailRESTBackend, properties int, body string) (string, map[string]any) {
	t.Helper()
	raw, status, m := serveKnDetailRaw(t, &knQueryToolsHandler{
		bknBackend:   backend,
		schemaAccess: grantAll{properties: properties},
	}, body)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, raw)
	}
	return raw, m
}

// serveKnDetail answers one get_kn_detail request with handler, and decodes the JSON body.
func serveKnDetail(t *testing.T, handler *knQueryToolsHandler, body string) (int, map[string]any) {
	t.Helper()
	_, status, m := serveKnDetailRaw(t, handler, body)
	return status, m
}

func serveKnDetailRaw(t *testing.T, handler *knQueryToolsHandler, body string) (string, int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/kn/get_kn_detail", handler.GetKnDetail)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/kn/get_kn_detail", strings.NewReader(body)))
	m := map[string]any{}
	if err := json.Unmarshal(response.Body.Bytes(), &m); err != nil {
		t.Fatalf("status = %d, undecodable body %q: %v", response.Code, response.Body.String(), err)
	}
	return response.Body.String(), response.Code, m
}

// The REST route is the same tool on another face, so it answers within the same limit.
func TestGetKnDetailRESTNarrowsWithinTheCharacterLimit(t *testing.T) {
	raw, m := getKnDetailREST(t, restNetwork(60, 40), 40, `{"kn_id":"kn-1"}`)
	if n := utf8.RuneCountInString(raw); n > interfaces.MaxKnDetailChars {
		t.Fatalf("answer is %d characters, past the %d limit", n, interfaces.MaxKnDetailChars)
	}
	objectTypes, _ := m["object_types"].([]any)
	if len(objectTypes) != 60 {
		t.Fatalf("outline carries %d object types, want 60", len(objectTypes))
	}
	if first, _ := objectTypes[0].(map[string]any); first["data_property_count"] != float64(40) {
		t.Fatalf("want property counts in place of lists, got %v", first)
	}
	if notice, _ := m["notice"].(string); notice == "" {
		t.Fatalf("a narrowed answer must say so")
	}
}

func TestGetKnDetailRESTBrief(t *testing.T) {
	_, m := getKnDetailREST(t, restNetwork(2, 1), 1, `{"kn_id":"kn-1","detail_level":"brief"}`)
	if m["name"] != "供应链" || m["comment"] != "采购、库存与交付" {
		t.Fatalf("brief must carry the network's name and description, got %v / %v", m["name"], m["comment"])
	}
	if got, present := m["object_types"]; !present || got != nil {
		t.Fatalf("object_types should be present and null, got %v", got)
	}
	if m["object_type_count"] != float64(2) {
		t.Fatalf("object_type_count = %v, want 2", m["object_type_count"])
	}
}

// A REST caller that asked for TOON is measured in TOON, the body it is written: the
// format comes from the request context, where the response format middleware puts it.
func TestGetKnDetailRESTNarrowsWithinTheCharacterLimitInTOON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	backend := &detailRESTBackend{detail: restNetwork(60, 40)}
	handler := &knQueryToolsHandler{
		bknBackend:   backend,
		schemaAccess: grantAll{properties: 40},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(common.SetResponseFormatToCtx(c.Request.Context(), rest.FormatTOON))
		c.Next()
	})
	router.POST("/kn/get_kn_detail", handler.GetKnDetail)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/kn/get_kn_detail", strings.NewReader(`{"kn_id":"kn-1"}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("want a TOON body, got JSON: %.80s", body)
	}
	if n := utf8.RuneCountInString(body); n > interfaces.MaxKnDetailChars {
		t.Fatalf("TOON body is %d characters, past the %d limit", n, interfaces.MaxKnDetailChars)
	}
	if !strings.Contains(body, "data_property_count") || !strings.Contains(body, "notice") {
		t.Fatalf("want the outline with its notice, got %.200s", body)
	}
}

// The REST route reads the definitions the listing leaves out, in batches of 50 ids, and its
// outline counts the properties they carry (#3412).
func TestGetKnDetailRESTReadsDefinitionsTheListingLeavesOut(t *testing.T) {
	backend := &detailRESTBackend{detail: restNetwork(2, 3)}
	_, m := getKnDetailRESTFrom(t, backend, 3, `{"kn_id":"kn-1","detail_level":"full"}`)
	objectTypes, _ := m["object_types"].([]any)
	first, _ := objectTypes[0].(map[string]any)
	if properties, _ := first["data_properties"].([]any); len(properties) != 3 {
		t.Fatalf("data_properties = %v, want the three properties", first["data_properties"])
	}

	backend = &detailRESTBackend{detail: restNetwork(120, 40)}
	_, m = getKnDetailRESTFrom(t, backend, 40, `{"kn_id":"kn-1"}`)
	if fmt.Sprint(backend.detailReads) != "[50 50 20]" {
		t.Fatalf("by-id reads = %v, want batches of 50, 50, 20", backend.detailReads)
	}
	objectTypes, _ = m["object_types"].([]any)
	if len(objectTypes) != 120 {
		t.Fatalf("outline carries %d object types, want 120", len(objectTypes))
	}
	if last, _ := objectTypes[119].(map[string]any); last["data_property_count"] != float64(40) {
		t.Fatalf("outline count = %v, want 40", last["data_property_count"])
	}
}

// compact is the same answer on the REST route as over MCP.
func TestGetKnDetailRESTCompact(t *testing.T) {
	_, m := getKnDetailREST(t, restNetwork(2, 2), 2, `{"kn_id":"kn-1","detail_level":"compact"}`)
	objectTypes, _ := m["object_types"].([]any)
	if m["schema_complete"] != true || len(objectTypes) != 2 {
		t.Fatalf("want the complete compact model, got %v", m)
	}
	if first, _ := objectTypes[0].(map[string]any); first["properties"] != "property_00:string, property_01:string" {
		t.Fatalf("properties = %v", first["properties"])
	}
	if notice, _ := m["notice"].(string); !strings.Contains(notice, "schema_complete") {
		t.Fatalf("notice must say the structure is complete, got %q", notice)
	}
}
