// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// shortSchemaMiddleware rewrites the text of a search_schema answer to its short layout. It
// runs outside the decorators and the lifecycle guard, so it covers what an extension added,
// and Trace keeps the full answer.
//
// Only the text changes. structuredContent stays as the output schema declares it, for the
// clients that read fields from it.
func shortSchemaMiddleware() server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := next(ctx, req)
			if err != nil || result == nil || result.IsError || !wantsShortSchema(req) {
				return result, err
			}
			return withShortSchemaText(result), nil
		}
	}
}

// wantsShortSchema reports whether the caller reads the answer as text and did not ask for
// the full entries. A call that asks for JSON is a program reading fields; schema_brief=false
// and include_columns=true ask for what the short layout leaves out.
func wantsShortSchema(req mcp.CallToolRequest) bool {
	if req.Params.Name != toolKeySearchSchema {
		return false
	}
	format, err := GetResponseFormatFromRequest(req)
	if err != nil || format != rest.FormatTOON {
		return false
	}
	return req.GetBool("schema_brief", true) && !req.GetBool("include_columns", false)
}

func withShortSchemaText(result *mcp.CallToolResult) *mcp.CallToolResult {
	payload, ok := structuredContentAsMap(result.StructuredContent)
	if !ok || len(result.Content) == 0 || isTraceAvailabilityDiagnostic(result.Content[0]) {
		return result
	}
	if _, answered := payload["object_types"]; !answered {
		return result
	}
	delete(payload, "bkn_receipt")
	_, text, err := rest.MarshalResponse(rest.FormatTOON, interfaces.ShortSearchSchema(payload))
	if err != nil {
		return result
	}
	short := *result
	short.Content = append([]mcp.Content{mcp.NewTextContent(string(text))}, result.Content[1:]...)
	return &short
}
