// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package discover_task provides DiscoverTask business logic.
package discover_task

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/tasknotify"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/user_mgmt"
)

var (
	dtServiceOnce sync.Once
	dtService     interfaces.DiscoverTaskService
)

const discoverTaskDispatchBuffer = 1

type discoverTaskService struct {
	appSetting *common.AppSetting
	cs         interfaces.CatalogService
	cf         interfaces.ConnectorFactory
	dta        interfaces.DiscoverTaskAccess
	rs         interfaces.ResourceService
	ums        interfaces.UserMgmtService
	np         notify.Publisher

	dispatchCh chan struct{}
}

// NewDiscoverTaskService creates or returns the singleton DiscoverTaskService.
func NewDiscoverTaskService(appSetting *common.AppSetting) interfaces.DiscoverTaskService {
	dtServiceOnce.Do(func() {
		dtService = &discoverTaskService{
			appSetting: appSetting,
			cs:         catalog.NewCatalogService(appSetting),
			cf:         factory.NewConnectorFactory(appSetting),
			dta:        logics.DTA,
			rs:         resource.NewResourceService(appSetting, dataset.NewDatasetService(appSetting)),
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			np:         logics.NP,

			dispatchCh: make(chan struct{}, discoverTaskDispatchBuffer),
		}
	})
	return dtService
}

func (dts *discoverTaskService) DispatchSignal() <-chan struct{} {
	return dts.dispatchCh
}

func (dts *discoverTaskService) RequestDispatch() {
	select {
	case dts.dispatchCh <- struct{}{}:
	default:
	}
}

// Create persists a new DiscoverTask and notifies the local database-backed worker.
// Create to create a new discovery task
// Parameter
//
//	-ctx: Context, used to pass the data of the request scope and the cancellation signal
//	-catalogID: Catalogue ID, used to identify the catalogue for which the discovery task is to be performed
//
// Return value:
//
//	-string: The task ID created
//	-error: Error message, which returns an error if the creation fails
func (dts *discoverTaskService) Create(ctx context.Context, req *interfaces.CreateDiscoverTaskRequest) (string, error) {
	// Create a distributed tracing span for the service call.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.Create")
	defer span.End() // End the span when the function returns.

	if req.Strategy == "" {
		req.Strategy = interfaces.DiscoverStrategyFullSync
	}
	if !interfaces.IsValidDiscoverStrategy(req.Strategy) {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("invalid discover strategy")
	}
	// Get account info from context
	accountInfo := interfaces.AccountInfo{}
	if ai, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo); ok {
		accountInfo = ai
	}

	// 探查任务是对目录的写操作（#269）。
	allowed, catalog, err := dts.cs.CheckCatalogPermission(ctx, req.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return "", err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return "", httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if catalog == nil {
		return "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound)
	}
	if catalog.Type != interfaces.CatalogTypeLogical {
		supported, err := dts.cf.SupportDiscover(catalog.ConnectorType)
		if err != nil {
			return "", err
		}
		if !supported {
			return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("connector does not support discovery")
		}
	}

	// 在持久化和通知调度前校验单资源纯计数能力，所有创建入口共用此检查。
	if req.ResourceID != "" && req.Strategy == interfaces.DiscoverStrategyCountOnly {
		res, err := dts.rs.InternalGetByID(ctx, nil, req.ResourceID)
		if err != nil {
			return "", err
		}
		if res == nil || res.CatalogID != req.CatalogID {
			return "", httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
		}
		if !interfaces.SupportsResourceCount(res.Category) {
			return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(fmt.Sprintf("resource category %q does not support count_only", res.Category))
		}
	}

	if req.ResourceID != "" {
		activeTasks, err := dts.dta.InternalList(ctx, interfaces.DiscoverTaskQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Limit: 1},
			ResourceID:            req.ResourceID,
			Statuses: []string{
				interfaces.DiscoverTaskStatusPending,
				interfaces.DiscoverTaskStatusRunning,
			},
		})
		if err != nil {
			return "", err
		}
		if len(activeTasks) > 0 {
			return "", httperrors.NewHTTPError(ctx, http.StatusConflict,
				verrors.VegaBackend_DiscoverTask_ResourceRefreshInProgress)
		}
	}

	now := time.Now().UnixMilli()
	queuePriority := DiscoverTaskPriority(req)
	task := &interfaces.DiscoverTask{
		ID:            uuid.NewV7().String(),
		CatalogID:     req.CatalogID,
		ResourceID:    req.ResourceID,
		ScheduleID:    req.ScheduleID,
		Strategy:      req.Strategy,
		TriggerType:   req.TriggerType,
		QueuePriority: queuePriority,
		Status:        interfaces.DiscoverTaskStatusPending,
		Progress:      0,
		Message:       "",
		Creator:       accountInfo,
		CreateTime:    now,
	}

	// 1. Write to database
	if err := dts.dta.Create(ctx, task); err != nil {
		otellog.LogError(ctx, "Failed to create discover task", err)
		return "", err
	}

	dts.RequestDispatch()

	return task.ID, nil
}

func DiscoverTaskPriority(req *interfaces.CreateDiscoverTaskRequest) int {
	if req.ResourceID != "" {
		return interfaces.DiscoverTaskQueuePriorityHigh
	}
	if req.TriggerType == interfaces.DiscoverTaskTriggerScheduled {
		return interfaces.DiscoverTaskQueuePriorityLow
	}
	return interfaces.DiscoverTaskQueuePriorityNormal
}

// CreateScheduled method removed - scheduled tasks are now managed by DiscoverScheduleService

// GetByID retrieves a DiscoverTask by ID.
func (dts *discoverTaskService) GetByID(ctx context.Context, id string) (*interfaces.DiscoverTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.GetByID")
	defer span.End()

	task, err := dts.dta.GetByID(ctx, id)
	if err != nil {
		span.SetStatus(codes.Error, "Get discover task failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_DiscoverTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}
	if task == nil {
		span.SetStatus(codes.Error, "Discover task not found")
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverTask_NotFound)
	}

	// 一个探查任务是通过它所属的目录被看见的（#269）。
	allowed, _, err := dts.cs.CheckCatalogPermission(ctx, task.CatalogID,
		[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
	if err != nil {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, err
	}
	if !allowed {
		span.SetStatus(codes.Error, "Permission denied")
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	if err := dts.populateDiscoverTaskReferences(ctx, []*interfaces.DiscoverTask{task}); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate discover task references: %v", err)
	}
	if err := dts.ums.GetAccountNames(ctx, []*interfaces.AccountInfo{&task.Creator}); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate discover task account names: %v", err)
	}
	return task, nil
}

func (dts *discoverTaskService) InternalGetByID(ctx context.Context, id string) (*interfaces.DiscoverTask, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalGetByID")
	defer span.End()

	task, err := dts.dta.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return task, nil
}

// List lists DiscoverTasks for a catalog.
func (dts *discoverTaskService) List(ctx context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.List")
	defer span.End()

	// 与构建任务列表同一口径:可见集下推进查询,而不是对取回的页过滤。页内过滤会
	// 让 total 计入看不到的行,还会出现中间空页而后面仍有可见行——按空页停会漏
	// 数据,按 total 翻又会请求大量全被滤掉的页(#269 / #472)。
	if params.CatalogID != "" {
		allowed, _, err := dts.cs.CheckCatalogPermission(ctx, params.CatalogID,
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true)
		if err != nil {
			span.SetStatus(codes.Error, "Check catalog permission failed")
			return nil, 0, err
		}
		if !allowed {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.DiscoverTaskSummary{}, 0, nil
		}
	} else {
		visible, err := dts.cs.ListPermittedCatalogIDs(ctx, []string{interfaces.OPERATION_TYPE_TASK_MANAGE},
			interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{})
		if err != nil {
			span.SetStatus(codes.Error, "Resolve authorized catalogs failed")
			return nil, 0, err
		}
		if len(visible) == 0 {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.DiscoverTaskSummary{}, 0, nil
		}
		params.CatalogIDs = visible
	}

	tasks, total, err := dts.dta.List(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List discover tasks failed")
		return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_DiscoverTask_InternalError_GetFailed).
			WithErrorDetails(err.Error())
	}

	if err := dts.populateDiscoverTaskSummaryReferences(ctx, tasks); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate discover task references: %v", err)
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(tasks))
	for _, t := range tasks {
		accountInfos = append(accountInfos, &t.Creator)
	}
	if err := dts.ums.GetAccountNames(ctx, accountInfos); err != nil {
		span.RecordError(err)
		logger.Warnf("Failed to populate discover task account names: %v", err)
	}
	return tasks, total, nil
}

func (dts *discoverTaskService) InternalList(ctx context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalList")
	defer span.End()

	tasks, err := dts.dta.InternalList(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "List discover tasks failed")
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return tasks, nil
}

// PopulateDiscoverTaskSummaryReferences batch task links, filling current catalog and resource names.
func (dts *discoverTaskService) populateDiscoverTaskSummaryReferences(ctx context.Context, tasks []*interfaces.DiscoverTaskSummary) error {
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
	var catalogsByID map[string]*interfaces.Catalog
	var err error
	if len(catalogIDs) > 0 {
		catalogsByID, err = dts.cs.InternalGetByIDs(ctx, catalogIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}
	var resourcesByID map[string]*interfaces.Resource
	if len(resourceIDs) > 0 {
		resourcesByID, err = dts.rs.InternalGetByIDs(ctx, resourceIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}

	for _, task := range tasks {
		if catalog := catalogsByID[task.CatalogID]; catalog != nil {
			task.CatalogName = catalog.Name
		}
		if resource := resourcesByID[task.ResourceID]; resource != nil {
			task.ResourceName = resource.Name
		}
	}
	return errors.Join(referenceErrors...)
}

// PopulateDiscoverTaskReferences batch task links, filling current catalog and resource names.
func (dts *discoverTaskService) populateDiscoverTaskReferences(ctx context.Context, tasks []*interfaces.DiscoverTask) error {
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
		resourcesByID, err = dts.rs.InternalGetByIDs(ctx, resourceIDs)
		if err != nil {
			referenceErrors = append(referenceErrors, err)
		}
	}

	var catalogsByID map[string]*interfaces.Catalog
	if len(catalogIDs) > 0 {
		catalogsByID, err = dts.cs.InternalGetByIDs(ctx, catalogIDs)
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

func (dts *discoverTaskService) InternalMarkRunning(ctx context.Context, id string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalMarkRunning")
	defer span.End()

	return dts.dta.MarkRunning(ctx, id, time.Now().UnixMilli())
}

func (dts *discoverTaskService) InternalUpdateProgress(ctx context.Context, id string, progress int, message string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalUpdateProgress")
	defer span.End()

	return dts.dta.UpdateProgress(ctx, id, progress, message, time.Now().UnixMilli())
}

func (dts *discoverTaskService) InternalMarkCancelled(ctx context.Context, id string, message string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalMarkCancelled")
	defer span.End()

	return dts.dta.MarkCancelled(ctx, id, message, time.Now().UnixMilli())
}

func (dts *discoverTaskService) InternalMarkFailed(ctx context.Context, id string, message string) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalMarkFailed")
	defer span.End()

	changed, err := dts.dta.MarkFailed(ctx, id, message, time.Now().UnixMilli())
	if err == nil && changed {
		dts.notifyFinished(ctx, id)
	}
	return changed, err
}

func (dts *discoverTaskService) InternalMarkCompleted(ctx context.Context, id string, result *interfaces.DiscoverResult) (bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.InternalMarkCompleted")
	defer span.End()

	changed, err := dts.dta.MarkCompleted(ctx, id, result, time.Now().UnixMilli())
	if err == nil && changed {
		dts.notifyFinished(ctx, id)
	}
	return changed, err
}

// notifyFinished tells the task's creator that it completed or failed, as
// tasknotify's rules say.
func (dts *discoverTaskService) notifyFinished(ctx context.Context, id string) {
	if dts.np == nil {
		return
	}
	task, err := dts.dta.GetByID(ctx, id)
	if err != nil || task == nil {
		logger.Warnf("skip notification for discover task %s: %v", id, err)
		return
	}
	notice := tasknotify.Task{ID: task.ID, Status: task.Status, TriggerType: task.TriggerType,
		FinishTime: task.FinishTime, Creator: task.Creator}
	if _, ok := tasknotify.Notification(tasknotify.DiscoverTask, notice); !ok {
		return
	}
	if task.ResourceID != "" {
		if resources, err := dts.rs.InternalGetByIDs(ctx, []string{task.ResourceID}); err == nil {
			if resource := resources[task.ResourceID]; resource != nil {
				notice.ResourceName = resource.Name
			}
		}
	}
	if catalogs, err := dts.cs.InternalGetByIDs(ctx, []string{task.CatalogID}); err == nil {
		if catalog := catalogs[task.CatalogID]; catalog != nil {
			notice.CatalogName = catalog.Name
		}
	}
	tasknotify.Publish(ctx, dts.np, tasknotify.DiscoverTask, notice)
}

// Delete atomically deletes discover tasks by IDs after pre-validating existence and status.
//
// Behavior:
//   - Loads each id; if any task is in pending/running, returns 409 HasRunningExecution
//     with {running_ids: [...]}. This check cannot be bypassed.
//   - If any id is missing, returns 404 NotFound with {missing_ids: [...]} unless
//     ignoreMissing=true (then missing ids are silently dropped from the delete set).
//   - Deletes all validated tasks in one database statement.
func (dts *discoverTaskService) DeleteByIDs(ctx context.Context, ids []string, ignoreMissing bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "DiscoverTaskService.DeleteByIDs")
	defer span.End()

	toDelete := make([]string, 0, len(ids))
	missingIDs := make([]string, 0)
	runningIDs := make([]string, 0)
	checkedCatalogIDs := make(map[string]struct{})

	for _, id := range ids {
		task, err := dts.dta.GetByID(ctx, id)
		if err != nil {
			otellog.LogError(ctx, fmt.Sprintf("Get discover_task %s failed", id), err)
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_DiscoverTask_InternalError_GetFailed).
				WithErrorDetails(err.Error())
		}
		if task == nil {
			missingIDs = append(missingIDs, id)
			continue
		}

		// Check each catalog once before anything is deleted and before status
		// verdicts are reported. A batch is one transaction, and telling an
		// unauthorized caller which ids are running is already a disclosure (#269).
		if _, checked := checkedCatalogIDs[task.CatalogID]; !checked {
			allowed, _, permissionErr := dts.cs.CheckCatalogPermission(ctx, task.CatalogID,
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

		if task.Status == interfaces.DiscoverTaskStatusPending ||
			task.Status == interfaces.DiscoverTaskStatusRunning {
			runningIDs = append(runningIDs, id)
			continue
		}
		toDelete = append(toDelete, id)
	}

	if len(runningIDs) > 0 {
		span.SetStatus(codes.Error, "Some tasks are pending or running")
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_DiscoverTask_HasRunningExecution).
			WithErrorDetails(map[string]any{"running_ids": runningIDs})
	}
	if len(missingIDs) > 0 && !ignoreMissing {
		span.SetStatus(codes.Error, "Some discover tasks not found")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverTask_NotFound).
			WithErrorDetails(map[string]any{"missing_ids": missingIDs})
	}
	if len(toDelete) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	deleted, err := dts.dta.DeleteByIDs(ctx, toDelete)
	if err != nil {
		otellog.LogError(ctx, "Delete discover tasks failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_DiscoverTask_InternalError_DeleteFailed).
			WithErrorDetails(err.Error())
	}
	if deleted != int64(len(toDelete)) {
		err = fmt.Errorf("expected to delete %d discover tasks, deleted %d", len(toDelete), deleted)
		otellog.LogError(ctx, "Delete discover tasks affected unexpected rows", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_DiscoverTask_InternalError_DeleteFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}
