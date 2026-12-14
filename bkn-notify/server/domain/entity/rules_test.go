// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import (
	"errors"
	"strings"
	"testing"
)

func validPublication() Publication {
	return Publication{
		Source:        "vega-backend",
		Kind:          "vega-backend.build_task.failed",
		DedupKey:      "task-1:failed:2026-12-11T00:00:00Z",
		Recipients:    []string{"u1"},
		Params:        map[string]string{"task_name": "orders"},
		FallbackTitle: "Index build failed",
		Link:          "/vega/build-tasks/task-1",
		Actions:       []Action{{ID: "view", FallbackLabel: "View", Link: "/vega/build-tasks/task-1?tab=log"}},
	}
}

func reasonOf(t *testing.T, err error) (string, string) {
	t.Helper()
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("want a ValidationError, got %v", err)
	}
	return verr.Field, verr.Reason
}

func TestPublicationValidate(t *testing.T) {
	if err := validPublication().Validate(); err != nil {
		t.Fatalf("valid publication rejected: %v", err)
	}
	cases := []struct {
		name   string
		change func(*Publication)
		field  string
		reason string
	}{
		{"no source", func(p *Publication) { p.Source = "" }, "source", ReasonRequired},
		{"upper source", func(p *Publication) { p.Source = "Vega" }, "source", ReasonCharset},
		{"long source", func(p *Publication) { p.Source = strings.Repeat("a", MaxSource+1) }, "source", ReasonTooLong},
		{"no kind", func(p *Publication) { p.Kind = "" }, "kind", ReasonRequired},
		{"foreign kind", func(p *Publication) { p.Kind = "bkn-safe.access.requested" }, "kind", ReasonNamespace},
		{"source prefix only", func(p *Publication) { p.Kind = "vega-backend." }, "kind", ReasonNamespace},
		{"prefix without dot", func(p *Publication) { p.Kind = "vega-backend-x.failed" }, "kind", ReasonNamespace},
		{"kind charset", func(p *Publication) { p.Kind = "vega-backend.Failed" }, "kind", ReasonCharset},
		{"no dedup key", func(p *Publication) { p.DedupKey = "" }, "dedup_key", ReasonRequired},
		{"dedup key non-ascii", func(p *Publication) { p.DedupKey = "任务" }, "dedup_key", ReasonCharset},
		{"long dedup key", func(p *Publication) { p.DedupKey = strings.Repeat("k", MaxDedupKey+1) }, "dedup_key", ReasonTooLong},
		{"no recipients", func(p *Publication) { p.Recipients = nil }, "recipients", ReasonRequired},
		{"empty recipient", func(p *Publication) { p.Recipients = []string{""} }, "recipients", ReasonRequired},
		{"too many recipients", func(p *Publication) { p.Recipients = make([]string, MaxRecipients+1) }, "recipients", ReasonTooMany},
		{"recipient control char", func(p *Publication) { p.Recipients = []string{"u\n1"} }, "recipients", ReasonCharset},
		{"big params", func(p *Publication) { p.Params = map[string]string{"a": strings.Repeat("x", MaxParamsBytes)} }, "params", ReasonTooLong},
		{"empty param key", func(p *Publication) { p.Params = map[string]string{"": "x"} }, "params", ReasonRequired},
		{"blank title", func(p *Publication) { p.FallbackTitle = "  " }, "fallback_title", ReasonRequired},
		{"long title", func(p *Publication) { p.FallbackTitle = strings.Repeat("长", MaxFallbackTitle+1) }, "fallback_title", ReasonTooLong},
		{"absolute link", func(p *Publication) { p.Link = "https://evil.example/x" }, "link", ReasonLink},
		{"three actions", func(p *Publication) {
			p.Actions = []Action{{ID: "a", FallbackLabel: "A", Link: "/a"}, {ID: "b", FallbackLabel: "B", Link: "/b"}, {ID: "c", FallbackLabel: "C", Link: "/c"}}
		}, "actions", ReasonTooMany},
		{"duplicate action", func(p *Publication) {
			p.Actions = []Action{{ID: "a", FallbackLabel: "A", Link: "/a"}, {ID: "a", FallbackLabel: "B", Link: "/b"}}
		}, "actions.id", ReasonDuplicate},
		{"action id charset", func(p *Publication) { p.Actions[0].ID = "View" }, "actions.id", ReasonCharset},
		{"action without link", func(p *Publication) { p.Actions[0].Link = "" }, "actions.link", ReasonRequired},
		{"action bad link", func(p *Publication) { p.Actions[0].Link = "//evil.example" }, "actions.link", ReasonLink},
		{"long label", func(p *Publication) { p.Actions[0].FallbackLabel = strings.Repeat("长", MaxFallbackLabel+1) }, "actions.fallback_label", ReasonTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validPublication()
			tc.change(&p)
			field, reason := reasonOf(t, p.Validate())
			if field != tc.field || reason != tc.reason {
				t.Fatalf("got %s/%s, want %s/%s", field, reason, tc.field, tc.reason)
			}
		})
	}
}

func TestPublicationOptionalFields(t *testing.T) {
	p := validPublication()
	p.Link, p.Actions, p.Params = "", nil, nil
	if err := p.Validate(); err != nil {
		t.Fatalf("optional fields left out: %v", err)
	}
	p.FallbackTitle = strings.Repeat("长", MaxFallbackTitle)
	if err := p.Validate(); err != nil {
		t.Fatalf("title at the limit counts characters, not bytes: %v", err)
	}
}

func TestValidateLink(t *testing.T) {
	good := []string{"/", "/vega/tasks/1", "/a/b?x=1#frag", "/a/%E4%BB%BB%E5%8A%A1", "/a/..b/c", "/a?next=../x", "/a/x%2Fy", "/a?next=//x"}
	for _, link := range good {
		if err := ValidateLink(link); err != nil {
			t.Errorf("%q rejected: %v", link, err)
		}
	}
	bad := []string{
		"", "vega/tasks", "//evil.example", "/%2f%2fevil.example", "/%2F/evil.example", "https://evil.example", "javascript:alert(1)",
		"/a/../b", "/..", "/a/%2e%2e/b", "/a/%2E%2e", "/a/x%2F..%2Fy", "/a\\b", "/a%5Cb",
		"/a\tb", "/a%0Ab", "/a%zz", "/a\x7f", "/" + strings.Repeat("a", MaxLink),
	}
	for _, link := range bad {
		if err := ValidateLink(link); err == nil {
			t.Errorf("%q accepted", link)
		}
	}
}

func TestClosingValidate(t *testing.T) {
	closing := Closing{Source: "bkn-safe", DedupKey: "access:1"}
	if err := closing.Validate(); err != nil {
		t.Fatalf("closing without recipients rejected: %v", err)
	}
	closing.Recipients = []string{"u1"}
	if err := closing.Validate(); err != nil {
		t.Fatalf("closing with recipients rejected: %v", err)
	}
	closing.Recipients = []string{}
	if field, reason := reasonOf(t, closing.Validate()); field != "recipients" || reason != ReasonRequired {
		t.Fatalf("empty recipients list: got %s/%s", field, reason)
	}
}

func TestValidateSelection(t *testing.T) {
	cases := []struct {
		name      string
		sel       Selection
		allowAll  bool
		needUntil bool
		field     string
	}{
		{"ids", Selection{IDs: []uint64{1}}, true, true, ""},
		{"all with until", Selection{All: true, UntilID: 9}, true, true, ""},
		{"all without until", Selection{All: true}, true, true, "until_id"},
		{"all where purge allows it", Selection{All: true}, true, false, ""},
		{"all not allowed", Selection{All: true, UntilID: 9}, false, false, "all"},
		{"all with ids", Selection{All: true, UntilID: 9, IDs: []uint64{1}}, true, true, "ids"},
		{"until without all", Selection{IDs: []uint64{1}, UntilID: 9}, true, true, "until_id"},
		{"nothing", Selection{}, true, true, "ids"},
		{"too many", Selection{IDs: make([]uint64, MaxBatchIDs+1)}, true, true, "ids"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSelection(tc.sel, tc.allowAll, tc.needUntil)
			if tc.field == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			if field, _ := reasonOf(t, err); field != tc.field {
				t.Fatalf("field %s, want %s", field, tc.field)
			}
		})
	}
}

func TestUniqueRecipients(t *testing.T) {
	got := UniqueRecipients([]string{"b", "a", "b", "c", "a"})
	if strings.Join(got, ",") != "b,a,c" {
		t.Fatalf("got %v", got)
	}
}
