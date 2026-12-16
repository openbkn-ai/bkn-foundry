// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package discover_schedule

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func newTestDiscoverScheduleService(t *testing.T) (*discoverScheduleService, *vmock.MockDiscoverScheduleAccess, *vmock.MockDiscoverTaskService, *vmock.MockUserMgmtService) {
	t.Helper()

	ctrl := gomock.NewController(t)
	dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	ums := vmock.NewMockUserMgmtService(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	cf := vmock.NewMockConnectorFactory(ctrl)
	cf.EXPECT().SupportDiscover("postgresql").Return(true, nil).AnyTimes()
	cs.EXPECT().
		CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return(true, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Type: interfaces.CatalogTypePhysical, ConnectorType: "postgresql"}, nil)
	cs.EXPECT().
		ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return([]string{"catalog-1"}, nil)

	return &discoverScheduleService{
		cs:  cs,
		cf:  cf,
		dsa: dsa,
		dts: dts,
		ums: ums,
	}, dsa, dts, ums
}

func TestCalculateScheduleNextRun(t *testing.T) {
	now := time.Date(2026, 7, 9, 9, 30, 0, 0, time.UTC)

	t.Run("uses next cron occurrence when start time is not in the future", func(t *testing.T) {
		next, err := calculateScheduleNextRun("0 * * * *", now, now.Add(-time.Hour).UnixMilli())

		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 7, 9, 10, 0, 0, 0, time.UTC), next)
	})

	t.Run("does not run immediately after an off-cron future start time", func(t *testing.T) {
		startTime := time.Date(2026, 7, 9, 10, 15, 0, 0, time.UTC)

		next, err := calculateScheduleNextRun("0 * * * *", now, startTime.UnixMilli())

		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 7, 9, 11, 0, 0, 0, time.UTC), next)
	})

	t.Run("includes a cron occurrence exactly at the future start time", func(t *testing.T) {
		startTime := time.Date(2026, 7, 9, 10, 0, 0, 0, time.UTC)

		next, err := calculateScheduleNextRun("0 * * * *", now, startTime.UnixMilli())

		require.NoError(t, err)
		assert.Equal(t, startTime, next)
	})

	t.Run("rejects invalid or too frequent cron expressions", func(t *testing.T) {
		_, invalidErr := calculateScheduleNextRun("bad cron", now, 0)
		_, frequentErr := calculateScheduleNextRun("*/30 * * * *", now, 0)

		require.Error(t, invalidErr)
		require.ErrorContains(t, frequentErr, "minimum interval is 1 hour")
	})
}

func TestDiscoverScheduleServiceCreateAndUpdate(t *testing.T) {
	t.Run("create denies a catalog without task-manage permission", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cs := vmock.NewMockCatalogService(ctrl)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)
		service := &discoverScheduleService{cs: cs}

		_, err := service.Create(context.Background(), &interfaces.DiscoverScheduleRequest{
			CatalogID: "catalog-1",
			CronExpr:  "0 0 * * *",
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
	})

	t.Run("create rejects empty cron", func(t *testing.T) {
		service, _, _, _ := newTestDiscoverScheduleService(t)

		id, err := service.Create(context.Background(), &interfaces.DiscoverScheduleRequest{Name: "nightly"})

		require.Error(t, err)
		assert.Empty(t, id)
		assert.Contains(t, err.Error(), "cron_expr is required")
	})

	t.Run("create persists request and account info", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		account := interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER}
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, account)

		dsa.EXPECT().
			Create(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.DiscoverSchedule{})).
			DoAndReturn(func(_ context.Context, schedule *interfaces.DiscoverSchedule) error {
				assert.NotEmpty(t, schedule.ID)
				assert.Equal(t, interfaces.ScheduleStatusNever, schedule.LastStatus)
				assert.Equal(t, "nightly", schedule.Name)
				assert.Equal(t, "catalog-1", schedule.CatalogID)
				assert.Equal(t, "0 0 * * *", schedule.CronExpr)
				assert.True(t, schedule.Enabled)
				assert.Equal(t, "full_sync", schedule.Strategy)
				assert.Equal(t, account, schedule.Creator)
				assert.Equal(t, account, schedule.Updater)
				assert.NotZero(t, schedule.CreateTime)
				assert.NotZero(t, schedule.UpdateTime)
				assert.Greater(t, schedule.NextRun, schedule.CreateTime)
				return nil
			})

		id, err := service.Create(ctx, &interfaces.DiscoverScheduleRequest{
			Name:      "nightly",
			CatalogID: "catalog-1",
			CronExpr:  "0 0 * * *",
			Enabled:   true,
			Strategy:  "full_sync",
		})

		require.NoError(t, err)
		assert.NotEmpty(t, id)
	})

	t.Run("update mutates existing schedule", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		account := interfaces.AccountInfo{ID: "u2", Type: interfaces.ACCESSOR_TYPE_USER}
		ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, account)
		current := &interfaces.DiscoverSchedule{
			ID:        "schedule-1",
			Name:      "old",
			CatalogID: "catalog-1",
			CronExpr:  "0 0 * * *",
		}

		dsa.EXPECT().
			Update(gomock.Any(), current, int64(0)).
			DoAndReturn(func(_ context.Context, schedule *interfaces.DiscoverSchedule, _ int64) (int64, error) {
				assert.Equal(t, "new", schedule.Name)
				assert.Equal(t, "0 1 * * *", schedule.CronExpr)
				assert.Equal(t, int64(100), schedule.StartTime)
				assert.Equal(t, int64(200), schedule.EndTime)
				assert.Equal(t, "create_only", schedule.Strategy)
				assert.Equal(t, account, schedule.Updater)
				assert.NotZero(t, schedule.UpdateTime)
				assert.Greater(t, schedule.NextRun, schedule.UpdateTime)
				return 1, nil
			})

		err := service.Update(ctx, current, &interfaces.DiscoverScheduleRequest{
			Name:      "new",
			CronExpr:  "0 1 * * *",
			StartTime: 100,
			EndTime:   200,
			Strategy:  "create_only",
		})

		require.NoError(t, err)
	})

	t.Run("returns conflict for stale schedule", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		current := &interfaces.DiscoverSchedule{ID: "schedule-1", CatalogID: "catalog-1", CronExpr: "0 0 * * *"}
		expectedUpdateTime := int64(42)
		dsa.EXPECT().Update(gomock.Any(), current, expectedUpdateTime).
			DoAndReturn(func(_ context.Context, schedule *interfaces.DiscoverSchedule, expected int64) (int64, error) {
				assert.Equal(t, expectedUpdateTime, expected)
				assert.Greater(t, schedule.UpdateTime, expectedUpdateTime)
				return 0, nil
			})

		err := service.Update(context.Background(), current, &interfaces.DiscoverScheduleRequest{
			Name:               "nightly",
			CronExpr:           "0 1 * * *",
			Strategy:           "full_sync",
			ExpectedUpdateTime: expectedUpdateTime,
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_DiscoverSchedule_UpdateConflict, httpErr.ErrorCode)
	})

	t.Run("returns conflict when no schedule is updated", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		current := &interfaces.DiscoverSchedule{ID: "schedule-1", CatalogID: "catalog-1", CronExpr: "0 0 * * *"}
		dsa.EXPECT().Update(gomock.Any(), current, int64(0)).Return(int64(0), nil)

		err := service.Update(context.Background(), current, &interfaces.DiscoverScheduleRequest{
			Name:     "nightly",
			CronExpr: "0 1 * * *",
			Strategy: "full_sync",
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_DiscoverSchedule_UpdateConflict, httpErr.ErrorCode)
	})

	t.Run("update rejects nil schedule", func(t *testing.T) {
		service, _, _, _ := newTestDiscoverScheduleService(t)

		err := service.Update(context.Background(), nil, &interfaces.DiscoverScheduleRequest{})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
	t.Run("monotonic configuration version survives a nonadvancing clock", func(t *testing.T) {
		service, access, _, _ := newTestDiscoverScheduleService(t)
		version := time.Now().Add(24 * time.Hour).UnixMilli()
		current := &interfaces.DiscoverSchedule{ID: "schedule", CatalogID: "catalog-1", CronExpr: "0 * * * *", UpdateTime: version, LastStatus: interfaces.ScheduleStatusFailed, LastMessage: "previous"}
		access.EXPECT().Update(gomock.Any(), current, version).DoAndReturn(func(_ context.Context, updated *interfaces.DiscoverSchedule, expected int64) (int64, error) {
			assert.Equal(t, version, expected)
			assert.Equal(t, version+1, updated.UpdateTime)
			assert.Equal(t, interfaces.ScheduleStatusFailed, updated.LastStatus)
			assert.Equal(t, "previous", updated.LastMessage)
			return 1, nil
		})
		require.NoError(t, service.Update(context.Background(), current, &interfaces.DiscoverScheduleRequest{Name: "updated", CronExpr: "0 * * * *", ExpectedUpdateTime: version}))
	})

}

func TestDiscoverScheduleServiceGetListAndSimpleDelegates(t *testing.T) {
	t.Run("get enriches creator and updater", func(t *testing.T) {
		service, dsa, _, ums := newTestDiscoverScheduleService(t)
		schedule := &interfaces.DiscoverSchedule{
			ID:      "schedule-1",
			Creator: interfaces.AccountInfo{ID: "u1"},
			Updater: interfaces.AccountInfo{ID: "u2"},
		}

		dsa.EXPECT().GetByID(gomock.Any(), "schedule-1").Return(schedule, nil)
		ums.EXPECT().
			GetAccountNames(gomock.Any(), []*interfaces.AccountInfo{&schedule.Creator, &schedule.Updater}).
			Return(nil)

		got, err := service.GetByID(context.Background(), "schedule-1")

		require.NoError(t, err)
		assert.Same(t, schedule, got)
	})

	t.Run("get wraps access error", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		dsa.EXPECT().GetByID(gomock.Any(), "schedule-1").Return(nil, errors.New("database unavailable"))

		got, err := service.GetByID(context.Background(), "schedule-1")

		require.Nil(t, got)
		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed, httpErr.ErrorCode)
	})

	t.Run("list enriches all creator and updater accounts", func(t *testing.T) {
		service, dsa, _, ums := newTestDiscoverScheduleService(t)
		params := interfaces.DiscoverScheduleQueryParams{CatalogID: "catalog-1"}
		schedules := []*interfaces.DiscoverSchedule{
			{ID: "s1", Creator: interfaces.AccountInfo{ID: "u1"}, Updater: interfaces.AccountInfo{ID: "u2"}},
			{ID: "s2", Creator: interfaces.AccountInfo{ID: "u3"}, Updater: interfaces.AccountInfo{ID: "u4"}},
		}

		dsa.EXPECT().List(gomock.Any(), gomock.Any()).Return(schedules, int64(2), nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(4)).Return(nil)

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(2), total)
		assert.Equal(t, schedules, got)
	})

	t.Run("list applies permitted catalog ids to the query", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		ums := vmock.NewMockUserMgmtService(ctrl)
		visible := []string{"catalog-1", "catalog-2"}
		service := &discoverScheduleService{dsa: dsa, cs: cs, ums: ums}

		cs.EXPECT().
			ListPermittedCatalogIDs(gomock.Any(), []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{}).
			Return(visible, nil)
		dsa.EXPECT().
			List(gomock.Any(), gomock.Cond(func(params interfaces.DiscoverScheduleQueryParams) bool {
				return reflect.DeepEqual(params.CatalogIDs, visible)
			})).
			Return([]*interfaces.DiscoverSchedule{}, int64(0), nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(0)).Return(nil)

		got, total, err := service.List(context.Background(), interfaces.DiscoverScheduleQueryParams{})

		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Zero(t, total)
	})

	t.Run("list skips data access when no catalogs are permitted", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		service := &discoverScheduleService{dsa: dsa, cs: cs}

		cs.EXPECT().
			ListPermittedCatalogIDs(gomock.Any(), []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{}).
			Return([]string{}, nil)

		got, total, err := service.List(context.Background(), interfaces.DiscoverScheduleQueryParams{})

		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Zero(t, total)
	})

	t.Run("list wraps access error", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		dsa.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, int64(0), errors.New("database unavailable"))

		got, total, err := service.List(context.Background(), interfaces.DiscoverScheduleQueryParams{})

		require.Nil(t, got)
		assert.Zero(t, total)
		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed, httpErr.ErrorCode)
	})

	t.Run("delegates enable disable and delete", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		schedule := &interfaces.DiscoverSchedule{
			ID:         "schedule-1",
			CatalogID:  "catalog-1",
			CronExpr:   "0 * * * *",
			UpdateTime: 100,
		}
		dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule-1", true, gomock.Not(gomock.Nil()), int64(100), gomock.Any(), gomock.Any()).Return(int64(1), nil)
		dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule-1", false, nil, int64(100), gomock.Any(), gomock.Any()).Return(int64(1), nil)
		dsa.EXPECT().Delete(gomock.Any(), "schedule-1").Return(nil)

		require.NoError(t, service.UpdateEnabled(context.Background(), schedule, true))
		require.NoError(t, service.UpdateEnabled(context.Background(), schedule, false))
		require.NoError(t, service.Delete(context.Background(), schedule))
	})

	t.Run("returns conflict when enabled state was based on a stale schedule", func(t *testing.T) {
		service, dsa, _, _ := newTestDiscoverScheduleService(t)
		schedule := &interfaces.DiscoverSchedule{ID: "schedule-1", UpdateTime: 100}
		dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule-1", false, nil, int64(100), gomock.Any(), gomock.Any()).Return(int64(0), nil)

		err := service.UpdateEnabled(context.Background(), schedule, false)

		var httpErr *httperrors.HTTPError

		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_DiscoverSchedule_UpdateConflict, httpErr.ErrorCode)
	})

	t.Run("rejects a nil schedule", func(t *testing.T) {
		service, _, _, _ := newTestDiscoverScheduleService(t)

		require.Error(t, service.UpdateEnabled(context.Background(), nil, false))
	})

	t.Run("worker state update bypasses creator permissions", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
		service := &discoverScheduleService{dsa: dsa}
		schedule := &interfaces.DiscoverSchedule{ID: "schedule-1", CatalogID: "catalog-1", UpdateTime: 100}

		dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule-1", false, nil, int64(100), gomock.Any(), gomock.Any()).Return(int64(1), nil)

		require.NoError(t, service.InternalUpdateEnabled(context.Background(), schedule, false))
	})
	t.Run("monotonic enable disable version survives a nonadvancing clock", func(t *testing.T) {
		for _, enabled := range []bool{false, true} {
			t.Run(map[bool]string{false: "disable", true: "enable"}[enabled], func(t *testing.T) {
				service, access, _, _ := newTestDiscoverScheduleService(t)
				version := time.Now().Add(24 * time.Hour).UnixMilli()
				current := &interfaces.DiscoverSchedule{ID: "schedule", CatalogID: "catalog-1", CronExpr: "0 * * * *", UpdateTime: version, LastStatus: interfaces.ScheduleStatusFailed, LastMessage: "previous"}
				access.EXPECT().UpdateEnabled(gomock.Any(), "schedule", enabled, gomock.Any(), version, version+1, interfaces.AccountInfo{}).Return(int64(1), nil)
				require.NoError(t, service.UpdateEnabled(context.Background(), current, enabled))
				assert.Equal(t, interfaces.ScheduleStatusFailed, current.LastStatus)
				assert.Equal(t, "previous", current.LastMessage)
			})
		}
	})

}

func TestDiscoverScheduleServicePopulatesCatalogName(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
	cs := vmock.NewMockCatalogService(ctrl)
	ums := vmock.NewMockUserMgmtService(ctrl)
	cs.EXPECT().
		CheckCatalogPermission(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return(true, nil, nil)
	cs.EXPECT().
		ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return([]string{"catalog-1"}, nil)
	service := &discoverScheduleService{dsa: dsa, cs: cs, ums: ums}

	t.Run("list batches current page catalog ids", func(t *testing.T) {
		schedules := []*interfaces.DiscoverSchedule{
			{ID: "schedule-1", CatalogID: "catalog-1"},
			{ID: "schedule-2", CatalogID: "catalog-1"},
		}
		dsa.EXPECT().List(gomock.Any(), gomock.Any()).Return(schedules, int64(2), nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-1"}).Return(map[string]*interfaces.Catalog{"catalog-1": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1", Name: "目录一"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(4)).Return(nil)

		got, _, err := service.List(context.Background(), interfaces.DiscoverScheduleQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, "目录一", got[0].CatalogName)
		assert.Equal(t, "目录一", got[1].CatalogName)
	})

	t.Run("get populates catalog name", func(t *testing.T) {
		schedule := &interfaces.DiscoverSchedule{ID: "schedule-3", CatalogID: "catalog-2"}
		dsa.EXPECT().GetByID(gomock.Any(), "schedule-3").Return(schedule, nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-2"}).Return(map[string]*interfaces.Catalog{"catalog-2": {EntityMetadata: interfaces.EntityMetadata{ID: "catalog-2", Name: "目录二"}}}, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, err := service.GetByID(context.Background(), "schedule-3")

		require.NoError(t, err)
		assert.Equal(t, "目录二", got.CatalogName)
	})

	t.Run("list keeps schedules when reference lookup fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return([]string{"catalog-3"}, nil)
		ums := vmock.NewMockUserMgmtService(ctrl)
		service := &discoverScheduleService{dsa: dsa, cs: cs, ums: ums}
		schedules := []*interfaces.DiscoverSchedule{{ID: "schedule-4", CatalogID: "catalog-3"}}

		dsa.EXPECT().List(gomock.Any(), gomock.Any()).Return(schedules, int64(1), nil)
		cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"catalog-3"}).Return(nil, errors.New("catalog service down"))
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

		got, total, err := service.List(context.Background(), interfaces.DiscoverScheduleQueryParams{})

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		assert.Equal(t, "schedule-4", got[0].ID)
		assert.Empty(t, got[0].CatalogName)
	})

	t.Run("get keeps schedule when account lookup fails", func(t *testing.T) {
		schedule := &interfaces.DiscoverSchedule{ID: "schedule-5"}
		dsa.EXPECT().GetByID(gomock.Any(), "schedule-5").Return(schedule, nil)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(errors.New("user service down"))

		got, err := service.GetByID(context.Background(), "schedule-5")

		require.NoError(t, err)
		assert.Equal(t, "schedule-5", got.ID)
	})
}

func TestDiscoverScheduleServiceExecuteSchedule(t *testing.T) {
	t.Run("rejects nil discover task service", func(t *testing.T) {
		service := &discoverScheduleService{}

		_, err := service.ExecuteSchedule(context.Background(), &interfaces.DiscoverSchedule{ID: "schedule-1"})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "DiscoverTaskService not set")
	})

	t.Run("skips when scheduled task is already running", func(t *testing.T) {
		service, cs, dts := newTestDiscoverScheduleExecutionService(t)
		schedule := &interfaces.DiscoverSchedule{ID: "schedule-1", CatalogID: "catalog-1"}
		cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, ConnectorType: "postgresql", Enabled: true}, nil)
		dts.EXPECT().
			List(gomock.Any(), interfaces.DiscoverTaskQueryParams{
				CatalogID:   "catalog-1",
				Statuses:    []string{interfaces.DiscoverTaskStatusRunning},
				TriggerType: interfaces.DiscoverTaskTriggerScheduled,
			}).
			Return(nil, int64(1), nil)

		result, err := service.ExecuteSchedule(context.Background(), schedule)
		require.NoError(t, err)
		assert.Equal(t, interfaces.ScheduleStatusSkipped, result.Status)
		assert.NotEmpty(t, result.Message)
	})

	t.Run("creates scheduled task", func(t *testing.T) {
		service, cs, dts := newTestDiscoverScheduleExecutionService(t)
		schedule := &interfaces.DiscoverSchedule{
			ID:        "schedule-1",
			CatalogID: "catalog-1",
			Strategy:  "full_sync",
			Creator:   interfaces.AccountInfo{ID: "u1"},
		}

		cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, ConnectorType: "postgresql", Enabled: true}, nil)
		dts.EXPECT().
			List(gomock.Any(), gomock.Any()).
			Return(nil, int64(0), nil)
		dts.EXPECT().
			Create(gomock.Any(), &interfaces.CreateDiscoverTaskRequest{
				CatalogID:   "catalog-1",
				TriggerType: interfaces.DiscoverTaskTriggerScheduled,
				ScheduleID:  "schedule-1",
				Strategy:    "full_sync",
			}).
			Return("task-1", nil)
		result, err := service.ExecuteSchedule(context.Background(), schedule)
		require.NoError(t, err)
		assert.Equal(t, interfaces.ScheduleStatusSuccess, result.Status)
		assert.Empty(t, result.Message)
	})

	t.Run("returns list error", func(t *testing.T) {
		service, cs, dts := newTestDiscoverScheduleExecutionService(t)
		cs.EXPECT().InternalGetByID(gomock.Any(), "", false).Return(&interfaces.Catalog{ConnectorType: "postgresql", Enabled: true}, nil)
		dts.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, int64(0), errors.New("list failed"))

		_, err := service.ExecuteSchedule(context.Background(), &interfaces.DiscoverSchedule{ID: "schedule-1"})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "list failed")
	})

	t.Run("skips task creation for disabled catalog", func(t *testing.T) {
		service, cs, _ := newTestDiscoverScheduleExecutionService(t)
		cs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: false}, nil)

		result, err := service.ExecuteSchedule(context.Background(), &interfaces.DiscoverSchedule{
			ID: "schedule-1", CatalogID: "catalog-1",
		})
		require.NoError(t, err)
		assert.Equal(t, interfaces.ScheduleStatusSkipped, result.Status)
		assert.NotEmpty(t, result.Message)
	})
	for _, tc := range []struct {
		name     string
		language i18n.Language
		message  string
	}{
		{"Chinese", i18n.SimplifiedChinese, "计划创建者无目录任务管理权限，无法创建探查任务"},
		{"English", i18n.AmericanEnglish, "The schedule creator lacks catalog task management permission; a discovery task cannot be created."},
	} {
		t.Run("reports revoked creator permission without leaking downstream details/"+tc.name, func(t *testing.T) {
			ctx := i18n.WithLanguage(context.Background(), tc.language)
			service, cs, dts := newTestDiscoverScheduleExecutionService(t)
			account := interfaces.AccountInfo{ID: "creator", Type: "user"}
			schedule := &interfaces.DiscoverSchedule{ID: "schedule", CatalogID: "catalog", Creator: account}
			cs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, ConnectorType: "postgresql", Enabled: true}, nil)
			denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).WithErrorDetails("private connector details")
			dts.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ interfaces.DiscoverTaskQueryParams) ([]*interfaces.DiscoverTask, int64, error) {
				assert.Equal(t, account, ctx.Value(interfaces.ACCOUNT_INFO_KEY))
				return nil, 0, denied
			})
			result, err := service.ExecuteSchedule(ctx, schedule)
			require.ErrorIs(t, err, denied)
			assert.Equal(t, interfaces.ScheduleStatusFailed, result.Status)
			assert.Equal(t, tc.message, result.Message)
			assert.NotContains(t, result.Message, "private")
		})
	}

}

func newTestDiscoverScheduleExecutionService(t *testing.T) (*discoverScheduleService, *vmock.MockCatalogService, *vmock.MockDiscoverTaskService) {
	t.Helper()

	ctrl := gomock.NewController(t)
	cs := vmock.NewMockCatalogService(ctrl)
	dts := vmock.NewMockDiscoverTaskService(ctrl)
	cf := vmock.NewMockConnectorFactory(ctrl)
	cf.EXPECT().SupportDiscover("postgresql").Return(true, nil).AnyTimes()
	return &discoverScheduleService{cs: cs, cf: cf, dts: dts}, cs, dts
}

func TestDiscoverScheduleServiceDiscoveryCapability(t *testing.T) {
	t.Run("unsupported discovery", func(t *testing.T) {
		for _, action := range []string{"create", "update", "enable", "disable", "execute"} {
			t.Run(action, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				cs := vmock.NewMockCatalogService(ctrl)
				dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
				cf := vmock.NewMockConnectorFactory(ctrl)
				if action != "disable" {
					cf.EXPECT().SupportDiscover("custom").Return(false, nil)
				}
				service := &discoverScheduleService{cs: cs, cf: cf, dsa: dsa}
				catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, ConnectorType: "custom", Enabled: true}
				schedule := &interfaces.DiscoverSchedule{ID: "schedule", CatalogID: "api", CronExpr: "0 * * * *"}
				var err error
				if action == "execute" {
					service.dts = vmock.NewMockDiscoverTaskService(ctrl)
					cs.EXPECT().InternalGetByID(gomock.Any(), "api", false).Return(catalog, nil)
					_, err = service.ExecuteSchedule(context.Background(), schedule)
				} else {
					cs.EXPECT().CheckCatalogPermission(gomock.Any(), "api", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, catalog, nil)
					switch action {
					case "create":
						_, err = service.Create(context.Background(), &interfaces.DiscoverScheduleRequest{CatalogID: "api", CronExpr: "0 * * * *"})
					case "update":
						err = service.Update(context.Background(), schedule, &interfaces.DiscoverScheduleRequest{CronExpr: "0 * * * *"})
					case "enable":
						err = service.UpdateEnabled(context.Background(), schedule, true)
					case "disable":
						dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule", false, nil, schedule.UpdateTime, gomock.Any(), interfaces.AccountInfo{}).Return(int64(1), nil)
						err = service.UpdateEnabled(context.Background(), schedule, false)
					}
				}
				if action == "disable" {
					require.NoError(t, err)
					return
				}
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			})
		}
	})

	t.Run("supported discovery and lookup errors", func(t *testing.T) {
		unknown := errors.New("connector unavailable")
		for _, action := range []string{"create", "update", "enable", "execute"} {
			t.Run(action, func(t *testing.T) {
				for _, scenario := range []string{"discoverable API", "unknown connector", "missing catalog"} {
					t.Run(scenario, func(t *testing.T) {
						ctrl := gomock.NewController(t)
						cs := vmock.NewMockCatalogService(ctrl)
						cf := vmock.NewMockConnectorFactory(ctrl)
						dsa := vmock.NewMockDiscoverScheduleAccess(ctrl)
						dts := vmock.NewMockDiscoverTaskService(ctrl)
						svc := &discoverScheduleService{cs: cs, cf: cf, dsa: dsa, dts: dts}
						catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, ConnectorType: "custom-api", Enabled: true}
						if scenario == "missing catalog" {
							catalog = nil
						}
						if action == "execute" {
							cs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(catalog, nil)
						} else {
							cs.EXPECT().CheckCatalogPermission(gomock.Any(), "catalog", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(true, catalog, nil)
						}
						if catalog != nil {
							if scenario == "unknown connector" {
								cf.EXPECT().SupportDiscover("custom-api").Return(false, unknown)
							} else {
								cf.EXPECT().SupportDiscover("custom-api").Return(true, nil)
							}
						}
						if scenario == "discoverable API" {
							switch action {
							case "create":
								dsa.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
							case "update":
								dsa.EXPECT().Update(gomock.Any(), gomock.Any(), int64(0)).Return(int64(1), nil)
							case "enable":
								dsa.EXPECT().UpdateEnabled(gomock.Any(), "schedule", true, gomock.Any(), int64(0), gomock.Any(), interfaces.AccountInfo{}).Return(int64(1), nil)
							case "execute":
								dts.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, int64(0), nil)
								dts.EXPECT().Create(gomock.Any(), gomock.Any()).Return("task", nil)
							}
						}
						schedule := &interfaces.DiscoverSchedule{ID: "schedule", CatalogID: "catalog", CronExpr: "0 * * * *"}
						req := &interfaces.DiscoverScheduleRequest{CatalogID: "catalog", CronExpr: "0 * * * *"}
						var err error
						switch action {
						case "create":
							_, err = svc.Create(context.Background(), req)
						case "update":
							err = svc.Update(context.Background(), schedule, req)
						case "enable":
							err = svc.UpdateEnabled(context.Background(), schedule, true)
						case "execute":
							_, err = svc.ExecuteSchedule(context.Background(), schedule)
						}
						switch scenario {
						case "discoverable API":
							require.NoError(t, err)
						case "unknown connector":
							require.ErrorIs(t, err, unknown)
						case "missing catalog":
							if action == "execute" {
								require.NoError(t, err)
							} else {
								var httpErr *httperrors.HTTPError
								require.ErrorAs(t, err, &httpErr)
								assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
							}
						}
					})
				}
			})
		}
	})
}
