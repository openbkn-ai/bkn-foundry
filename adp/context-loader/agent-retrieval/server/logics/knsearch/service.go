// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package knsearch (local search main service implementation)
// file: service.go
package knsearch

import (
	"context"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// Search Knowledge Network Search Local Main Entrance.
func (s *localSearchImpl) Search(ctx context.Context, req *interfaces.KnSearchLocalRequest) (*interfaces.KnSearchLocalResponse, error) {
	var err error
	ctx, _ = oteltrace.StartInternalSpan(ctx)
	defer oteltrace.EndSpan(ctx, err)

	s.logger.WithContext(ctx).Infof("[KnSearchLocal] Start Search, kn_id=%s, query=%s, only_schema=%v",
		req.KnID, req.Query, req.OnlySchema)

	// 1. Merge configuration.
	mergedConfig := MergeRetrievalConfig(req.RetrievalConfig)
	s.logger.WithContext(ctx).Debugf("[KnSearchLocal] Merged config: concept_top_k=%d, schema_brief=%v",
		mergedConfig.ConceptRetrieval.TopK,
		boolValue(mergedConfig.ConceptRetrieval.SchemaBrief))

	// A search that recalls instances looks the question's terms up before concept recall, so a
	// question naming a term by another spelling recalls the object type of its standard name;
	// instance recall reuses the same lookup. search_schema keeps its recall as asked: it is not
	// expanded, and its terms pool already tells the caller the other spellings.
	if !req.OnlySchema {
		ctx = withSpellingLookup(ctx, s.lookupSpellings(ctx, req, mergedConfig.SemanticInstanceRetrieval))
	}

	// 2. Concept Recall (Schema Recall)
	conceptResult, err := s.conceptRetrieval(ctx, req, mergedConfig.ConceptRetrieval)
	if err != nil {
		s.logger.WithContext(ctx).Errorf("[KnSearchLocal] Concept retrieval failed: %v", err)
		return nil, err
	}

	s.logger.WithContext(ctx).Infof("[KnSearchLocal] Concept retrieval completed: object_types=%d, relation_types=%d",
		len(conceptResult.ObjectTypes), len(conceptResult.RelationTypes))

	// Concept recall takes the knowledge network export view by default. Data source enrichment is not performed in that way.
	// condition_operations is always empty. The caller (especially the Agent) relies on it to determine whether the field can be.
	// match / knn, if you get the empty one, you can only rely on guessing - no matter how accurate your ability is, if you can't get it, it means nothing. Complete it here,
	// Schema responses share the same results with subsequent instance recalls.
	// Always complete all operators: instance recall relies on it to select searchable fields, and pruning is left until before the response is issued to avoid responding.
	// The streamlined switch incidentally changed the recall semantics.
	s.backfillConditionOperations(ctx, req.KnID, conceptResult.ObjectTypes, false)

	// 3. buildresponse.
	response := &interfaces.KnSearchLocalResponse{
		ObjectTypes:   conceptResult.ObjectTypes,
		RelationTypes: conceptResult.RelationTypes,
		Extra:         conceptResult.Extra,
	}

	// An allow list that matched nothing leaves an empty candidate pool. Say exactly that:
	// the downstream message ("there are no searchable object types") reads as a property of
	// the knowledge network rather than of the caller's own object_types list, and sends an
	// agent looking for the problem in the wrong place.
	if len(conceptResult.ObjectTypes) == 0 && len(conceptResult.UnmatchedObjectTypes) > 0 {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ScopeObjectTypesNotFound", map[string]any{"Arg1": strings.Join(conceptResult.UnmatchedObjectTypes, ", ")})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		response.Message = localizedText
		s.logger.WithContext(ctx).Infof("[KnSearchLocal] object_types matched no object type: %v",
			conceptResult.UnmatchedObjectTypes)
		return response, nil
	}

	// Some of the caller's ids were usable and some were not. The search runs on
	// the usable ones, and the rest are said out loud: silently narrowing a
	// caller's own allow list is how a typo becomes a smaller answer that looks
	// complete.
	var scopeNotice string
	if len(conceptResult.UnmatchedObjectTypes) > 0 {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ScopeObjectTypesIgnored", map[string]any{"Arg1": strings.Join(conceptResult.UnmatchedObjectTypes, ", ")})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		scopeNotice = localizedText
		s.logger.WithContext(ctx).Infof("[KnSearchLocal] object_types partially matched, ignored: %v",
			conceptResult.UnmatchedObjectTypes)
	}
	// Object types whose schema read timed out carry no properties. Say so, or
	// an agent reads them as object types that have none.
	if len(conceptResult.SchemaUnavailableObjectTypes) > 0 {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ObjectTypeSchemaUnavailable", map[string]any{"Arg1": strings.Join(conceptResult.SchemaUnavailableObjectTypes, ", ")})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		scopeNotice = joinMessages(scopeNotice, localizedText)
	}

	// 4. Semantic instance recall: only done when the caller explicitly wants an instance (search_schema is always schema-only)
	if req.OnlySchema {
		s.logger.WithContext(ctx).Infof("[KnSearchLocal] only_schema=true, skip semantic instance retrieval")
		response.Message = joinMessages(response.Message, scopeNotice)
		slimObjectTypesForModel(response.ObjectTypes, req.IndexOpsOnly)
		return response, nil
	}

	instanceResult, instanceErr := s.semanticInstanceRetrieval(ctx, req, conceptResult.ObjectTypes, mergedConfig)
	if instanceErr != nil {
		if isAuthorizationError(instanceErr) {
			return nil, instanceErr
		}
		// Instance recall failure does not bring down the entire search: the Schema itself is already a useful result and is returned in a degraded manner.
		s.logger.WithContext(ctx).Warnf("[KnSearchLocal] Semantic instance retrieval failed, degrade to schema-only: %v", instanceErr)
		response.Message = joinMessages(response.Message, scopeNotice)
		slimObjectTypesForModel(response.ObjectTypes, req.IndexOpsOnly)
		return response, nil
	}

	response.Nodes = instanceResult.Nodes
	response.Expansion = instanceResult.Expansion
	response.Message = joinMessages(instanceResult.Message, scopeNotice)
	s.logger.WithContext(ctx).Infof("[KnSearchLocal] Semantic instance retrieval completed: nodes=%d", len(response.Nodes))

	slimObjectTypesForModel(response.ObjectTypes, req.IndexOpsOnly)
	return response, nil
}
