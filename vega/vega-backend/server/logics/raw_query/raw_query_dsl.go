// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package raw_query

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

type preparedOpenSearchQuery struct {
	query    map[string]any
	resource *interfaces.Resource
	catalog  *interfaces.Catalog
	warning  string
	view     *interfaces.PreparedRawDSLView
}

func (rqs *rawQueryService) prepareOpenSearchQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*preparedOpenSearchQuery, error) {
	queryMap := req.Query.(map[string]any)
	resourceID := queryResourceID(queryMap)
	if resourceID == "" {
		return nil, sqlBuilderQueryInvalid(ctx, "resource_id is required for DSL queries")
	}
	cursor := req.Paging.Mode == interfaces.PagingModeCursor
	if cursor {
		if sort, ok := queryMap["sort"].([]any); !ok || len(sort) == 0 {
			return nil, sqlBuilderQueryInvalid(ctx, "sort is required for OpenSearch cursor paging")
		}
	}
	target, err := rqs.resourceForQuery(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound).
			WithErrorDetails(fmt.Sprintf("resource %s not found", resourceID))
	}
	warning, err := resourcelogic.EnsureResourceQueryable(ctx, target)
	if err != nil {
		return nil, err
	}

	catalog, err := rqs.loadQueryCatalog(ctx, target.CatalogID)
	if err != nil {
		return nil, err
	}
	if catalog.ConnectorType != "opensearch" {
		return nil, sqlBuilderQueryInvalid(ctx, fmt.Sprintf("DSL input requires an opensearch catalog, got: %s", catalog.ConnectorType))
	}
	viewBacked := target.Category == interfaces.ResourceCategoryLogicalView
	if viewBacked && (target.Builtin || catalog.Builtin) && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	if cursor && hasOpenSearchAggregation(queryMap) {
		return nil, sqlBuilderQueryInvalid(ctx, "cursor paging does not support OpenSearch aggregation queries")
	}

	query := make(map[string]any, len(queryMap))
	for key, value := range queryMap {
		switch key {
		case "resource_id", "size", "from", "search_after", "track_total_hits":
			// Paging and source selection are owned by the API.
		default:
			query[key] = value
		}
	}
	prepared := &preparedOpenSearchQuery{
		query:    query,
		resource: target,
		catalog:  catalog,
		warning:  warning,
	}
	if viewBacked {
		if err := rqs.ensureQueryConnectorAvailable(ctx, catalog.ConnectorType); err != nil {
			return nil, err
		}
		view, err := prepareRawDSLView(ctx, target, query, req.Paging.Mode)
		if err != nil {
			return nil, err
		}
		prepared.view, prepared.resource, prepared.query = view, view.Source, maps.Clone(view.Query)
	}

	if !cursor && hasOpenSearchAggregation(prepared.query) {
		prepared.query["size"] = 0
	} else {
		prepared.query["size"] = req.Paging.Limit
		if !cursor || req.Paging.Offset > 0 {
			prepared.query["from"] = req.Paging.Offset
		}
	}
	if req.NeedTotal {
		prepared.query["track_total_hits"] = true
	}
	return prepared, nil
}

func prepareRawDSLView(ctx context.Context, target *interfaces.Resource, query map[string]any,
	pagingMode interfaces.PagingMode) (*interfaces.PreparedRawDSLView, error) {
	preparer := resourcelogic.GetLogicalViewService()
	if preparer == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "DSL queries require a native OpenSearch index or a supported derived view")
	}
	prepared, err := preparer.PrepareQuerySources(ctx, interfaces.QueryFormatDSL, query, []*interfaces.Resource{target}, pagingMode)
	if err != nil {
		return nil, err
	}
	if prepared == nil || prepared.DSL == nil || prepared.DSL.Binding == nil || prepared.DSL.Query == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "DSL query source is not a supported derived view")
	}
	view := prepared.DSL
	source := view.Source
	if source == nil || source.ID == "" || source.Category != interfaces.ResourceCategoryIndex ||
		source.CatalogID != target.CatalogID || strings.TrimSpace(source.SourceIdentifier) == "" {
		return nil, sqlBuilderQueryInvalid(ctx, "DSL view source must be a native OpenSearch index in the same catalog")
	}
	if source.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	if _, err := resourcelogic.EnsureResourceQueryable(ctx, source); err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_NotQueryable).
			WithErrorDetails("DSL view source is not queryable")
	}
	return view, nil
}

func (rqs *rawQueryService) continueOpenSearch(ctx context.Context, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, session.QueryTimeoutSec)
	defer cancel()

	resourceIDs := session.RequestedResourceIDs
	if session.ReadSession == nil {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(query_control.CursorNotFoundError(ctx), resourceIDs)
	}
	resources, warnings, err := rqs.queryResources(queryCtx, resourceIDs)
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	if len(resources) != 1 {
		err := sqlBuilderCursorChanged(ctx)
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	resource := resources[0]
	state, exists := session.ResourceStates[resource.ID]
	binding := session.ViewCursorBinding
	if !exists || (binding == nil && (resource.UpdateTime != state.UpdateTime ||
		resource.Category != state.Category || resource.SourceIdentifier != session.ReadIndexName)) {
		err := sqlBuilderCursorChanged(ctx)
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}

	catalog, err := rqs.catalogForQueryResources(queryCtx, resources)
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	if catalog.ID != session.CatalogID {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(cursorCatalogChanged(ctx), resourceIDs)
	}
	if catalog.UpdateTime != session.CatalogUpdateTime || catalog.ConnectorType != session.ConnectorType {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(sqlBuilderCursorChanged(ctx), resourceIDs)
	}
	if binding != nil {
		lvs := resourcelogic.GetLogicalViewService()
		if lvs == nil {
			rawQueryCursorSessions.Remove(session.ID)
			return nil, withRawQueryErrorResources(sqlBuilderCursorChanged(ctx), resourceIDs)
		}
		if err := lvs.ValidateRawDSLCursor(queryCtx, resource, binding); err != nil {
			rawQueryCursorSessions.InvalidateSourceCursor(session, err)
			return nil, withRawQueryErrorResources(err, resourceIDs)
		}
	}
	if err := rqs.ensureQueryConnectorAvailable(queryCtx, catalog.ConnectorType); err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	result, err := readOpenSearchCursorPage(queryCtx, session, warnings)
	return result, withRawQueryErrorResources(err, resourceIDs)
}

func (rqs *rawQueryService) executeInitialOpenSearchCursor(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	prepared, err := rqs.prepareOpenSearchQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}
	session, err := query_control.NewQueryCursor(ctx, prepared.catalog.ID, req.Paging, req.QueryTimeoutSec)
	if err != nil {
		return nil, err
	}
	session.QueryFormat = interfaces.QueryFormatDSL
	state := interfaces.CursorResourceState{}
	if prepared.view != nil {
		session.ViewCursorBinding = prepared.view.Binding
	} else {
		state.UpdateTime = prepared.resource.UpdateTime
		state.Category = prepared.resource.Category
	}
	resourceID := queryResourceID(req.Query)
	session.RequestedResourceIDs = []string{resourceID}
	session.ResourceStates[resourceID] = state
	session.CatalogUpdateTime = prepared.catalog.UpdateTime
	session.ConnectorType = prepared.catalog.ConnectorType
	session.Lock()
	defer session.Unlock()

	// 首屏读取也占用游标配额，避免并发打开过多 PIT。
	if err := rawQueryCursorSessions.RegisterQueryCursor(ctx, session); err != nil {
		return nil, err
	}
	if err := rqs.openRawDSLReadSession(queryCtx, session, prepared); err != nil {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, err
	}
	warnings := make([]string, 0, 1)
	if prepared.warning != "" {
		warnings = append(warnings, prepared.warning)
	}
	return readOpenSearchCursorPage(queryCtx, session, warnings)
}

func hasOpenSearchAggregation(query map[string]any) bool {
	_, hasAggs := query["aggs"]
	_, hasAggregations := query["aggregations"]
	return hasAggs || hasAggregations
}

func queryResourceID(query any) string {
	queryMap, _ := query.(map[string]any)
	resourceID, _ := queryMap["resource_id"].(string)
	return resourceID
}

func (rqs *rawQueryService) openRawDSLReadSession(ctx context.Context, session *interfaces.CursorSession, prepared *preparedOpenSearchQuery) error {
	catalog := prepared.catalog
	connector, err := rqs.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return connectorInitializationError(ctx, err)
	}
	retained := false
	defer func() {
		if !retained {
			_ = connector.Close(ctx)
		}
	}()

	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("opensearch connector does not implement IndexConnector")
	}
	reader, ok := indexConnector.(interfaces.IndexReadSessionConnector)
	if !ok {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("DSL cursor paging requires point-in-time support")
	}
	if err := applyRawDSLViewFilter(ctx, prepared.view, indexConnector, prepared.query); err != nil {
		return err
	}
	if err := indexConnector.Connect(ctx); err != nil {
		return connectorInitializationError(ctx, err)
	}
	stream, err := reader.OpenRawIndexRead(ctx, prepared.resource, prepared.query, time.Duration(session.KeepAliveSec)*time.Second)
	if err != nil {
		if prepared.view != nil {
			return rawDSLViewExecutionError(ctx, err)
		}
		return sqlBuilderExecutionError(ctx, err)
	}
	session.ReadSession = stream
	session.ReadConnector = connector
	session.ReadIndexName = prepared.resource.SourceIdentifier
	retained = true
	return nil
}

func readOpenSearchCursorPage(ctx context.Context, session *interfaces.CursorSession, warnings []string) (*interfaces.ResourceDataQueryResult, error) {
	resourceIDs := session.RequestedResourceIDs
	binding := session.ViewCursorBinding
	page, err := rawQueryCursorSessions.ReadSourcePage(ctx, session)
	if err != nil {
		if binding != nil {
			return nil, rawDSLViewExecutionError(ctx, err)
		}
		// 原生索引游标在搜索阶段沿用原有的查询执行错误映射。
		if forbidden, ok := errors.AsType[*interfaces.SourceReadForbiddenError](err); ok {
			err = forbidden.Unwrap()
		} else if invalid, ok := errors.AsType[*interfaces.SourceQueryInvalidParameterError](err); ok {
			err = invalid.Unwrap()
		}
		return nil, sqlBuilderExecutionError(ctx, err)
	}
	result := &interfaces.ResourceDataQueryResult{
		Entries:    page.Entries,
		Columns:    page.Columns,
		TotalCount: page.TotalCount,
		Warnings:   warnings,
		IsSorted:   true,
	}
	if binding != nil {
		result, err = projectRawDSLViewResult(ctx, binding, result)
		if err != nil {
			rawQueryCursorSessions.Remove(session.ID)
			return nil, err
		}
	}
	if page.HasMore {
		result.Paging = rawQueryCursorSessions.ExtendCursor(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.Finish(session.ID)
	}
	return withExecutedResourceIDs(result, resourceIDs), nil
}

func (rqs *rawQueryService) executeInitialDSLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	prepared, err := rqs.prepareOpenSearchQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}
	queryMap, catalog := prepared.query, prepared.catalog
	isAggregation := hasOpenSearchAggregation(queryMap)
	var aggregationOutputKeys []string
	if isAggregation && prepared.view != nil {
		aggregationOutputKeys = prepared.view.AggregationOutputKeys
		if len(aggregationOutputKeys) == 0 {
			return nil, rawDSLViewExecutionError(ctx, errors.New("aggregation output keys are required"))
		}
	}

	connector, err := rqs.cf.CreateConnectorInstance(queryCtx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	defer func() { _ = connector.Close(queryCtx) }()

	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("opensearch connector does not implement IndexConnector")
	}
	if err := applyRawDSLViewFilter(ctx, prepared.view, indexConnector, queryMap); err != nil {
		return nil, err
	}
	if err := indexConnector.Connect(queryCtx); err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	result, err := indexConnector.ExecuteRawQuery(queryCtx, prepared.resource, queryMap, aggregationOutputKeys)
	if err != nil {
		if prepared.view != nil {
			return nil, rawDSLViewExecutionError(ctx, err)
		}
		var validationErr *interfaces.RawAggregationValidationError
		if errors.As(err, &validationErr) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails(validationErr.Error())
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("query execution failed")
	}
	result.IsSorted = !isAggregation && hasOpenSearchSort(queryMap["sort"])
	if isAggregation {
		start := min(req.Paging.Offset, len(result.Entries))
		end := len(result.Entries)
		if req.Paging.Limit > 0 {
			end = min(start+req.Paging.Limit, end)
		}
		result.Entries = result.Entries[start:end]
	}
	if prepared.view != nil {
		result, err = projectRawDSLViewResult(queryCtx, prepared.view.Binding, result)
		if err != nil {
			return nil, err
		}
		result.Warnings = nil
	}
	if prepared.warning != "" {
		result.Warnings = append(result.Warnings, prepared.warning)
	}
	if !req.NeedTotal {
		result.TotalCount = nil
	}
	return withExecutedResourceIDs(result, []string{queryResourceID(req.Query)}), nil
}

func projectRawDSLViewResult(ctx context.Context, binding any, result *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
	lvs := resourcelogic.GetLogicalViewService()
	if lvs == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, httperrors.PublicError_NotImplemented).
			WithErrorDetails("logical view service is unavailable")
	}
	projected, err := lvs.ProjectRawDSLResult(ctx, binding, result)
	if err != nil {
		var failure *httperrors.HTTPError
		if errors.As(err, &failure) && failure.HTTPCode == http.StatusForbidden {
			return nil, failure
		}
		return nil, rawDSLViewExecutionError(ctx, err)
	}
	if projected == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("logical view projection returned no result")
	}
	return projected, nil
}

func applyRawDSLViewFilter(ctx context.Context, view *interfaces.PreparedRawDSLView,
	connector interfaces.IndexConnector, query map[string]any) error {
	if view == nil || view.FixedFilter == nil {
		return nil
	}
	fields, err := index.FieldMetadata(view.Source)
	if err != nil {
		return rawDSLViewFixedFilterError(ctx, err)
	}
	fixed, err := connector.ConvertFilterCondition(view.FixedFilter, view.Source.SchemaDefinition, fields)
	if err != nil || len(fixed) == 0 {
		return rawDSLViewFixedFilterError(ctx, err)
	}
	condition := map[string]any{"filter": []any{fixed}}
	if requested, ok := query["query"]; ok {
		condition["must"] = []any{requested}
	}
	query["query"] = map[string]any{"bool": condition}
	return nil
}

func hasOpenSearchSort(value any) bool {
	switch sort := value.(type) {
	case string:
		return sort != ""
	case []any:
		return len(sort) > 0
	case []string:
		return len(sort) > 0
	case map[string]any:
		return len(sort) > 0
	default:
		return false
	}
}

func (rqs *rawQueryService) resourceForQuery(ctx context.Context, resourceID string) (*interfaces.Resource, error) {
	if err := rqs.rs.CheckResourcePermission(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, err
	}
	return rqs.rs.InternalGetByID(ctx, nil, resourceID)
}
