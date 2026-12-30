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

func (rqs *rawQueryService) prepareOpenSearchQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.PreparedDSLQuery, error) {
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
	target, err := rqs.rs.GetAuthorizedResource(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA)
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

	catalog, err := rqs.loadQueryCatalog(ctx, target.CatalogID, true)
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
	var prepared *interfaces.PreparedDSLQuery
	if viewBacked {
		if err := rqs.ensureQueryConnectorAvailable(ctx, catalog); err != nil {
			return nil, err
		}
		prepared, err = prepareRawDSLView(ctx, target, query, req.Paging.Mode)
		if err != nil {
			return nil, err
		}
		prepared.Query = maps.Clone(prepared.Query)
		if !cursor && hasOpenSearchAggregation(prepared.Query) && len(prepared.AggregationOutputKeys) == 0 {
			return nil, rawDSLViewExecutionError(ctx, errors.New("aggregation output keys are required"))
		}
	} else {
		prepared = &interfaces.PreparedDSLQuery{Query: query, Source: target}
	}

	prepared.Resource = target
	prepared.Catalog = catalog
	prepared.Warning = warning
	prepared.Paging = req.Paging
	prepared.QueryTimeoutSec = req.QueryTimeoutSec
	prepared.NeedTotal = req.NeedTotal
	if !cursor && hasOpenSearchAggregation(prepared.Query) {
		prepared.Query["size"] = 0
	} else {
		prepared.Query["size"] = prepared.Paging.Limit
		if !cursor || prepared.Paging.Offset > 0 {
			prepared.Query["from"] = prepared.Paging.Offset
		}
	}
	if prepared.NeedTotal {
		prepared.Query["track_total_hits"] = true
	}
	return prepared, nil
}

func prepareRawDSLView(ctx context.Context, target *interfaces.Resource, query map[string]any,
	pagingMode interfaces.PagingMode) (*interfaces.PreparedDSLQuery, error) {
	preparer := resourcelogic.GetLogicalViewService()
	if preparer == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "DSL queries require a native OpenSearch index or a supported derived view")
	}
	prepared, err := preparer.PrepareDSLQuery(ctx, query, target, pagingMode)
	if err != nil {
		return nil, err
	}
	if prepared == nil || prepared.ViewBinding == nil || prepared.Query == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "DSL query source is not a supported derived view")
	}
	source := prepared.Source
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
	return prepared, nil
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
	var viewService interfaces.LogicalViewService
	if binding != nil {
		viewService = resourcelogic.GetLogicalViewService()
		if viewService == nil {
			rawQueryCursorSessions.Remove(session.ID)
			return nil, withRawQueryErrorResources(sqlBuilderCursorChanged(ctx), resourceIDs)
		}
		if err := viewService.ValidateRawDSLCursor(queryCtx, resource, binding); err != nil {
			rawQueryCursorSessions.InvalidateSourceCursor(session, err)
			return nil, withRawQueryErrorResources(err, resourceIDs)
		}
	}

	catalog, err := rqs.catalogForQueryResources(queryCtx, resources, false)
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
	if err := rqs.ensureQueryConnectorAvailable(queryCtx, catalog); err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	if viewService != nil {
		if err := viewService.ValidateRawDSLCursorSource(queryCtx, resource, binding); err != nil {
			rawQueryCursorSessions.InvalidateSourceCursor(session, err)
			return nil, withRawQueryErrorResources(err, resourceIDs)
		}
	}
	if _, err := rqs.cs.PrepareCatalogForExecution(queryCtx, catalog); err != nil {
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
	session, err := query_control.NewQueryCursor(ctx, prepared.Catalog.ID, prepared.Paging, prepared.QueryTimeoutSec)
	if err != nil {
		return nil, err
	}
	session.QueryFormat = interfaces.QueryFormatDSL
	state := interfaces.CursorResourceState{}
	if prepared.ViewBinding != nil {
		session.ViewCursorBinding = prepared.ViewBinding
	} else {
		state.UpdateTime = prepared.Resource.UpdateTime
		state.Category = prepared.Resource.Category
	}
	resourceID := prepared.Resource.ID
	session.RequestedResourceIDs = []string{resourceID}
	session.ResourceStates[resourceID] = state
	session.CatalogUpdateTime = prepared.Catalog.UpdateTime
	session.ConnectorType = prepared.Catalog.ConnectorType
	session.Lock()
	defer session.Unlock()

	// 首屏读取也占用游标配额，避免并发打开过多 PIT。
	if err := rawQueryCursorSessions.RegisterQueryCursor(ctx, session); err != nil {
		return nil, err
	}
	reader, err := rqs.prepareOpenSearchConnector(queryCtx, prepared)
	if err != nil {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, err
	}
	if err := openRawDSLReadSession(queryCtx, session, prepared, reader); err != nil {
		_ = prepared.Conn.Close(queryCtx)
		rawQueryCursorSessions.Remove(session.ID)
		return nil, err
	}
	warnings := make([]string, 0, 1)
	if prepared.Warning != "" {
		warnings = append(warnings, prepared.Warning)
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

func (rqs *rawQueryService) prepareOpenSearchConnector(ctx context.Context, prepared *interfaces.PreparedDSLQuery) (_ interfaces.IndexReadSessionConnector, err error) {
	catalog := prepared.Catalog
	connector, err := rqs.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	defer func() {
		if err != nil && connector != nil {
			_ = connector.Close(ctx)
		}
	}()

	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("opensearch connector does not implement IndexConnector")
	}
	reader, ok := indexConnector.(interfaces.IndexReadSessionConnector)
	if prepared.Paging.Mode == interfaces.PagingModeCursor && !ok {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("DSL cursor paging requires point-in-time support")
	}
	if err := applyRawDSLViewFilter(ctx, prepared, indexConnector); err != nil {
		return nil, err
	}
	if err := indexConnector.Connect(ctx); err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	prepared.Conn = indexConnector
	return reader, nil
}

func openRawDSLReadSession(ctx context.Context, session *interfaces.CursorSession, prepared *interfaces.PreparedDSLQuery,
	reader interfaces.IndexReadSessionConnector) error {
	stream, err := reader.OpenRawIndexRead(ctx, prepared.Source, prepared.Query, time.Duration(session.KeepAliveSec)*time.Second)
	if err != nil {
		if prepared.ViewBinding != nil {
			return rawDSLViewExecutionError(ctx, err)
		}
		return sqlBuilderExecutionError(ctx, err)
	}
	session.ReadSession = stream
	session.ReadConnector = prepared.Conn
	session.ReadIndexName = prepared.Source.SourceIdentifier
	prepared.Conn = nil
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
	if _, err := rqs.prepareOpenSearchConnector(queryCtx, prepared); err != nil {
		return nil, err
	}
	return executePreparedDSLPage(queryCtx, prepared)
}

func executePreparedDSLPage(ctx context.Context, prepared *interfaces.PreparedDSLQuery) (*interfaces.ResourceDataQueryResult, error) {
	defer func() { _ = prepared.Conn.Close(ctx) }()

	queryMap := prepared.Query
	isAggregation := hasOpenSearchAggregation(queryMap)
	result, err := prepared.Conn.ExecuteRawQuery(ctx, prepared.Source, queryMap, prepared.AggregationOutputKeys)
	if err != nil {
		if prepared.ViewBinding != nil {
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
		start := min(prepared.Paging.Offset, len(result.Entries))
		end := len(result.Entries)
		if prepared.Paging.Limit > 0 {
			end = min(start+prepared.Paging.Limit, end)
		}
		result.Entries = result.Entries[start:end]
	}
	if prepared.ViewBinding != nil {
		result, err = projectRawDSLViewResult(ctx, prepared.ViewBinding, result)
		if err != nil {
			return nil, err
		}
		result.Warnings = nil
	}
	if prepared.Warning != "" {
		result.Warnings = append(result.Warnings, prepared.Warning)
	}
	if !prepared.NeedTotal {
		result.TotalCount = nil
	}
	return withExecutedResourceIDs(result, []string{prepared.Resource.ID}), nil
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

func applyRawDSLViewFilter(ctx context.Context, prepared *interfaces.PreparedDSLQuery,
	connector interfaces.IndexConnector) error {
	if prepared.FixedFilter == nil {
		return nil
	}
	fields, err := index.FieldMetadata(prepared.Source)
	if err != nil {
		return rawDSLViewExecutionError(ctx, err)
	}
	fixed, err := connector.ConvertFilterCondition(prepared.FixedFilter, prepared.Source.SchemaDefinition, fields)
	if err != nil || len(fixed) == 0 {
		return rawDSLViewFixedFilterError(ctx, err)
	}
	condition := map[string]any{"filter": []any{fixed}}
	if requested, ok := prepared.Query["query"]; ok {
		condition["must"] = []any{requested}
	}
	prepared.Query["query"] = map[string]any{"bool": condition}
	prepared.FixedFilter = nil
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
