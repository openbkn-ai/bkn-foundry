// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	sharedrest "github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/drivenadapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knlogicpropertyresolver"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knqueryobjectinstance"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knquerysubgraph"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knquerytools"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knsearch"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/mcp"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	infraerrors "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	infrarest "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type restPublicHandler struct {
	Hydra                          interfaces.Hydra
	AppKeys                        interfaces.AppKeyVerifier
	MCPHandler                     http.Handler
	KnLogicPropertyResolverHandler knlogicpropertyresolver.KnLogicPropertyResolverHandler
	KnQueryObjectInstanceHandler   knqueryobjectinstance.KnQueryObjectInstanceHandler
	KnQuerySubgraphHandler         knquerysubgraph.KnQuerySubgraphHandler
	KnSearchHandler                knsearch.KnSearchHandler
	KnQueryToolsHandler            knquerytools.KnQueryToolsHandler
	Logger                         interfaces.Logger
	LifecycleClient                *bkntrace.LifecycleClient
	// CompactMCPHandler serves /mcp-compact.
	CompactMCPHandler http.Handler
}

var (
	buildMCPInfo        = mcp.BuildMCPInfoForLocale
	buildCompactMCPInfo = mcp.BuildCompactMCPInfoForLocale
)

// NewRestPublicHandler createrestHandlerinstance.
func NewRestPublicHandler(logger interfaces.Logger) interfaces.HTTPRouterInterface {
	return &restPublicHandler{
		Hydra:                          drivenadapters.NewHydra(),
		AppKeys:                        drivenadapters.NewAppKeyVerifier(),
		MCPHandler:                     mcp.NewMCPHandler(),
		CompactMCPHandler:              mcp.NewCompactMCPHandler(),
		KnLogicPropertyResolverHandler: knlogicpropertyresolver.NewKnLogicPropertyResolverHandler(),
		KnQueryObjectInstanceHandler:   knqueryobjectinstance.NewKnQueryObjectInstanceHandler(),
		KnQuerySubgraphHandler:         knquerysubgraph.NewKnQuerySubgraphHandler(),
		KnSearchHandler:                knsearch.NewKnSearchHandler(),
		KnQueryToolsHandler:            knquerytools.NewKnQueryToolsHandler(),
		Logger:                         logger,
		LifecycleClient:                bkntrace.NewLifecycleClientFromEnv(),
	}
}

// NewMCPOnlyHandler serves the MCP endpoints (/mcp and /mcp-compact, with their
// /info) of the public API and nothing else: no /kn REST route, no edition
// route and no /in router. It carries the same authentication, execution
// credential and lifecycle middleware as the public router, so a caller is
// authenticated exactly as on the main port.
//
// It is meant for an extra listener (see extension/listener) that untrusted
// workloads may reach: routes that are not registered here answer 404 there.
func NewMCPOnlyHandler(logger interfaces.Logger) http.Handler {
	gin.SetMode(gin.ReleaseMode)
	r := &restPublicHandler{
		Hydra:             drivenadapters.NewHydra(),
		AppKeys:           drivenadapters.NewAppKeyVerifier(),
		MCPHandler:        mcp.NewMCPHandler(),
		CompactMCPHandler: mcp.NewCompactMCPHandler(),
		Logger:            logger,
		LifecycleClient:   bkntrace.NewLifecycleClientFromEnv(),
	}
	return r.mcpOnlyEngine()
}

func (r *restPublicHandler) mcpOnlyEngine() *gin.Engine {
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.UseRawPath = true
	NewHTTPHealthHandler().RegisterRouter(engine.Group("/health"))
	group := engine.Group("/api/agent-retrieval/v1")
	group.Use(gin.Recovery())
	r.useMiddleware(group)
	r.registerMCPRoutes(group)
	return engine
}

func (r *restPublicHandler) useMiddleware(engine *gin.RouterGroup) {
	engine.Use(PublicRouteMiddleware(r.Logger, r.Hydra, r.AppKeys, r.LifecycleClient, engine.BasePath())...)
}

// PublicRouteMiddleware is the middleware chain of the public router, in order:
// licence gate, request log, trace, language, no-cache, token introspection (or
// AppKey verification), response format and the lifecycle guard. RegisterRouter
// installs exactly this chain; it is exported so that an edition can drive the
// routes it contributed through the real guard in its own tests.
func PublicRouteMiddleware(
	logger interfaces.Logger, hydra interfaces.Hydra, appKeys interfaces.AppKeyVerifier,
	lifecycle *bkntrace.LifecycleClient, basePath string,
) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		restroute.Gate(restroute.Public, basePath), middlewareRequestLog(logger), middlewareTrace,
		sharedrest.LanguageMiddleware(), sharedrest.PrivateNoCacheMiddleware(),
		middlewareIntrospectVerify(hydra, appKeys), middlewareResponseFormat(), middlewareLifecycle(lifecycle),
	}
}

// RegisterRouter registers public routes.
func (r *restPublicHandler) RegisterRouter(engine *gin.RouterGroup) {
	r.useMiddleware(engine)

	engine.POST("/kn/logic-property-resolver", r.KnLogicPropertyResolverHandler.ResolveLogicProperties)
	engine.POST("/kn/query_object_instance", r.KnQueryObjectInstanceHandler.QueryObjectInstance)
	engine.POST("/kn/query_instance_subgraph", r.KnQuerySubgraphHandler.QueryInstanceSubgraph)
	engine.POST("/kn/explore_subgraph", r.KnQuerySubgraphHandler.ExploreSubgraph)
	engine.POST("/kn/search_schema", r.KnSearchHandler.SearchSchema)
	engine.POST("/kn/search_instance", r.KnSearchHandler.SearchInstance)
	engine.POST("/kn/kn_search", r.KnSearchHandler.KnSearch)

	// Also served as MCP tools.
	engine.POST("/kn/run_cypher", r.KnQueryToolsHandler.RunCypher)
	engine.POST("/kn/list_knowledge_networks", r.KnQueryToolsHandler.ListKnowledgeNetworks)
	engine.POST("/kn/get_kn_detail", r.KnQueryToolsHandler.GetKnDetail)
	engine.POST("/kn/get_object_types", r.KnQueryToolsHandler.GetObjectTypes)
	engine.POST("/kn/get_relation_types", r.KnQueryToolsHandler.GetRelationTypes)

	// Routes the enterprise code line contributed; empty in a community binary.
	restroute.Install(engine, restroute.Public)

	r.registerMCPRoutes(engine)
}

func (r *restPublicHandler) registerMCPRoutes(engine *gin.RouterGroup) {
	// MCP Server (Bearer token auth, supports Cursor/Claude Desktop)
	// GET /mcp/info returns the self-description (tool catalog and connection
	// details). All other
	// requests use standard MCP Streamable HTTP.
	engine.Any("/mcp/*path", r.handleMCP)
	// The catch-all does not match the bare path, and gin would answer it with a
	// 307 to /mcp/. Serve it directly, so a client that does not follow
	// redirects still connects and none pays for the extra round trip.
	engine.Any("/mcp", r.handleMCP)

	// The compact profile is a sibling of /mcp, not a child: under /mcp the
	// catch-all above would take it. It shares every middleware registered on
	// this group.
	engine.Any("/mcp-compact/*path", r.handleCompactMCP)
	engine.Any("/mcp-compact", r.handleCompactMCP)
}

// handleMCP dispatches requests inside the MCP catch-all route.
//
// Path layout:
//
//	/mcp                 MCP with the business tools
//	/mcp/info            Self-description for /mcp
func (r *restPublicHandler) handleMCP(c *gin.Context) {
	r.serveMCP(c, r.MCPHandler, buildMCPInfo)
}

// handleCompactMCP dispatches /mcp-compact the same way: /mcp-compact/info is
// the compact self-description, everything else goes to the compact server.
func (r *restPublicHandler) handleCompactMCP(c *gin.Context) {
	r.serveMCP(c, r.CompactMCPHandler, buildCompactMCPInfo)
}

type mcpInfoBuilder func(endpoint, locale string) (*mcp.MCPInfo, error)

func (r *restPublicHandler) serveMCP(c *gin.Context, handler http.Handler, info mcpInfoBuilder) {
	if c.Request.Method == http.MethodGet && c.Param("path") == mcpInfoPath {
		r.replyMCPInfo(c, mcpEndpointURL(c.Request), info)
		return
	}
	handler.ServeHTTP(c.Writer, c.Request)
}

// MCP catch-all subpaths are centralized so this list matches dispatch order.
const (
	mcpPath     = "/mcp"
	mcpInfoPath = "/info"
)

// replyMCPInfo returns the self-description for an MCP endpoint.
func (r *restPublicHandler) replyMCPInfo(c *gin.Context, endpoint string, build mcpInfoBuilder) {
	info, err := build(endpoint, string(common.GetLanguageFromCtx(c.Request.Context())))
	if err != nil {
		if r.Logger != nil {
			r.Logger.Errorf("BuildMCPInfo failed: %v", err)
		}
		sharedrest.MarkLocalizedCacheableResponse(c)
		infrarest.ReplyError(c, infraerrors.NewHTTPError(
			c.Request.Context(), http.StatusInternalServerError, infraerrors.ErrExtMCPInfoBuildFailed, nil))
		return
	}
	c.JSON(http.StatusOK, info)
}

// mcpEndpointURL derives the public MCP endpoint by removing a trailing /info.
func mcpEndpointURL(req *http.Request) string {
	scheme := requestScheme(req)
	base := strings.TrimSuffix(req.URL.Path, "/info")
	return scheme + "://" + req.Host + base
}

// publicEndpointURL builds another public endpoint of this service from the
// route-group prefix. It is used where removing a suffix from the current URL
// is insufficient, such as /ptc/toolkit describing /mcp.
//
//nolint:unused // Retained for public endpoint URL construction.
func publicEndpointURL(req *http.Request, suffix string) string {
	base := req.URL.Path
	if i := strings.Index(base, "/v1/"); i >= 0 {
		base = base[:i+len("/v1")]
	}
	return requestScheme(req) + "://" + req.Host + base + suffix
}

func requestScheme(req *http.Request) string {
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	if p := req.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	}
	return scheme
}
