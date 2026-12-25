// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// listingBknBackend answers a listing and records the window it was asked for,
// which is the part a caller's paging inputs have to survive into.
type listingBknBackend struct {
	stubMetricBknBackend
	total      int64
	gotOffset  int
	gotLimit   int
	listCalls  int
	byIDCalls  int
	namedByIDs []string
	// comment, when set, is every listed or read object type's comment.
	comment string
}

type branchListingBknBackend struct {
	*listingBknBackend
	interfaces.BranchBknBackendAccess
	gotBranch string
}

func (s *branchListingBknBackend) ListObjectTypesBranch(ctx context.Context, knID, branch string, offset, limit int) (*interfaces.ObjectTypePage, error) {
	s.gotBranch = branch
	return s.ListObjectTypes(ctx, knID, offset, limit)
}

func TestGetObjectTypesListingUsesRequestedBranch(t *testing.T) {
	bkn := &branchListingBknBackend{listingBknBackend: &listingBknBackend{total: 1}}
	handler := handleGetObjectTypes(bkn, nil)
	result, err := handler(context.Background(), mcpReq(map[string]any{
		"kn_id": "kn-001", "branch": "release", "response_format": "json",
	}))
	if err != nil || result.IsError || bkn.gotBranch != "release" {
		t.Fatalf("branch=%q err=%v result=%+v", bkn.gotBranch, err, result)
	}
}

func (s *listingBknBackend) ListObjectTypes(_ context.Context, _ string, offset, limit int) (*interfaces.ObjectTypePage, error) {
	s.listCalls++
	s.gotOffset, s.gotLimit = offset, limit
	entries := make([]*interfaces.ObjectType, 0, limit)
	for i := offset; i < offset+limit && int64(i) < s.total; i++ {
		// With fields, because a listed entry carries what naming its id would
		// have carried -- the adapter reads the window and then reads it in full.
		entries = append(entries, &interfaces.ObjectType{ID: fmt.Sprintf("ot-%04d", i), Comment: s.comment,
			DataSource:     &interfaces.ResourceInfo{Type: "resource", ID: "res"},
			DataProperties: []*interfaces.DataProperty{{Name: "id", Type: "string"}}})
	}
	return &interfaces.ObjectTypePage{Entries: entries, TotalCount: s.total, Scanned: len(entries)}, nil
}

func (s *listingBknBackend) GetObjectTypeDetail(_ context.Context, _ string, ids []string, _ bool) ([]*interfaces.ObjectType, error) {
	s.byIDCalls++
	s.namedByIDs = ids
	out := make([]*interfaces.ObjectType, 0, len(ids))
	for _, id := range ids {
		out = append(out, &interfaces.ObjectType{ID: id, Comment: s.comment, DataSource: &interfaces.ResourceInfo{Type: "resource", ID: "res"}})
	}
	return out, nil
}

func callGetObjectTypes(t *testing.T, bkn *listingBknBackend, args map[string]any) map[string]any {
	t.Helper()
	// With a permission plan that admits the stub's property, so what the filter
	// drops is the caller's authorization and not the harness's silence.
	schemaAccess := &mcpObjectSchemaAccessStub{permissions: map[string]interfaces.PropertyAccessLevel{
		"id": interfaces.PropertyAccessFull,
	}}
	handler := handleGetObjectTypes(bkn, schemaAccess)
	args["response_format"] = "json"
	result, err := handler(context.Background(), mcpReq(args))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected tool error: %+v", result)
	}
	return resultToMap(t, result)
}

// The gap #1889 reported: past get_kn_detail's caps the concept arrays are
// withheld, and nothing on this surface could produce an object type id. Without
// ids, get_object_types now lists instead of refusing.
func TestGetObjectTypesWithoutIDsListsAPage(t *testing.T) {
	bkn := &listingBknBackend{total: 1000}
	m := callGetObjectTypes(t, bkn, map[string]any{"kn_id": "kn-001"})

	if bkn.listCalls != 1 || bkn.byIDCalls != 0 {
		t.Fatalf("list=%d byID=%d, want the listing path alone", bkn.listCalls, bkn.byIDCalls)
	}
	if bkn.gotOffset != 0 || bkn.gotLimit != interfaces.DefaultObjectTypePageSize {
		t.Fatalf("window = offset %d limit %d, want 0/%d", bkn.gotOffset, bkn.gotLimit, interfaces.DefaultObjectTypePageSize)
	}
	got, _ := m["object_types"].([]any)
	if len(got) != interfaces.DefaultObjectTypePageSize {
		t.Fatalf("page carried %d object types, want %d", len(got), interfaces.DefaultObjectTypePageSize)
	}
	if m["total_count"] != float64(1000) {
		t.Fatalf("total_count = %v, want 1000", m["total_count"])
	}
	if m["next_offset"] != float64(interfaces.DefaultObjectTypePageSize) {
		t.Fatalf("next_offset = %v, want %d", m["next_offset"], interfaces.DefaultObjectTypePageSize)
	}
}

// The walk has to end. A caller that derives offset+len would loop forever on a
// total it cannot see move, which is why the server says when to stop.
func TestGetObjectTypesLastPageHasNoNextOffset(t *testing.T) {
	bkn := &listingBknBackend{total: 25}
	m := callGetObjectTypes(t, bkn, map[string]any{"kn_id": "kn-001", "offset": 20, "limit": 20})

	got, _ := m["object_types"].([]any)
	if len(got) != 5 {
		t.Fatalf("last page carried %d, want 5", len(got))
	}
	if next, present := m["next_offset"]; present {
		t.Fatalf("the walk is over; next_offset should be absent, got %v", next)
	}
	if m["total_count"] != float64(25) {
		t.Fatalf("total_count = %v, want 25", m["total_count"])
	}
}

// A page is bounded whatever the caller asks for: every entry is a full
// definition and every page costs one property-plan fan-out.
func TestGetObjectTypesClampsThePageWindow(t *testing.T) {
	bkn := &listingBknBackend{total: 5000}
	m := callGetObjectTypes(t, bkn, map[string]any{"kn_id": "kn-001", "limit": 9999, "offset": -5})

	if bkn.gotLimit != interfaces.MaxObjectTypePageSize {
		t.Fatalf("limit = %d, want it clamped to %d", bkn.gotLimit, interfaces.MaxObjectTypePageSize)
	}
	if bkn.gotOffset != 0 {
		t.Fatalf("offset = %d, want a negative offset read as the start", bkn.gotOffset)
	}
	// A page shorter than the one asked for, with nothing said about it, reads as a
	// network that ran out.
	notice, _ := m["notice"].(string)
	if !strings.Contains(notice, "9999") || !strings.Contains(notice, fmt.Sprint(interfaces.MaxObjectTypePageSize)) {
		t.Fatalf("a cut-down limit must be said out loud, got %q", notice)
	}
}

// The notice is for a request that was not honoured, so an ordinary page must not
// carry one -- a notice on every call is not a notice.
func TestGetObjectTypesPageWithinTheLimitSaysNothing(t *testing.T) {
	bkn := &listingBknBackend{total: 5000}
	for _, args := range []map[string]any{
		{"kn_id": "kn-001"},
		{"kn_id": "kn-001", "limit": interfaces.MaxObjectTypePageSize},
		{"kn_id": "kn-001", "limit": 5, "offset": 10},
	} {
		if got, present := callGetObjectTypes(t, bkn, args)["notice"]; present {
			t.Fatalf("%v: nothing was narrowed, got notice %v", args, got)
		}
	}
}

// Naming ids is the precise request and stays the primary path; the paging
// inputs are meaningless there and must not divert it.
func TestGetObjectTypesWithIDsIgnoresPaging(t *testing.T) {
	bkn := &listingBknBackend{total: 1000}
	m := callGetObjectTypes(t, bkn, map[string]any{
		"kn_id": "kn-001", "ids": []any{"ot-a", "ot-b"}, "offset": 400, "limit": 100})

	if bkn.listCalls != 0 || bkn.byIDCalls != 1 {
		t.Fatalf("list=%d byID=%d, want the by-id path alone", bkn.listCalls, bkn.byIDCalls)
	}
	if len(bkn.namedByIDs) != 2 || bkn.namedByIDs[0] != "ot-a" {
		t.Fatalf("ids reached the backend as %v", bkn.namedByIDs)
	}
	for _, field := range []string{"total_count", "next_offset"} {
		if got, present := m[field]; present {
			t.Fatalf("%s belongs to a listing, not a by-id read, got %v", field, got)
		}
	}
}

// A listed page is an index and costs nothing per object type. It used to cost a
// property-plan read each -- for properties the index does not carry -- which is
// what made a page of twenty take about twenty seconds on a large network.
func TestListedPageCostsNothingPerObjectType(t *testing.T) {
	bkn := &listingBknBackend{total: 1000}
	access := &countingSchemaAccess{}
	handler := handleGetObjectTypes(bkn, access)
	result, err := handler(context.Background(), mcpReq(map[string]any{
		"kn_id": "kn-001", "response_format": "json", "limit": 50,
	}))
	if err != nil || result.IsError {
		t.Fatalf("unexpected failure: %v %+v", err, result)
	}
	if access.calls.Load() != 0 {
		t.Fatalf("read %d object type schemas for an index that carries no properties", access.calls.Load())
	}
	got, _ := resultToMap(t, result)["object_types"].([]any)
	if len(got) != 50 {
		t.Fatalf("got %d index entries, want 50", len(got))
	}
	// An index entry is something to choose by and then name.
	first, _ := got[0].(map[string]any)
	if first["id"] == nil {
		t.Fatalf("an index entry without an id is not one: %v", first)
	}
}

// The drill-down #1908 measured at about a second per object type. What
// get_object_types itself owes per object type is one property-plan read and
// nothing more: the definitions and the metrics are one batched read each, however
// many ids are named. The seconds were spent inside that one read -- in bkn-safe's
// proxy authorization behind Vega's resource schema (#1906) -- so this pins the
// count that makes the call's cost the price of a read, not a multiple of it.
func TestGetObjectTypesByIDCostsOneSchemaReadPerObjectType(t *testing.T) {
	for _, n := range []int{1, 10, 50} {
		bkn := &listingBknBackend{}
		access := &countingSchemaAccess{}
		handler := handleGetObjectTypes(bkn, access)
		ids := make([]any, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("ot-%04d", i)
		}
		result, err := handler(context.Background(), mcpReq(map[string]any{
			"kn_id": "kn-001", "ids": ids, "response_format": "json",
		}))
		if err != nil || result.IsError {
			t.Fatalf("%d ids: unexpected failure: %v %+v", n, err, result)
		}
		if bkn.byIDCalls != 1 || bkn.listCalls != 0 {
			t.Fatalf("%d ids: definition reads byID=%d list=%d, want one batched read", n, bkn.byIDCalls, bkn.listCalls)
		}
		if got := access.calls.Load(); got != int64(n) {
			t.Fatalf("%d ids: %d schema reads, want exactly one per object type", n, got)
		}
		if got, _ := resultToMap(t, result)["object_types"].([]any); len(got) != n {
			t.Fatalf("%d ids: got %d object types back", n, len(got))
		}
	}
}

// A model carries every listed page in its context for all later steps, so a listing gives it
// ids and names only, many to a page. A program that asks for JSON gets the whole entries.
func TestGetObjectTypesListsNamesForAModel(t *testing.T) {
	setAsideObjectPageBound(t, 6000)
	bkn := &listingBknBackend{total: 60, comment: strings.Repeat("c", 100)}
	model := callObjectTypesRaw(t, bkn, map[string]any{"kn_id": "kn-001", "limit": 60})
	text := model.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, "object_types[#60]{id,name}:") || strings.Contains(text, "ccc") || strings.Contains(text, "data_source") {
		t.Errorf("a model's page = %.300s, want 60 ids with names and nothing else", text)
	}
	structured, _ := json.Marshal(model.StructuredContent)
	if strings.Contains(string(structured), "data_source") {
		t.Errorf("structuredContent = %.300s, want no data_source: null would say the type is unbound", structured)
	}

	program := callObjectTypesRaw(t, bkn, map[string]any{"kn_id": "kn-001", "limit": 60, "response_format": "json"})
	if text := program.Content[0].(mcp.TextContent).Text; !strings.Contains(text, "data_source") || !strings.Contains(text, "next_offset") {
		t.Errorf("a program's page = %.300s, want whole entries, cut at the size bound", text)
	}
}
