// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package raw_query

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/mohae/deepcopy"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/binding"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
)

var (
	rqServiceOnce sync.Once
	rqService     interfaces.RawQueryService
)

var rawQueryCursorSessions = query_control.SharedCursorSessions()

type rawQueryService struct {
	cf interfaces.ConnectorFactory
	cs interfaces.CatalogService
	rs interfaces.ResourceService
	cl query_control.ConcurrencyLimiter
}

// NewRawQueryService creates SQL query services (singleton pattern)
func NewRawQueryService(appSetting *common.AppSetting) interfaces.RawQueryService {
	query_control.ConfigureCursorSessions(appSetting.QuerySetting.CursorMaxSessions, appSetting.QuerySetting.CursorMaxSessionsPerAccount)
	rqServiceOnce.Do(func() {
		rqService = &rawQueryService{
			cf: factory.NewConnectorFactory(appSetting),
			cs: catalog.NewCatalogService(appSetting),
			rs: resourcelogic.NewResourceService(appSetting, dataset.NewDatasetService(appSetting)),
			cl: query_control.QueryConcurrencyLimiter(appSetting.RateLimitingSetting.Concurrency),
		}
	})
	return rqService
}

// Execute executes SQL queries
func (rqs *rawQueryService) Execute(ctx context.Context, req *interfaces.RawQueryRequest) (resp *interfaces.ResourceDataQueryResult, err error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SQLQueryExecute")
	defer span.End()

	// Collect resource status alerts (deprecated hits) and attach them to the response on each successful return path.
	// Also write this to the log associated with the current span for later auditing.
	var warnings []string
	defer func() {
		if resp != nil && resp.Paging == nil {
			resp.Paging = &interfaces.PagingResponse{}
		}
		if len(warnings) == 0 {
			return
		}
		for _, w := range warnings {
			otellog.LogWarn(ctx, "Query hit deprecated resource: "+w)
		}
		if resp != nil {
			resp.Warnings = append(resp.Warnings, warnings...)
		}
	}()

	// Record the request parameters
	logger.Infof("RawQueryRequest - query_format: %s, paging_mode: %s, %s", req.QueryFormat, req.Paging.Mode, SafeQuerySummary(req.Query))

	// 1. Verify the request
	if err := rqs.validateRequest(ctx, req); err != nil {
		otellog.LogError(ctx, "Validate request failed", err)
		return nil, err
	}
	req.NormalizePaging()
	if req.IsContinuation() {
		return rqs.executeCursorContinuation(ctx, req)
	}
	switch req.QueryFormat {
	case interfaces.QueryFormatSQL:
		return rqs.executeInitialSQLQuery(ctx, req)
	case interfaces.QueryFormatDSL:
		var result *interfaces.ResourceDataQueryResult
		var err error
		if req.Paging.Mode == interfaces.PagingModeCursor {
			result, err = rqs.executeInitialOpenSearchCursor(ctx, req)
		} else {
			result, err = rqs.executeInitialDSLQuery(ctx, req)
		}
		if err != nil {
			if resourceID := queryResourceID(req.Query); resourceID != "" {
				err = withRawQueryErrorResources(err, []string{resourceID})
			}
		}
		return result, err
	}
	return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
		WithErrorDetails("unsupported raw query request")
}

func (rqs *rawQueryService) validateRequest(ctx context.Context, req *interfaces.RawQueryRequest) error {
	if err := req.ValidateContract(); err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(err.Error())
	}
	return nil
}

func (rqs *rawQueryService) executeInitialSQLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	prepared, err := rqs.prepareSQLQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}
	return rqs.executePreparedSQL(ctx, prepared, &interfaces.SQLExecutionRequest{
		Paging:          req.Paging,
		NeedTotal:       req.NeedTotal,
		QueryTimeoutSec: req.QueryTimeoutSec,
	})
}

func (rqs *rawQueryService) executeCursorContinuation(ctx context.Context,
	req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	session, err := rawQueryCursorSessions.Acquire(ctx, req.Paging.Cursor)
	if err == nil {
		defer rawQueryCursorSessions.Release(session)
	}
	if err := query_control.ValidateStructuredCursorBinding(ctx, session, "", err); err != nil {
		return nil, err
	}

	if err := rawQueryCursorSessions.ValidateCursorResourceBinding(ctx, session, "", 0); err != nil {
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}
	switch session.QueryFormat {
	case interfaces.QueryFormatSQL:
		return rqs.continueSQL(ctx, session)
	case interfaces.QueryFormatDSL:
		return rqs.continueOpenSearch(ctx, session)
	default:
		err := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("cursor has unsupported query format")
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}
}

func (rqs *rawQueryService) continueOpenSearch(ctx context.Context, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, session.QueryTimeoutSec)
	defer cancel()

	resources, warnings, err := rqs.queryResources(queryCtx, session.RequestedResourceIDs)
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}
	if len(resources) != 1 || !matchesOpenSearchCursorResource(session, resources[0]) {
		err := sqlBuilderCursorChanged(ctx)
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}

	resource := resources[0]
	catalog, err := rqs.catalogForQueryResources(queryCtx, resources)
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}
	if catalog.ID != session.CatalogID {
		if session.ReadSession != nil {
			rawQueryCursorSessions.Remove(session.ID)
		}
		return nil, withRawQueryErrorResources(cursorCatalogChanged(ctx), session.RequestedResourceIDs)
	}
	if session.ReadSession != nil && (catalog.UpdateTime != session.CatalogUpdateTime || catalog.ConnectorType != session.ConnectorType) {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(sqlBuilderCursorChanged(ctx), session.RequestedResourceIDs)
	}
	result, err := rqs.executeOpenSearchCursorPage(queryCtx, session, catalog, resource, warnings)
	return result, withRawQueryErrorResources(err, session.RequestedResourceIDs)
}

// prepareSQLQuery is the shared SQL preparation pipeline for both single and
// cursor execution. SQL uses the shared parser and the Catalog selects the renderer.
func (rqs *rawQueryService) prepareSQLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*preparedSQLQuery, error) {
	var parsed *sb.SelectBuilder
	if builder, ok := req.Query.(*sb.SelectBuilder); ok {
		// 字段绑定和视图展开会原地改写树；每次执行和游标各自持有一份。
		parsed = deepcopy.Copy(builder).(*sb.SelectBuilder)
	} else {
		var err error
		parsed, err = compiler.ParseSQL(req.Query.(string))
		if err != nil {
			return nil, sqlBuilderQueryInvalid(ctx, err.Error())
		}
	}
	var resourceIDs []string
	seen := make(map[string]bool)
	for _, table := range sqlBuilderTables(parsed) {
		if !seen[table.ResourceID] {
			resourceIDs = append(resourceIDs, table.ResourceID)
			seen[table.ResourceID] = true
		}
	}
	if len(resourceIDs) == 0 {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("at least one resource_id is required for SQL queries")
	}
	resources, warnings, err := rqs.queryResources(ctx, resourceIDs)
	if err != nil {
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	for _, resource := range resources {
		if resource.Category == interfaces.ResourceCategoryLogicalView {
			prepared, err := rqs.prepareExtendedSQLBuilder(ctx, parsed, resourceIDs, resources, warnings)
			return prepared, withRawQueryErrorResources(err, resourceIDs)
		}
	}
	catalog, err := rqs.catalogForQueryResources(ctx, resources)
	if err != nil {
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	prepared, err := rqs.prepareSQLBuilder(ctx, parsed, catalog, resourceIDs, warnings)
	return prepared, withRawQueryErrorResources(err, resourceIDs)
}

func matchesOpenSearchCursorResource(session *interfaces.CursorSession, resource *interfaces.Resource) bool {
	state, exists := session.ResourceStates[resource.ID]
	return exists && resource.SourceIdentifier == session.ReadIndexName &&
		resource.UpdateTime == state.UpdateTime && resource.Category == state.Category
}

func (rqs *rawQueryService) executeInitialOpenSearchCursor(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	query, resource, catalog, warning, err := rqs.prepareOpenSearchCursorQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}
	if hasOpenSearchAggregation(query) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("cursor paging does not support OpenSearch aggregation queries")
	}
	session, err := query_control.NewQueryCursor(ctx, catalog.ID, req.Paging, req.QueryTimeoutSec)
	if err != nil {
		return nil, err
	}
	session.QueryFormat = interfaces.QueryFormatDSL
	session.RequestedResourceIDs = []string{resource.ID}
	session.ResourceStates[resource.ID] = interfaces.CursorResourceState{UpdateTime: resource.UpdateTime, Category: resource.Category}
	session.OpenSearchQuery = query
	session.ReadIndexName = resource.SourceIdentifier
	session.CatalogUpdateTime = catalog.UpdateTime
	session.ConnectorType = catalog.ConnectorType
	session.PageOffset = req.Paging.Offset
	session.NeedTotal = req.NeedTotal
	session.Lock()
	defer session.Unlock()
	if err := rawQueryCursorSessions.RegisterQueryCursor(ctx, session); err != nil {
		return nil, err
	}
	warnings := make([]string, 0, 1)
	if warning != "" {
		warnings = append(warnings, warning)
	}
	result, err := rqs.executeOpenSearchCursorPage(queryCtx, session, catalog, resource, warnings)
	if err != nil {
		rawQueryCursorSessions.Remove(session.ID)
	}
	return result, err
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

func (rqs *rawQueryService) prepareOpenSearchCursorQuery(ctx context.Context, req *interfaces.RawQueryRequest) (map[string]any, *interfaces.Resource, *interfaces.Catalog, string, error) {
	queryMap := req.Query.(map[string]any)
	resourceID := queryResourceID(queryMap)
	if resourceID == "" {
		return nil, nil, nil, "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("resource_id is required for DSL queries")
	}
	if sort, ok := queryMap["sort"].([]any); !ok || len(sort) == 0 {
		return nil, nil, nil, "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("sort is required for OpenSearch cursor paging")
	}

	resource, err := rqs.resourceForQuery(ctx, resourceID)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if resource == nil {
		return nil, nil, nil, "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound).
			WithErrorDetails(fmt.Sprintf("resource %s not found", resourceID))
	}
	warning, err := resourcelogic.EnsureResourceQueryable(ctx, resource)
	if err != nil {
		return nil, nil, nil, "", err
	}
	// Resource query permission was checked above. The Catalog is loaded
	// solely for query execution, so it must not impose catalog:view_detail.
	catalog, err := rqs.cs.InternalGetByID(ctx, resource.CatalogID, true)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if catalog == nil {
		return nil, nil, nil, "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_CatalogNotFound).
			WithErrorDetails(fmt.Sprintf("catalog %s not found", resource.CatalogID))
	}
	if err := ensureCatalogEnabled(ctx, catalog); err != nil {
		return nil, nil, nil, "", err
	}
	if catalog.ConnectorType != "opensearch" {
		return nil, nil, nil, "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("DSL input requires an opensearch catalog, got: %s", catalog.ConnectorType))
	}

	prepared := make(map[string]any, len(queryMap))
	for key, value := range queryMap {
		if key != "resource_id" && key != "size" && key != "from" && key != "search_after" && key != "track_total_hits" {
			prepared[key] = value
		}
	}
	prepared["size"] = req.Paging.Limit
	if req.NeedTotal {
		// Exact hit counts are only required when the caller asks for one.
		prepared["track_total_hits"] = true
	}
	if req.Paging.Offset > 0 {
		prepared["from"] = req.Paging.Offset
	}
	return prepared, resource, catalog, warning, nil
}

func (rqs *rawQueryService) executeOpenSearchCursorPage(ctx context.Context, session *interfaces.CursorSession,
	catalog *interfaces.Catalog, resource *interfaces.Resource, warnings []string) (*interfaces.ResourceDataQueryResult, error) {
	if session.ReadSession != nil {
		return readOpenSearchCursorPage(ctx, session, warnings)
	}
	query := make(map[string]any, len(session.OpenSearchQuery)+1)
	for key, value := range session.OpenSearchQuery {
		query[key] = value
	}
	if len(session.SearchAfter) > 0 {
		delete(query, "from")
		query["search_after"] = session.SearchAfter
	}
	if session.NeedTotal && session.TotalCount != nil {
		delete(query, "track_total_hits")
	}
	pageCtx := ctx
	if session.QueryTimeoutSec > 0 {
		var cancel context.CancelFunc
		pageCtx, cancel = context.WithTimeout(ctx, time.Duration(session.QueryTimeoutSec)*time.Second)
		defer cancel()
	}

	connector, err := rqs.cf.CreateConnectorInstance(pageCtx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	retained := false
	defer func() {
		if !retained {
			_ = connector.Close(pageCtx)
		}
	}()

	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("opensearch connector does not implement IndexConnector")
	}

	if err := indexConnector.Connect(pageCtx); err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	if reader, ok := indexConnector.(interfaces.IndexReadSessionConnector); ok {
		stream, err := reader.OpenRawIndexRead(pageCtx, resource, query, time.Duration(session.KeepAliveSec)*time.Second)
		if err != nil {
			return nil, sqlBuilderExecutionError(ctx, err)
		}
		session.ReadSession = stream
		session.ReadConnector = connector
		retained = true
		return readOpenSearchCursorPage(pageCtx, session, warnings)
	}

	result, err := indexConnector.ExecuteRawQuery(pageCtx, resource, query)
	if err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("query execution failed")
	}
	if session.NeedTotal && session.TotalCount == nil {
		session.TotalCount = result.TotalCount
	}

	hasNext := false
	if session.NeedTotal {
		// Real OpenSearch responses provide an exact total on the first page.
		// Retain the fallback for connector implementations that omit it.
		hasMoreResults := session.TotalCount == nil ||
			int64(session.PageOffset+len(result.Entries)) < *session.TotalCount
		hasNext = len(result.Entries) == session.PageLimit && hasMoreResults && len(result.SearchAfter) > 0
	} else {
		// Without an exact total, a full page may be the final page. Preserve
		// the cursor and let one final empty request close that exact-multiple
		// case; this keeps size within OpenSearch's result-window limit.
		hasNext = len(result.Entries) == session.PageLimit && len(result.SearchAfter) > 0
	}
	if hasNext {
		session.SearchAfter = append([]any(nil), result.SearchAfter...)
		session.PageOffset += len(result.Entries)
		result.Paging = rawQueryCursorSessions.ExtendCursor(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.Finish(session.ID)
	}
	result.IsSorted = true
	result.TotalCount = session.TotalCount
	result.Warnings = append(result.Warnings, warnings...)
	return withExecutedResourceIDs(result, session.RequestedResourceIDs), nil
}

func readOpenSearchCursorPage(ctx context.Context, session *interfaces.CursorSession, warnings []string) (*interfaces.ResourceDataQueryResult, error) {
	page, err := rawQueryCursorSessions.ReadSourcePage(ctx, session)
	if err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}
	result := &interfaces.ResourceDataQueryResult{
		Entries:    page.Entries,
		Columns:    page.Columns,
		TotalCount: page.TotalCount,
		Warnings:   warnings,
		IsSorted:   true,
	}
	if page.HasMore {
		result.Paging = rawQueryCursorSessions.ExtendCursor(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.Finish(session.ID)
	}
	return withExecutedResourceIDs(result, session.RequestedResourceIDs), nil
}

func (rqs *rawQueryService) executeInitialDSLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	requestQuery := req.Query.(map[string]any)
	queryMap := make(map[string]any, len(requestQuery)+2)
	for key, value := range requestQuery {
		// Paging and total-count behavior are controlled by the API contract.
		if key != "search_after" && key != "track_total_hits" {
			queryMap[key] = value
		}
	}
	isAggregation := hasOpenSearchAggregation(queryMap)
	if isAggregation {
		// Aggregations are expanded into row-oriented entries. Document paging
		// must not rewrite the aggregation into a hit query.
		queryMap["size"] = 0
		delete(queryMap, "from")
	} else {
		queryMap["size"] = req.Paging.Limit
		queryMap["from"] = req.Paging.Offset
	}
	if req.NeedTotal {
		queryMap["track_total_hits"] = true
	}
	resourceID, _ := queryMap["resource_id"].(string)
	if resourceID == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("resource_id is required for DSL queries")
	}

	resource, err := rqs.resourceForQuery(queryCtx, resourceID)
	if err != nil {
		return nil, err
	}
	if resource == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound).
			WithErrorDetails(fmt.Sprintf("resource %s not found", resourceID))
	}
	warning, err := resourcelogic.EnsureResourceQueryable(queryCtx, resource)
	if err != nil {
		return nil, err
	}

	// Resource query permission was checked above. The Catalog is loaded
	// solely for query execution, so it must not impose catalog:view_detail.
	catalog, err := rqs.cs.InternalGetByID(queryCtx, resource.CatalogID, true)
	if err != nil {
		return nil, err
	}
	if catalog == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_CatalogNotFound).
			WithErrorDetails(fmt.Sprintf("catalog %s not found", resource.CatalogID))
	}
	if err := ensureCatalogEnabled(queryCtx, catalog); err != nil {
		return nil, err
	}
	if catalog.ConnectorType != "opensearch" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("DSL input requires an opensearch catalog, got: %s", catalog.ConnectorType))
	}

	delete(queryMap, "resource_id")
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
	if err := indexConnector.Connect(queryCtx); err != nil {
		return nil, connectorInitializationError(ctx, err)
	}

	result, err := indexConnector.ExecuteRawQuery(queryCtx, resource, queryMap)
	if err != nil {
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
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	if !req.NeedTotal {
		result.TotalCount = nil
	}
	return withExecutedResourceIDs(result, []string{resourceID}), nil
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

func withExecutedResourceIDs(result *interfaces.ResourceDataQueryResult, resourceIDs []string) *interfaces.ResourceDataQueryResult {
	if result == nil {
		return nil
	}
	result.ResourceIDs = append([]string(nil), resourceIDs...)
	return result
}

func queryExecutionContext(ctx context.Context, queryTimeoutSec int) (context.Context, context.CancelFunc) {
	if queryTimeoutSec <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(queryTimeoutSec)*time.Second)
}

func (rqs *rawQueryService) resourceForQuery(ctx context.Context, resourceID string) (*interfaces.Resource, error) {
	if err := rqs.rs.CheckResourcePermission(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, err
	}
	return rqs.rs.InternalGetByID(ctx, nil, resourceID)
}

// prepareSQLBuilder 复用已授权的资源集，补齐源端标识及字段名；SQL 生成由目标连接器负责。
func (rqs *rawQueryService) prepareSQLBuilder(ctx context.Context, query *sb.SelectBuilder, catalog *interfaces.Catalog,
	ids []string, warnings []string) (*preparedSQLQuery, error) {
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	resources := make(map[string]*interfaces.Resource)
	states := make(map[string]interfaces.CursorResourceState)
	for _, table := range sqlBuilderTables(query) {
		resource := resources[table.ResourceID]
		if resource == nil {
			var err error
			resource, err = rqs.rs.InternalGetByID(ctx, nil, table.ResourceID)
			if err != nil {
				return nil, err
			}
			if resource == nil {
				return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound)
			}
			if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
				return nil, sqlBuilderQueryForbidden(ctx)
			}
			if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
				return nil, err
			}
			if resource.Category != interfaces.ResourceCategoryTable {
				return nil, sqlBuilderQueryInvalid(ctx, "SQL queries currently only support physical table resources")
			}
			if resource.CatalogID != catalog.ID {
				return nil, sqlBuilderCursorChanged(ctx)
			}
			resources[table.ResourceID] = resource
			states[table.ResourceID] = interfaces.CursorResourceState{
				UpdateTime: resource.UpdateTime,
				Category:   resource.Category,
			}
		}
		bindSQLTableMetadata(table, resource)
	}
	if err := binding.BindColumns(query, resources); err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	return &preparedSQLQuery{
		catalogID:      catalog.ID,
		catalog:        catalog,
		resourceIDs:    ids,
		warnings:       warnings,
		builder:        query,
		resourceStates: states,
		publicColumns:  publicSQLColumns(resources),
	}, nil
}

// prepareExtendedSQLBuilder 将业务来源准备交给可选扩展，执行器只绑定其声明的物理来源。
func (rqs *rawQueryService) prepareExtendedSQLBuilder(ctx context.Context, query *sb.SelectBuilder, ids []string, direct []*interfaces.Resource, warnings []string) (*preparedSQLQuery, error) {
	declared := make(map[string]*interfaces.Resource, len(direct))
	for _, resource := range direct {
		if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return nil, sqlBuilderQueryForbidden(ctx)
		}
		switch resource.Category {
		case interfaces.ResourceCategoryTable:
			declared[resource.ID] = resource
		case interfaces.ResourceCategoryLogicalView:
		default:
			return nil, sqlBuilderQueryInvalid(ctx, "unsupported SQL resource category").
				WithMetadata(map[string]any{"reason": unsupportedViewSQLSource})
		}
	}
	preparer := resourcelogic.GetLogicalViewService()
	if preparer == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "logical View SQL query preparation is unavailable")
	}
	// 普通来源元数据先提供给扩展，用于其公开字段与跨关系作用域校验。
	for _, table := range sqlBuilderTables(query) {
		if resource := declared[table.ResourceID]; resource != nil {
			bindSQLTableMetadata(table, resource)
		}
	}
	prepared, err := preparer.PrepareQuerySources(ctx, interfaces.QueryFormatSQL, query, direct)
	if err != nil {
		// 扩展负责参数诊断的脱敏；保留公开字段及原因，其他来源故障仍统一脱敏。
		var failure *httperrors.HTTPError
		if errors.As(err, &failure) && failure.HTTPCode == http.StatusBadRequest {
			return nil, failure
		}
		return nil, sqlSourceReadError(ctx, err)
	}
	if prepared == nil || prepared.SQLBinding == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension returned invalid query metadata")
	}
	return rqs.prepareSQLWithBoundSources(ctx, query, ids, declared,
		prepared.Sources, warnings, prepared.SQLBinding, true)
}
