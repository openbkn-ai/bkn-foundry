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
	"math"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
)

// resultControlMetaKey carries the result guide's machine-readable form in
// _meta on the compact profile, beside the receipt.
const resultControlMetaKey = "openbkn.ai/result_control"

// Coverage states of a direct result (design #1175 §13.2). output_coverage is
// how much of what this call fetched is shown; data_coverage is whether this
// call covered everything the question asks about.
const (
	outputCoverageFull = "full"
	outputCoveragePage = "page"
	// outputCoveragePreview marks an answer the tool narrowed to fit one result.
	outputCoveragePreview = "preview"

	dataCoverageAll     = "all"
	dataCoveragePartial = "partial"
	dataCoverageUnknown = "unknown"
)

// resultFacts is what a direct tool's result says about itself: how much it
// holds, how far it covers, and the next call when the server can prove one.
type resultFacts struct {
	countKey  string
	countArgs map[string]any
	output    string
	data      string
	// next holds the arguments of the next call, nil when there is none.
	next map[string]any
}

// resultFactReaders are the direct business tools of /mcp-compact. Each reads
// the call's own arguments and the payload it returned; nothing else.
var resultFactReaders = map[string]func(arguments, payload map[string]any) resultFacts{
	toolKeyListKnowledgeNetworks: listKnowledgeNetworksFacts,
	toolKeyGetKnDetail:           knDetailFacts,
	toolKeySearchSchema:          searchSchemaFacts,
	toolKeySearchInstance:        searchInstanceFacts,
	toolKeyQueryObjectInstance:   queryObjectInstanceFacts,
	toolKeyRunCypher:             runCypherFacts,
	toolKeyQueryInstanceSubgraph: subgraphFacts,
}

// withResultGuide puts the guide of a direct tool's successful result before
// the projected data, so a host that cuts a long result short still shows
// where to go next, and adds its machine-readable form to _meta. It reads the
// structured payload of result, the one the projection dropped. Any other
// result is returned as projected.
func withResultGuide(ctx context.Context, req mcp.CallToolRequest, result, projected *mcp.CallToolResult) *mcp.CallToolResult {
	read, direct := resultFactReaders[req.Params.Name]
	if !direct || result.IsError || projected.IsError {
		return projected
	}
	payload, ok := structuredContentAsMap(result.StructuredContent)
	if !ok || onlyReceipt(payload) {
		return projected
	}
	arguments := req.GetArguments()
	facts := read(arguments, payload)
	tool := req.Params.Name
	knID, _ := arguments["kn_id"].(string)
	if knID == "" {
		knID = getKnIDFromHeader(req)
	}

	lang := i18n.GetLanguageByCtx(ctx)
	rangeKey, rangeArgs := "agentRetrieval.Detail.ResultGuideRange", map[string]any{
		"Tool": tool, "KnID": knID, "Count": renderGuideText(lang, facts.countKey, facts.countArgs),
		"Output": facts.output, "Data": facts.data,
	}
	if knID == "" {
		rangeKey = "agentRetrieval.Detail.ResultGuideRangeNoKn"
	}
	text := renderGuideText(lang, rangeKey, rangeArgs)

	control := map[string]any{"tool_name": tool, "output_coverage": facts.output, "data_coverage": facts.data}
	if knID != "" {
		control["kn_id"] = knID
	}
	if facts.next != nil {
		encoded, err := jsoncodec.Marshal(facts.next)
		if err == nil {
			text += "\n" + renderGuideText(lang, "agentRetrieval.Detail.ResultGuideNextPage", map[string]any{"Tool": tool}) + string(encoded)
			control["next_call"] = map[string]any{"name": tool, "arguments": facts.next}
		}
	}

	guided := *projected
	guided.Content = append([]mcp.Content{mcp.NewTextContent(text)}, projected.Content...)
	meta := &mcp.Meta{AdditionalFields: map[string]any{}}
	if projected.Meta != nil {
		meta.ProgressToken = projected.Meta.ProgressToken
		maps.Copy(meta.AdditionalFields, projected.Meta.AdditionalFields)
	}
	meta.AdditionalFields[resultControlMetaKey] = control
	guided.Meta = meta
	return &guided
}

func renderGuideText(lang i18n.Language, key string, args map[string]any) string {
	text, err := i18n.Render(lang, key, args)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return text
}

// nextArguments copies a call's arguments for its next page. bkn_context is
// per call and the model supplies it again, so it is left out.
func nextArguments(arguments map[string]any, set map[string]any) map[string]any {
	next := make(map[string]any, len(arguments)+len(set))
	for key, value := range arguments {
		if key != "bkn_context" {
			next[key] = value
		}
	}
	maps.Copy(next, set)
	return next
}

func rowFacts(n int) resultFacts {
	return resultFacts{countKey: "agentRetrieval.Detail.ResultGuideRows", countArgs: map[string]any{"N": n}}
}

func rowsOfTotalFacts(n int, total int64) resultFacts {
	return resultFacts{countKey: "agentRetrieval.Detail.ResultGuideRowsOfTotal", countArgs: map[string]any{"N": n, "Total": total}}
}

func listKnowledgeNetworksFacts(arguments, payload map[string]any) resultFacts {
	n := len(asList(payload["entries"]))
	total, _ := asWholeNumber(payload["total_count"])
	offset, _ := asWholeNumber(arguments["offset"])
	facts := rowsOfTotalFacts(n, total)
	facts.output, facts.data = coverageOfOffsetPage(offset, n, total)
	if n > 0 && offset+int64(n) < total {
		facts.next = nextArguments(arguments, map[string]any{"offset": offset + int64(n)})
	}
	return facts
}

func queryObjectInstanceFacts(arguments, payload map[string]any) resultFacts {
	n := len(asList(payload["datas"]))
	total, hasTotal := asWholeNumber(payload["total_count"])
	facts := rowFacts(n)
	if hasTotal {
		facts = rowsOfTotalFacts(n, total)
	}
	cursor, _ := payload["cursor"].(string)
	cursorMode, _ := arguments["paging_mode"].(string)
	offset, _ := asWholeNumber(arguments["offset"])
	switch {
	case cursor != "":
		// The continuation keeps the first page's arguments, offset included.
		facts.output, facts.data = outputCoveragePage, dataCoveragePartial
		facts.next = nextArguments(arguments, map[string]any{"cursor": cursor})
	case cursorMode == "cursor":
		// The last page of a cursor query: the earlier pages were read before.
		facts.output, facts.data = outputCoveragePage, dataCoverageAll
		if _, continued := arguments["cursor"]; !continued {
			facts.output = outputCoverageFull
		}
	case hasTotal:
		facts.output, facts.data = coverageOfOffsetPage(offset, n, total)
		if n > 0 && offset+int64(n) < total {
			facts.next = nextArguments(arguments, map[string]any{"offset": offset + int64(n)})
		}
	default:
		facts.output, facts.data = outputCoverageFull, dataCoverageUnknown
	}
	return facts
}

// coverageOfOffsetPage places one offset page inside a known total.
func coverageOfOffsetPage(offset int64, n int, total int64) (output, data string) {
	if offset == 0 && int64(n) >= total {
		return outputCoverageFull, dataCoverageAll
	}
	return outputCoveragePage, dataCoveragePartial
}

func knDetailFacts(_, payload map[string]any) resultFacts {
	objects, relations := len(asList(payload["object_types"])), len(asList(payload["relation_types"]))
	if count, ok := asWholeNumber(payload["object_type_count"]); ok && count > 0 {
		objects = int(count)
	}
	if count, ok := asWholeNumber(payload["relation_type_count"]); ok && count > 0 {
		relations = int(count)
	}
	facts := resultFacts{
		countKey:  "agentRetrieval.Detail.ResultGuideSchema",
		countArgs: map[string]any{"Objects": objects, "Relations": relations},
		output:    outputCoverageFull, data: dataCoverageAll,
	}
	// The notice says the answer was narrowed, and how to read the rest. A complete compact
	// answer carries one too, which says that nothing is missing.
	complete, _ := payload["schema_complete"].(bool)
	if notice, _ := payload["notice"].(string); notice != "" && !complete {
		facts.output = outputCoveragePreview
	}
	return facts
}

// Relevance search returns its top matches: what it did not return may still
// exist, so its data coverage is partial.
func searchSchemaFacts(_, payload map[string]any) resultFacts {
	return resultFacts{
		countKey: "agentRetrieval.Detail.ResultGuideSchema",
		countArgs: map[string]any{
			"Objects": len(asList(payload["object_types"])), "Relations": len(asList(payload["relation_types"])),
		},
		output: outputCoverageFull, data: dataCoveragePartial,
	}
}

func searchInstanceFacts(_, payload map[string]any) resultFacts {
	facts := resultFacts{
		countKey:  "agentRetrieval.Detail.ResultGuideInstances",
		countArgs: map[string]any{"N": len(asList(payload["nodes"]))},
	}
	facts.output, facts.data = outputCoverageFull, dataCoveragePartial
	return facts
}

func runCypherFacts(_, payload map[string]any) resultFacts {
	facts := rowFacts(len(asList(payload["entries"])))
	facts.output, facts.data = outputCoverageFull, dataCoverageAll
	if limited, _ := payload["limited"].(bool); limited {
		facts.data = dataCoveragePartial
	}
	return facts
}

// Each path pages its own start objects and reports no total, so whether more
// exist is unknown.
func subgraphFacts(_, payload map[string]any) resultFacts {
	return resultFacts{
		countKey:  "agentRetrieval.Detail.ResultGuidePaths",
		countArgs: map[string]any{"N": len(asList(payload["entries"]))},
		output:    outputCoverageFull, data: dataCoverageUnknown,
	}
}

func asList(value any) []any {
	list, _ := value.([]any)
	return list
}

// asWholeNumber reads a non-negative integer from a decoded JSON value.
func asWholeNumber(value any) (int64, bool) {
	var number float64
	switch v := value.(type) {
	case float64:
		number = v
	case int:
		number = float64(v)
	case int64:
		number = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	if number < 0 || number != math.Trunc(number) {
		return 0, false
	}
	return int64(number), true
}
