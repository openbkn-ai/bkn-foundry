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
	"maps"
	"math"
	"net/http"
	"slices"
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
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_error"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

var (
	rdServiceOnce sync.Once
	rdService     interfaces.ResourceDataService
)

type resourceDataService struct {
	appSetting *common.AppSetting
	cf         interfaces.ConnectorFactory
	lim        interfaces.LocalIndexManager
	cs         interfaces.CatalogService
	rs         interfaces.ResourceService
	mfs        interfaces.ModelFactoryService
	cl         query_control.ConcurrencyLimiter
}

type resourceDataPageRunner struct {
	service     *resourceDataService
	res         *interfaces.Resource
	querySource string
}

// ExecutePage 使用实际页参数记录查询来源并映射执行错误，兼容游标恢复的执行选项。
func (runner *resourceDataPageRunner) ExecutePage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	// 续页保持首屏的执行通道。索引撤销后不能换到源端继续读取。
	if session != nil && session.PaginationCategory != interfaces.ResourceCategoryIndex &&
		resourceQuerySource(runner.res, params) == interfaces.ResourceQueryFromLocalIndex {
		params.IgnoreLocalIndex = new(true)
	}
	runner.querySource = resourceQuerySource(runner.res, params)
	if session != nil && session.PaginationCategory != resourceDataPaginationCategory(runner.res, params) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged)
	}
	var page *interfaces.ResourceDataQueryResult
	var err error
	httpAPI := runner.res.Category == interfaces.ResourceCategoryAPI && runner.querySource == interfaces.ResourceQueryFromSource
	if httpAPI {
		if runner.service.cl != nil {
			release, err := query_control.AcquireQueryPermit(ctx, runner.service.cl, query_control.AcquireParams{CatalogID: runner.res.CatalogID})
			if err != nil {
				return nil, err
			}
			defer release()
		}
		// API 扩展负责加载 Catalog。
		page, err = resourcelogic.QueryAPIResource(ctx, runner.res, params)
	} else {
		page, err = runner.service.queryWithCursor(ctx, runner.res, params, session)
	}
	if err != nil {
		invalidCode := verrors.VegaBackend_Query_InvalidParameter
		if runner.querySource == interfaces.ResourceQueryFromLocalIndex {
			invalidCode = verrors.VegaBackend_Resource_InvalidParameter
		}
		if httpErr := MapQueryError(ctx, err, invalidCode); httpErr != nil {
			return nil, httpErr
		}
	}
	if page != nil && httpAPI {
		page.IsSorted = false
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

func tableConnectorUnavailableError(ctx context.Context) *httperrors.HTTPError {
	return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
		WithErrorDetails("source connector is unavailable")
}

// NewResourceDataService creates a new ResourceDataService.
func NewResourceDataService(appSetting *common.AppSetting) interfaces.ResourceDataService {
	query_control.ConfigureCursorSessions(appSetting.QuerySetting.CursorMaxSessions, appSetting.QuerySetting.CursorMaxSessionsPerAccount)
	rdServiceOnce.Do(func() {
		datasetService := dataset.NewDatasetService(appSetting)
		localIndexManager := local_index.NewLocalIndexManager(appSetting)
		rdService = &resourceDataService{
			appSetting: appSetting,
			cf:         factory.NewConnectorFactory(appSetting),
			lim:        localIndexManager,
			cs:         catalog.NewCatalogService(appSetting),
			rs:         resourcelogic.NewResourceService(appSetting, datasetService),
			mfs:        model_factory.NewModelFactoryService(appSetting),
			cl:         query_control.QueryConcurrencyLimiter(appSetting.RateLimitingSetting.Concurrency),
		}
	})
	return rdService
}

// QuerySourcePage 执行一页物理资源查询，使用视图服务传入的可选游标会话。
func (rds *resourceDataService) QuerySourcePage(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession, catalog *interfaces.Catalog) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List resource documents")
	defer span.End()

	if err := validateCalendarGroupByFields(ctx, params.GroupBy, res.SchemaDefinition); err != nil {
		return nil, err
	}
	params, err := prepareResourceDataFields(res, params)
	if err != nil {
		return nil, mapResourceDataFieldPreparationError(ctx, err)
	}
	readsFromSource := resourceQuerySource(res, params) == interfaces.ResourceQueryFromSource
	if readsFromSource {
		prepared, err := prepareSourceSort(res, params)
		if err != nil {
			return nil, err
		}
		params = prepared
	}
	result, err := rds.queryCatalogPage(ctx, res, catalog, params, session)
	if err != nil {
		return result, err
	}
	// 在视图重命名结果行键前，按物理列类型处理源端 JSON。
	if result != nil && readsFromSource && res.Category == interfaces.ResourceCategoryTable {
		NormalizeSQLJSONValues(result)
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

func (rds *resourceDataService) queryWithCursor(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List resource documents")
	defer span.End()

	readsFromLocalIndex := resourceQuerySource(res, params) == interfaces.ResourceQueryFromLocalIndex
	if err := validateResourceReadIndex(ctx, res, readsFromLocalIndex); err != nil {
		return nil, err
	}
	// The enclosing public query has already passed its Resource query PEP.
	// Loading the owning Catalog here is only needed to obtain execution
	// configuration, not to expose the Catalog itself. A public Catalog read
	// would incorrectly require catalog:view_detail and prevent a direct
	// Resource grant from being usable.
	catalog, err := rds.cs.InternalGetByID(ctx, res.CatalogID, false)
	if err != nil {
		var catalogErr *httperrors.HTTPError
		localCatalogMissing := readsFromLocalIndex && errors.As(err, &catalogErr) && catalogErr.ErrorCode == verrors.VegaBackend_Catalog_NotFound
		if !localCatalogMissing {
			return nil, resourceDataCatalogError(ctx, err)
		}
	}
	result, err := rds.queryCatalogPage(ctx, res, catalog, params, cursor)
	if err == nil {
		span.SetStatus(codes.Ok, "")
	}
	return result, err
}

func isRetainedPhysicalSource(res *interfaces.Resource, cursor *interfaces.CursorSession, readsFromLocalIndex bool) bool {
	return !readsFromLocalIndex && cursor != nil && cursor.ReadSession != nil &&
		(res.Category == interfaces.ResourceCategoryTable || res.Category == interfaces.ResourceCategoryIndex)
}

func resourceDataCatalogError(ctx context.Context, err error) *httperrors.HTTPError {
	otellog.LogError(ctx, "Get catalog failed", err)
	var failure *httperrors.HTTPError
	if errors.As(err, &failure) && failure.HTTPCode == http.StatusServiceUnavailable && failure.ErrorCode == verrors.VegaBackend_Resource_InternalError {
		return tableConnectorUnavailableError(ctx)
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
		WithErrorDetails("failed to get catalog")
}

func validateResourceReadIndex(ctx context.Context, res *interfaces.Resource, readsFromLocalIndex bool) error {
	if readsFromLocalIndex && res.LocalIndexName == "" {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_MetadataUnavailable).
			WithErrorDetails("resource local index is missing")
	}
	return nil
}

func (rds *resourceDataService) queryCatalogPage(ctx context.Context, res *interfaces.Resource, catalog *interfaces.Catalog,
	params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (result *interfaces.ResourceDataQueryResult, err error) {
	defer func() {
		if err == nil && result != nil {
			category := resourceDataPaginationCategory(res, params)
			// 索引单次查询已报告实际排序状态，游标及源端读取使用生效后的排序项。
			if cursor != nil || category == interfaces.ResourceCategoryTable || category == interfaces.ResourceCategoryFileset {
				result.IsSorted = len(params.Sort) > 0
			}
			// 保留源端完整聚合形态，分页完成后只裁剪调用方选择的结果列。
			result.Entries = projectAggregateOutputFields(result.Entries, params)
		}
	}()

	logger.Debugf("Query, resourceID: %s, params: %v", res.ID, params)
	ignoreLocalIndex := resourcelogic.ShouldIgnoreLocalIndex(res, params)
	readsFromLocalIndex := usesManagedIndex(res, ignoreLocalIndex)
	if err := validateResourceReadIndex(ctx, res, readsFromLocalIndex); err != nil {
		return nil, err
	}
	if catalog == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_CatalogNotFound).
			WithErrorDetails(fmt.Sprintf("catalog %s not found", res.CatalogID))
		otellog.LogError(ctx, "Catalog not found", httpErr)
		return nil, httpErr
	}
	if catalog.ID != "" && catalog.ID != res.CatalogID {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("catalog does not match the resource")
	}
	if !catalog.Enabled {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
		otellog.LogError(ctx, "Catalog is disabled", httpErr)
		return nil, httpErr
	}
	if cursor != nil && cursor.ReadSession != nil {
		var indexName string
		switch {
		case readsFromLocalIndex:
			indexName = res.LocalIndexName
		case res.Category == interfaces.ResourceCategoryIndex:
			indexName = res.SourceIdentifier
		}
		if err := validateResourceCursorCatalog(ctx, catalog, cursor, indexName); err != nil {
			return nil, err
		}
	}
	if isRetainedPhysicalSource(res, cursor, readsFromLocalIndex) {
		if err := rds.ensureSourceConnectorAvailable(ctx, catalog); err != nil {
			return nil, err
		}
	}
	if !readsFromLocalIndex {
		// 新查询使用解密后的副本建连，续页校验凭据后沿用已打开的连接。
		executionCatalog, err := rds.cs.PrepareCatalogForExecution(ctx, catalog)
		if err != nil {
			return nil, resourceDataCatalogError(ctx, err)
		}
		catalog = executionCatalog
	}

	maxConcurrentQueries := int64(0)
	if res.Category != interfaces.ResourceCategoryLogicalView {
		if concurrent, existsInCatalog := catalog.ConnectorCfg["concurrent"]; existsInCatalog {
			if value, ok := common.NumberAsInt64(concurrent); ok {
				maxConcurrentQueries = value
			}
		}
	}

	if rds.cl != nil {
		release, acquireErr := query_control.AcquireQueryPermit(ctx, rds.cl, query_control.AcquireParams{
			CatalogID:            res.CatalogID,
			MaxConcurrentQueries: maxConcurrentQueries,
		})
		if acquireErr != nil {
			return nil, acquireErr
		}
		defer release()
	}

	// 已打开的索引快照保存了首屏解析后的查询。
	if cursor == nil || cursor.ReadSession == nil || (!readsFromLocalIndex && res.Category != interfaces.ResourceCategoryIndex) {
		params, err = rds.prepareQueryParams(ctx, res, params, ignoreLocalIndex)
		if err != nil {
			return nil, err
		}
	}

	if readsFromLocalIndex {
		var result *interfaces.ResourceDataQueryResult
		var err error
		if cursor != nil {
			result, err = rds.readLocalDocumentPage(ctx, cursor, catalog, res, params)
		} else {
			result, err = rds.lim.ListDocuments(ctx, res.LocalIndexName, res, params)
		}
		if err != nil {
			otellog.LogError(ctx, "Query resource data from local index failed", err)
			return nil, err
		}

		result.Entries = normalizeIndexedUnavailableQueryValues(result.Entries, res, params)
		return result, nil
	}

	switch res.Category {
	case interfaces.ResourceCategoryTable:
		if !isIndexAggregateQuery(params) && slices.Contains(params.OutputFields, interfaces.FieldScore) {
			sourceParams := *params
			sourceParams.OutputFields = slices.DeleteFunc(slices.Clone(params.OutputFields), func(name string) bool {
				return name == interfaces.FieldScore
			})
			params = &sourceParams
		}

		if cursor != nil && cursor.ReadSession != nil {
			result, err = resumeTableSourcePage(ctx, cursor)
		} else {
			var connector interfaces.TableConnector
			connector, err = rds.prepareTableSourceConnector(ctx, catalog)
			if err == nil {
				result, err = executeTableSourcePage(ctx, connector, catalog, res, params, cursor)
			}
		}
		if err != nil {
			otellog.LogError(ctx, "Query table data failed", err)
			return nil, err
		}

		normalized, normalizeErr := normalizeBinaryQueryValues(result.Entries, res, params)
		if normalizeErr != nil {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("binary query result normalization failed")
		}
		result.Entries = normalized
		return result, nil

	case interfaces.ResourceCategoryIndex:
		if cursor != nil && cursor.ReadSession != nil {
			result, err = resumeIndexSourcePage(ctx, cursor)
		} else {
			var connector interfaces.IndexConnector
			connector, err = rds.prepareIndexSourceConnector(ctx, catalog)
			if err == nil {
				result, err = executeIndexSourcePage(ctx, connector, catalog, res, params, cursor)
			}
		}
		if err != nil {
			otellog.LogError(ctx, "Query index data failed", err)
			return nil, err
		}

		return result, nil

	case interfaces.ResourceCategoryLogicalView:
		session := query_control.LookupStructuredResourceCursor(ctx, res.ID, params.Paging.Cursor)
		result, err := resourcelogic.QueryLogicalViewWithPaging(ctx, res, params, session)
		if err != nil {
			otellog.LogError(ctx, "Query logical view data failed", err)
			return nil, err
		}

		return result, nil

	case interfaces.ResourceCategoryFileset:
		connector, err := rds.prepareFilesetSourceConnector(ctx, catalog)
		if err != nil {
			return nil, err
		}
		result, err := executeFilesetSourcePage(ctx, connector, res, params)
		if err != nil {
			otellog.LogError(ctx, "Query fileset data failed", err)
			return nil, err
		}

		return result, nil

	default:
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(res.Category)
		otellog.LogError(ctx, "Unsupported resource category", httpErr)
		return nil, httpErr
	}
}

func normalizeBinaryQueryValues(entries []map[string]any, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) ([]map[string]any, error) {
	if res == nil {
		return entries, nil
	}
	binaryFields := make([]*interfaces.Property, 0)
	for _, prop := range res.SchemaDefinition {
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

// prepareQueryParams 构造查询条件并解析向量输入。
func (rds *resourceDataService) prepareQueryParams(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, ignoreLocalIndex bool) (*interfaces.ResourceDataQueryParams, error) {
	querySchema := res.SchemaDefinition
	// 可读状态未就绪时，Dataset 查询沿用资源的 Schema。
	useIndexSchema := usesManagedIndex(res, ignoreLocalIndex) && resourcelogic.HasAvailableLocalIndex(res)
	if useIndexSchema {
		var err error
		querySchema, err = rds.lim.SchemaForQuery(res.SchemaDefinition)
		if err != nil {
			return nil, fmt.Errorf("prepare local index query schema: %w", err)
		}
	}
	fieldMap := map[string]*interfaces.Property{}
	for _, prop := range querySchema {
		fieldMap[prop.Name] = prop
	}
	normalized, err := filter_condition.NormalizeHavingTemporalValues(params, fieldMap)
	if err != nil {
		var zoneErr *interfaces.ServerTimeZoneError
		if errors.As(err, &zoneErr) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails(zoneErr.Error())
		}
		if httpErr := query_error.TemporalFormatHTTPError(ctx, err, verrors.VegaBackend_Resource_InvalidParameter); httpErr != nil {
			return nil, httpErr.WithErrorDetails(err.Error())
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
	}
	params = normalized

	// Reject disabled fields before vector resolution can call the model service.
	filterFields := fieldMap
	if useIndexSchema {
		filterFields = WithUnqueryableSourceFields(fieldMap, res.SchemaDefinition)
	}
	if err := validateResourceFilterFields(params, filterFields); err != nil {
		var stored *interfaces.StoredConditionBuildError
		if errors.As(err, &stored) {
			return nil, err
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
	}

	if err := validateFilterChannel(ctx, res, params.FixedFilterCondCfg, ignoreLocalIndex); err != nil {
		return nil, interfaces.NewStoredConditionBuildError(err)
	}
	if err := validateFilterChannel(ctx, res, params.FilterCondCfg, ignoreLocalIndex); err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(err.Error())
	}

	if err := rds.validateOutputFieldsParams(res, params); err != nil {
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
			if httpErr := query_error.TemporalFormatHTTPError(ctx, err, verrors.VegaBackend_Resource_InvalidParameter); httpErr != nil {
				return nil, httpErr.WithErrorDetails(err.Error())
			}
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(err.Error())
		}
	}

	if params.FixedFilterCondCfg != nil {
		if err := rds.resolveVectorConditions(ctx, res, params.FixedFilterCondCfg, ignoreLocalIndex); err != nil {
			otellog.LogError(ctx, "Resolve stored view vector condition failed", err)
			if _, invalid := interfaces.RequestSideQueryError(err); invalid {
				return nil, interfaces.NewStoredConditionBuildError(err)
			}
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails("stored view filter_condition cannot be resolved")
		}
	}
	if err := rds.resolveVectorConditions(ctx, res, params.FilterCondCfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Resolve vector condition failed", err)
		if reason, invalid := interfaces.RequestSideQueryError(err); invalid {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).WithErrorDetails(reason)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails("vector query could not be resolved")
	}

	if fixedActual != nil {
		// 输入中的条件保持独立，合并结果只用于本次执行。
		prepared := *params
		params = &prepared
		if actualFilterCond == nil {
			actualFilterCond = fixedActual
		} else {
			actualFilterCond = &filter_condition.AndCond{
				Cfg: &interfaces.FilterCondCfg{
					Operation: filter_condition.OperationAnd,
					SubConds:  []*interfaces.FilterCondCfg{params.FixedFilterCondCfg, params.FilterCondCfg},
				},
				SubConds: []interfaces.FilterCondition{fixedActual, actualFilterCond},
			}
		}
	}
	params.FixedActualFilterCond = fixedActual
	params.ActualFilterCond = actualFilterCond
	return params, nil
}

func validateFilterChannel(ctx context.Context, res *interfaces.Resource, cfg *interfaces.FilterCondCfg, ignoreLocalIndex bool) error {
	if err := validateFulltextConditions(res, cfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Full-text condition rejected", err)
		return err
	}
	if err := validateVectorIndexConditions(res, cfg, ignoreLocalIndex); err != nil {
		otellog.LogError(ctx, "Vector index condition rejected", err)
		return err
	}
	return nil
}

func normalizeIndexedUnavailableQueryValues(entries []map[string]any, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) []map[string]any {
	if res == nil || res.Category == interfaces.ResourceCategoryDataset {
		return entries
	}
	unavailableFields := make([]*interfaces.Property, 0)
	for _, prop := range res.SchemaDefinition {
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
	session := lookupResourceDataContinuation(ctx, resourceID, params)
	res, err := rds.rs.GetAuthorizedResource(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA)
	if err != nil {
		query_control.InvalidateBoundResourceDataSession(ctx, resourceID, session, err)
		return nil, "", err
	}
	if res == nil {
		err := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
		query_control.InvalidateBoundResourceDataSession(ctx, resourceID, session, err)
		return nil, "", err
	}
	category := res.Category
	warning, err := resourcelogic.EnsureResourceQueryable(ctx, res)
	if err != nil {
		query_control.InvalidateBoundResourceDataSession(ctx, resourceID, session, err)
		return nil, category, err
	}
	if warning != "" {
		otellog.LogWarn(ctx, "Query hit deprecated resource: "+warning)
	}
	if err := ValidateResourceDataRequest(ctx, params, res); err != nil {
		return nil, category, err
	}
	result, err := rds.executeQueryWithPaging(ctx, res, params, session)
	if err == nil && result != nil && warning != "" && !slices.Contains(result.Warnings, warning) {
		result.Warnings = append([]string{warning}, result.Warnings...)
	}
	return result, category, err
}

// QueryWithPaging authorizes and queries a resource already loaded by its caller.
func (rds *resourceDataService) QueryWithPaging(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	session := lookupResourceDataContinuation(ctx, res.ID, params)
	if err := rds.rs.CheckResourcePermission(ctx, res.ID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		query_control.InvalidateBoundResourceDataSession(ctx, res.ID, session, err)
		return nil, mapResourceDataQueryError(ctx, err)
	}
	if err := validateCalendarGroupByFields(ctx, params.GroupBy, res.SchemaDefinition); err != nil {
		return nil, err
	}
	params, err := prepareResourceDataFields(res, params)
	if err != nil {
		return nil, mapResourceDataFieldPreparationError(ctx, err)
	}
	return rds.executeQueryWithPaging(ctx, res, params, session)
}

func lookupResourceDataContinuation(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) *interfaces.CursorSession {
	if params == nil {
		return nil
	}
	return query_control.LookupStructuredResourceCursor(ctx, resourceID, params.Paging.Cursor)
}

func (rds *resourceDataService) executeQueryWithPaging(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	result, err := rds.queryWithPaging(ctx, res, params, session)
	if err == nil {
		// 索引和 Dataset 可能返回已解码的字符串，逻辑视图由扩展处理实际查询通道。
		if result != nil && result.QuerySource == interfaces.ResourceQueryFromSource &&
			res.Category == interfaces.ResourceCategoryTable {
			NormalizeSQLJSONValues(result)
		}
		if result != nil && params.Paging.Cursor == "" && !params.NeedTotal {
			result.TotalCount = nil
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

func mapResourceDataFieldPreparationError(ctx context.Context, err error) error {
	var stored *interfaces.StoredConditionBuildError
	if errors.As(err, &stored) {
		return err
	}
	return mapResourceDataQueryError(ctx, err)
}

// NormalizeSQLJSONValues 原地归一化 SQL 结果中 JSON 列的顶层 null，保留其他 JSON 文本。
// 调用方应在重命名结果行键之前使用对应的字段类型。
func NormalizeSQLJSONValues(result *interfaces.ResourceDataQueryResult) {
	for _, column := range result.Columns {
		if column.Type != interfaces.DataType_Json {
			continue
		}
		for _, entry := range result.Entries {
			if value, exists := entry[column.Name]; exists {
				entry[column.Name] = common.JSONSourceValueText(value)
			}
		}
	}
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

func apiResourceCursorRequest(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryParams, error) {
	if params.Paging.Cursor != "" || params.Paging.Mode != interfaces.PagingModeCursor {
		return params, nil
	}
	if err := ValidateResourceCursorKeepAlive(ctx, params.Paging.KeepAliveSec); err != nil {
		return nil, err
	}
	request := *params
	var rule *interfaces.APIPagingRule
	if res.APIDefinition != nil {
		rule = res.APIDefinition.PagingRule
	}
	if rule == nil {
		request.Paging.Mode = interfaces.PagingModeSingle
		// Keep the source route when an unpaged API handles a cursor request as a single read.
		if resourceQuerySource(res, &request) == interfaces.ResourceQueryFromLocalIndex {
			request.IgnoreLocalIndex = new(true)
		}
		return &request, nil
	}
	if request.Paging.Limit == 0 {
		if rule.DefaultLimit <= 0 || rule.DefaultLimit > int64(math.MaxInt) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails("invalid API paging rule")
		}
		request.Paging.Limit = int(rule.DefaultLimit)
	}
	// 游标的页长只是读取粒度，调用方按 next_cursor 读完全部数据；超过资源单页上限时按上限翻页，
	// 不拒绝整个读取。单页读取的页长就是结果条数，超限仍由 API 扩展拒绝，避免悄悄少返回。
	if rule.MaxLimit > 0 && int64(request.Paging.Limit) > rule.MaxLimit {
		request.Paging.Limit = int(rule.MaxLimit)
	}
	return &request, nil
}

// queryWithPaging coordinates public paging and maps page errors using the actual execution options.
func (rds *resourceDataService) queryWithPaging(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	if params.Aggregation != nil && params.Aggregation.AllowApproximate != nil && params.Aggregation.Aggr != "count_distinct" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("allow_approximate is only supported for count_distinct")
	}
	if _, err := resourcelogic.EnsureResourceQueryable(ctx, res); err != nil {
		query_control.InvalidateBoundResourceDataSession(ctx, res.ID, session, err)
		return nil, err
	}
	paginationCategory := resourceDataPaginationCategory(res, params)
	if paginationCategory == interfaces.ResourceCategoryAPI {
		if err := ValidateAPIResourcePagingMode(ctx, params.Paging.Mode); err != nil {
			return nil, err
		}
		if err := rds.validateOutputFieldsParams(res, params); err != nil {
			return nil, err
		}
		var err error
		params, err = apiResourceCursorRequest(ctx, res, params)
		if err != nil {
			return nil, err
		}
	}
	if res.Category == interfaces.ResourceCategoryLogicalView {
		if err := rds.validateOutputFieldsParams(res, params); err != nil {
			return nil, err
		}
		result, err := resourcelogic.QueryLogicalViewWithPaging(ctx, res, params, session)
		if err != nil {
			return nil, err
		}

		if result != nil {
			result.Entries = projectAggregateOutputFields(result.Entries, params)
			if result.QuerySource == "" {
				result.QuerySource = interfaces.ResourceQueryFromSource
			}
		}
		return result, nil
	}
	return rds.queryResourcePages(ctx, res, params, paginationCategory)
}

// QueryLocalIndexWithPaging executes the index path selected by the authorized logical-view service.
func (rds *resourceDataService) QueryLocalIndexWithPaging(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if params.Paging.Cursor == "" && resourceQuerySource(res, params) != interfaces.ResourceQueryFromLocalIndex {
		return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_NotQueryable).
			WithErrorDetails("resource has no readable local index")
	}
	params, err := prepareResourceDataFields(res, params)
	if err != nil {
		return nil, mapResourceDataFieldPreparationError(ctx, err)
	}
	return rds.queryResourcePages(ctx, res, params, interfaces.ResourceCategoryIndex)
}

func (rds *resourceDataService) queryResourcePages(ctx context.Context, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, paginationCategory string) (*interfaces.ResourceDataQueryResult, error) {
	runner := &resourceDataPageRunner{
		service:     rds,
		res:         res,
		querySource: resourceQuerySource(res, params),
	}

	if params.Paging.Cursor != "" {
		if !resourceDataCursorSupported(paginationCategory) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails("cursor paging is not implemented for this resource category")
		}
		result, err := query_control.ExecuteResourceDataCursorContinuation(ctx, res, nil, params.Paging.Cursor, runner)
		if result != nil {
			result.QuerySource = runner.querySource
		}
		return result, err
	}
	if runner.querySource == interfaces.ResourceQueryFromSource {
		// 在创建源端游标会话前校验排序，续页复用首屏保存的参数。
		prepared, err := prepareSourceSort(res, params)
		if err != nil {
			return nil, err
		}
		params = prepared
	}
	if paginationCategory == interfaces.ResourceCategoryIndex && !isIndexAggregateQuery(params) {
		limit := params.Paging.EffectiveLimit()
		if limit <= interfaces.MaxPageLimit && params.Paging.Offset > interfaces.MaxPageLimit-limit {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("paging.offset + paging.limit must not exceed %d for OpenSearch queries", interfaces.MaxPageLimit))
		}
	}
	if params.Paging.Mode == interfaces.PagingModeCursor {
		if resourceDataCursorSupported(paginationCategory) {
			if paginationCategory == interfaces.ResourceCategoryIndex && len(params.Sort) == 0 {
				return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
					WithErrorDetails("sort is required for index cursor paging")
			}
			if paginationCategory == interfaces.ResourceCategoryIndex && isIndexAggregateQuery(params) {
				return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
					WithErrorDetails("cursor paging does not support index aggregation queries")
			}
			result, err := query_control.ExecuteInitialResourceDataCursor(ctx, res, nil, paginationCategory, params, runner)
			if result != nil {
				result.QuerySource = runner.querySource
			}
			return result, err
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("cursor paging is not implemented for this resource category")
	}

	page, err := runner.ExecutePage(ctx, params, nil)
	if err != nil {
		return nil, err
	}
	page.Paging = &interfaces.PagingResponse{}
	page.QuerySource = resourceQuerySource(res, params)
	return page, nil
}

func isIndexAggregateQuery(params *interfaces.ResourceDataQueryParams) bool {
	return params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil
}

func resourceDataPaginationCategory(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) string {
	if res == nil {
		return ""
	}
	if resourceQuerySource(res, params) == interfaces.ResourceQueryFromLocalIndex {
		return interfaces.ResourceCategoryIndex
	}
	return res.Category
}

func usesManagedIndex(res *interfaces.Resource, ignoreLocalIndex bool) bool {
	if res == nil {
		return false
	}
	if res.Category == interfaces.ResourceCategoryDataset {
		return true
	}
	return !ignoreLocalIndex && resourcelogic.HasAvailableLocalIndex(res) &&
		(res.Category == interfaces.ResourceCategoryTable || res.Category == interfaces.ResourceCategoryAPI || resourcelogic.IsSQLView(res))
}

func resourceQuerySource(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) string {
	if usesManagedIndex(res, resourcelogic.ShouldIgnoreLocalIndex(res, params)) {
		return interfaces.ResourceQueryFromLocalIndex
	}
	return interfaces.ResourceQueryFromSource
}

func resourceDataCursorSupported(category string) bool {
	return category == interfaces.ResourceCategoryTable ||
		category == interfaces.ResourceCategoryIndex ||
		category == interfaces.ResourceCategoryFileset ||
		category == interfaces.ResourceCategoryAPI
}

func (rds *resourceDataService) readLocalDocumentPage(ctx context.Context,
	cursor *interfaces.CursorSession, catalog *interfaces.Catalog, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if cursor.ReadSession == nil {
		stream, err := rds.lim.OpenDocumentRead(ctx, res.LocalIndexName,
			res, params, time.Duration(cursor.KeepAliveSec)*time.Second)
		if err != nil {
			return nil, err
		}
		query_control.BindResourceDataIndexRead(cursor, stream, nil, catalog, res.LocalIndexName, res.LocalIndexStatus)
	}
	return query_control.ReadResourceCursorPage(ctx, cursor)
}

func (rds *resourceDataService) prepareTableSourceConnector(ctx context.Context, catalog *interfaces.Catalog) (interfaces.TableConnector, error) {
	connector, err := rds.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		otellog.LogError(ctx, "Create connector failed", err)
		if errors.Is(err, factory.ErrConnectorUnavailable) {
			return nil, tableConnectorUnavailableError(ctx)
		}
		return nil, connectorCreationError(ctx, err)
	}
	tableConnector, ok := connector.(interfaces.TableConnector)
	if !ok {
		if connector != nil {
			_ = connector.Close(ctx)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(fmt.Sprintf("connector %s does not support table operations", catalog.ConnectorType))
	}
	if err := tableConnector.Connect(ctx); err != nil {
		_ = tableConnector.Close(ctx)
		otellog.LogError(ctx, "Connect to data source failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("failed to connect to data source")
	}
	return tableConnector, nil
}

func (rds *resourceDataService) prepareIndexSourceConnector(ctx context.Context, catalog *interfaces.Catalog) (interfaces.IndexConnector, error) {
	connector, err := rds.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		otellog.LogError(ctx, "Create connector failed", err)
		return nil, connectorCreationError(ctx, err)
	}
	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		if connector != nil {
			_ = connector.Close(ctx)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(fmt.Sprintf("connector %s does not support index operations", catalog.ConnectorType))
	}
	if err := indexConnector.Connect(ctx); err != nil {
		_ = indexConnector.Close(ctx)
		otellog.LogError(ctx, "Connect to data source failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("failed to connect to data source")
	}
	return indexConnector, nil
}

func (rds *resourceDataService) prepareFilesetSourceConnector(ctx context.Context, catalog *interfaces.Catalog) (interfaces.FilesetConnector, error) {
	connector, err := rds.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		otellog.LogError(ctx, "Create connector failed", err)
		return nil, connectorCreationError(ctx, err)
	}
	filesetConnector, ok := connector.(interfaces.FilesetConnector)
	if !ok {
		if connector != nil {
			_ = connector.Close(ctx)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(fmt.Sprintf("connector %s does not support fileset operations", catalog.ConnectorType))
	}
	if err := filesetConnector.Connect(ctx); err != nil {
		_ = filesetConnector.Close(ctx)
		otellog.LogError(ctx, "Connect to data source failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("failed to connect to data source")
	}
	return filesetConnector, nil
}

func validateResourceCursorCatalog(ctx context.Context, catalog *interfaces.Catalog, cursor *interfaces.CursorSession, indexName string) error {
	if catalog.ID != cursor.CatalogID || catalog.UpdateTime != cursor.CatalogUpdateTime ||
		catalog.ConnectorType != cursor.ConnectorType || indexName != cursor.ReadIndexName {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged)
	}
	return nil
}

func resumeTableSourcePage(ctx context.Context, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()

	return query_control.ReadResourceCursorPage(context.WithoutCancel(ctx), cursor)
}

func resumeIndexSourcePage(ctx context.Context, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()

	return query_control.ReadResourceCursorPage(ctx, cursor)
}

func (rds *resourceDataService) ensureSourceConnectorAvailable(ctx context.Context, catalog *interfaces.Catalog) error {
	availability := rds.cf.GetConnectorAvailability(catalog.ConnectorType)
	if !availability.Available {
		if catalog.Category == interfaces.ConnectorCategoryTable && availability.RequiredEdition == "" {
			return tableConnectorUnavailableError(ctx)
		}
		return connectorCreationError(ctx, factory.ErrConnectorEntitlementDenied)
	}
	if !availability.Enabled {
		return connectorCreationError(ctx, factory.ErrConnectorDisabled)
	}
	return nil
}

func executeTableSourcePage(ctx context.Context, connector interfaces.TableConnector, catalog *interfaces.Catalog,
	res *interfaces.Resource, params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()

	retained := false
	defer func() {
		if !retained {
			_ = connector.Close(ctx)
		}
	}()
	if reader, ok := connector.(interfaces.TableReadSessionConnector); cursor != nil && ok {
		readCtx := context.WithoutCancel(ctx)
		if err := query_control.OpenResourceTableCursor(readCtx, cursor, connector, reader, res, params); err != nil {
			return nil, err
		}
		retained = true
		cursor.CatalogUpdateTime = catalog.UpdateTime
		cursor.ConnectorType = catalog.ConnectorType
		return query_control.ReadResourceCursorPage(readCtx, cursor)
	}
	result, err := connector.ExecuteQuery(ctx, res, params)
	if err != nil {
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

func executeIndexSourcePage(ctx context.Context, connector interfaces.IndexConnector, catalog *interfaces.Catalog,
	res *interfaces.Resource, params *interfaces.ResourceDataQueryParams, cursor *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()

	retained := false
	defer func() {
		if !retained {
			_ = connector.Close(ctx)
		}
	}()
	if reader, ok := connector.(interfaces.IndexReadSessionConnector); cursor != nil && ok {
		stream, err := reader.OpenIndexRead(ctx, res.SourceIdentifier, res, params, time.Duration(cursor.KeepAliveSec)*time.Second)
		if err != nil {
			return nil, err
		}
		retained = true
		query_control.BindResourceDataIndexRead(cursor, stream, connector, catalog, res.SourceIdentifier, "")
		return query_control.ReadResourceCursorPage(ctx, cursor)
	}
	result, err := connector.ExecuteQuery(ctx, res.SourceIdentifier, res, params)
	if err != nil {
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

func executeFilesetSourcePage(ctx context.Context, connector interfaces.FilesetConnector, res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Query data")
	defer span.End()
	defer func() { _ = connector.Close(ctx) }()

	result, err := connector.ExecuteQuery(ctx, res, params)
	if err != nil {
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

// WithUnqueryableSourceFields 返回经本地索引查询时用于过滤能力校验的字段集。
// 本地索引的查询 schema 不含 JSON、binary、other 字段，按这类字段过滤原本要到构造条件时
// 才报「not found in schema」，而资源明明声明并返回了该字段（bkn-foundry #3365）。
// 这里按源端字段补回并标记为不可过滤，使校验如实报告「不可过滤」。
// 不修改 fields 本身：条件仍按查询 schema 构造。
func WithUnqueryableSourceFields(fields map[string]*interfaces.Property, source []*interfaces.Property) map[string]*interfaces.Property {
	checked := maps.Clone(fields)
	for _, property := range source {
		if _, ok := fields[property.Name]; ok {
			continue
		}
		checked[property.Name] = &interfaces.Property{
			Name:       property.Name,
			Type:       property.Type,
			Filterable: new(false),
		}
	}
	return checked
}

// prepareSourceSort validates field names and retains the source's system sort behavior.
func prepareSourceSort(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryParams, error) {
	if len(params.Sort) == 0 {
		return params, nil
	}
	fields := make(map[string]struct{}, len(res.SchemaDefinition))
	for _, prop := range res.SchemaDefinition {
		if prop != nil {
			fields[prop.Name] = struct{}{}
		}
	}
	indexSource := res.Category == interfaces.ResourceCategoryIndex
	httpAPI := res.Category == interfaces.ResourceCategoryAPI
	detail := !isAggregateQuery(params)
	var alias string
	if !httpAPI && res.Category != interfaces.ResourceCategoryFileset {
		alias = params.AggregateOutputAlias()
	}
	omitScore := false
	for _, sort := range params.Sort {
		if sort == nil {
			return nil, interfaces.NewConditionBuildError("sort items must be objects")
		}
		if _, exists := fields[sort.Field]; exists || (alias != "" && (sort.Field == alias || sort.Field == "__value")) {
			continue
		}
		if detail && sort.Field == interfaces.FieldScore {
			// HTTP API needs the original sort list to report that it ignored sorting.
			omitScore = !indexSource && !httpAPI
			continue
		}
		if detail && indexSource && sort.Field == interfaces.FieldID {
			continue
		}
		return nil, interfaces.NewConditionBuildError("field %q not found in schema", sort.Field)
	}
	if !omitScore {
		return params, nil
	}
	prepared := *params
	prepared.Sort = slices.DeleteFunc(slices.Clone(params.Sort), func(sort *interfaces.SortField) bool {
		return sort.Field == interfaces.FieldScore
	})
	return &prepared, nil
}

// validateOutputFieldsParams rejects an invalid explicit projection without changing it.
// Logical views resolve detail-query channel metadata in their own binder.
func (rds *resourceDataService) validateOutputFieldsParams(res *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) error {
	if res == nil || params == nil || len(params.OutputFields) == 0 {
		return nil
	}
	sourceFields := make(map[string]bool, len(res.SchemaDefinition))
	for _, prop := range res.SchemaDefinition {
		sourceFields[prop.Name] = true
	}
	aggregate := isIndexAggregateQuery(params)
	outputFields := sourceFields
	if aggregate {
		outputFields = make(map[string]bool, len(params.GroupBy)+1)
		for _, group := range params.GroupBy {
			if group != nil && sourceFields[group.Property] {
				outputFields[group.OutputName()] = true
			}
		}
		if params.Aggregation != nil {
			alias := params.Aggregation.Alias
			if alias == "" {
				alias = "__value"
			}
			outputFields[alias] = true
		} else if params.Having != nil && params.Having.Field == "count(*)" {
			outputFields["__value"] = true
		}
	}
	scoreAllowed := !aggregate && res.Category != interfaces.ResourceCategoryFileset
	hasOutputField := false
	for _, name := range params.OutputFields {
		if name == interfaces.FieldScore && scoreAllowed {
			continue
		}
		if !outputFields[name] {
			return interfaces.NewOutputFieldError(interfaces.OutputFieldUnknown, name)
		}
		hasOutputField = true
	}
	if !hasOutputField {
		return interfaces.NewOutputFieldError(interfaces.OutputFieldNoneQueryable, "")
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
	if httpErr := query_error.OutputFieldHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if httpErr := query_error.KeywordLimitHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if httpErr := query_error.TemporalFormatHTTPError(ctx, err, invalidParameterCode); httpErr != nil {
		return httpErr
	}
	if reason, ok := interfaces.RequestSideQueryError(err); ok {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, invalidParameterCode).
			WithErrorDetails(reason)
	}
	return nil
}
