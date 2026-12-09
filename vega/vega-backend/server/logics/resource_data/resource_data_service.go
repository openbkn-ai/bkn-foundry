// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package resource_data provides resource data query business logic.
package resource_data

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/model_factory"
	querylogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query/query_error"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/rate"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

var (
	rdServiceOnce sync.Once
	rdService     interfaces.ResourceDataService
)

type resourceDataService struct {
	appSetting *common.AppSetting
	cf         interfaces.ConnectorFactory
	ds         interfaces.DatasetService
	lim        interfaces.LocalIndexManager
	cs         interfaces.CatalogService
	rs         interfaces.ResourceService
	mfs        interfaces.ModelFactoryService
	cl         rate.ConcurrencyLimiter
}

type resourceDataPageRunner struct {
	service     *resourceDataService
	resource    *interfaces.Resource
	querySource string
}

// ExecutePage 使用实际页参数记录查询来源并映射执行错误，兼容游标恢复的执行选项。
func (runner *resourceDataPageRunner) ExecutePage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	return runner.executePage(ctx, params, nil)
}

func (runner *resourceDataPageRunner) ExecuteCursorPage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	return runner.executePage(ctx, params, session)
}

func (runner *resourceDataPageRunner) executePage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	runner.querySource = resourceQuerySource(runner.resource, params)
	var page *interfaces.ResourceDataQueryResult
	var err error
	if runner.resource.Category == interfaces.ResourceCategoryAPI {
		if runner.service.cl != nil {
			release, err := runner.service.acquireQueryPermit(ctx, rate.AcquireParams{CatalogID: runner.resource.CatalogID})
			if err != nil {
				return nil, err
			}
			defer release()
		}
		// API 扩展负责加载 Catalog。
		page, err = runner.service.executeSourceQueryWithCursor(ctx, nil, runner.resource, params, nil)
	} else {
		page, err = runner.service.queryWithCursor(ctx, runner.resource, params, session)
	}
	if err != nil {
		invalidCode := verrors.VegaBackend_Query_InvalidParameter
		if runner.querySource == interfaces.ResourceQuerySourceLocalIndex || runner.resource.Category == interfaces.ResourceCategoryDataset {
			invalidCode = verrors.VegaBackend_Resource_InvalidParameter
		}
		if httpErr := MapQueryError(ctx, err, invalidCode); httpErr != nil {
			return nil, httpErr
		}
	}
	return page, err
}

func connectorCreationError(ctx context.Context, err error) error {
	if errors.Is(err, factory.ErrConnectorEntitlementDenied) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).WithErrorDetails(err.Error())
	}
	if errors.Is(err, factory.ErrConnectorDisabled) {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled).WithErrorDetails(err.Error())
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
		WithErrorDetails(fmt.Sprintf("failed to create connector: %v", err))
}

// NewResourceDataService creates a new ResourceDataService.
func NewResourceDataService(appSetting *common.AppSetting) interfaces.ResourceDataService {
	querylogic.ConfigureCursorSessions(appSetting.QuerySetting.CursorMaxSessions, appSetting.QuerySetting.CursorMaxSessionsPerAccount)
	rdServiceOnce.Do(func() {
		datasetService := dataset.NewDatasetService(appSetting)
		localIndexManager := local_index.NewLocalIndexManager(appSetting)
		rdService = &resourceDataService{
			appSetting: appSetting,
			cf:         factory.NewConnectorFactory(appSetting),
			ds:         datasetService,
			lim:        localIndexManager,
			cs:         catalog.NewCatalogService(appSetting),
			rs:         resourcelogic.NewResourceService(appSetting, datasetService),
			mfs:        model_factory.NewModelFactoryService(appSetting),
		}

		// Initialize concurrency limiter if enabled
		if appSetting.RateLimitingSetting.Concurrency.Enabled && appSetting.RateLimitingSetting.Concurrency.Global.MaxConcurrentQueries > 0 {
			cfg := rate.ConcurrencyConfig{
				Enabled: appSetting.RateLimitingSetting.Concurrency.Enabled,
				Global: rate.GlobalConcurrencyConfig{
					MaxConcurrentQueries: appSetting.RateLimitingSetting.Concurrency.Global.MaxConcurrentQueries,
				},
			}

			rdService.(*resourceDataService).cl = rate.NewConcurrencyLimiter(cfg)
		}
	})
	return rdService
}

// QuerySourcePage runs one physical resource page for an already authorized view.
// The view service owns its permission check, cursor session, and HTTP mapping of execution errors.
func (rds *resourceDataService) QuerySourcePage(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	return rds.queryWithCursor(ctx, resource, params, nil)
}

func (rds *resourceDataService) queryWithCursor(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (result *interfaces.ResourceDataQueryResult, err error) {
	// 保留源端完整聚合形态，分页完成后只裁剪调用方选择的结果列。
	defer func() {
		if err == nil && result != nil {
			result.Entries = projectAggregateOutputFields(result.Entries, params)
		}
	}()

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List resource documents")
	defer span.End()

	logger.Debugf("Query, resourceID: %s, params: %v", resource.ID, params)

	// The enclosing public query has already passed its Resource query PEP.
	// Loading the owning Catalog here is only needed to obtain execution
	// configuration, not to expose the Catalog itself. A public Catalog read
	// would incorrectly require catalog:view_detail and prevent a direct
	// Resource grant from being usable.
	catalog, err := rds.cs.InternalGetByID(ctx, resource.CatalogID, true)
	if err != nil {
		otellog.LogError(ctx, "Get catalog failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails(fmt.Sprintf("failed to get catalog: %v", err))
	}
	if catalog == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_CatalogNotFound).
			WithErrorDetails(fmt.Sprintf("catalog %s not found", resource.CatalogID))
		otellog.LogError(ctx, "Catalog not found", httpErr)
		return nil, httpErr
	}
	if !catalog.Enabled {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
		otellog.LogError(ctx, "Catalog is disabled", httpErr)
		return nil, httpErr
	}

	maxConcurrentQueries := int64(0)
	if resource.Category != interfaces.ResourceCategoryLogicalView {
		if concurrent, existsInCatalog := catalog.ConnectorCfg["concurrent"]; existsInCatalog {
			if value, ok := common.NumberAsInt64(concurrent); ok {
				maxConcurrentQueries = value
			}
		}
	}

	if rds.cl != nil {
		release, acquireErr := rds.acquireQueryPermit(ctx, rate.AcquireParams{
			CatalogID:            resource.CatalogID,
			MaxConcurrentQueries: maxConcurrentQueries,
		})
		if acquireErr != nil {
			return nil, acquireErr
		}
		defer release()
	}

	querySchema := resource.SchemaDefinition
	ignoreLocalIndex := resourcelogic.ShouldIgnoreLocalIndex(resource, params)
	usesLocalIndex := resourcelogic.HasAvailableLocalIndex(resource) &&
		(resource.Category == interfaces.ResourceCategoryDataset ||
			resource.Category == interfaces.ResourceCategoryTable && !ignoreLocalIndex)
	if cursor != nil && cursor.ReadSession != nil {
		var indexName string
		switch {
		case usesLocalIndex || resource.Category == interfaces.ResourceCategoryDataset:
			indexName = resource.LocalIndexName
		case resource.Category == interfaces.ResourceCategoryIndex:
			indexName = resource.SourceIdentifier
		}
		if catalog.ID != cursor.CatalogID || catalog.UpdateTime != cursor.CatalogUpdateTime ||
			catalog.ConnectorType != cursor.ConnectorType || indexName != cursor.ReadIndexName {
			return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged)
		}
	}
	if usesLocalIndex {
		querySchema, err = rds.lim.SchemaForQuery(resource.SchemaDefinition)
		if err != nil {
			return nil, fmt.Errorf("prepare local index query schema: %w", err)
		}
	}
	fieldMap := map[string]*interfaces.Property{}
	for _, prop := range querySchema {
		fieldMap[prop.Name] = prop
	}
	if err := filter_condition.ValidateHavingTemporalValues(params, fieldMap); err != nil {
		var zoneErr *interfaces.ServerTimeZoneError
		if errors.As(err, &zoneErr) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails(zoneErr.Error())
		}

		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
	}

	// Reject disabled fields before vector resolution can call the model service.
	filterFields := fieldMap
	if usesLocalIndex {
		filterFields = withUnqueryableSourceFields(fieldMap, resource.SchemaDefinition)
	}
	for _, cfg := range []*interfaces.FilterCondCfg{params.FixedFilterCondCfg, params.FilterCondCfg} {
		if err := filter_condition.ValidateFilterable(cfg, filterFields); err != nil {
			if cfg == params.FixedFilterCondCfg {
				return nil, interfaces.NewStoredConditionBuildError(err)
			}
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
		}
	}

	// When a table resource does not have a local index, full-text search has nowhere to go. Here, it is rejected and the reason is explained.
	if err := validateFulltextConditions(resource, params.FilterCondCfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Full-text condition rejected", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(err.Error())
	}

	if err := validateVectorIndexConditions(resource, params.FilterCondCfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Vector index condition rejected", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(err.Error())
	}

	if err := rds.validateOutputFieldsParams(resource, params); err != nil {
		return nil, err
	}

	// 在模型调用前完成条件构造；执行条件保留原始配置指针，向量解析只更新其中的值。
	fixedActual := params.FixedActualFilterCond
	if params.FixedFilterCondCfg != nil && fixedActual == nil {
		fixedActual, err = filter_condition.NewFilterCondition(ctx, params.FixedFilterCondCfg, fieldMap)
		if err != nil {
			var zoneErr *interfaces.ServerTimeZoneError
			if errors.As(err, &zoneErr) {
				return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails(zoneErr.Error())
			}
			otellog.LogError(ctx, "Build stored view condition failed", err)
			return nil, interfaces.NewStoredConditionBuildError(err)
		}
	}
	actualFilterCond := params.ActualFilterCond
	if actualFilterCond == nil {
		actualFilterCond, err = filter_condition.NewFilterCondition(ctx, params.FilterCondCfg, fieldMap)
		if err != nil {
			var zoneErr *interfaces.ServerTimeZoneError
			if errors.As(err, &zoneErr) {
				return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails(zoneErr.Error())
			}
			otellog.LogError(ctx, "Create filter condition failed", err)
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
		}
	}

	// 固定子树与完整原始条件共享配置，第一次解析后的向量不会再次请求模型。
	if params.FixedFilterCondCfg != nil {
		if err := rds.resolveVectorConditions(ctx, resource, params.FixedFilterCondCfg, ignoreLocalIndex); err != nil {
			otellog.LogError(ctx, "Resolve stored view vector condition failed", err)
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails("stored view filter_condition cannot be resolved")
		}
	}
	if err := rds.resolveVectorConditions(ctx, resource, params.FilterCondCfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Resolve vector condition failed", err)
		if reason, invalid := interfaces.RequestSideQueryError(err); invalid {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(reason)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails("vector query could not be resolved")
	}
	params.FixedActualFilterCond = fixedActual
	params.ActualFilterCond = actualFilterCond

	switch resource.Category {
	case interfaces.ResourceCategoryDataset:
		if cursor != nil {
			return rds.readLocalDocumentPage(ctx, cursor, catalog, resource, params)
		}
		// Call dataset access to list the documents
		result, err := rds.ds.ListDocuments(ctx, resource, params)
		if err != nil {
			otellog.LogError(ctx, "List dataset documents failed", err)
			return nil, err
		}
		return result, nil

	case interfaces.ResourceCategoryTable:
		// A compatible published index can serve queries while a full build is needed for writes.
		if resourcelogic.HasAvailableLocalIndex(resource) && !ignoreLocalIndex {
			// Call the local index manager to list the build product documentation
			var result *interfaces.ResourceDataQueryResult
			var err error
			if cursor != nil {
				result, err = rds.readLocalDocumentPage(ctx, cursor, catalog, resource, params)
			} else {
				result, err = rds.lim.ListDocuments(ctx, resource.LocalIndexName, resource, params)
			}
			if err != nil {
				otellog.LogError(ctx, "Query table data from local index failed", err)
				return nil, err
			}

			span.SetStatus(codes.Ok, "")
			result.Entries = normalizeIndexedUnavailableQueryValues(result.Entries, resource, params)
			return result, nil
		}

		// Prepare the sort parameter
		params = rds.prepareSortParams(resource, params)

		result, err := rds.executeSourceQueryWithCursor(ctx, catalog, resource, params, cursor)
		if err != nil {
			otellog.LogError(ctx, "Query table data failed", err)
			return nil, err
		}

		normalized, normalizeErr := normalizeBinaryQueryValues(result.Entries, resource, params)
		if normalizeErr != nil {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("binary query result normalization failed")
		}
		span.SetStatus(codes.Ok, "")
		result.Entries = normalized
		return result, nil

	case interfaces.ResourceCategoryIndex:
		result, err := rds.executeSourceQueryWithCursor(ctx, catalog, resource, params, cursor)
		if err != nil {
			otellog.LogError(ctx, "Query index data failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	case interfaces.ResourceCategoryLogicalView:
		// Prepare the sort parameter
		params = rds.prepareSortParams(resource, params)

		// Query data in a logical view
		result, err := resourcelogic.QueryLogicalViewWithPaging(ctx, resource, params)
		if err != nil {
			otellog.LogError(ctx, "Query logical view data failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	case interfaces.ResourceCategoryFileset:
		// Prepare the sort parameter
		params = rds.prepareSortParams(resource, params)

		result, err := rds.executeSourceQueryWithCursor(ctx, catalog, resource, params, nil)
		if err != nil {
			otellog.LogError(ctx, "Query fileset data failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	default:
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(resource.Category)
		otellog.LogError(ctx, "Unsupported resource category", httpErr)
		return nil, httpErr
	}
}

func normalizeBinaryQueryValues(entries []map[string]any, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) ([]map[string]any, error) {
	if resource == nil {
		return entries, nil
	}
	binaryFields := make([]*interfaces.Property, 0)
	for _, prop := range resource.SchemaDefinition {
		if prop.Type == interfaces.DataType_Binary && shouldIncludeOutputField(params, prop.Name) {
			binaryFields = append(binaryFields, prop)
		}
	}
	binaryMode := interfaces.BinaryModeMetadata
	if params.BinaryMode != nil {
		binaryMode = *params.BinaryMode
	}
	for _, entry := range entries {
		for _, prop := range binaryFields {
			value, exists := entry[prop.Name]
			if !exists || value == nil {
				continue
			}
			if special, ok := value.(interfaces.ResourceValue); ok && special.Mode == interfaces.ResourceValueModeUnavailable {
				continue
			}
			if binaryMode == interfaces.BinaryModeMetadata {
				length, ok := common.NumberAsInt64(value)
				if !ok {
					return nil, fmt.Errorf("binary field %q returned %T byte length", prop.Name, value)
				}
				entry[prop.Name] = interfaces.ResourceValue{
					Mode:       interfaces.ResourceValueModeMetadata,
					ByteLength: &length,
				}
				continue
			}
			bytes, ok := value.([]byte)
			if !ok {
				return nil, fmt.Errorf("binary field %q returned %T instead of []byte", prop.Name, value)
			}
			length := int64(len(bytes))
			data := base64.StdEncoding.EncodeToString(bytes)
			entry[prop.Name] = interfaces.ResourceValue{
				Mode:       interfaces.ResourceValueModeContent,
				ByteLength: &length,
				Data:       &data,
			}
		}
	}
	return entries, nil
}

func normalizeIndexedUnavailableQueryValues(entries []map[string]any, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) []map[string]any {
	if resource == nil {
		return entries
	}
	unavailableFields := make([]*interfaces.Property, 0)
	for _, prop := range resource.SchemaDefinition {
		if (prop.Type == interfaces.DataType_Binary || prop.Type == interfaces.DataType_Other) &&
			shouldIncludeOutputField(params, prop.Name) {
			unavailableFields = append(unavailableFields, prop)
		}
	}
	for _, entry := range entries {
		for _, prop := range unavailableFields {
			entry[prop.Name] = interfaces.ResourceValue{
				Mode: interfaces.ResourceValueModeUnavailable,
			}
		}
	}
	return entries
}

func shouldIncludeOutputField(params *interfaces.ResourceDataQueryParams, field string) bool {
	// 聚合结果类型由表达式决定，不能按同名源字段做 Binary/Other 归一化。
	if params != nil && isIndexAggregateQuery(params) {
		return false
	}
	if params == nil {
		return true
	}
	if len(params.OutputFields) == 0 {
		return !isIndexAggregateQuery(params)
	}
	for _, outputField := range params.OutputFields {
		if outputField == field {
			return true
		}
	}
	return false
}

// QueryByID authorizes an HTTP resource-data query before reading its schema.
func (rds *resourceDataService) QueryByID(ctx context.Context, resourceID string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, string, error) {
	if err := rds.rs.CheckResourcePermission(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, "", err
	}
	resource, err := rds.rs.InternalGetByID(ctx, nil, resourceID)
	if err != nil {
		return nil, "", err
	}
	if resource == nil {
		return nil, "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	category := resource.Category
	warning, err := resourcelogic.EnsureResourceQueryable(ctx, resource)
	if err != nil {
		return nil, category, err
	}
	if warning != "" {
		otellog.LogWarn(ctx, "Query hit deprecated resource: "+warning)
	}
	if err := ValidateResourceDataRequest(ctx, params, resource); err != nil {
		return nil, category, err
	}
	result, err := rds.executeQueryWithPaging(ctx, resource, params)
	if err == nil && result != nil && warning != "" {
		result.Warnings = append([]string{warning}, result.Warnings...)
	}
	return result, category, err
}

// QueryWithPaging authorizes and queries a resource already loaded by its caller.
func (rds *resourceDataService) QueryWithPaging(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if err := rds.rs.CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, mapResourceDataQueryError(ctx, err)
	}
	return rds.executeQueryWithPaging(ctx, resource, params)
}

func (rds *resourceDataService) executeQueryWithPaging(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	hasSort := len(params.Sort) > 0
	result, err := rds.queryWithPaging(ctx, resource, params)
	if err == nil {
		// 续页由游标执行器根据首请求的排序配置设置。
		if result != nil && params.Paging.Cursor == "" {
			result.IsSorted = resource.Category != interfaces.ResourceCategoryAPI && hasSort
			if !params.NeedTotal {
				result.TotalCount = nil
			}
		}
		return result, nil
	}
	return result, mapResourceDataQueryError(ctx, err)
}

func mapResourceDataQueryError(ctx context.Context, err error) error {
	if httpErr := MapQueryError(ctx, err, verrors.VegaBackend_Query_InvalidParameter); httpErr != nil {
		return httpErr
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
		WithErrorDetails("query execution failed")
}

// ValidateAPIResourcePagingMode 校验 API 单页和游标首请求的分页模式。
func ValidateAPIResourcePagingMode(ctx context.Context, mode interfaces.PagingMode) error {
	switch mode {
	case "", interfaces.PagingModeSingle, interfaces.PagingModeCursor:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("paging.mode must be either single or cursor")
	}
}

// ValidateResourceCursorKeepAlive 校验游标首请求的租约时长。
func ValidateResourceCursorKeepAlive(ctx context.Context, keepAlive int) error {
	if keepAlive != 0 && (keepAlive < interfaces.MinCursorKeepAliveSec || keepAlive > interfaces.MaxCursorKeepAliveSec) {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("paging.keep_alive_sec must be between %d and %d", interfaces.MinCursorKeepAliveSec, interfaces.MaxCursorKeepAliveSec))
	}
	return nil
}

func apiResourceCursorRequest(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryParams, error) {
	if params.Paging.Cursor != "" || params.Paging.Mode != interfaces.PagingModeCursor {
		return params, nil
	}
	if err := ValidateResourceCursorKeepAlive(ctx, params.Paging.KeepAliveSec); err != nil {
		return nil, err
	}
	request := *params
	var rule *interfaces.APIPagingRule
	if resource.APIDefinition != nil {
		rule = resource.APIDefinition.PagingRule
	}
	if rule == nil {
		request.Paging.Mode = interfaces.PagingModeSingle
		return &request, nil
	}
	if request.Paging.Limit == 0 {
		if rule.DefaultLimit <= 0 || rule.DefaultLimit > int64(math.MaxInt) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails("invalid API paging rule")
		}
		request.Paging.Limit = int(rule.DefaultLimit)
	}
	return &request, nil
}

// queryWithPaging coordinates public paging and maps page errors using the actual execution options.
func (rds *resourceDataService) queryWithPaging(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if params.Aggregation != nil && params.Aggregation.AllowApproximate != nil && params.Aggregation.Aggr != "count_distinct" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("allow_approximate is only supported for count_distinct")
	}
	if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
		return nil, err
	}
	if resource.Category == interfaces.ResourceCategoryAPI {
		if err := ValidateAPIResourcePagingMode(ctx, params.Paging.Mode); err != nil {
			return nil, err
		}
		if err := rds.validateOutputFieldsParams(resource, params); err != nil {
			return nil, err
		}
		var err error
		params, err = apiResourceCursorRequest(ctx, resource, params)
		if err != nil {
			return nil, err
		}
	}
	if resource.Category == interfaces.ResourceCategoryLogicalView {
		if err := rds.validateOutputFieldsParams(resource, params); err != nil {
			return nil, err
		}
		result, err := resourcelogic.QueryLogicalViewWithPaging(ctx, resource, params)
		if err != nil {
			return nil, err
		}

		if result != nil {
			result.Entries = projectAggregateOutputFields(result.Entries, params)
			if result.QuerySource == "" {
				result.QuerySource = resourceQuerySource(resource, params)
			}
		}
		return result, nil
	}
	paginationCategory := resourceDataPaginationCategory(resource, params)
	runner := &resourceDataPageRunner{
		service:     rds,
		resource:    resource,
		querySource: resourceQuerySource(resource, params),
	}

	if params.Paging.Cursor != "" {
		if !resourceDataCursorSupported(resource.Category) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails("cursor paging is not implemented for this resource category")
		}
		result, err := querylogic.ExecuteResourceDataCursorContinuationWithRunner(ctx, resource, nil, params.Paging.Cursor, runner)
		if result != nil {
			result.QuerySource = runner.querySource
		}
		return result, err
	}
	if paginationCategory == interfaces.ResourceCategoryIndex && !isIndexAggregateQuery(params) {
		limit := params.Paging.EffectiveLimit()
		if limit <= interfaces.MaxPageLimit && params.Paging.Offset > interfaces.MaxPageLimit-limit {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("paging.offset + paging.limit must not exceed %d for OpenSearch queries", interfaces.MaxPageLimit))
		}
	}
	if params.Paging.Mode == interfaces.PagingModeCursor {
		if resourceDataCursorSupported(resource.Category) {
			if paginationCategory == interfaces.ResourceCategoryIndex && len(params.Sort) == 0 {
				return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
					WithErrorDetails("sort is required for index cursor paging")
			}
			if paginationCategory == interfaces.ResourceCategoryIndex && isIndexAggregateQuery(params) {
				return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
					WithErrorDetails("cursor paging does not support index aggregation queries")
			}
			result, err := querylogic.ExecuteInitialResourceDataCursorWithCategoryRunner(ctx, resource, nil, paginationCategory, params, runner)
			if result != nil {
				result.QuerySource = runner.querySource
			}
			return result, err
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("cursor paging is not implemented for this resource category")
	}

	page, err := runner.ExecutePage(ctx, params)
	if err != nil {
		return nil, err
	}
	page.Paging = &interfaces.PagingResponse{}
	page.QuerySource = resourceQuerySource(resource, params)
	return page, nil
}

func isIndexAggregateQuery(params *interfaces.ResourceDataQueryParams) bool {
	return params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil
}

func resourceDataPaginationCategory(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) string {
	if resource == nil {
		return ""
	}
	ignoreLocalIndex := resourcelogic.ShouldIgnoreLocalIndex(resource, params)
	if resource.Category == interfaces.ResourceCategoryDataset ||
		resource.Category == interfaces.ResourceCategoryIndex ||
		(resource.Category == interfaces.ResourceCategoryTable &&
			resourcelogic.HasAvailableLocalIndex(resource) && !ignoreLocalIndex) {
		return interfaces.ResourceCategoryIndex
	}
	return resource.Category
}

func resourceQuerySource(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) string {
	ignoreLocalIndex := resourcelogic.ShouldIgnoreLocalIndex(resource, params)
	if resource != nil && resource.Category == interfaces.ResourceCategoryTable &&
		resourcelogic.HasAvailableLocalIndex(resource) && !ignoreLocalIndex {
		return interfaces.ResourceQuerySourceLocalIndex
	}
	return interfaces.ResourceQuerySourceSource
}

func resourceDataCursorSupported(category string) bool {
	return category == interfaces.ResourceCategoryTable ||
		category == interfaces.ResourceCategoryIndex ||
		category == interfaces.ResourceCategoryDataset ||
		category == interfaces.ResourceCategoryFileset ||
		category == interfaces.ResourceCategoryAPI
}

func (rds *resourceDataService) acquireQueryPermit(ctx context.Context, params rate.AcquireParams) (rate.ReleaseFunc, error) {
	release, err := rds.cl.Acquire(params)
	if err == nil {
		return release, nil
	}

	logger.Warnf("Concurrency limit exceeded: catalog=%s, error=%v", params.CatalogID, err)
	status := http.StatusTooManyRequests
	details := "Query concurrency limit exceeded, please retry later"
	var rateErr *rate.RateLimitError
	if errors.As(err, &rateErr) {
		status = rateErr.HTTPStatus
		details = rateErr.Message
	}
	httpErr := httperrors.NewHTTPError(ctx, status, verrors.VegaBackend_Query_ConcurrencyLimitExceeded).
		WithErrorDetails(details)
	otellog.LogError(ctx, "Concurrency limit exceeded", httpErr)
	return nil, httpErr
}

func (rds *resourceDataService) readLocalDocumentPage(ctx context.Context,
	cursor *interfaces.CursorSession, catalog *interfaces.Catalog, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if cursor.ReadSession == nil {
		stream, err := rds.lim.OpenDocumentRead(ctx, resource.LocalIndexName,
			resource, params, time.Duration(cursor.KeepAliveSec)*time.Second)
		if err != nil {
			return nil, err
		}
		cursor.ReadSession = stream
		cursor.ReadIndexName = resource.LocalIndexName
		cursor.CatalogUpdateTime = catalog.UpdateTime
		cursor.ConnectorType = catalog.ConnectorType
	}
	return querylogic.ReadResourceCursorPage(ctx, cursor)
}

func (rds *resourceDataService) executeSourceQueryWithCursor(ctx context.Context, catalog *interfaces.Catalog, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()

	if resource.Category == interfaces.ResourceCategoryAPI {
		return resourcelogic.QueryAPIResource(ctx, resource, params)
	}
	if cursor != nil && cursor.ReadSession != nil {
		if resource.Category == interfaces.ResourceCategoryTable {
			ctx = context.WithoutCancel(ctx)
		}
		return querylogic.ReadResourceCursorPage(ctx, cursor)
	}
	logger.Debugf("executeSourceQuery, resourceID: %s, catalogID: %s, params: %v", resource.ID, resource.CatalogID, params)

	connector, err := rds.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		otellog.LogError(ctx, "Create connector failed", err)
		return nil, connectorCreationError(ctx, err)
	}
	retained := false
	defer func() {
		if !retained {
			_ = connector.Close(ctx)
		}
	}()

	if err := connector.Connect(ctx); err != nil {
		otellog.LogError(ctx, "Connect to data source failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails(fmt.Sprintf("failed to connect to data source: %v", err))
	}

	switch resource.Category {
	case interfaces.ResourceCategoryTable:
		tableConnector, ok := connector.(interfaces.TableConnector)
		if !ok {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
				WithErrorDetails(fmt.Sprintf("connector %s does not support table operations", catalog.ConnectorType))
			otellog.LogError(ctx, "Connector does not support table operations", httpErr)
			return nil, httpErr
		}

		if cursor != nil {
			if reader, ok := tableConnector.(interfaces.TableReadSessionConnector); ok {
				readCtx := context.WithoutCancel(ctx)
				if err := querylogic.OpenResourceTableCursor(readCtx, cursor, tableConnector, reader, resource, params); err != nil {
					return nil, err
				}
				retained = true
				cursor.CatalogUpdateTime = catalog.UpdateTime
				cursor.ConnectorType = catalog.ConnectorType
				return querylogic.ReadResourceCursorPage(readCtx, cursor)
			}
		}
		result, err := tableConnector.ExecuteQuery(ctx, resource, params)
		if err != nil {
			otellog.LogError(ctx, "Execute query failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	case interfaces.ResourceCategoryIndex:
		indexConnector, ok := connector.(interfaces.IndexConnector)
		if !ok {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
				WithErrorDetails(fmt.Sprintf("connector %s does not support index operations", catalog.ConnectorType))
			otellog.LogError(ctx, "Connector does not support index operations", httpErr)
			return nil, httpErr
		}
		if reader, ok := indexConnector.(interfaces.IndexReadSessionConnector); cursor != nil && ok {
			stream, err := reader.OpenIndexRead(ctx, resource.SourceIdentifier, resource, params, time.Duration(cursor.KeepAliveSec)*time.Second)
			if err != nil {
				return nil, err
			}
			retained = true
			cursor.ReadSession = stream
			cursor.ReadConnector = connector
			cursor.ReadIndexName = resource.SourceIdentifier
			cursor.CatalogUpdateTime = catalog.UpdateTime
			cursor.ConnectorType = catalog.ConnectorType
			return querylogic.ReadResourceCursorPage(ctx, cursor)
		}

		result, err := indexConnector.ExecuteQuery(ctx, resource.SourceIdentifier, resource, params)
		if err != nil {
			otellog.LogError(ctx, "Execute query failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	case interfaces.ResourceCategoryFileset:
		fc, ok := connector.(interfaces.FilesetConnector)
		if !ok {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
				WithErrorDetails(fmt.Sprintf("connector %s does not support fileset operations", catalog.ConnectorType))
			otellog.LogError(ctx, "Connector does not support fileset operations", httpErr)
			return nil, httpErr
		}

		// Use ExecuteQuery to obtain the list of files
		result, err := fc.ExecuteQuery(ctx, resource, params)
		if err != nil {
			otellog.LogError(ctx, "Fileset query failed", err)
			return nil, err
		}

		span.SetStatus(codes.Ok, "")
		return result, nil

	default:
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(connector.GetCategory())
		otellog.LogError(ctx, "Connector does not support table operations", httpErr)
		return nil, httpErr
	}

}

// withUnqueryableSourceFields 返回经本地索引查询时用于过滤能力校验的字段集。
// 本地索引的查询 schema 不含 JSON、binary、other 字段，按这类字段过滤原本要到构造条件时
// 才报「not found in schema」，而资源明明声明并返回了该字段（bkn-foundry #3365）。
// 这里按源端字段补回并标记为不可过滤，使校验如实报告「不可过滤」。
// 不修改 fields 本身：条件仍按查询 schema 构造。
func withUnqueryableSourceFields(fields map[string]*interfaces.Property, source []*interfaces.Property) map[string]*interfaces.Property {
	var checked map[string]*interfaces.Property
	for _, property := range source {
		if property == nil || property.Name == "" {
			continue
		}
		if _, ok := fields[property.Name]; ok {
			continue
		}
		if checked == nil {
			checked = make(map[string]*interfaces.Property, len(fields)+1)
			for name, field := range fields {
				checked[name] = field
			}
		}
		off := false
		checked[property.Name] = &interfaces.Property{Name: property.Name, Type: property.Type, Filterable: &off}
	}
	if checked == nil {
		return fields
	}
	return checked
}

// prepareSortParams prepares sort parameters to only include fields defined in resource SchemaDefinition
func (rds *resourceDataService) prepareSortParams(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) *interfaces.ResourceDataQueryParams {
	if resource == nil || params == nil {
		return params
	}

	// Create a field map for quick lookup
	fieldMap := make(map[string]bool)
	for _, prop := range resource.SchemaDefinition {
		fieldMap[prop.Name] = true
	}

	// 显式聚合及 HAVING count(*) 的隐式输出都可以作为排序字段。
	if alias := params.AggregateOutputAlias(); alias != "" {
		fieldMap[alias] = true
		fieldMap["__value"] = true
	}
	// Add GROUP BY fields to field map for aggregation queries
	if params.GroupBy != nil {
		for _, groupByItem := range params.GroupBy {
			fieldMap[groupByItem.Property] = true
		}
	}

	filteredParams := params

	// Filter Sort fields to only include fields defined in SchemaDefinition
	if params.Sort != nil {
		filteredSort := []*interfaces.SortField{}
		for _, sortField := range params.Sort {
			if fieldMap[sortField.Field] {
				filteredSort = append(filteredSort, sortField)
			}
		}
		filteredParams.Sort = filteredSort
	}

	return filteredParams
}

// validateOutputFieldsParams rejects an invalid explicit projection without changing it.
// Logical views resolve detail-query channel metadata in their own binder.
func (rds *resourceDataService) validateOutputFieldsParams(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) error {
	if resource == nil || params == nil || len(params.OutputFields) == 0 {
		return nil
	}
	sourceFields := make(map[string]*interfaces.Property, len(resource.SchemaDefinition))
	for _, prop := range resource.SchemaDefinition {
		if prop != nil && prop.Name != "" {
			sourceFields[prop.Name] = prop
		}
	}
	aggregate := isIndexAggregateQuery(params)
	outputFields := sourceFields
	if aggregate {
		outputFields = make(map[string]*interfaces.Property, len(params.GroupBy)+1)
		for _, group := range params.GroupBy {
			if group != nil && sourceFields[group.Property] != nil {
				outputFields[group.Property] = sourceFields[group.Property]
			}
		}
		if params.Aggregation != nil {
			alias := params.Aggregation.Alias
			if alias == "" {
				alias = "__value"
			}
			outputFields[alias] = &interfaces.Property{Name: alias}
		} else if params.Having != nil && params.Having.Field == "count(*)" {
			outputFields["__value"] = &interfaces.Property{Name: "__value"}
		}
	}
	indexChannel := resourceDataPaginationCategory(resource, params) == interfaces.ResourceCategoryIndex
	for _, name := range params.OutputFields {
		field := outputFields[name]
		if field == nil {
			if name == "_score" && !aggregate && (indexChannel || resource.Category == interfaces.ResourceCategoryLogicalView) {
				continue
			}
			return interfaces.NewOutputFieldError(interfaces.OutputFieldUnknown, name)
		}
	}
	return nil
}

// projectAggregateOutputFields 只裁剪输出列，不改变分组、排序、行数和 total。
func projectAggregateOutputFields(entries []map[string]any, params *interfaces.ResourceDataQueryParams) []map[string]any {
	if params == nil || len(params.OutputFields) == 0 || !isIndexAggregateQuery(params) {
		return entries
	}
	projected := make([]map[string]any, len(entries))
	for i, entry := range entries {
		row := make(map[string]any, len(params.OutputFields))
		for _, name := range params.OutputFields {
			if value, ok := entry[name]; ok {
				row[name] = value
			}
		}
		projected[i] = row
	}
	return projected
}

// MapQueryError 在对外查询入口将已识别的查询错误映射为 HTTP 错误。
// 不能映射的错误返回 nil，由入口负责未知故障兜底；内部执行路径保留原始错误。
func MapQueryError(ctx context.Context, err error, invalidParameterCode string) *httperrors.HTTPError {
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr
	}
	var sourceReadForbidden *interfaces.SourceReadForbiddenError
	if errors.As(err, &sourceReadForbidden) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Resource_SourceReadForbidden)
	}
	if httpErr := query_error.DecimalIndexHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if httpErr := query_error.ExecutionBudgetHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if httpErr := query_error.TemporalRangeHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	var stored *interfaces.StoredConditionBuildError
	if errors.As(err, &stored) {
		return nil
	}
	var output *interfaces.OutputFieldError
	if errors.As(err, &output) {
		code := verrors.VegaBackend_Query_InvalidParameter_OutputField
		switch output.Reason {
		case interfaces.OutputFieldUnsupported:
			code = verrors.VegaBackend_Query_UnsupportedOutputField
		case interfaces.OutputFieldNoneQueryable:
			code = verrors.VegaBackend_Query_NoQueryableFields
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, code).WithErrorDetails(output.Error())
	}
	if httpErr := query_error.KeywordLimitHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if reason, ok := interfaces.RequestSideQueryError(err); ok {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, invalidParameterCode).
			WithErrorDetails(reason)
	}
	return nil
}
