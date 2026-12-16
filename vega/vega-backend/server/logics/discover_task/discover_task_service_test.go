// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package discover_task

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func newTestDiscoverTaskService(t *testing.T) (*discoverTaskService, *vmock.MockDiscoverTaskAccess, *vmock.MockUserMgmtService) {
	t.Helper()

	ctrl := gomock.NewController(t)
	dta := vmock.NewMockDiscoverTaskAccess(ctrl)
	ums := vmock.NewMockUserMgmtService(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	cf := vmock.NewMockConnectorFactory(ctrl)
	cf.EXPECT().SupportDiscover("postgresql").Return(true, nil).AnyTimes()
	// 探查任务的授权判在它所属的目录上（#269）；这些用例验的是别的东西，统一放行。
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "postgresql"}, nil).AnyTimes()
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "postgresql"}, nil).AnyTimes()
	cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()

	return &discoverTaskService{
		cs:  cs,
		cf:  cf,
		dta: dta,
		ums: ums,
	}, dta, ums
}

func TestDiscoverTaskServiceCreate(t *testing.T) {
	t.Run("dispatch after persistence", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		service.dispatchCh = make(chan struct{}, discoverTaskDispatchBuffer)
		dta.EXPECT().Create(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.DiscoverTask{})).
			DoAndReturn(func(_ context.Context, task *interfaces.DiscoverTask) error {
				assert.Equal(t, "catalog-1", task.CatalogID)
				assert.Equal(t, interfaces.DiscoverTaskStatusPending, task.Status)
				return nil
			})

		id, err := service.Create(context.Background(), &interfaces.CreateDiscoverTaskRequest{
			CatalogID:   "catalog-1",
			TriggerType: interfaces.DiscoverTaskTriggerManual,
			Strategy:    interfaces.DiscoverStrategyFullSync,
		})

		require.NoError(t, err)
		assert.NotEmpty(t, id)
		select {
		case <-service.DispatchSignal():
		default:
			t.Fatal("expected a dispatch signal after the task was persisted")
		}
	})

	t.Run("count only", func(t *testing.T) {
		for _, tt := range []struct {
			name         string
			category     string
			catalogType  string
			missing      bool
			wrongCatalog bool
			lookupError  bool
			wantStatus   int
		}{
			{name: "logical dataset", category: interfaces.ResourceCategoryDataset, catalogType: interfaces.CatalogTypeLogical, wantStatus: http.StatusBadRequest},
			{name: "physical dataset", category: interfaces.ResourceCategoryDataset, catalogType: interfaces.CatalogTypePhysical, wantStatus: http.StatusBadRequest},
			{name: "fileset", category: interfaces.ResourceCategoryFileset, wantStatus: http.StatusBadRequest},
			{name: "table", category: interfaces.ResourceCategoryTable},
			{name: "index", category: interfaces.ResourceCategoryIndex},
			{name: "logical_view", category: interfaces.ResourceCategoryLogicalView},
			{name: "missing resource", missing: true, wantStatus: http.StatusNotFound},
			{name: "wrong catalog", category: interfaces.ResourceCategoryTable, wrongCatalog: true, wantStatus: http.StatusNotFound},
			{name: "lookup error", lookupError: true},
			{name: "catalog task"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				rs := vmock.NewMockResourceService(ctrl)
				cs := vmock.NewMockCatalogService(ctrl)
				dta := vmock.NewMockDiscoverTaskAccess(ctrl)
				cf := vmock.NewMockConnectorFactory(ctrl)
				cf.EXPECT().SupportDiscover("postgresql").Return(true, nil).AnyTimes()
				service := &discoverTaskService{cs: cs, cf: cf, rs: rs, dta: dta, dispatchCh: make(chan struct{}, discoverTaskDispatchBuffer)}
				cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).
					Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: tt.catalogType, ConnectorType: "postgresql"}, nil)
				req := &interfaces.CreateDiscoverTaskRequest{CatalogID: "catalog-1", ResourceID: "res", Strategy: interfaces.DiscoverStrategyCountOnly}
				lookupErr := errors.New("resource lookup failed")
				if tt.name == "catalog task" {
					req.ResourceID = ""
				} else {
					res := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "res"}, CatalogID: req.CatalogID, Category: tt.category}
					if tt.missing {
						res = nil
					}
					if tt.wrongCatalog {
						res.CatalogID = "other-catalog"
					}
					if tt.lookupError {
						rs.EXPECT().InternalGetByID(gomock.Any(), nil, req.ResourceID).Return(nil, lookupErr)
					} else {
						rs.EXPECT().InternalGetByID(gomock.Any(), nil, req.ResourceID).Return(res, nil)
					}
				}
				if tt.wantStatus == 0 && !tt.lookupError {
					if req.ResourceID != "" {
						dta.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
					}
					dta.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, task *interfaces.DiscoverTask) error {
						assert.Equal(t, req.ResourceID, task.ResourceID)
						assert.Equal(t, interfaces.DiscoverStrategyCountOnly, task.Strategy)
						return nil
					})
				}
				id, err := service.Create(context.Background(), req)
				if tt.wantStatus != 0 || tt.lookupError {
					assert.Empty(t, id)
					assert.Empty(t, service.dispatchCh)
					if tt.lookupError {
						require.ErrorIs(t, err, lookupErr)
						return
					}
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, tt.wantStatus, httpErr.HTTPCode)
					if tt.wantStatus == http.StatusBadRequest {
						assert.Contains(t, httpErr.Error(), "does not support count_only")
					}
					return
				}
				require.NoError(t, err)
				assert.NotEmpty(t, id)
				assert.Len(t, service.dispatchCh, 1)
			})
		}
	})

	t.Run("discovery capability", func(t *testing.T) {
		unknown := errors.New("connector unavailable")
		for _, tt := range []struct {
			name       string
			catalog    *interfaces.Catalog
			supported  bool
			factoryErr error
			allowed    bool
		}{
			{name: "unsupported arbitrary connector", catalog: &interfaces.Catalog{ConnectorType: "custom"}, allowed: true},
			{name: "HTTP API connector", catalog: &interfaces.Catalog{ConnectorType: "http"}, allowed: true},
			{name: "discoverable API connector", catalog: &interfaces.Catalog{ConnectorType: "custom-api"}, supported: true, allowed: true},
			{name: "logical catalog retains existing task support", catalog: &interfaces.Catalog{Type: interfaces.CatalogTypeLogical}, supported: true, allowed: true},
			{name: "unknown connector", catalog: &interfaces.Catalog{ConnectorType: "unknown"}, factoryErr: unknown, allowed: true},
			{name: "missing catalog", allowed: true},
			{name: "permission denied", catalog: &interfaces.Catalog{ConnectorType: "custom"}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				cs := vmock.NewMockCatalogService(ctrl)
				cf := vmock.NewMockConnectorFactory(ctrl)
				dta := vmock.NewMockDiscoverTaskAccess(ctrl)
				service := &discoverTaskService{cs: cs, cf: cf, dta: dta, dispatchCh: make(chan struct{}, discoverTaskDispatchBuffer)}
				cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(tt.allowed, tt.catalog, nil)
				if tt.allowed && tt.catalog != nil && tt.catalog.Type != interfaces.CatalogTypeLogical {
					cf.EXPECT().SupportDiscover(tt.catalog.ConnectorType).Return(tt.supported, tt.factoryErr)
				}
				if tt.allowed && tt.supported {
					dta.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
				}
				id, err := service.Create(context.Background(), &interfaces.CreateDiscoverTaskRequest{CatalogID: "catalog"})
				if tt.allowed && tt.supported {
					require.NoError(t, err)
					assert.NotEmpty(t, id)
					assert.Len(t, service.dispatchCh, 1)
					return
				}
				require.Error(t, err)
				assert.Empty(t, id)
				assert.Empty(t, service.dispatchCh)
				if tt.factoryErr != nil {
					assert.ErrorIs(t, err, tt.factoryErr)
					return
				}
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				expected := http.StatusBadRequest
				if !tt.allowed {
					expected = http.StatusForbidden
				} else if tt.catalog == nil {
					expected = http.StatusNotFound
				}
				assert.Equal(t, expected, httpErr.HTTPCode)
			})
		}
	})
}

func TestDiscoverTaskServiceInternalUpdateProgress(t *testing.T) {
	service, dta, _ := newTestDiscoverTaskService(t)
	dta.EXPECT().UpdateProgress(gomock.Any(), "task-1", 70, "resources reconciled", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, _ int, _ string, lastProgressTime int64) (bool, error) {
			assert.Positive(t, lastProgressTime)
			return true, nil
		})

	updated, err := service.InternalUpdateProgress(context.Background(), "task-1", 70, "resources reconciled")

	require.NoError(t, err)
	assert.True(t, updated)
}

func TestDiscoverTaskServiceGetAndList(t *testing.T) {
	t.Run("get enriches creator name", func(t *testing.T) {
		service, dta, ums := newTestDiscoverTaskService(t)
		task := &interfaces.DiscoverTask{
			ID:      "task-1",
			Creator: interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER},
		}

		dta.EXPECT().GetByID(gomock.Any(), "task-1").Return(task, nil)
		ums.EXPECT().
			GetAccountNames(gomock.Any(), []*interfaces.AccountInfo{&task.Creator}).
			DoAndReturn(func(_ context.Context, accountInfos []*interfaces.AccountInfo) error {
				accountInfos[0].Name = "Alice"
				return nil
			})

		got, err := service.GetByID(context.Background(), "task-1")

		require.NoError(t, err)
		require.Same(t, task, got)
		assert.Equal(t, "Alice", got.Creator.Name)
	})

	t.Run("get returns not found without account lookup", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "missing").Return(nil, nil)

		got, err := service.GetByID(context.Background(), "missing")

		assert.Nil(t, got)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "NotFound")
	})

	t.Run("get wraps access error", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "task-1").Return(nil, errors.New("database unavailable"))

		got, err := service.GetByID(context.Background(), "task-1")

		require.Nil(t, got)
		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, verrors.VegaBackend_DiscoverTask_InternalError_GetFailed, httpErr.ErrorCode)
	})

	t.Run("list enriches creators", func(t *testing.T) {
		service, dta, ums := newTestDiscoverTaskService(t)
		params := interfaces.DiscoverTaskQueryParams{CatalogID: "catalog-1"}
		tasks := []*interfaces.DiscoverTaskSummary{
			{ID: "task-1", Creator: interfaces.AccountInfo{ID: "u1"}},
			{ID: "task-2", Creator: interfaces.AccountInfo{ID: "u2"}},
		}

		dta.EXPECT().List(gomock.Any(), params).Return(tasks, int64(2), nil)
		ums.EXPECT().
			GetAccountNames(gomock.Any(), gomock.Len(2)).
			DoAndReturn(func(_ context.Context, accountInfos []*interfaces.AccountInfo) error {
				accountInfos[0].Name = "Alice"
				accountInfos[1].Name = "Bob"
				return nil
			})

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(2), total)
		assert.Equal(t, "Alice", got[0].Creator.Name)
		assert.Equal(t, "Bob", got[1].Creator.Name)
	})

	t.Run("list keeps tasks when account lookup fails", func(t *testing.T) {
		service, dta, ums := newTestDiscoverTaskService(t)
		dta.EXPECT().List(gomock.Any(), gomock.Any()).
			Return([]*interfaces.DiscoverTaskSummary{{ID: "task-1"}}, int64(1), nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(errors.New("user service down"))

		got, total, err := service.List(context.Background(), interfaces.DiscoverTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		assert.Equal(t, "task-1", got[0].ID)
	})

	t.Run("list wraps access error", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, int64(0), errors.New("database unavailable"))

		got, total, err := service.List(context.Background(), interfaces.DiscoverTaskQueryParams{})

		require.Nil(t, got)
		assert.Zero(t, total)
		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, verrors.VegaBackend_DiscoverTask_InternalError_GetFailed, httpErr.ErrorCode)
	})
}

func TestDiscoverTaskServicePopulatesCatalogName(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dta := vmock.NewMockDiscoverTaskAccess(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	ums := vmock.NewMockUserMgmtService(ctrl)
	// This case verifies name enrichment; list authorization returns its catalog.
	cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "postgresql"}, nil).AnyTimes()
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), true).
		Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "postgresql"}, nil).AnyTimes()
	service := &discoverTaskService{dta: dta, cs: cs, ums: ums}

	t.Run("list batches current page catalog ids", func(t *testing.T) {
		tasks := []*interfaces.DiscoverTaskSummary{
			{ID: "task-1", CatalogID: "catalog-1"},
			{ID: "task-2", CatalogID: "catalog-1"},
		}
		dta.EXPECT().List(gomock.Any(), gomock.Any()).Return(tasks, int64(2), nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-1"}).Return(map[string]*interfaces.Catalog{"catalog-1": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1", Name: "目录一"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(2)).Return(nil)

		got, _, err := service.List(context.Background(), interfaces.DiscoverTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, "目录一", got[0].CatalogName)
		assert.Equal(t, "目录一", got[1].CatalogName)
	})

	t.Run("get populates catalog name", func(t *testing.T) {
		task := &interfaces.DiscoverTask{ID: "task-3", CatalogID: "catalog-2"}
		dta.EXPECT().GetByID(gomock.Any(), "task-3").Return(task, nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-2"}).Return(map[string]*interfaces.Catalog{"catalog-2": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-2", Name: "目录二"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := service.GetByID(context.Background(), "task-3")

		require.NoError(t, err)
		assert.Equal(t, "目录二", got.CatalogName)
	})

	t.Run("list keeps tasks when reference lookup fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dta := vmock.NewMockDiscoverTaskAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		ums := vmock.NewMockUserMgmtService(ctrl)
		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil).AnyTimes()
		service := &discoverTaskService{dta: dta, cs: cs, ums: ums}
		tasks := []*interfaces.DiscoverTaskSummary{{ID: "task-4", CatalogID: "catalog-3"}}

		dta.EXPECT().List(gomock.Any(), gomock.Any()).Return(tasks, int64(1), nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-3"}).Return(nil, errors.New("catalog service down"))
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, total, err := service.List(context.Background(), interfaces.DiscoverTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		assert.Equal(t, "task-4", got[0].ID)
		assert.Empty(t, got[0].CatalogName)
	})

	t.Run("list batches current page resource ids", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dta := vmock.NewMockDiscoverTaskAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ums := vmock.NewMockUserMgmtService(ctrl)
		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"catalog-1"}, nil)
		service := &discoverTaskService{dta: dta, cs: cs, rs: rs, ums: ums}
		tasks := []*interfaces.DiscoverTaskSummary{
			{ID: "task-5", CatalogID: "catalog-4", ResourceID: "resource-1"},
			{ID: "task-6", CatalogID: "catalog-4", ResourceID: "resource-1"},
		}

		dta.EXPECT().List(gomock.Any(), gomock.Any()).Return(tasks, int64(2), nil)
		rs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"resource-1"}).Return(map[string]*interfaces.Resource{"resource-1": {EntityMetadata: interfaces.EntityMetadata{ID: "resource-1", Name: "orders"}}}, nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-4"}).Return(map[string]*interfaces.Catalog{"catalog-4": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-4", Name: "目录四"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(2)).Return(nil)

		got, _, err := service.List(context.Background(), interfaces.DiscoverTaskQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, "orders", got[0].ResourceName)
		assert.Equal(t, "orders", got[1].ResourceName)
	})

	t.Run("get populates resource name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dta := vmock.NewMockDiscoverTaskAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ums := vmock.NewMockUserMgmtService(ctrl)
		service := &discoverTaskService{dta: dta, cs: cs, rs: rs, ums: ums}
		task := &interfaces.DiscoverTask{ID: "task-7", CatalogID: "catalog-5", ResourceID: "resource-2"}

		dta.EXPECT().GetByID(gomock.Any(), "task-7").Return(task, nil)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-5", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, nil, nil)
		rs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"resource-2"}).Return(map[string]*interfaces.Resource{"resource-2": {EntityMetadata: interfaces.EntityMetadata{ID: "resource-2", Name: "customers"}}}, nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-5"}).Return(map[string]*interfaces.Catalog{"catalog-5": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-5", Name: "目录五"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(1)).Return(nil)

		got, err := service.GetByID(context.Background(), "task-7")

		require.NoError(t, err)
		assert.Equal(t, "customers", got.ResourceName)
	})
}

func TestDiscoverTaskServiceInternalStatusUpdates(t *testing.T) {
	t.Run("delegates internal running update", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().MarkRunning(gomock.Any(), "task-1", gomock.Any()).Return(true, nil)

		updated, err := service.InternalMarkRunning(context.Background(), "task-1")

		require.NoError(t, err)
		assert.True(t, updated)
	})

	t.Run("delegates internal completed update", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		result := &interfaces.DiscoverResult{}
		dta.EXPECT().MarkCompleted(gomock.Any(), "task-1", result, gomock.Any()).Return(true, nil)

		updated, err := service.InternalMarkCompleted(context.Background(), "task-1", result)

		require.NoError(t, err)
		assert.True(t, updated)
	})
}

func TestDiscoverTaskServiceDeleteByIDs(t *testing.T) {
	t.Run("checks a shared catalog only once", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dta := vmock.NewMockDiscoverTaskAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		service := &discoverTaskService{dta: dta, cs: cs}

		dta.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.DiscoverTask{
			ID: "task-1", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusCompleted,
		}, nil)
		dta.EXPECT().GetByID(gomock.Any(), "task-2").Return(&interfaces.DiscoverTask{
			ID: "task-2", CatalogID: "catalog-1", Status: interfaces.DiscoverTaskStatusFailed,
		}, nil)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1",
			[]string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, nil, nil).Times(1)
		dta.EXPECT().DeleteByIDs(gomock.Any(), []string{"task-1", "task-2"}).Return(int64(2), nil)

		require.NoError(t, service.DeleteByIDs(context.Background(), []string{"task-1", "task-2"}, false))
	})

	t.Run("deletes completed tasks", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "task-1").
			Return(&interfaces.DiscoverTask{ID: "task-1", Status: interfaces.DiscoverTaskStatusCompleted}, nil)
		dta.EXPECT().GetByID(gomock.Any(), "task-2").
			Return(&interfaces.DiscoverTask{ID: "task-2", Status: interfaces.DiscoverTaskStatusFailed}, nil)
		dta.EXPECT().DeleteByIDs(gomock.Any(), []string{"task-1", "task-2"}).Return(int64(2), nil)

		require.NoError(t, service.DeleteByIDs(context.Background(), []string{"task-1", "task-2"}, false))
	})

	t.Run("rejects pending or running tasks", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "task-1").
			Return(&interfaces.DiscoverTask{ID: "task-1", Status: interfaces.DiscoverTaskStatusRunning}, nil)

		err := service.DeleteByIDs(context.Background(), []string{"task-1"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "HasRunningExecution")
		assert.Contains(t, err.Error(), "task-1")
	})

	t.Run("missing ids fail unless ignored", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "missing").Return(nil, nil)

		err := service.DeleteByIDs(context.Background(), []string{"missing"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "NotFound")
		assert.Contains(t, err.Error(), "missing")
	})

	t.Run("ignore missing deletes existing ids only", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "missing").Return(nil, nil)
		dta.EXPECT().GetByID(gomock.Any(), "done").
			Return(&interfaces.DiscoverTask{ID: "done", Status: interfaces.DiscoverTaskStatusCompleted}, nil)
		dta.EXPECT().DeleteByIDs(gomock.Any(), []string{"done"}).Return(int64(1), nil)

		require.NoError(t, service.DeleteByIDs(context.Background(), []string{"missing", "done"}, true))
	})

	t.Run("wraps get failure", func(t *testing.T) {
		service, dta, _ := newTestDiscoverTaskService(t)
		dta.EXPECT().GetByID(gomock.Any(), "task-1").Return(nil, errors.New("db down"))

		err := service.DeleteByIDs(context.Background(), []string{"task-1"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "db down")
	})
}
