// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package tasknotify tells the creator of a Vega task that it finished.
//
// A manual task notifies when it completes or fails. A scheduled task runs
// again and again, so it notifies only when it fails, and so does a semantic
// understanding task, which a project may create for many tables at once.
// The kinds and params are listed in docs/api/bkn-notify/kinds.md.
package tasknotify

import (
	"context"
	"net/url"
	"strconv"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/locale"
)

func init() { locale.Register() }

// Source is vega-backend's name in bkn-notify, its Helm chart name.
const Source = "vega-backend"

// Object is a kind of Vega task.
type Object struct {
	// Name is the object in the notification kind.
	Name string
	// Tab opens the task's list in Studio's task management page.
	Tab string
	// CompletedToo also notifies a manual task's completion.
	CompletedToo bool
}

// The task objects that notify.
var (
	BuildTask                 = Object{Name: "build_task", Tab: "index-build", CompletedToo: true}
	DiscoverTask              = Object{Name: "discover_task", Tab: "discover", CompletedToo: true}
	SemanticUnderstandingTask = Object{Name: "semantic_understanding_task", Tab: "semantic-understanding"}
)

// Task is what a notification needs from a finished task.
type Task struct {
	ID          string
	Status      string // completed or failed
	TriggerType string // manual, scheduled, or empty when the task has none
	FinishTime  int64
	Creator     interfaces.AccountInfo
	// ResourceName and CatalogName name what the task ran on; empty when
	// unknown.
	ResourceName string
	CatalogName  string
}

const (
	statusCompleted = "completed"
	statusFailed    = "failed"
	triggerManual   = "manual"
)

// Notification returns the notification for task, and false when the rules
// say not to notify.
func Notification(object Object, task Task) (notify.Notification, bool) {
	switch task.Status {
	case statusFailed:
	case statusCompleted:
		if !object.CompletedToo || task.TriggerType != triggerManual {
			return notify.Notification{}, false
		}
	default:
		return notify.Notification{}, false
	}
	// An app account has nobody to read the notification.
	if task.ID == "" || task.Creator.ID == "" || task.Creator.Type == interfaces.ACCESSOR_TYPE_APP {
		return notify.Notification{}, false
	}

	link := "/task-management?tab=" + object.Tab + "&task_id=" + url.QueryEscape(task.ID)
	params := map[string]string{}
	if task.ResourceName != "" {
		params["resource_name"] = task.ResourceName
	}
	if task.CatalogName != "" {
		params["catalog_name"] = task.CatalogName
	}
	actionID := "view_task"
	if task.Status == statusFailed {
		actionID = "view_failure"
	}
	action := notify.Action{ID: actionID, FallbackLabel: text("VegaBackend.Notify.Action."+actionID, nil), Link: link}
	return notify.Notification{
		Kind: Source + "." + object.Name + "." + task.Status,
		// A failed or stopped task can start again with the same ID, so the
		// finish time tells one run from the next.
		DedupKey:      task.ID + ":" + task.Status + ":" + strconv.FormatInt(task.FinishTime, 10),
		Recipients:    []string{task.Creator.ID},
		Params:        params,
		FallbackTitle: title(object, task),
		Link:          link,
		Actions:       []notify.Action{action},
	}, true
}

// title names what the task ran on: the resource, else the catalog. The
// failure detail stays out, as it may hold a connection string.
func title(object Object, task Task) string {
	name := task.ResourceName
	if name == "" {
		name = task.CatalogName
	}
	return text("VegaBackend.Notify.Title."+task.Status, map[string]any{
		"Task": text("VegaBackend.Notify.Task."+object.Name, nil),
		"Name": name,
	})
}

// text renders fallback text in the deployment's default language, which
// the locale tests keep complete; a gap falls back to the message ID.
func text(id string, data map[string]any) string {
	rendered, err := i18n.Render(i18n.DefaultLanguage, id, data)
	if err != nil {
		logger.Warnf("render notification text %s: %v", id, err)
		return id
	}
	return rendered
}

// Publish sends task's notification when the rules call for one. It must be
// called after the transaction that finished the task commits. A
// notification that breaks a field rule is logged and skipped: it never
// fails the task.
func Publish(ctx context.Context, pub notify.Publisher, object Object, task Task) {
	n, ok := Notification(object, task)
	if !ok {
		return
	}
	if err := pub.Publish(ctx, n); err != nil {
		logger.Warnf("skip notification for %s %s: %v", object.Name, task.ID, err)
	}
}
