// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/creasty/defaults"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/drivenadapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/conceptkind"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	aerrors "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

var newBknBackendAccess = drivenadapters.NewBknBackendAccess

// SearchSchema normalizes the request, delegates to KnSearch, and filters the response.
func (s *knSearchService) SearchSchema(ctx context.Context, req *interfaces.SearchSchemaReq) (*interfaces.SearchSchemaResp, error) {
	knReq, scope, err := NormalizeSearchSchemaReq(req)
	if err != nil {
		return nil, aerrors.DefaultHTTPError(ctx, http.StatusBadRequest, err.Error())
	}

	resp, err := s.KnSearch(ctx, knReq)
	if err != nil {
		return nil, err
	}

	if err := s.resolveExtraConcepts(ctx, req, scope, resp); err != nil {
		return nil, err
	}

	filtered := FilterSearchSchemaResp(resp, scope, *req.MaxConcepts)
	bkntrace.EmitSearchSchemaEvents(ctx, s.Logger, req, filtered)
	return filtered, nil
}

// SearchSchemaScope holds the resolved boolean flags for output filtering.
type SearchSchemaScope struct {
	ConceptGroups        []string
	IncludeObjectTypes   bool
	IncludeRelationTypes bool
	// ExtraFlags are the other include_* switches of the request, read by the
	// concept kinds an extension registered.
	ExtraFlags map[string]bool
}

// NormalizeSearchSchemaReq converts a SearchSchemaReq into KnSearchReq + scope.
// It applies struct default tags, validates inputs, and forces schema-only semantics.
func NormalizeSearchSchemaReq(req *interfaces.SearchSchemaReq) (*interfaces.KnSearchReq, SearchSchemaScope, error) {
	if err := defaults.Set(req); err != nil {
		return nil, SearchSchemaScope{}, errors.New("failed to apply defaults: " + err.Error())
	}

	// When SearchScope is nil (not passed by the user), both categories are enabled by default;
	// When non-nil defaults.Set has subfields populated.
	scope := SearchSchemaScope{
		IncludeObjectTypes:   true,
		IncludeRelationTypes: true,
	}
	if req.SearchScope != nil {
		scope.ConceptGroups = normalizeConceptGroups(req.SearchScope.ConceptGroups)
		scope.IncludeObjectTypes = *req.SearchScope.IncludeObjectTypes
		scope.IncludeRelationTypes = *req.SearchScope.IncludeRelationTypes
		scope.ExtraFlags = req.SearchScope.ExtraFlags
	}
	if !scope.IncludeObjectTypes && !scope.IncludeRelationTypes && !scope.anyExtraKindEnabled() {
		return nil, scope, errors.New("search_scope must enable at least one concept type")
	}

	knID := req.ResolvedKnID()
	if knID == "" {
		return nil, scope, errors.New("kn_id is required (configure X-Kn-ID header or pass kn_id in body)")
	}

	if strings.TrimSpace(req.Query) == "" {
		return nil, scope, errors.New("query is required")
	}

	if *req.MaxConcepts <= 0 {
		return nil, scope, errors.New("max_concepts must be greater than 0")
	}

	var enumQuery string
	if req.EnumQuery != nil {
		enumQuery = strings.TrimSpace(*req.EnumQuery)
	}

	onlySchema := true
	return &interfaces.KnSearchReq{
		XAccountID:     req.XAccountID,
		XAccountType:   req.XAccountType,
		Query:          req.Query,
		KnID:           knID,
		OnlySchema:     &onlySchema,
		EnableRerank:   req.EnableRerank,
		RerankModel:    req.RerankModel,
		IncludeColumns: req.IncludeColumns,
		IndexOpsOnly:   req.IndexOpsOnly,
		EnumQuery:      enumQuery,
		RetrievalConfig: &interfaces.RetrievalConfig{
			ConceptRetrieval: &interfaces.ConceptRetrievalConfig{
				ConceptGroups: scope.ConceptGroups,
				TopK:          *req.MaxConcepts,
				SchemaBrief:   *req.SchemaBrief,
			},
		},
	}, scope, nil
}

// FilterSearchSchemaResp builds a SearchSchemaResp from KnSearchResp, applying scope filtering.
func FilterSearchSchemaResp(resp *interfaces.KnSearchResp, scope SearchSchemaScope, maxConcepts int) *interfaces.SearchSchemaResp {
	objectTypes := []any{}
	relationTypes := []any{}
	if resp != nil {
		objectTypes = toAnySlice(resp.ObjectTypes)
		relationTypes = toAnySlice(resp.RelationTypes)
	}

	if scope.IncludeRelationTypes {
		relationTypes = limitAnySlice(relationTypes, maxConcepts)
	}
	if scope.IncludeObjectTypes {
		if scope.IncludeRelationTypes && len(relationTypes) > 0 {
			objectTypes = limitObjectTypesKeepingRelationEndpoints(objectTypes, relationTypes, maxConcepts)
		} else {
			objectTypes = limitAnySlice(objectTypes, maxConcepts)
		}
	}

	result := &interfaces.SearchSchemaResp{
		ObjectTypes:   []any{},
		RelationTypes: []any{},
		Extra:         scope.filterExtra(resp),
	}
	if scope.IncludeObjectTypes {
		result.ObjectTypes = objectTypes
	}
	if scope.IncludeRelationTypes {
		result.RelationTypes = relationTypes
	}
	// search_instance already forwards this; without it the schema surface
	// dropped every notice retrieval wrote, so an object type returned without
	// properties read as one that has none (#1906).
	if resp != nil && resp.Message != nil {
		result.Message = strings.TrimSpace(*resp.Message)
	}
	return result
}

func extractObjectCandidateIDs(resp *interfaces.KnSearchResp) []string {
	if resp == nil {
		return nil
	}
	objectTypes := toAnySlice(resp.ObjectTypes)
	if len(objectTypes) == 0 {
		return nil
	}

	objectIDs := make([]string, 0, len(objectTypes))
	seen := make(map[string]struct{}, len(objectTypes))
	for _, obj := range objectTypes {
		objMap, ok := obj.(map[string]any)
		if !ok {
			continue
		}
		conceptID, ok := objMap["concept_id"].(string)
		if !ok || conceptID == "" {
			continue
		}
		if _, exists := seen[conceptID]; exists {
			continue
		}
		seen[conceptID] = struct{}{}
		objectIDs = append(objectIDs, conceptID)
	}
	return objectIDs
}

func toAnySlice(v any) []any {
	if v == nil {
		return []any{}
	}
	data, err := jsoncodec.Marshal(v)
	if err != nil {
		return []any{}
	}
	var slice []any
	if err := jsoncodec.Unmarshal(data, &slice); err != nil {
		return []any{}
	}
	return slice
}

func limitAnySlice(items []any, limit int) []any {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[:limit]
}

// limitObjectTypesKeepingRelationEndpoints truncates object types by relevance while padding the endpoints of the returned relationships.
//
// The priority of the two constraints:
// 1. Relevance priority - the retrieval layer has been sorted according to the correlation between the object type itself and the query, and the first limit objects are taken first.
// Before repair, the relationship endpoints will be brought to the front as a whole, and the correlation sorting will be disrupted again, resulting in the best match for the query.
// Object classes are squeezed out of responses (issue #778).
// 2. Self-consistent - if the returned relationship points to an unreturned object, the caller will get a decapitated reference, so the missing.
// The endpoints are always filled in and exceeding the limit is allowed. This is an existing contract and will be retained during this restoration.
func limitObjectTypesKeepingRelationEndpoints(objectTypes, relationTypes []any, limit int) []any {
	if len(objectTypes) == 0 {
		return objectTypes
	}
	if len(relationTypes) == 0 {
		return limitAnySlice(objectTypes, limit)
	}

	conceptIDOf := func(item any) string {
		itemMap, ok := item.(map[string]any)
		if !ok {
			return ""
		}
		conceptID, _ := itemMap["concept_id"].(string)
		return conceptID
	}

	// Must be copied: limitAnySlice returns a sub-slice of objectTypes. Direct append will destroy the original slice.
	head := limitAnySlice(objectTypes, limit)
	out := make([]any, len(head), len(objectTypes))
	copy(out, head)

	included := make(map[string]struct{}, len(out))
	for _, obj := range out {
		if conceptID := conceptIDOf(obj); conceptID != "" {
			included[conceptID] = struct{}{}
		}
	}

	objectByID := make(map[string]any, len(objectTypes))
	for _, obj := range objectTypes {
		if conceptID := conceptIDOf(obj); conceptID != "" {
			if _, exists := objectByID[conceptID]; !exists {
				objectByID[conceptID] = obj
			}
		}
	}

	appendEndpoint := func(conceptID string) {
		if conceptID == "" {
			return
		}
		if _, ok := included[conceptID]; ok {
			return
		}
		obj, ok := objectByID[conceptID]
		if !ok {
			return
		}
		included[conceptID] = struct{}{}
		out = append(out, obj)
	}

	for _, rel := range relationTypes {
		relMap, ok := rel.(map[string]any)
		if !ok {
			continue
		}
		sourceID, _ := relMap["source_object_type_id"].(string)
		targetID, _ := relMap["target_object_type_id"].(string)
		appendEndpoint(sourceID)
		appendEndpoint(targetID)
	}

	return out
}

// anyExtraKindEnabled reports whether a registered, licensed concept kind is
// left on by the request's scope.
func (s SearchSchemaScope) anyExtraKindEnabled() bool {
	for _, kind := range conceptkind.Active() {
		if kind.Enabled(s.ExtraFlags) {
			return true
		}
	}
	return false
}

// filterExtra is the extension's part of the answer: every active kind's key,
// holding its concepts when the scope leaves it on and an empty list when not.
func (s SearchSchemaScope) filterExtra(resp *interfaces.KnSearchResp) interfaces.ExtraConcepts {
	kinds := conceptkind.Active()
	if len(kinds) == 0 {
		return nil
	}
	out := make(interfaces.ExtraConcepts, len(kinds))
	for _, kind := range kinds {
		out[kind.Key] = []any{}
		if resp != nil && kind.Enabled(s.ExtraFlags) && len(resp.Extra[kind.Key]) > 0 {
			out[kind.Key] = resp.Extra[kind.Key]
		}
	}
	return out
}

// resolveExtraConcepts lets the kinds that resolve their concepts after the
// object and relation recall do so, from the object types that recall produced.
func (s *knSearchService) resolveExtraConcepts(ctx context.Context, req *interfaces.SearchSchemaReq, scope SearchSchemaScope, resp *interfaces.KnSearchResp) error {
	for _, kind := range conceptkind.Active() {
		if kind.Schema == nil || !kind.Enabled(scope.ExtraFlags) {
			continue
		}
		var objectItems []any
		if resp != nil {
			objectItems = toAnySlice(resp.ObjectTypes)
		}
		var poolItems []any
		if resp != nil {
			poolItems = resp.Extra[kind.Key]
		}
		items, err := kind.Schema.Resolve(ctx, conceptkind.SchemaRequest{
			KnID: req.ResolvedKnID(), Query: strings.TrimSpace(req.Query), MaxConcepts: *req.MaxConcepts,
			ConceptGroups: scope.ConceptGroups, PoolItems: poolItems, ObjectTypes: objectItems,
		})
		if err != nil {
			return err
		}
		if resp == nil {
			continue
		}
		if resp.Extra == nil {
			resp.Extra = interfaces.ExtraConcepts{}
		}
		resp.Extra[kind.Key] = items
	}
	return nil
}
