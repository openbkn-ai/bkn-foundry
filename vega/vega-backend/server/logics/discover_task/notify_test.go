// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package discover_task

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	mock_interfaces "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestDiscoverTaskNotifiesWhenItFinishes(t *testing.T) {
	ctrl := gomock.NewController(t)
	dta := mock_interfaces.NewMockDiscoverTaskAccess(ctrl)
	cs := mock_interfaces.NewMockCatalogService(ctrl)
	recorder := notify.NewRecorder("vega-backend")
	svc := &discoverTaskService{dta: dta, cs: cs, np: recorder}
	cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"cat-1"}).
		Return(map[string]*interfaces.Catalog{"cat-1": {EntityMetadata: interfaces.EntityMetadata{ID: "cat-1", Name: "mysql-prod"}}}, nil).AnyTimes()
	task := func(status, trigger string) *interfaces.DiscoverTask {
		return &interfaces.DiscoverTask{ID: "dt-1", CatalogID: "cat-1", Status: status, TriggerType: trigger,
			FinishTime: 1765432100123, Creator: interfaces.AccountInfo{ID: "u1", Type: "user"}}
	}
	ctx := context.Background()

	dta.EXPECT().MarkCompleted(gomock.Any(), "dt-1", gomock.Any(), gomock.Any()).Return(true, nil)
	dta.EXPECT().GetByID(gomock.Any(), "dt-1").Return(task("completed", "manual"), nil)
	_, err := svc.InternalMarkCompleted(ctx, "dt-1", nil)
	require.NoError(t, err)

	dta.EXPECT().MarkCompleted(gomock.Any(), "dt-1", gomock.Any(), gomock.Any()).Return(true, nil)
	dta.EXPECT().GetByID(gomock.Any(), "dt-1").Return(task("completed", "scheduled"), nil)
	_, err = svc.InternalMarkCompleted(ctx, "dt-1", nil)
	require.NoError(t, err)

	dta.EXPECT().MarkFailed(gomock.Any(), "dt-1", "boom", gomock.Any()).Return(true, nil)
	dta.EXPECT().GetByID(gomock.Any(), "dt-1").Return(task("failed", "scheduled"), nil)
	_, err = svc.InternalMarkFailed(ctx, "dt-1", "boom")
	require.NoError(t, err)

	dta.EXPECT().MarkFailed(gomock.Any(), "dt-1", "boom", gomock.Any()).Return(false, nil)
	_, err = svc.InternalMarkFailed(ctx, "dt-1", "boom")
	require.NoError(t, err)

	published := recorder.Published()
	require.Len(t, published, 2)
	assert.Equal(t, "vega-backend.discover_task.completed", published[0].Kind)
	assert.Equal(t, "数据发现任务完成：mysql-prod", published[0].FallbackTitle)
	assert.Equal(t, "vega-backend.discover_task.failed", published[1].Kind)
	assert.Equal(t, "dt-1:failed:1765432100123", published[1].DedupKey)
}
