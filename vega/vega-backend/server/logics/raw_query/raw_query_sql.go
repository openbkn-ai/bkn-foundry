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
	"strconv"
	"time"

	"github.com/mohae/deepcopy"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

const rawQueryTotalCountColumn = "_raw_query_total_count"

type rawSQLBuildOptions struct {
	offset     int
	limit      int
	countQuery *sb.SelectBuilder
	// publicColumns maps physical column names to public field names for unknown-column errors.
	publicColumns map[string]string
}

// InternalExecuteSQL executes the first page of a bound resource data query.
func (rqs *rawQueryService) InternalExecuteSQL(ctx context.Context, prepared *interfaces.PreparedSQLQuery) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SQLQueryExecute")
	defer span.End()

	if prepared == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "prepared SQL query is required")
	}
	execution := *prepared
	release, err := rqs.prepareInitialSQLExecution(ctx, &execution, true)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := rqs.prepareSQLViewConnector(ctx, &execution); err != nil {
		return nil, withRawQueryErrorResources(err, sqlResourceIDs(execution.Resources))
	}
	return rqs.executePreparedSQL(ctx, &execution, execution.Resources[0])
}

// RunSQLDraft runs a probe and an optional follow-up with one connector.
func (rqs *rawQueryService) RunSQLDraft(ctx context.Context, draft *interfaces.SQLViewDraft) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SQLDraftExecute")
	defer span.End()

	if draft == nil {
		return sqlBuilderQueryInvalid(ctx, "SQL view draft is required")
	}
	probe := draft.Probe
	if err := requireSQLExecutionSources(ctx, probe); err != nil {
		return err
	}
	if probe.Paging.Mode == interfaces.PagingModeCursor || probe.Paging.Cursor != "" {
		return sqlBuilderQueryInvalid(ctx, "draft SQL execution requires single-page paging")
	}
	service := resourcelogic.GetLogicalViewService()
	if service == nil {
		return httperrors.NewHTTPError(ctx, http.StatusNotImplemented, httperrors.PublicError_NotImplemented).
			WithErrorDetails("logical view service is unavailable")
	}

	execution := *probe
	if err := rqs.prepareSQLViewConnector(ctx, &execution); err != nil {
		return err
	}
	defer closePreparedSQL(ctx, &execution)

	probeResult, probeErr := rqs.executeSQLDraftStatement(ctx, execution)
	followUp, err := service.ApplySQLViewProbe(ctx, draft, probeResult, probeErr)
	if err != nil {
		return err
	}
	if followUp == nil {
		return probeErr
	}
	execution.Query = followUp.Query
	execution.Paging = followUp.Paging
	execution.QueryTimeoutSec = followUp.QueryTimeoutSec
	result, queryErr := rqs.executeSQLDraftStatement(ctx, execution)
	if err := service.FinishSQLViewDraft(ctx, draft, result, queryErr); err != nil {
		return err
	}
	return queryErr
}

func (rqs *rawQueryService) executeSQLDraftStatement(ctx context.Context, statement interfaces.PreparedSQLQuery) (*interfaces.ResourceDataQueryResult, error) {
	release, err := rqs.prepareInitialSQLExecution(ctx, &statement, false)
	if err != nil {
		return nil, err
	}
	defer release()
	return rqs.executePreparedSQLPage(ctx, &statement, false)
}

func (rqs *rawQueryService) prepareInitialSQLExecution(ctx context.Context,
	prepared *interfaces.PreparedSQLQuery, resourceData bool) (func(), error) {
	if prepared.Query == nil {
		return nil, sqlBuilderQueryInvalid(ctx, "bound SQL query is required")
	}
	if prepared.Paging.Cursor != "" {
		return nil, sqlBuilderQueryInvalid(ctx, "prepared SQL query requires initial paging")
	}
	if err := prepared.Paging.ValidateInitial(); err != nil {
		return nil, sqlBuilderQueryInvalid(ctx, err.Error())
	}
	prepared.Paging = prepared.Paging.Normalized()
	// Binding updates table metadata, and a cursor may retain the tree across requests.
	prepared.Query = deepcopy.Copy(prepared.Query).(*sb.SelectBuilder)

	queryCtx, cancel := queryExecutionContext(ctx, prepared.QueryTimeoutSec)
	if err := rqs.prepareSQLExecution(queryCtx, prepared, resourceData); err != nil {
		cancel()
		return nil, err
	}
	if rqs.cl == nil {
		return cancel, nil
	}
	release, err := rqs.acquireResourceSQLPermit(ctx, prepared.Catalog)
	if err != nil {
		cancel()
		return nil, withRawQueryErrorResources(err, sqlResourceIDs(prepared.Resources))
	}
	return func() {
		release()
		cancel()
	}, nil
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

func requireSQLExecutionSources(ctx context.Context, prepared *interfaces.PreparedSQLQuery) error {
	if prepared == nil || len(prepared.Sources) == 0 || prepared.Catalog == nil {
		return sqlBuilderQueryInvalid(ctx, "SQL execution requires prepared physical sources and a catalog")
	}
	return nil
}

func (rqs *rawQueryService) prepareSQLExecution(ctx context.Context, prepared *interfaces.PreparedSQLQuery, resourceData bool) error {
	if err := requireSQLExecutionSources(ctx, prepared); err != nil {
		return err
	}
	if resourceData {
		if len(prepared.Resources) != 1 || prepared.Resources[0] == nil || prepared.Resources[0].ID == "" || prepared.ViewBinding == nil {
			return sqlBuilderQueryInvalid(ctx, "resource data SQL execution requires a view binding")
		}
		requested := prepared.Resources[0]
		ids := []string{requested.ID}
		direct, warnings, err := rqs.queryResources(ctx, ids)
		if err != nil {
			return withRawQueryErrorResources(err, ids)
		}
		revisionChanged := direct[0].UpdateTime != requested.UpdateTime
		if direct[0].ID != requested.ID || revisionChanged && !prepared.FullIndexBuild {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
				WithErrorDetails("resource changed before query execution")
		}
		if direct[0].Builtin && !interfaces.IsBuiltinAdmin(ctx) {
			return sqlBuilderQueryForbidden(ctx)
		}
		if revisionChanged {
			service := resourcelogic.GetLogicalViewService()
			if service == nil {
				return sqlSourceReadError(ctx, sqlBuilderCursorChanged(ctx))
			}
			if err := service.ValidateSQLCursor(ctx, direct, prepared.ViewBinding); err != nil {
				return sqlSourceReadError(ctx, err)
			}
		}
		prepared.Warnings = warnings
	} else {
		if prepared.Paging.Mode == interfaces.PagingModeCursor {
			return sqlBuilderQueryInvalid(ctx, "draft SQL execution requires single-page paging")
		}
		if len(prepared.Resources) == 0 {
			return sqlBuilderQueryInvalid(ctx, "draft SQL execution requires authorized resources")
		}
		for _, source := range prepared.Resources {
			if source == nil || source.ID == "" {
				return sqlBuilderQueryInvalid(ctx, "draft SQL execution received an invalid source")
			}
		}
		warnings, err := resourcelogic.EnsureResourcesQueryable(ctx, prepared.Resources)
		if err != nil {
			return withRawQueryErrorResources(err, sqlResourceIDs(prepared.Resources))
		}
		prepared.Warnings = warnings
	}
	return withRawQueryErrorResources(bindPreparedSQL(ctx, prepared, nil, false), sqlResourceIDs(prepared.Resources))
}

func sqlResourceIDs(resources []*interfaces.Resource) []string {
	ids := make([]string, 0, len(resources))
	for _, resource := range resources {
		ids = append(ids, resource.ID)
	}
	return ids
}

func sqlResourceStates(sources []*interfaces.Resource) map[string]interfaces.CursorResourceState {
	states := make(map[string]interfaces.CursorResourceState, len(sources))
	for _, source := range sources {
		states[source.ID] = interfaces.CursorResourceState{UpdateTime: source.UpdateTime, Category: source.Category}
	}
	return states
}

func closePreparedSQL(ctx context.Context, prepared *interfaces.PreparedSQLQuery) {
	if prepared.Conn != nil {
		_ = prepared.Conn.Close(ctx)
		prepared.Conn = nil
	}
}

func (rqs *rawQueryService) executePreparedSQL(ctx context.Context, prepared *interfaces.PreparedSQLQuery,
	view *interfaces.Resource) (*interfaces.ResourceDataQueryResult, error) {
	defer closePreparedSQL(ctx, prepared)
	if prepared.Paging.Mode == interfaces.PagingModeCursor {
		return rqs.executePreparedSQLCursor(ctx, prepared, view)
	}
	result, err := rqs.executePreparedSQLPage(ctx, prepared, view != nil)
	if err != nil {
		return nil, err
	}
	if view != nil {
		if err := resourcelogic.NormalizeSQLViewData(ctx, view, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (rqs *rawQueryService) executePreparedSQLPage(ctx context.Context, prepared *interfaces.PreparedSQLQuery,
	resourceData bool) (*interfaces.ResourceDataQueryResult, error) {
	ids := sqlResourceIDs(prepared.Resources)
	var publicColumns map[string]string
	if !resourceData && prepared.ViewBinding == nil {
		publicColumns = publicSQLColumns(prepared.Resources)
	}
	var totalCount *int64
	if prepared.NeedTotal {
		options := &rawSQLBuildOptions{
			countQuery:    rawSQLCountQuery(prepared.Query, resourceData),
			publicColumns: publicColumns,
		}
		counted, countErr := executeSQLBuilder(ctx, prepared, options, prepared.QueryTimeoutSec)
		var total int64
		if countErr == nil {
			total, countErr = rawQueryTotalCount(counted)
		}
		switch {
		case countErr == nil:
			totalCount = &total
		case !resourceData:
			return nil, withRawQueryErrorResources(countErr, ids)
		default:
			otellog.LogWarn(ctx, "Resource row count is unavailable")
		}
	}
	options := &rawSQLBuildOptions{offset: prepared.Paging.Offset, limit: prepared.Paging.Limit, publicColumns: publicColumns}
	result, err := executeSQLBuilder(ctx, prepared, options, prepared.QueryTimeoutSec)
	if err != nil {
		return nil, withRawQueryErrorResources(err, ids)
	}
	result.Paging = &interfaces.PagingResponse{}
	result.TotalCount = totalCount
	result.IsSorted = hasExplicitSQLOrder(prepared.Query)
	result.Warnings = append(result.Warnings, prepared.Warnings...)
	return withExecutedResourceIDs(result, ids), nil
}

func (rqs *rawQueryService) executePreparedSQLCursor(ctx context.Context, prepared *interfaces.PreparedSQLQuery,
	view *interfaces.Resource) (*interfaces.ResourceDataQueryResult, error) {
	ids := sqlResourceIDs(prepared.Resources)
	session, err := query_control.NewQueryCursor(ctx, prepared.Catalog.ID, prepared.Paging, prepared.QueryTimeoutSec)
	if err != nil {
		return nil, withRawQueryErrorResources(err, ids)
	}
	session.Lock()
	defer session.Unlock()
	session.SQLQuery = prepared.Query
	session.RequestedResourceIDs = ids
	session.ResourceStates = sqlResourceStates(prepared.Sources)
	if view != nil {
		session.EntryPoint = interfaces.CursorEntryPointResourceData
		session.ResourceStates[view.ID] = interfaces.CursorResourceState{
			UpdateTime: view.UpdateTime,
			Category:   interfaces.ResourceCategoryLogicalView,
		}
	}
	session.ViewCursorBinding = prepared.ViewBinding
	session.CatalogUpdateTime = prepared.Catalog.UpdateTime
	session.ConnectorType = prepared.Catalog.ConnectorType
	session.PageOffset = prepared.Paging.Offset
	session.NeedTotal = prepared.NeedTotal
	if err := rawQueryCursorSessions.RegisterQueryCursor(ctx, session); err != nil {
		return nil, withRawQueryErrorResources(err, ids)
	}

	if err := openSQLBuilderCursor(ctx, session, prepared); err != nil {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, withRawQueryErrorResources(err, ids)
	}
	result, err := rqs.executeSQLCursorPage(ctx, session, prepared.Warnings, view)
	return result, withRawQueryErrorResources(err, ids)
}

// ContinueResourceSQL resumes the cursor bound to the current resource snapshot.
func (rqs *rawQueryService) ContinueResourceSQL(ctx context.Context, resource *interfaces.Resource,
	cursor string) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SQLQueryExecute")
	defer span.End()

	if resource == nil || resource.ID == "" || cursor == "" {
		return nil, sqlBuilderQueryInvalid(ctx, "SQL continuation requires only the resource binding and cursor")
	}
	session, err := rawQueryCursorSessions.Acquire(ctx, cursor)
	if err == nil {
		defer rawQueryCursorSessions.Release(session)
	}
	if err := query_control.ValidateStructuredCursorBinding(ctx, session, resource.ID, err); err != nil {
		return nil, err
	}
	if err := rawQueryCursorSessions.ValidateCursorResourceBinding(ctx, session, resource.ID, resource.UpdateTime); err != nil {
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
	var resources []*interfaces.Resource
	var warnings []string
	var err error
	if session.ViewCursorBinding != nil {
		catalog, resources, warnings, err = rqs.prepareSQLViewCursor(queryCtx, session)
	} else {
		catalog, resources, warnings, err = rqs.checkSameDataSource(queryCtx, resourceIDs)
		if err == nil {
			err = validateSQLCursorCatalog(queryCtx, session, catalog)
		}
	}
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	err = rqs.validateSQLBuilderCursor(queryCtx, session, catalog, resources)
	if err == nil && session.ViewCursorBinding == nil {
		err = rqs.ensureQueryConnectorAvailable(queryCtx, catalog)
	}
	if err == nil {
		// 校验同一份 Catalog 快照的凭据，读页仍使用游标中的连接。
		_, err = rqs.cs.PrepareCatalogForExecution(queryCtx, catalog)
		if err != nil && session.ViewCursorBinding != nil {
			err = sqlSourceReadError(queryCtx, err)
		}
	}
	if err != nil {
		rawQueryCursorSessions.InvalidateSourceCursor(session, err)
		return nil, withRawQueryErrorResources(err, resourceIDs)
	}
	var view *interfaces.Resource
	if session.EntryPoint == interfaces.CursorEntryPointResourceData {
		view = resources[0]
		if rqs.cl != nil {
			release, err := rqs.acquireResourceSQLPermit(ctx, catalog)
			if err != nil {
				return nil, withRawQueryErrorResources(err, resourceIDs)
			}
			defer release()
		}
	}
	result, err := rqs.executeSQLCursorPage(queryCtx, session, warnings, view)
	return result, withRawQueryErrorResources(err, resourceIDs)
}

func (rqs *rawQueryService) prepareSQLViewCursor(ctx context.Context, session *interfaces.CursorSession) (
	*interfaces.Catalog, []*interfaces.Resource, []string, error) {
	direct, warnings, err := rqs.queryResources(ctx, session.RequestedResourceIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	service := resourcelogic.GetLogicalViewService()
	if service == nil {
		return nil, nil, nil, sqlSourceReadError(ctx, sqlBuilderCursorChanged(ctx))
	}
	if err := service.ValidateSQLCursor(ctx, direct, session.ViewCursorBinding); err != nil {
		return nil, nil, nil, sqlSourceReadError(ctx, err)
	}
	catalog, err := rqs.cs.InternalGetByID(ctx, session.CatalogID, false)
	if err != nil {
		return nil, nil, nil, sqlSourceReadError(ctx, err)
	}
	if catalog == nil {
		return nil, nil, nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_CatalogNotFound).
			WithErrorDetails("query source catalog is unavailable")
	}
	if err := ensureCatalogEnabled(ctx, catalog); err != nil {
		return nil, nil, nil, sqlSourceReadError(ctx, err)
	}
	if err := validateSQLCursorCatalog(ctx, session, catalog); err != nil {
		return nil, nil, nil, err
	}
	if err := rqs.ensureQueryConnectorAvailable(ctx, catalog); err != nil {
		return nil, nil, nil, err
	}
	if err := service.ValidateSQLCursorSources(ctx, direct, session.ViewCursorBinding, catalog); err != nil {
		return nil, nil, nil, sqlSourceReadError(ctx, err)
	}
	return catalog, direct, warnings, nil
}

func (rqs *rawQueryService) ensureQueryConnectorAvailable(ctx context.Context, catalog *interfaces.Catalog) error {
	availability := interfaces.ConnectorAvailability{}
	if rqs.cf != nil {
		availability = rqs.cf.GetConnectorAvailability(catalog.ConnectorType)
		// 未注册的 Table 连接器没有最低许可等级，返回与 SQL 初次执行相同的错误。
		if catalog.Category == interfaces.ConnectorCategoryTable && !availability.Available && availability.RequiredEdition == "" {
			return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("source connector is unavailable")
		}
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
	warnings []string, view *interfaces.Resource) (*interfaces.ResourceDataQueryResult, error) {
	if session.PageOffset > math.MaxInt-session.PageLimit {
		rawQueryCursorSessions.Remove(session.ID)
		return nil, sqlBuilderQueryInvalid(ctx, "cursor paging offset exceeds the supported range")
	}

	page, err := rawQueryCursorSessions.ReadSourcePage(context.WithoutCancel(ctx), session)
	if err != nil {
		return nil, sqlBuilderExecutionError(ctx, err)
	}

	totalCount := session.TotalCount
	if page.TotalCount != nil {
		totalCount = page.TotalCount
	}
	result := &interfaces.ResourceDataQueryResult{
		IsSorted:   hasExplicitSQLOrder(session.SQLQuery),
		Columns:    page.Columns,
		Entries:    page.Entries,
		Warnings:   warnings,
		TotalCount: totalCount,
	}
	if view != nil {
		if err := resourcelogic.NormalizeSQLViewData(ctx, view, result); err != nil {
			// The source page has been consumed. A retry would skip it.
			rawQueryCursorSessions.Remove(session.ID)
			return nil, err
		}
	}
	session.TotalCount = totalCount
	if page.HasMore {
		session.PageOffset += session.PageLimit
		result.Paging = rawQueryCursorSessions.ExtendCursor(session)
	} else {
		result.Paging = &interfaces.PagingResponse{}
		rawQueryCursorSessions.Finish(session.ID)
	}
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
// It returns the Catalog snapshot before credential validation, and any warnings for deprecated resources.
func (rqs *rawQueryService) checkSameDataSource(ctx context.Context,
	resourceIDs []string) (*interfaces.Catalog, []*interfaces.Resource, []string, error) {
	resources, warnings, err := rqs.queryResources(ctx, resourceIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	catalog, err := rqs.catalogForQueryResources(ctx, resources, false)
	if err != nil {
		return nil, nil, nil, err
	}
	return catalog, resources, warnings, nil
}

func bindPreparedSQL(ctx context.Context, prepared *interfaces.PreparedSQLQuery,
	declared map[string]*interfaces.Resource, viewSQL bool) error {
	physical, err := bindPhysicalSQL(ctx, prepared.Query, declared, prepared.Sources)
	if err != nil {
		return boundSQLPreparationHTTPError(ctx, err, viewSQL)
	}
	catalog := prepared.Catalog
	if catalog == nil || catalog.ID == "" || catalog.ID != physical[0].CatalogID {
		return sqlBuilderQueryInvalid(ctx, "prepared SQL source catalog does not match the physical sources")
	}
	if catalog.Category != interfaces.ConnectorCategoryTable {
		return sqlBuilderQueryInvalid(ctx, "SQL queries require a table catalog")
	}
	if err := ensureCatalogEnabled(ctx, catalog); err != nil {
		return sqlSourceReadError(ctx, err)
	}
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return sqlBuilderQueryForbidden(ctx)
	}
	prepared.Sources = physical
	return nil
}

// bindPhysicalSQL validates and binds the declared physical sources.
func bindPhysicalSQL(ctx context.Context, query *sb.SelectBuilder,
	declared map[string]*interfaces.Resource, sources []*interfaces.Resource) ([]*interfaces.Resource, error) {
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
	bound := make(map[string]bool, len(declared))
	for _, table := range sqlBuilderTables(query) {
		resource := declared[table.ResourceID]
		if resource == nil || resource.Category != interfaces.ResourceCategoryTable {
			return nil, invalidBoundSQLSourceError("SQL query contains an undeclared physical source")
		}
		if !bound[resource.ID] {
			physical = append(physical, resource)
			bound[resource.ID] = true
		}
		bindSQLTableMetadata(table, resource)
	}
	if len(physical) == 0 {
		return nil, invalidBoundSQLSourceError("SQL query requires a physical source")
	}
	if _, err := querySourcesCatalogID(physical); err != nil {
		return nil, err
	}
	return physical, nil
}

func publicSQLColumns(resources []*interfaces.Resource) map[string]string {
	publicColumns := make(map[string]string)
	for _, resource := range resources {
		if resource.Category != interfaces.ResourceCategoryTable {
			continue
		}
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

func (rqs *rawQueryService) createSQLTableConnector(ctx context.Context, catalog *interfaces.Catalog) (interfaces.TableConnector, error) {
	instance, err := rqs.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		if errors.Is(err, factory.ErrConnectorUnavailable) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("source connector is unavailable")
		}
		return nil, connectorInitializationError(ctx, err)
	}
	conn, ok := instance.(interfaces.TableConnector)
	if !ok {
		if instance != nil {
			_ = instance.Close(ctx)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("source connector is not a table connector")
	}
	return conn, nil
}

func (rqs *rawQueryService) prepareSQLViewConnector(ctx context.Context, prepared *interfaces.PreparedSQLQuery) error {
	catalog, err := rqs.cs.PrepareCatalogForExecution(ctx, prepared.Catalog)
	if err != nil {
		return sqlSourceReadError(ctx, err)
	}
	connector, err := rqs.createSQLTableConnector(ctx, catalog)
	if err != nil {
		return sqlSourceReadError(ctx, err)
	}
	prepared.Conn = connector
	return nil
}

// executeSQLBuilder 将读取窗口合并到临时查询根节点，保留基础 Builder 的逻辑 LIMIT 和排序。
func executeSQLBuilder(ctx context.Context, prepared *interfaces.PreparedSQLQuery,
	options *rawSQLBuildOptions, timeoutSec int) (*interfaces.ResourceDataQueryResult, error) {
	query := prepared.Query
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
	result, err := table.ExecuteSQLBuilder(context.WithoutCancel(ctx), prepared.Conn, read, time.Duration(timeoutSec)*time.Second)
	if err != nil {
		if options != nil {
			nameUnknownColumn(err, options.publicColumns)
		}
		return nil, sqlBuilderExecutionError(ctx, err)
	}
	return result, nil
}

// openSQLBuilderCursor 准备合并首屏偏移的查询，并打开表读会话。
func openSQLBuilderCursor(ctx context.Context, session *interfaces.CursorSession, prepared *interfaces.PreparedSQLQuery) error {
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
	reader, ok := prepared.Conn.(interfaces.TableReadSessionConnector)
	if !ok {
		return sqlBuilderQueryInvalid(ctx, "connector does not support SQL cursor reads")
	}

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
	session.ReadConnector = prepared.Conn
	prepared.Conn = nil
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

func validateSQLCursorCatalog(ctx context.Context, session *interfaces.CursorSession, catalog *interfaces.Catalog) error {
	if catalog.ID != session.CatalogID {
		return cursorCatalogChanged(ctx)
	}
	if catalog.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return sqlBuilderQueryForbidden(ctx)
	}
	if catalog.ConnectorType != session.ConnectorType || catalog.UpdateTime != session.CatalogUpdateTime {
		return sqlBuilderCursorChanged(ctx)
	}
	return nil
}

func (rqs *rawQueryService) validateSQLBuilderCursor(ctx context.Context, session *interfaces.CursorSession,
	catalog *interfaces.Catalog, authorized []*interfaces.Resource) error {
	resources := make(map[string]*interfaces.Resource, len(authorized))
	for _, resource := range authorized {
		resources[resource.ID] = resource
	}
	for _, table := range sqlBuilderTables(session.SQLQuery) {
		state, exists := session.ResourceStates[table.ResourceID]
		resource := resources[table.ResourceID]
		// Saved views can bind hidden physical tables outside the directly authorized set.
		if session.ViewCursorBinding != nil {
			var err error
			resource, err = rqs.rs.InternalGetByID(ctx, nil, table.ResourceID)
			if err != nil {
				return sqlSourceReadError(ctx, err)
			}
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
