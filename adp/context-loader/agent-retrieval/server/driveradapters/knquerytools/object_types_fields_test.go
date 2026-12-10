// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knquerytools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type objectTypeFieldsBackend struct {
	interfaces.BknBackendAccess
}

func (objectTypeFieldsBackend) GetObjectTypeDetail(context.Context, string, []string, bool) ([]*interfaces.ObjectType, error) {
	return []*interfaces.ObjectType{{
		ID: "order", Name: "Order", PrimaryKeys: []string{"id"},
		DataSource:      &interfaces.ResourceInfo{Type: "resource", ID: "orders"},
		DataProperties:  []*interfaces.DataProperty{{Name: "id"}, {Name: "amount"}, {Name: "secret"}},
		LogicProperties: []*interfaces.LogicPropertyDef{{Name: "risk"}},
	}}, nil
}

type objectTypeFieldsSchemaAccess struct{}

func (objectTypeFieldsSchemaAccess) GetObjectTypeSchema(context.Context, string, string) (*interfaces.ObjectTypeSchemaResp, error) {
	return &interfaces.ObjectTypeSchemaResp{EffectivePermissions: map[string]interfaces.PropertyAccessLevel{
		"id": interfaces.PropertyAccessFull, "amount": interfaces.PropertyAccessFull, "risk": interfaces.PropertyAccessFull,
	}}, nil
}

// The REST route narrows to the named fields as the MCP tool does and reports hidden or unknown
// names in missing_fields.
func TestGetObjectTypesRESTSelectsFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := &knQueryToolsHandler{bknBackend: objectTypeFieldsBackend{}, schemaAccess: objectTypeFieldsSchemaAccess{}}
	router := gin.New()
	router.POST("/kn/get_object_types", handler.GetObjectTypes)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/kn/get_object_types", strings.NewReader(
		`{"kn_id":"kn-1","ids":["order"],"fields":["amount","risk","secret"]}`)))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var body struct {
		ObjectTypes []struct {
			DataProperties  []map[string]any `json:"data_properties"`
			LogicProperties []map[string]any `json:"logic_properties"`
			PrimaryKeys     []string         `json:"primary_keys"`
		} `json:"object_types"`
		MissingFields []interfaces.MissingField `json:"missing_fields"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	objectType := body.ObjectTypes[0]
	if len(objectType.DataProperties) != 1 || objectType.DataProperties[0]["name"] != "amount" {
		t.Fatalf("data_properties = %v, want only amount", objectType.DataProperties)
	}
	if len(objectType.LogicProperties) != 1 || objectType.LogicProperties[0]["name"] != "risk" {
		t.Fatalf("logic_properties = %v, want only risk", objectType.LogicProperties)
	}
	if !reflect.DeepEqual(objectType.PrimaryKeys, []string{"id"}) {
		t.Fatalf("primary_keys = %v, want [id]", objectType.PrimaryKeys)
	}
	if want := []interfaces.MissingField{{ObjectTypeID: "order", Name: "secret"}}; !reflect.DeepEqual(body.MissingFields, want) {
		t.Fatalf("missing_fields = %v, want %v", body.MissingFields, want)
	}
}
