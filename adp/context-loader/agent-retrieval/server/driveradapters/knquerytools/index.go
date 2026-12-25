// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package knquerytools provides HTTP handlers for the query tools that are also
// exposed as MCP tools: run_cypher, list_knowledge_networks, get_kn_detail,
// get_object_types, get_relation_types, query_metric.
// These internal REST endpoints back the operator-integration toolbox entries.
package knquerytools

import (
	stderrors "errors"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/drivenadapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/kncypher"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/knschema"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/objectpermission"
)

// KnQueryToolsHandler is the REST entry for run_cypher, list_knowledge_networks,
// get_kn_detail, get_object_types, and get_relation_types.
type KnQueryToolsHandler interface {
	RunCypher(c *gin.Context)
	ListKnowledgeNetworks(c *gin.Context)
	GetKnDetail(c *gin.Context)
	GetObjectTypes(c *gin.Context)
	GetRelationTypes(c *gin.Context)
}

type knQueryToolsHandler struct {
	logger       interfaces.Logger
	cypher       kncypher.KnCypherService
	bknBackend   interfaces.BknBackendAccess
	schemaAccess interfaces.ObjectSchemaAccess
}

var (
	once    sync.Once
	handler KnQueryToolsHandler
)

// NewKnQueryToolsHandler create KnQueryToolsHandler singleton.
func NewKnQueryToolsHandler() KnQueryToolsHandler {
	once.Do(func() {
		conf := config.NewConfigLoader()
		handler = &knQueryToolsHandler{
			logger:       conf.GetLogger(),
			cypher:       kncypher.NewKnCypherService(),
			bknBackend:   drivenadapters.NewBknBackendAccess(),
			schemaAccess: drivenadapters.NewObjectSchemaAccess(),
		}
	})
	return handler
}

// RunCypher compiles one read-only Cypher query against the knowledge network's
// model in bkn-backend and returns the rows it produced.
func (h *knQueryToolsHandler) RunCypher(c *gin.Context) {
	ctx := c.Request.Context()
	req := &kncypher.RunCypherReq{}
	if err := c.ShouldBindJSON(req); err != nil {
		rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusBadRequest, err.Error()))
		return
	}

	resp, err := h.cypher.RunCypher(ctx, req)
	if err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#RunCypher] run cypher failed: %v", err)
		// A refusal from the compiler already carries its own status and names
		// the construct it refused; that message is what tells the caller how
		// to rewrite the query, so it is passed through untouched. Only the
		// errors raised in this service need a status of their own.
		httpErr := &httperrors.HTTPError{}
		if !stderrors.As(err, &httpErr) {
			err = errors.DefaultHTTPError(ctx, http.StatusBadRequest, err.Error())
		}
		rest.ReplyError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, resp)
}

// ListKnowledgeNetworks Lists knowledge networks (discovered by kn_id).
func (h *knQueryToolsHandler) ListKnowledgeNetworks(c *gin.Context) {
	ctx := c.Request.Context()
	req := &interfaces.ListKnReq{}
	// The body is optional; ignore binding errors for an empty body.
	_ = c.ShouldBindJSON(req)
	if req.Limit == 0 {
		req.Limit = 20
	}

	resp, err := h.bknBackend.ListKnowledgeNetworks(ctx, req)
	if err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#ListKnowledgeNetworks] failed: %v", err)
		rest.ReplyError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, resp)
}

// getKnDetailReq get_kn_detail input parameter.
type getKnDetailReq struct {
	KnID        string `json:"kn_id" form:"kn_id"`
	Branch      string `json:"branch" form:"branch"`
	DetailLevel string `json:"detail_level" form:"detail_level"` // brief | compact | summary (default) | full.
	// ConceptGroups and ObjectTypes narrow the answer to the part of the network they name.
	ConceptGroups []string `json:"concept_groups" form:"concept_groups"`
	ObjectTypes   []string `json:"object_types" form:"object_types"`
}

// GetKnDetail Gets knowledge network details (concept group/object type/relation type/action class).
// detail_level=summary (default) returns the skeleton + attribute name, full returns the full amount,
// compact returns every concept in the fewest characters a query can be written from.
func (h *knQueryToolsHandler) GetKnDetail(c *gin.Context) {
	ctx := c.Request.Context()
	req := &getKnDetailReq{}
	_ = c.ShouldBindQuery(req)
	_ = c.ShouldBindJSON(req)
	if req.KnID == "" {
		req.KnID = c.GetHeader("X-Kn-ID")
	}
	if req.KnID == "" {
		rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusBadRequest, "kn_id is required"))
		return
	}

	detailLevel := req.DetailLevel
	if detailLevel == "" {
		detailLevel = interfaces.DetailLevelSummary
	}
	resp, err := knschema.NetworkDetailForBranch(ctx, h.bknBackend, req.KnID, req.Branch)
	if err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetKnDetail] failed: %v", err)
		rest.ReplyError(c, err)
		return
	}
	message := func(key string, args map[string]any) string {
		text, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail."+key, args)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return text
	}
	if !resp.NarrowTo(interfaces.KnDetailScope{ConceptGroups: req.ConceptGroups, ObjectTypes: req.ObjectTypes}) {
		rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusBadRequest, message("KnDetailScopeNotFound",
			map[string]any{"Arg1": strings.Join(append(req.ConceptGroups, req.ObjectTypes...), ", ")})))
		return
	}
	notice := func(reduction interfaces.KnDetailReduction) string {
		key, args := resp.KnDetailNotice(reduction, detailLevel, req.Branch)
		return message(key, args)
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
		resp.ObjectTypes, err = knschema.WithObjectTypeDefinitions(ctx, h.bknBackend, req.KnID, req.Branch, resp.ObjectTypes)
		if err != nil {
			h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetKnDetail] object type definitions unreadable: %v", err)
			rest.ReplyError(c, err)
			return
		}
		resp.ObjectTypes, err = objectpermission.FilterListedObjectTypesBranch(ctx, h.schemaAccess, req.KnID, req.Branch, resp.ObjectTypes)
		if err != nil {
			h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetKnDetail] object property authorization failed: %v", err)
			rest.ReplyError(c, err)
			return
		}
		resp.DanglingObjectTypeIDs = objectpermission.DanglingObjectTypeIDs(resp.ObjectTypes)
	}
	resp.Slim(detailLevel)
	// The same bound as the MCP tool, measured in the format this route replies in.
	format := rest.FormatJSON
	if v, ok := common.GetResponseFormatFromCtx(ctx); ok {
		if f, ok := v.(rest.ResponseFormat); ok {
			format = f
		}
	}
	if _, err := resp.FitWithin(interfaces.MaxKnDetailChars, notice, func(d *interfaces.KnowledgeNetworkDetail) (int, error) {
		if detailLevel != interfaces.DetailLevelFull {
			d = objectpermission.WithUnrestrictedPermissionsOmitted(d)
		}
		_, body, err := rest.MarshalResponse(format, d)
		return utf8.RuneCount(body), err
	}); err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetKnDetail] measuring the answer failed: %v", err)
		rest.ReplyError(c, err)
		return
	}
	// The same trim the MCP tool applies, for the same reason: an all-full map is the
	// caller's own permissions read back to them one property at a time. Answering the
	// REST caller differently made two faces of one service disagree about one network
	// by megabytes (#1891).
	if detailLevel != interfaces.DetailLevelFull {
		objectpermission.OmitUnrestrictedPermissions(resp.ObjectTypes)
	}
	restroute.SetReplyParams(c, map[string]any{"kn_id": req.KnID, "branch": req.Branch, "detail_level": detailLevel,
		"concept_groups": req.ConceptGroups, "object_types": req.ObjectTypes})
	rest.ReplyOK(c, http.StatusOK, resp)
}

// knDrillReq get_object_types / get_relation_types share input parameters.
type knDrillReq struct {
	KnID string   `json:"kn_id" form:"kn_id"`
	IDs  []string `json:"ids"`
	// Offset and Limit are the window get_object_types and get_relation_types walk
	// with when no ids are given; they are ignored when ids are.
	Offset int `json:"offset" form:"offset"`
	Limit  int `json:"limit" form:"limit"`
}

type getObjectTypesReq struct {
	knDrillReq
	Branch string `json:"branch" form:"branch"`
	// Fields narrows each named object type to these properties; ignored without ids.
	Fields []string `json:"fields" form:"fields"`
}

type getRelationTypesReq struct {
	knDrillReq
	Branch string `json:"branch" form:"branch"`
	// ObjectTypeIDs narrows a listing to the relation types that start or end at one
	// of these object types.
	ObjectTypeIDs []string `json:"object_type_ids" form:"object_type_ids"`
}

func (r *knDrillReq) resolveKnID(c *gin.Context) string {
	if r.KnID != "" {
		return r.KnID
	}
	return c.GetHeader("X-Kn-ID")
}

// GetObjectTypes retrieves the complete definitions of object types in batches by ID (cooperated with get_kn_detail summary drill-down).
func (h *knQueryToolsHandler) GetObjectTypes(c *gin.Context) {
	ctx := c.Request.Context()
	req := &getObjectTypesReq{}
	_ = c.ShouldBindQuery(req)
	_ = c.ShouldBindJSON(req)
	knID := req.resolveKnID(c)
	if knID == "" {
		rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusBadRequest, "kn_id is required"))
		return
	}
	// No ids means the caller has none to give -- which is the state get_kn_detail
	// leaves them in on a network past its caps, where the concept arrays are
	// withheld and nothing else here enumerates them (#1889). Read a page instead
	// of refusing. Named ids stay the primary path and ignore the paging inputs.
	var (
		matched    []*interfaces.ObjectType
		err        error
		totalCount *int64
		nextOffset *int
		offset     int
		notice     string
	)
	if len(req.IDs) == 0 {
		var (
			limit   int
			clamped bool
		)
		offset, limit, clamped = interfaces.ResolveObjectTypePage(req.Offset, req.Limit)
		page, listErr := knschema.ObjectTypesForBranch(ctx, h.bknBackend, knID, req.Branch, offset, limit)
		if listErr != nil {
			h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetObjectTypes] list failed: %v", listErr)
			rest.ReplyError(c, listErr)
			return
		}
		matched, totalCount = page.Entries, &page.TotalCount
		nextOffset = interfaces.NextObjectTypeOffset(offset, page.Scanned, page.TotalCount)
		interfaces.ShortenObjectTypeComments(matched)
		if clamped {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ObjectTypePageLimitClamped", map[string]any{"Arg1": req.Limit, "Arg2": interfaces.MaxObjectTypePageSize, "Arg3": limit})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			notice = localizedText
		}
	} else if matched, err = knschema.ObjectTypeDetailForBranch(ctx, h.bknBackend, knID, req.Branch, req.IDs, true); err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetObjectTypes] failed: %v", err)
		rest.ReplyError(c, err)
		return
	}
	// The index carries no properties, so there is no property plan to apply to it
	// and no operator to trim; and it is an index, so it does not carry the metrics
	// a caller drills for. Running either over it would be a downstream call per
	// object type for a field the answer does not have.
	if len(req.IDs) > 0 {
		matched, err = objectpermission.FilterObjectTypesBranch(ctx, h.schemaAccess, knID, req.Branch, matched)
		if err != nil {
			h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetObjectTypes] object property authorization failed: %v", err)
			rest.ReplyError(c, err)
			return
		}
		objectpermission.TrimObjectTypesToIndexBackedOps(matched)
	}
	var missingFields []interfaces.MissingField
	if fields := interfaces.NormalizeFieldNames(req.Fields); len(req.IDs) > 0 && len(fields) > 0 {
		missingFields = interfaces.SelectObjectTypeFields(matched, fields)
	}

	// Property declarations are search_schema's to surface (#2260).
	interfaces.OmitPropertyDeclarations(matched)
	resp := &interfaces.ObjectTypesResp{KnID: knID, ObjectTypes: matched, MissingFields: missingFields,
		TotalCount: totalCount, NextOffset: nextOffset, Notice: notice}
	if len(req.IDs) == 0 {
		// Measured in the format this reply is written in.
		format := rest.FormatJSON
		if v, ok := common.GetResponseFormatFromCtx(ctx); ok {
			if f, ok := v.(rest.ResponseFormat); ok {
				format = f
			}
		}
		lang := i18n.GetLanguageByCtx(ctx)
		if _, fitErr := interfaces.FitObjectTypePage(resp, offset, interfaces.MaxObjectTypePageChars,
			func(kept int) string {
				return renderNotice(lang, "agentRetrieval.Detail.ObjectTypePageCharsCut",
					map[string]any{"Arg1": interfaces.MaxObjectTypePageChars, "Arg2": kept})
			},
			func(r *interfaces.ObjectTypesResp) (int, error) {
				_, body, marshalErr := rest.MarshalResponse(format, r)
				return utf8.RuneCount(body), marshalErr
			},
		); fitErr != nil {
			rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusInternalServerError, fitErr.Error()))
			return
		}
	}
	bkntrace.EmitSchemaDefinitionEvents(ctx, h.logger, "object", knID, req.IDs, len(resp.ObjectTypes))
	restroute.SetReplyParams(c, map[string]any{"kn_id": knID, "branch": req.Branch, "ids": req.IDs})
	rest.ReplyOK(c, http.StatusOK, resp)
}

// GetRelationTypes retrieves complete definitions of relation types (including mapping_rules) in batches by id.
func (h *knQueryToolsHandler) GetRelationTypes(c *gin.Context) {
	ctx := c.Request.Context()
	req := &getRelationTypesReq{}
	_ = c.ShouldBindQuery(req)
	_ = c.ShouldBindJSON(req)
	knID := req.resolveKnID(c)
	if knID == "" {
		rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusBadRequest, "kn_id is required"))
		return
	}

	// Without ids, one page of the relation type index, as get_object_types lists its own.
	var (
		matched    []*interfaces.RelationType
		err        error
		totalCount *int64
		nextOffset *int
		notice     string
		offset     int
	)
	lang := i18n.GetLanguageByCtx(ctx)
	listing := len(req.IDs) == 0
	if listing {
		var limit int
		var clamped bool
		offset, limit, clamped = interfaces.ResolveObjectTypePage(req.Offset, req.Limit)
		page, listErr := knschema.RelationTypesForBranch(ctx, h.bknBackend, knID, req.Branch, req.ObjectTypeIDs, offset, limit)
		if listErr != nil {
			h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetRelationTypes] list failed: %v", listErr)
			rest.ReplyError(c, listErr)
			return
		}
		matched, totalCount = page.Entries, &page.TotalCount
		nextOffset = interfaces.NextObjectTypeOffset(offset, page.Scanned, page.TotalCount)
		interfaces.ReduceToRelationTypeIndex(matched)
		if clamped {
			notice = renderNotice(lang, "agentRetrieval.Detail.RelationTypePageLimitClamped",
				map[string]any{"Arg1": req.Limit, "Arg2": interfaces.MaxObjectTypePageSize, "Arg3": limit})
		}
	} else if matched, err = knschema.RelationTypeDetailForBranch(ctx, h.bknBackend, knID, req.Branch, req.IDs, true); err != nil {
		h.logger.WithContext(ctx).Warnf("[KnQueryToolsHandler#GetRelationTypes] failed: %v", err)
		rest.ReplyError(c, err)
		return
	}
	// Relation declarations are search_schema's to surface, but for lifecycle and the fallback marking (#2285).
	interfaces.OmitRelationDeclarations(matched)
	resp := &interfaces.RelationTypesResp{KnID: knID, RelationTypes: matched,
		TotalCount: totalCount, NextOffset: nextOffset, Notice: notice}
	if listing {
		// Measured in the format this reply is written in.
		format := rest.FormatJSON
		if v, ok := common.GetResponseFormatFromCtx(ctx); ok {
			if f, ok := v.(rest.ResponseFormat); ok {
				format = f
			}
		}
		if _, fitErr := interfaces.FitRelationTypePage(resp, offset, interfaces.MaxRelationTypePageChars,
			func(kept int) string {
				return renderNotice(lang, "agentRetrieval.Detail.RelationTypePageCharsCut",
					map[string]any{"Arg1": interfaces.MaxRelationTypePageChars, "Arg2": kept})
			},
			func(r *interfaces.RelationTypesResp) (int, error) {
				_, body, marshalErr := rest.MarshalResponse(format, r)
				return utf8.RuneCount(body), marshalErr
			},
		); fitErr != nil {
			rest.ReplyError(c, errors.DefaultHTTPError(ctx, http.StatusInternalServerError, fitErr.Error()))
			return
		}
	}
	bkntrace.EmitSchemaDefinitionEvents(ctx, h.logger, "relation", knID, req.IDs, len(resp.RelationTypes))
	rest.ReplyOK(c, http.StatusOK, resp)
}

// renderNotice renders a localized notice, logging rather than failing when the
// message cannot be rendered.
func renderNotice(lang i18n.Language, key string, args map[string]any) string {
	text, err := i18n.Render(lang, key, args)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return text
}
