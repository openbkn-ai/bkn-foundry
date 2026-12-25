// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mcp

import (
	"context"
	jsonv2 "encoding/json/v2"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/kncypher"
	logicsKqs "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knquerysubgraph"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knschema"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knsearch"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/objectpermission"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/permissionguide"
)

const (
	defaultResolveMaxRepairRounds = 1
	defaultResolveMaxConcurrency  = 4
)

// handleSearchSchema returns a tool handler for search_schema.
func handleSearchSchema(knSearchService knsearch.KnSearchService) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		authCtx, _ := common.GetAccountAuthContextFromCtx(ctx)

		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		schemaReq := buildSearchSchemaReqFromMCP(req, authCtx)
		// The MCP surface only issues underivable operators, and comparison operators are determined by the attribute type.
		schemaReq.IndexOpsOnly = true

		resp, err := knSearchService.SearchSchema(ctx, schemaReq)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// buildSearchSchemaReqFromMCP populates SearchSchemaReq from MCP transport.
func buildSearchSchemaReqFromMCP(req mcp.CallToolRequest, authCtx *interfaces.AccountAuthContext) *interfaces.SearchSchemaReq {
	schemaReq := &interfaces.SearchSchemaReq{}
	_ = bindArguments(req, schemaReq)

	// MCP (LLM) scenario defaults to simplified Schema: use brief when schema_brief is not explicitly passed.
	// Smaller and preserved data_source.id / attribute name/type/condition_operations;
	// Explicitly pass schema_brief=false when the complete schema of attribute comments/primary keys/labels is required.
	if schemaReq.SchemaBrief == nil {
		brief := true
		schemaReq.SchemaBrief = &brief
	}
	// An agent reads the response into its context, so a wide object type gives the properties
	// the query is about in full and the rest by name unless it asks for all.
	if schemaReq.FieldScope == "" {
		schemaReq.FieldScope = interfaces.FieldScopeRelevant
	}

	schemaReq.XKnID = getKnIDFromHeader(req)
	if authCtx != nil {
		schemaReq.XAccountID = authCtx.AccountID
		schemaReq.XAccountType = string(authCtx.AccountType)
	}
	return schemaReq
}

// handleSearchInstance returns a tool handler for search_instance.
func handleSearchInstance(knSearchService knsearch.KnSearchService,
	guide *permissionguide.Guide) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		authCtx, _ := common.GetAccountAuthContextFromCtx(ctx)

		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		instanceReq := &interfaces.SearchInstanceReq{}
		_ = bindArguments(req, instanceReq)
		// The MCP surface only emits non-derivable operators, and the comparison operator is determined by the attribute type - the same posture as search_schema.
		instanceReq.IndexOpsOnly = true
		instanceReq.XKnID = getKnIDFromHeader(req)
		if authCtx != nil {
			instanceReq.XAccountID = authCtx.AccountID
			instanceReq.XAccountType = string(authCtx.AccountType)
		}

		resp, err := knSearchService.SearchInstance(ctx, instanceReq)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		resp.PermissionGuidance = permissionGuidancesForObjectImpacts(ctx, guide,
			instanceReq.ResolvedKnID(), resp.PermissionImpacts)
		resp.PermissionImpacts = nil

		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleQueryObjectInstance handles query_object_instance tool calls.
//
// A refusal or a masked / row-filtered result carries permission_guidance so
// the agent can say what was withheld and where to request access. A refusal
// with a request link also reaches the caller as an in-app notification.
func handleQueryObjectInstance(ontologyQuery interfaces.DrivenOntologyQuery,
	guide *permissionguide.Guide) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		queryReq := &interfaces.QueryObjectInstancesReq{}
		if err := bindPreciseArguments(req, queryReq); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		queryReq.KnID = getStringArg(req, "kn_id", queryReq.KnID)
		if queryReq.KnID == "" {
			queryReq.KnID = getKnIDFromHeader(req)
		}
		queryReq.OtID = getStringArg(req, "ot_id", queryReq.OtID)
		queryReq.IncludeTypeInfo = false
		queryReq.IncludeLogicParams = req.GetBool("include_logic_params", queryReq.IncludeLogicParams)
		if queryReq.Limit == 0 {
			queryReq.Limit = 10
		}
		if queryReq.KnID == "" || queryReq.OtID == "" {
			return inputValidationToolError(ctx, "kn_id and ot_id are required"), nil
		}
		if err := validator.New().Struct(queryReq); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		resp, err := ontologyQuery.QueryObjectInstances(ctx, queryReq)
		if err != nil {
			guidance := guide.ForObjectTypeError(ctx, err, queryReq.KnID, queryReq.OtID)
			guide.NotifyRefusal(ctx, guidance)
			return toolErrorWithPermissionGuidance(err, guidance), nil
		}
		bkntrace.EmitQueryObjectInstanceEvents(ctx, nil, queryReq, resp)
		resp.ObjectConcept = nil
		resp.PermissionGuidance = guide.ForObjectQuery(ctx, queryReq.KnID, queryReq.OtID, queryReq.Properties,
			resp.EffectivePermissions, resp.RowFilterApplied)
		resp.RowFilterApplied = false // Restated by the guidance.
		// Pure structured filtering has no relevance score; strip the constant _score to avoid misleading callers.
		// Keep real relevance scores from knn/match (#236).
		if !queryReq.HasScoringOperator() {
			resp.StripInstanceScores()
		}
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleQueryInstanceSubgraph handles query_instance_subgraph tool calls.
func handleQueryInstanceSubgraph(service logicsKqs.KnQuerySubgraphService) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		subgraphReq := &interfaces.QueryInstanceSubgraphReq{}
		if err := bindPreciseArguments(req, subgraphReq); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		subgraphReq.KnID = getStringArg(req, "kn_id", subgraphReq.KnID)
		if subgraphReq.KnID == "" {
			subgraphReq.KnID = getKnIDFromHeader(req)
		}
		subgraphReq.IncludeLogicParams = req.GetBool("include_logic_params", subgraphReq.IncludeLogicParams)
		if subgraphReq.RelationTypePaths == nil {
			return inputValidationToolError(ctx, "relation_type_paths is required"), nil
		}
		if subgraphReq.KnID == "" {
			return inputValidationToolError(ctx, "kn_id is required"), nil
		}

		resp, err := service.QueryInstanceSubgraph(ctx, subgraphReq)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleExploreSubgraph handles explore_subgraph tool calls.
func handleExploreSubgraph(service logicsKqs.KnQuerySubgraphService) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		exploreReq := &interfaces.ExploreSubgraphReq{}
		if err := bindPreciseArguments(req, exploreReq); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		exploreReq.KnID = getStringArg(req, "kn_id", exploreReq.KnID)
		if exploreReq.KnID == "" {
			exploreReq.KnID = getKnIDFromHeader(req)
		}
		exploreReq.IncludeLogicParams = req.GetBool("include_logic_params", exploreReq.IncludeLogicParams)
		if exploreReq.Limit == 0 {
			exploreReq.Limit = 10
		}
		// The three required fields are reported separately, and the combined sentence "required" will allow the model to guess which one is missing.
		for _, missing := range []struct {
			empty bool
			name  string
		}{
			{exploreReq.KnID == "", "kn_id"},
			{exploreReq.SourceObjectTypeID == "", "source_object_type_id"},
			{exploreReq.Direction == "", "direction"},
		} {
			if missing.empty {
				return inputValidationToolError(ctx, missing.name+" is required"), nil
			}
		}
		// The value range of path_length is controlled downstream (>3 back to 400), but 0 has to be blocked here: it is int.
		// With a zero value, it is unclear whether "no transmission" or "0 was passed", and the downstream does not report an error for 0, but only returns an empty subgraph.
		// Let the caller think "nothing is connected".
		if exploreReq.PathLength <= 0 {
			return inputValidationToolError(ctx, "path_length is required and must be at least 1"), nil
		}

		resp, err := service.ExploreSubgraph(ctx, exploreReq)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleGetLogicPropertiesValues handles get_logic_properties_values tool calls.
func handleGetLogicPropertiesValues(service interfaces.IKnLogicPropertyResolverService,
	guide *permissionguide.Guide) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		authCtx, ok := common.GetAccountAuthContextFromCtx(ctx)
		if !ok {
			return mcp.NewToolResultError("authentication required"), nil
		}

		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		resolveReq := &interfaces.ResolveLogicPropertiesRequest{}
		if err := bindPreciseArguments(req, resolveReq); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if resolveReq.KnID == "" {
			resolveReq.KnID = getKnIDFromHeader(req)
		}
		resolveReq.AccountID = authCtx.AccountID
		resolveReq.AccountType = string(authCtx.AccountType)

		resolveReq.Options = &interfaces.ResolveOptions{
			ReturnDebug:     false,
			MaxRepairRounds: defaultResolveMaxRepairRounds,
			MaxConcurrency:  defaultResolveMaxConcurrency,
		}
		if err := validator.New().Struct(resolveReq); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		resp, err := service.ResolveLogicProperties(ctx, resolveReq)
		if err != nil {
			guidance := guide.ForObjectTypeDenial(ctx, err, resolveReq.KnID, resolveReq.OtID)
			guide.NotifyRefusal(ctx, guidance)
			return toolErrorWithPermissionGuidance(err, guidance), nil
		}
		resp.PermissionGuidance = guide.ForObjectQuery(ctx, resolveReq.KnID, resolveReq.OtID,
			resolveReq.Properties, resp.EffectivePermissions, false)
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleListKnowledgeNetworks handles list_knowledge_networks tool calls.
// Used to let external agents discover available kn_id (prefix of other query tools).
func handleListKnowledgeNetworks(bkn interfaces.BknBackendAccess) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		listReq := &interfaces.ListKnReq{}
		if err := bindArguments(req, listReq); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if listReq.Limit == 0 {
			listReq.Limit = 20
		}

		resp, err := bkn.ListKnowledgeNetworks(ctx, listReq)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// handleRunCypher handles run_cypher tool calls.
// Read-only Cypher over the knowledge network's model: bkn-backend compiles the
// query against the object and relation types and runs the SQL it produces.
// A refusal names the construct it refused, so it is returned to the caller
// verbatim rather than folded into a generic failure.
func handleRunCypher(svc kncypher.KnCypherService,
	guide *permissionguide.Guide) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}

		// Precise binding: parameters carry the caller's own values, and a
		// large integer that arrives as a float no longer matches the row it
		// was meant to select.
		cypherReq := &kncypher.RunCypherReq{}
		if err := bindPreciseArguments(req, cypherReq); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		// The tool's schema has no timeout; one an agent sends anyway is
		// dropped so that the statement runs under the configured timeout.
		cypherReq.TimeoutSec = 0

		resp, err := svc.RunCypher(ctx, cypherReq)
		if err != nil {
			guidance := permissionGuidancesForObjectImpacts(ctx, guide,
				cypherReq.KnID, cypherPermissionImpactsFromError(err))
			guide.NotifyRefusal(ctx, guidance...)
			return toolErrorWithPermissionGuidances(err, guidance), nil
		}
		resp.PermissionGuidance = permissionGuidancesForObjectImpacts(ctx, guide, cypherReq.KnID, resp.PermissionImpacts)
		resp.PermissionImpacts = nil

		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

func permissionGuidancesForObjectImpacts(ctx context.Context, guide *permissionguide.Guide, knID string,
	impacts []interfaces.ObjectPermissionImpact) []*interfaces.PermissionGuidance {
	merged := make(map[string]interfaces.ObjectPermissionImpact, len(impacts))
	order := make([]string, 0, len(impacts))
	for _, impact := range impacts {
		if impact.ObjectTypeID == "" {
			continue
		}
		current, exists := merged[impact.ObjectTypeID]
		if !exists {
			current.ObjectTypeID = impact.ObjectTypeID
			order = append(order, impact.ObjectTypeID)
		}
		current.Properties = append(current.Properties, impact.Properties...)
		current.RowFilterApplied = current.RowFilterApplied || impact.RowFilterApplied
		merged[impact.ObjectTypeID] = current
	}
	guidance := make([]*interfaces.PermissionGuidance, 0, len(merged))
	for _, objectTypeID := range order {
		impact := merged[objectTypeID]
		entry := guide.ForObjectTypeImpact(ctx, knID, objectTypeID,
			impact.Properties, impact.RowFilterApplied)
		if entry != nil {
			guidance = append(guidance, entry)
		}
	}
	return guidance
}

// handleGetKnDetail handles get_kn_detail tool calls.
// Pack the knowledge network details (concept group/object type/relation type/action class) of bkn-backend and press.
// detail_level does progressive cropping: summary (default) returns the skeleton + attribute name, full returns the full amount,
// compact returns every concept in the fewest characters a query can be written from.
// concept_groups and object_types narrow any level to the part of the network they name.
func handleGetKnDetail(bkn interfaces.BknBackendAccess, schemaAccess interfaces.ObjectSchemaAccess) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		knID := getStringArg(req, "kn_id", "")
		if knID == "" {
			knID = getKnIDFromHeader(req)
		}
		if knID == "" {
			return inputValidationToolError(ctx, "kn_id is required"), nil
		}

		branch := getStringArg(req, "branch", "main")
		detailLevel := getStringArg(req, "detail_level", interfaces.DetailLevelSummary)
		resp, err := knschema.NetworkDetailForBranch(ctx, bkn, knID, branch)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		scope := &knDetailScopeArgs{}
		if err := bindArguments(req, scope); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		if !resp.NarrowTo(interfaces.KnDetailScope(*scope)) {
			return inputValidationToolError(ctx, renderDetailNotice(ctx, "agentRetrieval.Detail.KnDetailScopeNotFound",
				map[string]any{"Arg1": strings.Join(append(scope.ConceptGroups, scope.ObjectTypes...), ", ")})), nil
		}
		notice := func(reduction interfaces.KnDetailReduction) string {
			return renderKnDetailNotice(ctx, resp, reduction, detailLevel, branch)
		}
		// A network too large to answer with its concept model narrows to its navigation
		// shell, and does so here -- before the two steps below, which each cost a
		// downstream call per object type of a list this answer will not carry (#1877).
		// brief asks for that shell outright.
		if detailLevel == interfaces.DetailLevelBrief || resp.NeedsNavigationShell() {
			resp.ReduceToNavigationShell()
			resp.Notice = notice(interfaces.KnDetailReductionShell)
		} else {
			// The listing carries summaries without properties; read the definitions first.
			resp.ObjectTypes, err = knschema.WithObjectTypeDefinitions(ctx, bkn, knID, branch, resp.ObjectTypes)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp.ObjectTypes, err = objectpermission.FilterListedObjectTypesBranch(ctx, schemaAccess, knID, branch, resp.ObjectTypes)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			resp.DanglingObjectTypeIDs = objectpermission.DanglingObjectTypeIDs(resp.ObjectTypes)
		}
		resp.Slim(detailLevel)
		// Narrowed to what the caller can read in one result, measured as they will read
		// it, and before the snapshot so the evidence is the answer they were given.
		if _, err := resp.FitWithin(interfaces.MaxKnDetailChars, notice, func(d *interfaces.KnowledgeNetworkDetail) (int, error) {
			if detailLevel != interfaces.DetailLevelFull {
				d = objectpermission.WithUnrestrictedPermissionsOmitted(d)
			}
			return managedToolResultRunes(ctx, d, format, "network", knID, nil)
		}); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		snapshot := map[string]any{"branch": branch, "detail_level": detailLevel}
		if resp.Scoped {
			snapshot["concept_groups"], snapshot["object_types"] = scope.ConceptGroups, scope.ObjectTypes
		}
		bkntrace.EmitSchemaSnapshotEvents(bkntrace.WithSnapshotParams(ctx, snapshot), nil, "network", knID, nil, resp, !resp.Scoped)
		// After the snapshot, which records permissions as they are: the evidence
		// keeps every entry, only the answer drops the ones that say nothing.
		if detailLevel != interfaces.DetailLevelFull {
			objectpermission.OmitUnrestrictedPermissions(resp.ObjectTypes)
		}
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// knDetailScopeArgs are the arguments that narrow get_kn_detail to a part of the network.
type knDetailScopeArgs struct {
	ConceptGroups []string `json:"concept_groups"`
	ObjectTypes   []string `json:"object_types"`
}

// renderKnDetailNotice is the localized notice for a get_kn_detail answer that carries
// less than the level asked for.
func renderKnDetailNotice(ctx context.Context, detail *interfaces.KnowledgeNetworkDetail, reduction interfaces.KnDetailReduction, detailLevel, branch string) string {
	key, args := detail.KnDetailNotice(reduction, detailLevel, branch)
	text, err := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail."+key, args)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return text
}

// knDrillArgs are the arguments for the get_object_types / get_relation_types
// drill-down tools: a knowledge-network id plus the type ids to expand.
type knDrillArgs struct {
	KnID string   `json:"kn_id"`
	IDs  []string `json:"ids"`
}

// knObjectTypesArgs is knDrillArgs plus the window a caller walks with when it
// has no ids. The two paging fields are meaningless with ids and are ignored
// there rather than refused: naming ids is already the precise request.
type knObjectTypesArgs struct {
	knDrillArgs
	Branch string `json:"branch"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
	// Fields narrows each named object type to these properties; ignored without ids.
	Fields []string `json:"fields"`
}

func (a *knDrillArgs) resolveKnID(req mcp.CallToolRequest) string {
	if a.KnID != "" {
		return a.KnID
	}
	return getKnIDFromHeader(req)
}

// handleGetObjectTypes handles get_object_types tool calls: return the full
// definition (data/logic properties incl. mappings) of the requested object type
// ids. Pairs with get_kn_detail summary, which
// omits that heavy detail.
func handleGetObjectTypes(bkn interfaces.BknBackendAccess, schemaAccess interfaces.ObjectSchemaAccess) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		args := &knObjectTypesArgs{}
		if err := bindArguments(req, args); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		knID := args.resolveKnID(req)
		if knID == "" {
			return inputValidationToolError(ctx, "kn_id is required"), nil
		}

		// No ids means the caller has none to give. That happens on a network past
		// get_kn_detail's caps, where the concept arrays are withheld and nothing
		// else on this surface enumerates them (#1889), so this reads a page instead
		// of refusing. Named ids stay the primary path and ignore the paging inputs.
		var (
			matched    []*interfaces.ObjectType
			totalCount *int64
			nextOffset *int
			offset     int
			notice     string
		)
		if len(args.IDs) == 0 {
			var (
				limit   int
				clamped bool
			)
			offset, limit, clamped = interfaces.ResolveObjectTypePage(args.Offset, args.Limit)
			page, err := knschema.ObjectTypesForBranch(ctx, bkn, knID, args.Branch, offset, limit)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			matched, totalCount = page.Entries, &page.TotalCount
			nextOffset = interfaces.NextObjectTypeOffset(offset, page.Scanned, page.TotalCount)
			interfaces.ShortenObjectTypeComments(matched)
			if clamped {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ObjectTypePageLimitClamped", map[string]any{"Arg1": args.Limit, "Arg2": interfaces.MaxObjectTypePageSize, "Arg3": limit})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				notice = localizedText
			}
		} else {
			// Prioritize the endpoint that retrieves details by id: the export view only lists object types, does not enrich the data source, and does not enrich the data source.
			// condition_operations is always empty, and the caller uses this to determine whether the field can match / knn.
			//
			// Omitted IDs are not reported as missing because an omission may be an
			// authorization filter.
			matched, err = knschema.ObjectTypeDetailForBranch(ctx, bkn, knID, args.Branch, args.IDs, true)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		// The index carries no properties, so there is no property plan to apply to
		// it and no operator to trim; and it is an index, so it does not carry the
		// anything a caller drills for. Running either over it would be a downstream
		// call per object type for a field the answer does not have -- which is what
		// made a page of this cost a second an object type.
		if len(args.IDs) > 0 {
			matched, err = objectpermission.FilterObjectTypesBranch(ctx, schemaAccess, knID, args.Branch, matched)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			// The same rule as search_schema: only emit underivable operators. Comparison operators (==/in/like/range…)
			// Determined by the attribute type, repeating each attribute for more than ten times is pure noise - the object type is small and it still occupies the context.
			objectpermission.TrimObjectTypesToIndexBackedOps(matched)

		}
		var missingFields []interfaces.MissingField
		if fields := interfaces.NormalizeFieldNames(args.Fields); len(args.IDs) > 0 && len(fields) > 0 {
			missingFields = interfaces.SelectObjectTypeFields(matched, fields)
		}
		// A listed page is complete for what it asked: nothing was requested by name,
		// so nothing can be missing from it.
		// Property declarations are search_schema's to surface (#2260).
		interfaces.OmitPropertyDeclarations(matched)
		complete := len(args.IDs) == 0 || len(matched) == len(args.IDs)
		resp := &interfaces.ObjectTypesResp{KnID: knID, ObjectTypes: matched, MissingFields: missingFields,
			TotalCount: totalCount, NextOffset: nextOffset, Notice: notice}
		answer := func(r *interfaces.ObjectTypesResp) any {
			if len(args.IDs) == 0 && format == rest.FormatTOON {
				return r.Names()
			}
			return r
		}
		if len(args.IDs) == 0 {
			// Measured on what the caller reads -- the text and the structuredContent
			// beside it -- and before the snapshot, so the evidence is the page they got.
			if _, err := interfaces.FitObjectTypePage(resp, offset, interfaces.MaxObjectTypePageChars,
				func(kept int) string {
					return renderDetailNotice(ctx, "agentRetrieval.Detail.ObjectTypePageCharsCut",
						map[string]any{"Arg1": interfaces.MaxObjectTypePageChars, "Arg2": kept})
				},
				func(r *interfaces.ObjectTypesResp) (int, error) {
					return managedToolResultRunes(ctx, answer(r), format, "object", knID, schemaObjectTypeIDs(r.ObjectTypes))
				},
			); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		bkntrace.EmitSchemaSnapshotEvents(bkntrace.WithSnapshotParams(ctx, map[string]any{"branch": args.Branch}), nil, "object", knID, schemaObjectTypeIDs(resp.ObjectTypes), resp.ObjectTypes, complete)
		result, err := BuildMCPToolResult(answer(resp), format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// knRelationTypesArgs is knDrillArgs plus what a caller without ids lists by: the
// object types the relation types should touch, and the window. Like
// knObjectTypesArgs, the listing inputs are ignored once ids are named.
type knRelationTypesArgs struct {
	knDrillArgs
	Branch        string   `json:"branch"`
	ObjectTypeIDs []string `json:"object_type_ids"`
	Offset        int      `json:"offset"`
	Limit         int      `json:"limit"`
}

// handleGetRelationTypes handles get_relation_types tool calls: return the full
// definition (incl. mapping_rules) of the requested relation type ids, or, without
// ids, one page of the relation type index.
func handleGetRelationTypes(bkn interfaces.BknBackendAccess) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		format, err := GetResponseFormatFromRequest(req)
		if err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		args := &knRelationTypesArgs{}
		if err := bindArguments(req, args); err != nil {
			return inputValidationToolError(ctx, err.Error()), nil
		}
		knID := args.resolveKnID(req)
		if knID == "" {
			return inputValidationToolError(ctx, "kn_id is required"), nil
		}

		// No ids means the caller has none to give: get_kn_detail answered with its
		// navigation shell, where relation_types is null, and on a branch other than
		// main search_schema cannot recall them either. So this lists instead of
		// refusing, as get_object_types does (#1889).
		var (
			matched    []*interfaces.RelationType
			totalCount *int64
			nextOffset *int
			notice     string
			offset     int
		)
		listing := len(args.IDs) == 0
		if listing {
			var limit int
			var clamped bool
			offset, limit, clamped = interfaces.ResolveObjectTypePage(args.Offset, args.Limit)
			page, err := knschema.RelationTypesForBranch(ctx, bkn, knID, args.Branch, args.ObjectTypeIDs, offset, limit)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			matched, totalCount = page.Entries, &page.TotalCount
			nextOffset = interfaces.NextObjectTypeOffset(offset, page.Scanned, page.TotalCount)
			interfaces.ReduceToRelationTypeIndex(matched)
			if clamped {
				notice = renderDetailNotice(ctx, "agentRetrieval.Detail.RelationTypePageLimitClamped",
					map[string]any{"Arg1": args.Limit, "Arg2": interfaces.MaxObjectTypePageSize, "Arg3": limit})
			}
		} else {
			matched, err = knschema.RelationTypeDetailForBranch(ctx, bkn, knID, args.Branch, args.IDs, true)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		// Relation declarations are search_schema's to surface, but for lifecycle and the fallback marking (#2285).
		interfaces.OmitRelationDeclarations(matched)
		resp := &interfaces.RelationTypesResp{KnID: knID, RelationTypes: matched,
			TotalCount: totalCount, NextOffset: nextOffset, Notice: notice}
		if listing {
			// Measured on what the caller reads -- the text and the structuredContent
			// beside it -- and before the snapshot, so the evidence is the page they got.
			if _, err := interfaces.FitRelationTypePage(resp, offset, interfaces.MaxRelationTypePageChars,
				func(kept int) string {
					return renderDetailNotice(ctx, "agentRetrieval.Detail.RelationTypePageCharsCut",
						map[string]any{"Arg1": interfaces.MaxRelationTypePageChars, "Arg2": kept})
				},
				func(r *interfaces.RelationTypesResp) (int, error) {
					return managedToolResultRunes(ctx, r, format, "relation", knID, schemaRelationTypeIDs(r.RelationTypes))
				},
			); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		// A listed page is complete for what it asked: nothing was requested by name.
		complete := listing || len(resp.RelationTypes) == len(args.IDs)
		bkntrace.EmitSchemaSnapshotEvents(ctx, nil, "relation", knID, schemaRelationTypeIDs(resp.RelationTypes), resp.RelationTypes, complete)
		result, err := BuildMCPToolResult(resp, format)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return result, nil
	}
}

// renderDetailNotice renders a localized notice, logging rather than failing when
// the message cannot be rendered.
func renderDetailNotice(ctx context.Context, key string, args map[string]any) string {
	text, err := i18n.Render(i18n.GetLanguageByCtx(ctx), key, args)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return text
}

func schemaObjectTypeIDs(items []*interfaces.ObjectType) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && strings.TrimSpace(item.ID) != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

func schemaRelationTypeIDs(items []*interfaces.RelationType) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && strings.TrimSpace(item.ID) != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

func getKnIDFromHeader(req mcp.CallToolRequest) string {
	if req.Header == nil {
		return ""
	}
	return req.Header.Get("X-Kn-ID")
}

func getStringArg(req mcp.CallToolRequest, key, fallback string) string {
	if val := req.GetString(key, ""); val != "" {
		return val
	}
	return fallback
}

func bindArguments(req mcp.CallToolRequest, target any) error {
	raw := req.GetRawArguments()
	if raw == nil {
		return nil
	}
	data, err := jsoncodec.Marshal(raw)
	if err != nil {
		return err
	}
	return jsonv2.Unmarshal(data, target)
}

// bindPreciseArguments is reserved for tool inputs that carry dynamic business
// values, such as instance identities, conditions, parameters, or cursors.
func bindPreciseArguments(req mcp.CallToolRequest, target any) error {
	raw := req.GetRawArguments()
	if raw == nil {
		return nil
	}
	data, err := jsoncodec.Marshal(raw)
	if err != nil {
		return err
	}
	return jsoncodec.Unmarshal(data, target)
}

// inputValidationToolError preserves the public MCP result while retaining a
// producer-owned classification for the managed attempt's terminal fact.
func inputValidationToolError(ctx context.Context, message string) *mcp.CallToolResult {
	bkntrace.RecordToolFailure(ctx, "invalid_arguments", "input_validation")
	return mcp.NewToolResultError(message)
}
