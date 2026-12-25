// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// repeatHarness calls the limit middleware as one interaction would, and counts what reaches
// the tool behind it.
type repeatHarness struct {
	t       *testing.T
	counter *repeatCounter
	reached int
	failing bool
}

func (h *repeatHarness) call(tool, interaction string, args map[string]any) *mcp.CallToolResult {
	h.t.Helper()
	arguments := map[string]any{"bkn_context": map[string]any{"interaction_id": interaction}}
	for key, value := range args {
		arguments[key] = value
	}
	req := mcpReq(arguments)
	req.Params.Name = tool
	result, err := repeatLimitMiddleware(h.counter)(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		h.reached++
		if h.failing {
			return mcp.NewToolResultError("answer"), nil
		}
		return mcp.NewToolResultText("answer"), nil
	})(context.Background(), req)
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

func TestRepeatedSearchesAreNoticedThenStopped(t *testing.T) {
	h := &repeatHarness{t: t, counter: newRepeatCounter()}
	for n := 1; n <= maxSearches; n++ {
		result := h.call(toolKeySearchSchema, "int-1", nil)
		if noticed := len(result.Content) > 1; result.IsError || noticed != (n >= noticeSearches) {
			t.Fatalf("search %d: notice = %v, error = %v", n, noticed, result.IsError)
		}
		if textOf(result, nil) != "answer" {
			t.Fatalf("search %d: the answer itself changed", n)
		}
	}
	// A listing counts with the searches, so switching tools does not start over.
	for _, tool := range []string{toolKeySearchSchema, toolKeyGetObjectTypes, toolKeyGetRelationTypes} {
		result := h.call(tool, "int-1", nil)
		if !result.IsError || !strings.Contains(resultText(result), fmt.Sprint(maxSearches)) {
			t.Fatalf("%s past the limit = %q, want a refusal", tool, resultText(result))
		}
	}
	if h.reached != maxSearches {
		t.Fatalf("%d calls reached the tools, want %d", h.reached, maxSearches)
	}
	if h.call(toolKeySearchSchema, "int-2", nil).IsError {
		t.Fatal("the next question starts from nothing")
	}
}

func TestReadingKnownConceptsIsNotLimited(t *testing.T) {
	h := &repeatHarness{t: t, counter: newRepeatCounter()}
	for name, call := range map[string]func() *mcp.CallToolResult{
		"by ids": func() *mcp.CallToolResult {
			return h.call(toolKeyGetObjectTypes, "int-1", map[string]any{"ids": []any{"ot-1"}})
		},
		"get_kn_detail": func() *mcp.CallToolResult { return h.call(toolKeyGetKnDetail, "int-1", nil) },
		"neither kind": func() *mcp.CallToolResult {
			return h.call(toolKeySearchSchema, "int-1", map[string]any{
				"search_scope": map[string]any{"include_object_types": false, "include_relation_types": false}})
		},
		"json": func() *mcp.CallToolResult {
			return h.call(toolKeySearchSchema, "int-1", map[string]any{"response_format": "json"})
		},
		"no interaction": func() *mcp.CallToolResult { return h.call(toolKeySearchSchema, "", nil) },
	} {
		for range maxSearches + 2 {
			if result := call(); result.IsError || len(result.Content) != 1 {
				t.Fatalf("%s: was counted as a search", name)
			}
		}
	}
}

// Off main the navigation shell tells the caller to list object types by page, and the
// relation types of known object types are read by id.
func TestListingsTheShellAsksForAreNotLimited(t *testing.T) {
	h := &repeatHarness{t: t, counter: newRepeatCounter()}
	for n := 1; n <= maxSearches+2; n++ {
		for tool, args := range map[string]map[string]any{
			toolKeyGetObjectTypes:   {"branch": "draft-1", "offset": n * 50},
			toolKeyGetRelationTypes: {"object_type_ids": []any{"ot-po"}},
		} {
			if result := h.call(tool, "int-1", args); result.IsError || len(result.Content) != 1 {
				t.Fatalf("%s, call %d: refused or noticed", tool, n)
			}
		}
	}
	// get_object_types has no object_type_ids and ignores it: it still lists main.
	for n := 1; n <= maxSearches; n++ {
		h.call(toolKeyGetObjectTypes, "int-2", map[string]any{"branch": "main", "offset": n * 50, "object_type_ids": []any{"ot-po"}})
	}
	if !h.call(toolKeyGetObjectTypes, "int-2", map[string]any{"branch": "main"}).IsError {
		t.Fatal("listing main by page is a search and stays limited")
	}
}

func TestManyQueriesAreNoticedAndNeverStopped(t *testing.T) {
	h := &repeatHarness{t: t, counter: newRepeatCounter(), failing: true}
	for n := 1; n <= noticeQueries+15; n++ {
		result := h.call(toolKeyRunCypher, "int-1", nil)
		if noticed := len(result.Content) > 1; noticed != (n >= noticeQueries) {
			t.Fatalf("query %d: notice = %v", n, noticed)
		}
	}
	if h.reached != noticeQueries+15 {
		t.Fatal("a query was refused")
	}
}

func TestRepeatCounterForgetsIdleInteractions(t *testing.T) {
	now := time.Now()
	counter := newRepeatCounter()
	counter.now = func() time.Time { return now }
	for i := range maxRepeatEntries {
		counter.add(fmt.Sprint(i), false)
	}
	now = now.Add(repeatIdleTTL + time.Second)
	if n := counter.add("0", false); n != 1 {
		t.Fatalf("an interaction idle past the limit counts %d, want 1", n)
	}
	if len(counter.entries) != 1 {
		t.Fatalf("%d entries kept, want the idle ones gone", len(counter.entries))
	}
	for i := range maxRepeatEntries {
		counter.add(fmt.Sprint(i), false)
	}
	if len(counter.entries) > maxRepeatEntries {
		t.Fatalf("%d entries, want at most %d", len(counter.entries), maxRepeatEntries)
	}
}
