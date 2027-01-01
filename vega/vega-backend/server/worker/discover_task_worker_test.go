// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

func TestDiscoverTaskWorkerSkipsCancelledTask(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts}
	dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
		ID: "task-1", Status: interfaces.DiscoverTaskStatusCancelled,
	}, nil)
	require.NoError(t, worker.Run(context.Background(), "task-1"))
}

func TestDiscoverTaskWorkerUpdateProgress(t *testing.T) {
	t.Run("updates running task progress", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dts := vmock.NewMockDiscoverTaskService(ctrl)
		worker := &DiscoverTaskWorker{dts: dts}
		dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task-1", 70, "resources reconciled").Return(true, nil)

		require.NoError(t, worker.updateProgress(context.Background(), "task-1", 70, "resources reconciled"))
	})

	t.Run("rejects an unchanged task", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dts := vmock.NewMockDiscoverTaskService(ctrl)
		worker := &DiscoverTaskWorker{dts: dts}
		dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task-1", 70, "resources reconciled").Return(false, nil)

		require.ErrorContains(t, worker.updateProgress(context.Background(), "task-1", 70, "resources reconciled"), "was not updated")
	})
}

func TestDiscoverTaskWorkerCreateAndConnectConnector(t *testing.T) {
	t.Run("closes the connector when connecting fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		connector := vmock.NewMockConnector(ctrl)
		factory := vmock.NewMockConnectorFactory(ctrl)
		worker := &DiscoverTaskWorker{cf: factory}
		catalog := &interfaces.Catalog{ConnectorType: "mariadb"}

		factory.EXPECT().CreateConnectorInstance(gomock.Any(), catalog.ConnectorType, catalog.ConnectorCfg).
			Return(connector, nil)
		connector.EXPECT().Connect(gomock.Any()).Return(errors.New("connection refused"))
		connector.EXPECT().Close(gomock.Any()).Return(nil)

		result, err := worker.createAndConnectConnector(context.Background(), catalog)

		assert.Nil(t, result)
		assert.ErrorContains(t, err, "failed to connect: connection refused")
	})
}

func TestDiscoverTaskWorkerCancelsTaskWhenCatalogWasDeleted(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts, cs: cs}
	dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
		ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusPending,
	}, nil)
	dts.EXPECT().InternalMarkRunning(gomock.Any(), "task-1").Return(true, nil)
	cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).
		Return(nil, &httperrors.HTTPError{HTTPCode: http.StatusNotFound})
	dts.EXPECT().InternalMarkCancelled(gomock.Any(), "task-1", "catalog deleted").Return(true, nil)

	require.NoError(t, worker.Run(context.Background(), "task-1"))
}

func TestDiscoverTaskWorkerFailsTaskWhenCatalogIsDisabled(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts, cs: cs}
	dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
		ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusPending,
	}, nil)
	dts.EXPECT().InternalMarkRunning(gomock.Any(), "task-1").Return(true, nil)
	cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).
		Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: false}, nil)
	dts.EXPECT().InternalMarkFailed(gomock.Any(), "task-1", "catalog is disabled").Return(true, nil)

	require.NoError(t, worker.Run(context.Background(), "task-1"))
}

func TestDiscoverTaskWorkerMarksTaskFailedWhenCatalogLookupFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts, cs: cs}
	gomock.InOrder(
		dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
			ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusPending,
		}, nil),
		dts.EXPECT().InternalMarkRunning(gomock.Any(), "task-1").Return(true, nil),
		cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", true).
			Return(nil, errors.New("temporary database error")),
		dts.EXPECT().InternalMarkFailed(gomock.Any(), "task-1", "temporary database error").
			Return(true, nil),
	)

	err := worker.Run(context.Background(), "task-1")

	require.ErrorContains(t, err, "temporary database error")
}

func TestDiscoverTaskWorkerStopsWhenRunningTransitionMisses(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts}
	dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
		ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusPending,
	}, nil)
	dts.EXPECT().InternalMarkRunning(gomock.Any(), "task-1").
		Return(false, nil)

	require.NoError(t, worker.Run(context.Background(), "task-1"))
}

func TestDiscoverTaskWorkerKeepsPendingTaskWhenClaimFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts}
	dts.EXPECT().InternalGetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
		ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusPending,
	}, nil)
	dts.EXPECT().InternalMarkRunning(gomock.Any(), "task-1").
		Return(false, errors.New("temporary database error"))

	err := worker.Run(context.Background(), "task-1")

	require.ErrorContains(t, err, "temporary database error")
}

func TestDiscoverTaskWorkerRecoversInterruptedTasks(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts, queueSize: 2}

	firstList := dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
			assert.Equal(t, []string{interfaces.DiscoverTaskStatusRunning}, params.Statuses)
			assert.Equal(t, 2, params.Limit)
			assert.Equal(t, interfaces.DiscoverTaskSortCreateTime, params.Sort)
			assert.Equal(t, interfaces.ASC_DIRECTION, params.Direction)
			return []*interfaces.DiscoverTaskSummary{{ID: "task-1"}}, nil
		})
	markFailed := dts.EXPECT().InternalMarkFailed(gomock.Any(), "task-1",
		"discover task interrupted by service restart").Return(true, nil).After(firstList)
	dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(
		[]*interfaces.DiscoverTaskSummary{}, nil).After(markFailed)

	require.NoError(t, worker.recoverInterruptedTasks(context.Background()))
}

func TestDiscoverTaskWorkerRecoveryReturnsUpdateError(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{dts: dts, queueSize: 1}
	dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(
		[]*interfaces.DiscoverTaskSummary{{ID: "task-1"}}, nil)
	dts.EXPECT().InternalMarkFailed(gomock.Any(), "task-1",
		"discover task interrupted by service restart").Return(false, errors.New("database unavailable"))

	err := worker.recoverInterruptedTasks(context.Background())

	require.ErrorContains(t, err, "database unavailable")
}

func TestDiscoverTaskWorkerFillQueueRefillsEmptyQueue(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{
		dts:              dts,
		queue:            make(chan discoverTaskQueueItem, 2),
		activeTaskIDs:    make(map[string]struct{}),
		activeCatalogIDs: make(map[string]struct{}),
	}
	dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
			assert.Equal(t, 2, params.Limit)
			assert.Equal(t, []string{interfaces.DiscoverTaskStatusPending}, params.Statuses)
			assert.Equal(t, interfaces.DiscoverTaskSortQueuePriority, params.Sort)
			assert.Equal(t, interfaces.DESC_DIRECTION, params.Direction)
			return []*interfaces.DiscoverTaskSummary{{ID: "task-1"}}, nil
		})

	worker.stopCh = make(chan struct{})
	worker.fillQueue(context.Background())

	assert.Len(t, worker.queue, 1)
	assert.Contains(t, worker.activeTaskIDs, "task-1")
}

func TestDiscoverTaskWorkerFillQueueSkipsDatabaseWhenQueueIsNotEmpty(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{
		dts:              dts,
		queue:            make(chan discoverTaskQueueItem, 2),
		activeTaskIDs:    make(map[string]struct{}),
		activeCatalogIDs: make(map[string]struct{}),
	}
	worker.queue <- discoverTaskQueueItem{taskID: "already-queued"}

	worker.stopCh = make(chan struct{})
	worker.fillQueue(context.Background())
}

func TestDiscoverTaskWorkerReservesOneTaskPerCatalog(t *testing.T) {
	worker := &DiscoverTaskWorker{
		activeTaskIDs:    make(map[string]struct{}),
		activeCatalogIDs: make(map[string]struct{}),
	}

	assert.True(t, worker.reserveTask(discoverTaskQueueItem{taskID: "task-1", catalogID: "catalog-1"}))
	assert.False(t, worker.reserveTask(discoverTaskQueueItem{taskID: "task-2", catalogID: "catalog-1"}))
	assert.True(t, worker.reserveTask(discoverTaskQueueItem{taskID: "task-3", catalogID: "catalog-2"}))

	worker.releaseTask(discoverTaskQueueItem{taskID: "task-1", catalogID: "catalog-1"})
	assert.True(t, worker.reserveTask(discoverTaskQueueItem{taskID: "task-2", catalogID: "catalog-1"}))
}

func TestDiscoverTaskWorkerFillQueueSkipsActiveCatalogAndContinuesPaging(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	worker := &DiscoverTaskWorker{
		dts:              dts,
		queue:            make(chan discoverTaskQueueItem, 2),
		activeTaskIDs:    make(map[string]struct{}),
		activeCatalogIDs: make(map[string]struct{}),
		stopCh:           make(chan struct{}),
	}

	firstPage := dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
			assert.Equal(t, 0, params.Offset)
			return []*interfaces.DiscoverTaskSummary{
				{ID: "task-1", CatalogID: "catalog-1"},
				{ID: "task-2", CatalogID: "catalog-1"},
			}, nil
		})
	dts.EXPECT().InternalList(gomock.Any(), gomock.Any()).After(firstPage).DoAndReturn(
		func(_ context.Context, params interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTaskSummary, error) {
			assert.Equal(t, 2, params.Offset)
			return []*interfaces.DiscoverTaskSummary{{ID: "task-3", CatalogID: "catalog-2"}}, nil
		})

	worker.fillQueue(context.Background())
	assert.Equal(t, "task-1", (<-worker.queue).taskID)
	assert.Equal(t, "task-3", (<-worker.queue).taskID)
}

func TestDiscoverTaskWorkerRecoversTaskPanic(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	taskService := vmock.NewMockDiscoverTaskService(ctrl)
	stopCh := make(chan struct{})
	worker := &DiscoverTaskWorker{
		dts: taskService,
		queue: func() chan discoverTaskQueueItem {
			queue := make(chan discoverTaskQueueItem, 2)
			queue <- discoverTaskQueueItem{taskID: "task-1", catalogID: "catalog-1"}
			queue <- discoverTaskQueueItem{taskID: "task-2", catalogID: "catalog-2"}
			return queue
		}(),
		activeTaskIDs:    map[string]struct{}{"task-1": {}, "task-2": {}},
		activeCatalogIDs: map[string]struct{}{"catalog-1": {}, "catalog-2": {}},
		stopCh:           stopCh,
	}
	taskService.EXPECT().InternalGetByID(gomock.Any(), "task-1").DoAndReturn(
		func(context.Context, string) (*interfaces.DiscoverTask, error) {
			panic("unexpected connector panic")
		},
	)
	taskService.EXPECT().
		InternalMarkFailed(gomock.Any(), "task-1", "discover task panicked: unexpected connector panic").
		Return(true, nil)
	taskService.EXPECT().InternalGetByID(gomock.Any(), "task-2").Return(&interfaces.DiscoverTask{
		ID: "task-2", Status: interfaces.DiscoverTaskStatusFailed,
	}, nil)
	dispatchCount := 0
	taskService.EXPECT().RequestDispatch().Times(2).Do(func() {
		dispatchCount++
		if dispatchCount == 2 {
			close(stopCh)
		}
	})
	done := make(chan struct{})

	go func() {
		defer close(done)
		worker.runQueuedTasks(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("discover task worker did not continue after panic")
	}
	assert.NotContains(t, worker.activeTaskIDs, "task-1", "panic must not leak active task state")
	assert.NotContains(t, worker.activeTaskIDs, "task-2", "worker must continue and release active task state")
}

func TestDiscoverTaskWorkerDoesNotStartQueuedTaskAfterCancellation(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	worker := &DiscoverTaskWorker{
		dts:   vmock.NewMockDiscoverTaskService(ctrl),
		queue: make(chan discoverTaskQueueItem, 1),
	}
	worker.queue <- discoverTaskQueueItem{taskID: "pending-task"}
	stopCh := make(chan struct{})
	worker.stopped.Store(true)
	close(stopCh)
	worker.stopCh = stopCh

	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.runQueuedTasks(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled worker did not exit")
	}
}

func TestUpdateDiscoverResultForEnrichStatus(t *testing.T) {
	t.Run("increments status counters", func(t *testing.T) {
		result := &interfaces.DiscoverResult{}

		updateDiscoverResultForEnrichStatus(result, interfaces.DiscoverStatusUnchanged)
		updateDiscoverResultForEnrichStatus(result, interfaces.DiscoverStatusUpdated)
		updateDiscoverResultForEnrichStatus(result, interfaces.DiscoverStatusError)

		assert.Equal(t, 1, result.UnchangedCount)
		assert.Equal(t, 1, result.UpdatedCount)
		assert.Equal(t, 1, result.FailedCount)
	})
}

func TestSourceSnapshotHashIgnoresDerivedAndUserEditableFields(t *testing.T) {
	t.Run("ignores derived and user editable fields", func(t *testing.T) {
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				Description: "user text",
				Tags:        []string{"a"},
				Name:        "users",
			},
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: "int", Description: "derived"}},
			SourceMetadata:   map[string]any{"original_name": "users"},
		}
		before := sourceSnapshotHash(resource)

		resource.Description = "edited by user"
		resource.Tags = []string{"b"}
		resource.Name = "display name"
		resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "name", Type: "string"})

		assert.Equal(t, before, sourceSnapshotHash(resource))
	})
}

func TestSourceSnapshotHashChangesForSourceMetadata(t *testing.T) {
	t.Run("changes for source metadata", func(t *testing.T) {
		resource := &interfaces.Resource{
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: "int"}},
			SourceMetadata:   map[string]any{"original_name": "users", "columns": []interfaces.TableColumnMeta{{Name: "id", Type: "int"}}},
		}
		before := sourceSnapshotHash(resource)

		resource.SourceMetadata["columns"] = []interfaces.TableColumnMeta{{Name: "id", Type: "int"}, {Name: "name", Type: "varchar"}}

		assert.NotEqual(t, before, sourceSnapshotHash(resource))
	})
}

type testTableCounter struct {
	interfaces.TableConnector
	count func(context.Context, string) (int64, error)
}

func (c *testTableCounter) CountRows(ctx context.Context, sourceIdentifier string) (int64, error) {
	return c.count(ctx, sourceIdentifier)
}
func TestDiscoverTaskWorkerCountResources(t *testing.T) {
	for _, scenario := range []string{"mixed", "failed", "empty", "single unsupported", "all skipped", "earlier deadline", "single view", "cancelled", "connector unsupported", "single connector unsupported"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			base := vmock.NewMockTableConnector(ctrl)
			dts := vmock.NewMockDiscoverTaskService(ctrl)
			dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task", gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
			worker := &DiscoverTaskWorker{rs: rs, cf: cf, dts: dts}
			task := &interfaces.DiscoverTask{ID: "task", CatalogID: "cat", Creator: interfaces.AccountInfo{ID: "user"}, Strategy: interfaces.DiscoverStrategyCountOnly, DiscoverActions: &interfaces.DiscoverActions{Count: true}}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, ConnectorType: "test", Type: interfaces.CatalogTypePhysical}
			resources := []*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "ok"}, CatalogID: "cat", Category: interfaces.ResourceCategoryTable, SourceIdentifier: "app.orders"}, {EntityMetadata: interfaces.EntityMetadata{ID: "bad"}, CatalogID: "cat", Category: interfaces.ResourceCategoryTable}, {EntityMetadata: interfaces.EntityMetadata{ID: "skip"}, Category: interfaces.ResourceCategoryFileset}}
			if scenario == "mixed" {
				resources[2].Category = interfaces.ResourceCategoryDataset
			}
			ctx := context.Background()
			if scenario == "earlier deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				resources = resources[:1]
			}
			if scenario == "connector unsupported" || scenario == "single connector unsupported" {
				resources = resources[:1]
			}
			if scenario == "empty" {
				resources = nil
			}
			if scenario == "all skipped" {
				resources = resources[2:]
			}
			if scenario == "failed" {
				resources = resources[1:]
			}
			switch scenario {
			case "single unsupported":
				task.ResourceID = "skip"
				resources[2].CatalogID = "cat"
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, "skip").Return(resources[2], nil)
			case "single connector unsupported":
				task.ResourceID = "ok"
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, "ok").Return(resources[0], nil)
			case "single view":
				task.ResourceID = "ok"
				resources = resources[:1]
				resources[0].SourceMetadata = map[string]any{"table_type": interfaces.TableTypeView, "database": "app", "schema": "app", "name": "orders"}
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, "ok").Return(resources[0], nil)
			default:
				rs.EXPECT().InternalGetByCatalogID(gomock.Any(), "cat").Return(resources, nil)
			}
			if scenario != "single unsupported" && scenario != "all skipped" && scenario != "empty" {
				counter := &testTableCounter{TableConnector: base, count: func(queryCtx context.Context, id string) (int64, error) {
					deadline, ok := queryCtx.Deadline()
					require.True(t, ok)
					if scenario == "earlier deadline" {
						parentDeadline, _ := ctx.Deadline()
						require.Equal(t, parentDeadline, deadline)
					} else {
						require.InDelta(t, resourceCountTimeout.Seconds(), time.Until(deadline).Seconds(), 1)
					}
					if scenario == "connector unsupported" || scenario == "single connector unsupported" {
						return 0, interfaces.ErrRowCountUnavailable
					}
					if id == "app.orders" {
						return 0, nil
					}
					return 0, context.DeadlineExceeded
				}}
				cf.EXPECT().CreateConnectorInstance(gomock.Any(), "test", gomock.Any()).Return(counter, nil)
				base.EXPECT().Connect(gomock.Any()).Return(nil)
				base.EXPECT().Close(gomock.Any()).Return(nil)
				if task.ResourceID == "" {
					base.EXPECT().GetCategory().Return(interfaces.ConnectorCategoryTable)
				}
				if scenario == "mixed" || scenario == "earlier deadline" || scenario == "single view" {
					rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resources[0], int64(0), gomock.Any()).DoAndReturn(func(saveCtx context.Context, _ *sql.Tx, _ *interfaces.Resource, _ int64, _ int64) error {
						require.NoError(t, saveCtx.Err())
						return nil
					})
				}
				if scenario == "cancelled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
			}
			var result *interfaces.DiscoverResult
			var err error
			result, err = worker.countResources(ctx, catalog, task)
			if scenario == "cancelled" {
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			if scenario == "single unsupported" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "does not support count_only")
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			switch scenario {
			case "mixed":
				require.Len(t, result.Failures, 1)
				assert.Equal(t, "bad", result.Failures[0].ResourceID)
				assert.Equal(t, "timeout", result.Failures[0].Code)
				require.Equal(t, 1, result.UpdatedCount)
				require.Equal(t, 1, result.FailedCount)
				require.Equal(t, 1, result.SkippedCount)
				require.False(t, result.Failed)
			case "failed":
				require.True(t, result.Failed)
				require.Equal(t, 1, result.FailedCount)
				require.Equal(t, 1, result.SkippedCount)
			case "earlier deadline", "single view":
				require.Equal(t, 1, result.UpdatedCount)
				require.False(t, result.Failed)
			case "all skipped", "connector unsupported":
				require.True(t, result.Failed)
				require.Zero(t, result.FailedCount)
				require.Equal(t, 1, result.SkippedCount)
			case "single connector unsupported":
				require.True(t, result.Failed)
				require.Equal(t, 1, result.FailedCount)
			case "empty":
				require.Zero(t, result.UpdatedCount)
				require.False(t, result.Failed)
			}
		})
	}
}

func TestDiscoverTaskWorkerCountDataset(t *testing.T) {
	for _, catalogType := range []string{interfaces.CatalogTypeLogical, interfaces.CatalogTypePhysical} {
		t.Run(catalogType+" single", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			worker := &DiscoverTaskWorker{rs: rs, cf: cf}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, Type: catalogType}
			dataset := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: "cat", Category: interfaces.ResourceCategoryDataset}
			rs.EXPECT().InternalGetByID(gomock.Any(), nil, dataset.ID).Return(dataset, nil)
			result, err := worker.countResources(context.Background(), catalog, &interfaces.DiscoverTask{
				ResourceID: dataset.ID, Strategy: interfaces.DiscoverStrategyCountOnly,
			})
			assert.Nil(t, result)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "does not support count_only")
		})
		t.Run(catalogType+" catalog", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			dts := vmock.NewMockDiscoverTaskService(ctrl)
			worker := &DiscoverTaskWorker{rs: rs, cf: cf, dts: dts}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, Type: catalogType}
			dataset := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: catalog.ID, Category: interfaces.ResourceCategoryDataset}
			rs.EXPECT().InternalGetByCatalogID(gomock.Any(), catalog.ID).Return([]*interfaces.Resource{dataset}, nil)
			dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task", gomock.Any(), gomock.Any()).Return(true, nil)
			result, err := worker.countResources(context.Background(), catalog, &interfaces.DiscoverTask{ID: "task"})
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, 1, result.SkippedCount)
			assert.Zero(t, result.UpdatedCount)
			assert.Zero(t, result.FailedCount)
			assert.True(t, result.Failed)
		})
	}
}

func TestDiscoverTaskWorkerCountResourcesIndexes(t *testing.T) {
	for _, scenario := range []string{"resource", "catalog", "query failure", "save failure", "cancelled during query"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			connector := vmock.NewMockIndexConnector(ctrl)
			dts := vmock.NewMockDiscoverTaskService(ctrl)
			dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task", gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
			worker := &DiscoverTaskWorker{rs: rs, cf: cf, dts: dts}
			task := &interfaces.DiscoverTask{ID: "task", CatalogID: "cat", Creator: interfaces.AccountInfo{ID: "user"}, DiscoverActions: &interfaces.DiscoverActions{Count: true}}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "opensearch"}
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "index"}, CatalogID: "cat", Category: interfaces.ResourceCategoryIndex, SourceIdentifier: "products"}
			if scenario == "catalog" {
				rs.EXPECT().InternalGetByCatalogID(gomock.Any(), "cat").Return([]*interfaces.Resource{resource, {Category: interfaces.ResourceCategoryFileset}}, nil)
				connector.EXPECT().GetCategory().Return(interfaces.ConnectorCategoryIndex)
			} else {
				task.ResourceID = resource.ID
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
			}
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
			connector.EXPECT().Connect(gomock.Any()).Return(nil)
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			connector.EXPECT().CountRows(gomock.Any(), gomock.Any()).DoAndReturn(func(queryCtx context.Context, index *interfaces.IndexMeta) (int64, error) {
				require.Equal(t, "products", index.Name)
				deadline, ok := queryCtx.Deadline()
				require.True(t, ok)
				require.InDelta(t, resourceCountTimeout.Seconds(), time.Until(deadline).Seconds(), 1)
				if scenario == "cancelled during query" {
					cancel()
					return 0, context.Canceled
				}
				if scenario == "query failure" {
					return 0, context.DeadlineExceeded
				}
				return 0, nil
			})
			if scenario != "query failure" && scenario != "cancelled during query" {
				rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resource, int64(0), gomock.Any()).DoAndReturn(func(saveCtx context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64, timestamp int64) error {
					require.NoError(t, saveCtx.Err())
					require.Equal(t, interfaces.AccountInfo{}, saved.Updater)
					require.Positive(t, timestamp)
					if scenario == "save failure" {
						return errors.New("write failed")
					}
					return nil
				})
			}
			var result *interfaces.DiscoverResult
			var err error
			result, err = worker.countResources(ctx, catalog, task)
			require.NoError(t, err)
			if scenario == "query failure" || scenario == "save failure" || scenario == "cancelled during query" {
				require.Len(t, result.Failures, 1)
				assert.Equal(t, "index", result.Failures[0].ResourceID)
				switch scenario {
				case "save failure":
					assert.Equal(t, "save_failed", result.Failures[0].Code)
				case "query failure":
					assert.Equal(t, "timeout", result.Failures[0].Code)
				default:
					assert.Equal(t, "count_failed", result.Failures[0].Code)
				}

				require.True(t, result.Failed)
				require.Equal(t, 1, result.FailedCount)
				require.Zero(t, result.UpdatedCount)
				require.Zero(t, result.SkippedCount)
			} else {
				require.False(t, result.Failed)
				require.Equal(t, 1, result.UpdatedCount)
				if scenario == "catalog" {
					require.Equal(t, 1, result.SkippedCount)
				}
			}
		})
	}
}

func TestDiscoverTaskWorkerCombinedDiscoveryAndCount(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex} {
		for _, entry := range []string{"resource", "catalog"} {
			for _, scenario := range []string{"success", "count failure", "metadata failure", "cancelled", "create and count", "cleanup and count"} {
				if entry == "resource" && (scenario == "create and count" || scenario == "cleanup and count") {
					continue
				}
				t.Run(category+"/"+entry+"/"+scenario, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					rs := vmock.NewMockResourceService(ctrl)
					cf := vmock.NewMockConnectorFactory(ctrl)
					cs := vmock.NewMockCatalogService(ctrl)
					dts := vmock.NewMockDiscoverTaskService(ctrl)
					dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task", gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
					worker := &DiscoverTaskWorker{rs: rs, cf: cf, cs: cs, dts: dts}
					actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)
					actions.Count = true
					countWithoutRefresh := scenario == "create and count" || scenario == "cleanup and count"
					if countWithoutRefresh {
						actions.Refresh = false
						actions.Create = scenario == "create and count"
						actions.MarkStale = scenario == "cleanup and count"
					}
					task := &interfaces.DiscoverTask{ID: "task", CatalogID: "cat", DiscoverActions: &actions}
					catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "test"}
					oldProperties := map[string]any{"row_count": int64(7), "row_count_time": int64(10)}
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res"}, CatalogID: "cat", Category: category, SourceIdentifier: "orders", Status: interfaces.ResourceStatusActive, UpdateTime: 20, LastDiscoverTime: 10, SourceMetadata: map[string]any{"properties": oldProperties, "database": "", "schema": "public", "name": "orders"}}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if entry == "resource" {
						task.ResourceID = resource.ID
						rs.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
					} else {
						rs.EXPECT().InternalGetByCatalogID(gomock.Any(), catalog.ID).Return([]*interfaces.Resource{resource}, nil)
						cs.EXPECT().UpdateMetadata(gomock.Any(), catalog.ID, gomock.Any()).Return(nil)
					}
					var connector interfaces.Connector
					var metadataCall, countCall *gomock.Call
					metadataErr := error(nil)
					if scenario == "metadata failure" {
						metadataErr = errors.New("metadata failed")
					}
					count := func(queryCtx context.Context) (int64, error) {
						_, ok := queryCtx.Deadline()
						require.True(t, ok)
						if scenario == "cancelled" {
							cancel()
							return 0, context.Canceled
						}
						if scenario == "count failure" {
							return 0, context.DeadlineExceeded
						}
						return 0, nil
					}
					if category == interfaces.ResourceCategoryTable {
						c := vmock.NewMockTableConnector(ctrl)
						connector = c
						table := &interfaces.TableMeta{Schema: "public", Name: "orders", Properties: map[string]any{"estimated_row_count": int64(99)}}
						if entry == "resource" {
							data, err := json.Marshal(resource.SourceMetadata)
							require.NoError(t, err)
							table = &interfaces.TableMeta{}
							require.NoError(t, jsoncodec.Unmarshal(data, table))
						}
						if entry == "resource" {
							if !countWithoutRefresh {
								c.EXPECT().DecodeTableMeta(resource.SourceMetadata).Return(table, nil)
							}
						} else {
							c.EXPECT().GetCategory().Return(interfaces.ConnectorCategoryTable)
							c.EXPECT().ListTables(gomock.Any()).Return([]*interfaces.TableMeta{table}, nil)
							c.EXPECT().BuildSourceIdentifier(table).Return("orders")
						}
						if !countWithoutRefresh {

							metadataCall = c.EXPECT().GetTableMeta(gomock.Any(), table, entry == "resource").DoAndReturn(func(_ context.Context, meta *interfaces.TableMeta, _ bool) error {
								meta.Properties = map[string]any{"estimated_row_count": int64(99)}
								table.Properties = meta.Properties
								return metadataErr
							})
						}
						if scenario != "metadata failure" {
							countCall = c.EXPECT().CountRows(gomock.Any(), resource.SourceIdentifier).DoAndReturn(func(ctx context.Context, _ string) (int64, error) { return count(ctx) })
						}
						c.EXPECT().Connect(ctx).Return(nil)
						c.EXPECT().Close(gomock.Any()).Return(nil)
						if entry == "catalog" {
							c.EXPECT().GetMetadata(gomock.Any()).Return(map[string]any{}, nil)
						}
					} else {
						c := vmock.NewMockIndexConnector(ctrl)
						connector = c
						index := &interfaces.IndexMeta{Name: "orders", Properties: map[string]any{"row_count": int64(99), "row_count_time": int64(100)}}
						if entry == "resource" {
							data, err := json.Marshal(resource.SourceMetadata)
							require.NoError(t, err)
							index = &interfaces.IndexMeta{}
							require.NoError(t, jsoncodec.Unmarshal(data, index))
							c.EXPECT().ListIndexes(gomock.Any()).Return([]*interfaces.IndexMeta{index}, nil)
						} else {
							c.EXPECT().GetCategory().Return(interfaces.ConnectorCategoryIndex)
							c.EXPECT().ListIndexes(gomock.Any()).Return([]*interfaces.IndexMeta{index}, nil)
						}
						if !countWithoutRefresh {
							metadataCall = c.EXPECT().GetIndexMeta(gomock.Any(), index).DoAndReturn(func(_ context.Context, meta *interfaces.IndexMeta) error {
								if metadataErr == nil {
									meta.Properties = map[string]any{"row_count": int64(99), "row_count_time": int64(100)}
									index.Properties = meta.Properties
								}
								return metadataErr
							})
						}
						if scenario != "metadata failure" {
							countCall = c.EXPECT().CountRows(gomock.Any(), index).DoAndReturn(func(ctx context.Context, _ *interfaces.IndexMeta) (int64, error) { return count(ctx) })
						}
						c.EXPECT().Connect(ctx).Return(nil)
						c.EXPECT().Close(gomock.Any()).Return(nil)
						if entry == "catalog" {
							c.EXPECT().GetMetadata(gomock.Any()).Return(map[string]any{}, nil)
						}
					}
					cf.EXPECT().CreateConnectorInstance(gomock.Any(), "test", gomock.Any()).Return(connector, nil)
					if countCall != nil && metadataCall != nil {
						countCall.After(metadataCall)
					}
					if countWithoutRefresh {
						rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resource, int64(0), gomock.Any()).DoAndReturn(func(ctx context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64, _ int64) error {
							require.NoError(t, ctx.Err())
							require.Equal(t, int64(10), saved.LastDiscoverTime)
							return nil
						}).After(countCall)
					}
					if scenario == "success" || scenario == "metadata failure" || (scenario == "count failure" && category == interfaces.ResourceCategoryTable) {
						saveTx := gomock.Nil()
						if scenario == "success" {
							expectDiscoverResourceTransaction(t, true)
							saveTx = gomock.Not(gomock.Nil())
						}
						save := rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), saveTx, resource, int64(20)).DoAndReturn(func(saveCtx context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
							require.NoError(t, saveCtx.Err())
							properties := saved.SourceMetadata["properties"].(map[string]any)
							switch scenario {
							case "success":
								require.NotNil(t, saved.RowCount)
								require.Zero(t, *saved.RowCount)
								require.NotNil(t, saved.RowCountTime)
								require.Equal(t, saved.LastDiscoverTime, *saved.RowCountTime)
								if category == interfaces.ResourceCategoryIndex {
									require.Equal(t, json.Number("99"), properties["row_count"])
									require.Equal(t, json.Number("100"), properties["row_count_time"])
								}
								require.Greater(t, saved.LastDiscoverTime, int64(10))
							case "count failure":
								require.Equal(t, json.Number("99"), properties["estimated_row_count"])
								require.Equal(t, interfaces.DiscoverStatusError, saved.LastDiscoverStatus)
								require.Contains(t, saved.StatusMessage, "count")
								require.Greater(t, saved.LastDiscoverTime, int64(10))
							default:
								require.Equal(t, oldProperties, properties)
								require.Equal(t, int64(10), saved.LastDiscoverTime)
							}
							return nil
						})
						if scenario == "success" {
							rs.EXPECT().InternalUpdateRowCount(gomock.Any(), gomock.Not(gomock.Nil()), resource, int64(0), gomock.Any()).Return(nil).After(save)
						}
						if countCall != nil {
							save.After(countCall)
						} else {
							save.After(metadataCall)
						}
					}
					progress := &discoverTaskReconcileProgress{}
					var result *interfaces.DiscoverResult
					var err error
					if entry == "resource" {
						result, err = worker.discoverResource(ctx, catalog, task, progress)
					} else {
						result, err = worker.discoverCatalog(ctx, catalog, task, progress)
					}
					if scenario == "cancelled" {
						require.ErrorIs(t, err, context.Canceled)
						return
					}
					require.NoError(t, err)
					if scenario == "success" {
						require.Zero(t, result.UpdatedCount)
						require.Equal(t, 1, result.UnchangedCount)
						require.Zero(t, result.FailedCount)
					} else if countWithoutRefresh {
						require.Equal(t, 1, result.UpdatedCount)
						require.Zero(t, result.FailedCount)
					} else {
						require.Equal(t, 1, result.FailedCount)
						require.Zero(t, result.UpdatedCount)
						if scenario == "count failure" && category == interfaces.ResourceCategoryTable {
							require.Greater(t, resource.LastDiscoverTime, int64(10))
							require.Equal(t, json.Number("99"), resource.SourceMetadata["properties"].(map[string]any)["estimated_row_count"])
						} else {
							require.Equal(t, int64(10), resource.LastDiscoverTime)
							require.Equal(t, oldProperties, resource.SourceMetadata["properties"])
						}
					}
				})
			}
		}
	}
}

func TestDiscoverTaskWorkerRunCountOnly(t *testing.T) {
	for _, single := range []bool{false, true} {
		name := "catalog"
		if single {
			name = "resource"
		}
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			dts := vmock.NewMockDiscoverTaskService(ctrl)
			cs := vmock.NewMockCatalogService(ctrl)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			worker := &DiscoverTaskWorker{dts: dts, cs: cs, rs: rs, cf: cf}
			task := &interfaces.DiscoverTask{ID: "task", CatalogID: "cat", Strategy: interfaces.DiscoverStrategyCountOnly, Status: interfaces.DiscoverTaskStatusPending}
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res"}, CatalogID: "cat", Category: interfaces.ResourceCategoryTable, SourceIdentifier: "app.orders", SourceMetadata: map[string]any{"database": "app", "schema": "app", "name": "orders"}}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat"}, Enabled: true, Type: interfaces.CatalogTypePhysical, ConnectorType: "test"}
			if single {
				task.ResourceID = resource.ID
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, resource.ID).Return(resource, nil)
			} else {
				connector.EXPECT().GetCategory().Return(interfaces.ConnectorCategoryTable)
				rs.EXPECT().InternalGetByCatalogID(gomock.Any(), catalog.ID).Return([]*interfaces.Resource{resource}, nil)
			}
			dts.EXPECT().InternalGetByID(gomock.Any(), task.ID).Return(task, nil)
			dts.EXPECT().InternalMarkRunning(gomock.Any(), task.ID).Return(true, nil)
			dts.EXPECT().InternalUpdateProgress(gomock.Any(), task.ID, gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, true).Return(catalog, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), "test", gomock.Any()).Return(connector, nil)
			connector.EXPECT().Connect(gomock.Any()).DoAndReturn(func(connectCtx context.Context) error {
				_, hasDeadline := connectCtx.Deadline()
				require.False(t, hasDeadline, "connecting must not add the count query timeout")
				require.NoError(t, connectCtx.Err())
				return nil
			})
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			connector.EXPECT().CountRows(gomock.Any(), gomock.Any()).Return(int64(42), nil)
			rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resource, int64(42), gomock.Any()).Return(nil)
			dts.EXPECT().InternalMarkCompleted(gomock.Any(), task.ID, gomock.Any()).DoAndReturn(func(_ context.Context, _ string, result *interfaces.DiscoverResult) (bool, error) {
				require.Equal(t, 1, result.UpdatedCount)
				require.Zero(t, result.FailedCount)
				require.False(t, result.Failed)
				return true, nil
			})
			require.NoError(t, worker.Run(context.Background(), task.ID))
		})
	}
}

func TestDiscoverTaskWorkerCountLogicalView(t *testing.T) {
	for _, scenario := range []string{"exact zero", "filtered table", "filtered index", "query failure", "missing total", "nil result", "negative total", "save failure", "catalog", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			lvs := vmock.NewMockLogicalViewService(ctrl)
			previous := resourcelogic.GetLogicalViewService()
			resourcelogic.SetLogicalViewService(lvs)
			t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
			view := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "logical", Category: interfaces.ResourceCategoryLogicalView, UpdateTime: 10,
				LogicalType:           "derived",
				LogicalViewDefinition: json.RawMessage(`{"source_resource_id":"source","filter_condition":{"field":"status","operation":"==","value":"active"}}`),
				SourceMetadata:        map[string]any{"properties": map[string]any{"row_count": int64(99), "row_count_time": int64(20)}},
			}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "logical"}, Type: interfaces.CatalogTypeLogical}
			task := &interfaces.DiscoverTask{ID: "task", ResourceID: "view"}
			worker := &DiscoverTaskWorker{rs: rs}
			if scenario == "catalog" {
				task.ResourceID = ""
				rs.EXPECT().InternalGetByCatalogID(gomock.Any(), "logical").Return([]*interfaces.Resource{view, {Category: interfaces.ResourceCategoryDataset}}, nil)
				dts := vmock.NewMockDiscoverTaskService(ctrl)
				worker.dts = dts
				dts.EXPECT().InternalUpdateProgress(gomock.Any(), "task", gomock.Any(), gomock.Any()).Return(true, nil).Times(2)
			} else {
				rs.EXPECT().InternalGetByID(gomock.Any(), nil, "view").Return(view, nil)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			count := int64(7)
			if scenario == "exact zero" {
				count = 0
			}
			lvs.EXPECT().QueryWithPaging(gomock.Any(), view, gomock.Any(), nil).DoAndReturn(func(queryCtx context.Context, got *interfaces.Resource, params *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				require.Same(t, view, got)
				require.Equal(t, view.LogicalViewDefinition, got.LogicalViewDefinition, "the view service must receive the complete fixed filter")
				require.True(t, params.NeedTotal)
				require.NotNil(t, params.IgnoreLocalIndex)
				require.True(t, *params.IgnoreLocalIndex)
				require.Equal(t, 1, params.Paging.Limit)
				require.Equal(t, interfaces.PagingModeSingle, params.Paging.Mode)
				require.Equal(t, resourceCountTimeout, params.Timeout)
				deadline, ok := queryCtx.Deadline()
				require.True(t, ok)
				require.InDelta(t, resourceCountTimeout.Seconds(), time.Until(deadline).Seconds(), 1)
				switch scenario {
				case "cancelled":
					cancel()
					return nil, context.Canceled
				case "query failure":
					return nil, errors.New("source failed")
				case "nil result":
					return nil, nil //nolint:nilnil // 故意模拟视图服务返回无结果且无错误的异常响应。
				case "missing total":
					return &interfaces.ResourceDataQueryResult{}, nil
				case "negative total":
					return &interfaces.ResourceDataQueryResult{TotalCount: new(int64(-1))}, nil
				}
				return &interfaces.ResourceDataQueryResult{TotalCount: new(count)}, nil
			})
			success := scenario == "exact zero" || scenario == "filtered table" || scenario == "filtered index" || scenario == "catalog"
			if success || scenario == "save failure" {
				rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, view, count, gomock.Any()).DoAndReturn(func(saveCtx context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64, timestamp int64) error {
					require.NoError(t, saveCtx.Err())
					require.Equal(t, int64(10), saved.UpdateTime)
					require.Positive(t, timestamp)
					if scenario == "save failure" {
						return errors.New("write failed")
					}
					return nil
				})
			}
			result, err := worker.countResources(ctx, catalog, task)
			if scenario == "cancelled" {
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			require.NoError(t, err)
			if success {
				require.Equal(t, 1, result.UpdatedCount)
				require.Zero(t, result.FailedCount)
			} else {
				require.Equal(t, 1, result.FailedCount)
				require.Len(t, result.Failures, 1)
				assert.Equal(t, "view", result.Failures[0].ResourceID)
				switch scenario {
				case "save failure":
					assert.Equal(t, "save_failed", result.Failures[0].Code)
				case "query failure":
					assert.Equal(t, "count_failed", result.Failures[0].Code)
				default:
					assert.Equal(t, "invalid_count", result.Failures[0].Code)
				}
				require.Equal(t, int64(99), view.SourceMetadata["properties"].(map[string]any)["row_count"])
			}
			if scenario == "catalog" {
				require.Equal(t, 1, result.SkippedCount)
			}
		})
	}
}

func TestDiscoverTaskWorkerDiscoverResource(t *testing.T) {
	t.Run("legacy table refresh writes current metadata and keeps business fields", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		cf := vmock.NewMockConnectorFactory(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "business name", Description: "business description"}, CatalogID: "c1", Schema: "public", Category: interfaces.ResourceCategoryTable, SourceIdentifier: `"public"."orders"`, SourceMetadata: map[string]any{"schema": "public", "original_name": "public.orders", "original_description": "old comment"}}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(resource, nil)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "postgresql", gomock.Any()).Return(connector, nil)
		connector.EXPECT().Connect(gomock.Any()).Return(nil)
		connector.EXPECT().Close(gomock.Any()).Return(nil)
		connector.EXPECT().DecodeTableMeta(resource.SourceMetadata).Return(&interfaces.TableMeta{Name: "orders", Database: "app", Schema: "public", Description: "old comment"}, nil)
		connector.EXPECT().GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "orders", Database: "app", Schema: "public", Description: "old comment"}, true).DoAndReturn(func(_ context.Context, meta *interfaces.TableMeta, _ bool) error {
			meta.Description = "new comment"
			return nil
		})
		rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
			assert.Equal(t, "business name", saved.Name)
			assert.Equal(t, "business description", saved.Description)
			assert.Equal(t, "orders", saved.SourceMetadata["name"])
			assert.Equal(t, "app", saved.SourceMetadata["database"])
			assert.Equal(t, "new comment", saved.SourceMetadata["description"])
			assert.NotContains(t, saved.SourceMetadata, "original_name")
			assert.NotContains(t, saved.SourceMetadata, "original_description")
			return nil
		})
		result, err := (&DiscoverTaskWorker{rs: rs, cf: cf}).discoverResource(context.Background(), &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}, ConnectorType: "postgresql"}, &interfaces.DiscoverTask{ResourceID: "r1"}, &discoverTaskReconcileProgress{lastProgress: 95})
		require.NoError(t, err)
		assert.Zero(t, result.FailedCount)
	})

	t.Run("restores complete index metadata and refreshes once", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		cf := vmock.NewMockConnectorFactory(ctrl)
		connector := vmock.NewMockIndexConnector(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1", Category: interfaces.ResourceCategoryIndex,
			SourceIdentifier: "orders", SourceMetadata: map[string]any{"original_name": "orders", "creation_time": int64(123), "original_description": "old comment", "mapping_meta": map[string]any{"owner": "search"}}}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(resource, nil)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
		connector.EXPECT().Connect(gomock.Any()).Return(nil)
		connector.EXPECT().Close(gomock.Any()).Return(nil)
		connector.EXPECT().ListIndexes(gomock.Any()).Return([]*interfaces.IndexMeta{{Name: "orders", CreationTime: 456, Properties: map[string]any{"docs.count": "3"}}}, nil)
		connector.EXPECT().GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "orders", CreationTime: 456, Description: "old comment", Properties: map[string]any{"docs.count": "3"}, MappingMeta: map[string]any{"owner": "search"}}).DoAndReturn(func(_ context.Context, index *interfaces.IndexMeta) error {
			index.Description = "new comment"
			index.Properties = map[string]any{"size": int64(9007199254740993)}
			return nil
		}).Times(1)
		rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
			assert.Equal(t, "orders", saved.SourceMetadata["name"])
			assert.Equal(t, json.Number("456"), saved.SourceMetadata["creation_time"])
			assert.Equal(t, "new comment", saved.SourceMetadata["description"])
			assert.Equal(t, json.Number("9007199254740993"), saved.SourceMetadata["properties"].(map[string]any)["size"])
			assert.NotContains(t, saved.SourceMetadata, "original_name")
			return nil
		})
		result, err := (&DiscoverTaskWorker{rs: rs, cf: cf}).discoverResource(context.Background(), &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}, ConnectorType: "opensearch"}, &interfaces.DiscoverTask{ResourceID: "r1"}, &discoverTaskReconcileProgress{lastProgress: 95})
		require.NoError(t, err)
		assert.Zero(t, result.FailedCount)
	})

	for _, scenario := range []string{"index outside current discovery scope", "index list failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			connector := vmock.NewMockIndexConnector(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1", Category: interfaces.ResourceCategoryIndex, SourceIdentifier: "orders", SourceMetadata: map[string]any{"name": "orders"}}
			rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(resource, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
			connector.EXPECT().Connect(gomock.Any()).Return(nil)
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			if scenario == "index list failure" {
				connector.EXPECT().ListIndexes(gomock.Any()).Return(nil, errors.New("list failed"))
			} else {
				connector.EXPECT().ListIndexes(gomock.Any()).Return([]*interfaces.IndexMeta{{Name: "other"}}, nil)
			}
			result, err := (&DiscoverTaskWorker{rs: rs, cf: cf}).discoverResource(context.Background(), &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}, ConnectorType: "opensearch"}, &interfaces.DiscoverTask{ResourceID: "r1"}, &discoverTaskReconcileProgress{lastProgress: 95})
			require.Error(t, err)
			assert.Nil(t, result)
			assert.Equal(t, map[string]any{"name": "orders"}, resource.SourceMetadata)
		})
	}

	for _, tc := range []struct {
		name     string
		metadata map[string]any
		invalid  bool
	}{
		{"complete table metadata", map[string]any{"database": "app", "schema": "sales.eu", "name": "order.items", "description": "source comment", "columns": []interfaces.TableColumnMeta{{Name: "id", Type: "int"}}, "original_name": "sales.eu.order.items"}, false},
		{"missing metadata", nil, true},
		{"invalid name type", map[string]any{"schema": "public", "name": 7}, true},
		{"missing namespace", map[string]any{"name": "orders"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			cf := vmock.NewMockConnectorFactory(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			worker := &DiscoverTaskWorker{rs: rs, cf: cf}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}, ConnectorType: "postgresql"}
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1", Category: interfaces.ResourceCategoryTable, SourceIdentifier: `"sales.eu"."order.items"`, SourceMetadata: tc.metadata}
			rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(resource, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), catalog.ConnectorType, catalog.ConnectorCfg).Return(connector, nil)
			connector.EXPECT().Connect(gomock.Any()).Return(nil)
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			if tc.invalid {
				connector.EXPECT().DecodeTableMeta(tc.metadata).Return(nil, errors.New("invalid table metadata"))
			}
			if !tc.invalid {
				meta := &interfaces.TableMeta{Database: "app", Schema: "sales.eu", Name: "order.items", Description: "source comment", Columns: []interfaces.TableColumnMeta{{Name: "id", Type: "int"}}}
				connector.EXPECT().DecodeTableMeta(tc.metadata).Return(meta, nil)
				connector.EXPECT().GetTableMeta(gomock.Any(), meta, true).DoAndReturn(func(_ context.Context, table *interfaces.TableMeta, _ bool) error {
					table.Description = "new source comment"
					return nil
				})
				connector.EXPECT().MapType("int").Return(interfaces.DataType_Integer)
				rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), gomock.Any(), resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
					assert.Equal(t, "new source comment", updated.SourceMetadata["description"])
					assert.Equal(t, "new source comment", updated.Description)
					assert.NotContains(t, updated.SourceMetadata, "original_description")
					return nil
				})
			}
			result, err := worker.discoverResource(context.Background(), catalog, &interfaces.DiscoverTask{ResourceID: "r1"}, &discoverTaskReconcileProgress{lastProgress: 95})
			if tc.invalid {
				require.Error(t, err)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				assert.Zero(t, result.FailedCount)
			}
		})
	}
}

func TestRecordCountQueryFailure(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"wrapped timeout", "timeout", fmt.Errorf("source query: %w", context.DeadlineExceeded)},
		{"unavailable", "count_unavailable", interfaces.ErrRowCountUnavailable},
		{"invalid", "invalid_count", errInvalidExactCount},
		{"forbidden", "source_read_forbidden", interfaces.NewSourceReadForbiddenError(errors.New("private-value"))},
		{"wrapped memory error", "source_memory_limit", fmt.Errorf("count query: %w", interfaces.NewSourceMemoryLimitError(errors.New("private-value")))},
		{"unknown", "count_failed", errors.New("private-value")},
		{"unclassified source text", "count_failed", errors.New("[MEM_ALLOC_FAILED] private-value")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &interfaces.DiscoverResult{UpdatedCount: 1}
			recordCountQueryFailure(result, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "Orders"}}, tc.err)
			recordCountQueryFailure(result, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r2", Name: "Items"}}, tc.err)
			require.Len(t, result.Failures, 2)
			assert.Equal(t, 2, result.FailedCount)
			assert.Equal(t, 1, result.UpdatedCount)
			assert.Equal(t, "r2", result.Failures[1].ResourceID)
			assert.Equal(t, tc.code, result.Failures[0].Code)
			assert.NotContains(t, result.Failures[0].Message, "private-value")
			assert.NotEmpty(t, result.Failures[0].Message)
		})
	}
}

func TestRecordCountSaveFailure(t *testing.T) {
	result := &interfaces.DiscoverResult{UpdatedCount: 1}
	recordCountSaveFailure(result, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "Orders"}})
	recordCountSaveFailure(result, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r2", Name: "Items"}})
	require.Len(t, result.Failures, 2)
	assert.Equal(t, 2, result.FailedCount)
	assert.Equal(t, 1, result.UpdatedCount)
	assert.Equal(t, "r1", result.Failures[0].ResourceID)
	assert.Equal(t, "Orders", result.Failures[0].ResourceName)
	assert.Equal(t, "r2", result.Failures[1].ResourceID)
	assert.Equal(t, "Items", result.Failures[1].ResourceName)
	for _, failure := range result.Failures {
		assert.Equal(t, "save_failed", failure.Code)
		assert.NotEmpty(t, failure.Message)
	}
}
