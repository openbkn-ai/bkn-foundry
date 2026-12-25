// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func shortSchemaCall(t *testing.T, tool string, args map[string]any, payload any) *mcp.CallToolResult {
	t.Helper()
	req := mcpReq(args)
	req.Params.Name = tool
	result, err := shortSchemaMiddleware()(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultStructured(payload, "full text"), nil
	})(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSearchSchemaTextIsShortUnlessTheCallerAsksForMore(t *testing.T) {
	payload := map[string]any{
		"object_types": []any{map[string]any{"concept_id": "ot-1", "concept_name": "订单",
			"data_properties": []any{map[string]any{"name": "id", "type": "integer"}}}},
		"relation_types": []any{},
		"bkn_receipt":    map[string]any{"receipt_id": "r-1"},
	}
	for name, tc := range map[string]struct {
		tool  string
		args  map[string]any
		short bool
	}{
		"default":            {toolKeySearchSchema, map[string]any{}, true},
		"schema_brief true":  {toolKeySearchSchema, map[string]any{"schema_brief": true}, true},
		"schema_brief false": {toolKeySearchSchema, map[string]any{"schema_brief": false}, false},
		"include_columns":    {toolKeySearchSchema, map[string]any{"include_columns": true}, false},
		"json":               {toolKeySearchSchema, map[string]any{"response_format": "json"}, false},
		"another tool":       {toolKeyGetObjectTypes, map[string]any{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			result := shortSchemaCall(t, tc.tool, tc.args, payload)
			text := textOf(result, nil)
			if !tc.short {
				if text != "full text" {
					t.Fatalf("text = %q, want the full layout", text)
				}
				return
			}
			if !strings.Contains(text, "id:integer") || strings.Contains(text, "data_properties") || strings.Contains(text, "bkn_receipt") {
				t.Fatalf("text = %q, want the short layout without the receipt", text)
			}
			if !reflect.DeepEqual(result.StructuredContent, any(payload)) {
				t.Fatalf("structuredContent changed: %v", result.StructuredContent)
			}
		})
	}
}

// Anything that is not a schema answer goes through as it came.
func TestSearchSchemaErrorsKeepTheirText(t *testing.T) {
	for name, given := range map[string]*mcp.CallToolResult{
		"error":        mcp.NewToolResultError("boom"),
		"no structure": mcp.NewToolResultText("boom"),
		"other shape":  mcp.NewToolResultStructured(map[string]any{"message": "x"}, "boom"),
	} {
		req := mcpReq(map[string]any{})
		req.Params.Name = toolKeySearchSchema
		got, err := shortSchemaMiddleware()(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return given, nil
		})(context.Background(), req)
		if err != nil || textOf(got, nil) != "boom" {
			t.Errorf("%s: text = %q, %v", name, textOf(got, nil), err)
		}
	}
}

func scopedDetail(t *testing.T, args map[string]any) (*mcp.CallToolResult, int64) {
	t.Helper()
	detail := networkOfSize(interfaces.MaxSummaryObjectTypes + 100)
	detail.ConceptGroups[0].ObjectTypeIDs = []string{"ot-0001", "ot-0002"}
	access := &countingSchemaAccess{}
	args["kn_id"], args["response_format"], args["detail_level"] = "kn-001", "json", "compact"
	result, err := handleGetKnDetail(&stubMetricBknBackend{detail: detail}, access)(context.Background(), mcpReq(args))
	if err != nil {
		t.Fatal(err)
	}
	return result, access.calls.Load()
}

// The point of the scope: one call returns the complete structure of a part of a network that
// is too large to return, and pays for that part only.
func TestKnDetailReturnsTheCompleteStructureOfAScope(t *testing.T) {
	for name, tc := range map[string]struct {
		args  map[string]any
		types int
	}{
		"concept group": {map[string]any{"concept_groups": []any{"临床"}}, 2},
		"object types":  {map[string]any{"object_types": []any{"对象类-0005", "ot-0006", "对象类-0007"}}, 3},
		"both":          {map[string]any{"concept_groups": []any{"cg-clinical"}, "object_types": []any{"对象类-0002", "对象类-0009"}}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			result, reads := scopedDetail(t, tc.args)
			if result.IsError {
				t.Fatalf("unexpected error: %s", resultText(result))
			}
			m := resultToMap(t, result)
			if got, _ := m["object_types"].([]any); len(got) != tc.types || m["schema_complete"] != true {
				t.Fatalf("got %d object types, complete = %v, want %d and true", len(got), m["schema_complete"], tc.types)
			}
			if reads != int64(tc.types) {
				t.Errorf("read %d object type schemas, want one for each of the %d in scope", reads, tc.types)
			}
		})
	}
}

func TestKnDetailScopeSaysWhatItDidNotFind(t *testing.T) {
	result, _ := scopedDetail(t, map[string]any{"object_types": []any{"对象类-0005", "库存"}})
	if got := resultToMap(t, result)["not_found"]; !reflect.DeepEqual(got, []any{"库存"}) {
		t.Fatalf("not_found = %v", got)
	}
	result, reads := scopedDetail(t, map[string]any{"object_types": []any{"库存"}, "concept_groups": []any{"财务"}})
	if text := resultText(result); !result.IsError || !strings.Contains(text, "财务, 库存") || reads != 0 {
		t.Fatalf("want a refusal that names both, got %q after %d reads", text, reads)
	}
}

func TestKnDetailShellCarriesNamesWithoutGroups(t *testing.T) {
	m, _ := knDetailWithSchemaCounter(t, interfaces.MaxSummaryObjectTypes+1, interfaces.DetailLevelCompact)
	names, _ := m["object_type_names"].([]any)
	if len(names) != interfaces.MaxSummaryObjectTypes+1 {
		t.Fatalf("%d names, want every object type: the only group leads to none", len(names))
	}
	m, _ = knDetailWithSchemaCounter(t, interfaces.MaxSummaryObjectTypes+1, interfaces.DetailLevelBrief)
	if _, present := m["object_type_names"]; present {
		t.Fatal("brief promises a few KB and must not list the names")
	}
}
