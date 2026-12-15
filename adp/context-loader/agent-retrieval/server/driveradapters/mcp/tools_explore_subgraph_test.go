// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/smartystreets/goconvey/convey"
	"github.com/toon-format/toon-go"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// toolResultText concatenates the text returned by the tool and is used to assert that the error message points to a specific field name.
func toolResultText(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range result.Content {
		if text, ok := content.(mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

type stubSubgraphService struct {
	queryReq    *interfaces.QueryInstanceSubgraphReq
	queryResp   *interfaces.QueryInstanceSubgraphResp
	exploreReq  *interfaces.ExploreSubgraphReq
	exploreResp *interfaces.ExploreSubgraphResp
	called      bool
}

func (s *stubSubgraphService) QueryInstanceSubgraph(_ context.Context, req *interfaces.QueryInstanceSubgraphReq) (*interfaces.QueryInstanceSubgraphResp, error) {
	s.queryReq = req
	if s.queryResp != nil {
		return s.queryResp, nil
	}
	return &interfaces.QueryInstanceSubgraphResp{Entries: []any{}}, nil
}

func (s *stubSubgraphService) ExploreSubgraph(_ context.Context, req *interfaces.ExploreSubgraphReq) (*interfaces.ExploreSubgraphResp, error) {
	s.called = true
	s.exploreReq = req
	if s.exploreResp != nil {
		return s.exploreResp, nil
	}
	return &interfaces.ExploreSubgraphResp{Objects: map[string]any{}}, nil
}

func TestHandleExploreSubgraph_ForwardsExplorationParams(t *testing.T) {
	convey.Convey("探索参数原样透传", t, func() {
		stub := &stubSubgraphService{exploreResp: &interfaces.ExploreSubgraphResp{
			Objects: map[string]any{},
		}}
		handler := handleExploreSubgraph(stub)

		result, err := handler(context.Background(), mcpReq(map[string]any{
			"kn_id":                   "kn-001",
			"source_object_type_id":   "purchase_order",
			"direction":               "bidirectional",
			"path_length":             2,
			"concept_groups":          []any{"cg-1"},
			"include_incomplete_path": true,
			"limit":                   25,
			"offset":                  3,
			"sort":                    []any{map[string]any{"field": "created_at", "direction": "desc"}},
			"response_format":         "json",
		}))
		convey.So(err, convey.ShouldBeNil)

		req := stub.exploreReq
		convey.So(req, convey.ShouldNotBeNil)
		convey.So(req.SourceObjectTypeID, convey.ShouldEqual, "purchase_order")
		convey.So(req.Direction, convey.ShouldEqual, "bidirectional")
		convey.So(req.PathLength, convey.ShouldEqual, 2)
		convey.So(req.ConceptGroups, convey.ShouldResemble, []string{"cg-1"})
		convey.So(req.IncludeIncompletePath, convey.ShouldBeTrue)
		convey.So(req.Limit, convey.ShouldEqual, 25)
		convey.So(req.Offset, convey.ShouldEqual, 3)
		convey.So(toolResultText(result), convey.ShouldNotContainSubstring, `"cursor"`)
		convey.So(len(req.Sort), convey.ShouldEqual, 1)
		convey.So(req.Sort[0].Field, convey.ShouldEqual, "created_at")
	})
}

func TestSubgraphMCPPreservesStartingBatchSortingMetadata(t *testing.T) {
	const warning = "API resource uses its configured order"
	stub := &stubSubgraphService{
		exploreResp: &interfaces.ExploreSubgraphResp{
			Objects: map[string]any{}, RelationPaths: []any{}, IsSorted: false, Warnings: []string{warning},
		},
		queryResp: &interfaces.QueryInstanceSubgraphResp{Entries: []any{
			map[string]any{"is_sorted": false, "warnings": []string{warning}},
		}},
	}
	for _, mode := range []string{"json", "toon"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
				args    map[string]any
			}{
				{toolKeyExploreSubgraph, handleExploreSubgraph(stub), map[string]any{
					"kn_id": "kn", "source_object_type_id": "ot", "direction": "forward", "path_length": 1, "response_format": mode,
				}},
				{toolKeyQueryInstanceSubgraph, handleQueryInstanceSubgraph(stub), map[string]any{
					"kn_id": "kn", "relation_type_paths": []any{}, "response_format": mode,
				}},
			} {
				result, err := tc.handler(t.Context(), mcpReq(tc.args))
				if err != nil || result == nil || result.IsError {
					t.Fatalf("%s result=%#v error=%v", tc.name, result, err)
				}
				var text map[string]any
				if mode == "json" {
					err = json.Unmarshal([]byte(toolResultText(result)), &text)
				} else {
					err = toon.Unmarshal([]byte(toolResultText(result)), &text)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, payload := range []map[string]any{resultToMap(t, result), text} {
					if err := compileOutputSchema(t, "en-US", tc.name).Validate(payload); err != nil {
						t.Fatalf("%s response does not match schema: %v", tc.name, err)
					}
					if tc.name == toolKeyQueryInstanceSubgraph {
						payload = payload["entries"].([]any)[0].(map[string]any)
					}
					if payload["is_sorted"] != false || !reflect.DeepEqual(payload["warnings"], []any{warning}) {
						t.Fatalf("%s metadata=%#v", tc.name, payload)
					}
				}
			}
		})
	}
}

func TestHandleExploreSubgraph_IgnoresLegacySearchAfter(t *testing.T) {
	stub := &stubSubgraphService{}
	result, err := handleExploreSubgraph(stub)(t.Context(), mcpReq(map[string]any{
		"kn_id":                 "kn-001",
		"source_object_type_id": "ot-1",
		"direction":             "forward",
		"path_length":           1,
		"search_after":          []any{"raw-position"},
	}))
	if err != nil || result == nil || result.IsError || !stub.called {
		t.Fatalf("result=%#v called=%v error=%v", result, stub.called, err)
	}
}

func TestPathSubgraphMCPAcceptsOffsetOnStartingNode(t *testing.T) {
	input, _ := loadToolSchemas(toolKeyQueryInstanceSubgraph)
	schema, err := executableSchema(input)
	if err != nil {
		t.Fatal(err)
	}
	const raw = `{"kn_id":"kn","relation_type_paths":[{"object_types":[
		{"id":"ot1","condition":{"operation":"and"},"limit":10,"offset":20},
		{"id":"ot2","condition":{"operation":"and"},"limit":10}
	],"relation_types":[{"relation_type_id":"rel1"}]}]}`
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &arguments); err != nil {
		t.Fatal(err)
	}
	if err := validateTargetArguments(toolKeyQueryInstanceSubgraph, schema, arguments); err != nil {
		t.Fatalf("published path schema rejected nested offset: %v", err)
	}

	var args map[string]any
	if err := jsoncodec.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	stub := &stubSubgraphService{}
	result, err := handleQueryInstanceSubgraph(stub)(t.Context(), mcpReq(args))
	if err != nil || result == nil || result.IsError || stub.queryReq == nil {
		t.Fatalf("response=%#v error=%v", result, err)
	}
	if !reflect.DeepEqual(stub.queryReq.RelationTypePaths, args["relation_type_paths"]) {
		t.Fatalf("forwarded paths = %#v", stub.queryReq.RelationTypePaths)
	}
}

// If the required fields are missing, please name them. A general "required" will let the model guess which one is missing and then fill it in at will.
func TestHandleExploreSubgraph_NamesTheMissingRequiredField(t *testing.T) {
	base := map[string]any{
		"kn_id":                 "kn-001",
		"source_object_type_id": "ot-1",
		"direction":             "forward",
		"path_length":           1,
		"response_format":       "json",
	}
	for _, missing := range []string{"kn_id", "source_object_type_id", "direction"} {
		convey.Convey("缺 "+missing+" 时错误信息点名", t, func() {
			stub := &stubSubgraphService{}
			args := map[string]any{}
			for k, v := range base {
				if k != missing {
					args[k] = v
				}
			}
			result, err := handleExploreSubgraph(stub)(context.Background(), mcpReq(args))
			convey.So(err, convey.ShouldBeNil)
			convey.So(stub.called, convey.ShouldBeFalse)
			convey.So(toolResultText(result), convey.ShouldContainSubstring, missing)
		})
	}
}

// path_length is int, 0 cannot distinguish between "not passed" and "0 passed". The downstream does not report an error for 0, but only returns an empty subgraph.
// The caller will read "the parameters are not filled in correctly" as "nothing is connected" - this is the worst kind of failure.
func TestHandleExploreSubgraph_RejectsZeroPathLength(t *testing.T) {
	convey.Convey("path_length 为 0 直接拒绝，不去下游拿空子图", t, func() {
		stub := &stubSubgraphService{}
		result, err := handleExploreSubgraph(stub)(context.Background(), mcpReq(map[string]any{
			"kn_id":                 "kn-001",
			"source_object_type_id": "ot-1",
			"direction":             "forward",
			"response_format":       "json",
		}))
		convey.So(err, convey.ShouldBeNil)
		convey.So(stub.called, convey.ShouldBeFalse)
		convey.So(toolResultText(result), convey.ShouldContainSubstring, "path_length")
	})
}

// The tool surface only allows exploration parameters; the two internal parameters and need_total should not appear in the schema.
func TestExploreSubgraphSchema_ShapeAndRequiredFields(t *testing.T) {
	convey.Convey("explore_subgraph schema 形状正确", t, func() {
		input, output := loadToolSchemas("explore_subgraph")

		var in struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		convey.So(json.Unmarshal(input, &in), convey.ShouldBeNil)

		for _, key := range []string{"source_object_type_id", "direction", "path_length",
			"condition", "concept_groups", "include_incomplete_path", "limit", "sort", "offset"} {
			_, ok := in.Properties[key]
			convey.So(ok, convey.ShouldBeTrue)
		}
		for _, key := range []string{"exclude_system_properties", "ignore_local_index", "need_total",
			"relation_type_paths", "search_after", "cursor", "paging_mode"} {
			_, ok := in.Properties[key]
			convey.So(ok, convey.ShouldBeFalse)
		}
		// bkn_context is required by offerBKNContext during assembly.
		convey.So(in.Required, convey.ShouldResemble,
			[]string{"kn_id", "source_object_type_id", "direction", "path_length", "bkn_context"})

		var out struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		convey.So(json.Unmarshal(output, &out), convey.ShouldBeNil)
		for _, key := range []string{"objects", "isolated_objects", "relation_paths", "total_count", "is_sorted", "warnings"} {
			_, ok := out.Properties[key]
			convey.So(ok, convey.ShouldBeTrue)
		}
		convey.So(out.Properties["search_after"], convey.ShouldBeNil)
		convey.So(out.Properties["cursor"], convey.ShouldBeNil)
	})
}

// The upper and lower bounds of path_length are written firmly in the schema, so that the model can fill it in correctly at the first time; if it is missing, you have to wait for 400 downstream.
func TestExploreSubgraphSchema_PinsPathLengthBounds(t *testing.T) {
	convey.Convey("path_length 带 1-3 的上下界", t, func() {
		input, _ := loadToolSchemas("explore_subgraph")
		var in struct {
			Properties struct {
				PathLength struct {
					Minimum *int `json:"minimum"`
					Maximum *int `json:"maximum"`
				} `json:"path_length"`
			} `json:"properties"`
		}
		convey.So(json.Unmarshal(input, &in), convey.ShouldBeNil)
		convey.So(in.Properties.PathLength.Minimum, convey.ShouldNotBeNil)
		convey.So(*in.Properties.PathLength.Minimum, convey.ShouldEqual, 1)
		convey.So(in.Properties.PathLength.Maximum, convey.ShouldNotBeNil)
		// Downstream validateSubgraphSearchRequest is >3, the schema must be consistent with it.
		convey.So(*in.Properties.PathLength.Maximum, convey.ShouldEqual, 3)
	})
}

// The baseline schema is Chinese, and English is supplemented by the locale overlay. If you omit the addition, no error will be reported, only the English client will.
// See the Chinese description - especially the prompt "This is a valid conclusion, not a failure" in isolated_objects.
func TestExploreSubgraphSchema_DescriptionsAreLocalized(t *testing.T) {
	convey.Convey("explore_subgraph 的描述有 en-US 覆盖", t, func() {
		bundle := loadMCPLocaleBundle("en-US")
		convey.So(bundle, convey.ShouldNotBeNil)

		replacements := bundle.schemaDescriptions["explore_subgraph"]
		convey.So(len(replacements), convey.ShouldBeGreaterThan, 0)

		input, output := loadToolSchemas("explore_subgraph")
		wrapped, err := marshalToolSchema(input, output)
		convey.So(err, convey.ShouldBeNil)
		var wrapper map[string]any
		convey.So(json.Unmarshal(wrapped, &wrapper), convey.ShouldBeNil)

		// Each description in the baseline must have a corresponding coverage entry, otherwise the English client will silently fall back to Chinese.
		for _, path := range collectDescriptionPaths(wrapper, nil) {
			// bkn_context is injected by offerBKNContext at assembly time and is not part of the baseline of this file.
			// kn_version and draft_revision are injected by offerKnVersion, in English.
			if strings.Contains(path, "bkn_context") || strings.Contains(path, "kn_version") || strings.Contains(path, "draft_revision") {
				continue
			}
			convey.So(replacements[path], convey.ShouldNotBeBlank)
		}
	})
}

// collectDescriptionPaths collects the dotted paths of all descriptions in the schema, in the form.
// input_schema.properties.direction.description。
func collectDescriptionPaths(node any, prefix []string) []string {
	obj, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	paths := []string{}
	for key, value := range obj {
		next := append(append([]string{}, prefix...), key)
		if key == "description" {
			if _, isString := value.(string); isString {
				paths = append(paths, strings.Join(next, "."))
			}
			continue
		}
		paths = append(paths, collectDescriptionPaths(value, next)...)
	}
	return paths
}

// A relation type the exploration walked past because its backing resource is gone reaches the
// caller, in both formats, and the answer still matches the published output schema (#3436).
func TestHandleExploreSubgraphReportsSkippedRelationTypes(t *testing.T) {
	stub := &stubSubgraphService{exploreResp: &interfaces.ExploreSubgraphResp{
		Objects: map[string]any{}, RelationPaths: []any{},
		SkippedRelationTypes: []interfaces.SkippedRelationType{{
			RelationTypeID: "rt-1",
			Reason:         interfaces.DanglingReason{Kind: interfaces.DanglingKindResourceNotFound, ResourceID: "res-9"},
		}},
	}}
	for _, mode := range []string{"json", "toon"} {
		result, err := handleExploreSubgraph(stub)(t.Context(), mcpReq(map[string]any{
			"kn_id": "kn", "source_object_type_id": "ot", "direction": "forward", "path_length": 1, "response_format": mode,
		}))
		if err != nil || result == nil || result.IsError {
			t.Fatalf("%s result=%#v error=%v", mode, result, err)
		}
		payload := resultToMap(t, result)
		if err := compileOutputSchema(t, "en-US", toolKeyExploreSubgraph).Validate(payload); err != nil {
			t.Fatalf("%s response does not match schema: %v", mode, err)
		}
		want := []any{map[string]any{"relation_type_id": "rt-1",
			"reason": map[string]any{"kind": "resource_not_found", "resource_id": "res-9"}}}
		if !reflect.DeepEqual(payload["skipped_relation_types"], want) {
			t.Fatalf("%s skipped_relation_types = %v", mode, payload["skipped_relation_types"])
		}
	}

	// Nothing skipped, nothing said.
	result, err := handleExploreSubgraph(&stubSubgraphService{})(t.Context(), mcpReq(map[string]any{
		"kn_id": "kn", "source_object_type_id": "ot", "direction": "forward", "path_length": 1, "response_format": "json",
	}))
	if err != nil || result.IsError {
		t.Fatalf("result=%#v error=%v", result, err)
	}
	if _, present := resultToMap(t, result)["skipped_relation_types"]; present {
		t.Fatal("a healthy exploration reports skipped relation types")
	}
}
