// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"
	"golang.org/x/sync/errgroup"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// propertySearchConcurrency bounds the object types searched at once.
const propertySearchConcurrency = 8

// SearchObjectTypeProperties finds, for each object type, the data properties a query is about.
//
// Each object type is searched on its own. A knn picks its k neighbours among every document its
// filter admits, so one search over several object types would let the properties of a wide one
// take every neighbour. The query is embedded once and the searches share the vector.
//
// With the default small model the search is by meaning alone. Full text on the standard analyzer
// splits Chinese into single characters, which most properties share with any question, and on
// real wide object types adding it kept fewer of the properties a question needed. Without the
// model, full text on name, other names and comment is all there is.
//
// The object types are the ones the caller may see in detail, and the properties the ones the
// caller may see; a property the caller may not see is not named.
func (ots *objectTypeService) SearchObjectTypeProperties(ctx context.Context,
	query *interfaces.PropertySearchQuery) (*interfaces.PropertySearchResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Search object type properties")
	defer span.End()

	result := &interfaces.PropertySearchResult{Entries: []*interfaces.ObjectTypePropertyHits{}}
	// Authorization takes IDs from the store only, so the requested ones are matched against it.
	stored, err := ots.GetObjectTypeIDsByKnID(ctx, query.KNID, query.Branch)
	if err != nil {
		return nil, err
	}
	candidates := make([]string, 0, len(query.ObjectTypeIDs))
	for _, otID := range query.ObjectTypeIDs {
		if slices.Contains(stored, otID) && !slices.Contains(candidates, otID) {
			candidates = append(candidates, otID)
		}
	}
	visibleIDs, err := permission.FilterKNChildIDs(ctx, ots.ps, interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		query.KNID, candidates, interfaces.OPERATION_TYPE_VIEW_DETAIL)
	if err != nil {
		return nil, err
	}
	if len(visibleIDs) == 0 {
		return result, nil
	}

	vectorizer, err := ots.queryVectorizer(ctx, query.Query)
	if err != nil {
		span.SetStatus(codes.Error, "Embed property search query failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	result.Semantic = vectorizer != nil

	hits := make([]*interfaces.ObjectTypePropertyHits, len(visibleIDs))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(propertySearchConcurrency)
	for i, otID := range visibleIDs {
		group.Go(func() error {
			found, err := ots.searchPropertiesOf(groupCtx, query, otID, vectorizer)
			hits[i] = found
			return err
		})
	}
	if err := group.Wait(); err != nil {
		span.SetStatus(codes.Error, "Search object type properties failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	for _, found := range hits {
		if found != nil && len(found.Properties) > 0 {
			result.Entries = append(result.Entries, found)
		}
	}
	return result, nil
}

// queryVectorizer embeds the query once for every knn of a search. It is nil when the default
// small model is not enabled, and the search falls back to full text.
func (ots *objectTypeService) queryVectorizer(ctx context.Context,
	text string) (func(context.Context, string) ([]*cond.VectorResp, error), error) {
	if !ots.appSetting.ServerSetting.DefaultSmallModelEnabled {
		return nil, nil
	}
	model, err := ots.mfs.GetDefaultModel(ctx)
	if err != nil {
		return nil, err
	}
	vectors, err := ots.mfs.GetVector(ctx, model, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("expected 1 query vector, got %d", len(vectors))
	}
	return func(context.Context, string) ([]*cond.VectorResp, error) { return vectors, nil }, nil
}

// searchPropertiesOf searches the property documents of one object type, best first: knn on the
// query vector, or, without one, full text on name, other names and comment.
func (ots *objectTypeService) searchPropertiesOf(ctx context.Context, query *interfaces.PropertySearchQuery,
	otID string, vectorizer func(context.Context, string) ([]*cond.VectorResp, error)) (*interfaces.ObjectTypePropertyHits, error) {
	scope := func() []*cond.CondCfg {
		return []*cond.CondCfg{
			{Field: "kn_id", Operation: cond.OperationEq, ValueFrom: cond.ValueFrom_Const, Value: query.KNID},
			{Field: "branch", Operation: cond.OperationEq, ValueFrom: cond.ValueFrom_Const, Value: query.Branch},
			{Field: "module_type", Operation: cond.OperationEq, ValueFrom: cond.ValueFrom_Const, Value: interfaces.MODULE_TYPE_DATA_PROPERTY},
			{Field: "object_type_id", Operation: cond.OperationEq, ValueFrom: cond.ValueFrom_Const, Value: otID},
		}
	}
	relevance := &cond.CondCfg{
		Field: "*", Operation: cond.OperationKNN, ValueFrom: cond.ValueFrom_Const, Value: query.Query,
		RemainCfg: map[string]any{"limit_key": "k", "limit_value": query.LimitPerObject},
		// A knn picks its neighbours before the conditions around it apply.
		SubConds: scope(),
	}
	if vectorizer == nil {
		relevance = &cond.CondCfg{
			Operation: cond.OperationOr,
			SubConds: []*cond.CondCfg{
				{Field: "name", Operation: cond.OperationMatch, ValueFrom: cond.ValueFrom_Const, Value: query.Query},
				{Field: "detail", Operation: cond.OperationMatch, ValueFrom: cond.ValueFrom_Const, Value: query.Query},
				{Field: "comment", Operation: cond.OperationMatch, ValueFrom: cond.ValueFrom_Const, Value: query.Query},
			},
		}
	}
	condition := &cond.CondCfg{Operation: cond.OperationAnd, SubConds: append([]*cond.CondCfg{relevance}, scope()...)}
	filterCondition, err := cond.ConvertCondCfgToFilterCondition(ctx, condition, interfaces.CONCPET_QUERY_FIELD, vectorizer)
	if err != nil {
		return nil, err
	}
	response, err := ots.vbs.QueryConceptDatasetData(ctx, &interfaces.ResourceDataQueryParams{
		FilterCondition: filterCondition,
		Sort: []*interfaces.SortParams{
			{Field: interfaces.OPENSEARCH_SCORE_FIELD, Direction: interfaces.DESC_DIRECTION},
			{Field: interfaces.CONCEPT_ID_FIELD, Direction: interfaces.ASC_DIRECTION},
		},
		Paging:       interfaces.ResourceDataPagingRequest{Mode: "single", Limit: query.LimitPerObject},
		OutputFields: []string{"name"},
	})
	if err != nil {
		return nil, err
	}

	found := &interfaces.ObjectTypePropertyHits{ObjectTypeID: otID, Properties: []*interfaces.PropertyHit{}}
	if response == nil || len(response.Entries) == 0 {
		return found, nil
	}
	names := make([]string, 0, len(response.Entries))
	scores := make(map[string]float64, len(response.Entries))
	for _, entry := range response.Entries {
		name, _ := entry["name"].(string)
		if name == "" || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
		if value, ok := entry["_score"]; ok {
			if score, err := common.AnyToFloat64(value); err == nil {
				scores[name] = score
			}
		}
	}
	var visible []string
	if _, combined := ots.ps.(queryinterfaces.DataPermissionsService); combined {
		object, loadErr := ots.GetObjectTypeByID(ctx, nil, query.KNID, query.Branch, otID)
		if loadErr != nil {
			return nil, loadErr
		}
		if object == nil {
			return found, nil
		}
		visible, err = ots.visiblePropertiesForModel(ctx, query.KNID, object, names)
	} else {
		visible, err = ots.ps.FilterVisiblePropertyAccess(ctx, interfaces.KNChildResourceID(query.KNID, otID), names)
	}
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(visible))
	for _, name := range visible {
		allowed[name] = true
	}
	for _, name := range names {
		if allowed[name] {
			found.Properties = append(found.Properties, &interfaces.PropertyHit{Name: name, Score: scores[name]})
		}
	}
	logger.Debugf("Property search of object type %s found %d properties", otID, len(found.Properties))
	return found, nil
}
