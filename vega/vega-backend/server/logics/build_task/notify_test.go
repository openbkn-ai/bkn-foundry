// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package build_task

import (
	"context"
	"database/sql"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	mock_interfaces "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func notifyingService(t *testing.T) (*buildTaskService, *mock_interfaces.MockBuildTaskAccess, *notify.Recorder) {
	ctrl := gomock.NewController(t)
	bta := mock_interfaces.NewMockBuildTaskAccess(ctrl)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	cs := mock_interfaces.NewMockCatalogService(ctrl)
	recorder := notify.NewRecorder("vega-backend")
	rs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"res-1"}).
		Return(map[string]*interfaces.Resource{"res-1": {EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "orders"}}}, nil).AnyTimes()
	cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"cat-1"}).
		Return(map[string]*interfaces.Catalog{"cat-1": {EntityMetadata: interfaces.EntityMetadata{ID: "cat-1", Name: "mysql-prod"}}}, nil).AnyTimes()
	return &buildTaskService{bta: bta, rs: rs, cs: cs, np: recorder}, bta, recorder
}

func finishedTask(status, trigger string) *interfaces.BuildTask {
	return &interfaces.BuildTask{
		ID: "task-1", ResourceID: "res-1", CatalogID: "cat-1", Status: status, TriggerType: trigger,
		FinishTime: 1765432100123, Creator: interfaces.AccountInfo{ID: "u1", Type: "user"},
	}
}

func TestMarkFailedNotifiesTheCreator(t *testing.T) {
	svc, bta, recorder := notifyingService(t)
	bta.EXPECT().MarkFailed(gomock.Any(), nil, "task-1", "boom", gomock.Any(), gomock.Any()).Return(true, nil)
	bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(finishedTask("failed", "scheduled"), nil)

	changed, err := svc.InternalMarkFailed(context.Background(), nil, "task-1", "boom", nil)
	require.NoError(t, err)
	require.True(t, changed)
	published := recorder.Published()
	require.Len(t, published, 1)
	assert.Equal(t, "vega-backend.build_task.failed", published[0].Kind)
	assert.Equal(t, "索引构建任务失败：orders", published[0].FallbackTitle)
	assert.Equal(t, []string{"u1"}, published[0].Recipients)
	assert.NotContains(t, published[0].FallbackTitle, "boom", "the failure detail stays out")
}

func TestMarkCompletedNotifiesManualTasksOnly(t *testing.T) {
	svc, bta, recorder := notifyingService(t)
	bta.EXPECT().MarkCompleted(gomock.Any(), nil, "task-1", gomock.Any()).Return(true, nil).Times(2)
	bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(finishedTask("completed", "manual"), nil)
	bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(finishedTask("completed", "scheduled"), nil)

	_, err := svc.InternalMarkCompleted(context.Background(), nil, "task-1")
	require.NoError(t, err)
	_, err = svc.InternalMarkCompleted(context.Background(), nil, "task-1")
	require.NoError(t, err)
	published := recorder.Published()
	require.Len(t, published, 1)
	assert.Equal(t, "vega-backend.build_task.completed", published[0].Kind)
}

func TestKeysBuildsDoNotNotify(t *testing.T) {
	svc, bta, recorder := notifyingService(t)
	for _, status := range []string{"completed", "failed"} {
		task := finishedTask(status, "manual")
		task.ExecuteType = interfaces.BuildTaskExecuteTypeKeys
		bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(task, nil)
		svc.InternalNotifyFinished(context.Background(), "task-1")
	}
	assert.Empty(t, recorder.Published())
}

func TestNoNotificationWithoutAStateChange(t *testing.T) {
	svc, bta, recorder := notifyingService(t)
	bta.EXPECT().MarkFailed(gomock.Any(), nil, "task-1", "boom", gomock.Any(), gomock.Any()).Return(false, nil)
	// No GetByID: an unchanged task is not read again.

	changed, err := svc.InternalMarkFailed(context.Background(), nil, "task-1", "boom", nil)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, recorder.Published())
}

// Inside a transaction the caller publishes after the commit; the mark
// function must not publish a change that may still roll back.
func TestNoNotificationInsideATransaction(t *testing.T) {
	svc, bta, recorder := notifyingService(t)
	tx := &sql.Tx{}
	bta.EXPECT().MarkFailed(gomock.Any(), tx, "task-1", "boom", gomock.Any(), gomock.Any()).Return(true, nil)
	bta.EXPECT().MarkCompleted(gomock.Any(), tx, "task-1", gomock.Any()).Return(true, nil)

	_, err := svc.InternalMarkFailed(context.Background(), tx, "task-1", "boom", nil)
	require.NoError(t, err)
	_, err = svc.InternalMarkCompleted(context.Background(), tx, "task-1")
	require.NoError(t, err)
	assert.Empty(t, recorder.Published())

	bta.EXPECT().GetByID(gomock.Any(), "task-1").Return(finishedTask("failed", "manual"), nil)
	svc.InternalNotifyFinished(context.Background(), "task-1")
	assert.Len(t, recorder.Published(), 1)
}

func TestNotificationsOff(t *testing.T) {
	svc, bta, _ := notifyingService(t)
	svc.np = nil
	bta.EXPECT().MarkFailed(gomock.Any(), nil, "task-1", "boom", gomock.Any(), gomock.Any()).Return(true, nil)
	// No GetByID while notifications are off.

	_, err := svc.InternalMarkFailed(context.Background(), nil, "task-1", "boom", nil)
	require.NoError(t, err)
}
