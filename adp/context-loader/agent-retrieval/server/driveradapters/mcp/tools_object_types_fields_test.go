// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// get_object_types with fields gives only the named properties and reports the names it could not
// give, without telling a hidden property from one that does not exist.
func TestHandleGetObjectTypesSelectsFields(t *testing.T) {
	for _, locale := range []string{"zh-CN", "en-US"} {
		t.Run(locale, func(t *testing.T) {
			bkn := &stubMetricBknBackend{detail: &interfaces.KnowledgeNetworkDetail{ObjectTypes: []*interfaces.ObjectType{{
				ID: "order", Name: "Order", PrimaryKeys: []string{"id"},
				DataSource:     &interfaces.ResourceInfo{Type: "resource", ID: "orders"},
				DataProperties: []*interfaces.DataProperty{{Name: "id"}, {Name: "amount"}, {Name: "status"}, {Name: "secret"}},
			}}}}
			handler := handleGetObjectTypes(bkn, &mcpObjectSchemaAccessStub{permissions: map[string]interfaces.PropertyAccessLevel{
				"id": interfaces.PropertyAccessFull, "amount": interfaces.PropertyAccessFull, "status": interfaces.PropertyAccessFull,
			}})
			result, err := handler(context.Background(), mcpReq(map[string]any{
				"kn_id": "kn", "ids": []any{"order"}, "fields": []any{"amount", " amount ", "secret", "nothing"},
				"response_format": "json",
			}))
			if err != nil || result.IsError {
				t.Fatalf("unexpected result: err=%v result=%v", err, result)
			}
			wire := resultToMap(t, result)
			object := wire["object_types"].([]any)[0].(map[string]any)
			properties := object["data_properties"].([]any)
			if len(properties) != 1 || properties[0].(map[string]any)["name"] != "amount" {
				t.Fatalf("data_properties = %v, want only amount", properties)
			}
			if !reflect.DeepEqual(object["primary_keys"], []any{"id"}) {
				t.Fatalf("primary_keys = %v, want [id]", object["primary_keys"])
			}
			wantMissing := []any{
				map[string]any{"object_type_id": "order", "name": "secret"},
				map[string]any{"object_type_id": "order", "name": "nothing"},
			}
			if !reflect.DeepEqual(wire["missing_fields"], wantMissing) {
				t.Fatalf("missing_fields = %v, want %v", wire["missing_fields"], wantMissing)
			}

			_, rawSchema := loadMCPLocaleBundle(locale).ToolSchemas("get_object_types")
			var document any
			if err := json.Unmarshal(rawSchema, &document); err != nil {
				t.Fatal(err)
			}
			compiler := jsonschema.NewCompiler()
			if err := compiler.AddResource("schema.json", document); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile("schema.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(wire); err != nil {
				t.Errorf("structuredContent violates published schema: %v", err)
			}
		})
	}
}

// Without ids get_object_types lists the index, which has no properties to select.
func TestHandleGetObjectTypesIgnoresFieldsWhenListing(t *testing.T) {
	handler := handleGetObjectTypes(&listingBknBackend{total: 2}, nil)
	result, err := handler(context.Background(), mcpReq(map[string]any{
		"kn_id": "kn", "fields": []any{"amount"}, "response_format": "json",
	}))
	if err != nil || result.IsError {
		t.Fatalf("unexpected result: err=%v result=%v", err, result)
	}
	if missing, ok := resultToMap(t, result)["missing_fields"]; ok {
		t.Fatalf("listing reported missing_fields %v", missing)
	}
}

func TestBuildSearchSchemaReqFromMCPFieldScope(t *testing.T) {
	if got := buildSearchSchemaReqFromMCP(mcpReq(map[string]any{"query": "q"}), nil).FieldScope; got != interfaces.FieldScopeRelevant {
		t.Fatalf("default field_scope = %q, want relevant", got)
	}
	if got := buildSearchSchemaReqFromMCP(mcpReq(map[string]any{"query": "q", "field_scope": "all"}), nil).FieldScope; got != interfaces.FieldScopeAll {
		t.Fatalf("field_scope=all became %q", got)
	}
}
