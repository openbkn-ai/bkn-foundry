// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package semantic_understanding_task provides semantic-understanding task management.
package semantic_understanding_task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource_data"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/tasknotify"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/user_mgmt"
)

var (
	sutServiceOnce sync.Once
	sutService     interfaces.SemanticUnderstandingTaskService
)

const semanticTaskWakeupBuffer = 1

type semanticUnderstandingTaskService struct {
	db         *sql.DB
	appSetting *common.AppSetting
	cs         interfaces.CatalogService
	rs         interfaces.ResourceService
	rds        interfaces.ResourceDataService
	suta       interfaces.SemanticUnderstandingTaskAccess
	ums        interfaces.UserMgmtService
	np         notify.Publisher

	wakeCh chan struct{}
}

func NewSemanticUnderstandingTaskService(appSetting *common.AppSetting) interfaces.SemanticUnderstandingTaskService {
	sutServiceOnce.Do(func() {
		sutService = &semanticUnderstandingTaskService{
			appSetting: appSetting,
			db:         logics.DB,
			cs:         catalog.NewCatalogService(appSetting),
			rs:         resourcelogic.NewResourceService(appSetting, dataset.NewDatasetService(appSetting)),
			rds:        resource_data.NewResourceDataService(appSetting),
			suta:       logics.SUTA,
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			np:         logics.NP,

			wakeCh: make(chan struct{}, semanticTaskWakeupBuffer),
		}
	})
	return sutService
}

func (suts *semanticUnderstandingTaskService) DispatchSignal() <-chan struct{} {
	return suts.wakeCh
}

func (suts *semanticUnderstandingTaskService) RequestDispatch() {
	select {
	case suts.wakeCh <- struct{}{}:
	default:
	}
}

func (suts *semanticUnderstandingTaskService) CreateResourceTask(ctx context.Context, resourceID string, req *interfaces.CreateSemanticUnderstandingTaskRequest) (*interfaces.SemanticUnderstandingTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.CreateResourceTask")
	defer span.End()

	if resourceID == "" {
		span.SetStatus(codes.Error, "Resource id is required")
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("resource_id is required")
	}

	resource, err := suts.rs.InternalGetByID(ctx, nil, resourceID)
	if err != nil {
		span.SetStatus(codes.Error, "Get resource failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}
	if resource == nil {
		span.SetStatus(codes.Error, "Resource not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
	}

	// InternalGetByID above deliberately skips authorization, so this is the only
	// thing standing between an unauthorized caller and a task that reads the
	// table's unmasked sample rows (bkn-studio#342).
	allowed, _, err := suts.cs.CheckCatalogPermission(ctx, resource.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if resource.Category == interfaces.ResourceCategoryAPI {
		span.SetStatus(codes.Error, "Resource does not support semantic understanding")
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails("API resources do not support semantic understanding")
	}

	task, err := normalizeResourceSemanticUnderstandingRequest(ctx, resource, req)
	if err != nil {
		span.SetStatus(codes.Error, "Invalid semantic understanding task request")
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails(err.Error())
	}
	if req != nil && req.IncludeSampleRows {
		// Sample rows are the table's actual contents, sent unmasked to the
		// semantic service and then kept in the task's input snapshot. Asking for
		// them is a data read, so it needs query_data on top of task_manage —
		// otherwise task_manage alone would be a way around the read permission
		// (#571).
		if err := suts.rs.CheckResourcePermission(ctx, resourceID,
			interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
			span.SetStatus(codes.Error, "Permission denied")
			return nil, err
		}
		if _, err := resourcelogic.EnsureResourceQueryable(ctx, resource); err != nil {
			logger.Warnf("Skipping semantic sample rows because resource is not queryable: resource_id=%s, category=%s, error=%v", resource.ID, resource.Category, err)
		} else if err := suts.attachUnmaskedSampleRows(ctx, resource, task); err != nil {
			logger.Warnf("Failed to attach semantic sample rows; continuing without samples: resource_id=%s, category=%s, error=%v", resource.ID, resource.Category, err)
		}
	}
	return suts.createTask(ctx, task)
}

func (suts *semanticUnderstandingTaskService) CreateCatalogTask(ctx context.Context, catalogID string, req *interfaces.CreateSemanticUnderstandingTaskRequest) (*interfaces.SemanticUnderstandingTask, error) {
	// Catalog 任务生成的 Logic View 尚未适配 derived 契约，暂时拒绝创建。
	return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
		WithErrorDetails("catalog semantic understanding tasks are temporarily unavailable")
}

/* Catalog 任务暂不支持；保留旧创建实现供后续适配。
//nolint:unused // Catalog task creation is paused until the catalog-level contract is restored.
func (suts *semanticUnderstandingTaskService) createCatalogTask(ctx context.Context, catalogID string, req *interfaces.CreateSemanticUnderstandingTaskRequest) (*interfaces.SemanticUnderstandingTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.CreateCatalogTask")
	defer span.End()

	if catalogID == "" {
		span.SetStatus(codes.Error, "Catalog id is required")
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("catalog_id is required")
	}

	allowed, catalog, err := suts.cs.CheckCatalogPermission(ctx, catalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Check catalog permission failed")
		return nil, err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails(fmt.Sprintf("Access denied: insufficient permissions for[%v]",
				interfaces.OPERATION_TYPE_TASK_MANAGE))
	}

	resources, err := suts.rs.InternalGetByCatalogID(ctx, catalogID)
	if err != nil {
		span.SetStatus(codes.Error, "Get catalog resources failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}

	task, err := normalizeCatalogSemanticUnderstandingRequest(catalog, resources, req)
	if err != nil {
		span.SetStatus(codes.Error, "Invalid semantic understanding task request")
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails(err.Error())
	}
	return suts.createTask(ctx, task)
}
*/

func (suts *semanticUnderstandingTaskService) createTask(ctx context.Context, task *interfaces.SemanticUnderstandingTask) (*interfaces.SemanticUnderstandingTask, error) {
	activeTask, err := suts.suta.FindActiveByInputHash(ctx, task.Scope, task.InputHash)
	if err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}
	if activeTask != nil {
		return activeTask, nil
	}

	accountInfo := accountInfoFromContext(ctx)

	now := time.Now().UnixMilli()
	task.ID = uuid.NewV7().String()
	task.Status = interfaces.SemanticUnderstandingTaskStatusPending
	task.Creator = accountInfo
	task.CreateTime = now
	if err := suts.suta.Create(ctx, task); err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_CreateResourcesFailed).
			WithErrorDetails(err.Error())
	}
	suts.RequestDispatch()

	return task, nil
}

func (suts *semanticUnderstandingTaskService) GetByID(ctx context.Context, id string) (*interfaces.SemanticUnderstandingTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.GetByID")
	defer span.End()

	task, err := suts.suta.GetByID(ctx, nil, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get semantic understanding task failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}
	if task == nil {
		span.SetStatus(codes.Error, "Semantic understanding task not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_SemanticUnderstandingTask_NotFound)
	}

	allowed, _, err := suts.cs.CheckCatalogPermission(ctx, task.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if task.Input != "" {
		if task.ResourceID == "" {
			task.Input = ""
		} else {
			err := suts.rs.CheckResourcePermission(ctx, task.ResourceID, interfaces.OPERATION_TYPE_QUERY_DATA)
			if err != nil {
				var httpErr *httperrors.HTTPError
				resourceMissing := errors.As(err, &httpErr) && httpErr.ErrorCode == verrors.VegaBackend_Resource_NotFound
				if !interfaces.IsPermissionRefusal(err) && !resourceMissing {
					span.SetStatus(codes.Error, "Check resource permission failed")
					return nil, err
				}
				// Deleted resources cannot authorize stored samples, but their task history remains readable.
				task.Input = ""
			}
		}
	}

	if err := suts.populateSemanticUnderstandingTaskReferences(ctx, []*interfaces.SemanticUnderstandingTask{task}); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate semantic understanding task references: %v", err)
	}
	if err := suts.ums.GetAccountNames(ctx, []*interfaces.AccountInfo{&task.Creator}); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate semantic understanding task account names: %v", err)
	}
	return task, nil
}

func (suts *semanticUnderstandingTaskService) InternalGetByID(ctx context.Context, id string) (*interfaces.SemanticUnderstandingTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalGetByID")
	defer span.End()

	task, err := suts.suta.GetByID(ctx, nil, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get semantic understanding task failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}
	return task, nil
}

func (suts *semanticUnderstandingTaskService) InternalSetApplied(ctx context.Context, tx *sql.Tx, id string, applied bool, applyDetailJSON string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalSetApplied")
	defer span.End()

	return suts.suta.SetApplied(ctx, tx, id, applied, applyDetailJSON)
}

func (suts *semanticUnderstandingTaskService) List(ctx context.Context, params interfaces.SemanticUnderstandingTaskQueryParams) ([]*interfaces.SemanticUnderstandingTaskSummary, int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.List")
	defer span.End()

	// A task is listed through the catalog it belongs to (#269), with the same
	// verb every other task endpoint uses. The visible set goes into the query so
	// that total counts what the caller can see and pages keep their size —
	// filtering after LIMIT breaks both, and the set is small enough to push down
	// because it is catalogs rather than tables.
	visible, err := suts.cs.ListPermittedCatalogIDs(ctx, []string{interfaces.OPERATION_TYPE_TASK_MANAGE},
		interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{})
	if err != nil {
		span.SetStatus(codes.Error, "Resolve authorized catalogs failed")
		return nil, 0, err
	}
	if len(visible) == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.SemanticUnderstandingTaskSummary{}, 0, nil
	}
	params.CatalogIDs = visible

	tasks, total, err := suts.suta.List(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List semantic understanding tasks failed")
		return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_SemanticUnderstandingTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	if err := suts.populateSemanticUnderstandingTaskSummaryReferences(ctx, tasks); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate semantic understanding task references: %v", err)
	}
	return tasks, total, nil
}

func (suts *semanticUnderstandingTaskService) InternalList(ctx context.Context, params interfaces.SemanticUnderstandingTaskQueryParams) ([]*interfaces.SemanticUnderstandingTaskSummary, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalList")
	defer span.End()

	tasks, err := suts.suta.InternalList(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List semantic understanding tasks failed")
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return tasks, nil
}

// PopulateSemanticUnderstandingTaskSummaryReferences batch task completion list associated directory and resources display name.
func (suts *semanticUnderstandingTaskService) populateSemanticUnderstandingTaskSummaryReferences(ctx context.Context, tasks []*interfaces.SemanticUnderstandingTaskSummary) error {
	catalogIDs := make([]string, 0, len(tasks))
	catalogIDSet := make(map[string]struct{}, len(tasks))
	resourceIDs := make([]string, 0, len(tasks))
	resourceIDSet := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		if task.CatalogID != "" {
			if _, exists := catalogIDSet[task.CatalogID]; !exists {
				catalogIDSet[task.CatalogID] = struct{}{}
				catalogIDs = append(catalogIDs, task.CatalogID)
			}
		}
		if task.ResourceID != "" {
			if _, exists := resourceIDSet[task.ResourceID]; !exists {
				resourceIDSet[task.ResourceID] = struct{}{}
				resourceIDs = append(resourceIDs, task.ResourceID)
			}
		}
	}

	var referenceErrors []error
	var resourcesByID map[string]*interfaces.Resource
	var err error
	if len(resourceIDs) > 0 {
		resourcesByID, err = suts.rs.InternalGetByIDs(ctx, resourceIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}
	var catalogsByID map[string]*interfaces.Catalog
	if len(catalogIDs) > 0 {
		catalogsByID, err = suts.cs.InternalGetByIDs(ctx, catalogIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}
	for _, task := range tasks {
		if resource := resourcesByID[task.ResourceID]; resource != nil {
			task.ResourceName = resource.Name
		}
		if catalog := catalogsByID[task.CatalogID]; catalog != nil {
			task.CatalogName = catalog.Name
		}
	}
	return errors.Join(referenceErrors...)
}

// PopulateSemanticUnderstandingTaskReferences batch task associated directory and resource, filling the page display name.
func (suts *semanticUnderstandingTaskService) populateSemanticUnderstandingTaskReferences(ctx context.Context, tasks []*interfaces.SemanticUnderstandingTask) error {
	catalogIDs := make([]string, 0, len(tasks))
	catalogIDSet := make(map[string]struct{}, len(tasks))
	resourceIDs := make([]string, 0, len(tasks))
	resourceIDSet := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		if task.CatalogID != "" {
			if _, exists := catalogIDSet[task.CatalogID]; !exists {
				catalogIDSet[task.CatalogID] = struct{}{}
				catalogIDs = append(catalogIDs, task.CatalogID)
			}
		}
		if task.ResourceID != "" {
			if _, exists := resourceIDSet[task.ResourceID]; !exists {
				resourceIDSet[task.ResourceID] = struct{}{}
				resourceIDs = append(resourceIDs, task.ResourceID)
			}
		}
	}

	var referenceErrors []error
	var resourcesByID map[string]*interfaces.Resource
	var err error
	if len(resourceIDs) > 0 {
		resourcesByID, err = suts.rs.InternalGetByIDs(ctx, resourceIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}
	var catalogsByID map[string]*interfaces.Catalog
	if len(catalogIDs) > 0 {
		catalogsByID, err = suts.cs.InternalGetByIDs(ctx, catalogIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}
	for _, task := range tasks {
		if resource := resourcesByID[task.ResourceID]; resource != nil {
			task.ResourceName = resource.Name
		}
		if catalog := catalogsByID[task.CatalogID]; catalog != nil {
			task.CatalogName = catalog.Name
		}
	}
	return errors.Join(referenceErrors...)
}

func (suts *semanticUnderstandingTaskService) DeleteByIDs(ctx context.Context, ids []string, ignoreMissing bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.DeleteByIDs")
	defer span.End()

	tasksByID, err := suts.suta.GetByIDs(ctx, ids)
	if err != nil {
		span.SetStatus(codes.Error, "Get semantic understanding tasks failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed).
			WithErrorDetails(err.Error())
	}

	// Checked before anything is deleted: a batch is one transaction, so one
	// unauthorized catalog stops the whole request rather than deleting the rest.
	checkedCatalogIDs := make(map[string]struct{})
	for _, id := range ids {
		task := tasksByID[id]
		if task == nil {
			continue
		}
		if _, checked := checkedCatalogIDs[task.CatalogID]; checked {
			continue
		}
		allowed, _, permissionErr := suts.cs.CheckCatalogPermission(ctx, task.CatalogID,
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
		if permissionErr != nil {
			span.SetStatus(codes.Error, "Permission denied")
			return permissionErr
		}
		if !allowed {
			span.SetStatus(codes.Error, "Permission denied")
			return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		}
		checkedCatalogIDs[task.CatalogID] = struct{}{}
	}

	toDelete := make([]string, 0, len(tasksByID))
	runningIDs := make([]string, 0)
	for _, id := range ids {
		task := tasksByID[id]
		if task == nil {
			continue
		}
		if task.Status == interfaces.SemanticUnderstandingTaskStatusPending || task.Status == interfaces.SemanticUnderstandingTaskStatusRunning {
			runningIDs = append(runningIDs, task.ID)
			continue
		}
		toDelete = append(toDelete, task.ID)
	}

	if len(runningIDs) > 0 {
		span.SetStatus(codes.Error, "Some semantic understanding tasks are pending or running")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_SemanticUnderstandingTask_HasRunningExecution).
			WithErrorDetails(map[string]any{"running_ids": runningIDs})
	}
	if !ignoreMissing && len(tasksByID) != len(ids) {
		missingIDs := make([]string, 0, len(ids))
		for _, id := range ids {
			if tasksByID[id] == nil {
				missingIDs = append(missingIDs, id)
			}
		}
		if len(missingIDs) > 0 {
			span.SetStatus(codes.Error, "Some semantic understanding tasks not found")
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_SemanticUnderstandingTask_NotFound).
				WithErrorDetails(map[string]any{"missing_ids": missingIDs})
		}
	}

	if _, err := suts.suta.DeleteByIDs(ctx, toDelete); err != nil {
		span.SetStatus(codes.Error, "Delete semantic understanding tasks failed")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_SemanticUnderstandingTask_InternalError_DeleteFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (suts *semanticUnderstandingTaskService) InternalMarkRunning(ctx context.Context, id string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalMarkRunning")
	defer span.End()

	return suts.suta.MarkRunning(ctx, id, time.Now().UnixMilli())
}

func (suts *semanticUnderstandingTaskService) InternalSetAgentTaskID(ctx context.Context, id string, agentTaskID string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalSetAgentTaskID")
	defer span.End()

	if agentTaskID == "" {
		return false, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails("agent_task_id is required")
	}
	return suts.suta.SetAgentTaskID(ctx, id, agentTaskID)
}

func (suts *semanticUnderstandingTaskService) InternalMarkCompleted(ctx context.Context, tx *sql.Tx, id string, resultJSON string, confidence float64, confidenceDetailJSON string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalMarkCompleted")
	defer span.End()

	if confidence < 0 || confidence > 1 {
		return false, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails("confidence must be between 0 and 1")
	}
	return suts.suta.MarkCompleted(ctx, tx, id, resultJSON, confidence, confidenceDetailJSON, time.Now().UnixMilli())
}

func (suts *semanticUnderstandingTaskService) InternalMarkFailed(ctx context.Context, id string, failureDetail string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalMarkFailed")
	defer span.End()

	changed, err := suts.suta.MarkFailed(ctx, id, failureDetail, time.Now().UnixMilli())
	if err == nil && changed {
		suts.notifyFailed(ctx, id)
	}
	return changed, err
}

// notifyFailed tells the task's creator that it failed. A completed task does
// not notify: a project may create one for each of many tables.
func (suts *semanticUnderstandingTaskService) notifyFailed(ctx context.Context, id string) {
	if suts.np == nil {
		return
	}
	task, err := suts.suta.GetByID(ctx, nil, id)
	if err != nil || task == nil {
		logger.Warnf("skip notification for semantic understanding task %s: %v", id, err)
		return
	}
	notice := tasknotify.Task{ID: task.ID, Status: task.Status, FinishTime: task.FinishTime, Creator: task.Creator}
	if _, ok := tasknotify.Notification(tasknotify.SemanticUnderstandingTask, notice); !ok {
		return
	}
	if task.ResourceID != "" {
		if resources, err := suts.rs.InternalGetByIDs(ctx, []string{task.ResourceID}); err == nil {
			if resource := resources[task.ResourceID]; resource != nil {
				notice.ResourceName = resource.Name
			}
		}
	}
	if catalogs, err := suts.cs.InternalGetByIDs(ctx, []string{task.CatalogID}); err == nil {
		if catalog := catalogs[task.CatalogID]; catalog != nil {
			notice.CatalogName = catalog.Name
		}
	}
	tasknotify.Publish(ctx, suts.np, tasknotify.SemanticUnderstandingTask, notice)
}

func (suts *semanticUnderstandingTaskService) InternalMarkCancelled(ctx context.Context, id string, failureDetail string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "SemanticUnderstandingTaskService.InternalMarkCancelled")
	defer span.End()

	return suts.suta.MarkCancelled(ctx, id, failureDetail, time.Now().UnixMilli())
}

func normalizeResourceSemanticUnderstandingRequest(ctx context.Context, resource *interfaces.Resource, req *interfaces.CreateSemanticUnderstandingTaskRequest) (*interfaces.SemanticUnderstandingTask, error) {
	normalized := defaultSemanticUnderstandingRequest()
	if req != nil {
		*normalized = *req
		if req.ApplyMode == "" {
			normalized.ApplyMode = interfaces.SemanticUnderstandingApplyModeFillEmpty
		}
		if normalized.ConfidenceThreshold == nil {
			defaultThreshold := interfaces.DefaultSemanticUnderstandingConfidenceThreshold
			normalized.ConfidenceThreshold = &defaultThreshold
		}
	}
	if normalized.Language == "" {
		normalized.Language = string(i18n.GetLanguageByCtx(ctx))
	}
	if err := validateSemanticUnderstandingRequest(normalized); err != nil {
		return nil, err
	}
	if normalized.IncludeSampleRows {
		if normalized.SamplePolicy == nil {
			return nil, fmt.Errorf("sample_policy is required when include_sample_rows is true")
		}
		if normalized.SamplePolicy.Masked {
			return nil, fmt.Errorf("masked sample rows are not supported yet")
		}
		if normalized.SamplePolicy.MaxRows <= 0 || normalized.SamplePolicy.MaxRows > interfaces.MaxSemanticUnderstandingSampleRows {
			return nil, fmt.Errorf("sample_policy.max_rows must be between 1 and %d", interfaces.MaxSemanticUnderstandingSampleRows)
		}
	}
	input, inputHash, err := buildResourceSemanticUnderstandingInput(resource, normalized)
	if err != nil {
		return nil, err
	}
	return &interfaces.SemanticUnderstandingTask{
		Scope:               interfaces.SemanticUnderstandingTaskScopeResource,
		CatalogID:           resource.CatalogID,
		ResourceID:          resource.ID,
		AgentID:             interfaces.SemanticUnderstandingResourceAgentID,
		Input:               input,
		InputHash:           inputHash,
		ApplyMode:           normalized.ApplyMode,
		ConfidenceThreshold: *normalized.ConfidenceThreshold,
	}, nil
}

func (suts *semanticUnderstandingTaskService) attachUnmaskedSampleRows(ctx context.Context, resource *interfaces.Resource, task *interfaces.SemanticUnderstandingTask) error {
	if suts.rds == nil {
		return fmt.Errorf("resource data service is unavailable")
	}
	var input interfaces.SemanticUnderstandingResourceAgentInput
	if err := jsoncodec.Unmarshal([]byte(task.Input), &input); err != nil {
		return fmt.Errorf("unmarshal semantic understanding input: %w", err)
	}
	if input.Options.SamplePolicy == nil || input.Options.SamplePolicy.Masked {
		return fmt.Errorf("unmasked sample policy is required")
	}
	input.SampleRows = []map[string]any{}
	fields := make([]string, 0, len(resource.SchemaDefinition))
	for _, property := range resource.SchemaDefinition {
		if property != nil && !isSemanticUnderstandingExcludedSampleProperty(property) {
			fields = append(fields, property.Name)
		}
	}
	if len(fields) == 0 && len(input.SampleContext.OmittedFields) > 0 {
		// No query is needed: every field was deliberately excluded by policy.
		// This is distinct from a connector that could not provide samples.
		input.SampleContext.Status = interfaces.SemanticUnderstandingSampleStatusAllFieldsOmittedByPolicy
	} else if len(fields) > 0 {
		result, err := suts.rds.QueryWithPaging(ctx, resource,
			&interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{
					Limit: input.Options.SamplePolicy.MaxRows,
				},
				OutputFields: fields,
			})
		if err != nil {
			return fmt.Errorf("read sample rows: %w", err)
		}
		if result != nil {
			var truncated bool
			input.SampleRows, truncated, err = limitSemanticUnderstandingSampleRows(result.Entries, resource.SchemaDefinition)
			if err != nil {
				return fmt.Errorf("limit sample rows: %w", err)
			}
			switch {
			case len(result.Entries) == 0:
				input.SampleContext.Status = interfaces.SemanticUnderstandingSampleStatusNoRows
			case truncated && len(input.SampleRows) == 0:
				input.SampleContext.Status = interfaces.SemanticUnderstandingSampleStatusPayloadLimited
			default:
				input.SampleContext.Status = interfaces.SemanticUnderstandingSampleStatusAvailable
			}
			if truncated {
				logger.Warnf("Semantic sample rows truncated by payload cap: resource_id=%s, category=%s, kept %d of %d rows", resource.ID, resource.Category, len(input.SampleRows), len(result.Entries))
			}
		}
	}
	inputJSON, _, err := marshalSemanticUnderstandingInput(input)
	if err != nil {
		return fmt.Errorf("marshal semantic understanding input: %w", err)
	}
	task.Input = inputJSON
	return nil
}

// limitSemanticUnderstandingSampleRows keeps sample data useful for semantic
// inference without allowing large text or binary values to exhaust the task
// input or agent context. It never mutates connector query results.
func limitSemanticUnderstandingSampleRows(rows []map[string]any, schema []*interfaces.Property) ([]map[string]any, bool, error) {
	excludedFields := semanticUnderstandingExcludedSampleFields(schema)
	limited := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if len(limited) >= interfaces.MaxSemanticUnderstandingSampleRows {
			break
		}
		limitedRow := make(map[string]any, len(row))
		for key, value := range row {
			if excludedFields[key] || isSemanticUnderstandingBinarySampleValue(value) {
				continue
			}
			limitedRow[key] = limitSemanticUnderstandingSampleValue(value)
		}

		candidate := append(limited, limitedRow)
		candidateJSON, err := jsoncodec.Marshal(candidate)
		if err != nil {
			return nil, false, err
		}
		if len(candidateJSON) > interfaces.MaxSemanticUnderstandingSamplePayloadBytes {
			return limited, true, nil
		}
		limited = candidate
	}
	return limited, false, nil
}

func isSemanticUnderstandingBinarySampleValue(value any) bool {
	_, ok := value.([]byte)
	return ok
}

func semanticUnderstandingExcludedSampleFields(schema []*interfaces.Property) map[string]bool {
	excludedFields := make(map[string]bool)
	for _, property := range schema {
		if !isSemanticUnderstandingExcludedSampleProperty(property) {
			continue
		}
		excludedFields[property.OriginalName] = true
	}
	return excludedFields
}

func isSemanticUnderstandingExcludedSampleProperty(property *interfaces.Property) bool {
	if property == nil {
		return false
	}
	return property.Type == interfaces.DataType_Binary ||
		property.Type == interfaces.DataType_Other ||
		property.Type == interfaces.DataType_Vector
}

func limitSemanticUnderstandingSampleValue(value any) any {
	switch typedValue := value.(type) {
	case string:
		return truncateSemanticUnderstandingSampleString(typedValue)
	case map[string]any:
		limited := make(map[string]any, len(typedValue))
		for key, nestedValue := range typedValue {
			if isSemanticUnderstandingBinarySampleValue(nestedValue) {
				continue
			}
			limited[key] = limitSemanticUnderstandingSampleValue(nestedValue)
		}
		return limited
	case []any:
		limited := make([]any, 0, len(typedValue))
		for _, nestedValue := range typedValue {
			if isSemanticUnderstandingBinarySampleValue(nestedValue) {
				continue
			}
			limited = append(limited, limitSemanticUnderstandingSampleValue(nestedValue))
		}
		return limited
	default:
		return value
	}
}

func truncateSemanticUnderstandingSampleString(value string) string {
	if len(value) <= interfaces.MaxSemanticUnderstandingSampleValueRunes || utf8.RuneCountInString(value) <= interfaces.MaxSemanticUnderstandingSampleValueRunes {
		return value
	}
	runeCount := 0
	for byteIndex := range value {
		if runeCount == interfaces.MaxSemanticUnderstandingSampleValueRunes-1 {
			return value[:byteIndex] + "…"
		}
		runeCount++
	}
	return value
}

/* Catalog 任务暂不支持；保留旧请求转换。
//nolint:unused // Catalog task creation is paused until the catalog-level contract is restored.
func normalizeCatalogSemanticUnderstandingRequest(catalog *interfaces.Catalog, resources []*interfaces.Resource, req *interfaces.CreateSemanticUnderstandingTaskRequest) (*interfaces.SemanticUnderstandingTask, error) {
	normalized := defaultSemanticUnderstandingRequest()
	if req != nil {
		*normalized = *req
		if req.ApplyMode == "" {
			normalized.ApplyMode = interfaces.SemanticUnderstandingApplyModeFillEmpty
		}
		if normalized.ConfidenceThreshold == nil {
			defaultThreshold := interfaces.DefaultSemanticUnderstandingConfidenceThreshold
			normalized.ConfidenceThreshold = &defaultThreshold
		}
	}
	if normalized.IncludeSampleRows || normalized.SamplePolicy != nil {
		return nil, fmt.Errorf("sample rows are only supported for resource semantic understanding task")
	}
	if err := validateSemanticUnderstandingRequest(normalized); err != nil {
		return nil, err
	}
	input, inputHash, err := buildCatalogSemanticUnderstandingInput(catalog, resources, normalized)
	if err != nil {
		return nil, err
	}
	return &interfaces.SemanticUnderstandingTask{
		Scope:               interfaces.SemanticUnderstandingTaskScopeCatalog,
		CatalogID:           catalog.ID,
		AgentID:             interfaces.SemanticUnderstandingCatalogAgentID,
		Input:               input,
		InputHash:           inputHash,
		ApplyMode:           normalized.ApplyMode,
		ConfidenceThreshold: *normalized.ConfidenceThreshold,
	}, nil
}
*/

func validateSemanticUnderstandingRequest(req *interfaces.CreateSemanticUnderstandingTaskRequest) error {
	if req.Language != string(i18n.AmericanEnglish) && req.Language != string(i18n.SimplifiedChinese) {
		return fmt.Errorf("language must be en-US or zh-CN")
	}
	switch req.ApplyMode {
	case interfaces.SemanticUnderstandingApplyModeDryRun,
		interfaces.SemanticUnderstandingApplyModeFillEmpty,
		interfaces.SemanticUnderstandingApplyModeForce:
	default:
		return fmt.Errorf("invalid apply_mode")
	}
	if req.ConfidenceThreshold == nil || *req.ConfidenceThreshold < 0 || *req.ConfidenceThreshold > 1 {
		return fmt.Errorf("confidence_threshold must be between 0 and 1")
	}
	return nil
}

func defaultSemanticUnderstandingRequest() *interfaces.CreateSemanticUnderstandingTaskRequest {
	defaultThreshold := interfaces.DefaultSemanticUnderstandingConfidenceThreshold
	return &interfaces.CreateSemanticUnderstandingTaskRequest{
		ApplyMode:           interfaces.SemanticUnderstandingApplyModeFillEmpty,
		ConfidenceThreshold: &defaultThreshold,
	}
}

func buildResourceSemanticUnderstandingInput(resource *interfaces.Resource, req *interfaces.CreateSemanticUnderstandingTaskRequest) (string, string, error) {
	input := interfaces.SemanticUnderstandingResourceAgentInput{
		Resource:      buildResourceAgentInputResource(resource),
		SampleRows:    []map[string]any{},
		SampleContext: buildSemanticUnderstandingSampleContext(resource, req.IncludeSampleRows),
		Options: interfaces.SemanticUnderstandingResourceAgentInputOptions{
			Language:            req.Language,
			ApplyMode:           req.ApplyMode,
			ConfidenceThreshold: *req.ConfidenceThreshold,
			IncludeSampleRows:   req.IncludeSampleRows,
			SamplePolicy:        req.SamplePolicy,
		},
	}
	return marshalSemanticUnderstandingInput(input)
}

func buildSemanticUnderstandingSampleContext(resource *interfaces.Resource, includeSampleRows bool) interfaces.SemanticUnderstandingSampleContext {
	context := interfaces.SemanticUnderstandingSampleContext{
		Status:        interfaces.SemanticUnderstandingSampleStatusNotRequested,
		OmittedFields: []interfaces.SemanticUnderstandingSampleOmission{},
	}
	if !includeSampleRows {
		return context
	}

	context.Status = interfaces.SemanticUnderstandingSampleStatusUnavailable
	fieldCount := 0
	for _, property := range resource.SchemaDefinition {
		if property == nil {
			continue
		}
		fieldCount++
		if !isSemanticUnderstandingExcludedSampleProperty(property) {
			continue
		}
		context.OmittedFields = append(context.OmittedFields, interfaces.SemanticUnderstandingSampleOmission{
			Name:         property.Name,
			OriginalName: property.OriginalName,
			Type:         property.Type,
			Reason:       interfaces.SemanticUnderstandingSampleOmissionReasonPolicy,
		})
	}
	if fieldCount > 0 && len(context.OmittedFields) == fieldCount {
		context.Status = interfaces.SemanticUnderstandingSampleStatusAllFieldsOmittedByPolicy
	}
	return context
}

/* Catalog 任务暂不支持；保留旧 Agent 输入组装。
func buildCatalogSemanticUnderstandingInput(catalog *interfaces.Catalog, resources []*interfaces.Resource, req *interfaces.CreateSemanticUnderstandingTaskRequest) (string, string, error) {
	sort.SliceStable(resources, func(i, j int) bool {
		return resources[i].ID < resources[j].ID
	})

	input := interfaces.SemanticUnderstandingCatalogAgentInput{
		Catalog: interfaces.SemanticUnderstandingCatalogAgentInputCatalog{
			ID:          catalog.ID,
			Name:        catalog.Name,
			Description: catalog.Description,
		},
		Resources:          []interfaces.SemanticUnderstandingCatalogAgentInputResource{},
		ExistingLogicalViews: []interfaces.SemanticUnderstandingCatalogAgentInputExistingView{},
		Options: interfaces.SemanticUnderstandingCatalogAgentInputOptions{
			Language:            req.Language,
			ApplyMode:           req.ApplyMode,
			ConfidenceThreshold: *req.ConfidenceThreshold,
		},
	}
	for _, resource := range resources {
		if resource == nil {
			continue
		}
		if resource.Category == interfaces.ResourceCategoryLogicalView {
			input.ExistingLogicalViews = append(input.ExistingLogicalViews, buildCatalogAgentInputExistingView(resource))
			continue
		}
		input.Resources = append(input.Resources, buildCatalogAgentInputResource(resource))
	}
	return marshalSemanticUnderstandingInput(input)
}
*/

func buildResourceAgentInputResource(resource *interfaces.Resource) interfaces.SemanticUnderstandingResourceAgentInputResource {
	return interfaces.SemanticUnderstandingResourceAgentInputResource{
		ID:               resource.ID,
		Name:             resource.Name,
		Category:         resource.Category,
		Schema:           resource.Schema,
		SourceIdentifier: resource.SourceIdentifier,
		Description:      resource.Description,
		SchemaDefinition: buildResourceAgentInputProperties(resource.SchemaDefinition),
	}
}

/* Catalog 任务暂不支持；保留旧资源字段映射。
func buildCatalogAgentInputResource(resource *interfaces.Resource) interfaces.SemanticUnderstandingCatalogAgentInputResource {
	return interfaces.SemanticUnderstandingCatalogAgentInputResource{
		ID:               resource.ID,
		Name:             resource.Name,
		Description:      resource.Description,
		Schema:           resource.Schema,
		SourceIdentifier: resource.SourceIdentifier,
		Keys:             buildCatalogAgentInputResourceKeys(resource.SourceMetadata),
		Fields:           buildCatalogAgentInputProperties(resource.SchemaDefinition),
	}
}

func buildCatalogAgentInputExistingView(resource *interfaces.Resource) interfaces.SemanticUnderstandingCatalogAgentInputExistingView {
	return interfaces.SemanticUnderstandingCatalogAgentInputExistingView{
		ID:               resource.ID,
		Name:             resource.Name,
		SourceIdentifier: resource.SourceIdentifier,
		Description:      resource.Description,
		Status:           resource.Status,
	}
}

func buildCatalogAgentInputResourceKeys(sourceMetadata map[string]any) *interfaces.SemanticUnderstandingCatalogAgentInputResourceKeys {
	if len(sourceMetadata) == 0 {
		return nil
	}

	keys := &interfaces.SemanticUnderstandingCatalogAgentInputResourceKeys{
		Primary: getCatalogAgentInputStringSlice(sourceMetadata["primary_keys"]),
	}
	for _, rawIndex := range getCatalogAgentInputMapSlice(sourceMetadata["indices"]) {
		unique, _ := rawIndex["unique"].(bool)
		primary, _ := rawIndex["primary"].(bool)
		if !unique || primary {
			continue
		}
		if columns := getCatalogAgentInputStringSlice(rawIndex["columns"]); len(columns) > 0 {
			keys.Unique = append(keys.Unique, columns)
		}
	}
	if len(keys.Primary) == 0 && len(keys.Unique) == 0 {
		return nil
	}
	return keys
}

func getCatalogAgentInputStringSlice(value any) []string {
	switch values := value.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		result := make([]string, 0, len(values))
		for _, item := range values {
			if stringValue, ok := item.(string); ok && stringValue != "" {
				result = append(result, stringValue)
			}
		}
		return result
	default:
		return nil
	}
}

func getCatalogAgentInputMapSlice(value any) []map[string]any {
	values, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]map[string]any, 0, len(values))
	for _, item := range values {
		if mapValue, ok := item.(map[string]any); ok {
			result = append(result, mapValue)
		}
	}
	return result
}

func buildCatalogAgentInputProperties(properties []*interfaces.Property) []interfaces.SemanticUnderstandingCatalogAgentInputProperty {
	result := make([]interfaces.SemanticUnderstandingCatalogAgentInputProperty, 0, len(properties))
	for _, property := range properties {
		if property == nil {
			continue
		}
		result = append(result, interfaces.SemanticUnderstandingCatalogAgentInputProperty{
			Name:        property.Name,
			DisplayName: property.DisplayName,
			Type:        property.Type,
			Description: property.Description,
		})
	}
	return result
}
*/

func buildResourceAgentInputProperties(properties []*interfaces.Property) []interfaces.SemanticUnderstandingResourceAgentInputProperty {
	result := make([]interfaces.SemanticUnderstandingResourceAgentInputProperty, 0, len(properties))
	for _, property := range properties {
		if property == nil {
			continue
		}
		result = append(result, interfaces.SemanticUnderstandingResourceAgentInputProperty{
			Attributes:          property.Attributes,
			Name:                property.Name,
			Type:                property.Type,
			OriginalName:        property.OriginalName,
			OriginalType:        property.OriginalType,
			OriginalDescription: property.OriginalDescription,
			DisplayName:         property.DisplayName,
			Description:         property.Description,
		})
	}
	return result
}

func marshalSemanticUnderstandingInput(input any) (string, string, error) {
	inputBytes, err := jsoncodec.Marshal(input, json.DefaultOptionsV1())
	if err != nil {
		return "", "", err
	}
	inputJSON := string(inputBytes)
	sum := sha256.Sum256([]byte(inputJSON))
	return inputJSON, hex.EncodeToString(sum[:]), nil
}

func accountInfoFromContext(ctx context.Context) interfaces.AccountInfo {
	if v := ctx.Value(interfaces.ACCOUNT_INFO_KEY); v != nil {
		if ai, ok := v.(interfaces.AccountInfo); ok {
			return ai
		}
	}
	return interfaces.AccountInfo{}
}
