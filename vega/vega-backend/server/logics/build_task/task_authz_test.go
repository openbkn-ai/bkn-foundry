// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package build_task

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
	mock_interfaces "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

// 构建任务此前全线没有任何权限判定：列表返回全量，详情/启停/删除对任意已登录
// 账号开放（#472）。这组用例钉住「拒绝时到此为止」——不是少返回几个字段，是
// 根本不执行。

func TestBuildTaskWritesRequireTaskManage(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		cs := mock_interfaces.NewMockCatalogService(ctrl)
		svc := &buildTaskService{bta: bta, rs: rs, cs: cs}

		bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.BuildTask{
			ID: "task-1", ResourceID: "res-1", CatalogID: "cat-1",
			Status: interfaces.BuildTaskStatusStopped,
		}, nil)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)
		// 状态流转与落库一次都不该发生。

		assert.True(t, interfaces.IsPermissionRefusal(svc.Start(context.Background(), "task-1", false)))
	})

	t.Run("stop", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		cs := mock_interfaces.NewMockCatalogService(ctrl)
		svc := &buildTaskService{bta: bta, rs: rs, cs: cs}

		bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.BuildTask{
			ID: "task-1", ResourceID: "res-1", CatalogID: "cat-1", Status: interfaces.BuildTaskStatusRunning,
		}, nil)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)

		assert.True(t, interfaces.IsPermissionRefusal(svc.Stop(context.Background(), "task-1")))
	})

	t.Run("delete 整批停下，不删已通过的那些", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		cs := mock_interfaces.NewMockCatalogService(ctrl)
		svc := &buildTaskService{bta: bta, rs: rs, cs: cs}

		bta.EXPECT().GetByIDs(gomock.Any(), []string{"task-1"}).Return(map[string]*interfaces.BuildTask{
			"task-1": {ID: "task-1", ResourceID: "res-1", CatalogID: "cat-1", Status: interfaces.BuildTaskStatusStopped},
		}, nil)
		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)
		// DeleteByIDs 未被期望——一条没权限就该整批不删。

		assert.True(t, interfaces.IsPermissionRefusal(svc.DeleteByIDs(context.Background(), []string{"task-1"}, false)))
	})
}

// TestBuildTaskReadRequiresViewDetail：读一个任务判在它所属的目录上,与列表同一
// 口径——否则会出现「列表里看不到、按 id 却读得到」。
func TestBuildTaskReadRequiresViewDetail(t *testing.T) {
	ctrl := gomock.NewController(t)
	bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	cs := mock_interfaces.NewMockCatalogService(ctrl)
	svc := &buildTaskService{bta: bta, rs: rs, cs: cs}

	bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(&interfaces.BuildTask{
		ID: "task-1", ResourceID: "res-1", CatalogID: "cat-1",
	}, nil)
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)

	task, err := svc.GetByID(context.Background(), "task-1")
	require.Nil(t, task)
	assert.True(t, interfaces.IsPermissionRefusal(err))
}

// TestBuildTaskCreateRequiresTaskManage: 建任务是对那张表的写操作，看得见不等于
// 能建——GetByID 只证明了前者。
func TestBuildTaskCreateRequiresTaskManage(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	cs := mock_interfaces.NewMockCatalogService(ctrl)
	svc := &buildTaskService{rs: rs, cs: cs}

	rs.EXPECT().GetByID(gomock.Any(), "res-1").Return(&interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "res-1"}, CatalogID: "cat-1", Category: interfaces.ResourceCategoryTable,
	}, nil)
	// 判在表所在的目录上,而不是表本身。
	cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-1", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).Return(false, nil, nil)

	id, err := svc.Create(context.Background(), &interfaces.CreateBuildTaskRequest{ResourceID: "res-1"})
	assert.Empty(t, id)
	assert.True(t, interfaces.IsPermissionRefusal(err))
}

// TestBuildTaskListPushesTheVisibleCatalogsIntoTheQuery 钉住 #472 的分页要求。
//
// 过滤放在查询里而不是对取回的页做:页内过滤会让 total 计入看不见的行,还会出现
// 中间空页而后面仍有可见行——按空页停会漏数据,按 total 翻会请求大量全被滤掉的
// 页。可下推是因为判的是目录:一个部署几十个,不随建表增长。
func TestBuildTaskListPushesTheVisibleCatalogsIntoTheQuery(t *testing.T) {
	newSvc := func(ctrl *gomock.Controller) (*buildTaskService,
		*mock_interfaces.MockBuildTaskAccess, *mock_interfaces.MockCatalogService) {
		bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		ums := mock_interfaces.NewMockUserMgmtService(ctrl)
		cs := mock_interfaces.NewMockCatalogService(ctrl)
		ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		rs.EXPECT().InternalGetByIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		cs.EXPECT().InternalGetByIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		return &buildTaskService{bta: bta, rs: rs, ums: ums, cs: cs}, bta, cs
	}

	t.Run("可见目录集下推进查询", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		svc, bta, cs := newSvc(ctrl)

		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, interfaces.VISIBILITY_MATCH_ALL, interfaces.CatalogsQueryParams{}).
			Return([]string{"cat-1", "cat-2"}, nil)
		bta.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, int64, error) {
				assert.Equal(t, []string{"cat-1", "cat-2"}, params.CatalogIDs,
					"可见集必须进查询,否则 total 与分页都不对")
				return []*interfaces.BuildTaskSummary{{ID: "t-1", CatalogID: "cat-1"}}, 1, nil
			})

		tasks, total, err := svc.List(context.Background(), interfaces.BuildTasksQueryParams{})
		require.NoError(t, err)
		assert.Len(t, tasks, 1)
		assert.EqualValues(t, 1, total, "total 是过滤后的计数")
	})

	t.Run("all visible catalogs are pushed into the query", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		svc, bta, cs := newSvc(ctrl)

		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]string{"cat-1", "cat-2"}, nil)
		bta.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, params interfaces.BuildTasksQueryParams) ([]*interfaces.BuildTaskSummary, int64, error) {
				assert.Equal(t, []string{"cat-1", "cat-2"}, params.CatalogIDs)
				return nil, 0, nil
			})

		_, _, err := svc.List(context.Background(), interfaces.BuildTasksQueryParams{})
		require.NoError(t, err)
	})

	t.Run("一个目录都看不见就直接空,不查库", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		svc, bta, cs := newSvc(ctrl)

		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, nil)
		_ = bta // bta.List 不该被调用

		tasks, total, err := svc.List(context.Background(), interfaces.BuildTasksQueryParams{})
		require.NoError(t, err)
		assert.Empty(t, tasks)
		assert.Zero(t, total)
	})

	t.Run("显式指定看不见的 catalog_id,查都不查", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		svc, bta, cs := newSvc(ctrl)

		cs.EXPECT().CheckCatalogPermission(gomock.Any(), "cat-other", []string{interfaces.OPERATION_TYPE_TASK_MANAGE}, true).
			Return(false, nil, nil)
		_ = bta

		tasks, total, err := svc.List(context.Background(),
			interfaces.BuildTasksQueryParams{CatalogID: "cat-other"})
		require.NoError(t, err)
		assert.Empty(t, tasks)
		assert.Zero(t, total)
	})

	t.Run("鉴权服务答不上来要报错,不能报成空页", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		svc, bta, cs := newSvc(ctrl)

		boom := httperrors.NewHTTPError(context.Background(), http.StatusInternalServerError,
			verrors.VegaBackend_InternalError_FilterResourcesFailed)
		cs.EXPECT().ListPermittedCatalogIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, boom)
		_ = bta

		_, _, err := svc.List(context.Background(), interfaces.BuildTasksQueryParams{})
		require.Error(t, err, "鉴权故障必须上抛")
		var httpErr *httperrors.HTTPError
		require.True(t, errors.As(err, &httpErr))
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	})
}
