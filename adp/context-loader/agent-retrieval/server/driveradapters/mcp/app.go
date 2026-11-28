// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package mcp provides Streamable HTTP MCP Server for Agent Retrieval.
package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/drivenadapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/kncypher"
	logicsKlp "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knlogicpropertyresolver"
	logicsKqs "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knquerysubgraph"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knsearch"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/permissionguide"
)

const (
	// defaultSandboxPort is the restricted listener extension tools call back into.
	defaultSandboxPort              = 30780
	serverName                      = "context-loader"
	serverVersion                   = "1.0.0"
	endpointPath                    = "/api/agent-retrieval/v1/mcp"
	toolKeySearchSchema             = "search_schema"
	toolKeySearchInstance           = "search_instance"
	toolKeyQueryObjectInstance      = "query_object_instance"
	toolKeyQueryInstanceSubgraph    = "query_instance_subgraph"
	toolKeyExploreSubgraph          = "explore_subgraph"
	toolKeyGetLogicPropertiesValues = "get_logic_properties_values"
	toolKeyListKnowledgeNetworks    = "list_knowledge_networks"
	toolKeyGetKnDetail              = "get_kn_detail"
	toolKeyGetObjectTypes           = "get_object_types"
	toolKeyGetRelationTypes         = "get_relation_types"
	toolKeyRunCypher                = "run_cypher"
	// Bounds the lifetime of mcp-go's in-memory session state.
	mcpSessionIdleTTL = 30 * time.Minute
)

// NewMCPHandler creates an http.Handler for the MCP Streamable HTTP Server.
// Tool metadata comes from schemas/tools_meta.json; schemas from schemas/*.json.
//
// The tool set is fixed here, so this runs after the assembly registry is
// frozen — app.Run freezes first, then builds handlers. What each caller is
// shown is decided per request against the licence, not here.
func NewMCPHandler() http.Handler {
	return NewMCPHandlerForSandboxPort(defaultSandboxPort)
}

// NewMCPHandlerForSandboxPort creates an MCP handler whose inline PTC tools
// call back through the configured sandbox listener.
func NewMCPHandlerForSandboxPort(sandboxPort int) http.Handler {
	return newMCPHandlerWithLifecycle(bkntrace.NewLifecycleClientFromEnv(), sandboxPort)
}

func NewMCPHandlerWithLifecycle(lifecycleClient *bkntrace.LifecycleClient) http.Handler {
	return newMCPHandlerWithLifecycle(lifecycleClient, defaultSandboxPort)
}

func newMCPHandlerWithLifecycle(lifecycleClient *bkntrace.LifecycleClient, sandboxPort int) http.Handler {
	return newLocalizedMCPHandler(lifecycleClient, sandboxPort)
}

type localizedMCPHandler struct {
	handlers map[string]http.Handler
}

func newLocalizedMCPHandler(lifecycleClient *bkntrace.LifecycleClient, sandboxPort int) http.Handler {
	return newLocalizedMCPHandlerForProfile(lifecycleClient, sandboxPort, fullProfile)
}

func newLocalizedMCPHandlerForProfile(
	lifecycleClient *bkntrace.LifecycleClient, sandboxPort int, profile mcpProfile,
) http.Handler {
	handlers := make(map[string]http.Handler, 2)
	for _, locale := range []i18n.Language{i18n.SimplifiedChinese, i18n.AmericanEnglish} {
		srv, _ := newMCPServerForProfile(lifecycleClient, string(locale), sandboxPort, profile)
		handlers[string(locale)] = newMCPStreamableHTTPHandler(srv, profile.endpointPath)
	}
	return &localizedMCPHandler{handlers: handlers}
}

func newMCPStreamableHTTPHandler(srv *server.MCPServer, path string) http.Handler {
	return server.NewStreamableHTTPServer(srv,
		// The incoming ctx already carries the MCP client session; returning
		// r.Context() outright would drop it, and the session-level lifecycle
		// fallback would see every call as sessionless. Carry the gin
		// middleware's values across instead of replacing the whole context.
		server.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			return common.CopyRequestScopedValues(r.Context(), ctx)
		}),
		server.WithSessionIdleTTL(mcpSessionIdleTTL),
		server.WithEndpointPath(path),
	)
}

func (h *localizedMCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Every request carries its own language. An earlier version pinned the
	// locale to Mcp-Session-Id, guarding against a client that changes language
	// mid-session — which clients do not do, while the map itself became more
	// per-replica session state to keep alive (#954).
	locale := string(i18n.ResolveLanguage(r.Header.Get(i18n.AcceptLanguageHeader)))
	handler, ok := h.handlers[locale]
	if !ok {
		handler = h.handlers[defaultMCPLocale]
	}

	// The tool handlers read the effective locale from the request context, and
	// the origin the caller used so any Studio link they return points back to it.
	ctx := common.SetLanguageToCtx(r.Context(), common.Language(locale))
	r = r.WithContext(common.SetPublicOriginToCtx(ctx, common.PublicOriginFromRequest(r)))
	handler.ServeHTTP(w, r)
}

// newMCPServer assembles the tool surface. Split out of NewMCPHandler so tests
// can read the assembled set directly instead of driving a JSON-RPC handshake
// to find out what was registered.
//
// It returns the builder for those tests only — the serving path discards it.
// /mcp/info does NOT go through the builder: BuildMCPInfo is called per request
// from the REST handler, which has no access to one, and constructing a builder
// there would mean building all sixteen services again. It reads the same facts
// from mcptool instead (Extras / DecoratorFor / Allowed), and
// TestInfoAndToolsListAgree… pins the two answers together.
func newMCPServer(lifecycleClient *bkntrace.LifecycleClient) (*server.MCPServer, *toolBuilder) {
	return newMCPServerForLocale(lifecycleClient, defaultMCPLocale)
}

func newMCPServerForLocale(lifecycleClient *bkntrace.LifecycleClient, locale string) (*server.MCPServer, *toolBuilder) {
	return newMCPServerForLocaleAtSandboxPort(lifecycleClient, locale, defaultSandboxPort)
}

func newMCPServerForLocaleAtSandboxPort(
	lifecycleClient *bkntrace.LifecycleClient, locale string, sandboxPort int,
) (*server.MCPServer, *toolBuilder) {
	return newMCPServerForProfile(lifecycleClient, locale, sandboxPort, fullProfile)
}

// newMCPServerForProfile assembles every tool for every profile and lets the
// profile narrow what is published afterwards (see mcpProfile).
func newMCPServerForProfile(
	lifecycleClient *bkntrace.LifecycleClient, locale string, sandboxPort int, profile mcpProfile,
) (*server.MCPServer, *toolBuilder) {
	localeBundle := loadMCPLocaleBundle(locale)
	b := newToolBuilder(localeBundle)
	b.sandboxPort = sandboxPort

	bknBackend := drivenadapters.NewBknBackendAccess()
	schemaAccess := drivenadapters.NewObjectSchemaAccess()
	guide := permissionguide.New(config.NewConfigLoader().PermissionRequest, schemaAccess, bknBackend)

	knSearchService := knsearch.NewKnSearchService()
	b.add(toolKeySearchSchema, handleSearchSchema(knSearchService))
	b.add(toolKeySearchInstance, handleSearchInstance(knSearchService, guide))

	ontologyQuery := drivenadapters.NewOntologyQueryAccess()
	b.add(toolKeyQueryObjectInstance, handleQueryObjectInstance(ontologyQuery, guide))

	knQuerySubgraphService := logicsKqs.NewKnQuerySubgraphService()
	b.add(toolKeyQueryInstanceSubgraph, handleQueryInstanceSubgraph(knQuerySubgraphService))
	b.add(toolKeyExploreSubgraph, handleExploreSubgraph(knQuerySubgraphService))

	getLogicPropertiesValuesService := logicsKlp.NewKnLogicPropertyResolverService()
	b.add(toolKeyGetLogicPropertiesValues, handleGetLogicPropertiesValues(getLogicPropertiesValuesService, guide))

	b.add(toolKeyListKnowledgeNetworks, handleListKnowledgeNetworks(bknBackend))
	b.add(toolKeyGetKnDetail, handleGetKnDetail(bknBackend, schemaAccess))
	b.add(toolKeyGetObjectTypes, handleGetObjectTypes(bknBackend, schemaAccess))
	b.add(toolKeyGetRelationTypes, handleGetRelationTypes(bknBackend))

	cypherService := kncypher.NewKnCypherService()
	b.add(toolKeyRunCypher, handleRunCypher(cypherService, guide))

	// The lifecycle tools are registered straight onto the server by the tracing
	// adapter rather than through the builder. Claim their advertised names all
	// the same, so an enterprise tool cannot shadow one of them — mcp-go's
	// AddTool replaces a same-named tool silently, and these are core capability.
	b.claimLifecycleNames()
	b.claimGatewayNames()

	b.addExtras()
	b.verifyDecoratorsLanded()

	var mcpServer *server.MCPServer
	options := []server.ServerOption{
		server.WithToolCapabilities(true),
		server.WithInstructions(profile.instructions(localeBundle)),
		server.WithHooks(instructionHooks(locale, profile.gateway)),
	}
	if profile.textResults {
		// Outermost of all, so it projects the result the guard completed.
		options = append(options, server.WithToolHandlerMiddleware(compactResultMiddleware()))
	}
	if profile.strictArguments {
		// Before the guard, so a refused call leaves no Operation.
		options = append(options, server.WithToolHandlerMiddleware(compactArgumentsMiddleware(
			func(ctx context.Context, name string) (mcp.Tool, bool) {
				registered := mcpServer.GetTool(name)
				if registered == nil {
					return mcp.Tool{}, false
				}
				tools := b.filter(ctx, []mcp.Tool{registered.Tool})
				if profile.rewritesListing() {
					tools = profile.filter(ctx, tools)
				}
				if len(tools) == 0 {
					return mcp.Tool{}, false
				}
				return tools[0], true
			})))
	}
	options = append(options,
		// Of the per-call checks, the licence gate goes first. mcp-go applies middlewares in reverse,
		// so the first one registered is the outermost and runs before the
		// lifecycle guard — an under-licensed enterprise tool must answer
		// "no such tool", not "conversation_required", or the paid surface
		// announces itself to anyone probing.
		server.WithToolHandlerMiddleware(mcptool.GateMiddleware()),
		// Before the lifecycle guard: a call outside an execution credential's
		// network is refused before it records anything.
		server.WithToolHandlerMiddleware(delegationScopeMiddleware()),
		server.WithToolHandlerMiddleware(lifecycleToolMiddleware(lifecycleClient)),
		// Not just a listing filter. Since mcp-go v0.55.0 the filter also runs
		// on tools/call, and a tool it drops is refused by mcp-go itself with
		// the same error code and text an unknown tool gets. That is what makes
		// an unlicensed enterprise tool indistinguishable from one that was
		// never built in — the gate middleware above still refuses it, but a
		// middleware's error can only ever surface as INTERNAL_ERROR, which is
		// a code an unknown tool never returns. Removing this line reopens that
		// difference; TestRefusalIsIndistinguishableFromAnUnknownTool is what
		// notices.
		server.WithToolFilter(b.filter),
	)
	if profile.rewritesListing() {
		// Filters stack and run in order, on tools/list and tools/call alike,
		// so the licence filter above still applies and a tool this profile
		// does not publish is refused exactly like an unknown one.
		options = append(options, server.WithToolFilter(profile.filter))
	}
	mcpServer = server.NewMCPServer(serverName, serverVersion, options...)
	registerLifecycleTools(mcpServer, lifecycleClient, localeBundle)
	b.attach(mcpServer)
	if profile.gateway {
		registerGatewayTools(mcpServer, b, lifecycleClient)
	}
	return mcpServer, b
}

// Prefix for this service's own `_meta` keys on a tool.
//
// MCP reserves modelcontextprotocol.io/ and mcp.dev/ for itself and asks
// everyone else to prefix with a domain they control, so these keys cannot
// collide with a future protocol field of the same short name.
const toolMetaKeyPrefix = "openbkn.ai/"

// Presentation hints that have no field of their own in the protocol. `title`
// does have one and is set on the tool directly.
const (
	toolMetaKeyGroup      = toolMetaKeyPrefix + "group"
	toolMetaKeyGroupTitle = toolMetaKeyPrefix + "group_title"
	toolMetaKeyOrder      = toolMetaKeyPrefix + "order"
)

func newToolWithSchemas(meta ToolMeta, input, output json.RawMessage) mcp.Tool {
	tool := mcp.NewToolWithRawSchema(meta.Name, meta.Description, input)
	tool.RawOutputSchema = output
	tool.Title = meta.Title
	// Annotations are keyed by the advertised name, which is also the tool key
	// in tools_meta.json. Every registration path lands here - the builder, the
	// PTC execution tools and the lifecycle pair - so one lookup covers them all.
	tool.Annotations = annotationFor(meta.Name)
	tool.Annotations.Title = meta.Title
	if fields := toolDisplayMetaFields(meta); len(fields) > 0 {
		tool.Meta = &mcp.Meta{AdditionalFields: fields}
	}
	return tool
}

// toolDisplayMetaFields renders the non-protocol presentation hints as `_meta`
// entries, omitting whatever the tool did not declare — an absent key is how a
// client tells "ungrouped" from "grouped under the empty string".
func toolDisplayMetaFields(meta ToolMeta) map[string]any {
	fields := map[string]any{}
	if meta.Group != "" {
		fields[toolMetaKeyGroup] = meta.Group
	}
	if meta.GroupTitle != "" {
		fields[toolMetaKeyGroupTitle] = meta.GroupTitle
	}
	if meta.Order != 0 {
		fields[toolMetaKeyOrder] = meta.Order
	}
	return fields
}

// instructionHooks swaps in the enterprise server instructions per
// initialize, so a licence installed after start-up takes effect without a
// restart and an unlicensed binary keeps the community text.
func instructionHooks(locale string, compact bool) *server.Hooks {
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		override, ok := mcptool.InstructionsOverride()
		if !ok || !override.Allowed() || result == nil {
			return
		}
		render := override.Full
		if compact {
			render = override.Compact
		}
		if render == nil {
			return
		}
		if text := render(locale); text != "" {
			result.Instructions = text
		}
	})
	return hooks
}
