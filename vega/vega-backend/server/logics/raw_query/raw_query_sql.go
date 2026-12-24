// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root.

package raw_query

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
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
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

const rawQueryTotalCountColumn = "_raw_query_total_count"

type preparedSQLQuery struct {
	catalogID      string
	catalog        *interfaces.Catalog
	resourceIDs    []string
	builder        *sb.SelectBuilder
	resourceStates map[string]interfaces.CursorResourceState
	warnings       []string
	viewBinding    any
	// publicColumns maps a physical column name to its public field name; ambiguous names map to "".
	publicColumns map[string]string
}

type rawSQLBuildOptions struct {
	offset     int
	limit      int
	countQuery *sb.SelectBuilder
	// publicColumns maps physical column names to public field names for unknown-column errors.
	publicColumns map[string]string
}

// InternalExecuteSQL executes SQL whose columns and view dependencies the caller has resolved.
func (rqs *rawQueryService) InternalExecuteSQL(ctx context.Context, req *interfaces.SQLExecutionRequest) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SQLQueryExecute")
	defer span.End()

	if req == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL execution request is required")
	}
	execution := *req
	if execution.Paging.Cursor != "" {
		return rqs.continueResourceSQL(ctx, &execution)
	}
	if execution.Query == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "bound SQL query is required")
	}
	if err := execution.Paging.ValidateInitial(); err != nil {
		return nil, sqlBuilderQueryInvalid(ctx, err.Error())
	}
	execution.Paging = execution.Paging.Normalized()
	// Binding updates table metadata, and a cursor may retain the tree across requests.
	execution.Query = deepcopy.Copy(execution.Query).(*sb.SelectBuilder)

	queryCtx, cancel := queryExecutionContext(ctx, execution.QueryTimeoutSec)
	defer cancel()
	prepared, err := rqs.prepareSQLExecution(queryCtx, &execution)
	if err != nil {
		return nil, err
	}
	if rqs.cl != nil {
		release, err := rqs.acquireResourceSQLPermit(ctx, prepared.catalog)
		if err != nil {
			return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
		}
		defer release()
	}
	return rqs.executePreparedSQL(ctx, prepared, &execution)
}

func (rqs *rawQueryService) acquireResourceSQLPermit(ctx context.Context, catalog *interfaces.Catalog) (query_control.ReleaseFunc, error) {
	concurrent, _ := common.NumberAsInt64(catalog.ConnectorCfg["concurrent"])
	release, failure := query_control.AcquireQueryPermit(ctx, rqs.cl, query_control.AcquireParams{
		CatalogID:            catalog.ID,
		MaxConcurrentQueries: concurrent,
	})
	if failure != nil {
		// Readers only need access to the view. The physical catalog is internal.
		return nil, failure.WithErrorDetails("Query concurrency limit exceeded, please retry later")
	}
	return release, nil
}

func (rqs *rawQueryService) prepareSQLExecution(ctx context.Context, req *interfaces.SQLExecutionRequest) (*preparedSQLQuery, error) {
	sources := req.Sources
	draft := req.ResourceDataResourceID == ""
	var ids, warnings []string
	var publicSources map[string]*interfaces.Resource
	if draft {
		if req.Paging.Mode == interfaces.PagingModeCursor || len(sources) == 0 {
			return nil, sqlBuilderQueryInvalid(ctx, "draft SQL execution requires physical sources and single-page paging")
		}
		direct := req.DraftSources
		if len(direct) == 0 {
			direct = sources
		}
		publicSources = make(map[string]*interfaces.Resource, len(req.DraftSources))
		for _, source := range direct {
			if source == nil || source.ID == "" {
				return nil, sqlBuilderQueryInvalid(ctx, "draft SQL execution received an invalid source")
			}
			ids = append(ids, source.ID)
		}
		for _, source := range req.DraftSources {
			if source.Category == interfaces.ResourceCategoryTable {
				publicSources[source.ID] = source
			}
		}
		var err error
		warnings, err = resourcelogic.EnsureResourcesQueryable(ctx, direct)
		if err != nil {
			return nil, withRawQueryErrorResources(err, ids)
		}
	} else {
		if req.ViewBinding == nil {
			return nil, sqlBuilderQueryInvalid(ctx, "resource data SQL execution requires a view binding")
		}
		ids = []string{req.ResourceDataResourceID}
		direct, directWarnings, err := rqs.queryResources(ctx, ids)
		if err != nil {
			return nil, withRawQueryErrorResources(err, ids)
		}
		revisionChanged := direct[0].UpdateTime != req.ResourceDataUpdateTime
		if direct[0].ID != req.ResourceDataResourceID || revisionChanged && !req.FullIndexBuild {
			return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
				WithErrorDetails("resource changed before query execution")
		}
		if direct[0].Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return nil, sqlBuilderQueryForbidden(ctx)
		}
		if revisionChanged {
			if err := validateSQLViewCursor(ctx, direct, req.ViewBinding); err != nil {
				return nil, sqlSourceReadError(ctx, err)
			}
		}
		warnings = directWarnings
	}

	prepared, err := rqs.prepareSQLWithBoundSources(ctx, req.Query, ids, nil, sources, warnings, req.ViewBinding, false)
	if err != nil {
		return nil, withRawQueryErrorResources(err, ids)
	}
	if draft {
		prepared.publicColumns = publicSQLColumns(publicSources)
	}
	return prepared, nil
}

func (rqs *rawQueryService) executePreparedSQL(ctx context.Context, prepared *preparedSQLQuery, req *interfaces.SQLExecutionRequest) (*interfaces.ResourceDataQueryResult, error) {
	if req.Paging.Mode == interfaces.PagingModeCursor {
		return rqs.executePreparedSQLCursor(ctx, req, prepared)
	}

	var totalCount *int64
	if req.NeedTotal {
		options := &rawSQLBuildOptions{
			countQuery:    rawSQLCountQuery(prepared.builder, req.ResourceDataResourceID != ""),
			publicColumns: prepared.publicColumns,
		}
		counted, countErr := rqs.executeSQLBuilder(ctx, prepared.catalog, prepared.builder, options, req.QueryTimeoutSec)
		var total int64
		if countErr == nil {
			total, countErr = rawQueryTotalCount(counted)
		}
		switch {
		case countErr == nil:
			totalCount = &total
		case req.ResourceDataResourceID == "":
			return nil, withRawQueryErrorResources(countErr, prepared.resourceIDs)
		default:
			otellog.LogWarn(ctx, "Resource row count is unavailable")
		}
	}
	options := &rawSQLBuildOptions{offset: req.Paging.Offset, limit: req.Paging.Limit, publicColumns: prepared.publicColumns}
	result, err := rqs.executeSQLBuilder(ctx, prepared.catalog, prepared.builder, options, req.QueryTimeoutSec)
	if err != nil {
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}
	result.Paging = &interfaces.PagingResponse{}
	result.TotalCount = totalCount
	result.IsSorted = hasExplicitSQLOrder(prepared.builder)
	result.Warnings = append(result.Warnings, prepared.warnings...)
	return withExecutedResourceIDs(result, prepared.resourceIDs), nil
}

func (rqs *rawQueryService) executePreparedSQLCursor(ctx context.Context, req *interfaces.SQLExecutionRequest,
	prepared *preparedSQLQuery) (*interfaces.ResourceDataQueryResult, error) {
	session, err := query_control.NewQueryCursor(ctx, prepared.catalogID, req.Paging, req.QueryTimeoutSec)
	if err != nil {
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}
	session.Lock()
	defer session.Unlock()
	session.SQLQuery = prepared.builder
	session.RequestedResourceIDs = slices.Clone(prepared.resourceIDs)
	session.ResourceStates = prepared.resourceStates
	if id := req.ResourceDataResourceID; id != "" {
		session.EntryPoint = interfaces.CursorEntryPointResourceData
		session.ResourceStates[id] = interfaces.CursorResourceState{
			UpdateTime: req.ResourceDataUpdateTime,
			Category:   interfaces.ResourceCategoryLogicalView,
		}
	}
	session.ViewCursorBinding = prepared.viewBinding
	session.CatalogUpdateTime = prepared.catalog.UpdateTime
	session.ConnectorType = prepared.catalog.ConnectorType
	session.PageOffset = req.Paging.Offset
	session.NeedTotal = req.NeedTotal
	if err := rawQueryCursorSessions.RegisterQueryCursor(ctx, session); err != nil {
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}

	if err := rqs.openSQLBuilderCursor(ctx, session, prepared.catalog); err != nil {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(err, prepared.resourceIDs)
	}
	result, err := rqs.executeSQLCursorPage(ctx, session, prepared.warnings)
	if err != nil {
		// The client has not received this token, so it cannot retry this
		// session. Do not retain it until idle expiry.
		rawQueryCursorSessions.Remove(session.ID)
	}
	return result, withRawQueryErrorResources(err, prepared.resourceIDs)
}

func (rqs *rawQueryService) continueResourceSQL(ctx context.Context, req *interfaces.SQLExecutionRequest) (*interfaces.ResourceDataQueryResult, error) {
	if req.ResourceDataResourceID == "" || req.Paging != (interfaces.PagingRequest{Cursor: req.Paging.Cursor}) ||
		req.Query != nil || len(req.Sources) != 0 || req.QueryTimeoutSec != 0 || req.NeedTotal || req.FullIndexBuild ||
		req.ViewBinding != nil {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL continuation requires only the resource binding and cursor")
	}
	session, err := rawQueryCursorSessions.Acquire(ctx, req.Paging.Cursor)
	if err == nil {
		defer rawQueryCursorSessions.Release(session)
	}
	if err := query_control.ValidateStructuredCursorBinding(ctx, session, req.ResourceDataResourceID, err); err != nil {
		return nil, err
	}
	if err := rawQueryCursorSessions.ValidateCursorResourceBinding(ctx, session, req.ResourceDataResourceID, req.ResourceDataUpdateTime); err != nil {
		return nil, withRawQueryErrorResources(err, session.RequestedResourceIDs)
	}
	if session.QueryParams != nil {
		return nil, query_control.CursorNotFoundError(ctx)
	}
	if session.QueryFormat != interfaces.QueryFormatSQL {
		return nil, withRawQueryErrorResources(sqlBuilderQueryInvalid(ctx, "cursor does not contain a SQL query"), session.RequestedResourceIDs)
	}
	return rqs.continueSQL(ctx, session)
}

func (rqs *rawQueryService) continueSQL(ctx context.Context, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	queryCtx, cancel := queryExecutionContext(ctx, session.QueryTimeoutSec)
	defer cancel()

	resourceIDs := session.RequestedResourceIDs
	var catalog *interfaces.Catalog
	var warnings []string
	var err error
	if session.ViewCursorBinding != nil {
		catalog, warnings, err = rqs.prepareSQLCursorSources(queryCtx, session, resourceIDs)
	} else {
		catalog, warnings, err = rqs.checkSameDataSource(queryCtx, resourceIDs)
	}
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	if catalog.ID != session.CatalogID {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(cursorCatalogChanged(ctx), resourceIDs)
	}
	if err := rqs.validateSQLBuilderCursor(queryCtx, session, catalog); err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	if session.EntryPoint == interfaces.CursorEntryPointResourceData && rqs.cl != nil {
		release, err := rqs.acquireResourceSQLPermit(ctx, catalog)
		if err != nil {
			return nil, withRawQueryErrorResources(err, resourceIDs)
		}
		defer release()
	}
	result, err := rqs.executeSQLCursorPage(queryCtx, session, warnings)
	return result, withRawQueryErrorResources(err, resourceIDs)
}

func validateSQLViewCursor(ctx context.Context, direct []*interfaces.Resource, binding any) error {
	service := resourcelogic.GetLogicalViewService()
	if service == nil {
		return sqlBuilderCursorChanged(ctx)
	}
	return service.ValidateSQLCursor(ctx, direct, binding)
}

func (rqs *rawQueryService) prepareSQLCursorSources(ctx context.Context, session *interfaces.CursorSession, resourceIDs []string) (*interfaces.Catalog, []string, error) {
	direct, warnings, err := rqs.queryResources(ctx, resourceIDs)
	if err != nil {
		return nil, nil, err
	}
	if err := validateSQLViewCursor(ctx, direct, session.ViewCursorBinding); err != nil {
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
	if err := rqs.ensureQueryConnectorAvailable(ctx, catalog.ConnectorType); err != nil {
		return nil, nil, err
	}
	return catalog, warnings, nil
}

func (rqs *rawQueryService) ensureQueryConnectorAvailable(ctx context.Context, connectorType string) error {
	availability := interfaces.ConnectorAvailability{}
	if rqs.cf != nil {
		availability = rqs.cf.GetConnectorAvailability(connectorType)
	}
	if !availability.Available {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).
			WithErrorDetails("source connector is unavailable for the current edition")
	}
	if !availability.Enabled {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled)
	}
	return nil
}

func (rqs *rawQueryService) executeSQLCursorPage(ctx context.Context, session *interfaces.CursorSession,
	warnings []string) (*interfaces.ResourceDataQueryResult, error) {
	if session.PageOffset > math.MaxInt-session.PageLimit {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, sqlBuilderQueryInvalid(ctx, "cursor paging offset exceeds the supported range")
	}

	page, err := rawQueryCursorSessions.ReadSourcePage(context.WithoutCancel(ctx), session)
	if err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	result := &interfaces.ResourceDataQueryResult{
		IsSorted: hasExplicitSQLOrder(session.SQLQuery),
		Columns:  page.Columns,
		Entries:  page.Entries,
		Warnings: warnings,
	}
	if page.TotalCount != nil {
		session.TotalCount = page.TotalCount
	}
	if page.HasMore {
		session.PageOffset += session.PageLimit
		result.Paging = rawQueryCursorSessions.ExtendCursor(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.Finish(session.ID)
	}
	result.TotalCount = session.TotalCount
	return withExecutedResourceIDs(result, session.RequestedResourceIDs), nil
}

func hasExplicitSQLOrder(query *sb.SelectBuilder) bool {
	if query == nil {
		return false
	}
	for _, order := range query.OrderByPart {
		if !order.Implicit {
			return true
		}
	}
	return false
}

func rawQueryTotalCount(result *interfaces.ResourceDataQueryResult) (int64, error) {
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
	catalogID, err := sqlSourcesCatalogID(resources)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "VegaBackend.Validation.Detail.MultiCatalogJoinNotSupported", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_MultiCatalogNotSupported).
			WithErrorDetails(localizedText)
	}
	return rqs.loadQueryCatalog(ctx, catalogID)
}

func sqlSourcesCatalogID(resources []*interfaces.Resource) (string, error) {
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

func (rqs *rawQueryService) loadQueryCatalog(ctx context.Context, catalogID string) (*interfaces.Catalog, error) {
	// Resource authorization covers the query. The internal catalog load still enforces its lifecycle.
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

func (rqs *rawQueryService) prepareSQLWithBoundSources(ctx context.Context, query *sb.SelectBuilder, ids []string,
	declared map[string]*interfaces.Resource, sources []*interfaces.Resource, warnings []string,
	viewBinding any, viewSQL bool) (*preparedSQLQuery, error) {
	prepared, err := prepareBoundSQL(ctx, query, ids, declared, sources, warnings)
	if err != nil {
		return nil, boundSQLPreparationHTTPError(ctx, err, viewSQL)
	}
	catalog, err := rqs.loadQueryCatalog(ctx, prepared.catalogID)
	if err != nil {
		return nil, sqlSourceReadError(ctx, err)
	}
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, sqlBuilderQueryForbidden(ctx)
	}
	prepared.catalog = catalog
	prepared.viewBinding = viewBinding
	return prepared, nil
}

// prepareBoundSQL validates and binds the declared physical sources before looking up their catalog.
func prepareBoundSQL(ctx context.Context, query *sb.SelectBuilder, ids []string,
	declared map[string]*interfaces.Resource, sources []*interfaces.Resource, warnings []string) (*preparedSQLQuery, error) {
	if declared == nil {
		declared = make(map[string]*interfaces.Resource, len(sources))
	}
	seen := make(map[string]bool, len(sources))
	for _, resource := range sources {
		if resource == nil || resource.ID == "" || resource.Category != interfaces.ResourceCategoryTable ||
			resource.SourceIdentifier == "" || seen[resource.ID] {
			return nil, invalidBoundSQLSourceError("SQL execution received invalid physical sources")
		}
		seen[resource.ID] = true
		if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return nil, errSQLSourceForbidden
		}
		if err := resourcelogic.CheckResourceQueryable(resource); err != nil {
			return nil, err
		}
		if previous := declared[resource.ID]; previous != nil &&
			(previous.UpdateTime != resource.UpdateTime || previous.CatalogID != resource.CatalogID || previous.SourceIdentifier != resource.SourceIdentifier) {
			return nil, errSQLSourceChanged
		}
		declared[resource.ID] = resource
	}
	physical := make([]*interfaces.Resource, 0, len(declared))
	states := make(map[string]interfaces.CursorResourceState, len(declared))
	for _, table := range sqlBuilderTables(query) {
		resource := declared[table.ResourceID]
		if resource == nil || resource.Category != interfaces.ResourceCategoryTable {
			return nil, invalidBoundSQLSourceError("SQL query contains an undeclared physical source")
		}
		if _, exists := states[resource.ID]; !exists {
			physical = append(physical, resource)
			states[resource.ID] = interfaces.CursorResourceState{
				UpdateTime: resource.UpdateTime,
				Category:   resource.Category,
			}
		}
		bindSQLTableMetadata(table, resource)
	}
	if len(physical) == 0 {
		return nil, invalidBoundSQLSourceError("SQL query requires a physical source")
	}
	catalogID, err := sqlSourcesCatalogID(physical)
	if err != nil {
		return nil, err
	}

	return &preparedSQLQuery{
		catalogID:      catalogID,
		resourceIDs:    ids,
		builder:        query,
		resourceStates: states,
		warnings:       warnings,
	}, nil
}

func publicSQLColumns(resources map[string]*interfaces.Resource) map[string]string {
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
	return publicColumns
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
	options *rawSQLBuildOptions, timeoutSec int) (*interfaces.ResourceDataQueryResult, error) {
	read := query
	if options != nil {
		if options.countQuery != nil {
			read = options.countQuery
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
	isResourceData := session.EntryPoint == interfaces.CursorEntryPointResourceData
	var count *sb.SelectBuilder
	if session.NeedTotal {
		count = rawSQLCountQuery(query, isResourceData)
	}
	readCtx := context.WithoutCancel(ctx)
	timeout := time.Duration(session.QueryTimeoutSec) * time.Second
	stream, err := reader.OpenSQLRead(readCtx, &read, count, timeout)
	if err != nil {
		return sqlBuilderExecutionError(ctx, err)
	}
	session.ReadSession = stream
	if session.NeedTotal {
		if _, countErr := stream.ReadTotal(readCtx); countErr != nil {
			if !isResourceData {
				return sqlBuilderExecutionError(ctx, countErr)
			}
			// A failed count can leave the transaction unusable. Open a data-only session.
			closeErr := stream.Close()
			session.ReadSession = nil
			// MySQL closes the connection on a query timeout and can return that timeout again on rollback.
			closedOnTimeout := errors.Is(countErr, context.DeadlineExceeded) && errors.Is(closeErr, context.DeadlineExceeded)
			// database/sql discards the connection when rollback returns driver.ErrBadConn.
			if closeErr != nil && !closedOnTimeout && !errors.Is(closeErr, driver.ErrBadConn) {
				return sqlBuilderExecutionError(ctx, errors.Join(countErr, closeErr))
			}
			stream, err = reader.OpenSQLRead(readCtx, &read, nil, timeout)
			if err != nil {
				return sqlBuilderExecutionError(ctx, err)
			}
			session.ReadSession = stream
			otellog.LogWarn(ctx, "Resource row count is unavailable")
		}
	}
	return nil
}

func rawSQLCountQuery(query *sb.SelectBuilder, forResourceData bool) *sb.SelectBuilder {
	if forResourceData && query.LimitPart == nil && query.OffsetPart == 0 {
		// 结构化查询的排序只影响数据页，计数无需排序。保留数据页使用的原树。
		unordered := *query
		unordered.OrderByPart = nil
		query = &unordered
	}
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

func (rqs *rawQueryService) validateSQLBuilderCursor(ctx context.Context, session *interfaces.CursorSession, catalog *interfaces.Catalog) error {
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return sqlBuilderQueryForbidden(ctx)
	}
	if catalog.ConnectorType != session.ConnectorType || catalog.UpdateTime != session.CatalogUpdateTime {
		return sqlBuilderCursorChanged(ctx)
	}
	for _, table := range sqlBuilderTables(session.SQLQuery) {
		state, exists := session.ResourceStates[table.ResourceID]
		resource, err := rqs.rs.InternalGetByID(ctx, nil, table.ResourceID)
		if err != nil {
			if session.ViewCursorBinding != nil {
				return sqlSourceReadError(ctx, err)
			}
			return err
		}
		if !exists || resource == nil || resource.CatalogID != catalog.ID || resource.Category != state.Category ||
			resource.UpdateTime != state.UpdateTime || resource.SourceIdentifier != table.SourceIdentifier {
			return sqlBuilderCursorChanged(ctx)
		}
		if resource.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return sqlBuilderQueryForbidden(ctx)
		}
		if session.ViewCursorBinding != nil {
			if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
				return sqlSourceReadError(ctx, err)
			}
		}
	}
	return nil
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
