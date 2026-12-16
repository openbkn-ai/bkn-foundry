// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package semantic_understanding_task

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

func TestSemanticTaskNotifiesOnlyFailures(t *testing.T) {
	ctrl := gomock.NewController(t)
	suta := mock_interfaces.NewMockSemanticUnderstandingTaskAccess(ctrl)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	cs := mock_interfaces.NewMockCatalogService(ctrl)
	recorder := notify.NewRecorder("vega-backend")
	svc := &semanticUnderstandingTaskService{suta: suta, rs: rs, cs: cs, np: recorder}

	suta.EXPECT().MarkFailed(gomock.Any(), "st-1", "agent failed", gomock.Any()).Return(true, nil)
	suta.EXPECT().GetByID(gomock.Any(), nil, "st-1").Return(&interfaces.SemanticUnderstandingTask{
		ID: "st-1", CatalogID: "cat-1", ResourceID: "res-1", Status: "failed", FinishTime: 1765432100123,
		Creator: interfaces.AccountInfo{ID: "u1", Type: "user"},
	}, nil)
	rs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"res-1"}).
		Return(map[string]*interfaces.Resource{"res-1": {EntityMetadata: interfaces.EntityMetadata{ID: "res-1", Name: "orders"}}}, nil)
	cs.EXPECT().InternalGetByIDs(gomock.Any(), []string{"cat-1"}).
		Return(map[string]*interfaces.Catalog{"cat-1": {EntityMetadata: interfaces.EntityMetadata{ID: "cat-1", Name: "mysql-prod"}}}, nil)

	_, err := svc.InternalMarkFailed(context.Background(), "st-1", "agent failed")
	require.NoError(t, err)
	published := recorder.Published()
	require.Len(t, published, 1)
	assert.Equal(t, "vega-backend.semantic_understanding_task.failed", published[0].Kind)
	assert.Equal(t, "语义理解任务失败：orders", published[0].FallbackTitle)
	assert.Equal(t, "/task-management?tab=semantic-understanding&task_id=st-1", published[0].Link)
}
