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
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_error"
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
	prepared.Paging = req.Paging
	prepared.NeedTotal = req.NeedTotal
	prepared.QueryTimeoutSec = req.QueryTimeoutSec
	return rqs.executePreparedSQL(ctx, prepared, nil)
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

func (rqs *rawQueryService) queryResources(ctx context.Context, resourceIDs []string) ([]*interfaces.Resource, []string, error) {
	if len(resourceIDs) == 0 {
		return nil, nil, fmt.Errorf("no resource ids provided")
	}

	resourcesByID, err := rqs.rs.GetAuthorizedResources(ctx, resourceIDs, interfaces.OPERATION_TYPE_QUERY_DATA)
	if err != nil {
		return nil, nil, err
	}
	resources := make([]*interfaces.Resource, 0, len(resourceIDs))
	for _, resourceID := range resourceIDs {
		resource := resourcesByID[resourceID]
		if resource == nil || resource.ID != resourceID {
			return nil, nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_ResourceNotFound).
				WithErrorDetails(fmt.Sprintf("resource %s not found", resourceID))
		}
		resources = append(resources, resource)
	}

	// Disabled or stale resources are rejected; deprecated resources produce warnings.
	warnings, err := resourcelogic.EnsureResourcesQueryable(ctx, resources)
	if err != nil {
		return nil, nil, err
	}

	return resources, warnings, nil
}

func (rqs *rawQueryService) catalogForQueryResources(ctx context.Context, resources []*interfaces.Resource) (*interfaces.Catalog, error) {
	catalogID, err := querySourcesCatalogID(resources)
	if err != nil {
		return nil, multiCatalogQueryError(ctx)
	}
	return rqs.loadQueryCatalog(ctx, catalogID, false)
}

func (rqs *rawQueryService) loadQueryCatalog(ctx context.Context, catalogID string, decryptSensitiveFields bool) (*interfaces.Catalog, error) {
	// Resource authorization covers the query. The internal catalog load still enforces its lifecycle.
	catalog, err := rqs.cs.InternalGetByID(ctx, catalogID, decryptSensitiveFields)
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

func multiCatalogQueryError(ctx context.Context) error {
	localizedText, err := i18n.Render(i18n.GetLanguageByCtx(ctx), "VegaBackend.Validation.Detail.MultiCatalogJoinNotSupported", nil)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_MultiCatalogNotSupported).
		WithErrorDetails(localizedText)
}

func querySourcesCatalogID(resources []*interfaces.Resource) (string, error) {
	if len(resources) == 0 {
		return "", nil
	}
	catalogID := resources[0].CatalogID
	for _, source := range resources[1:] {
		if source.CatalogID != catalogID {
			return "", errSQLSourcesAcrossCatalogs
		}
	}
	return catalogID, nil
}

func ensureCatalogEnabled(ctx context.Context, catalog *interfaces.Catalog) error {
	if catalog != nil && !catalog.Enabled {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
	}
	return nil
}

// prepareSQLQuery is the shared SQL preparation pipeline for both single and
// cursor execution. SQL uses the shared parser and the Catalog selects the renderer.
func (rqs *rawQueryService) prepareSQLQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.PreparedSQLQuery, error) {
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
			prepared, err := rqs.prepareExtendedSQLBuilder(ctx, parsed, resources, warnings)
			return prepared, withRawQueryErrorResources(err, resourceIDs)
		}
	}
	catalog, err := rqs.catalogForQueryResources(ctx, resources)
	if err != nil {
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	prepared, err := rqs.prepareSQLBuilder(ctx, parsed, catalog, resources, warnings)
	return prepared, withRawQueryErrorResources(err, resourceIDs)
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

// prepareSQLBuilder 复用已授权的资源集，补齐源端标识及字段名；SQL 生成由目标连接器负责。
func (rqs *rawQueryService) prepareSQLBuilder(ctx context.Context, query *sb.SelectBuilder, catalog *interfaces.Catalog,
	sources []*interfaces.Resource, warnings []string) (*interfaces.PreparedSQLQuery, error) {
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	if catalog.Category != interfaces.ConnectorCategoryTable {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL queries require a table catalog")
	}
	resources := make(map[string]*interfaces.Resource, len(sources))
	for _, resource := range sources {
		if resource.Category != interfaces.ResourceCategoryTable {
			return nil, sqlBuilderQueryInvalid(ctx, "SQL queries currently only support physical table resources")
		}
		if resource.CatalogID != catalog.ID {
			return nil, sqlBuilderCursorChanged(ctx)
		}
		resources[resource.ID] = resource
	}

	conn, err := rqs.cs.PrepareTableConnectorForExecution(ctx, catalog)
	if err != nil {
		return nil, sqlTableConnectorPreparationError(ctx, err)
	}
	for _, table := range sqlBuilderTables(query) {
		bindSQLTableMetadata(table, resources[table.ResourceID])
	}
	if err := binding.BindColumnsWithConnector(query, resources, conn, false); err != nil {
		_ = conn.Close(ctx)
		if httpErr := query_error.OutputFieldHTTPError(ctx, err); httpErr != nil {
			return nil, httpErr
		}
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	return &interfaces.PreparedSQLQuery{
		Query:     query,
		Resources: sources,
		Sources:   sources,
		Catalog:   catalog,
		Conn:      conn,
		Warnings:  warnings,
	}, nil
}

// prepareExtendedSQLBuilder 将业务来源准备交给可选扩展，执行器只绑定其声明的物理来源。
func (rqs *rawQueryService) prepareExtendedSQLBuilder(ctx context.Context, query *sb.SelectBuilder,
	direct []*interfaces.Resource, warnings []string) (*interfaces.PreparedSQLQuery, error) {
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
	if _, err := querySourcesCatalogID(direct); err != nil {
		return nil, boundSQLPreparationHTTPError(ctx, err, true)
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
	if prepared == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension returned invalid query metadata")
	}
	if prepared.Query == nil || prepared.ViewBinding == nil {
		closePreparedSQL(ctx, prepared)
		return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension returned invalid query metadata")
	}
	prepared.Resources = direct
	prepared.Warnings = warnings
	if err := bindPreparedSQL(ctx, prepared, declared, true); err != nil {
		closePreparedSQL(ctx, prepared)
		return nil, err
	}
	if prepared.Conn == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL source extension did not prepare a table connector")
	}
	return prepared, nil
}
