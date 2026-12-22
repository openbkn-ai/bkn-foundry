// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package worker provides background workers for VEGA Manager.
package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/build_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	model_factory "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource_data"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/sync_checkpoint"
)

var errBuildTaskMarkedFailed = errors.New("build task was marked failed")

// batchBuildWorker handles build tasks.
type batchBuildWorker struct {
	appSetting *common.AppSetting
	bts        interfaces.BuildTaskService
	cf         interfaces.ConnectorFactory
	cs         interfaces.CatalogService
	lim        interfaces.LocalIndexManager
	mfs        interfaces.ModelFactoryService
	rs         interfaces.ResourceService
	rds        interfaces.ResourceDataService
	stopped    *atomic.Bool
}

// resourceBuildScan 使用公开结果游标，全程仅在本次任务执行中保留读取位置和已写入的主键。
type resourceBuildScan struct {
	taskID  string
	cursor  string
	total   *int64
	pending []map[string]any
	seen    map[string]struct{}
}

// NewBatchBuildWorker creates a new build worker.
func NewBatchBuildWorker(appSetting *common.AppSetting) *batchBuildWorker {
	lim := local_index.NewLocalIndexManager(appSetting)
	rs := resourcelogic.NewResourceService(appSetting, dataset.NewDatasetService(appSetting))
	return &batchBuildWorker{
		appSetting: appSetting,
		bts:        build_task.NewBuildTaskService(appSetting, rs),
		cf:         factory.NewConnectorFactory(appSetting),
		rs:         rs,
		rds:        resource_data.NewResourceDataService(appSetting),
		cs:         catalog.NewCatalogService(appSetting),
		lim:        lim,
		mfs:        model_factory.NewModelFactoryService(appSetting),
	}
}

// Run executes one persisted batch build task with its validated execution context.
func (bbw *batchBuildWorker) Run(ctx context.Context, buildTaskInfo *interfaces.BuildTask,
	resource *interfaces.Resource, catalog *interfaces.Catalog) error {
	if buildTaskInfo == nil {
		return nil
	}
	taskID := buildTaskInfo.ID
	logger.Infof("Starting batch build task: %s", taskID)

	resourceID := buildTaskInfo.ResourceID
	logger.Infof("Starting build for task: %s, resource: %s", taskID, resourceID)

	var err error
	if buildTaskInfo.ExecuteType == interfaces.BuildTaskExecuteTypeKeys {
		err = bbw.reconcileKeys(ctx, catalog, resource, buildTaskInfo)
	} else {
		err = bbw.executeBuild(ctx, catalog, resource, buildTaskInfo)
	}
	if err != nil {
		if errors.Is(err, errBuildTaskMarkedFailed) {
			logger.Infof("Build task failed during final configuration check: %s", taskID)
			return nil
		}
		logger.Errorf("Batch build execution error: id=%s, error=%v", taskID, err)
		if _, statusErr := markBatchBuildFailed(ctx, bbw.bts, taskID, err.Error()); statusErr != nil {
			return errors.Join(err, statusErr)
		}
		return nil
	}

	logger.Infof("Build completed for task: %s, resource: %s", taskID, resourceID)
	return nil
}

// markBatchBuildFailed records a running task's failure or finishes a stop that won the race.
func markBatchBuildFailed(ctx context.Context, bts interfaces.BuildTaskService, taskID, detail string) (bool, error) {
	failed, err := bts.InternalMarkFailed(ctx, nil, taskID, detail, []string{interfaces.BuildTaskStatusRunning})
	if err != nil {
		return false, fmt.Errorf("mark batch build task failed: %w", err)
	}
	if failed {
		return true, nil
	}
	if _, err := bts.InternalMarkStopped(ctx, nil, taskID, []string{interfaces.BuildTaskStatusStopping}); err != nil {
		return false, fmt.Errorf("mark batch build task stopped: %w", err)
	}
	return false, nil
}

func (bbw *batchBuildWorker) isStopping() bool {
	return bbw.stopped != nil && bbw.stopped.Load()
}

func (bbw *batchBuildWorker) completeFullBuildTask(ctx context.Context, resource *interfaces.Resource,
	buildTask *interfaces.BuildTask, indexName, syncMark string) error {
	if logics.DB == nil {
		return errors.New("database is not initialized")
	}

	tx, err := logics.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	current, err := bbw.rs.InternalGetByID(ctx, tx, resource.ID)
	if err != nil {
		return fmt.Errorf("reload resource before publishing index: %w", err)
	}
	if current == nil {
		return errors.New("resource was deleted before publishing index")
	}
	validationErr := validateBuildTaskResourceFingerprint(current, buildTask)
	if validationErr == nil && resourcelogic.UsesResourceDataForIndexBuild(resource) {
		changed, err := resourcelogic.IndexSourceDefinitionChanged(resource, current)
		validationErr = err
		if changed {
			validationErr = errors.New("resource definition has changed during the build")
		}
	}
	if validationErr != nil {
		detail := fmt.Sprintf("cannot publish full build result: %v", validationErr)
		failed, updateErr := bbw.bts.InternalMarkFailed(ctx, tx, buildTask.ID, detail, []string{interfaces.BuildTaskStatusRunning})
		if updateErr != nil {
			return fmt.Errorf("mark build task failed after config change: %w", updateErr)
		}
		if !failed {
			return errors.New("build task status changed before config mismatch could be recorded")
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit build task config failure: %w", err)
		}
		committed = true
		bbw.bts.InternalNotifyFinished(ctx, buildTask.ID)
		return fmt.Errorf("%w: %s", errBuildTaskMarkedFailed, detail)
	}

	// 仅主键的任务游标用于断点续跑，发布索引时清除 Resource 上的增量基线。
	if len(buildTask.IndexConfig.IncrementalFields) == 0 {
		syncMark = ""
	}
	updated, err := bbw.rs.InternalPublishLocalIndex(ctx, tx, current.ID, indexName, syncMark, current.UpdateTime)
	if err != nil {
		return fmt.Errorf("publish resource local index state: %w", err)
	}
	if !updated {
		return errors.New("resource changed before publishing local index")
	}

	completed, err := bbw.bts.InternalMarkCompleted(ctx, tx, buildTask.ID)
	if err != nil {
		return fmt.Errorf("update build task status: %w", err)
	}
	if !completed {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			return fmt.Errorf("rollback completion after build task state changed: %w", err)
		}
		committed = true
		// A stop request may win the race with completion. The resource update
		// has been rolled back, so finish the stopping -> stopped transition.
		if _, err := bbw.bts.InternalMarkStopped(ctx, nil, buildTask.ID, nil); err != nil {
			return fmt.Errorf("mark build task stopped: %w", err)
		}
		return nil
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	committed = true
	bbw.bts.InternalNotifyFinished(ctx, buildTask.ID)
	resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
	resource.LocalIndexName = indexName
	resource.SyncMark = syncMark
	return nil
}

func (bbw *batchBuildWorker) commitIncrementalProgress(ctx context.Context, resource *interfaces.Resource,
	buildTask *interfaces.BuildTask, indexName, previousMark, syncMark string,
	progress interfaces.BuildTaskProgress) error {
	if logics.DB == nil || logics.RA == nil {
		return errors.New("incremental checkpoint access is not initialized")
	}

	tx, err := logics.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin incremental checkpoint transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	current, err := bbw.rs.InternalGetByID(ctx, tx, resource.ID)
	if err != nil {
		return fmt.Errorf("reload resource before incremental checkpoint: %w", err)
	}
	if err := validateIncrementalBatchResource(current, buildTask); err != nil {
		return fmt.Errorf("validate resource before incremental checkpoint: %w", err)
	}
	if current.LocalIndexName != indexName {
		return errors.New("resource local index changed during incremental build")
	}
	if current.SyncMark != previousMark {
		return errors.New("resource checkpoint changed during incremental build")
	}

	updated, err := logics.RA.CompareAndSetSyncMark(ctx, tx,
		current.ID, indexName, interfaces.ResourceLocalIndexStatusAvailable, previousMark, syncMark)
	if err != nil {
		return fmt.Errorf("update resource incremental checkpoint: %w", err)
	}
	if !updated {
		return errors.New("resource local index or checkpoint changed during incremental build")
	}
	updated, err = bbw.bts.InternalSetProgress(ctx, tx, buildTask.ID, progress, runningOrStoppingStatuses)
	if err != nil {
		return fmt.Errorf("update incremental task checkpoint: %w", err)
	}
	if !updated {
		return errors.New("build task status changed before incremental checkpoint")
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit incremental checkpoint transaction: %w", err)
	}
	committed = true
	resource.SyncMark = syncMark
	buildTask.SyncedMark = syncMark
	return nil
}

func (bbw *batchBuildWorker) completeInPlaceBuildTask(ctx context.Context, taskID string) error {
	completed, err := bbw.bts.InternalMarkCompleted(ctx, nil, taskID)
	if err != nil {
		return fmt.Errorf("update build task status: %w", err)
	}
	if completed {
		return nil
	}
	// A stop request may win the race with completion.
	if _, err := bbw.bts.InternalMarkStopped(ctx, nil, taskID, nil); err != nil {
		return fmt.Errorf("mark build task stopped: %w", err)
	}
	return nil
}

// buildBatchCursorFilter builds a lexicographic cursor filter for composite keys.
func buildBatchCursorFilter(keys []string, keyValues []interfaces.KeyValue) (*interfaces.FilterCondCfg, error) {
	if len(keys) != len(keyValues) {
		return nil, fmt.Errorf("batch cursor key count %d does not match value count %d", len(keys), len(keyValues))
	}
	branches := make([]*interfaces.FilterCondCfg, 0, len(keys))
	for i, key := range keys {
		subConditions := make([]*interfaces.FilterCondCfg, 0, i+1)
		for j := 0; j < i; j++ {
			subConditions = append(subConditions, &interfaces.FilterCondCfg{
				Field:     keys[j], //nolint:gosec // keyValues length is checked to equal keys above.
				Operation: "==",
				Value:     keyValues[j].Value, //nolint:gosec // keyValues length is checked to equal keys above.
				ValueFrom: interfaces.ValueFrom_Const,
			})
		}
		subConditions = append(subConditions, &interfaces.FilterCondCfg{
			Field:     key,
			Operation: "gt",
			Value:     keyValues[i].Value, //nolint:gosec // keyValues length is checked to equal keys above.
			ValueFrom: interfaces.ValueFrom_Const,
		})
		branches = append(branches, &interfaces.FilterCondCfg{Operation: "and", SubConds: subConditions})
	}
	return &interfaces.FilterCondCfg{Operation: "or", SubConds: branches}, nil
}

// normalizeBatchCursorValues 保留纯日期和无时区源列的日历读数，兼容从旧 checkpoint 恢复的 RFC3339 载体。
func normalizeBatchCursorValues(values []interfaces.KeyValue, fields map[string]*interfaces.Property,
	connector interfaces.TableConnector) []interfaces.KeyValue {
	cursor := slices.Clone(values)
	for i, key := range cursor {
		field := fields[key.Key]
		if field == nil || !interfaces.DataType_HasDatePart(field.Type) {
			continue
		}
		layout := time.DateOnly
		if field.Type != interfaces.DataType_Date {
			if field.OriginalType == "" || !connector.IsWallClockType(field.OriginalType) {
				continue
			}
			layout = common.ISO8601DatetimeLayout
		}
		switch value := key.Value.(type) {
		case time.Time:
			cursor[i].Value = value.Format(layout)
		case string:
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				cursor[i].Value = parsed.Format(layout)
			}
		}
	}
	return cursor
}

// buildBatchReadParams converts the checkpoint into the filter for a new source query.
func buildBatchReadParams(ctx context.Context, connector interfaces.TableConnector, fieldMap map[string]*interfaces.Property, limit int, needTotal bool,
	sortFields []*interfaces.SortField, outputFields, effectiveCursorFields []string,
	lastBatchKeyValues []interfaces.KeyValue) (*interfaces.ResourceDataQueryParams, error) {

	params := &interfaces.ResourceDataQueryParams{
		Paging:       interfaces.PagingRequest{Limit: limit},
		Sort:         sortFields,
		NeedTotal:    needTotal,
		OutputFields: outputFields,
	}
	// Add filter condition for batch fields if we have last values
	if len(lastBatchKeyValues) > 0 {
		cursor := normalizeBatchCursorValues(lastBatchKeyValues, fieldMap, connector)
		filter, err := buildBatchCursorFilter(effectiveCursorFields, cursor)
		if err != nil {
			return nil, err
		}
		params.FilterCondCfg = filter

		actualFilterCond, err := filter_condition.NewFilterCondition(ctx, params.FilterCondCfg, fieldMap)
		if err != nil {
			return nil, fmt.Errorf("create filter condition failed: %w", err)
		}
		params.ActualFilterCond = actualFilterCond
	}

	return params, nil
}

func (scan *resourceBuildScan) close(ctx context.Context) {
	if scan.cursor != "" {
		// 最后一页已由查询服务关闭，提前退出时主动释放尚未消费的会话。
		if err := query_control.CloseCursorSession(context.WithoutCancel(ctx), scan.cursor); err != nil {
			logger.Warnf("Failed to close resource build cursor")
		}
	}
}

func (scan *resourceBuildScan) read(ctx context.Context, rds interfaces.ResourceDataService, resource *interfaces.Resource,
	outputFields []string, sortFields []*interfaces.SortField, batchSize int) (*interfaces.ResourceDataQueryResult, bool, error) {
	if len(scan.pending) == 0 {
		params := &interfaces.ResourceDataQueryParams{}
		isAPI := resource.Category == interfaces.ResourceCategoryAPI
		single := isAPI && resource.APIDefinition != nil && resource.APIDefinition.PagingRule == nil
		if scan.cursor == "" {
			params.IgnoreLocalIndex = new(true)
			params.FullIndexBuild = true
			params.OutputFields = outputFields
			params.NeedTotal = true
			params.Paging.Mode = interfaces.PagingModeCursor
			// API 的页大小由已保存的分页规则决定，不能用索引写入批大小覆盖。
			if single {
				params.Paging.Mode = interfaces.PagingModeSingle
			} else if resource.Category == interfaces.ResourceCategoryLogicalView {
				params.Paging.Limit = batchSize
				params.Sort = sortFields
			}
		} else {
			params.Paging.Cursor = scan.cursor
		}
		page, err := rds.QueryWithPaging(ctx, resource, params)
		if err != nil {
			logFullBuildSourceError("Read full build source failed", scan.taskID, err)
			return nil, false, errors.New("failed to read full build source")
		}
		if page == nil || page.Paging == nil {
			return nil, false, errors.New("full build source returned no paging state")
		}
		if page.Paging.NextCursor == nil {
			scan.cursor = ""
		} else {
			scan.cursor = *page.Paging.NextCursor
			if single || scan.cursor == "" || len(page.Entries) == 0 {
				return nil, false, errors.New("full build source returned an invalid continuation")
			}
		}
		if page.QuerySource != interfaces.ResourceQueryFromSource {
			return nil, false, errors.New("full build requires source data")
		}
		if isAPI && !single && len(page.Entries) > 0 && scan.cursor == "" {
			return nil, false, errors.New("full build source ended without an empty API page")
		}
		if single {
			scan.total = new(int64(len(page.Entries)))
		} else if scan.total == nil {
			scan.total = page.TotalCount
		}
		scan.pending = page.Entries
	}
	// 单次全集或大页也按固定批量执行向量化和写入，并在两批间检查任务状态。
	n := min(batchSize, len(scan.pending))
	result := &interfaces.ResourceDataQueryResult{Entries: scan.pending[:n], TotalCount: scan.total}
	scan.pending = scan.pending[n:]
	return result, len(scan.pending) > 0 || scan.cursor != "", nil
}

// buildKeyFilterSchema lets internal key predicates use configured keys regardless of public filterability.
func buildKeyFilterSchema(schema []*interfaces.Property, keyFields []string) map[string]*interfaces.Property {
	fields := make(map[string]*interfaces.Property, len(schema))
	for _, property := range schema {
		if property == nil {
			continue
		}
		if slices.Contains(keyFields, property.Name) {
			copied := *property
			copied.Filterable = new(true)
			property = &copied
		}
		fields[property.Name] = property
	}
	return fields
}

// executeBuild executes the build logic
func (bbw *batchBuildWorker) executeBuild(ctx context.Context, catalog *interfaces.Catalog,
	resource *interfaces.Resource, buildTaskInfo *interfaces.BuildTask) error {
	isIncremental := buildTaskInfo.ExecuteType == interfaces.BuildTaskExecuteTypeIncremental
	indexName := buildTaskInfo.IndexName
	if indexName == "" {
		return errors.New("build task target index is missing; create a new task after upgrade")
	}
	if isIncremental && indexName != resource.LocalIndexName {
		return errors.New("resource local index changed before incremental build")
	}
	readResourceData := resourcelogic.UsesResourceDataForIndexBuild(resource)
	if readResourceData && indexName == resource.LocalIndexName {
		return errors.New("full build requires a separate target index")
	}
	restartFromBeginning := buildTaskInfo.ExecuteType == interfaces.BuildTaskExecuteTypeFull &&
		(readResourceData || buildTaskInfo.SyncedMark == "")
	var decimalSchema []*interfaces.Property
	switch {
	case restartFromBeginning:
		schema, err := recreateManagedLocalIndex(ctx, bbw.lim, indexName, buildTaskInfo, resource)
		if err != nil {
			return fmt.Errorf("prepare local index failed: %w", err)
		}
		decimalSchema = schema
	case buildTaskInfo.ExecuteType == interfaces.BuildTaskExecuteTypeFull || isIncremental:
		columns, err := local_index.TableColumnMetadata(resource)
		if err != nil {
			return err
		}
		if err := requireManagedLocalIndex(ctx, bbw.lim, indexName); err != nil {
			return fmt.Errorf("prepare local index failed: %w", err)
		}
		decimalSchema, err = local_index.DecimalIndexSchema(resource.SchemaDefinition, columns)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("prepare local index failed: unsupported batch build execute type %q", buildTaskInfo.ExecuteType)
	}
	validationResource := &interfaces.Resource{SchemaDefinition: decimalSchema}

	lastSyncedMark := buildTaskInfo.SyncedMark
	if restartFromBeginning {
		lastSyncedMark = ""
		// All runs are redone from scratch, the vectors are also redone as a whole, and the progress counter is reset to zero at the same time.
		// Otherwise, the display of synced > total will be accumulated across runs
		buildTaskInfo.SyncedCount = 0
		zero := int64(0)
		emptyMark := ""
		progress := interfaces.BuildTaskProgress{
			SyncedCount: &zero,
			SyncedMark:  &emptyMark,
		}
		if readResourceData {
			progress.TotalCount = &zero
		}
		if _, err := bbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses); err != nil {
			return fmt.Errorf("update build task status failed: %w", err)
		}
	}

	primaryKeyFields := buildTaskInfo.IndexConfig.PrimaryKeyFields
	incrementalFields := buildTaskInfo.IndexConfig.IncrementalFields
	effectiveCursorFields := sync_checkpoint.EffectiveCursorFields(incrementalFields, primaryKeyFields)
	fieldMap := buildKeyFilterSchema(decimalSchema, effectiveCursorFields)
	var lastBatchKeyValues []interfaces.KeyValue
	if lastSyncedMark != "" {
		checkpoint, err := sync_checkpoint.DecodeBatch(lastSyncedMark)
		if err != nil {
			return fmt.Errorf("decode synced mark: %w", err)
		}
		if err := sync_checkpoint.ValidateCursor(checkpoint, effectiveCursorFields, resource.SchemaDefinition); err != nil {
			return fmt.Errorf("validate synced mark: %w", err)
		}
		lastBatchKeyValues = checkpoint.Cursor
	}

	const batchSize = 1000
	firstQuery := true
	var tableConnector interfaces.TableConnector
	var wallClockTypes func(string) bool
	var streamConnector interfaces.TableReadSessionConnector
	var scan *resourceBuildScan
	if readResourceData {
		scan = &resourceBuildScan{taskID: buildTaskInfo.ID, seen: make(map[string]struct{})}
		defer scan.close(ctx)
	} else {
		connector, err := bbw.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
		if err != nil {
			return fmt.Errorf("create connector instance failed: %w", err)
		}
		defer func() { _ = connector.Close(ctx) }()

		if err := connector.Connect(ctx); err != nil {
			return fmt.Errorf("connect failed: %w", err)
		}

		var ok bool
		tableConnector, ok = connector.(interfaces.TableConnector)
		if !ok {
			return fmt.Errorf("connector is not a table connector")
		}
		wallClockTypes = tableConnector.IsWallClockType

		if !isIncremental {
			streamConnector, _ = tableConnector.(interfaces.TableReadSessionConnector)
			if streamConnector == nil {
				logger.Warnf("Full build source does not support snapshot reads: task_id=%s, connector_type=%s",
					buildTaskInfo.ID, catalog.ConnectorType)
			}
		}
	}
	var stream interfaces.QueryPageSession
	readCtx := context.WithoutCancel(ctx)
	defer func() {
		if stream != nil {
			_ = stream.Close()
		}
	}()

	// Build sort fields
	sortFields := make([]*interfaces.SortField, len(effectiveCursorFields))
	for i, field := range effectiveCursorFields {
		sortFields[i] = &interfaces.SortField{Field: field}
		if readResourceData {
			sortFields[i].Direction = interfaces.ASC_DIRECTION
		}
	}

	embeddingConfig := buildTaskEmbeddingConfig(buildTaskInfo)
	hasEmbedding := len(embeddingConfig) > 0
	pipeline := &embeddingPipeline{mfs: bbw.mfs}
	outputFields := buildIndexableFieldNames(resource.SchemaDefinition)

	syncedCount := buildTaskInfo.SyncedCount
	for {
		if bbw.isStopping() {
			return ErrWorkerManagerStopping
		}
		// Check task status before each batch
		taskStatus, err := bbw.bts.InternalGetStatusByID(ctx, buildTaskInfo.ID)
		if err != nil {
			return fmt.Errorf("failed to get task status: %w", err)
		}

		if taskStatus == interfaces.BuildTaskStatusCancelled {
			logger.Infof("Task %s is cancelled, exiting...", buildTaskInfo.ID)
			return nil
		}
		if taskStatus == interfaces.BuildTaskStatusFailed ||
			taskStatus == interfaces.BuildTaskStatusStopped ||
			taskStatus == interfaces.BuildTaskStatusCompleted {
			logger.Infof("Task %s is %s, stop batch build", buildTaskInfo.ID, taskStatus)
			return nil
		}

		// Handle stopping status
		if taskStatus == interfaces.BuildTaskStatusStopping {
			// Task is stopping, exit the loop
			logger.Infof("Task %s is stopping, exiting...", buildTaskInfo.ID)
			// Update task status to stopped
			_, err = bbw.bts.InternalMarkStopped(ctx, nil, buildTaskInfo.ID, nil)
			if err != nil {
				return fmt.Errorf("update build task status failed: %w", err)
			}
			return nil
		}

		var result *interfaces.ResourceDataQueryResult
		var sourceTotal *int64
		hasMore := true
		if scan != nil {
			result, hasMore, err = scan.read(ctx, bbw.rds, resource, outputFields, sortFields, batchSize)
		} else if stream == nil {
			limit := batchSize
			if streamConnector != nil {
				limit = 0 // 会话只执行一次数据查询，批大小由读取循环控制。
			}
			params, paramsErr := buildBatchReadParams(ctx, tableConnector, fieldMap, limit, firstQuery,
				sortFields, outputFields, effectiveCursorFields, lastBatchKeyValues)
			if paramsErr != nil {
				return paramsErr
			}
			if streamConnector != nil {
				stream, err = streamConnector.OpenTableRead(readCtx, resource, params)
				if err != nil {
					return fmt.Errorf("open full build source stream: %w", err)
				}
				if params.NeedTotal {
					sourceTotal, err = stream.ReadTotal(readCtx)
					if err != nil {
						return fmt.Errorf("count full build source rows: %w", err)
					}
				}
			} else {
				result, err = tableConnector.ExecuteQuery(ctx, resource, params)
			}
		}
		if stream != nil {
			page, readErr := stream.ReadPage(readCtx, batchSize)
			if readErr != nil {
				return fmt.Errorf("read full build source page: %w", readErr)
			}
			result = &interfaces.ResourceDataQueryResult{Entries: page.Entries}
			if firstQuery {
				if sourceTotal == nil {
					sourceTotal = page.TotalCount
				}
				result.TotalCount = sourceTotal
			}
			hasMore = page.HasMore
		}
		if err != nil {
			return fmt.Errorf("execute query failed: %w", err)
		}

		readRows := len(result.Entries)
		if firstQuery {
			firstQuery = false
			if result.TotalCount != nil && (readResourceData || *result.TotalCount > 0 || readRows > 0) {
				totalCount := *result.TotalCount
				// 从已提交 checkpoint 恢复时，连接器返回的只有剩余范围；
				// SyncedCount 则在同一任务生命周期内持续累计。全量任务未 reset
				// 重启时同样会恢复 checkpoint，因此不能只按任务类型判断。
				if len(lastBatchKeyValues) > 0 {
					totalCount += syncedCount
				}
				if _, err := bbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID,
					interfaces.BuildTaskProgress{TotalCount: &totalCount}, runningOrStoppingStatuses); err != nil {
					return fmt.Errorf("set build task total count: %w", err)
				}
			}
		}

		if readRows > 0 {
			indexDocuments := make(map[string]map[string]any, readRows)
			for i, row := range result.Entries {
				doc, err := local_index.EncodeDecimalDocument(validationResource, row, effectiveCursorFields...)
				if err != nil {
					return fmt.Errorf("encode build row %d: %w", i+1, err)
				}
				if !readResourceData && i == readRows-1 {
					lastBatchKeyValues, err = extractKeyValues(effectiveCursorFields, doc)
					if err != nil {
						return fmt.Errorf("extract cursor key values: %w", err)
					}
				}
				keyValues, err := extractKeyValues(primaryKeyFields, doc)
				if err != nil {
					return err
				}
				if resource.Category == interfaces.ResourceCategoryAPI {
					if err := normalizeAPIPrimaryKeys(keyValues, doc, fieldMap); err != nil {
						return err
					}
				}
				canonicalizeTemporalKeys(keyValues, resource.SchemaDefinition, nil)
				docID, err := generateDocumentID(keyValues)
				if err != nil {
					return err
				}
				if scan != nil {
					if _, exists := scan.seen[docID]; exists {
						return fmt.Errorf("build document ID: duplicate primary key values %q", docID)
					}
					scan.seen[docID] = struct{}{}
				} else if _, exists := indexDocuments[docID]; exists {
					return fmt.Errorf("build document ID: duplicate primary key values %q", docID)
				}
				if err := normalizeBatchBuildDocument(doc, resource, wallClockTypes); err != nil {
					return fmt.Errorf("build document %q: %w", docID, err)
				}
				indexDocuments[docID] = doc
			}

			if hasEmbedding {
				if err := pipeline.enrich(ctx, indexDocuments, embeddingConfig); err != nil {
					return fmt.Errorf("vectorize batch: %w", err)
				}
			}
			logger.Infof("Indexing batch task %s: source rows=%d, vector fields=%s", buildTaskInfo.ID,
				readRows, formatEmbeddingFields(embeddingConfig))
			err = indexBuildDocuments(ctx, bbw.lim, indexName, indexDocuments)
			if err != nil {
				return fmt.Errorf("index documents failed: %w", err)
			}

			syncedCount += int64(readRows)
			progress := interfaces.BuildTaskProgress{SyncedCount: &syncedCount}
			var syncedMarkStr string
			if !readResourceData {
				syncedMarkStr, err = sync_checkpoint.EncodeBatch(lastBatchKeyValues)
				if err != nil {
					return fmt.Errorf("encode synced mark: %w", err)
				}
				progress.SyncedMark = &syncedMarkStr
			}
			if isIncremental {
				if err := bbw.commitIncrementalProgress(ctx, resource, buildTaskInfo,
					indexName, lastSyncedMark, syncedMarkStr, progress); err != nil {
					return fmt.Errorf("commit incremental progress: %w", err)
				}
			} else {
				if _, err := bbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses); err != nil {
					return fmt.Errorf("update build task status failed: %w", err)
				}
			}
			lastSyncedMark = syncedMarkStr
		}

		if !hasMore || (scan == nil && stream == nil && readRows < batchSize) {
			break
		}
	}

	if stream != nil {
		closeErr := stream.Close()
		stream = nil
		if closeErr != nil {
			return fmt.Errorf("close full build source stream: %w", closeErr)
		}
	}

	if readResourceData {
		// 读取结束后用实际写入行数替换进度估计。
		if _, err := bbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID,
			interfaces.BuildTaskProgress{TotalCount: &syncedCount}, runningOrStoppingStatuses); err != nil {
			return fmt.Errorf("set completed build row count: %w", err)
		}
	} else if !isIncremental && lastSyncedMark == "" {
		var err error
		lastSyncedMark, err = sync_checkpoint.EncodeBatch(nil)
		if err != nil {
			return fmt.Errorf("encode empty synced mark: %w", err)
		}
		zero := int64(0)
		progress := interfaces.BuildTaskProgress{
			TotalCount:  &zero,
			SyncedCount: &zero,
			SyncedMark:  &lastSyncedMark,
		}
		if _, err := bbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses); err != nil {
			return fmt.Errorf("update empty build task progress: %w", err)
		}
	}
	if isIncremental {
		if err := bbw.completeInPlaceBuildTask(ctx, buildTaskInfo.ID); err != nil {
			return fmt.Errorf("complete incremental build task: %w", err)
		}
		return nil
	} else {
		if err := bbw.completeFullBuildTask(ctx, resource, buildTaskInfo, indexName, lastSyncedMark); err != nil {
			return fmt.Errorf("complete build task: %w", err)
		}
	}
	return nil
}

func (bbw *batchBuildWorker) reconcileKeys(ctx context.Context, catalog *interfaces.Catalog,
	resource *interfaces.Resource, task *interfaces.BuildTask) error {
	keys, err := build_task.ValidateKeys(resource, task.Keys)
	if err != nil {
		return err
	}
	fieldMap := buildKeyFilterSchema(resource.SchemaDefinition, resource.IndexConfig.PrimaryKeyFields)
	params, requested, err := buildKeyReadParams(ctx, resource, keys, fieldMap)
	if err != nil {
		return err
	}
	indexName := task.IndexName
	if err := requireManagedLocalIndex(ctx, bbw.lim, indexName); err != nil {
		return errors.New("published index is unavailable; run a full build")
	}
	zero := int64(0)
	total := int64(len(keys))
	progress := interfaces.BuildTaskProgress{TotalCount: &total, SyncedCount: &zero}
	updated, err := bbw.bts.InternalSetProgress(ctx, nil, task.ID, progress, runningOrStoppingStatuses)
	if err != nil {
		return errors.New("could not record keys build progress")
	}
	if !updated {
		return nil
	}

	rows, wallClockTypes, err := bbw.readKeyRows(ctx, catalog, resource, params, len(keys))
	if err != nil {
		return err
	}
	documents, missing, err := prepareKeyIndexChanges(resource, requested, rows, wallClockTypes)
	if err != nil {
		return err
	}
	embedding := buildTaskEmbeddingConfig(task)
	if len(documents) > 0 && len(embedding) > 0 {
		pipeline := &embeddingPipeline{mfs: bbw.mfs}
		if err := pipeline.enrich(ctx, documents, embedding); err != nil {
			return errors.New("could not generate vectors for keys build")
		}
	}

	if bbw.isStopping() {
		return ErrWorkerManagerStopping
	}
	current, err := bbw.rs.InternalGetByID(ctx, nil, resource.ID)
	if err != nil {
		return errors.New("could not recheck the published index")
	}
	if !resourcelogic.HasWritableLocalIndex(current) || !current.Enabled || current.LocalIndexName != indexName ||
		validateBuildTaskResourceFingerprint(current, task) != nil {
		return errors.New("published index or resource configuration changed during keys build")
	}
	status, err := bbw.bts.InternalGetStatusByID(ctx, task.ID)
	if err != nil {
		return errors.New("could not recheck keys task status")
	}
	if status == interfaces.BuildTaskStatusStopping {
		_, err = bbw.bts.InternalMarkStopped(ctx, nil, task.ID, []string{interfaces.BuildTaskStatusStopping})
		return err
	}
	if status != interfaces.BuildTaskStatusRunning {
		return nil
	}

	if len(documents) > 0 {
		if err := indexBuildDocuments(ctx, bbw.lim, indexName, documents); err != nil {
			return errors.New("could not write all found keys to the published index")
		}
	}
	if len(missing) > 0 {
		if err := bbw.lim.DeleteDocuments(ctx, indexName, missing); err != nil {
			return errors.New("could not delete all absent keys from the published index")
		}
	}
	// The managed OpenSearch bulk write and delete paths refresh before returning.
	progress = interfaces.BuildTaskProgress{SyncedCount: &total}
	if _, err := bbw.bts.InternalSetProgress(ctx, nil, task.ID, progress, runningOrStoppingStatuses); err != nil {
		return errors.New("could not record keys build completion")
	}
	return bbw.completeInPlaceBuildTask(ctx, task.ID)
}

func (bbw *batchBuildWorker) readKeyRows(ctx context.Context, catalog *interfaces.Catalog, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, limit int) ([]map[string]any, func(string) bool, error) {
	connector, err := bbw.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return nil, nil, errors.New("could not initialize the source connector")
	}
	defer func() { _ = connector.Close(ctx) }()

	source, ok := connector.(interfaces.TableReadSessionConnector)
	tableConnector, isTable := connector.(interfaces.TableConnector)
	if !ok || !isTable {
		return nil, nil, errors.New("source connector does not support table read sessions")
	}
	if err := connector.Connect(ctx); err != nil {
		return nil, nil, errors.New("could not connect to the source")
	}
	readCtx := context.WithoutCancel(ctx)
	session, err := source.OpenTableRead(readCtx, resource, params)
	if err != nil {
		return nil, nil, errors.New("could not open a source key read session")
	}
	page, readErr := session.ReadPage(readCtx, limit)
	closeErr := session.Close()
	if readErr != nil || closeErr != nil || page == nil || page.HasMore || len(page.Entries) > limit {
		return nil, nil, errors.New("could not complete the source key read")
	}
	return page.Entries, tableConnector.IsWallClockType, nil
}

func buildKeyReadParams(ctx context.Context, resource *interfaces.Resource,
	keys []map[string]any, fieldMap map[string]*interfaces.Property) (*interfaces.ResourceDataQueryParams, map[string]struct{}, error) {
	fields := resource.IndexConfig.PrimaryKeyFields
	branches := make([]*interfaces.FilterCondCfg, 0, len(keys))
	requested := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		tuple, err := extractKeyValues(fields, key)
		if err != nil {
			return nil, nil, err
		}
		canonicalizeTemporalKeys(tuple, resource.SchemaDefinition, nil)
		id, err := generateDocumentID(tuple)
		if err != nil {
			return nil, nil, err
		}
		requested[id] = struct{}{}
		conditions := make([]*interfaces.FilterCondCfg, 0, len(tuple))
		for _, value := range tuple {
			conditions = append(conditions, &interfaces.FilterCondCfg{
				Field: value.Key, Operation: filter_condition.OperationEqual, Value: value.Value,
				ValueFrom: interfaces.ValueFrom_Const,
			})
		}
		branches = append(branches, combineKeyConditions("and", conditions))
	}
	filter := combineKeyConditions("or", branches)
	actual, err := filter_condition.NewFilterCondition(ctx, filter, fieldMap)
	if err != nil {
		return nil, nil, errors.New("could not construct a source primary key lookup")
	}
	return &interfaces.ResourceDataQueryParams{
		OutputFields:  buildIndexableFieldNames(resource.SchemaDefinition),
		FilterCondCfg: filter, ActualFilterCond: actual,
	}, requested, nil
}

func combineKeyConditions(operation string, conditions []*interfaces.FilterCondCfg) *interfaces.FilterCondCfg {
	if len(conditions) == 1 {
		return conditions[0]
	}
	return &interfaces.FilterCondCfg{Operation: operation, SubConds: conditions}
}

func prepareKeyIndexChanges(resource *interfaces.Resource, requested map[string]struct{}, rows []map[string]any,
	wallClockTypes func(string) bool) (map[string]map[string]any, []string, error) {
	columns, err := local_index.TableColumnMetadata(resource)
	if err != nil {
		return nil, nil, errors.New("could not read source column metadata")
	}
	schema, err := local_index.DecimalIndexSchema(resource.SchemaDefinition, columns)
	if err != nil {
		return nil, nil, errors.New("could not prepare the index schema")
	}
	validationResource := &interfaces.Resource{SchemaDefinition: schema}
	primaryKeyFields := resource.IndexConfig.PrimaryKeyFields
	documents := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		document, err := local_index.EncodeDecimalDocument(validationResource, row, primaryKeyFields...)
		if err != nil {
			return nil, nil, fmt.Errorf("could not encode a source row for the local index: %w", err)
		}
		tuple, err := extractKeyValues(primaryKeyFields, document)
		if err != nil {
			return nil, nil, errors.New("source row is missing its primary key")
		}
		canonicalizeTemporalKeys(tuple, resource.SchemaDefinition, nil)
		id, err := generateDocumentID(tuple)
		if err != nil {
			return nil, nil, errors.New("could not encode source primary key")
		}
		if _, found := requested[id]; !found {
			// SQL collation can deem two different strings equal. Never delete the
			// requested ID when the result actually has a different identity.
			return nil, nil, errors.New("source returned a row whose primary key does not exactly match the request")
		}
		if _, duplicate := documents[id]; duplicate {
			return nil, nil, errors.New("source returned multiple rows with the same primary key")
		}
		if err := normalizeBuildDocumentFields(document, resource.SchemaDefinition, nil); err != nil {
			return nil, nil, errors.New("could not encode a source row for the local index")
		}
		if err := anchorWallClockDatetimes(document, resource.SchemaDefinition, wallClockTypes); err != nil {
			return nil, nil, errors.New("could not encode a source row for the local index")
		}
		documents[id] = document
	}

	var missing []string
	for id := range requested {
		if _, found := documents[id]; !found {
			missing = append(missing, id)
		}
	}
	slices.Sort(missing)
	return documents, missing, nil
}

func normalizeAPIPrimaryKeys(keys []interfaces.KeyValue, document map[string]any, fields map[string]*interfaces.Property) error {
	for i, key := range keys {
		value, err := interfaces.NormalizeIndexKeyValue(key.Value, fields[key.Key].Type)
		if err != nil {
			return fmt.Errorf("normalize build key field %q: %w", key.Key, err)
		}
		keys[i].Value = value
		document[key.Key] = value
	}
	return nil
}

// normalizeBatchBuildDocument 规范批量构建文档；wallClockTypes 由表连接器提供，用于识别无时区日期时间列。
func normalizeBatchBuildDocument(document map[string]any, resource *interfaces.Resource, wallClockTypes func(string) bool) error {
	if resource.Category == interfaces.ResourceCategoryAPI {
		// HTTP 已解码 JSON 标量，不能将业务字符串当作 SQL 返回的原始 JSON 文本二次解析。
		for _, prop := range resource.SchemaDefinition {
			value := document[prop.Name]
			if value == nil {
				continue
			}
			switch prop.Type {
			case interfaces.DataType_Date, interfaces.DataType_Time:
				document[prop.Name] = normalizeBuildTemporalValue(prop.Type, value, "")
			case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
				millis, isMillis := common.NumberAsInt64(value)
				if text, ok := value.(string); ok {
					var err error
					millis, err = strconv.ParseInt(text, 10, 64)
					isMillis = err == nil
				}
				var instant time.Time
				if isMillis {
					instant = time.UnixMilli(millis)
				} else {
					parsed, err := filter_condition.ParseTemporalValue(interfaces.DataType_Datetime, value)
					if err != nil {
						return fmt.Errorf("invalid API datetime field %q: %w", prop.Name, err)
					}
					instant = parsed.(time.Time)
				}
				instant = instant.UTC()
				if instant.Year() < 0 || instant.Year() > 9999 {
					// 超出 RFC3339 年份范围的值使用索引同样支持的毫秒时间戳。
					document[prop.Name] = instant.UnixMilli()
				} else {
					document[prop.Name] = instant.Format(time.RFC3339Nano)
				}
			}
		}
		return nil
	}
	if err := normalizeBuildDocumentFields(document, resource.SchemaDefinition, nil); err != nil {
		return err
	}
	return anchorWallClockDatetimes(document, resource.SchemaDefinition, wallClockTypes)
}

func formatEmbeddingFields(config map[string]*interfaces.SmallModel) string {
	if len(config) == 0 {
		return "none"
	}
	fields := make([]string, 0, len(config))
	for field, model := range config {
		dimension := 0
		if model != nil {
			dimension = model.EmbeddingDim
		}
		fields = append(fields, fmt.Sprintf("%s(%d)", field, dimension))
	}
	sort.Strings(fields)
	return strings.Join(fields, ",")
}
