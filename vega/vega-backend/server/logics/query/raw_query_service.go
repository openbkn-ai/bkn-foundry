// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package query

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/binding"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
)

const rawQueryTotalCountColumn = "_raw_query_total_count"

var (
	rqServiceOnce sync.Once
	rqService     interfaces.RawQueryService
)

type rawQueryService struct {
	cf interfaces.ConnectorFactory
	cs interfaces.CatalogService
	rs interfaces.ResourceService
}

type preparedSQLQuery struct {
	catalog          *interfaces.Catalog
	resourceIDs      []string
	builder          *sb.SelectBuilder
	resourceVersions map[string]int64
	warnings         []string
	sourceValidator  interfaces.SQLQueryCursorValidator
	// publicColumns maps a physical column name to its public field name; ambiguous names map to "".
	publicColumns map[string]string
}

// nameUnknownColumn fills the public name of an unknown column reported by the source driver.
// The physical name is only echoed through a public field name; unmapped names are omitted.
func nameUnknownColumn(err error, publicColumns map[string]string) {
	var invalid *interfaces.SourceQueryInvalidParameterError
	if errors.As(err, &invalid) && invalid.Column == "" && invalid.DriverColumn != "" {
		invalid.Column = publicColumns[invalid.DriverColumn]
	}
}

type rawSQLBuildOptions struct {
	offset int
	limit  int
	count  bool
	// publicColumns maps physical column names to public field names for unknown-column errors.
	publicColumns map[string]string
}

func connectorInitializationError(ctx context.Context, err error) error {
	if errors.Is(err, factory.ErrConnectorEntitlementDenied) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).WithErrorDetails(err.Error())
	}
	if errors.Is(err, factory.ErrConnectorDisabled) {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled).WithErrorDetails(err.Error())
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
		WithErrorDetails("connector initialization failed")
}

// NewRawQueryService creates SQL query services (singleton pattern)
func NewRawQueryService(appSetting *common.AppSetting) interfaces.RawQueryService {
	ConfigureCursorSessions(appSetting.QuerySetting.CursorMaxSessions, appSetting.QuerySetting.CursorMaxSessionsPerAccount)
	rqServiceOnce.Do(func() {
		rqService = &rawQueryService{
			cf: factory.NewConnectorFactory(appSetting),
			cs: catalog.NewCatalogService(appSetting),
			rs: resourcelogic.NewResourceService(appSetting, dataset.NewDatasetService(appSetting)),
		}
	})
	return rqService
}

// Execute executes SQL queries
func (rqs *rawQueryService) Execute(ctx context.Context, req *interfaces.RawQueryRequest) (resp *interfaces.RawQueryResponse, err error) {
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
		if req.Paging.Mode == interfaces.PagingModeCursor {
			return rqs.executeInitialSQLCursor(ctx, req)
		}
		return rqs.executeInitialSQLQuery(ctx, req)
	case interfaces.QueryFormatDSL:
		var result *interfaces.RawQueryResponse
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

func (rqs *rawQueryService) executeInitialSQLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()

	prepared, err := rqs.prepareSQLQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}

	var totalCount int64
	if req.NeedTotal {
		var counted *interfaces.RawQueryResponse
		counted, err = rqs.executeSQLBuilder(ctx, prepared.catalog,
			prepared.builder, &rawSQLBuildOptions{count: true, publicColumns: prepared.publicColumns}, req.QueryTimeoutSec)
		if err == nil {
			totalCount, err = rawQueryTotalCount(counted)
		}
		if err != nil {
			return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
		}
	}
	options := &rawSQLBuildOptions{offset: req.Paging.Offset, limit: req.Paging.Limit, publicColumns: prepared.publicColumns}
	result, err := rqs.executeSQLBuilder(ctx, prepared.catalog, prepared.builder, options, req.QueryTimeoutSec)
	if err != nil {
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}
	if req.NeedTotal {
		result.TotalCount = &totalCount
	} else {
		result.TotalCount = nil
	}
	result.Warnings = append(result.Warnings, prepared.warnings...)
	return withExecutedResourceIDs(result, prepared.resourceIDs), nil
}

func (rqs *rawQueryService) executeInitialSQLCursor(ctx context.Context,
	req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	queryCtx, cancel := queryExecutionContext(ctx, req.QueryTimeoutSec)
	defer cancel()
	prepared, err := rqs.prepareSQLQuery(queryCtx, req)
	if err != nil {
		return nil, err
	}
	session, err := rawQueryCursorSessions.create(
		cursorOwner(ctx),
		prepared.catalog.ID,
		prepared.resourceIDs,
		req.Paging.Limit,
		req.Paging.KeepAliveSec,
		req.QueryTimeoutSec,
	)
	if err != nil {
		return nil, withRawQueryErrorResources(cursorSessionCreateError(ctx, err), prepared.resourceIDs)
	}
	session.Lock()
	defer session.Unlock()
	session.SQLQuery = prepared.builder
	session.SQLResourceVersions = prepared.resourceVersions
	session.SQLSourceValidator = prepared.sourceValidator
	session.CatalogUpdateTime = prepared.catalog.UpdateTime
	session.ConnectorType = prepared.catalog.ConnectorType
	session.PageOffset = req.Paging.Offset
	session.NeedTotal = req.NeedTotal
	bindCursorResource(session, req)

	if err := rqs.openSQLBuilderCursor(ctx, session, prepared.catalog); err != nil {
		rawQueryCursorSessions.remove(session.ID)
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}
	result, err := rqs.executeSQLCursorPage(ctx, session, prepared.warnings)
	if err != nil {
		// The client has not received this token, so it cannot retry this
		// session. Do not retain it until idle expiry.
		rawQueryCursorSessions.remove(session.ID)
	}
	return result, withRawQueryErrorResources(err, prepared.resourceIDs)
}

func (rqs *rawQueryService) executeCursorContinuation(ctx context.Context,
	req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	session, err := rawQueryCursorSessions.acquireForOwner(req.Paging.Cursor, cursorOwner(ctx), "")
	if errors.Is(err, errCursorSessionForbidden) {
		return nil, cursorOwnerMismatch(ctx)
	}
	if errors.Is(err, errCursorSessionBusy) {
		return nil, cursorInUseError(ctx)
	}
	if err != nil {
		return nil, cursorNotFoundError(ctx)
	}
	defer rawQueryCursorSessions.release(session)
	if err := validateCursorResourceBinding(ctx, session, req); err != nil {
		return nil, withRawQueryErrorResources(err, session.ResourceIDs)
	}
	queryCtx, cancel := queryExecutionContext(ctx, session.QueryTimeoutSec)
	defer cancel()
	var catalog *interfaces.Catalog
	var resource *interfaces.Resource
	var warnings []string
	if session.QueryFormat == interfaces.QueryFormatSQL && session.SQLSourceValidator != nil {
		catalog, warnings, err = rqs.prepareSQLCursorSources(queryCtx, session)
	} else if session.QueryFormat == interfaces.QueryFormatDSL {
		var resources []*interfaces.Resource
		resources, warnings, err = rqs.queryResources(queryCtx, session.ResourceIDs)
		if err == nil {
			if len(resources) != 1 || resources[0].SourceIdentifier != session.OpenSearchIndex ||
				resources[0].UpdateTime != session.ReadResourceUpdateTime {
				err = sqlBuilderCursorChanged(ctx)
			} else {
				resource = resources[0]
				catalog, err = rqs.catalogForQueryResources(queryCtx, resources)
			}
		}
	} else {
		catalog, warnings, err = rqs.checkSameDataSource(queryCtx, session.ResourceIDs)
	}
	if err != nil {
		invalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, session.ResourceIDs)
	}
	if catalog.ID != session.CatalogID {
		if session.QueryFormat == interfaces.QueryFormatSQL || session.ReadSession != nil {
			rawQueryCursorSessions.remove(session.ID)
		}
		err := httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("cursor catalog changed")
		return nil, withRawQueryErrorResources(err, session.ResourceIDs)
	}
	if session.QueryFormat == interfaces.QueryFormatSQL {
		if err := rqs.validateSQLBuilderCursor(queryCtx, session, catalog); err != nil {
			invalidateSourceCursor(session, err)
			return nil, withRawQueryErrorResources(err, session.ResourceIDs)
		}
	}
	var result *interfaces.RawQueryResponse
	switch session.QueryFormat {
	case interfaces.QueryFormatSQL:
		result, err = rqs.executeSQLCursorPage(queryCtx, session, warnings)
	case interfaces.QueryFormatDSL:
		if session.ReadSession != nil && (catalog.UpdateTime != session.CatalogUpdateTime || catalog.ConnectorType != session.ConnectorType) {
			rawQueryCursorSessions.remove(session.ID)
			return nil, withRawQueryErrorResources(sqlBuilderCursorChanged(ctx), session.ResourceIDs)
		}
		result, err = rqs.executeOpenSearchCursorPage(queryCtx, session, catalog, resource, warnings)
	default:
		err = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("cursor has unsupported query format")
	}
	return result, withRawQueryErrorResources(err, session.ResourceIDs)
}

func (rqs *rawQueryService) prepareSQLCursorSources(ctx context.Context, session *interfaces.CursorSession) (*interfaces.Catalog, []string, error) {
	direct, warnings, err := rqs.queryResources(ctx, session.ResourceIDs)
	if err != nil {
		return nil, nil, err
	}
	if err := session.SQLSourceValidator.ValidateSQLCursor(ctx, direct); err != nil {
		return nil, nil, sqlSourceReadError(ctx, err)
	}
	catalog, err := rqs.cs.InternalGetByID(ctx, session.CatalogID, true)
	if err != nil {
		return nil, nil, sqlSourceReadError(ctx, err)
	}
	if catalog == nil {
		return nil, nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_CatalogNotFound).
			WithErrorDetails("query source catalog is unavailable")
	}
	if err := ensureCatalogEnabled(ctx, catalog); err != nil {
		return nil, nil, sqlSourceReadError(ctx, err)
	}
	availability := interfaces.ConnectorAvailability{}
	if rqs.cf != nil {
		availability = rqs.cf.GetConnectorAvailability(catalog.ConnectorType)
	}
	if !availability.Available {
		return nil, nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).
			WithErrorDetails("source connector is unavailable for the current edition")
	}
	if !availability.Enabled {
		return nil, nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled)
	}
	return catalog, warnings, nil
}

// prepareSQLQuery is the shared SQL preparation pipeline for both single and
// cursor execution. SQL uses the shared parser and the Catalog selects the renderer.
func (rqs *rawQueryService) prepareSQLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*preparedSQLQuery, error) {
	parsed, err := compiler.ParseSQL(req.Query.(string))
	if err != nil {
		return nil, sqlBuilderQueryInvalid(ctx, err.Error())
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

func (rqs *rawQueryService) executeSQLCursorPage(ctx context.Context, session *interfaces.CursorSession,
	warnings []string) (*interfaces.RawQueryResponse, error) {
	if session.PageOffset > math.MaxInt-session.PageLimit {
		rawQueryCursorSessions.remove(session.ID)
		return nil, sqlBuilderQueryInvalid(ctx, "cursor paging offset exceeds the supported range")
	}

	page, err := readSourceCursorPage(context.WithoutCancel(ctx), session)
	if err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	result := &interfaces.RawQueryResponse{
		Columns:  page.Columns,
		Entries:  page.Entries,
		Warnings: warnings,
	}
	if page.TotalCount != nil {
		session.TotalCount = page.TotalCount
	}
	if page.HasMore {
		session.PageOffset += session.PageLimit
		rawQueryCursorSessions.markPageSuccess(session)
		result.Paging = cursorPagingResponse(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.closeSession(session.ID)
	}
	result.TotalCount = session.TotalCount
	return withExecutedResourceIDs(result, session.ResourceIDs), nil
}

func (rqs *rawQueryService) executeInitialOpenSearchCursor(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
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
	session, err := rawQueryCursorSessions.create(
		cursorOwner(ctx), catalog.ID, []string{queryResourceID(req.Query)}, req.Paging.Limit, req.Paging.KeepAliveSec, req.QueryTimeoutSec,
	)
	if err != nil {
		return nil, cursorSessionCreateError(ctx, err)
	}
	session.QueryFormat = interfaces.QueryFormatDSL
	bindCursorResource(session, req)
	session.OpenSearchQuery = query
	session.OpenSearchIndex = resource.SourceIdentifier
	session.ReadResourceUpdateTime = resource.UpdateTime
	session.CatalogUpdateTime = catalog.UpdateTime
	session.ConnectorType = catalog.ConnectorType
	session.PageOffset = req.Paging.Offset
	session.NeedTotal = req.NeedTotal
	session.Lock()
	defer session.Unlock()
	warnings := make([]string, 0, 1)
	if warning != "" {
		warnings = append(warnings, warning)
	}
	result, err := rqs.executeOpenSearchCursorPage(queryCtx, session, catalog, resource, warnings)
	if err != nil {
		rawQueryCursorSessions.remove(session.ID)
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

func cursorSessionCreateError(ctx context.Context, err error) error {
	if errors.Is(err, errCursorAccountLimitReached) {
		return httperrors.NewHTTPError(ctx, http.StatusTooManyRequests, verrors.VegaBackend_Query_CursorSessionLimitExceeded).
			WithErrorDetails("per-account cursor session limit reached")
	}
	if errors.Is(err, errCursorSessionLimitReached) {
		return httperrors.NewHTTPError(ctx, http.StatusTooManyRequests, verrors.VegaBackend_Query_CursorSessionLimitExceeded).
			WithErrorDetails("global cursor session limit reached")
	}
	return err
}

func bindCursorResource(session *interfaces.CursorSession, req *interfaces.RawQueryRequest) {
	if req == nil || req.ResourceDataResourceID == "" {
		return
	}
	session.ResourceDataResourceID = req.ResourceDataResourceID
	session.ResourceDataUpdateTime = req.ResourceDataUpdateTime
}

func validateCursorResourceBinding(ctx context.Context, session *interfaces.CursorSession,
	req *interfaces.RawQueryRequest) error {
	if session.ResourceDataResourceID == "" {
		if req != nil && req.ResourceDataResourceID != "" {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
				WithErrorDetails("raw query cursor cannot be used for resource data paging")
		}
		return nil
	}
	if req == nil || req.ResourceDataResourceID != session.ResourceDataResourceID {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
			WithErrorDetails("cursor does not belong to the current resource")
	}
	if req.ResourceDataUpdateTime != session.ResourceDataUpdateTime {
		rawQueryCursorSessions.closeSession(session.ID)
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
			WithErrorDetails("resource changed after cursor creation")
	}
	return nil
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
	catalog *interfaces.Catalog, resource *interfaces.Resource, warnings []string) (*interfaces.RawQueryResponse, error) {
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
		rawQueryCursorSessions.markPageSuccess(session)
		result.Paging = cursorPagingResponse(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.closeSession(session.ID)
	}
	result.TotalCount = session.TotalCount
	result.Warnings = append(result.Warnings, warnings...)
	return withExecutedResourceIDs(result, session.ResourceIDs), nil
}

func readOpenSearchCursorPage(ctx context.Context, session *interfaces.CursorSession, warnings []string) (*interfaces.RawQueryResponse, error) {
	page, err := readSourceCursorPage(ctx, session)
	if err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}
	result := &interfaces.RawQueryResponse{
		Entries:    page.Entries,
		Columns:    page.Columns,
		TotalCount: page.TotalCount,
		Warnings:   warnings,
	}
	if page.HasMore {
		rawQueryCursorSessions.markPageSuccess(session)
		result.Paging = cursorPagingResponse(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.closeSession(session.ID)
	}
	return withExecutedResourceIDs(result, session.ResourceIDs), nil
}

func (rqs *rawQueryService) executeInitialDSLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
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

func withExecutedResourceIDs(result *interfaces.RawQueryResponse, resourceIDs []string) *interfaces.RawQueryResponse {
	if result == nil {
		return nil
	}
	result.ResourceIDs = append([]string(nil), resourceIDs...)
	return result
}

type rawQueryResourceError struct {
	err         error
	resourceIDs []string
}

func (e *rawQueryResourceError) Error() string { return e.err.Error() }
func (e *rawQueryResourceError) Unwrap() error { return e.err }

func withRawQueryErrorResources(err error, resourceIDs []string) error {
	if err == nil || len(resourceIDs) == 0 {
		return err
	}
	return &rawQueryResourceError{err: err, resourceIDs: append([]string(nil), resourceIDs...)}
}

// RawQueryErrorResourceIDs returns the targets resolved before the query failed.
func RawQueryErrorResourceIDs(err error) []string {
	var target *rawQueryResourceError
	if errors.As(err, &target) {
		return target.resourceIDs
	}
	return nil
}

func queryExecutionContext(ctx context.Context, queryTimeoutSec int) (context.Context, context.CancelFunc) {
	if queryTimeoutSec <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(queryTimeoutSec)*time.Second)
}

func rawQueryTotalCount(result *interfaces.RawQueryResponse) (int64, error) {
	if result == nil || len(result.Entries) != 1 {
		return 0, fmt.Errorf("count query returned an invalid result")
	}
	value, ok := result.Entries[0][rawQueryTotalCountColumn]
	if !ok {
		return 0, fmt.Errorf("count query did not return %s", rawQueryTotalCountColumn)
	}
	if count, ok := common.NumberAsInt64(value); ok {
		if count < 0 {
			return 0, fmt.Errorf("count query returned an invalid number")
		}
		return count, nil
	}
	switch v := value.(type) {
	case string:
		count, err := strconv.ParseInt(v, 10, 64)
		if err != nil || count < 0 {
			return 0, fmt.Errorf("count query returned an invalid number")
		}
		return count, nil
	default:
		return 0, fmt.Errorf("count query returned an unsupported value")
	}
}

// checkSameDataSource verifies that all resource IDs belong to one catalog and are queryable.
// It returns the catalog, warnings for deprecated resources, and any validation error.
func (rqs *rawQueryService) checkSameDataSource(ctx context.Context, resourceIDs []string) (*interfaces.Catalog, []string, error) {
	resources, warnings, err := rqs.queryResources(ctx, resourceIDs)
	if err != nil {
		return nil, nil, err
	}
	catalog, err := rqs.catalogForQueryResources(ctx, resources)
	if err != nil {
		return nil, nil, err
	}
	return catalog, warnings, nil
}

func (rqs *rawQueryService) queryResources(ctx context.Context, resourceIDs []string) ([]*interfaces.Resource, []string, error) {
	if len(resourceIDs) == 0 {
		return nil, nil, fmt.Errorf("no resource ids provided")
	}

	for _, resourceID := range resourceIDs {
		if err := rqs.rs.CheckResourcePermission(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
			return nil, nil, err
		}
	}
	resourcesByID, err := rqs.rs.InternalGetByIDs(ctx, resourceIDs)
	if err != nil {
		return nil, nil, err
	}
	resources := make([]*interfaces.Resource, 0, len(resourceIDs))
	for _, resourceID := range resourceIDs {
		if resource, ok := resourcesByID[resourceID]; ok {
			resources = append(resources, resource)
		}
	}
	if len(resources) != len(resourceIDs) {
		resourceMap := make(map[string]bool)
		for _, r := range resources {
			resourceMap[r.ID] = true
		}
		for _, id := range resourceIDs {
			if !resourceMap[id] {
				return nil, nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound).
					WithErrorDetails(fmt.Sprintf("resource %s not found", id))
			}
		}
	}

	// Disabled or stale resources are rejected; deprecated resources produce warnings.
	warnings, err := resourcelogic.EnsureResourcesQueryable(ctx, resources)
	if err != nil {
		return nil, nil, err
	}

	return resources, warnings, nil
}

func (rqs *rawQueryService) catalogForQueryResources(ctx context.Context, resources []*interfaces.Resource) (*interfaces.Catalog, error) {
	// Verify that every resource belongs to the same catalog.
	catalogIDs := make(map[string]bool)
	for _, r := range resources {
		catalogIDs[r.CatalogID] = true
	}
	if len(catalogIDs) > 1 {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "VegaBackend.Validation.Detail.MultiCatalogJoinNotSupported", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_MultiCatalogNotSupported).
			WithErrorDetails(localizedText)
	}

	// Load the catalog.
	var catalogID string
	for id := range catalogIDs {
		catalogID = id
		break
	}

	// checkSameDataSource has already resolved every referenced Resource through
	// its PEP. This internal load retains lifecycle checks below without turning
	// a Resource query into a public Catalog detail request.
	catalog, err := rqs.cs.InternalGetByID(ctx, catalogID, true)
	if err != nil {
		return nil, err
	}
	if catalog == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_CatalogNotFound).
			WithErrorDetails(fmt.Sprintf("catalog %s not found", catalogID))
	}
	if err := ensureCatalogEnabled(ctx, catalog); err != nil {
		return nil, err
	}

	return catalog, nil
}

func ensureCatalogEnabled(ctx context.Context, catalog *interfaces.Catalog) error {
	if catalog != nil && !catalog.Enabled {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
	}
	return nil
}

func (rqs *rawQueryService) resourceForQuery(ctx context.Context, resourceID string) (*interfaces.Resource, error) {
	if err := rqs.rs.CheckResourcePermission(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, err
	}
	return rqs.rs.InternalGetByID(ctx, nil, resourceID)
}

// prepareSQLBuilder 复用已授权的资源集，补齐源端标识及字段名；SQL 生成由目标连接器负责。
func (rqs *rawQueryService) prepareSQLBuilder(ctx context.Context, query *sb.SelectBuilder, catalog *interfaces.Catalog, ids []string, warnings []string) (*preparedSQLQuery, error) {
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	resources := make(map[string]*interfaces.Resource)
	versions := make(map[string]int64)
	for _, table := range sqlBuilderTables(query) {
		resource := resources[table.ResourceID]
		if resource == nil {
			loaded, err := rqs.rs.InternalGetByID(ctx, nil, table.ResourceID)
			resource = loaded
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
			versions[table.ResourceID] = resource.UpdateTime
		}
		bindSQLTableMetadata(table, resource)
	}
	if err := binding.BindColumns(query, resources); err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	publicColumns := make(map[string]string)
	for _, resource := range resources {
		for _, field := range resource.SchemaDefinition {
			if field == nil || field.Name == "" {
				continue
			}
			physical := field.Name
			if field.OriginalName != "" {
				physical = field.OriginalName
			}
			if existing, ok := publicColumns[physical]; ok && existing != field.Name {
				publicColumns[physical] = ""
				continue
			}
			publicColumns[physical] = field.Name
		}
	}
	return &preparedSQLQuery{catalog: catalog, resourceIDs: ids, warnings: warnings, builder: query,
		resourceVersions: versions, publicColumns: publicColumns}, nil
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
			return nil, sqlBuilderQueryInvalid(ctx, "unsupported SQL resource category")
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
	prepared, err := preparer.PrepareSQLQuery(ctx, query, direct)
	if err != nil {
		// 扩展负责参数诊断的脱敏；保留公开字段及原因，其他来源故障仍统一脱敏。
		var failure *httperrors.HTTPError
		if errors.As(err, &failure) && failure.HTTPCode == http.StatusBadRequest {
			return nil, failure
		}
		return nil, sqlSourceReadError(ctx, err)
	}
	if prepared == nil || prepared.CursorValidator == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension returned invalid query metadata")
	}
	seen := make(map[string]bool, len(prepared.Sources))
	for _, resource := range prepared.Sources {
		if resource == nil || resource.ID == "" || resource.Category != interfaces.ResourceCategoryTable ||
			resource.SourceIdentifier == "" || seen[resource.ID] {
			return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension returned invalid physical sources")
		}
		seen[resource.ID] = true
		if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return nil, sqlBuilderQueryForbidden(ctx)
		}
		if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
			return nil, sqlSourceReadError(ctx, err)
		}
		if previous := declared[resource.ID]; previous != nil &&
			(previous.UpdateTime != resource.UpdateTime || previous.CatalogID != resource.CatalogID || previous.SourceIdentifier != resource.SourceIdentifier) {
			return nil, sqlBuilderCursorChanged(ctx)
		}
		declared[resource.ID] = resource
	}
	physical := make([]*interfaces.Resource, 0, len(declared))
	versions := make(map[string]int64, len(declared))
	for _, table := range sqlBuilderTables(query) {
		resource := declared[table.ResourceID]
		if resource == nil || resource.Category != interfaces.ResourceCategoryTable {
			return nil, sqlBuilderQueryInvalid(ctx, "SQL query contains an undeclared physical source")
		}
		if _, exists := versions[resource.ID]; !exists {
			physical = append(physical, resource)
			versions[resource.ID] = resource.UpdateTime
		}
		bindSQLTableMetadata(table, resource)
	}
	if len(physical) == 0 {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL query requires a physical source")
	}
	catalog, err := rqs.catalogForQueryResources(ctx, physical)
	if err != nil {
		return nil, sqlSourceReadError(ctx, err)
	}
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}

	return &preparedSQLQuery{
		catalog:          catalog,
		resourceIDs:      ids,
		builder:          query,
		resourceVersions: versions,
		warnings:         warnings,
		sourceValidator:  prepared.CursorValidator,
	}, nil
}

func bindSQLTableMetadata(table *sb.Table, resource *interfaces.Resource) {
	table.SourceIdentifier = resource.SourceIdentifier
	table.SourceName, _ = resource.SourceMetadata["name"].(string)
	if resource.SchemaDefinition != nil {
		table.ColumnNames = make([]string, 0, len(resource.SchemaDefinition))
		table.ColumnOriginalTypes = make(map[string]string, len(resource.SchemaDefinition))
		for _, field := range resource.SchemaDefinition {
			if field == nil {
				continue
			}
			name := field.OriginalName
			if name == "" {
				name = field.Name
			}
			table.ColumnNames = append(table.ColumnNames, name)
			table.ColumnOriginalTypes[name] = field.OriginalType
		}
	}
}

// executeSQLBuilder 将读取窗口合并到临时查询根节点，保留基础 Builder 的逻辑 LIMIT 和排序。
func (rqs *rawQueryService) executeSQLBuilder(ctx context.Context, catalog *interfaces.Catalog, query *sb.SelectBuilder,
	options *rawSQLBuildOptions, timeoutSec int) (*interfaces.RawQueryResponse, error) {
	read := query
	if options != nil {
		if options.count {
			read = rawSQLCountQuery(query)
		} else {
			if options.offset < 0 || options.limit < 0 {
				return nil, sqlBuilderQueryInvalid(ctx, "paging offset and limit must not be negative")
			}
			offset, limit := uint64(options.offset), uint64(options.limit)
			if query.OffsetPart > math.MaxUint64-offset {
				return nil, sqlBuilderQueryInvalid(ctx, "paging offset exceeds the source range")
			}
			if query.LimitPart != nil {
				if offset >= *query.LimitPart {
					limit = 0
				} else {
					limit = min(limit, *query.LimitPart-offset)
				}
			}
			page := *query
			page.OffsetPart = query.OffsetPart + offset
			page.LimitPart = &limit
			read = &page
		}
	}
	connector, err := rqs.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return nil, connectorInitializationError(ctx, err)
	}
	defer func() { _ = connector.Close(ctx) }()

	executor, ok := connector.(interfaces.TableConnector)
	if !ok {
		return nil, sqlBuilderQueryInvalid(ctx, "connector is not a table connector")
	}
	result, err := table.ExecuteSQLBuilder(context.WithoutCancel(ctx), executor, read, time.Duration(timeoutSec)*time.Second)
	if err != nil {
		if options != nil {
			nameUnknownColumn(err, options.publicColumns)
		}
		return nil, sqlBuilderExecutionError(ctx, err)
	}
	return result, nil
}

// openSQLBuilderCursor 准备合并首屏偏移的查询，并打开表读会话。
func (rqs *rawQueryService) openSQLBuilderCursor(ctx context.Context,
	session *interfaces.CursorSession, catalog *interfaces.Catalog) error {
	query := session.SQLQuery
	if session.PageOffset < 0 {
		return sqlBuilderQueryInvalid(ctx, "paging offset must not be negative")
	}
	offset := uint64(session.PageOffset)
	if query.OffsetPart > math.MaxUint64-offset {
		return sqlBuilderQueryInvalid(ctx, "paging offset exceeds the source range")
	}
	read := *query
	read.OffsetPart += offset
	if query.LimitPart != nil {
		remaining := *query.LimitPart - min(offset, *query.LimitPart)
		read.LimitPart = &remaining
	}
	connector, err := rqs.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return connectorInitializationError(ctx, err)
	}

	executor, ok := connector.(interfaces.TableConnector)
	if !ok {
		_ = connector.Close(ctx)
		return sqlBuilderQueryInvalid(ctx, "connector is not a table connector")
	}

	reader, ok := executor.(interfaces.TableReadSessionConnector)
	if !ok {
		_ = connector.Close(ctx)
		return sqlBuilderQueryInvalid(ctx, "connector does not support SQL cursor reads")
	}

	session.ReadConnector = connector
	var count *sb.SelectBuilder
	if session.NeedTotal {
		count = rawSQLCountQuery(query)
	}
	readCtx := context.WithoutCancel(ctx)
	timeout := time.Duration(session.QueryTimeoutSec) * time.Second
	stream, err := reader.OpenSQLRead(readCtx, &read, count, timeout)
	if err != nil {
		return sqlBuilderExecutionError(ctx, err)
	}
	session.ReadSession = stream
	if session.NeedTotal {
		if _, err := stream.ReadTotal(readCtx); err != nil {
			return sqlBuilderExecutionError(ctx, err)
		}
	}
	return nil
}

func rawSQLCountQuery(query *sb.SelectBuilder) *sb.SelectBuilder {
	return sb.Select(
		&sb.Alias{
			Expr: &sb.Function{
				Name: "COUNT",
				Args: []sb.SqlNode{&sb.Star{}},
			},
			Name: rawQueryTotalCountColumn,
		},
	).FromSelect(query, "_raw_query_total")
}

func sqlBuilderExecutionError(ctx context.Context, err error) error {
	if errors.Is(err, interfaces.ErrQueryPageSessionExpired) {
		return cursorNotFoundError(ctx)
	}
	var forbidden *interfaces.SourceReadForbiddenError
	if errors.As(err, &forbidden) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden)
	}
	if detail, ok := interfaces.RequestSideQueryError(err); ok {
		return sqlBuilderQueryInvalid(ctx, detail)
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Query_ExecuteFailed).WithErrorDetails("query execution failed")
}

// sqlSourceReadError 保留扩展和元数据失败的公开错误契约，不暴露隐藏来源详情。
func sqlSourceReadError(ctx context.Context, err error) error {
	var failure *httperrors.HTTPError
	if errors.As(err, &failure) {
		return httperrors.NewHTTPError(ctx, failure.HTTPCode, failure.ErrorCode).
			WithErrorDetails("SQL query source is unavailable")
	}
	return sqlBuilderExecutionError(ctx, err)
}

// invalidateSourceCursor 权限或来源变化终止结果集，读取前的临时服务错误允许重试。
func invalidateSourceCursor(session *interfaces.CursorSession, err error) {
	if session.QueryFormat != interfaces.QueryFormatSQL && session.ReadSession == nil {
		return
	}
	var failure *httperrors.HTTPError
	if errors.As(err, &failure) && (failure.HTTPCode == http.StatusForbidden || failure.HTTPCode == http.StatusNotFound || failure.HTTPCode == http.StatusConflict || failure.ErrorCode == verrors.VegaBackend_Query_MultiCatalogNotSupported) {
		rawQueryCursorSessions.remove(session.ID)
	}
}

func (rqs *rawQueryService) validateSQLBuilderCursor(ctx context.Context, session *interfaces.CursorSession, catalog *interfaces.Catalog) error {
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return sqlBuilderQueryForbidden(ctx)
	}
	if catalog.ConnectorType != session.ConnectorType || catalog.UpdateTime != session.CatalogUpdateTime {
		return sqlBuilderCursorChanged(ctx)
	}
	for _, table := range sqlBuilderTables(session.SQLQuery) {
		resource, err := rqs.rs.InternalGetByID(ctx, nil, table.ResourceID)
		if err != nil {
			if session.SQLSourceValidator != nil {
				return sqlSourceReadError(ctx, err)
			}
			return err
		}
		if resource == nil || resource.CatalogID != catalog.ID || resource.Category != interfaces.ResourceCategoryTable || resource.UpdateTime != session.SQLResourceVersions[table.ResourceID] || resource.SourceIdentifier != table.SourceIdentifier {
			return sqlBuilderCursorChanged(ctx)
		}
		if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return sqlBuilderQueryForbidden(ctx)
		}
		if session.SQLSourceValidator != nil {
			if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
				return sqlSourceReadError(ctx, err)
			}
		}
	}
	return nil
}

func sqlBuilderCursorChanged(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_ExecuteFailed).WithErrorDetails("cursor source metadata changed; start a new query")
}
func sqlBuilderQueryInvalid(ctx context.Context, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).WithErrorDetails(detail)
}

// sqlBuilderTables 按来源出现顺序遍历 ParseSQL 产出的表，包含集合查询分支、括号 JOIN 组和子查询。
func sqlBuilderTables(node sb.SqlNode) []*sb.Table {
	switch n := node.(type) {
	case *sb.Table:
		return []*sb.Table{n}
	case *sb.Subquery:
		return sqlBuilderTables(n.Query)
	case *sb.Union:
		return append(sqlBuilderTables(n.Left), sqlBuilderTables(n.Right)...)
	case *sb.JoinedTable:
		tables := sqlBuilderTables(n.From)
		for _, join := range n.Joins {
			tables = append(tables, sqlBuilderTables(join.Source)...)
		}
		return tables
	case *sb.SelectBuilder:
		tables := sqlBuilderTables(n.FromPart)
		for _, join := range n.JoinsPart {
			tables = append(tables, sqlBuilderTables(join.Source)...)
		}
		return tables
	default:
		return nil
	}
}

func sqlBuilderQueryForbidden(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
}
