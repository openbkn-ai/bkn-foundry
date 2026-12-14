// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import "github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

// taskNotifyZhCN holds the fallback text of task notifications; Studio
// renders its own text from the kind and params when it knows the kind.
var taskNotifyZhCN = i18n.I18nMessages{
	Locale: i18n.SimplifiedChinese,
	Messages: map[string]string{
		"VegaBackend.Notify.Task.build_task":                  "索引构建任务",
		"VegaBackend.Notify.Task.discover_task":               "数据发现任务",
		"VegaBackend.Notify.Task.semantic_understanding_task": "语义理解任务",
		"VegaBackend.Notify.Title.completed":                  "{{.Task}}完成{{if .Name}}：{{.Name}}{{end}}",
		"VegaBackend.Notify.Title.failed":                     "{{.Task}}失败{{if .Name}}：{{.Name}}{{end}}",
		"VegaBackend.Notify.Action.view_task":                 "查看任务",
		"VegaBackend.Notify.Action.view_failure":              "查看失败原因",
	},
}
