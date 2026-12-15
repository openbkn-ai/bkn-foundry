// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import (
	"testing"
	"time"
)

func TestMergeLink(t *testing.T) {
	for link, want := range map[string]string{
		"":                             "",
		"/evals":                       "/evals",
		"/evals?tab=runs&run_id=7":     "/evals?tab=runs&run_id=7",
		"/evals#latest":                "/evals",
		"/evals?run_id=7#log":          "/evals?run_id=7",
		"/evals#a?b":                   "/evals",
		"/evals?":                      "/evals?",
		"/workshop/apps/a1/run?task=9": "/workshop/apps/a1/run?task=9",
	} {
		if got := MergeLink(link); got != want {
			t.Errorf("MergeLink(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestMergeKey(t *testing.T) {
	base := Publication{
		Source:        "vega-backend",
		Kind:          "vega-backend.build_task.failed",
		DedupKey:      "task-7:failed:1",
		Recipients:    []string{"u1"},
		Params:        map[string]string{"task_name": "orders"},
		FallbackTitle: "Index build failed: orders",
		Link:          "/task-management?tab=index-build&task_id=task-7",
	}
	key := MergeKey(base)
	if len(key) != 64 {
		t.Fatalf("merge key %q", key)
	}

	same := base
	same.DedupKey, same.Recipients, same.Params = "task-7:failed:2", []string{"u2"}, map[string]string{"run": "2"}
	same.Link = "/task-management?tab=index-build&task_id=task-7#log"
	if MergeKey(same) != key {
		t.Error("dedup key, recipients, params or fragment changed the merge key")
	}

	for name, change := range map[string]func(*Publication){
		"source":     func(p *Publication) { p.Source = "bkn-safe" },
		"kind":       func(p *Publication) { p.Kind = "vega-backend.build_task.completed" },
		"title":      func(p *Publication) { p.FallbackTitle = "Index build failed: customers" },
		"link path":  func(p *Publication) { p.Link = "/task-management/x?tab=index-build&task_id=task-7" },
		"link query": func(p *Publication) { p.Link = "/task-management?tab=index-build&task_id=task-8" },
		"no link":    func(p *Publication) { p.Link = "" },
		"part shift": func(p *Publication) {
			p.Kind, p.FallbackTitle = "vega-backend.build_task.failedIndex", " build failed: orders"
		},
	} {
		p := base
		change(&p)
		if MergeKey(p) == key {
			t.Errorf("%s: same merge key", name)
		}
	}

	todo := base
	todo.TodoReminder = true
	if MergeKey(todo) != "" {
		t.Error("a todo reminder has a merge key")
	}
}

func TestTakesRepeat(t *testing.T) {
	now := time.Now()
	open := Notification{ID: 1, MergeKey: "k", RepeatCount: 1}
	if !open.TakesRepeat() {
		t.Fatal("an open unread notification does not take repeats")
	}
	seen := open
	seen.SeenAt = &now
	if !seen.TakesRepeat() {
		t.Error("a seen notification does not take repeats")
	}
	for name, change := range map[string]func(*Notification){
		"no merge key": func(n *Notification) { n.MergeKey = "" },
		"todo":         func(n *Notification) { n.TodoReminder = true },
		"read":         func(n *Notification) { n.ReadAt = &now },
		"deleted":      func(n *Notification) { n.DeletedAt = &now },
		"closed":       func(n *Notification) { n.ClosedAt = &now },
		"hidden":       func(n *Notification) { n.SupersededBy = 2 },
	} {
		n := open
		change(&n)
		if n.TakesRepeat() {
			t.Errorf("%s notification takes repeats", name)
		}
	}
}
