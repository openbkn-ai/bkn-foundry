// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package tasknotify

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func task(status, trigger string) Task {
	return Task{
		ID: "task-1", Status: status, TriggerType: trigger, FinishTime: 1765432100123,
		Creator:      interfaces.AccountInfo{ID: "u1", Type: "user"},
		ResourceName: "orders", CatalogName: "mysql-prod",
	}
}

func TestWhichTasksNotify(t *testing.T) {
	cases := []struct {
		name   string
		object Object
		task   Task
		want   bool
	}{
		{"manual build completed", BuildTask, task("completed", "manual"), true},
		{"manual build failed", BuildTask, task("failed", "manual"), true},
		{"scheduled build completed", BuildTask, task("completed", "scheduled"), false},
		{"scheduled build failed", BuildTask, task("failed", "scheduled"), true},
		{"manual discovery completed", DiscoverTask, task("completed", "manual"), true},
		{"scheduled discovery completed", DiscoverTask, task("completed", "scheduled"), false},
		{"scheduled discovery failed", DiscoverTask, task("failed", "scheduled"), true},
		{"semantic completed", SemanticUnderstandingTask, task("completed", ""), false},
		{"semantic failed", SemanticUnderstandingTask, task("failed", ""), true},
		{"stopped", BuildTask, task("stopped", "manual"), false},
		{"cancelled", DiscoverTask, task("cancelled", "manual"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := Notification(tc.object, tc.task)
			assert.Equal(t, tc.want, ok)
		})
	}
}

func TestAppAccountsAndMissingCreatorsAreSkipped(t *testing.T) {
	app := task("failed", "manual")
	app.Creator = interfaces.AccountInfo{ID: "app-1", Type: "app"}
	_, ok := Notification(BuildTask, app)
	assert.False(t, ok)

	nobody := task("failed", "manual")
	nobody.Creator = interfaces.AccountInfo{}
	_, ok = Notification(BuildTask, nobody)
	assert.False(t, ok)
}

func TestFailedBuildTaskNotification(t *testing.T) {
	n, ok := Notification(BuildTask, task("failed", "scheduled"))
	require.True(t, ok)
	assert.Equal(t, "vega-backend.build_task.failed", n.Kind)
	assert.Equal(t, "task-1:failed:1765432100123", n.DedupKey)
	assert.Equal(t, []string{"u1"}, n.Recipients)
	assert.Equal(t, map[string]string{"resource_name": "orders", "catalog_name": "mysql-prod"}, n.Params)
	assert.Equal(t, "索引构建任务失败：orders", n.FallbackTitle)
	assert.Equal(t, "/task-management?tab=index-build&task_id=task-1", n.Link)
	assert.Equal(t, []notify.Action{{ID: "view_failure", FallbackLabel: "查看失败原因", Link: n.Link}}, n.Actions)
	assert.False(t, n.TodoReminder)
}

func TestCompletedDiscoveryTaskNotification(t *testing.T) {
	done := task("completed", "manual")
	done.ResourceName = ""
	n, ok := Notification(DiscoverTask, done)
	require.True(t, ok)
	assert.Equal(t, "vega-backend.discover_task.completed", n.Kind)
	assert.Equal(t, "数据发现任务完成：mysql-prod", n.FallbackTitle)
	assert.Equal(t, map[string]string{"catalog_name": "mysql-prod"}, n.Params)
	assert.Equal(t, "/task-management?tab=discover&task_id=task-1", n.Link)
	assert.Equal(t, "view_task", n.Actions[0].ID)
}

func TestTitleWithoutNames(t *testing.T) {
	failed := task("failed", "")
	failed.ResourceName, failed.CatalogName = "", ""
	n, ok := Notification(SemanticUnderstandingTask, failed)
	require.True(t, ok)
	assert.Equal(t, "语义理解任务失败", n.FallbackTitle)
	assert.Empty(t, n.Params)
	assert.Equal(t, "/task-management?tab=semantic-understanding&task_id=task-1", n.Link)
}

func TestEnglishDefaultLanguage(t *testing.T) {
	previous := i18n.DefaultLanguage
	i18n.DefaultLanguage = i18n.AmericanEnglish
	defer func() { i18n.DefaultLanguage = previous }()

	n, ok := Notification(BuildTask, task("failed", "manual"))
	require.True(t, ok)
	assert.Equal(t, "Index build task failed: orders", n.FallbackTitle)
	assert.Equal(t, "View failure", n.Actions[0].FallbackLabel)
}

func TestTaskIDIsEscapedInTheLink(t *testing.T) {
	odd := task("failed", "manual")
	odd.ID = "a&b c"
	n, ok := Notification(BuildTask, odd)
	require.True(t, ok)
	assert.Equal(t, "/task-management?tab=index-build&task_id=a%26b+c", n.Link)
}

// Every notification the rules build must pass bkn-notify's field rules.
func TestNotificationsAreValid(t *testing.T) {
	recorder := notify.NewRecorder(Source)
	for _, object := range []Object{BuildTask, DiscoverTask, SemanticUnderstandingTask} {
		for _, status := range []string{"completed", "failed"} {
			Publish(context.Background(), recorder, object, task(status, "manual"))
		}
	}
	assert.Len(t, recorder.Published(), 5)
}
