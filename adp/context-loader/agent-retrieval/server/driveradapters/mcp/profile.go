// Copyright 2026 openbkn.ai
// Copyright The openbkn.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mcp

import (
	"context"
	"net/http"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
)

// mcpProfile is one published shape of the MCP server.
//
// Every profile assembles the same tools with the same handlers and
// middlewares; a profile only decides what it publishes and what the server
// instructions say. Assembling everything and narrowing afterwards keeps
// verifyDecoratorsLanded meaningful for every profile, and because mcp-go runs
// tool filters on tools/call as well as tools/list, a tool a profile drops is
// refused exactly like a tool that does not exist.
type mcpProfile struct {
	endpointPath string
	instructions func(*mcpLocaleBundle) string
	// published lists the tool names the profile offers. Nil offers every
	// assembled tool.
	published map[string]struct{}
	// gateway registers search_native_tools, describe_native_tool and
	// execute_native_tool over the long-tail targets.
	gateway bool
	// view rewrites how a published tool is described in a locale. Nil
	// publishes the assembled definition as is.
	view func(locale string, tool mcp.Tool) mcp.Tool
	// locale is the locale of the server the profile was applied to.
	locale string
	// textResults sends business results as text only, with the receipt in
	// _meta (see compactResultMiddleware).
	textResults bool
	// strictArguments refuses argument names a published definition does not
	// declare (see compactArgumentsMiddleware).
	strictArguments bool
}

// filter narrows a listing to what the profile publishes and rewrites each
// definition through its view. A nil published set offers every assembled
// tool, so a profile can rewrite definitions without narrowing the list.
func (p mcpProfile) filter(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	out := make([]mcp.Tool, 0, len(tools))
	for _, tool := range tools {
		if p.published != nil {
			if !p.publishes(tool.Name) && isBusinessTool(tool.Name) {
				continue
			}
		}
		if p.view != nil {
			tool = p.view(p.locale, tool)
		}
		out = append(out, tool)
	}
	return out
}

// publishes reports whether the profile offers the tool directly. Besides its
// fixed list, the compact profile offers the extension tools that ask for it
// (mcptool.ExtraTool.Compact), looked up per call because extensions register
// after this package initialises.
func (p mcpProfile) publishes(name string) bool {
	if _, ok := p.published[name]; ok {
		return true
	}
	if p.endpointPath != compactEndpointPath {
		return false
	}
	for _, tool := range mcptool.Extras() {
		if tool.Compact && (tool.Key == name || tool.Name == name) {
			return true
		}
	}
	return false
}

// rewritesListing reports whether the profile changes what tools/list returns,
// either by narrowing it or by rewriting a definition.
func (p mcpProfile) rewritesListing() bool {
	return p.published != nil || p.view != nil
}

// fullProfile is /mcp: every assembled tool, the inline sandbox execution
// tools among them, with the full instructions. Its only rewrite is the model
// view of bkn_context, which both entries publish.
var fullProfile = mcpProfile{
	endpointPath: endpointPath,
	instructions: (*mcpLocaleBundle).ServerInstructions,
	view:         modelContextToolView,
}

const compactEndpointPath = "/api/agent-retrieval/v1/mcp-compact"

// compactProfileTools is the fixed tool list of /mcp-compact. It is the same
// for every connection and every request; only deployment configuration and
// the caller's authorization change what a caller can use.
var compactProfileTools = []string{
	toolKeyStartInteraction,
	toolKeyFinishInteraction,
	toolKeyListKnowledgeNetworks,
	toolKeyGetKnDetail,
	toolKeySearchSchema,
	toolKeySearchInstance,
	toolKeyQueryObjectInstance,
	// Aggregation, ranking and multi-hop questions are the common case; behind
	// the gateway they cost three calls each, and hosts that only pass
	// network-scoped tools cannot reach them at all.
	toolKeyRunCypher,
	toolKeyQueryInstanceSubgraph,
}

// compactProfile is /mcp-compact: a small fixed tool list for hosts that load
// every tool definition into the model, with instructions that route only
// between those tools and the gateway to the long tail — sandbox execution
// included, reachable through the gateway rather than published.
var compactProfile = mcpProfile{
	endpointPath:    compactEndpointPath,
	instructions:    (*mcpLocaleBundle).CompactServerInstructions,
	published:       toolNameSet(append(slices.Clone(compactProfileTools), gatewayToolOrder...)),
	gateway:         true,
	view:            compactToolView,
	textResults:     true,
	strictArguments: true,
}

func toolNameSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// NewCompactMCPHandler builds the handler behind /mcp-compact, one server per
// locale like the full profile. There is no switch: a new URL is opt-in by
// itself, and /mcp is unaffected by it.
func NewCompactMCPHandler() http.Handler {
	return newLocalizedMCPHandlerForProfile(bkntrace.NewLifecycleClientFromEnv(), compactProfile)
}

// BuildCompactMCPInfoForLocale describes /mcp-compact: the full catalogue
// narrowed to the profile's tools, plus the gateway tools the full catalogue
// leaves out, so it agrees with the profile's tools/list. It carries no
// toolkit_version: the hash describes the published surface of /mcp.
// Compare it at GET /mcp/info.
func BuildCompactMCPInfoForLocale(endpoint, localeName string) (*MCPInfo, error) {
	info, err := buildMCPInfoForLocale(endpoint, localeName)
	if err != nil {
		return nil, err
	}
	tools := make([]MCPToolInfo, 0, len(compactProfile.published))
	for _, tool := range info.Tools {
		if compactProfile.publishes(tool.Name) || !isBusinessTool(tool.Name) {
			tools = append(tools, compactInfoView(localeName, tool))
		}
	}
	locale := loadMCPLocaleBundle(localeName)
	for _, key := range gatewayToolOrder {
		meta := locale.ToolMeta(key)
		input, output := tryLoadToolSchemas(locale, key)
		tools = append(tools, compactInfoView(localeName, MCPToolInfo{
			Name: meta.Name, Title: meta.Title, Group: meta.Group, GroupTitle: meta.GroupTitle,
			Order: meta.Order, Description: meta.Description, InputSchema: input, OutputSchema: output,
		}))
	}
	info.Tools = tools
	info.ToolCount = len(tools)
	return info, nil
}
