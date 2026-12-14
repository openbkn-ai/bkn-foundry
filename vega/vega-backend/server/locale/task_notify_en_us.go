// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import "github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

// taskNotifyEnUS holds the fallback text of task notifications; Studio
// renders its own text from the kind and params when it knows the kind.
var taskNotifyEnUS = i18n.I18nMessages{
	Locale: i18n.AmericanEnglish,
	Messages: map[string]string{
		"VegaBackend.Notify.Task.build_task":                  "Index build task",
		"VegaBackend.Notify.Task.discover_task":               "Discovery task",
		"VegaBackend.Notify.Task.semantic_understanding_task": "Semantic understanding task",
		"VegaBackend.Notify.Title.completed":                  "{{.Task}} completed{{if .Name}}: {{.Name}}{{end}}",
		"VegaBackend.Notify.Title.failed":                     "{{.Task}} failed{{if .Name}}: {{.Name}}{{end}}",
		"VegaBackend.Notify.Action.view_task":                 "View task",
		"VegaBackend.Notify.Action.view_failure":              "View failure",
	},
}
