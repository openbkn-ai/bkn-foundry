// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package driveradapters defines driver adapters.
// @file rest_private_handler.go
// @description: Define rest private interface adapter.
package driveradapters

import (
	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
	sharedrest "github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knlogicpropertyresolver"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knqueryobjectinstance"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knquerysubgraph"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knquerytools"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters/knsearch"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type restPrivateHandler struct {
	KnLogicPropertyResolverHandler knlogicpropertyresolver.KnLogicPropertyResolverHandler
	KnQueryObjectInstanceHandler   knqueryobjectinstance.KnQueryObjectInstanceHandler
	KnQuerySubgraphHandler         knquerysubgraph.KnQuerySubgraphHandler
	KnSearchHandler                knsearch.KnSearchHandler
	KnQueryToolsHandler            knquerytools.KnQueryToolsHandler
	Logger                         interfaces.Logger
	LifecycleClient                *bkntrace.LifecycleClient
}

// NewRestPrivateHandler createrestHandlerinstance.
func NewRestPrivateHandler(logger interfaces.Logger) interfaces.HTTPRouterInterface {
	return &restPrivateHandler{
		KnLogicPropertyResolverHandler: knlogicpropertyresolver.NewKnLogicPropertyResolverHandler(),
		KnQueryObjectInstanceHandler:   knqueryobjectinstance.NewKnQueryObjectInstanceHandler(),
		KnQuerySubgraphHandler:         knquerysubgraph.NewKnQuerySubgraphHandler(),
		KnSearchHandler:                knsearch.NewKnSearchHandler(),
		KnQueryToolsHandler:            knquerytools.NewKnQueryToolsHandler(),
		Logger:                         logger,
		LifecycleClient:                bkntrace.NewLifecycleClientFromEnv(),
	}
}

// PrivateRouteMiddleware is the middleware chain of the trusted in-cluster
// router (identity from X-Account-* headers). RegisterRouter installs exactly
// this chain; it is exported so that an edition can drive the routes it
// contributed through the real guard in its own tests. Never serve it to
// callers that are not trusted.
func PrivateRouteMiddleware(logger interfaces.Logger, lifecycle *bkntrace.LifecycleClient, basePath string) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		restroute.Gate(restroute.Private, basePath), middlewareRequestLog(logger), middlewareTrace,
		sharedrest.LanguageMiddleware(), sharedrest.PrivateNoCacheMiddleware(),
		middlewareHeaderAuthContext(), middlewareResponseFormat(), middlewareLifecycle(lifecycle),
	}
}

// RegisterRouter registers routes.
func (r *restPrivateHandler) RegisterRouter(engine *gin.RouterGroup) {
	engine.Use(PrivateRouteMiddleware(r.Logger, r.LifecycleClient, engine.BasePath())...)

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
	restroute.Install(engine, restroute.Private)

}
