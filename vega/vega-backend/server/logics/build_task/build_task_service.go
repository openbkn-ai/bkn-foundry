// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package build_task provides BuildTask management business logic.
package build_task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/build_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	model_factory "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/model_factory"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/sync_checkpoint"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/tasknotify"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/user_mgmt"
)

var (
	btServiceOnce sync.Once
	btService     interfaces.BuildTaskService
)

const (
	buildTaskDispatchBuffer   = 1
	maxBuildTaskKeyValueBytes = 4096
)

type buildTaskService struct {
	appSetting *common.AppSetting
	bta        interfaces.BuildTaskAccess
	bss        interfaces.BuildScheduleService
	cf         interfaces.ConnectorFactory
	cs         interfaces.CatalogService
	lim        interfaces.LocalIndexManager // When deleting a task, drop its local index. Test Injection mock
	mfs        interfaces.ModelFactoryService
	rs         interfaces.ResourceService
	ums        interfaces.UserMgmtService
	np         notify.Publisher

	dispatchCh chan struct{}
}

var activeBuildTaskStatuses = []string{
	interfaces.BuildTaskStatusPending,
	interfaces.BuildTaskStatusRunning,
	interfaces.BuildTaskStatusStopping,
}

// NewBuildTaskService creates a new BuildTaskService.
func NewBuildTaskService(appSetting *common.AppSetting, rs interfaces.ResourceService) interfaces.BuildTaskService {
	btServiceOnce.Do(func() {
		taskService := &buildTaskService{
			appSetting: appSetting,
			bta:        logics.BTA,
			cf:         factory.NewConnectorFactory(appSetting),
			cs:         catalog.NewCatalogService(appSetting),
			lim:        local_index.NewLocalIndexManager(appSetting),
			mfs:        model_factory.NewModelFactoryService(appSetting),
			rs:         rs,
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			np:         logics.NP,

			dispatchCh: make(chan struct{}, buildTaskDispatchBuffer),
		}
		// 计划执行依赖任务服务，先创建任务实例再注入，避免循环初始化单例。
		taskService.bss = build_schedule.NewBuildScheduleService(appSetting, taskService, rs)
		btService = taskService
	})
	return btService
}

func (bts *buildTaskService) DispatchSignal() <-chan struct{} {
	return bts.dispatchCh
}

func (bts *buildTaskService) RequestDispatch() {
	select {
	case bts.dispatchCh <- struct{}{}:
	default:
	}
}

// Create creates a new build task. resource_id is taken from req.
func (bts *buildTaskService) Create(ctx context.Context, req *interfaces.CreateBuildTaskRequest) (string, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Create build task")
	defer span.End()

	resourceID := req.ResourceID
	resource, err := bts.rs.GetByID(ctx, resourceID)
	if err != nil {
		span.SetStatus(codes.Error, "Get resource failed")
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) {
			return "", httpErr
		}
		return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if resource == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}

	// Resource visibility does not imply catalog task management permission.
	allowed, _, err := bts.cs.CheckCatalogPermission(ctx, resource.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return "", err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return "", httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if req.Mode == interfaces.BuildTaskModeStreaming {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_StreamingUnsupported).
			WithErrorDetails("streaming build tasks are temporarily unsupported")
	}
	executeType, err := normalizeCreateBuildTaskExecuteType(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, "Invalid execute type")
		return "", err
	}
	if err := validateBuildTaskTarget(ctx, resource, executeType); err != nil {
		span.SetStatus(codes.Error, "Unsupported build target")
		return "", err
	}
	if resourcelogic.UsesResourceDataForIndexBuild(resource) {
		resource, err = bts.fullBuildSource(ctx, resource)
		if err != nil {
			return "", err
		}
	} else if err := validateBuildTaskKeyRequirements(ctx, resource, executeType); err != nil {
		span.SetStatus(codes.Error, "Build key requirements not met")
		return "", err
	}
	if err := validateBuildTaskDefaultFeatures(ctx, resource); err != nil {
		span.SetStatus(codes.Error, "Legacy string/text field configuration")
		return "", err
	}
	if executeType == interfaces.BuildTaskExecuteTypeIncremental {
		if err := validateIncrementalAdmission(ctx, resource); err != nil {
			span.SetStatus(codes.Error, "Incremental baseline unavailable")
			return "", err
		}
	}
	if executeType == interfaces.BuildTaskExecuteTypeKeys {
		keys, err := ValidateKeys(resource, req.Keys)
		if err != nil {
			return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidKeys).
				WithErrorDetails(err.Error())
		}
		if !resourcelogic.HasWritableLocalIndex(resource) {
			return "", keysIndexUnavailable(ctx)
		}
		req.Keys = keys
	} else if req.Keys != nil {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidKeys).
			WithErrorDetails("keys is only supported for execute_type=keys")
	}
	req.ExecuteType = executeType

	cat, err := bts.cs.GetByID(ctx, resource.CatalogID, false)
	if err != nil {
		span.SetStatus(codes.Error, "Get catalog failed")
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) {
			return "", httpErr
		}
		return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Catalog_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if cat == nil {
		span.SetStatus(codes.Error, "Catalog not found")
		return "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound)
	}
	if !cat.Enabled {
		span.SetStatus(codes.Error, "Catalog is disabled")
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
	}

	if err := bts.validateConnectorBuildSchema(ctx, resource, cat.ConnectorType); err != nil {
		span.SetStatus(codes.Error, "Source build schema rejected")
		return "", err
	}

	if executeType != interfaces.BuildTaskExecuteTypeKeys {
		scheduled := req.ScheduleID != "" && req.TriggerType == interfaces.BuildTaskTriggerScheduled
		if err := bts.rejectIfResourceHasActiveTask(ctx, resourceID, "", scheduled); err != nil {
			span.SetStatus(codes.Error, "Resource already has active build task")
			return "", err
		}
	}

	buildTask, err := bts.newBuildTaskFromCreateRequest(ctx, resource, req)
	if err != nil {
		return "", err
	}
	if err := validateBuildTaskAnalyzers(ctx, bts.lim, buildTask); err != nil {
		span.SetStatus(codes.Error, "Invalid fulltext analyzer")
		return "", err
	}

	if err := bts.bta.Create(ctx, buildTask); err != nil {
		otellog.LogError(ctx, "Create build task failed", err)
		return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_CreateFailed).
			WithErrorDetails(err.Error())
	}

	bts.RequestDispatch()

	span.SetStatus(codes.Ok, "")
	return buildTask.ID, nil
}

func validateBuildTaskAnalyzers(ctx context.Context, indexManager interfaces.LocalIndexManager, buildTask *interfaces.BuildTask) error {
	if indexManager == nil {
		return nil
	}
	if buildTask == nil || buildTask.IndexConfig == nil {
		return nil
	}
	for field, feature := range buildTask.IndexConfig.Features {
		if feature.Fulltext == nil || strings.TrimSpace(feature.Fulltext.Analyzer) == "" {
			continue
		}
		available, err := indexManager.ValidateAnalyzer(ctx, feature.Fulltext.Analyzer)
		if err != nil {
			var unavailableErr *interfaces.IndexCapabilitiesUnavailableError
			if errors.As(err, &unavailableErr) {
				return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_IndexCapability_InternalError_Unavailable).
					WithErrorDetails(err.Error())
			}
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_ValidateAnalyzerFailed).
				WithErrorDetails(err.Error())
		}
		if !available {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_Analyzer).
				WithErrorDetails(fmt.Sprintf("analyzer %q for field %q is unavailable", feature.Fulltext.Analyzer, field))
		}
	}
	return nil
}

func validateBuildTaskTarget(ctx context.Context, resource *interfaces.Resource, executeType string) error {
	if resourcelogic.SupportsIndexBuild(resource, executeType) {
		return nil
	}
	if !resourcelogic.SupportsIndexBuild(resource, interfaces.BuildTaskExecuteTypeFull) {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails("only tables, APIs, query views and composite views support build tasks")
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidExecuteType).
		WithErrorDetails(fmt.Sprintf("resource does not support %q index builds", executeType))
}

// fullBuildSource loads the protected definition only after checking access.
// The public resource can contain redacted API variables or SQL dependencies.
func (bts *buildTaskService) fullBuildSource(ctx context.Context, visible *interfaces.Resource) (*interfaces.Resource, error) {
	if err := validateBuildTaskKeyRequirements(ctx, visible, interfaces.BuildTaskExecuteTypeFull); err != nil {
		return nil, err
	}
	if err := bts.rs.CheckResourcePermission(ctx, visible.ID, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
		return nil, err
	}
	current, err := bts.rs.InternalGetByID(ctx, nil, visible.ID)
	if err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed)
	}
	if current == nil || current.CatalogID != visible.CatalogID || current.Category != visible.Category {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if err := resourcelogic.ValidateIndexSource(ctx, current); err != nil {
		return nil, err
	}
	return current, nil
}

func validateBuildTaskKeyRequirements(ctx context.Context, resource *interfaces.Resource, executeType string) error {
	if resource.IndexConfig == nil || len(resource.IndexConfig.PrimaryKeyFields) == 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_PrimaryKeyFields).
			WithErrorDetails("build task requires at least one primary_key_fields entry")
	}
	if executeType == interfaces.BuildTaskExecuteTypeIncremental && len(resource.IndexConfig.IncrementalFields) == 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_IncrementalFields).
			WithErrorDetails("incremental build requires at least one incremental_fields entry")
	}
	err := resourcelogic.ValidateIndexConfigKeyFields(ctx, resource, resource.IndexConfig)
	var validationErr *httperrors.HTTPError
	if !errors.As(err, &validationErr) {
		return err
	}
	switch validationErr.ErrorCode {
	case verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_PrimaryKeyFields).
			WithErrorDetails(validationErr.ErrorDetails)
	case verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_IncrementalFields).
			WithErrorDetails(validationErr.ErrorDetails)
	default:
		return err
	}
}

// ValidateKeys validates complete values for admitted primary key fields and deduplicates tuples.
func ValidateKeys(resource *interfaces.Resource, keys []map[string]any) ([]map[string]any, error) {
	if len(keys) == 0 || len(keys) > interfaces.MaxBuildTaskKeys {
		return nil, fmt.Errorf("keys must contain between 1 and %d entries", interfaces.MaxBuildTaskKeys)
	}
	if resource == nil || resource.IndexConfig == nil || len(resource.IndexConfig.PrimaryKeyFields) == 0 {
		return nil, fmt.Errorf("resource primary_key_fields are required")
	}

	fields := resource.IndexConfig.PrimaryKeyFields
	schemaTypes := make(map[string]string, len(resource.SchemaDefinition))
	for _, property := range resource.SchemaDefinition {
		if property != nil {
			schemaTypes[property.Name] = property.Type
		}
	}

	validated := make([]map[string]any, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for i, key := range keys {
		if len(key) != len(fields) {
			return nil, fmt.Errorf("keys[%d] must contain the complete resource primary key", i)
		}
		tuple := make([]interfaces.KeyValue, len(fields))
		for position, field := range fields {
			value, found := key[field]
			if !found || value == nil {
				return nil, fmt.Errorf("keys[%d] has no value for primary key field %q", i, field)
			}
			if value, ok := value.(string); ok && (len(value) == 0 || len(value) > maxBuildTaskKeyValueBytes) {
				return nil, fmt.Errorf("keys[%d] primary key field %q must contain 1 to %d bytes", i, field, maxBuildTaskKeyValueBytes)
			}
			normalized, err := normalizeKeyRequestValue(field, schemaTypes[field], value)
			if err != nil {
				// 转换错误可能包含原始主键值，对外只返回失败字段。
				return nil, fmt.Errorf("keys[%d] primary key field %q does not match the resource schema", i, field)
			}
			tuple[position] = interfaces.KeyValue{Key: field, Value: normalized}
		}
		fingerprint, err := jsoncodec.MarshalString(tuple)
		if err != nil {
			return nil, fmt.Errorf("could not encode keys[%d]", i)
		}
		if _, duplicate := seen[fingerprint]; duplicate {
			continue
		}
		seen[fingerprint] = struct{}{}
		canonicalKey := make(map[string]any, len(fields))
		for _, pair := range tuple {
			canonicalKey[pair.Key] = pair.Value
		}
		validated = append(validated, canonicalKey)
	}
	return validated, nil
}

// normalizeKeyRequestValue 将按键请求转换成读源产生的键值类型。
func normalizeKeyRequestValue(field, dataType string, value any) (any, error) {
	switch dataType {
	case interfaces.DataType_Date:
		text, ok := value.(string)
		if ok {
			date, err := time.Parse(time.DateOnly, text)
			if err == nil && date.Year() > 0 {
				return text, nil
			}
		}
		return nil, errors.New("date key must use YYYY-MM-DD")
	case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
		parsed, recognized, err := common.ParseCalendarValue(value)
		if err != nil {
			return nil, err
		}
		if !recognized || parsed.DateOnly {
			return nil, errors.New("invalid date-time key")
		}
		return parsed.Time, nil
	default:
		return local_index.NormalizeKeyValue(field, dataType, value)
	}
}

func keysIndexUnavailable(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_KeysIndexUnavailable).
		WithErrorDetails("keys build requires an available published local index; run a full build")
}

// validateConnectorBuildSchema 仅委托源端构建限制，service 不解释数据库原始类型。
func (bts *buildTaskService) validateConnectorBuildSchema(ctx context.Context, resource *interfaces.Resource, connectorType string) error {
	err := bts.cf.ValidateBuildSchema(connectorType, resource)
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, factory.ErrConnectorEntitlementDenied):
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Connector_EntitlementDenied)
	case errors.Is(err, factory.ErrConnectorDisabled):
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Connector_Disabled)
	case errors.Is(err, factory.ErrConnectorUnavailable):
		return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("source connector is unavailable")
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_UnsupportedSchemaFields).
			WithErrorDetails(err.Error())
	}
}

func validateBuildTaskDefaultFeatures(ctx context.Context, resource *interfaces.Resource) error {
	fields := resourcelogic.FieldsWithoutRequiredDefaultFeatures(resource.SchemaDefinition)
	if len(fields) == 0 {
		return nil
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
		verrors.VegaBackend_BuildTask_InvalidParameter_UnsupportedSchemaFields).
		WithErrorDetails(fmt.Sprintf(
			"fields %q use a legacy configuration without required default features; re-save the resource configuration, then create a new build task",
			fields,
		))
}

func normalizeCreateBuildTaskExecuteType(ctx context.Context, req *interfaces.CreateBuildTaskRequest) (string, error) {
	if req.Mode == interfaces.BuildTaskModeStreaming {
		if req.ExecuteType != "" {
			return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidExecuteType).
				WithErrorDetails("execute_type is only supported for batch build tasks")
		}
		return "", nil
	}
	if req.ExecuteType == "" {
		return interfaces.BuildTaskExecuteTypeFull, nil
	}
	if req.ExecuteType != interfaces.BuildTaskExecuteTypeIncremental &&
		req.ExecuteType != interfaces.BuildTaskExecuteTypeFull &&
		req.ExecuteType != interfaces.BuildTaskExecuteTypeKeys {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidExecuteType).
			WithErrorDetails("Invalid execute type")
	}
	return req.ExecuteType, nil
}

func (bts *buildTaskService) rejectIfResourceHasActiveTask(ctx context.Context, resourceID, excludeTaskID string, ignoreActiveKeys bool) error {
	params := interfaces.BuildTasksQueryParams{
		PaginationQueryParams: interfaces.PaginationQueryParams{Limit: 2},
		ResourceID:            resourceID,
		Statuses:              activeBuildTaskStatuses,
	}
	if ignoreActiveKeys {
		params.ExcludeExecuteType = interfaces.BuildTaskExecuteTypeKeys
	}
	tasks, err := bts.InternalList(ctx, params)
	if err != nil {
		otellog.LogError(ctx, "Check active build task failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	for _, task := range tasks {
		if excludeTaskID != "" && task.ID == excludeTaskID {
			continue
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_Exist).
			WithErrorDetails("Resource already has an active build task")
	}
	return nil
}

func (bts *buildTaskService) newBuildTaskFromCreateRequest(ctx context.Context, resource *interfaces.Resource, req *interfaces.CreateBuildTaskRequest) (*interfaces.BuildTask, error) {
	accountInfo := interfaces.AccountInfo{}
	if v := ctx.Value(interfaces.ACCOUNT_INFO_KEY); v != nil {
		accountInfo = v.(interfaces.AccountInfo)
	}

	now := time.Now().UnixMilli()
	buildTask := &interfaces.BuildTask{
		ID:          uuid.NewV7().String(),
		ScheduleID:  req.ScheduleID,
		TriggerType: interfaces.BuildTaskTriggerManual,
		ResourceID:  resource.ID,
		CatalogID:   resource.CatalogID,
		Status:      interfaces.BuildTaskStatusPending,
		Mode:        req.Mode,
		ExecuteType: req.ExecuteType,
		Keys:        req.Keys,
		TotalCount:  int64(len(req.Keys)),
		Creator:     accountInfo,
		CreateTime:  now,
	}
	if req.ScheduleID != "" && req.TriggerType == interfaces.BuildTaskTriggerScheduled {
		buildTask.TriggerType = interfaces.BuildTaskTriggerScheduled
	} else {
		buildTask.ScheduleID = ""
	}
	if req.ExecuteType == interfaces.BuildTaskExecuteTypeIncremental {
		buildTask.IndexName = resource.LocalIndexName
	} else if req.ExecuteType != interfaces.BuildTaskExecuteTypeKeys {
		buildTask.IndexName = fmt.Sprintf("%s-%s", interfaces.BuildIndexPrefix, uuid.NewV7())
	}
	if buildTask.IndexName == "" && req.ExecuteType != interfaces.BuildTaskExecuteTypeKeys {
		return nil, httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InternalError_CreateFailed).
			WithErrorDetails("build task target index is unavailable")
	}

	if err := bts.fillBuildTaskIndexSnapshot(ctx, resource, buildTask); err != nil {
		return nil, err
	}

	return buildTask, nil
}

func (bts *buildTaskService) fillBuildTaskIndexSnapshot(ctx context.Context, resource *interfaces.Resource, buildTask *interfaces.BuildTask) error {
	contract, err := resourcelogic.SnapshotBuildTaskIndexConfig(resource)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(fmt.Sprintf("invalid resource index configuration: %v", err))
	}
	defaultEmbeddingModel := ""
	defaultFulltextAnalyzer := ""
	buildTask.IndexConfig = &interfaces.BuildTaskIndexConfig{
		IndexConfigContract: contract,
		Features:            map[string]interfaces.BuildTaskFieldIndexFeature{},
	}
	if resource.IndexConfig != nil {
		defaultEmbeddingModel = resource.IndexConfig.DefaultEmbeddingModel
		defaultFulltextAnalyzer = resource.IndexConfig.DefaultFulltextAnalyzer
	}

	embeddingModelCache := map[string]*interfaces.SmallModel{}

	for _, prop := range resource.SchemaDefinition {
		if prop == nil {
			continue
		}
		for _, feature := range prop.Features {
			fieldName := prop.Name
			if feature.RefProperty != "" {
				fieldName = feature.RefProperty
			}
			switch feature.FeatureType {
			case interfaces.PropertyFeatureType_Vector:
				if feature.RefProperty != "" && feature.RefProperty != prop.Name {
					continue
				}
				modelID := stringConfigValue(feature.Config, "embedding_model")
				if modelID == "" {
					modelID = defaultEmbeddingModel
				}
				if modelID == "" {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_EmbeddingModel).
						WithErrorDetails(fmt.Sprintf("embedding model is required for vector field %q; set config.embedding_model or index_config.default_embedding_model", fieldName))
				}
				model, ok := embeddingModelCache[modelID]
				if !ok {
					var err error
					model, err = bts.mfs.GetModelByID(ctx, modelID)
					if err != nil {
						if errors.Is(err, interfaces.ErrModelNotFound) {
							return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_EmbeddingModel).
								WithErrorDetails(fmt.Sprintf("embedding model ID %q for vector field %q not found", modelID, fieldName))
						}
						return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_CreateFailed).
							WithErrorDetails(err.Error())
					}
					if model == nil || model.ModelID == "" {
						return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_CreateFailed).
							WithErrorDetails(fmt.Sprintf("model %q is unavailable", modelID))
					}
					embeddingModelCache[modelID] = model
				}
				embeddingModel := *model
				fieldConfig := buildTask.IndexConfig.Features[fieldName]
				fieldConfig.Vector = &embeddingModel
				buildTask.IndexConfig.Features[fieldName] = fieldConfig
			case interfaces.PropertyFeatureType_Fulltext:
				analyzer := stringConfigValue(feature.Config, "analyzer")
				if analyzer == "" {
					analyzer = defaultFulltextAnalyzer
				}
				fulltextConfig := interfaces.BuildTaskFulltextConfig{
					Analyzer: analyzer,
				}
				fieldConfig := buildTask.IndexConfig.Features[fieldName]
				fieldConfig.Fulltext = &fulltextConfig
				buildTask.IndexConfig.Features[fieldName] = fieldConfig
			}
		}
	}

	return nil
}

func validateIncrementalAdmission(ctx context.Context, resource *interfaces.Resource) error {
	if resource != nil && resource.LocalIndexStatus == interfaces.ResourceLocalIndexStatusReadOnly {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalBaselineUnavailable).
			WithErrorDetails("published local index is read-only; run a full build before starting incremental builds")
	}
	if !resourcelogic.HasWritableLocalIndex(resource) {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalBaselineUnavailable).
			WithErrorDetails("incremental build requires an available published local index")
	}
	if resource.SyncMark == "" {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalBaselineUnavailable).
			WithErrorDetails("incremental baseline is missing; run a full build with the current incremental_fields")
	}
	checkpoint, err := sync_checkpoint.DecodeBatch(resource.SyncMark)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalBaselineUnavailable).
			WithErrorDetails(fmt.Sprintf("invalid incremental checkpoint: %v", err))
	}
	effectiveCursorFields := sync_checkpoint.EffectiveCursorFields(resource.IndexConfig.IncrementalFields, resource.IndexConfig.PrimaryKeyFields)
	if err := sync_checkpoint.ValidateCursor(checkpoint, effectiveCursorFields, resource.SchemaDefinition); err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalBaselineUnavailable).
			WithErrorDetails(fmt.Sprintf("invalid incremental checkpoint: %v", err))
	}
	return nil
}

func stringConfigValue(config map[string]any, key string) string {
	if config == nil {
		return ""
	}
	value, ok := config[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

// GetByID retrieves a build task by ID.
func (bts *buildTaskService) GetByID(ctx context.Context, id string) (*interfaces.BuildTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Get build task")
	defer span.End()

	buildTask, err := bts.bta.GetByID(ctx, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get build task failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if buildTask == nil {
		span.SetStatus(codes.Error, "Build task not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_BuildTask_NotFound)
	}

	// A task is read through the table it builds (#472).
	allowed, _, permissionErr := bts.cs.CheckCatalogPermission(ctx, buildTask.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if permissionErr != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, permissionErr
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if err := bts.populateBuildTaskReferences(ctx, []*interfaces.BuildTask{buildTask}); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate build task references: %v", err)
	}

	accountInfos := []*interfaces.AccountInfo{&buildTask.Creator}
	if err := bts.ums.GetAccountNames(ctx, accountInfos); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate build task account names: %v", err)
	}

	span.SetStatus(codes.Ok, "")
	return buildTask, nil
}

func (bts *buildTaskService) InternalGetByID(ctx context.Context, id string) (*interfaces.BuildTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalGetByID")
	defer span.End()

	return bts.bta.GetByID(ctx, id)
}

func (bts *buildTaskService) InternalGetByCatalogID(ctx context.Context, catalogID string) ([]*interfaces.BuildTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalGetByCatalogID")
	defer span.End()

	return bts.bta.GetByCatalogID(ctx, catalogID)
}

func (bts *buildTaskService) InternalList(ctx context.Context,
	params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalList")
	defer span.End()

	return bts.bta.InternalList(ctx, params)
}

func (bts *buildTaskService) InternalSetProgress(ctx context.Context,
	tx *sql.Tx, id string, progress interfaces.BuildTaskProgress, allowedStatuses []string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalSetProgress")
	defer span.End()

	return bts.bta.SetProgress(ctx, tx, id, progress, allowedStatuses, time.Now().UnixMilli())
}

func (bts *buildTaskService) InternalMarkRunning(ctx context.Context, tx *sql.Tx, id string, indexName *string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalMarkRunning")
	defer span.End()

	return bts.bta.MarkRunning(ctx, tx, id, indexName, time.Now().UnixMilli())
}

func (bts *buildTaskService) InternalMarkFailed(ctx context.Context, tx *sql.Tx, id, detail string, allowedStatuses []string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalMarkFailed")
	defer span.End()

	if len(allowedStatuses) == 0 {
		allowedStatuses = activeBuildTaskStatuses
	}
	changed, err := bts.bta.MarkFailed(ctx, tx, id, detail, allowedStatuses, time.Now().UnixMilli())
	if err == nil && changed && tx == nil {
		bts.InternalNotifyFinished(ctx, id)
	}
	return changed, err
}

func (bts *buildTaskService) InternalMarkCancelled(ctx context.Context, tx *sql.Tx, id, detail string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalMarkCancelled")
	defer span.End()

	return bts.bta.MarkCancelled(ctx, tx, id, detail, time.Now().UnixMilli())
}

func (bts *buildTaskService) InternalMarkStopped(ctx context.Context, tx *sql.Tx, id string, allowedStatuses []string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalMarkStopped")
	defer span.End()

	if len(allowedStatuses) == 0 {
		allowedStatuses = []string{interfaces.BuildTaskStatusStopping}
	}
	return bts.bta.MarkStopped(ctx, tx, id, allowedStatuses, time.Now().UnixMilli())
}

func (bts *buildTaskService) InternalMarkCompleted(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalMarkCompleted")
	defer span.End()

	changed, err := bts.bta.MarkCompleted(ctx, tx, id, time.Now().UnixMilli())
	if err == nil && changed && tx == nil {
		bts.InternalNotifyFinished(ctx, id)
	}
	return changed, err
}

// InternalNotifyFinished tells the task's creator that it completed or
// failed, as tasknotify's rules say. The mark functions call it themselves
// when they run without a transaction; a caller that passes one calls it
// after the commit. It does nothing while notifications are off.
func (bts *buildTaskService) InternalNotifyFinished(ctx context.Context, id string) {
	if bts.np == nil {
		return
	}
	task, err := bts.bta.GetByID(ctx, id)
	if err != nil || task == nil {
		logger.Warnf("skip notification for build task %s: %v", id, err)
		return
	}
	// A keys build follows writes to the data, such as an action's: it is
	// the system keeping the index in step, retried by its caller, and
	// nobody started it in the task management page.
	if task.ExecuteType == interfaces.BuildTaskExecuteTypeKeys {
		return
	}
	notice := tasknotify.Task{ID: task.ID, Status: task.Status, TriggerType: task.TriggerType,
		FinishTime: task.FinishTime, Creator: task.Creator}
	if _, ok := tasknotify.Notification(tasknotify.BuildTask, notice); !ok {
		return
	}
	if resources, err := bts.rs.InternalGetByIDs(ctx, []string{task.ResourceID}); err == nil {
		if resource := resources[task.ResourceID]; resource != nil {
			notice.ResourceName = resource.Name
		}
	}
	if catalogs, err := bts.cs.InternalGetByIDs(ctx, []string{task.CatalogID}); err == nil {
		if catalog := catalogs[task.CatalogID]; catalog != nil {
			notice.CatalogName = catalog.Name
		}
	}
	tasknotify.Publish(ctx, bts.np, tasknotify.BuildTask, notice)
}

// populateBuildTaskReferences 补齐任务当前关联的资源、目录和计划名称。
// 补全错误统一返回，由详情调用方记录；不影响其他关联名称的补全。
func (bts *buildTaskService) populateBuildTaskReferences(ctx context.Context, buildTasks []*interfaces.BuildTask) error {
	if len(buildTasks) == 0 {
		return nil
	}

	catalogIDs := make([]string, 0, len(buildTasks))
	catalogIDSet := make(map[string]struct{}, len(buildTasks))
	resourceIDs := make([]string, 0, len(buildTasks))
	resourceIDSet := make(map[string]struct{}, len(buildTasks))
	scheduleIDs := make([]string, 0, len(buildTasks))
	scheduleIDSet := make(map[string]struct{}, len(buildTasks))
	for _, buildTask := range buildTasks {
		if buildTask.CatalogID != "" {
			if _, exists := catalogIDSet[buildTask.CatalogID]; !exists {
				catalogIDSet[buildTask.CatalogID] = struct{}{}
				catalogIDs = append(catalogIDs, buildTask.CatalogID)
			}
		}
		if buildTask.ResourceID != "" {
			if _, exists := resourceIDSet[buildTask.ResourceID]; !exists {
				resourceIDSet[buildTask.ResourceID] = struct{}{}
				resourceIDs = append(resourceIDs, buildTask.ResourceID)
			}
		}
		if buildTask.TriggerType == interfaces.BuildTaskTriggerScheduled && buildTask.ScheduleID != "" {
			if _, exists := scheduleIDSet[buildTask.ScheduleID]; !exists {
				scheduleIDSet[buildTask.ScheduleID] = struct{}{}
				scheduleIDs = append(scheduleIDs, buildTask.ScheduleID)
			}
		}
	}

	var referenceErrors []error
	catalogsByID, err := bts.cs.InternalGetByIDs(ctx, catalogIDs)
	if err != nil {
		referenceErrors = append(referenceErrors, err)
	}
	resourcesByID, err := bts.rs.InternalGetByIDs(ctx, resourceIDs)
	if err != nil {
		referenceErrors = append(referenceErrors, err)
	}
	schedulesByID, err := bts.bss.InternalGetByIDs(ctx, scheduleIDs)
	if err != nil {
		referenceErrors = append(referenceErrors, err)
	}

	for _, buildTask := range buildTasks {
		if catalog := catalogsByID[buildTask.CatalogID]; catalog != nil {
			buildTask.CatalogName = catalog.Name
		}
		if resource := resourcesByID[buildTask.ResourceID]; resource != nil {
			buildTask.ResourceName = resource.Name
		}
		if buildTask.TriggerType == interfaces.BuildTaskTriggerScheduled && buildTask.ScheduleID != "" {
			if schedule := schedulesByID[buildTask.ScheduleID]; schedule != nil {
				buildTask.ScheduleName = schedule.Name
			}
		}
	}
	return errors.Join(referenceErrors...)
}

func (bts *buildTaskService) populateBuildTaskSummaryReferences(ctx context.Context, tasks []*interfaces.BuildTaskSummary) error {
	if len(tasks) == 0 {
		return nil
	}
	resourceIDs := make([]string, 0, len(tasks))
	resourceIDSet := make(map[string]struct{}, len(tasks))
	catalogIDs := make([]string, 0, len(tasks))
	catalogIDSet := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		if _, ok := resourceIDSet[task.ResourceID]; !ok && task.ResourceID != "" {
			resourceIDSet[task.ResourceID] = struct{}{}
			resourceIDs = append(resourceIDs, task.ResourceID)
		}
		if _, ok := catalogIDSet[task.CatalogID]; !ok && task.CatalogID != "" {
			catalogIDSet[task.CatalogID] = struct{}{}
			catalogIDs = append(catalogIDs, task.CatalogID)
		}
	}
	var referenceErrors []error
	resourceByID, err := bts.rs.InternalGetByIDs(ctx, resourceIDs)
	if err != nil {
		referenceErrors = append(referenceErrors, err)
	}
	catalogByID, err := bts.cs.InternalGetByIDs(ctx, catalogIDs)
	if err != nil {
		referenceErrors = append(referenceErrors, err)
	}
	for _, task := range tasks {
		if resource := resourceByID[task.ResourceID]; resource != nil {
			task.ResourceName = resource.Name
		}
		if catalog := catalogByID[task.CatalogID]; catalog != nil {
			task.CatalogName = catalog.Name
		}
	}
	return errors.Join(referenceErrors...)
}

func (bts *buildTaskService) InternalGetStatusByID(ctx context.Context, id string) (string, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.InternalGetStatusByID")
	defer span.End()

	return bts.bta.GetStatusByID(ctx, id)
}

// List retrieves build tasks with filters and pagination.
func (bts *buildTaskService) List(ctx context.Context,
	params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List build tasks")
	defer span.End()

	// A task is judged on the catalog it belongs to, with task_manage (#472) —
	// reading a task is reading the catalog's management surface, so the same
	// verb decides the listing and every single-task endpoint.
	//
	// The visible set goes into the query, not over the fetched page. Filtering
	// after LIMIT would leave total counting rows the caller may not see and let
	// a page come back empty while later ones still hold visible rows — a caller
	// stopping on the empty page loses data, one paging to total asks for pages
	// that are entirely filtered. It is affordable because the set is catalogs:
	// tens per deployment, against hundreds of tables.
	if params.CatalogID != "" {
		allowed, _, err := bts.cs.CheckCatalogPermission(ctx, params.CatalogID,
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
		if err != nil {
			span.SetStatus(codes.Error, "Check catalog permission failed")
			return nil, 0, err
		}
		if !allowed {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.BuildTaskSummary{}, 0, nil
		}
	} else {
		visible, err := bts.cs.ListPermittedCatalogIDs(ctx, []string{interfaces.OPERATION_TYPE_TASK_MANAGE},
			interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{})
		if err != nil {
			span.SetStatus(codes.Error, "Resolve authorized catalogs failed")
			return nil, 0, err
		}
		if len(visible) == 0 {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.BuildTaskSummary{}, 0, nil
		}
		params.CatalogIDs = visible
	}

	buildTasks, total, err := bts.bta.List(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List build tasks failed")
		return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	if err := bts.populateBuildTaskSummaryReferences(ctx, buildTasks); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate build task references: %v", err)
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(buildTasks))
	for _, bt := range buildTasks {
		accountInfos = append(accountInfos, &bt.Creator)
	}
	if err := bts.ums.GetAccountNames(ctx, accountInfos); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate build task account names: %v", err)
	}

	span.SetStatus(codes.Ok, "")
	return buildTasks, total, nil
}

// Start transitions a stopped or failed task to pending before signaling the local worker.
// The worker persists running only after it claims the queued task.
func (bts *buildTaskService) Start(ctx context.Context, taskID string, reset bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Start build task")
	defer span.End()

	buildTask, err := bts.bta.GetByID(ctx, taskID)
	if err != nil {
		span.SetStatus(codes.Error, "Get build task failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if buildTask == nil {
		span.SetStatus(codes.Error, "Build task not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_BuildTask_NotFound)
	}

	allowed, cat, err := bts.cs.CheckCatalogPermission(ctx, buildTask.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	// Failed tasks may also be restarted; otherwise they become dead ends that must be deleted and rebuilt.
	if buildTask.Status != interfaces.BuildTaskStatusStopped &&
		buildTask.Status != interfaces.BuildTaskStatusFailed {
		span.SetStatus(codes.Error, "Invalid state transition for start")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InvalidStateTransition).
			WithErrorDetails(fmt.Sprintf("cannot start task in status: %s", buildTask.Status))
	}
	if buildTask.ExecuteType != interfaces.BuildTaskExecuteTypeKeys && strings.TrimSpace(buildTask.IndexName) == "" {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
			WithErrorDetails("build task has no target index after upgrade; create a new build task instead")
	}
	if reset && buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeIncremental {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IncrementalResetUnsupported).
			WithErrorDetails("incremental build tasks cannot be reset")
	}

	if reset && buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeKeys {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InvalidExecuteType).
			WithErrorDetails("keys tasks always retry the complete key set")
	}
	if !cat.Enabled {
		span.SetStatus(codes.Error, "Catalog is disabled")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled).
			WithErrorDetails("catalog is disabled")
	}

	if buildTask.ExecuteType != interfaces.BuildTaskExecuteTypeKeys {
		if err := bts.rejectIfResourceHasActiveTask(ctx, buildTask.ResourceID, buildTask.ID, false); err != nil {
			span.SetStatus(codes.Error, "Resource already has active build task")
			return err
		}
	}
	if err := bts.validateStartBuildTaskStillCurrent(ctx, buildTask); err != nil {
		span.SetStatus(codes.Error, "Build task is no longer current")
		return err
	}
	if err := validateBuildTaskAnalyzers(ctx, bts.lim, buildTask); err != nil {
		span.SetStatus(codes.Error, "Invalid fulltext analyzer")
		return err
	}

	// Persist pending before signaling the worker. This prevents a stopped task
	// from being skipped and keeps the running transition owned by execution.
	resetProgress := reset && buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeFull
	updated, err := bts.bta.MarkPending(ctx, nil, taskID, resetProgress)
	if err != nil {
		otellog.LogError(ctx, "Update build task status failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_UpdateFailed).
			WithErrorDetails(err.Error())
	}
	if !updated {
		span.SetStatus(codes.Error, "Build task status changed while starting")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InvalidStateTransition).
			WithErrorDetails("build task status changed while starting; retry with the latest task state")
	}

	bts.RequestDispatch()

	span.SetStatus(codes.Ok, "")
	return nil
}

func (bts *buildTaskService) validateStartBuildTaskStillCurrent(ctx context.Context, buildTask *interfaces.BuildTask) error {
	if buildTask.Mode == interfaces.BuildTaskModeStreaming {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_StreamingUnsupported).
			WithErrorDetails("streaming build tasks are temporarily unsupported")
	}
	resource, err := bts.rs.GetByID(ctx, buildTask.ResourceID)
	if err != nil {
		otellog.LogError(ctx, "Get resource failed", err)
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) {
			return httpErr
		}
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if resource == nil {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}
	if err := validateBuildTaskTarget(ctx, resource, buildTask.ExecuteType); err != nil {
		return err
	}
	if resourcelogic.UsesResourceDataForIndexBuild(resource) {
		resource, err = bts.fullBuildSource(ctx, resource)
		if err != nil {
			return err
		}
	}
	if buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeKeys && !resourcelogic.HasWritableLocalIndex(resource) {
		return keysIndexUnavailable(ctx)
	}
	if buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeIncremental && resource.LocalIndexStatus == interfaces.ResourceLocalIndexStatusReadOnly {
		return validateIncrementalAdmission(ctx, resource)
	}
	if err := validateBuildTaskKeyRequirements(ctx, resource, buildTask.ExecuteType); err != nil {
		return err
	}
	if err := validateBuildTaskDefaultFeatures(ctx, resource); err != nil {
		return err
	}

	if buildTask.IndexConfig == nil {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
			WithErrorDetails("build task has no index config snapshot; create a new build task instead")
	}
	// 创建时已通过 connector 校验；指纹覆盖字段原始类型、统一类型和构建配置，
	// 启动时确认快照一致即可，无需重复调用 connector。
	taskFingerprint, err := resourcelogic.BuildTaskIndexConfigFingerprint(buildTask.IndexConfig)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
			WithErrorDetails(fmt.Sprintf("invalid build task index config snapshot: %v", err))
	}
	currentFingerprint, err := resourcelogic.ResourceIndexConfigFingerprint(resource)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
			WithErrorDetails(fmt.Sprintf("invalid current resource index configuration: %v", err))
	}
	if taskFingerprint != currentFingerprint {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
			WithErrorDetails("resource index config has changed; create a new build task instead")
	}
	if buildTask.ExecuteType == interfaces.BuildTaskExecuteTypeIncremental {
		if err := validateIncrementalAdmission(ctx, resource); err != nil {
			return err
		}
		if buildTask.IndexName != resource.LocalIndexName {
			return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_IndexConfigChanged).
				WithErrorDetails("resource published index has changed; create a new build task instead")
		}
	}
	return nil
}

// Stop transitions a queued task directly to stopped, or a running task to stopping.
func (bts *buildTaskService) Stop(ctx context.Context, taskID string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Stop build task")
	defer span.End()

	buildTask, err := bts.bta.GetByID(ctx, taskID)
	if err != nil {
		span.SetStatus(codes.Error, "Get build task failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if buildTask == nil {
		span.SetStatus(codes.Error, "Build task not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_BuildTask_NotFound)
	}
	allowed, _, err := bts.cs.CheckCatalogPermission(ctx, buildTask.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}
	if buildTask.Status != interfaces.BuildTaskStatusRunning &&
		buildTask.Status != interfaces.BuildTaskStatusPending {
		span.SetStatus(codes.Error, "Invalid state transition for stop")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InvalidStateTransition).
			WithErrorDetails(fmt.Sprintf("cannot stop task in status: %s", buildTask.Status))
	}

	// running → stopping: Notifies the worker to exit at the inter-batch checkpoint.
	// pending → stopped: If there are no workers in the queue to observe stopping, stop directly.
	// When dequeuing, if the worker detects "stopped", it will skip and will not be revived for execution.
	var updated bool
	if buildTask.Status == interfaces.BuildTaskStatusPending {
		updated, err = bts.bta.MarkStopped(ctx, nil, taskID, []string{interfaces.BuildTaskStatusPending}, time.Now().UnixMilli())
	} else {
		updated, err = bts.bta.MarkStopping(ctx, nil, taskID)
	}
	if err != nil {
		otellog.LogError(ctx, "Update build task status failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_UpdateFailed).
			WithErrorDetails(err.Error())
	}
	if !updated {
		span.SetStatus(codes.Error, "Build task status changed while stopping")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_InvalidStateTransition).
			WithErrorDetails("build task status changed while stopping; retry with the latest task state")
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// DeleteByIDs atomically deletes build tasks by IDs after pre-validating existence and status.
//
// Behavior:
//   - Loads each id; if any missing, returns 404 BuildTask.NotFound with {missing_ids: [...]}
//     unless ignoreMissing=true (then missing ids are dropped from the delete set).
//   - If any task is pending/running/stopping, returns 409 HasRunningExecution with {active_ids: [...]}.
//     Pending tasks must be stopped before deletion; this check cannot be bypassed.
//   - Deletes all validated terminal task rows in one database statement without changing Resource state
//     or deleting OpenSearch indexes.
func (bts *buildTaskService) DeleteByIDs(ctx context.Context, ids []string, ignoreMissing bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "BuildTaskService.DeleteByIDs")
	defer span.End()

	buildTasks, err := bts.bta.GetByIDs(ctx, ids)
	if err != nil {
		span.SetStatus(codes.Error, "Get build tasks failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	deleteIDs := make([]string, 0, len(ids))
	missingIDs := make([]string, 0)
	activeIDs := make([]string, 0)
	checkedCatalogIDs := make(map[string]struct{})

	for _, id := range ids {
		buildTask := buildTasks[id]
		if buildTask == nil {
			missingIDs = append(missingIDs, id)
			continue
		}

		// Check each catalog once before anything is deleted and before status
		// verdicts are reported. A batch is one transaction, so one unauthorized
		// catalog stops the whole request; and answering "this one is running" to
		// a caller with no grant would leak task ids and their state (#472).
		if _, checked := checkedCatalogIDs[buildTask.CatalogID]; !checked {
			allowed, _, permissionErr := bts.cs.CheckCatalogPermission(ctx, buildTask.CatalogID,
				[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
			if permissionErr != nil {
				span.SetStatus(codes.Error, "Permission denied")
				return permissionErr
			}
			if !allowed {
				span.SetStatus(codes.Error, "Permission denied")
				return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
			}
			checkedCatalogIDs[buildTask.CatalogID] = struct{}{}
		}

		switch buildTask.Status {
		case interfaces.BuildTaskStatusCompleted,
			interfaces.BuildTaskStatusFailed,
			interfaces.BuildTaskStatusStopped,
			interfaces.BuildTaskStatusCancelled:
			deleteIDs = append(deleteIDs, id)
		default:
			activeIDs = append(activeIDs, id)
			continue
		}
	}

	if len(activeIDs) > 0 {
		span.SetStatus(codes.Error, "Some tasks are active")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_BuildTask_HasRunningExecution).
			WithErrorDetails(map[string]any{"active_ids": activeIDs})
	}
	if len(missingIDs) > 0 && !ignoreMissing {
		span.SetStatus(codes.Error, "Some build tasks not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_BuildTask_NotFound).
			WithErrorDetails(map[string]any{"missing_ids": missingIDs})
	}
	if len(deleteIDs) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}
	deleted, err := bts.bta.DeleteByIDs(ctx, deleteIDs)
	if err != nil {
		otellog.LogError(ctx, "Delete build tasks failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_DeleteFailed).
			WithErrorDetails(err.Error())
	}
	if deleted != int64(len(deleteIDs)) {
		err = fmt.Errorf("expected to delete %d build tasks, deleted %d", len(deleteIDs), deleted)
		otellog.LogError(ctx, "Delete build tasks affected unexpected rows", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_BuildTask_InternalError_DeleteFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}
