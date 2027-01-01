// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package resource provides Resource management business logic.
package resource

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/mohae/deepcopy"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	model_factory "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_error"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/user_mgmt"
)

var (
	rServiceOnce sync.Once
	rService     interfaces.ResourceService
)

const (
	resourceParentCleanupTimeout     = 30 * time.Second
	resourcePermissionCleanupTimeout = 30 * time.Second
)

type resourceService struct {
	appSetting *common.AppSetting
	db         *sql.DB
	cs         interfaces.CatalogService
	ds         interfaces.DatasetService
	ps         interfaces.PermissionService
	ra         interfaces.ResourceAccess
	ums        interfaces.UserMgmtService
	bta        interfaces.BuildTaskAccess
	bsa        interfaces.BuildScheduleAccess
	dta        interfaces.DiscoverTaskAccess
	lim        interfaces.LocalIndexManager
	cf         interfaces.ConnectorFactory
	mfs        interfaces.ModelFactoryService
}

// NewResourceService creates a new ResourceService.
func NewResourceService(appSetting *common.AppSetting, datasetService interfaces.DatasetService) interfaces.ResourceService {
	rServiceOnce.Do(func() {
		rService = &resourceService{
			appSetting: appSetting,
			db:         logics.DB,
			cs:         catalog.NewCatalogService(appSetting),
			ds:         datasetService,
			ps:         permission.NewPermissionService(appSetting),
			ra:         logics.RA,
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			bta:        logics.BTA,
			bsa:        logics.BSA,
			dta:        logics.DTA,
			lim:        local_index.NewLocalIndexManager(appSetting),
			cf:         factory.NewConnectorFactory(appSetting),
			mfs:        model_factory.NewModelFactoryService(appSetting),
		}
	})
	return rService
}

// checkResourcePermission asks bkn-safe for the effective decision on the
// resource itself. Resource inheritance and operation requirements belong to
// bkn-safe; Vega does not translate or supplement that decision.
func (rs *resourceService) checkResourcePermission(ctx context.Context,
	resourceID string, builtin bool, ops []string) error {
	if builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("built-in resources are restricted to the built-in administrator")
	}
	return rs.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: resourceID,
	}, ops)
}

// Preview 按草稿类别选择预览实现。名称和保存版本在写入时校验。
func (rs *resourceService) Preview(ctx context.Context, req *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
	if req == nil || strings.TrimSpace(req.CatalogID) == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_CatalogID)
	}
	switch req.Category {
	case interfaces.ResourceCategoryAPI:
		return rs.previewAPIResource(ctx, req)
	case interfaces.ResourceCategoryLogicalView:
		service := GetLogicalViewService()
		if service == nil {
			return nil, logicalViewServiceUnavailable(ctx)
		}
		return service.PreviewLogicalView(ctx, req)
	default:
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("resource category does not support draft preview")
	}
}

// Create creates a new Resource.
func (rs *resourceService) Create(ctx context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Create resource")
	defer span.End()

	operations := []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}
	var parentCatalog *interfaces.Catalog
	var err error
	allowed := true
	if req.Category == interfaces.ResourceCategoryLogicalView {
		parentCatalog, err = rs.cs.GetAuthorizedCatalog(ctx, req.CatalogID, operations, false)
	} else {
		allowed, parentCatalog, err = rs.cs.CheckCatalogPermission(ctx, req.CatalogID, operations, true)
	}
	if err != nil {
		span.SetStatus(codes.Error, "Check catalog permission failed")
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) && httpErr.ErrorCode == verrors.VegaBackend_Catalog_NotFound {
			return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_CatalogNotFound).
				WithErrorDetails(fmt.Sprintf("catalog %s not found", req.CatalogID))
		}
		return nil, err
	}
	if !allowed {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("Access denied: insufficient permissions for catalog's resource_manage operation.")
	}

	// Check a caller-supplied ID only after catalog authorization so create
	// cannot be used to probe existing Resource IDs.
	if req.ID != "" {
		exists, err := rs.checkExistByID(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_IDExists).
				WithErrorDetails(fmt.Sprintf("id %s already exists", req.ID))
		}
	}

	resourceBuiltin := req.Builtin != nil && *req.Builtin
	if resourceBuiltin != parentCatalog.Builtin {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("resource built_in must match its catalog built_in value")
	}
	if req.Category != interfaces.ResourceCategoryDataset && req.Category != interfaces.ResourceCategoryLogicalView && req.Category != interfaces.ResourceCategoryAPI {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_CategoryNotCreatable).
			WithErrorDetails("only dataset, logical_view and api resources can be created by users; other physical resources require discovery")
	}
	res, err := rs.createWithCatalog(ctx, req, parentCatalog)
	if err != nil {
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	public, _ := redactResource(res)
	return public, nil
}

// prepareNewResource 按类别准备并初始化记录；HTTP 基础字段和公开 Dataset 类型规则仍由请求层负责。
// 内部物理资源保留连接器给出的源 Schema，不执行用户建模的默认值或能力校验。
func (rs *resourceService) prepareNewResource(ctx context.Context, req *interfaces.CreateResourceRequest, catalog *interfaces.Catalog) (*interfaces.Resource, error) {
	if err := validateNewResourceFeatureConfigs(ctx, req); err != nil {
		return nil, err
	}
	metadata := req.EntityMetadata
	if metadata.ID == "" {
		metadata.ID = uuid.NewV7().String()
	}

	now := time.Now().UnixMilli()
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	res := &interfaces.Resource{
		EntityMetadata:   metadata,
		CatalogID:        req.CatalogID,
		Category:         req.Category,
		Builtin:          req.Builtin != nil && *req.Builtin,
		Enabled:          true,
		Status:           interfaces.ResourceStatusActive,
		SchemaDefinition: req.SchemaDefinition,
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusUnavailable,
		Creator:          account,
		CreateTime:       now,
		Updater:          account,
		UpdateTime:       now,
	}
	if res.Category != interfaces.ResourceCategoryAPI {
		res.Schema = req.Schema
		res.SourceIdentifier = req.SourceIdentifier
		res.SourceMetadata = req.SourceMetadata
	}
	if res.Category != interfaces.ResourceCategoryLogicalView && res.Category != interfaces.ResourceCategoryAPI {
		res.IndexConfig = req.IndexConfig
	}
	switch res.Category {
	case interfaces.ResourceCategoryDataset:
		if err := validateDatasetPropertyNames(ctx, nil, res.SchemaDefinition, res.Builtin); err != nil {
			return nil, err
		}
		for _, property := range res.SchemaDefinition {
			if err := validateNewDatasetFieldFormat(ctx, property); err != nil {
				return nil, err
			}
		}
		AddDefaultStringAndTextFeatures(res.SchemaDefinition, res.IndexConfig)
		if err := validatePropertyFeatures(ctx, res); err != nil {
			return nil, err
		}
		if err := validateKeywordConfig(ctx, res.SchemaDefinition, res.IndexConfig); err != nil {
			return nil, err
		}
		if err := validateDatasetVectorOutputs(ctx, res.SchemaDefinition); err != nil {
			return nil, err
		}
		// 能力检查必须早于模型调用，并包含省略后将保存为 true 的默认值。
		completeResourceFilterability(res)
		filterabilityEnabled := false
		for _, property := range res.SchemaDefinition {
			if *property.Filterable {
				filterabilityEnabled = true
				break
			}
		}
		if filterabilityEnabled {
			if err := mapFilterabilityError(ctx, rs.lim.ValidateFilterability(res.SchemaDefinition)); err != nil {
				return nil, err
			}
		}
		if err := ValidateIndexConfigKeyFields(ctx, res, res.IndexConfig); err != nil {
			return nil, err
		}
		if err := rs.validateIndexConfigModels(ctx, res.SchemaDefinition, res.IndexConfig, res.Category, true); err != nil {
			return nil, err
		}
		if err := rs.validateIndexConfigAnalyzers(ctx, res); err != nil {
			return nil, err
		}
		res.SchemaDefinition = slices.Clone(res.SchemaDefinition)
		for i, property := range res.SchemaDefinition {
			res.SchemaDefinition[i] = withDefaultDatasetDateFormat(property)
		}
	case interfaces.ResourceCategoryAPI:
		res.SourceIdentifier = res.ID
		var err error
		res, err = PrepareAPIResourceCreate(ctx, res, req)
		if err != nil {
			return nil, err
		}
	case interfaces.ResourceCategoryLogicalView:
		prepared, err := PrepareLogicalView(ctx, req, catalog)
		if err != nil {
			return nil, err
		}
		res.LogicalType = prepared.LogicalType
		res.LogicalViewDefinition = prepared.Definition
		res.SchemaDefinition = prepared.SchemaDefinition
		res.SourceMetadata = prepared.SourceMetadata
		res.Schema = ""
		res.SourceIdentifier = res.ID
	}
	if res.Category == interfaces.ResourceCategoryAPI || res.Category == interfaces.ResourceCategoryLogicalView {
		if UsesResourceDataForIndexBuild(res) {
			res.IndexConfig = req.IndexConfig
		}
		if err := rs.prepareResourceIndex(ctx, res, req.SchemaDefinition != nil); err != nil {
			return nil, err
		}
	}
	if err := encodeResourceLogicFields(res); err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_CreateFailed).WithErrorDetails("failed to encode resource definition")
	}
	return res, nil
}

func invalidAPIResourceError(ctx context.Context, details string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
		WithErrorDetails(details)
}

func decodeResourceSummaryType(summary *interfaces.ResourceSummary) {
	summary.LogicalType = ""
	summary.APIEffectType = ""
	switch summary.Category {
	case interfaces.ResourceCategoryLogicalView:
		summary.LogicalType = summary.LogicType
	case interfaces.ResourceCategoryAPI:
		summary.APIEffectType = summary.LogicType
	}
}

// mapFilterabilityError 仅转换过滤能力错误，不读取业务对象或选择执行通道。
func mapFilterabilityError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if httpErr := query_error.DecimalIndexHTTPError(ctx, err); httpErr != nil {
		return httpErr
	}
	if reason, ok := interfaces.RequestSideQueryError(err); ok {
		return unsupportedResourceUpdateError(ctx, reason)
	}
	if errors.Is(err, factory.ErrConnectorEntitlementDenied) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied).WithErrorDetails("connector entitlement does not allow filterability validation")
	}
	if errors.Is(err, factory.ErrConnectorDisabled) {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled).WithErrorDetails("connector is disabled")
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).WithErrorDetails("failed to validate field filterability")
}

// Get retrieves a Resource by ID.
func (rs *resourceService) GetByID(ctx context.Context, id string) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Get resource")
	defer span.End()

	res, err := rs.ra.GetByID(ctx, nil, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get resource failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if res == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if res.Category == interfaces.ResourceCategoryAPI {
		res = deepcopy.Copy(res).(*interfaces.Resource)
	}
	decodeResourceLogicFields(res)
	completeResourceFilterability(res)
	populateResourceColumnCount(res)

	// Apply the fixed internal guard before checking resource permissions.
	if res.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("built-in resources are restricted to the built-in administrator")
	}

	matchResoucesMap, err := rs.ps.FilterVisibleResourcesWithOperations(ctx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		[]string{res.ID}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)
	if err != nil {
		span.SetStatus(codes.Error, "Filter resources error")
		return nil, err
	}

	if resrc, exist := matchResoucesMap[res.ID]; exist {
		res.Operations = resrc.Operations // The operations that the user is currently permitted to perform
	} else {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails(fmt.Sprintf("Access denied: insufficient permissions for[%v]", interfaces.OPERATION_TYPE_VIEW_DETAIL))
	}

	resources := []*interfaces.Resource{res}
	if err := rs.describeResources(ctx, resources); err != nil {
		return nil, err
	}
	res = resources[0]
	accountInfos := []*interfaces.AccountInfo{&res.Creator, &res.Updater}
	err = rs.ums.GetAccountNames(ctx, accountInfos)
	if err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate resource account names: %v", err)
	}
	span.SetStatus(codes.Ok, "")
	return res, nil
}

func (rs *resourceService) CheckResourcePermission(ctx context.Context, resourceID string, op string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.CheckResourcePermission")
	defer span.End()

	_, _, err := rs.authorizeResourceSummaries(ctx, []string{resourceID}, []string{op})
	return err
}

func (rs *resourceService) GetAuthorizedResource(ctx context.Context, resourceID string, ops ...string) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.GetAuthorizedResource")
	defer span.End()

	if len(ops) == 0 || slices.Contains(ops, "") {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("resource operations are required")
	}
	resources, err := rs.getAuthorizedResources(ctx, []string{resourceID}, ops)
	if err != nil {
		return nil, err
	}
	return resources[resourceID], nil
}

func (rs *resourceService) GetAuthorizedResources(ctx context.Context, ids []string, op string) (map[string]*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.GetAuthorizedResources")
	defer span.End()

	if op == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("a resource operation is required")
	}
	return rs.getAuthorizedResources(ctx, ids, []string{op})
}

func (rs *resourceService) getAuthorizedResources(ctx context.Context, ids, ops []string) (map[string]*interfaces.Resource, error) {
	if len(ids) == 0 {
		return map[string]*interfaces.Resource{}, nil
	}
	authorizedIDs, summaries, err := rs.authorizeResourceSummaries(ctx, ids, ops)
	if err != nil {
		return nil, err
	}

	resources, err := rs.ra.GetByIDs(ctx, authorizedIDs)
	if err != nil {
		otellog.LogError(ctx, "Get authorized resources failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_GetFailed)
	}
	authorized := make(map[string]*interfaces.Resource, len(authorizedIDs))
	for _, id := range authorizedIDs {
		res := resources[id]
		if res == nil || res.ID != id {
			return nil, resourceNotFoundForAuthorization(ctx, id)
		}
		summary := summaries[id]
		if res.CatalogID != summary.CatalogID || res.Builtin != summary.Builtin || res.Category != summary.Category ||
			res.CreateTime != summary.CreateTime || res.UpdateTime != summary.UpdateTime {
			return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict).
				WithErrorDetails("resource changed during authorization")
		}
		completeResourceMetadata(res)
		authorized[id] = res
	}
	return authorized, nil
}

// authorizeResourceSummaries checks access before the stored schemas are decoded.
func (rs *resourceService) authorizeResourceSummaries(ctx context.Context, ids, ops []string) (
	[]string, map[string]*interfaces.ResourceSummary, error) {
	if slices.Contains(ids, "") {
		return nil, nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("resource_id is required")
	}
	summaries, err := rs.ra.GetSummariesByIDs(ctx, ids)
	if err != nil {
		otellog.LogError(ctx, "Get resource summaries failed", err)
		return nil, nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_GetFailed)
	}
	checked := make(map[string]struct{}, len(ids))
	authorizedIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, alreadyChecked := checked[id]; alreadyChecked {
			continue
		}
		summary := summaries[id]
		if summary == nil || summary.ID != id {
			return nil, nil, resourceNotFoundForAuthorization(ctx, id)
		}
		if err := rs.checkResourcePermission(ctx, id, summary.Builtin, ops); err != nil {
			return nil, nil, err
		}
		checked[id] = struct{}{}
		authorizedIDs = append(authorizedIDs, id)
	}
	return authorizedIDs, summaries, nil
}

func resourceNotFoundForAuthorization(ctx context.Context, id string) error {
	return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound).
		WithErrorDetails(fmt.Sprintf("resource %s not found", id))
}

func (rs *resourceService) InternalGetByID(ctx context.Context, tx *sql.Tx, id string) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalGetByID")
	defer span.End()

	res, err := rs.ra.GetByID(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	completeResourceMetadata(res)
	return res, nil
}

// InternalGetByIDs is used by the server to batch read the basic information of resources internally without performing permission filtering or loading extended fields.
func (rs *resourceService) InternalGetByIDs(ctx context.Context, ids []string) (map[string]*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalGetByIDs")
	defer span.End()

	if len(ids) == 0 {
		span.SetStatus(codes.Ok, "")
		return map[string]*interfaces.Resource{}, nil
	}
	resourcesByID, err := rs.ra.GetByIDs(ctx, ids)
	if err != nil {
		span.SetStatus(codes.Error, "Get resources failed")
		return nil, err
	}
	for _, res := range resourcesByID {
		completeResourceMetadata(res)
	}
	span.SetStatus(codes.Ok, "")
	return resourcesByID, nil
}

func completeResourceMetadata(res *interfaces.Resource) {
	decodeResourceLogicFields(res)
	completeResourceFilterability(res)
	populateResourceColumnCount(res)
}

// InternalGetByCatalogID is used by the server to internally read the complete resource information under the directory without performing permission filtering.
func (rs *resourceService) InternalGetByCatalogID(ctx context.Context, catalogID string) ([]*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalGetByCatalogID")
	defer span.End()

	resources, err := rs.ra.GetByCatalogID(ctx, catalogID)
	if err != nil {
		span.SetStatus(codes.Error, "Get resources failed")
		return nil, err
	}
	for _, res := range resources {
		decodeResourceLogicFields(res)
		completeResourceFilterability(res)
		populateResourceColumnCount(res)
	}
	span.SetStatus(codes.Ok, "")
	return resources, nil
}

// GetByIDs retrieves Resources by IDs.
func (rs *resourceService) GetByIDs(ctx context.Context, ids []string, includeRowCount bool) ([]*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Get resources by IDs")
	defer span.End()

	if len(ids) == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.Resource{}, nil
	}

	resourcesByID, err := rs.ra.GetByIDs(ctx, ids)
	if err != nil {
		span.SetStatus(codes.Error, "Get resources failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	resources := make([]*interfaces.Resource, 0, len(resourcesByID))
	for _, id := range ids {
		if res, exists := resourcesByID[id]; exists {
			if res.Category == interfaces.ResourceCategoryAPI {
				res = deepcopy.Copy(res).(*interfaces.Resource)
			}
			resources = append(resources, res)
		}
	}
	for _, res := range resources {
		decodeResourceLogicFields(res)
		completeResourceFilterability(res)
		populateResourceColumnCount(res)
	}

	if !interfaces.IsBuiltinAdmin(ctx) {
		for _, res := range resources {
			if res.Builtin {
				return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
					WithErrorDetails("built-in resources are restricted to the built-in administrator")
			}
		}
	}
	matchResoucesMap, err := rs.ps.FilterVisibleResourcesWithOperations(ctx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		ids, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)
	if err != nil {
		span.SetStatus(codes.Error, "Filter resources error")
		return nil, err
	}

	for _, res := range resources {
		if resrc, exist := matchResoucesMap[res.ID]; exist {
			res.Operations = resrc.Operations // The operations that the user is currently permitted to perform
		} else {
			return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
				WithErrorDetails(fmt.Sprintf("Access denied: insufficient permissions for[%v]", interfaces.OPERATION_TYPE_VIEW_DETAIL))
		}
	}

	rs.populateResourceRowCounts(ctx, resources, includeRowCount)
	if err := rs.describeResources(ctx, resources); err != nil {
		return nil, err
	}
	accountInfos := make([]*interfaces.AccountInfo, 0, len(resources)*2)
	for _, res := range resources {
		accountInfos = append(accountInfos, &res.Creator, &res.Updater)
	}
	err = rs.ums.GetAccountNames(ctx, accountInfos)
	if err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate resource account names: %v", err)
	}
	span.SetStatus(codes.Ok, "")
	return resources, nil
}

func (rs *resourceService) populateResourceRowCounts(ctx context.Context, resources []*interfaces.Resource, includeRowCount bool) {
	if !includeRowCount {
		for _, res := range resources {
			res.RowCount = nil
			res.EstimatedRowCount = nil
			res.RowCountTime = nil
		}
		return
	}
	for _, res := range resources {
		res.EstimatedRowCount = nil
		if res.Category == interfaces.ResourceCategoryDataset {
			res.RowCount = nil
			res.RowCountTime = nil
			count, err := rs.ds.CountDocuments(ctx, res)
			if err != nil {
				logger.Warnf("Failed to populate dataset row count for resource %s: %v", res.ID, err)
				continue
			}
			res.RowCount = &count
			countTime := time.Now().UnixMilli()
			res.RowCountTime = &countTime
			continue
		}
		properties, _ := res.SourceMetadata["properties"].(map[string]any)
		res.EstimatedRowCount = sourceMetadataRowCount(properties["estimated_row_count"])
		if res.RowCount == nil || res.RowCountTime != nil && *res.RowCountTime <= 0 {
			res.RowCountTime = nil
		}
	}
}

// describeResources prepares authorized resources for the response and resolves visible source names.
func (rs *resourceService) describeResources(ctx context.Context, resources []*interfaces.Resource) error {
	ids := make([]string, 0)
	seen := make(map[string]bool)
	for i, res := range resources {
		public, sourceIDs := redactResource(res)
		resources[i] = public
		if len(sourceIDs) == 0 {
			continue
		}
		inView := make(map[string]bool, len(sourceIDs))
		for _, id := range sourceIDs {
			if id == "" || inView[id] {
				continue
			}
			inView[id] = true
			public.SourceResources = append(public.SourceResources, interfaces.ResourceSource{ID: id})
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sources, err := rs.ra.GetSummariesByIDs(ctx, ids)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed)
	}
	existingIDs := make([]string, 0, len(sources))
	for _, id := range ids {
		if source := sources[id]; source != nil && (!source.Builtin || interfaces.IsBuiltinAdmin(ctx)) {
			existingIDs = append(existingIDs, id)
		}
	}
	var visible map[string]interfaces.PermissionResourceOps
	if len(existingIDs) != 0 {
		visible, err = rs.ps.FilterVisibleResources(ctx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			existingIDs, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)
		if err != nil {
			return err
		}
	}
	for _, res := range resources {
		for i := range res.SourceResources {
			ref := &res.SourceResources[i]
			if _, ok := visible[ref.ID]; ok && sources[ref.ID] != nil {
				ref.Name = sources[ref.ID].Name
			}
		}
	}
	return nil
}

func redactResource(res *interfaces.Resource) (*interfaces.Resource, []string) {
	if res == nil || res.Category != interfaces.ResourceCategoryLogicalView {
		return redactAPIResource(res), nil
	}
	public := *res
	public.SourceResources = nil
	if service := GetLogicalViewService(); service != nil {
		detail := service.DescribeLogicalView(res)
		public.LogicalViewDefinition = detail.Definition
		public.SourceMetadata = detail.SourceMetadata
		return &public, detail.SourceResourceIDs
	}
	// In the absence of an extension, expose only public view statistics.
	public.LogicalViewDefinition = nil
	public.SourceMetadata = nil
	if properties, ok := res.SourceMetadata["properties"]; ok {
		public.SourceMetadata = map[string]any{"properties": properties}
	}
	return &public, nil
}

// decodeResourceLogicFields maps stored values to the fields owned by the resource category.
func decodeResourceLogicFields(res *interfaces.Resource) {
	if res == nil {
		return
	}
	res.LogicalType = ""
	res.LogicalViewDefinition = nil
	res.SourceResources = nil
	res.APIEffectType = ""
	res.APIDefinition = nil
	if res.Category == interfaces.ResourceCategoryAPI {
		// Storage represents an absent index configuration as {}.
		if res.IndexConfig != nil && reflect.DeepEqual(*res.IndexConfig, interfaces.ResourceIndexConfig{}) {
			res.IndexConfig = nil
		}
		res.APIEffectType = res.LogicType
		if res.LogicDefinitionStr != "" {
			_ = jsoncodec.Unmarshal([]byte(res.LogicDefinitionStr), &res.APIDefinition)
		}
	}
	if res.Category == interfaces.ResourceCategoryLogicalView {
		res.LogicalType = res.LogicType
		stored := bytes.TrimSpace([]byte(res.LogicDefinitionStr))
		if !bytes.Equal(stored, []byte("null")) && json.Valid(stored) {
			res.LogicalViewDefinition = json.RawMessage(stored)
		}
	}
}

// completeResourceFilterability resolves legacy schemas on read and normal saves.
func completeResourceFilterability(res *interfaces.Resource) {
	if res == nil {
		return
	}
	for _, property := range res.SchemaDefinition {
		property.SetDefaultFilterable()
	}
}

// encodeResourceLogicFields leaves other categories' stored values intact.
func encodeResourceLogicFields(res *interfaces.Resource) error {
	if res.Category == interfaces.ResourceCategoryAPI {
		if res.APIDefinition == nil {
			return fmt.Errorf("api_definition is required")
		}
		encoded, err := json.Marshal(res.APIDefinition)
		if err != nil {
			return err
		}
		res.LogicType = res.APIEffectType
		res.LogicDefinitionStr = string(encoded)
		return nil
	}
	if res.Category != interfaces.ResourceCategoryLogicalView {
		return nil
	}
	encoded, err := json.Marshal(res.LogicalViewDefinition)
	if err != nil {
		return err
	}
	if string(encoded) == "null" {
		return fmt.Errorf("logical_view_definition is required")
	}
	res.LogicType = res.LogicalType
	res.LogicDefinitionStr = string(encoded)
	return nil
}

func populateResourceColumnCount(res *interfaces.Resource) {
	if res == nil {
		return
	}
	if res.SchemaDefinition == nil {
		res.ColumnCount = nil
		return
	}
	count := len(res.SchemaDefinition)
	res.ColumnCount = &count
}

func sourceMetadataRowCount(value any) *int64 {
	count, ok := common.NumberAsInt64(value)
	if !ok || count < 0 {
		return nil
	}
	return &count
}

// List lists Resources with filters.
func (rs *resourceService) List(ctx context.Context, params interfaces.ResourcesQueryParams) ([]*interfaces.ResourceSummary, int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List resources")
	defer span.End()

	params.IncludeBuiltin = interfaces.IsBuiltinAdmin(ctx)
	// Query the ids of all resources
	refs, err := rs.ra.ListPermissionRefs(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List resource IDs failed")
		return []*interfaces.ResourceSummary{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	if len(refs) == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.ResourceSummary{}, 0, nil
	}
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.ResourceID)
	}

	// Filter the array of ids with viewing permissions based on the permissions
	// Batch processing, 10,000 ids per batch, fix permission interface error prepared statement contains too many placeholders
	batchSize := 10000
	// All authorized resources and their operation permissions
	matchResourceOpsMap := make(map[string]interfaces.PermissionResourceOps)

	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batchIDs := ids[i:end]

		var batchMatchResources map[string]interfaces.PermissionResourceOps
		// Verify the operation permissions of the permission management
		batchMatchResources, err = rs.ps.FilterVisibleResourcesWithOperations(ctx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			batchIDs, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, interfaces.VISIBILITY_MATCH_ALL)
		if err != nil {
			span.SetStatus(codes.Error, "Filter resources error")
			return []*interfaces.ResourceSummary{}, 0, err
		}

		// Merge results
		for _, resourceOps := range batchMatchResources {
			matchResourceOpsMap[resourceOps.ResourceID] = resourceOps
		}
	}

	// Extract the resource ids with permissions and keep them in the same order as IDS
	authorizedIDs := make([]string, 0, len(matchResourceOpsMap))
	for _, id := range ids {
		if _, exist := matchResourceOpsMap[id]; exist {
			authorizedIDs = append(authorizedIDs, id)
		}
	}
	total := int64(len(authorizedIDs))

	// If there is no authorized resource, return an empty result directly
	if total == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.ResourceSummary{}, total, nil
	}

	// Query the complete resource based on the array of authorized ids and apply pagination
	// If limit = -1, all will be returned
	if params.Limit != -1 {
		// Pagination process authorizedIDs
		// Check whether the starting position is out of bounds
		if params.Offset < 0 || params.Offset >= len(authorizedIDs) {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.ResourceSummary{}, total, nil
		}
		// Calculate the end position
		end := params.Offset + params.Limit
		if end > len(authorizedIDs) {
			end = len(authorizedIDs)
		}
		// Only query the resource ID of the current page
		authorizedIDs = authorizedIDs[params.Offset:end]
	}

	// Query the complete resource based on the array of authorized ids
	// Process in batches, 10,000 ids per batch, to avoid the error of prepared statement contains too many placeholders
	summaries := make([]*interfaces.ResourceSummary, 0, len(authorizedIDs))
	queryBatchSize := 10000
	for i := 0; i < len(authorizedIDs); i += queryBatchSize {
		end := i + queryBatchSize
		if end > len(authorizedIDs) {
			end = len(authorizedIDs)
		}
		batchIDs := authorizedIDs[i:end]

		summariesByID, err := rs.ra.GetSummariesByIDs(ctx, batchIDs)
		if err != nil {
			span.SetStatus(codes.Error, "Get resources by IDs failed")
			return []*interfaces.ResourceSummary{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
				WithErrorDetails(err.Error())
		}

		for _, id := range batchIDs {
			if summary, exists := summariesByID[id]; exists {
				decodeResourceSummaryType(summary)
				summaries = append(summaries, summary)
			}
		}
	}

	// Set the operation permissions for resources
	for _, c := range summaries {
		if resrc, exist := matchResourceOpsMap[c.ID]; exist {
			c.Operations = resrc.Operations // The operations that the user is currently permitted to perform
		}
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(summaries)*2)
	for _, c := range summaries {
		accountInfos = append(accountInfos, &c.Creator, &c.Updater)
	}

	err = rs.ums.GetAccountNames(ctx, accountInfos)
	if err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate resource account names: %v", err)
	}

	span.SetStatus(codes.Ok, "")
	return summaries, total, nil
}

func (rs *resourceService) InternalList(ctx context.Context, params interfaces.ResourcesQueryParams) ([]*interfaces.ResourceSummary, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalList")
	defer span.End()
	params.IncludeBuiltin = true
	summaries, _, err := rs.ra.List(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List resources failed")
		return nil, err
	}
	for _, summary := range summaries {
		decodeResourceSummaryType(summary)
	}
	span.SetStatus(codes.Ok, "")
	return summaries, nil
}

// Update updates a Resource.
func (rs *resourceService) Update(ctx context.Context, req *interfaces.UpdateResourceRequest) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update resource")
	defer span.End()

	if req == nil || req.ID == "" {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("id is required in the request body")
	}
	if err := rs.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		ID:   req.ID,
	}, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
		return err
	}

	for _, property := range req.SchemaDefinition {
		if property == nil || property.Filterable == nil {
			const details = "schema_definition fields require a boolean filterable"
			span.SetStatus(codes.Error, details)
			return unsupportedResourceUpdateError(ctx, details)
		}
	}

	res, err := rs.ra.GetByID(ctx, nil, req.ID)
	if err != nil {
		span.SetStatus(codes.Error, "Get resource failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_GetFailed).WithErrorDetails(err.Error())
	}
	if res == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	decodeResourceLogicFields(res)
	completeResourceFilterability(res)
	if res.Category == interfaces.ResourceCategoryAPI && req.ExpectedUpdateTime > 0 && res.UpdateTime != req.ExpectedUpdateTime {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}
	if res.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("built-in resources are restricted to the built-in administrator")
	}
	if err := validateResourceUpdateSchema(ctx, res, req); err != nil {
		span.SetStatus(codes.Error, "Invalid resource schema")
		return err
	}

	// 重新保存 table/dataset 是升级 string/text 默认特征契约的边界。
	// 读取和构建历史 Schema 时不补齐，以便构建请求明确提示用户重新保存配置。
	if (res.Category == interfaces.ResourceCategoryTable || res.Category == interfaces.ResourceCategoryDataset) && req.SchemaDefinition != nil {
		indexConfig := req.IndexConfig
		if indexConfig == nil {
			indexConfig = res.IndexConfig
		}
		AddDefaultStringAndTextFeatures(req.SchemaDefinition, indexConfig)
	}

	buildRelevantChanged, prepared, err := rs.validateResourceUpdateScope(ctx, res, req)
	if err != nil {
		span.SetStatus(codes.Error, "Invalid resource update scope")
		return err
	}
	var preparedAPI *interfaces.Resource
	if res.Category == interfaces.ResourceCategoryAPI {
		sourceIdentifier := res.SourceIdentifier
		preparedAPI, err = PrepareAPIResourceUpdate(ctx, res, req)
		if err != nil {
			return err
		}
		preparedAPI.SourceIdentifier = sourceIdentifier
	}
	if req.SchemaDefinition != nil && res.Category != interfaces.ResourceCategoryLogicalView && res.Category != interfaces.ResourceCategoryAPI {
		filterabilityEnabled := false
		for _, property := range req.SchemaDefinition {
			if *property.Filterable {
				filterabilityEnabled = true
				break
			}
		}
		if filterabilityEnabled {
			var filterabilityErr error
			switch res.Category {
			case interfaces.ResourceCategoryDataset:
				filterabilityErr = rs.lim.ValidateFilterability(req.SchemaDefinition)
			default:
				catalog, err := rs.cs.InternalGetByID(ctx, res.CatalogID, false)
				if err != nil {
					return err
				}
				if catalog == nil {
					return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound)
				}
				candidate := *res
				candidate.SchemaDefinition = req.SchemaDefinition
				filterabilityErr = rs.cf.ValidateFilterability(catalog.ConnectorType, &candidate)
			}
			if err := mapFilterabilityError(ctx, filterabilityErr); err != nil {
				return err
			}
		}
	}
	if res.Category == interfaces.ResourceCategoryDataset && res.LocalIndexName != "" {
		if field := changedDatasetFulltextAnalyzer(res, req); field != "" {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(fmt.Sprintf("dataset fulltext analyzer for field %q cannot be changed on an existing index; rebuild the dataset instead", field))
		}
	}
	// Older Dataset rows can have a vector feature without its persisted
	// dimension. Completing that metadata must also pass through the index
	// mapping update; otherwise the Resource row and physical index contract
	// could diverge even though this is not a user-requested schema change.
	legacyDatasetVectorDimensions := res.Category == interfaces.ResourceCategoryDataset &&
		hasMissingVectorFeatureDimensions(res.SchemaDefinition)
	readResourceData := UsesResourceDataForIndexBuild(res)
	if buildRelevantChanged && !readResourceData {
		if err := rs.rejectResourceOperationWhenActiveBuildTask(ctx, res.ID, true); err != nil {
			span.SetStatus(codes.Error, "Resource has active build task")
			return err
		}
	}
	if res.Category == interfaces.ResourceCategoryDataset && buildRelevantChanged {
		// Existing documents were materialized against the current index contract.
		// Do not allow a normal Resource update to leave them under a different
		// mapping or embedding configuration; that requires an explicit rebuild.
		result, err := rs.ds.ListDocuments(ctx, res,
			&interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Limit: 1},
			})
		if err != nil {
			return err
		}
		if len(result.Entries) > 0 {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails("dataset index structure cannot be changed while it contains documents; rebuild the dataset instead")
		}
	}
	previousResource := *res
	previousFingerprint := ""
	var primaryKeysChanged, incrementalKeysChanged bool
	updateIndexConfig := req.IndexConfig != nil && (readResourceData || res.Category != interfaces.ResourceCategoryLogicalView)
	if updateIndexConfig {
		var previousConfig interfaces.ResourceIndexConfig
		if res.IndexConfig != nil {
			previousConfig = *res.IndexConfig
		}
		primaryKeysChanged = !slices.Equal(previousConfig.PrimaryKeyFields, req.IndexConfig.PrimaryKeyFields)
		incrementalKeysChanged = !slices.Equal(previousConfig.IncrementalFields, req.IndexConfig.IncrementalFields)
	}
	if buildRelevantChanged || readResourceData {
		previousFingerprint, err = resourceLocalIndexMappingFingerprint(res)
		if err != nil {
			span.SetStatus(codes.Error, "Fingerprint current resource index config failed")
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(fmt.Sprintf("invalid current resource index configuration: %v", err))
		}
	}

	switch res.Category {
	case interfaces.ResourceCategoryAPI:
		res = preparedAPI
	case interfaces.ResourceCategoryLogicalView:
		res.SchemaDefinition = prepared.SchemaDefinition
		res.LogicalType = prepared.LogicalType
		res.LogicalViewDefinition = prepared.Definition
		res.SourceMetadata = prepared.SourceMetadata
	default:
		res.SchemaDefinition = applyMutableSchemaFields(res.SchemaDefinition, req.SchemaDefinition, res.Category)
	}
	if updateIndexConfig {
		res.IndexConfig = req.IndexConfig
	}

	// Table 或原生 Index 重扫后可能有待修复的索引键，可先保存 Schema 和资源元数据。
	// API 和 SQL 视图的键由 prepareResourceIndex 按扩展准备后的公开字段校验。
	physicalSchema := res.Category == interfaces.ResourceCategoryTable || res.Category == interfaces.ResourceCategoryIndex
	if !readResourceData && res.Category != interfaces.ResourceCategoryLogicalView && (!physicalSchema || updateIndexConfig) {
		if err := ValidateIndexConfigKeyFields(ctx, res, res.IndexConfig); err != nil {
			return err
		}
	}
	if err := rs.prepareResourceIndex(ctx, res, req.SchemaDefinition != nil); err != nil {
		return err
	}
	currentFingerprint := ""
	if buildRelevantChanged || readResourceData {
		currentFingerprint, err = resourceLocalIndexMappingFingerprint(res)
		if err != nil {
			span.SetStatus(codes.Error, "Fingerprint updated resource index config failed")
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(fmt.Sprintf("invalid updated resource index configuration: %v", err))
		}
	}

	// Index-only edits (for example a new primary key) do not change a
	// view's row count. Check them after the extension prepares the definition.
	indexConfigChanged := previousFingerprint != currentFingerprint
	indexChanged := indexConfigChanged
	if readResourceData {
		definitionChanged, err := IndexSourceDefinitionChanged(&previousResource, res)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails("invalid resource definition")
		}
		indexChanged = indexChanged || definitionChanged
		if buildRelevantChanged || indexChanged {
			// 排队任务只固定索引配置，领取后才读取本次执行使用的源定义。
			if err := rs.rejectResourceOperationWhenActiveBuildTask(ctx, res.ID, indexConfigChanged); err != nil {
				return err
			}
		}
	}

	// Logical view preparation has already loaded the catalog.
	if res.Category != interfaces.ResourceCategoryLogicalView {
		exists, err := rs.cs.CheckExistByID(ctx, res.CatalogID)
		if err != nil {
			return err
		}
		if !exists {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound)
		}
	}

	// Apply updates
	res.Name = req.Name
	res.Tags = req.Tags
	res.Description = req.Description

	// Get account info
	accountInfo := interfaces.AccountInfo{}
	if v := ctx.Value(interfaces.ACCOUNT_INFO_KEY); v != nil {
		accountInfo = v.(interfaces.AccountInfo)
	}

	now := time.Now().UnixMilli()
	res.Updater = accountInfo
	res.UpdateTime = max(now, res.UpdateTime+1)

	if res.Category != interfaces.ResourceCategoryLogicalView {
		completeResourceFilterability(res)
	}
	if res.Category != interfaces.ResourceCategoryAPI {
		if err := encodeResourceLogicFields(res); err != nil {
			span.SetStatus(codes.Error, "Encode resource definition failed")
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to encode resource definition")
		}
	}

	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		span.SetStatus(codes.Error, "Update resource transaction failed")
		otellog.LogError(ctx, "Update resource transaction failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails("failed to update resource")
	}
	defer func() { _ = tx.Rollback() }()

	rowsAffected, err := rs.ra.Update(ctx, tx, res, req.ExpectedUpdateTime)
	if err != nil {
		span.SetStatus(codes.Error, "Update resource failed")
		otellog.LogError(ctx, "Update resource failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails("failed to update resource")
	}
	if rowsAffected == 0 {
		span.SetStatus(codes.Error, "Resource update conflict")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}
	if res.Category == interfaces.ResourceCategoryLogicalView && buildRelevantChanged {
		res.RowCount = nil
		res.RowCountTime = nil
		if _, err := rs.ra.UpdateRowCount(ctx, tx, res, res.UpdateTime); err != nil {
			otellog.LogError(ctx, "Clear changed view row count failed", err)
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to update resource")
		}
	}
	if res.Category == interfaces.ResourceCategoryDataset && (buildRelevantChanged || legacyDatasetVectorDimensions) {
		// Claim the resource version before changing OpenSearch. The transaction
		// keeps concurrent updates from publishing an unpersisted mapping while
		// an OpenSearch rejection still rolls the Resource update back.
		if err := rs.ds.Update(ctx, res, previousResource.SchemaDefinition); err != nil {
			return err
		}
	}
	nextIndexStatus := res.LocalIndexStatus
	if HasAvailableLocalIndex(res) {
		switch {
		case indexChanged:
			nextIndexStatus = interfaces.ResourceLocalIndexStatusStale
		case res.Category == interfaces.ResourceCategoryTable && primaryKeysChanged:
			nextIndexStatus = interfaces.ResourceLocalIndexStatusReadOnly
		}
	}
	clearCheckpoint := res.SyncMark != "" && (primaryKeysChanged || incrementalKeysChanged)
	if nextIndexStatus != res.LocalIndexStatus || clearCheckpoint {
		updated, err := rs.ra.UpdateLocalIndexState(ctx, tx, res.ID, nextIndexStatus, res.LocalIndexName, "",
			res.UpdateTime, res.UpdateTime)
		if err != nil || !updated {
			span.SetStatus(codes.Error, "Update resource local index state failed")
			if err != nil {
				otellog.LogError(ctx, "Update resource local index state failed", err)
			}
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to update resource local index state")
		}
		res.LocalIndexStatus = nextIndexStatus
		res.SyncMark = ""
	}
	if err := tx.Commit(); err != nil {
		span.SetStatus(codes.Error, "Commit resource update transaction failed")
		otellog.LogError(ctx, "Commit resource update transaction failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails("failed to update resource")
	}
	if res.CatalogID != "" {
		parentCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resourceParentCleanupTimeout)
		err := rs.ps.UpsertResourceParents(parentCtx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
			interfaces.AUTH_RESOURCE_TYPE_CATALOG, []interfaces.PermissionResourceParent{{
				ResourceID: res.ID, ParentID: res.CatalogID,
			}})
		cancel()
		if err != nil {
			logger.Errorf("Upsert resource parent after resource update: resource %s: %v", res.ID, err)
			span.SetStatus(codes.Error, "failed to register resource parent")
			return err
		}
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func hasMissingVectorFeatureDimensions(schema []*interfaces.Property) bool {
	for _, property := range schema {
		for _, feature := range property.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector {
				continue
			}
			if feature.Config == nil {
				return true
			}
			if _, exists := feature.Config["dimension"]; !exists {
				return true
			}
		}
	}
	return false
}

func resourceLocalIndexMappingFingerprint(res *interfaces.Resource) (string, error) {
	if UsesResourceDataForIndexBuild(res) {
		return ResourceIndexConfigFingerprint(res)
	}
	resourceCopy := *res
	if res.IndexConfig != nil {
		indexConfigCopy := *res.IndexConfig
		indexConfigCopy.PrimaryKeyFields = nil
		indexConfigCopy.IncrementalFields = nil
		resourceCopy.IndexConfig = &indexConfigCopy
	}
	return ResourceIndexConfigFingerprint(&resourceCopy)
}

// SetEnabled changes only a Resource's enabled state.
func (rs *resourceService) SetEnabled(ctx context.Context, id string, enabled bool) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Set resource enabled")
	defer span.End()

	if err := rs.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		ID:   id,
	}, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
		return nil, err
	}

	res, err := rs.ra.GetByID(ctx, nil, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get resource failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_GetFailed).WithErrorDetails(err.Error())
	}
	if res == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if res.Category == interfaces.ResourceCategoryAPI {
		res = deepcopy.Copy(res).(*interfaces.Resource)
	}
	decodeResourceLogicFields(res)
	completeResourceFilterability(res)
	if res.Builtin && !interfaces.IsBuiltinAdmin(ctx) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("built-in resources are restricted to the built-in administrator")
	}
	if res.Enabled == enabled {
		span.SetStatus(codes.Ok, "")
		public, _ := redactResource(res)
		return public, nil
	}

	accountInfo := interfaces.AccountInfo{}
	if v := ctx.Value(interfaces.ACCOUNT_INFO_KEY); v != nil {
		accountInfo = v.(interfaces.AccountInfo)
	}
	expectedUpdateTime := res.UpdateTime
	updateTime := max(time.Now().UnixMilli(), expectedUpdateTime+1)
	rowsAffected, err := rs.ra.UpdateEnabled(ctx, res.ID, enabled, expectedUpdateTime, updateTime, accountInfo)
	if err != nil {
		span.SetStatus(codes.Error, "Set resource enabled failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_UpdateFailed).WithErrorDetails(err.Error())
	}
	if rowsAffected == 0 {
		span.SetStatus(codes.Error, "Resource update conflict")
		return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}

	span.SetStatus(codes.Ok, "")
	public, _ := redactResource(res)
	return public, nil
}

// UpdateStatus updates a Resource's status.
func (rs *resourceService) UpdateStatus(ctx context.Context, id string, status string, statusMessage string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update resource status")
	defer span.End()

	if err := rs.ra.UpdateStatus(ctx, nil, id, status, statusMessage); err != nil {
		span.SetStatus(codes.Error, "Update resource status failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// UpdateDiscoverStatus updates a Resource's last discover status.
func (rs *resourceService) UpdateDiscoverStatus(ctx context.Context, id string, status string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update resource discover status")
	defer span.End()

	if err := rs.ra.UpdateDiscoverStatus(ctx, id, status); err != nil {
		span.SetStatus(codes.Error, "Update resource discover status failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// DeleteByIDs deletes Resources by IDs.
func (rs *resourceService) DeleteByIDs(ctx context.Context, ids []string, ignoreMissing, onlyIfStale bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete resources")
	defer span.End()

	if ignoreMissing && onlyIfStale {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("only_if_stale cannot be combined with ignore_missing")
	}
	if len(ids) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	// Ask bkn-safe for explicit per-ID delete decisions before loading rows. With
	// ignoreMissing, denied IDs are resolved after loading and accepted only when
	// they are actually absent.
	requirements := make([]interfaces.PermissionRequirement, 0, len(ids))
	for _, id := range ids {
		requirements = append(requirements, interfaces.PermissionRequirement{
			Resource: interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
				ID:   id,
			},
			Operation: interfaces.OPERATION_TYPE_DELETE,
		})
	}
	decisions, err := rs.ps.CheckPermissions(ctx, requirements)
	if err != nil {
		span.SetStatus(codes.Error, "Check resource permissions error")
		return err
	}
	allowedByID := make(map[string]bool, len(decisions))
	for _, decision := range decisions {
		allowedByID[decision.ResourceID] = decision.Allowed
	}
	if !ignoreMissing {
		for _, id := range ids {
			if allowedByID[id] {
				continue
			}
			return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
				WithErrorDetails("Access denied: insufficient permissions for resource's delete operation.")
		}
	}

	// Load the requested Resources once so built-in visibility and the deletion
	// lifecycle use the same immutable rows.
	resourcesByID, err := rs.ra.GetByIDs(ctx, ids)
	if err != nil {
		span.SetStatus(codes.Error, "Get resources failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	existingIDs := make([]string, 0, len(resourcesByID))
	resources := make([]*interfaces.Resource, 0, len(resourcesByID))
	for _, id := range ids {
		if res, exists := resourcesByID[id]; exists {
			existingIDs = append(existingIDs, id)
			resources = append(resources, res)
		}
	}

	if ignoreMissing {
		for _, id := range existingIDs {
			if !allowedByID[id] {
				return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
					WithErrorDetails("Access denied: insufficient permissions for resource's delete operation.")
			}
		}
	}
	if !interfaces.IsBuiltinAdmin(ctx) {
		for _, res := range resources {
			if res.Builtin {
				return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
					WithErrorDetails("built-in resources are restricted to the built-in administrator")
			}
		}
	}

	if !ignoreMissing {
		for _, id := range ids {
			if _, exists := resourcesByID[id]; !exists {
				return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound).
					WithErrorDetails(fmt.Sprintf("id %s not found", id))
			}
		}
	}
	if len(existingIDs) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}
	if onlyIfStale {
		for _, res := range resources {
			if res.Status != interfaces.ResourceStatusStale || res.LastDiscoverStatus != interfaces.DiscoverStatusMissing {
				return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_DeleteConflict)
			}
		}
	}

	for _, res := range resources {
		if err := rs.rejectResourceOperationWhenActiveDiscoverTask(ctx, res.ID); err != nil {
			span.SetStatus(codes.Error, "Active resource refresh prevents resource deletion")
			return err
		}
		if err := rs.rejectResourceOperationWhenActiveBuildTask(ctx, res.ID, false); err != nil {
			span.SetStatus(codes.Error, "Active build task prevents resource deletion")
			return err
		}
	}

	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		span.SetStatus(codes.Error, "Begin resource deletion transaction failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_DeleteFailed).
			WithErrorDetails("failed to delete resources")
	}
	defer func() { _ = tx.Rollback() }()

	err = rs.ra.DeleteByIDs(ctx, tx, existingIDs, onlyIfStale)
	if err == nil {
		err = rs.bsa.DeleteByResourceIDs(ctx, tx, existingIDs)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if errors.Is(err, interfaces.ErrResourceDeleteConditionNotMet) {
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				span.SetStatus(codes.Error, "Rollback conditional resource deletion failed")
				return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_DeleteFailed).
					WithErrorDetails("failed to delete resources")
			}
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_DeleteConflict)
		}
		span.SetStatus(codes.Error, "Delete resources failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_DeleteFailed).
			WithErrorDetails("failed to delete resources")
	}

	parentIDs := make([]string, 0, len(resources))
	for _, res := range resources {
		parentIDs = append(parentIDs, res.ID)
	}
	if len(parentIDs) > 0 {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resourceParentCleanupTimeout)
		if cleanupErr := rs.ps.DeleteResourceParents(cleanupCtx,
			interfaces.AUTH_RESOURCE_TYPE_RESOURCE, parentIDs); cleanupErr != nil {
			// The local rows are already gone. Keep deleting the remaining
			// external state; an orphan parent edge is safer than restoring an
			// edge for a Resource that no longer exists.
			logger.Errorf("Delete resource parents after resource deletion: %v", cleanupErr)
		}
		cancel()
	}

	for _, res := range resources {
		if res.Category == interfaces.ResourceCategoryDataset {
			if err := rs.ds.Delete(ctx, res); err != nil {
				logger.Errorf("Delete dataset failed after resource deletion: %v", err)
			}
		}
	}

	permissionCleanupCtx, cancelPermissionCleanup := context.WithTimeout(
		context.WithoutCancel(ctx), resourcePermissionCleanupTimeout)
	permissionCleanupErr := rs.ps.DeleteResources(permissionCleanupCtx,
		interfaces.AUTH_RESOURCE_TYPE_RESOURCE, existingIDs)
	cancelPermissionCleanup()
	if permissionCleanupErr != nil {
		logger.Errorf("Delete resource permissions after resource deletion: %v", permissionCleanupErr)
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// checkExistByID checks if a resource exists by ID.
func (rs *resourceService) checkExistByID(ctx context.Context, id string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Check resource exist by ID")
	defer span.End()

	res, err := rs.ra.GetByID(ctx, nil, id)
	if err != nil {
		span.SetStatus(codes.Error, "GetByID failed")
		return false, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return res != nil, nil
}

func (rs *resourceService) InternalUpdateLocalIndexName(ctx context.Context, tx *sql.Tx, id, localIndexName string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalUpdateLocalIndexName")
	defer span.End()

	return rs.ra.UpdateLocalIndexName(ctx, tx, id, localIndexName)
}

func (rs *resourceService) InternalPublishLocalIndex(ctx context.Context, tx *sql.Tx, id, indexName, syncMark string,
	expectedUpdateTime int64) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalPublishLocalIndex")
	defer span.End()

	// Discovery also uses this version. Advance it so a scan based on the
	// previously published index cannot commit after the replacement.
	updateTime := max(time.Now().UnixMilli(), expectedUpdateTime+1)
	return rs.ra.UpdateLocalIndexState(ctx, tx, id, interfaces.ResourceLocalIndexStatusAvailable,
		indexName, syncMark, expectedUpdateTime, updateTime)
}

func (rs *resourceService) InternalUpdateSemanticMetadata(ctx context.Context,
	tx *sql.Tx, res *interfaces.Resource, expectedUpdateTime int64) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalUpdateSemanticMetadata")
	defer span.End()

	if res != nil && res.Category == interfaces.ResourceCategoryAPI {
		return invalidAPIResourceError(ctx, "API resource schema and definition are managed by users")
	}
	completeResourceFilterability(res)
	if err := encodeResourceLogicFields(res); err != nil {
		span.SetStatus(codes.Error, "Encode resource definition failed")
		return err
	}
	rowsAffected, err := rs.ra.UpdateSemanticMetadata(ctx, tx, res, expectedUpdateTime)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}
	return nil
}

// The discovery field naming function is licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.

// ResolvePublicPropertyNames assigns a public name to each original name.
// Saved source and system names take precedence over newly discovered names.
func ResolvePublicPropertyNames(originalNames []string, savedFields map[string]*interfaces.Property) map[string]string {
	savedNames, reservedNames := savedPropertyNamesAndReferences(originalNames, savedFields)
	return resolvePublicPropertyNames(originalNames, savedNames, reservedNames)
}

// ResolveTablePublicPropertyNames 为 Table 重扫保留索引键已知的别名绑定。
func ResolveTablePublicPropertyNames(originalNames []string, savedFields map[string]*interfaces.Property, indexConfig *interfaces.ResourceIndexConfig) map[string]string {
	savedNames, reservedNames := savedPropertyNamesAndReferences(originalNames, savedFields)
	if indexConfig != nil {
		// 仅预留上一份 Schema 中的异名绑定，普通列同名恢复时沿用原始名。
		for originalName, field := range savedFields {
			if field == nil || field.Name == originalName || !isDiscoveredPropertyName(field.Name, originalName) {
				continue
			}
			if slices.Contains(indexConfig.PrimaryKeyFields, field.Name) || slices.Contains(indexConfig.IncrementalFields, field.Name) {
				reservedNames[field.Name] = struct{}{}
			}
		}
	}
	return resolvePublicPropertyNames(originalNames, savedNames, reservedNames)
}

// ResolveIndexPublicPropertyNames also reserves object names from the source mapping.
func ResolveIndexPublicPropertyNames(originalNames []string, savedFields map[string]*interfaces.Property, objectFields []string) map[string]string {
	savedNames, reservedNames := savedPropertyNamesAndReferences(originalNames, savedFields)
	objectNames := indexObjectNameSet(originalNames, objectFields)
	for originalName, name := range savedNames {
		if _, isObject := objectNames[name]; name != originalName && isObject {
			delete(savedNames, originalName)
		}
	}
	// A source field can publish under its own name even if that name also denotes an object.
	for _, originalName := range originalNames {
		delete(objectNames, originalName)
	}
	maps.Copy(reservedNames, objectNames)
	return resolvePublicPropertyNames(originalNames, savedNames, reservedNames)
}

func savedPropertyNamesAndReferences(originalNames []string, savedFields map[string]*interfaces.Property) (map[string]string, map[string]struct{}) {
	savedNames := make(map[string]string, len(savedFields))
	reservedNames := make(map[string]struct{})
	for _, originalName := range originalNames {
		field := savedFields[originalName]
		if field == nil {
			continue
		}
		if isDiscoveredPropertyName(field.Name, originalName) {
			savedNames[originalName] = field.Name
		}
		for _, feature := range field.Features {
			if feature.RefProperty != "" {
				reservedNames[feature.RefProperty] = struct{}{}
			}
		}
	}
	return savedNames, reservedNames
}

func resolvePublicPropertyNames(originalNames []string, savedNames map[string]string, reservedNames map[string]struct{}) map[string]string {
	names := make(map[string]string, len(originalNames))
	used := make(map[string]bool, len(originalNames)+len(reservedNames))
	for _, originalName := range originalNames {
		name := savedNames[originalName]
		if name == "" || used[name] {
			continue
		}
		names[originalName] = name
		used[name] = true
	}
	for name := range reservedNames {
		used[name] = true
	}
	for _, originalName := range originalNames {
		if names[originalName] == "" && originalName != "" && !used[originalName] && !interfaces.IsReservedPublicFieldName(originalName) {
			names[originalName] = originalName
		}
		// Generated names must also avoid originals whose public names differ.
		used[originalName] = true
	}
	for i, originalName := range originalNames {
		if names[originalName] != "" {
			continue
		}
		stem := generatedPropertyNameStem(originalName)
		if stem == "" {
			stem = "column_" + strconv.Itoa(i+1)
		}
		name := generatedPropertyName(stem, 0)
		for sequence := 2; used[name]; sequence++ {
			name = generatedPropertyName(stem, sequence)
		}
		names[originalName] = name
		used[name] = true
	}
	return names
}

func generatedPropertyNameStem(originalName string) string {
	normalized := interfaces.ReplaceUnsupportedPublicFieldNameCharacters(originalName)
	stem := strings.TrimLeft(normalized, "_")
	if stem != "" && (strings.HasPrefix(normalized, "_") || (stem[0] >= '0' && stem[0] <= '9')) {
		return "field_" + stem
	}
	return stem
}

func generatedPropertyName(stem string, sequence int) string {
	suffix := ""
	if sequence > 0 {
		suffix = "_" + strconv.Itoa(sequence)
	}
	return stem[:min(len(stem), interfaces.MaxLength_PropertyName-len(suffix))] + suffix
}

func isDiscoveredPropertyName(name, originalName string) bool {
	if name == "" || interfaces.IsReservedPublicFieldName(name) {
		return false
	}
	if name == originalName {
		return true
	}
	stem := generatedPropertyNameStem(originalName)
	if stem == "" {
		// A source name without usable characters is assigned column_<ordinal>.
		ordinalAndSuffix, ok := strings.CutPrefix(name, "column_")
		ordinalText, _, _ := strings.Cut(ordinalAndSuffix, "_")
		ordinal, err := strconv.Atoi(ordinalText)
		if !ok || err != nil || ordinal < 1 || strconv.Itoa(ordinal) != ordinalText {
			return false
		}
		stem = "column_" + ordinalText
	}
	if name == generatedPropertyName(stem, 0) {
		return true
	}
	separator := strings.LastIndexByte(name, '_')
	if separator < 0 {
		return false
	}
	sequence, err := strconv.Atoi(name[separator+1:])
	return err == nil && sequence >= 2 && name == generatedPropertyName(stem, sequence)
}

func (rs *resourceService) InternalUpdateDiscoveryMetadata(ctx context.Context,
	tx *sql.Tx, res *interfaces.Resource, expectedUpdateTime int64) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalUpdateDiscoveryMetadata")
	defer span.End()

	if res == nil {
		span.SetStatus(codes.Error, "Resource is required")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if res.Category == interfaces.ResourceCategoryAPI {
		return invalidAPIResourceError(ctx, "API resources do not support discovery updates")
	}
	ownedTx := false
	if tx == nil {
		var err error
		tx, err = rs.db.BeginTx(ctx, nil)
		if err != nil {
			span.SetStatus(codes.Error, "Begin discovery metadata transaction failed")
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to update discovery metadata")
		}
		ownedTx = true
		defer func() { _ = tx.Rollback() }()
	}

	current, err := rs.ra.GetByID(ctx, tx, res.ID)
	if err != nil {
		span.SetStatus(codes.Error, "Read resource for discovery metadata update failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_UpdateFailed).
			WithErrorDetails("failed to update discovery metadata")
	}
	if current == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if current.Category == interfaces.ResourceCategoryAPI {
		return invalidAPIResourceError(ctx, "API resources do not support discovery updates")
	}
	storedProperties := make(map[string]*interfaces.Property, len(current.SchemaDefinition))
	for _, property := range current.SchemaDefinition {
		if property == nil {
			continue
		}
		binding := property.OriginalName
		if binding == "" && current.Category == interfaces.ResourceCategoryFileset {
			// Fileset discovery uses the source column name as the public name.
			binding = property.Name
		}
		if binding != "" {
			storedProperties[binding] = property
		}
	}
	for _, property := range res.SchemaDefinition {
		if property == nil {
			continue
		}
		if stored := storedProperties[property.OriginalName]; stored != nil {
			if stored.Filterable != nil {
				property.Filterable = stored.Filterable
			}
			if current.Category == interfaces.ResourceCategoryIndex {
				property.Features = preserveIndexFeatureOrder(stored.Features, property.Features)
			}
		}
		if property.Type == interfaces.DataType_Other {
			property.Filterable = new(false)
		} else {
			property.SetDefaultFilterable()
		}
	}
	// 扫描结果必须可形成有效契约；旧契约无法读取时允许修复，但不能继续信任已有索引。
	previousFingerprint, previousFingerprintErr := ResourceIndexConfigFingerprint(current)
	currentFingerprint, err := ResourceIndexConfigFingerprint(res)
	if err != nil {
		span.SetStatus(codes.Error, "Fingerprint discovered resource failed")
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(fmt.Sprintf("invalid discovered resource index configuration: %v", err))
	}

	res.UpdateTime = max(res.UpdateTime, expectedUpdateTime+1)
	rowsAffected, err := rs.ra.UpdateDiscoveryMetadata(ctx, tx, res, expectedUpdateTime)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}
	if (previousFingerprintErr != nil || previousFingerprint != currentFingerprint) && HasAvailableLocalIndex(current) {
		updated, err := rs.ra.UpdateLocalIndexState(ctx, tx, current.ID,
			interfaces.ResourceLocalIndexStatusStale, current.LocalIndexName, "", res.UpdateTime, res.UpdateTime)
		if err != nil || !updated {
			span.SetStatus(codes.Error, "Mark discovered resource local index stale failed")
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to mark resource local index stale")
		}
		res.LocalIndexStatus = interfaces.ResourceLocalIndexStatusStale
		res.LocalIndexName = current.LocalIndexName
		res.SyncMark = ""
	}
	if ownedTx {
		if err := tx.Commit(); err != nil {
			span.SetStatus(codes.Error, "Commit discovery metadata transaction failed")
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				verrors.VegaBackend_Resource_InternalError_UpdateFailed).
				WithErrorDetails("failed to update discovery metadata")
		}
	}
	return nil
}

// InternalCreate 为已授权内部流程准备资源并管理完整创建事务；失败先回滚，再尽力清理外部副作用。
func (rs *resourceService) InternalCreate(ctx context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
	var catalog *interfaces.Catalog
	if req.Category == interfaces.ResourceCategoryLogicalView {
		var err error
		catalog, err = rs.cs.InternalGetByID(ctx, req.CatalogID, false)
		if err != nil {
			return nil, err
		}
	}
	return rs.createWithCatalog(ctx, req, catalog)
}

func (rs *resourceService) createWithCatalog(ctx context.Context, req *interfaces.CreateResourceRequest, catalog *interfaces.Catalog) (*interfaces.Resource, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ResourceService.InternalCreate")
	defer span.End()

	res, err := rs.prepareNewResource(ctx, req, catalog)
	if err != nil {
		return nil, err
	}

	if res.Category == interfaces.ResourceCategoryDataset {
		if err := rs.ds.Create(ctx, res); err != nil {
			return nil, err
		}
	}

	datasetSnapshot := *res
	completed := false
	parentAttempted := false
	defer func() {
		if completed || !parentAttempted && res.Category != interfaces.ResourceCategoryDataset {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resourceParentCleanupTimeout)
		defer cancel()

		if parentAttempted {
			if err := rs.ps.DeleteResourceParents(cleanupCtx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, []string{res.ID}); err != nil {
				logger.Errorf("Delete resource parent after resource creation failure: resource %s: %v", res.ID, err)
			}
		}
		if res.Category == interfaces.ResourceCategoryDataset {
			if err := rs.ds.Delete(cleanupCtx, &datasetSnapshot); err != nil {
				logger.Errorf("Delete dataset index after resource creation failure: resource %s: %v", res.ID, err)
			}
		}
	}()

	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		otellog.LogError(ctx, "Create resource transaction failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_CreateFailed).WithErrorDetails("failed to create resource")
	}
	defer func() { _ = tx.Rollback() }()

	if err := rs.ra.Create(ctx, tx, res); err != nil {
		otellog.LogError(ctx, "Create resource failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_CreateFailed).WithErrorDetails("failed to create resource")
	}

	// 登记可能已部分生效的外部副作用，以便 Upsert 或后续 Commit 失败时清理。
	parentAttempted = true
	parentCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resourceParentCleanupTimeout)
	err = rs.ps.UpsertResourceParents(parentCtx, interfaces.AUTH_RESOURCE_TYPE_RESOURCE, interfaces.AUTH_RESOURCE_TYPE_CATALOG,
		[]interfaces.PermissionResourceParent{{ResourceID: res.ID, ParentID: res.CatalogID}})
	cancel()
	if err != nil {
		logger.Errorf("Upsert resource parent after resource creation: resource %s: %v", res.ID, err)
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		otellog.LogError(ctx, "Commit resource creation transaction failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_Resource_InternalError_CreateFailed).WithErrorDetails("failed to create resource")
	}
	completed = true
	span.SetStatus(codes.Ok, "")
	return res, nil
}

func (rs *resourceService) InternalUpdateStatus(ctx context.Context, tx *sql.Tx, id string, status string, statusMessage string) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	return rs.ra.UpdateStatus(ctx, tx, id, status, statusMessage)
}

func (rs *resourceService) rejectResourceOperationWhenActiveBuildTask(ctx context.Context, resourceID string, includePending bool) error {
	statuses := []string{interfaces.BuildTaskStatusRunning, interfaces.BuildTaskStatusStopping}
	if includePending {
		statuses = append([]string{interfaces.BuildTaskStatusPending}, statuses...)
	}
	tasks, err := rs.bta.InternalList(ctx, interfaces.BuildTasksQueryParams{
		PaginationQueryParams: interfaces.PaginationQueryParams{Limit: 1},
		ResourceID:            resourceID,
		Statuses:              statuses,
	})
	if err != nil {
		otellog.LogError(ctx, "Check active build task failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if len(tasks) > 0 {
		if includePending && tasks[0].Status == interfaces.BuildTaskStatusPending {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_Exist).
				WithErrorDetails("resource has a pending build task; wait until it finishes")
		}
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_HasRunningExecution).
			WithErrorDetails("resource has a running build task; wait until it finishes")
	}
	return nil
}

func (rs *resourceService) rejectResourceOperationWhenActiveDiscoverTask(ctx context.Context, resourceID string) error {
	tasks, err := rs.dta.InternalList(ctx, interfaces.DiscoverTaskQueryParams{
		PaginationQueryParams: interfaces.PaginationQueryParams{Limit: 1},
		ResourceID:            resourceID,
		Statuses: []string{
			interfaces.DiscoverTaskStatusPending,
			interfaces.DiscoverTaskStatusRunning,
		},
	})
	if err != nil {
		otellog.LogError(ctx, "Check active resource refresh task failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			verrors.VegaBackend_DiscoverTask_InternalError_GetFailed).WithErrorDetails(err.Error())
	}
	if len(tasks) > 0 {
		return httperrors.NewHTTPError(ctx, http.StatusConflict,
			verrors.VegaBackend_DiscoverTask_ResourceRefreshInProgress).
			WithErrorDetails("resource has a pending or running metadata refresh task; wait until it finishes")
	}
	return nil
}

// The property binding comparison is licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.

func propertyBindingsChanged(currentSch, preparedSch []*interfaces.Property) bool {
	// API 数组行按公开字段顺序读取。
	return !slices.EqualFunc(currentSch, preparedSch, func(current, prepared *interfaces.Property) bool {
		return current.Name == prepared.Name && current.OriginalName == prepared.OriginalName
	})
}

func (rs *resourceService) validateResourceUpdateScope(ctx context.Context, res *interfaces.Resource,
	req *interfaces.UpdateResourceRequest) (bool, *interfaces.PreparedLogicalView, error) {
	if res.Category == interfaces.ResourceCategoryAPI {
		return false, nil, nil
	}
	if res.Category == interfaces.ResourceCategoryLogicalView {
		if req.ExpectedUpdateTime > 0 && req.ExpectedUpdateTime != res.UpdateTime {
			return false, nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
		}
		lvs := GetLogicalViewService()
		if lvs == nil {
			return false, nil, logicalViewServiceUnavailable(ctx)
		}
		catalog, err := rs.cs.InternalGetByID(ctx, res.CatalogID, false)
		if err != nil {
			return false, nil, err
		}
		prepared, err := prepareLogicalView(ctx, lvs, logicalViewUpdateDraft(res, req), catalog)
		if err != nil {
			return false, nil, err
		}
		if prepared.LogicalType != res.LogicalType {
			return false, nil, unsupportedResourceUpdateError(ctx, "logical_type cannot be changed")
		}
		return lvs.LogicalViewChangedForBuild(res, prepared), prepared, nil
	}
	indexConfigChanged := req.IndexConfig != nil && !reflect.DeepEqual(res.IndexConfig, req.IndexConfig)
	if req.SchemaDefinition == nil {
		return indexConfigChanged, nil, nil
	}
	if res.Category == interfaces.ResourceCategoryDataset {
		if err := validateDatasetPropertyNames(ctx, res.SchemaDefinition, req.SchemaDefinition, res.Builtin); err != nil {
			return false, nil, err
		}
	}
	// A stored legacy schema can contain a self-referencing ref_property written by the platform before
	// migration. The request was normalized at ingress; normalize both sides before comparison so an
	// ordinary edit without schema changes is not classified as a build-related change.
	NormalizeSelfReferencingFeatures(res.SchemaDefinition)
	schemaChanged, err := validateMutableSchemaUpdate(ctx, res, req.SchemaDefinition)
	return schemaChanged || indexConfigChanged, nil, err
}

func (rs *resourceService) validateIndexConfigModels(ctx context.Context, schema []*interfaces.Property,
	indexConfig *interfaces.ResourceIndexConfig, category string, schemaSubmitted bool) error {
	defaultEmbeddingModelID := ""
	if indexConfig != nil {
		defaultEmbeddingModelID = strings.TrimSpace(indexConfig.DefaultEmbeddingModel)
	}
	models := map[string]*interfaces.SmallModel{}
	for _, prop := range schema {
		nativeVector := category == interfaces.ResourceCategoryIndex && IsPhysicalIndexVector(prop)
		for i := range prop.Features {
			feature := &prop.Features[i]
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector {
				continue
			}
			if feature.RefProperty != "" && feature.RefProperty != prop.Name {
				if len(feature.Config) > 0 {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
						WithErrorDetails(fmt.Sprintf("vector feature on field %q that references %q must not define config", prop.Name, feature.RefProperty))
				}
				continue
			}

			fieldName := prop.Name

			modelID := ""
			if feature.Config != nil {
				if value, ok := feature.Config["embedding_model"].(string); ok {
					modelID = strings.TrimSpace(value)
				}
			}
			if modelID == "" {
				modelID = defaultEmbeddingModelID
			}
			var sourceDimension int64
			if nativeVector {
				if modelID == "" {
					continue
				}
				var known bool
				sourceDimension, known = indexVectorDimension(prop)
				if !known {
					return unsupportedResourceUpdateError(ctx, fmt.Sprintf("source vector field %q dimension is missing or invalid", fieldName))
				}
			}
			if modelID == "" {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
					WithErrorDetails(fmt.Sprintf("embedding model is required for vector field %q; set config.embedding_model or index_config.default_embedding_model", fieldName))
			}

			model, ok := models[modelID]
			if !ok {
				var err error
				model, err = rs.mfs.GetModelByID(ctx, modelID)
				if err != nil || model == nil || model.EmbeddingDim <= 0 {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
						WithErrorDetails(fmt.Sprintf("embedding model ID %q for field %q not found", modelID, fieldName))
				}

				models[modelID] = model
			}
			if nativeVector {
				if int64(model.EmbeddingDim) != sourceDimension {
					return unsupportedResourceUpdateError(ctx, fmt.Sprintf(
						"embedding model %q dimension %d for field %q must match source vector dimension %d",
						modelID, model.EmbeddingDim, fieldName, sourceDimension))
				}
				continue
			}
			// 沿用已保存 Schema 时，旧维度由当前生效模型重新计算。
			if supplied, exists := feature.Config["dimension"]; schemaSubmitted && exists {
				dimension, valid := positiveIntegerConfigValue(supplied)
				if !valid || dimension != int64(model.EmbeddingDim) {
					return featureConfigError(ctx, fieldName, feature.FeatureType, "dimension",
						fmt.Sprintf("must match the effective embedding model dimension (%d)", model.EmbeddingDim))
				}
			}
			if feature.Config == nil {
				feature.Config = map[string]any{}
			}
			feature.Config["dimension"] = model.EmbeddingDim
		}
	}
	// A derived view may expose only the field carrying a source Feature while
	// its referenced vector field remains private. EE preparation validates the
	// reference against the complete source schema before reaching this point.
	if category != interfaces.ResourceCategoryLogicalView {
		if err := validateVectorFeatureReferences(schema, category == interfaces.ResourceCategoryIndex); err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(err.Error())
		}
	}
	return nil
}

func (rs *resourceService) validateIndexConfigAnalyzers(ctx context.Context, res *interfaces.Resource) error {
	defaultAnalyzer := ""
	if res.IndexConfig != nil {
		defaultAnalyzer = strings.TrimSpace(res.IndexConfig.DefaultFulltextAnalyzer)
	}
	for _, prop := range res.SchemaDefinition {
		for _, feature := range prop.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Fulltext ||
				res.Category == interfaces.ResourceCategoryIndex && feature.IsNative {
				continue
			}
			analyzer := strings.TrimSpace(fulltextAnalyzerConfigValue(feature.Config))
			if analyzer == "" {
				analyzer = defaultAnalyzer
			}
			if analyzer == "" {
				continue
			}
			fieldName := prop.Name
			if feature.RefProperty != "" {
				fieldName = feature.RefProperty
			}
			available, err := rs.lim.ValidateAnalyzer(ctx, analyzer)
			if err != nil {
				var unavailableErr *interfaces.IndexCapabilitiesUnavailableError
				if errors.As(err, &unavailableErr) {
					return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_IndexCapability_InternalError_Unavailable).
						WithErrorDetails(err.Error())
				}
				return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
					WithErrorDetails(err.Error())
			}
			if !available {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_Analyzer).
					WithErrorDetails(fmt.Sprintf("analyzer %q for field %q is unavailable", analyzer, fieldName))
			}
		}
	}
	return nil
}

// fulltextAnalyzerConfigFor 返回 Dataset mapping 使用的字段级 analyzer 配置。
// 缺省配置与显式 standard 必须区分；Dataset mapping 不读取资源默认 analyzer。
func fulltextAnalyzerConfigFor(prop *interfaces.Property) (string, bool) {
	for _, feature := range prop.Features {
		if feature.FeatureType == interfaces.PropertyFeatureType_Fulltext {
			return strings.TrimSpace(fulltextAnalyzerConfigValue(feature.Config)), true
		}
	}
	return "", false
}

// changedDatasetFulltextAnalyzer 检查已有全文字段的 mapping 分词器配置是否改变。
// 空索引也不能通过更新 mapping 修改 analyzer。
func changedDatasetFulltextAnalyzer(res *interfaces.Resource, req *interfaces.UpdateResourceRequest) string {
	requestedSchema := req.SchemaDefinition
	if requestedSchema == nil {
		requestedSchema = res.SchemaDefinition
	}
	current := make(map[string]string, len(res.SchemaDefinition))
	for _, prop := range res.SchemaDefinition {
		if analyzer, exists := fulltextAnalyzerConfigFor(prop); exists {
			current[prop.Name] = analyzer
		}
	}
	for _, prop := range requestedSchema {
		analyzer, exists := fulltextAnalyzerConfigFor(prop)
		if !exists {
			continue
		}
		if previous, exists := current[prop.Name]; exists && previous != analyzer {
			return prop.Name
		}
	}
	return ""
}

func fulltextAnalyzerConfigValue(config map[string]any) string {
	if config == nil {
		return ""
	}
	value, _ := config["analyzer"].(string)
	return value
}

func (rs *resourceService) prepareResourceIndex(ctx context.Context, res *interfaces.Resource, schemaSubmitted bool) error {
	readResourceData := UsesResourceDataForIndexBuild(res)
	if readResourceData {
		if err := validateFullOnlyConfig(ctx, res.IndexConfig); err != nil {
			return err
		}
		if err := ValidateIndexConfigKeyFields(ctx, res, res.IndexConfig); err != nil {
			return err
		}
		AddDefaultStringAndTextFeatures(res.SchemaDefinition, res.IndexConfig)
	}
	if err := validatePropertyFeatures(ctx, res); err != nil {
		return err
	}
	if readResourceData || res.Category == interfaces.ResourceCategoryTable || res.Category == interfaces.ResourceCategoryDataset {
		if err := validateKeywordConfig(ctx, res.SchemaDefinition, res.IndexConfig); err != nil {
			return err
		}
	}
	if readResourceData || res.Category == interfaces.ResourceCategoryTable {
		if err := validateLocalIndexVectorOutputs(ctx, res.SchemaDefinition); err != nil {
			return err
		}
	}
	if res.Category == interfaces.ResourceCategoryDataset {
		if err := validateDatasetVectorOutputs(ctx, res.SchemaDefinition); err != nil {
			return err
		}
	}
	// Derived views inherit features from the source schema.
	if readResourceData || res.Category != interfaces.ResourceCategoryLogicalView {
		if err := rs.validateIndexConfigModels(ctx, res.SchemaDefinition, res.IndexConfig, res.Category, schemaSubmitted); err != nil {
			return err
		}
		if readResourceData && res.Category == interfaces.ResourceCategoryLogicalView {
			if err := ValidateVectorFeatureReferences(res.SchemaDefinition); err != nil {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
					WithErrorDetails(err.Error())
			}
		}
		if err := rs.validateIndexConfigAnalyzers(ctx, res); err != nil {
			return err
		}
	}
	return nil
}

// IndexSourceDefinitionChanged compares the definitions used to fetch rows.
// The encoded definitions are used only for comparison and never persisted on a task.
func IndexSourceDefinitionChanged(before, after *interfaces.Resource) (bool, error) {
	if before.Category == interfaces.ResourceCategoryAPI && propertyBindingsChanged(before.SchemaDefinition, after.SchemaDefinition) {
		return true, nil
	}
	previous, err := IndexSourceDefinition(before)
	if err != nil {
		return false, err
	}
	current, err := IndexSourceDefinition(after)
	if err != nil {
		return false, err
	}
	return !bytes.Equal(previous, current), nil
}

// IndexSourceDefinition 返回构建数据读取使用的规范化来源定义。
func IndexSourceDefinition(res *interfaces.Resource) (jsontext.Value, error) {
	definition := res.LogicalViewDefinition
	var bindings any
	if res.Category == interfaces.ResourceCategoryAPI {
		definition = res.APIDefinition
	} else {
		bindings = res.SourceMetadata["sql_inputs"]
	}
	encoded, err := json.Marshal([]any{definition, bindings})
	raw := jsontext.Value(encoded)
	if err != nil || raw.Format(jsontext.ReorderRawObjects(true)) != nil {
		return nil, errors.New("invalid resource definition")
	}
	return raw, nil
}

// ValidateIndexConfigKeyFields 校验资源配置中的主键和增量字段是否仍与当前 schema 一致。
func ValidateIndexConfigKeyFields(ctx context.Context, res *interfaces.Resource, indexConfig *interfaces.ResourceIndexConfig) error {
	if indexConfig == nil {
		return nil
	}

	schemaFields := make(map[string]*interfaces.Property, len(res.SchemaDefinition))
	var columns map[string]interfaces.TableColumnMeta
	var columnsLoaded bool
	for _, property := range res.SchemaDefinition {
		if property == nil {
			continue
		}
		schemaFields[property.Name] = property
		if res.Category != interfaces.ResourceCategoryTable || property.Type != interfaces.DataType_Decimal ||
			(!slices.Contains(indexConfig.PrimaryKeyFields, property.Name) && !slices.Contains(indexConfig.IncrementalFields, property.Name)) {
			continue
		}
		if !columnsLoaded {
			var err error
			columns, err = table.ColumnMetadata(res)
			if err != nil {
				return unsupportedResourceUpdateError(ctx, err.Error())
			}
			columnsLoaded = true
		}
		prepared := *property
		prepared.Attributes = maps.Clone(property.Attributes)
		if _, err := local_index.DecimalIndexSchema([]*interfaces.Property{&prepared}, columns); err != nil {
			var decimalErr *interfaces.DecimalIndexError
			if errors.As(err, &decimalErr) && decimalErr.Reason == "missing_precision_scale" {
				continue
			}
			return unsupportedResourceUpdateError(ctx, err.Error())
		}
		schemaFields[property.Name] = &prepared
	}

	primaryKeys := make(map[string]struct{}, len(indexConfig.PrimaryKeyFields))
	for _, field := range indexConfig.PrimaryKeyFields {
		prop, exists := schemaFields[field]
		if !exists {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields).WithErrorDetails(fmt.Sprintf("primary_key_fields field %q is not in the resource schema", field))
		}
		if _, duplicate := primaryKeys[field]; duplicate {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields).WithErrorDetails(fmt.Sprintf("primary_key_fields contains duplicate field %q", field))
		}
		if !interfaces.IndexConfig_IsPrimaryKeyType(prop.Type) && !isIntegerDecimalKey(res.Category, prop) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields).WithErrorDetails(fmt.Sprintf("primary_key_fields field %q has unsupported type %q", field, prop.Type))
		}
		primaryKeys[field] = struct{}{}
	}

	incrementalKeys := make(map[string]struct{}, len(indexConfig.IncrementalFields))
	for _, field := range indexConfig.IncrementalFields {
		prop, exists := schemaFields[field]
		if !exists {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields).WithErrorDetails(fmt.Sprintf("incremental_fields field %q is not in the resource schema", field))
		}
		if _, duplicate := incrementalKeys[field]; duplicate {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields).WithErrorDetails(fmt.Sprintf("incremental_fields contains duplicate field %q", field))
		}
		if !interfaces.IndexConfig_IsIncrementalFieldType(prop.Type) && !isIntegerDecimalKey(res.Category, prop) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields).WithErrorDetails(fmt.Sprintf("incremental_fields field %q has unsupported type %q", field, prop.Type))
		}
		incrementalKeys[field] = struct{}{}
	}
	return nil
}

func isIntegerDecimalKey(category string, property *interfaces.Property) bool {
	if category != interfaces.ResourceCategoryTable || property.Type != interfaces.DataType_Decimal {
		return false
	}
	precision, hasPrecision := property.Attributes["precision"].(int)
	scale, hasScale := property.Attributes["scale"].(int)
	return hasPrecision && precision > 0 && hasScale && scale <= 0
}

func unsupportedResourceUpdateError(ctx context.Context, details string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
		WithErrorDetails(details)
}

func validatePropertyFeatures(ctx context.Context, res *interfaces.Resource) error {
	for _, property := range res.SchemaDefinition {
		seenTypes := make(map[string]struct{}, len(property.Features))
		seenNames := make(map[string]struct{}, len(property.Features))
		for _, feature := range property.Features {
			if strings.HasPrefix(feature.FeatureName, property.Name+".") {
				return unsupportedResourceUpdateError(ctx, fmt.Sprintf(
					"feature name %q must be relative to property %q", feature.FeatureName, property.Name))
			}
			if feature.FeatureName != "" {
				if _, exists := seenNames[feature.FeatureName]; exists {
					return unsupportedResourceUpdateError(ctx, fmt.Sprintf("property %q has more than one feature named %q", property.Name, feature.FeatureName))
				}
				seenNames[feature.FeatureName] = struct{}{}
			}
			if feature.FeatureType == "" || res.Category == interfaces.ResourceCategoryIndex && isNativeTextFeature(feature) {
				continue
			}
			if _, exists := seenTypes[feature.FeatureType]; exists {
				return unsupportedResourceUpdateError(ctx, fmt.Sprintf("property %q has more than one %q feature", property.Name, feature.FeatureType))
			}
			seenTypes[feature.FeatureType] = struct{}{}
		}
	}
	return nil
}

func validateKeywordConfig(ctx context.Context, schema []*interfaces.Property, indexConfig *interfaces.ResourceIndexConfig) error {
	if indexConfig != nil && indexConfig.DefaultKeywordIgnoreAbove != nil {
		value := *indexConfig.DefaultKeywordIgnoreAbove
		if value < 1 || value > interfaces.MaxKeywordIgnoreAbove {
			return unsupportedResourceUpdateError(ctx, fmt.Sprintf(
				"index_config.default_keyword_ignore_above must be an integer between 1 and %d",
				interfaces.MaxKeywordIgnoreAbove))
		}
	}
	for _, property := range schema {
		for _, feature := range property.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Keyword {
				continue
			}
			value, exists := feature.Config["ignore_above"]
			limit, valid := positiveIntegerConfigValue(value)
			if !exists || !valid || limit > interfaces.MaxKeywordIgnoreAbove {
				return unsupportedResourceUpdateError(ctx, fmt.Sprintf(
					"keyword feature on property %q must define config.ignore_above as an integer between 1 and %d",
					property.Name, interfaces.MaxKeywordIgnoreAbove))
			}
		}
	}
	return nil
}

// validateLocalIndexVectorOutputs reserves generated *_vector field names for
// string/text vector features that do not reuse an existing vector field.
func validateLocalIndexVectorOutputs(ctx context.Context, schema []*interfaces.Property) error {
	logicalFields := make(map[string]struct{}, len(schema))
	for _, property := range schema {
		logicalFields[property.Name] = struct{}{}
	}
	for _, property := range schema {
		if property.Type != interfaces.DataType_String && property.Type != interfaces.DataType_Text {
			continue
		}
		for _, feature := range property.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector || feature.RefProperty != "" {
				continue
			}
			generatedField := local_index.VectorFieldName(property.Name)
			if _, exists := logicalFields[generatedField]; exists {
				return unsupportedResourceUpdateError(ctx, fmt.Sprintf(
					"generated vector field %q conflicts with a logical property %q; set ref_property to reuse an existing vector field",
					generatedField, generatedField))
			}
		}
	}
	return nil
}

// validateDatasetVectorOutputs reserves generated *_vector field names for
// string/text vector features. Dataset does not support ref_property, so a
// feature always derives from the property it belongs to.
func validateDatasetVectorOutputs(ctx context.Context, schema []*interfaces.Property) error {
	if err := validateLocalIndexVectorOutputs(ctx, schema); err != nil {
		return err
	}
	parents := datasetObjectNames(schema)
	for _, property := range schema {
		for _, feature := range property.Features {
			// HTTP validation rejects this already. Keep the Dataset business
			// invariant here as well because internal callers can bypass the
			// HTTP adapter and call the service directly.
			if feature.RefProperty != "" {
				return unsupportedResourceUpdateError(ctx, "dataset does not support ref_property")
			}
			if feature.FeatureType == interfaces.PropertyFeatureType_Vector &&
				(property.Type == interfaces.DataType_String || property.Type == interfaces.DataType_Text) {
				generated := local_index.VectorFieldName(property.Name)
				if _, isParent := parents[generated]; isParent {
					return invalidPropertyNameError(ctx, generated, "generated vector field cannot be the parent of a declared field")
				}
			}
		}
	}
	return nil
}

func validateMutableSchemaUpdate(ctx context.Context, res *interfaces.Resource, requested []*interfaces.Property) (bool, error) {
	current, category := res.SchemaDefinition, res.Category
	allowPropertyAdditions := category == interfaces.ResourceCategoryDataset
	physicalSchema := category == interfaces.ResourceCategoryTable || category == interfaces.ResourceCategoryIndex
	if !allowPropertyAdditions && len(current) != len(requested) {
		return false, unsupportedResourceUpdateError(ctx, "schema_definition can only update field display_name, description, filterable, and features")
	}
	if len(requested) < len(current) {
		return false, unsupportedResourceUpdateError(ctx, "schema_definition cannot remove or rename fields")
	}

	currentByBinding := make(map[string]*interfaces.Property, len(current))
	for _, prop := range current {
		if prop == nil || prop.Name == "" {
			return false, unsupportedResourceUpdateError(ctx, "current schema_definition contains an invalid field")
		}
		binding := prop.OriginalName
		if binding == "" {
			return false, invalidPropertyNameError(ctx, prop.Name, "saved field is missing original_name; rediscover the resource")
		}
		if currentByBinding[binding] != nil {
			return false, invalidPropertyNameError(ctx, prop.Name, "source binding is ambiguous")
		}
		currentByBinding[binding] = prop
	}

	schemaChanged := false
	seenNames := make(map[string]struct{}, len(requested))
	seenBindings := make(map[string]struct{}, len(requested))
	for _, requestedProp := range requested {
		if requestedProp == nil || requestedProp.Name == "" {
			return false, unsupportedResourceUpdateError(ctx, "schema_definition contains an invalid field")
		}
		if _, dup := seenNames[requestedProp.Name]; dup {
			return false, invalidPropertyNameError(ctx, requestedProp.Name, "duplicate public name")
		}
		seenNames[requestedProp.Name] = struct{}{}
		binding := requestedProp.OriginalName
		if binding == "" {
			return false, invalidPropertyNameError(ctx, requestedProp.Name, "original_name is required")
		}
		if _, dup := seenBindings[binding]; dup {
			return false, invalidPropertyNameError(ctx, requestedProp.Name, "duplicate source binding")
		}
		seenBindings[binding] = struct{}{}
		currentProp, ok := currentByBinding[binding]
		if !ok {
			if !allowPropertyAdditions {
				if physicalSchema {
					return false, invalidPropertyNameError(ctx, requestedProp.Name, "source binding is not in the current schema")
				}
				return false, unsupportedResourceUpdateError(ctx, "schema_definition cannot add, remove, or rename fields")
			}
			if err := validateNewDatasetFieldFormat(ctx, requestedProp); err != nil {
				return false, err
			}
			schemaChanged = true
			continue
		}

		if physicalSchema && !isDiscoveredPropertyName(currentProp.Name, binding) {
			return false, invalidPropertyNameError(ctx, currentProp.Name, "saved public name does not match the discovery naming rules; rediscover the resource")
		}
		if category == interfaces.ResourceCategoryFileset && currentProp.Name != binding {
			return false, invalidPropertyNameError(ctx, currentProp.Name, "saved public name must match original_name; rediscover the resource")
		}
		if requestedProp.Name != currentProp.Name {
			return false, invalidPropertyNameError(ctx, requestedProp.Name, "saved public name cannot be changed")
		}

		currentComparable := *currentProp
		requestedComparable := *requestedProp
		currentComparable.DisplayName = ""
		currentComparable.Description = ""
		currentComparable.Features = nil
		currentComparable.Filterable = nil
		requestedComparable.DisplayName = ""
		requestedComparable.Description = ""
		requestedComparable.Features = nil
		requestedComparable.Filterable = nil
		if !common.JSONNumbersEqual(currentComparable, requestedComparable) {
			return false, unsupportedResourceUpdateError(ctx, "schema_definition can only update field display_name, description, filterable, and features")
		}
		if !mutableFeaturesEqual(currentProp.Features, requestedProp.Features) {
			schemaChanged = true
		}
	}
	for binding := range currentByBinding {
		if _, ok := seenBindings[binding]; !ok {
			return false, unsupportedResourceUpdateError(ctx, "schema_definition cannot remove fields or change their source bindings")
		}
	}
	return schemaChanged, nil
}

// mutableFeaturesEqual compares the index-relevant semantics of features for
// every Resource category that supports mutable feature configuration. Display
// metadata, persisted service flags, and order do not change the index contract.
// A missing vector dimension is treated as an omitted server-maintained value;
// an explicitly supplied dimension remains part of the comparison.
func mutableFeaturesEqual(current, requested []interfaces.PropertyFeature) bool {
	if len(current) != len(requested) {
		return false
	}
	currentCopy := append([]interfaces.PropertyFeature(nil), current...)
	requestedCopy := append([]interfaces.PropertyFeature(nil), requested...)
	normalize := func(features []interfaces.PropertyFeature) {
		for i := range features {
			features[i].DisplayName = ""
			features[i].Description = ""
			features[i].IsDefault = false
			features[i].IsNative = false
		}
		slices.SortFunc(features, func(left, right interfaces.PropertyFeature) int {
			if result := strings.Compare(left.FeatureType, right.FeatureType); result != 0 {
				return result
			}
			if result := strings.Compare(left.FeatureName, right.FeatureName); result != 0 {
				return result
			}
			return strings.Compare(left.RefProperty, right.RefProperty)
		})
	}
	normalize(currentCopy)
	normalize(requestedCopy)
	for i := range currentCopy {
		if currentCopy[i].FeatureType != interfaces.PropertyFeatureType_Vector ||
			requestedCopy[i].FeatureType != interfaces.PropertyFeatureType_Vector {
			continue
		}
		if _, supplied := requestedCopy[i].Config["dimension"]; supplied {
			continue
		}
		config := make(map[string]any, len(currentCopy[i].Config))
		for key, value := range currentCopy[i].Config {
			if key != "dimension" {
				config[key] = value
			}
		}
		currentCopy[i].Config = config
	}
	return common.JSONNumbersEqual(currentCopy, requestedCopy)
}

// withDefaultDatasetDateFormat 为新字段保存托管索引的物理格式。
func withDefaultDatasetDateFormat(property *interfaces.Property) *interfaces.Property {
	if !interfaces.DataType_HasDatePart(property.Type) {
		return property
	}
	if _, hasFormat := property.Attributes["format"]; hasFormat {
		return property
	}
	// The create and add-field paths validate the precision before applying defaults.
	_, format, err := local_index.ResolveDateMappingTypeAndFormat(property)
	if err != nil {
		return property
	}
	prepared := *property
	prepared.Attributes = make(map[string]any, len(property.Attributes)+1)
	maps.Copy(prepared.Attributes, property.Attributes)
	prepared.Attributes["format"] = format
	return &prepared
}

// InitializeJSONIndexAttributes 为 JSON 字段记录托管索引仅保存原值的统一策略。
// 已有 Dataset 字段不调用此函数，避免改变不可变的 enabled 参数。
func InitializeJSONIndexAttributes(schema []*interfaces.Property) {
	for _, prop := range schema {
		if prop.Type != interfaces.DataType_Json {
			continue
		}
		attributes := make(map[string]any, len(prop.Attributes)+1)
		for key, value := range prop.Attributes {
			attributes[key] = value
		}
		attributes["enabled"] = false
		prop.Attributes = attributes
	}
}

func datasetObjectNames(schema []*interfaces.Property) map[string]struct{} {
	parents := make(map[string]struct{})
	for _, prop := range schema {
		name := prop.Name
		for dot := strings.LastIndexByte(name, '.'); dot > 0; dot = strings.LastIndexByte(name, '.') {
			name = name[:dot]
			parents[name] = struct{}{}
		}
	}
	return parents
}

func applyMutableSchemaFields(current, requested []*interfaces.Property, category string) []*interfaces.Property {
	if requested == nil {
		return current
	}
	currentByBinding := make(map[string]*interfaces.Property, len(current))
	for _, prop := range current {
		currentByBinding[prop.OriginalName] = prop
	}
	for _, requestedProp := range requested {
		if currentProp, ok := currentByBinding[requestedProp.OriginalName]; ok {
			currentProp.DisplayName = requestedProp.DisplayName
			currentProp.Description = requestedProp.Description
			currentProp.Filterable = requestedProp.Filterable
			features := requestedProp.Features
			if category == interfaces.ResourceCategoryIndex {
				features = preserveIndexFeatureOrder(currentProp.Features, features)
			}
			currentProp.Features = features
			continue
		}
		if category == interfaces.ResourceCategoryDataset {
			InitializeJSONIndexAttributes([]*interfaces.Property{requestedProp})
			current = append(current, withDefaultDatasetDateFormat(requestedProp))
		}
	}
	return current
}

// ListAuthResourceEntries lists resource authorization entries with filters.
func (rs *resourceService) ListAuthResourceEntries(ctx context.Context, params interfaces.AuthResourceQueryParams) ([]*interfaces.AuthResourceEntry, int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ListAuthResourceEntries")
	defer span.End()

	params.IncludeBuiltin = interfaces.IsBuiltinAdmin(ctx)
	entries, total, err := rs.ra.ListAuthResourceEntries(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "ListAuthResourceEntries failed")
		return []*interfaces.AuthResourceEntry{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if len(entries) == 0 {
		return []*interfaces.AuthResourceEntry{}, total, nil
	}

	span.SetStatus(codes.Ok, "")
	return entries, total, nil
}

// CheckExistByCategories checks if Resources exists by catalog ID and categories.
func (rs *resourceService) CheckExistByCategories(ctx context.Context, catalogID string, categories []string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "CheckExistByCategories")
	defer span.End()

	return rs.ra.CheckExistByCategories(ctx, catalogID, categories)
}

func (rs *resourceService) InternalUpdateRowCount(ctx context.Context, tx *sql.Tx, source *interfaces.Resource, count, countTime int64) error {
	if source == nil || count < 0 || countTime <= 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody)
	}
	source.RowCount = &count
	source.RowCountTime = &countTime
	previous := source.UpdateTime
	// 数量采集不改变资源定义版本，避免使数据游标和用户编辑失效。

	updated, err := rs.ra.UpdateRowCount(ctx, tx, source, previous)
	if err != nil {
		return err
	}
	if updated != 1 {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_UpdateConflict)
	}
	return nil
}
