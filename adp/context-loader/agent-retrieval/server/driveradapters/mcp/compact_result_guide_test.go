// Copyright 2026 openbkn.ai
// Copyright The openbkn.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
)

func guideRequest(tool string, arguments map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = arguments
	return req
}

func guided(t *testing.T, tool string, arguments, payload map[string]any) *mcp.CallToolResult {
	t.Helper()
	result := mcp.NewToolResultStructured(payload, "data")
	return withResultGuide(context.Background(), guideRequest(tool, arguments), result, projectCompactResult(result))
}

func resultControl(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	if result.Meta == nil {
		t.Fatal("no _meta")
	}
	control, ok := result.Meta.AdditionalFields[resultControlMetaKey].(map[string]any)
	if !ok {
		t.Fatalf("no %s in _meta: %v", resultControlMetaKey, result.Meta.AdditionalFields)
	}
	return control
}

func nextCallArguments(control map[string]any) map[string]any {
	next, _ := control["next_call"].(map[string]any)
	arguments, _ := next["arguments"].(map[string]any)
	return arguments
}

func TestResultGuideCoverageAndNextCall(t *testing.T) {
	bknContext := map[string]any{"conversation_id": "conv-1", "interaction_id": "int-1"}
	for _, tc := range []struct {
		name               string
		tool               string
		arguments, payload map[string]any
		output, data       string
		next               map[string]any
	}{
		{
			name: "cursor page", tool: toolKeyQueryObjectInstance,
			arguments: map[string]any{"kn_id": "kn", "ot_id": "ot", "paging_mode": "cursor", "limit": 2.0, "bkn_context": bknContext},
			payload:   map[string]any{"datas": []any{1, 2}, "total_count": 5, "cursor": "c-2"},
			output:    outputCoveragePage, data: dataCoveragePartial,
			next: map[string]any{"kn_id": "kn", "ot_id": "ot", "paging_mode": "cursor", "limit": 2.0, "cursor": "c-2"},
		},
		{
			name: "last cursor page", tool: toolKeyQueryObjectInstance,
			arguments: map[string]any{"kn_id": "kn", "ot_id": "ot", "paging_mode": "cursor", "cursor": "c-2"},
			payload:   map[string]any{"datas": []any{1}, "total_count": 5},
			output:    outputCoveragePage, data: dataCoverageAll,
		},
		{
			name: "offset page with a known total", tool: toolKeyQueryObjectInstance,
			arguments: map[string]any{"kn_id": "kn", "ot_id": "ot", "offset": 10.0, "limit": 10.0},
			payload:   map[string]any{"datas": make([]any, 10), "total_count": 35},
			output:    outputCoveragePage, data: dataCoveragePartial,
			next: map[string]any{"kn_id": "kn", "ot_id": "ot", "offset": int64(20), "limit": 10.0},
		},
		{
			name: "everything in one page", tool: toolKeyQueryObjectInstance,
			arguments: map[string]any{"kn_id": "kn", "ot_id": "ot"},
			payload:   map[string]any{"datas": []any{1, 2, 3}, "total_count": 3},
			output:    outputCoverageFull, data: dataCoverageAll,
		},
		{
			name: "no total: no next call", tool: toolKeyQueryObjectInstance,
			arguments: map[string]any{"kn_id": "kn", "ot_id": "ot"},
			payload:   map[string]any{"datas": make([]any, 10)},
			output:    outputCoverageFull, data: dataCoverageUnknown,
		},
		{
			name: "network list page", tool: toolKeyListKnowledgeNetworks,
			arguments: map[string]any{"limit": 2.0, "name_pattern": "供应"},
			payload:   map[string]any{"entries": []any{1, 2}, "total_count": 3},
			output:    outputCoveragePage, data: dataCoveragePartial,
			next: map[string]any{"limit": 2.0, "name_pattern": "供应", "offset": int64(2)},
		},
		{
			name: "limited cypher", tool: toolKeyRunCypher,
			arguments: map[string]any{"kn_id": "kn", "query": "MATCH (n:o) RETURN n"},
			payload:   map[string]any{"entries": []any{1}, "limited": true},
			output:    outputCoverageFull, data: dataCoveragePartial,
		},
		{
			// The notice of a complete compact answer says that nothing is missing.
			name: "complete compact network detail", tool: toolKeyGetKnDetail,
			payload: map[string]any{"object_types": []any{map[string]any{}}, "relation_types": []any{"a-[r]->b"}, "schema_complete": true, "notice": "complete"},
			output:  outputCoverageFull, data: dataCoverageAll,
		},
		{
			name: "narrowed network detail", tool: toolKeyGetKnDetail,
			arguments: map[string]any{"kn_id": "kn"},
			payload:   map[string]any{"object_types": nil, "object_type_count": 400, "relation_type_count": 300, "notice": "too large"},
			output:    outputCoveragePreview, data: dataCoverageAll,
		},
		{
			name: "relevance search", tool: toolKeySearchSchema,
			arguments: map[string]any{"kn_id": "kn", "query": "订单"},
			payload:   map[string]any{"object_types": []any{1}, "relation_types": []any{}},
			output:    outputCoverageFull, data: dataCoveragePartial,
		},
		{
			name: "subgraph", tool: toolKeyQueryInstanceSubgraph,
			arguments: map[string]any{"kn_id": "kn"},
			payload:   map[string]any{"entries": []any{map[string]any{}}},
			output:    outputCoverageFull, data: dataCoverageUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := guided(t, tc.tool, tc.arguments, tc.payload)
			control := resultControl(t, result)
			if control["output_coverage"] != tc.output || control["data_coverage"] != tc.data {
				t.Fatalf("control = %v, want output %s data %s", control, tc.output, tc.data)
			}
			if got := nextCallArguments(control); !maps.EqualFunc(got, tc.next, func(a, b any) bool {
				ja, _ := json.Marshal(a)
				jb, _ := json.Marshal(b)
				return string(ja) == string(jb)
			}) {
				t.Fatalf("next arguments = %v, want %v", got, tc.next)
			}
			text, _ := mcp.AsTextContent(result.Content[0])
			if !strings.Contains(text.Text, tc.tool) || !strings.Contains(text.Text, "data_coverage="+tc.data) {
				t.Fatalf("guide = %q", text.Text)
			}
			if hasNext := strings.Contains(text.Text, "\n"); hasNext != (tc.next != nil) {
				t.Fatalf("next line present = %v, want %v: %q", hasNext, tc.next != nil, text.Text)
			}
			if result.StructuredContent != nil || resultText(result) != text.Text+"data" {
				t.Fatalf("the guide must lead the projected data: %#v", result.Content)
			}
		})
	}
}

// Errors, gateway tools and the lifecycle pair carry no guide.
func TestResultGuideOnlyOnDirectSuccess(t *testing.T) {
	payload := map[string]any{"datas": []any{1}, "total_count": 1}
	failed := mcp.NewToolResultStructured(payload, "failed")
	failed.IsError = true
	if got := withResultGuide(context.Background(), guideRequest(toolKeyQueryObjectInstance, nil), failed, failed); got != failed {
		t.Fatal("an error result got a guide")
	}
	gateway := mcp.NewToolResultStructured(payload, "data")
	if got := withResultGuide(context.Background(), guideRequest(toolKeySearchNativeTools, nil), gateway, gateway); got != gateway {
		t.Fatal("a gateway tool got a guide")
	}
}

func TestResultGuideSpeaksTheCallersLanguage(t *testing.T) {
	result := mcp.NewToolResultStructured(map[string]any{"entries": []any{1}, "total_count": 2}, "data")
	ctx := common.SetLanguageToCtx(context.Background(), common.Language("en-US"))
	got := withResultGuide(ctx, guideRequest(toolKeyListKnowledgeNetworks, map[string]any{"limit": 1.0}), result, projectCompactResult(result))
	text, _ := mcp.AsTextContent(got.Content[0])
	if !strings.Contains(text.Text, "1 of 2 rows") || !strings.Contains(text.Text, "[Next page] Call list_knowledge_networks again") {
		t.Fatalf("guide = %q", text.Text)
	}
}

// The next-page line is copied as it is, with the same bkn_context, through
// the compact profile's own argument check and the real handler.
func TestResultGuideNextCallIsAcceptedAsWritten(t *testing.T) {
	input, _ := loadToolSchemas(toolKeyQueryObjectInstance)
	published := compactToolView(defaultMCPLocale, mcp.Tool{Name: toolKeyQueryObjectInstance, RawInputSchema: input})
	stub := &stubOntologyQuery{resp: &interfaces.QueryObjectInstancesResp{Data: []any{map[string]any{"id": 1}}, Cursor: "c-2"}}
	handler := compactArgumentsMiddleware(func(_ context.Context, _ string) (mcp.Tool, bool) {
		return published, true
	})(compactResultMiddleware()(handleQueryObjectInstance(stub, guidanceTestGuide())))

	call := func(arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = toolKeyQueryObjectInstance
		raw, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		req.Params.RawArguments = raw
		if err := json.Unmarshal(raw, &req.Params.Arguments); err != nil {
			t.Fatal(err)
		}
		result, err := handler(guidanceTestCtx(), req)
		if err != nil || result == nil || result.IsError {
			t.Fatalf("result=%#v error=%v", result, err)
		}
		return result
	}

	bknContext := map[string]any{"conversation_id": "conv-1", "interaction_id": "int-1"}
	first := call(map[string]any{
		"kn_id": "kn", "ot_id": "ot", "paging_mode": "cursor", "limit": 1,
		"filters":     []any{map[string]any{"field": "status", "op": "==", "value": "open"}},
		"sort":        []any{map[string]any{"field": "id", "direction": "asc"}},
		"bkn_context": bknContext,
	})
	guide, _ := mcp.AsTextContent(first.Content[0])
	_, line, found := strings.Cut(guide.Text, "\n")
	start := strings.Index(line, "{")
	if !found || start < 0 {
		t.Fatalf("no next-page line: %q", guide.Text)
	}
	var next map[string]any
	if err := json.Unmarshal([]byte(line[start:]), &next); err != nil {
		t.Fatalf("next-page line is not JSON: %q: %v", line, err)
	}
	next["bkn_context"] = bknContext

	stub.resp = &interfaces.QueryObjectInstancesResp{Data: []any{map[string]any{"id": 2}}}
	call(next)
	if stub.req.Cursor != "c-2" || len(stub.req.Filters) != 1 || len(stub.req.Sort) != 1 || stub.req.Limit != 1 {
		t.Fatalf("the continuation did not keep the query: %+v", stub.req)
	}
}
