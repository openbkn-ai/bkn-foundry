// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// apiPagingVega is an HTTP API resource of total rows whose paging rule allows
// at most maxLimit rows a page and defaults to defaultLimit. Like Vega, it
// numbers pages by their size unless byOffset is set, so an offset inside a page
// is refused. A zero maxLimit is an API without paging.
type apiPagingVega struct {
	interfaces.VegaBackendAccess
	total, defaultLimit, maxLimit int
	byOffset                      bool
	requests                      []interfaces.ResourceDataPagingRequest
	pages                         []int
	cursors, closed               int
}

func (v *apiPagingVega) GetResourceSchema(context.Context, string) (*interfaces.ResourceSchemaResponse, error) {
	return nil, fmt.Errorf("not used")
}

func (v *apiPagingVega) CloseResourceDataCursor(_ context.Context, cursor string) error {
	if cursor != "" {
		v.closed++
		v.cursors--
	}
	return nil
}

func (v *apiPagingVega) QueryResourceData(_ context.Context, _ string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	v.requests = append(v.requests, params.Paging)
	refuse := func(details string) (*interfaces.DatasetQueryResponse, error) {
		return nil, interfaces.NewVegaDownstreamError(http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"`+details+`","metadata":{"stage":"request"}}`)
	}
	limit, offset := params.Paging.Limit, params.Paging.Offset
	if params.Paging.Cursor != "" {
		if _, err := fmt.Sscanf(params.Paging.Cursor, "%d/%d", &offset, &limit); err != nil {
			return nil, err
		}
		v.cursors--
	}
	switch {
	case v.maxLimit == 0 && (limit != 0 || offset != 0):
		return refuse("this API Resource does not support paging")
	case v.maxLimit == 0:
		limit = v.total
	case limit > v.maxLimit:
		return refuse("API paging limit exceeds the Resource maximum")
	case limit == 0:
		limit = v.defaultLimit
	}
	if v.maxLimit > 0 && !v.byOffset && offset%limit != 0 {
		return refuse("API offset must align with the effective page size")
	}
	end := min(offset+limit, v.total)
	response := &interfaces.DatasetQueryResponse{TotalCount: new(int64(v.total)), QuerySource: "source",
		Paging: &interfaces.ResourceDataPagingResponse{}}
	for id := offset; id < end; id++ {
		response.Entries = append(response.Entries, map[string]any{"customer_id": id})
	}
	v.pages = append(v.pages, len(response.Entries))
	if end < v.total && (params.Paging.Mode == interfaces.ResourceDataPagingModeCursor || params.Paging.Cursor != "") {
		response.Paging.NextCursor = new(fmt.Sprintf("%d/%d", end, limit))
		v.cursors++
	}
	return response, nil
}

// Regression for #3765: an internal read's limit is not a page size, so it is
// filled from pages the API accepts.
func TestInternalReadFollowsAPIPages(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		total, maxLimit, limit, offset  int
		wantRows, wantPages, wantClosed int
	}{
		{name: "rows run out", total: 25, maxLimit: 10, limit: 2000, wantRows: 25, wantPages: 3},
		{name: "one page of 100 holds them", total: 68, maxLimit: 100, limit: 2000, wantRows: 68, wantPages: 1},
		{name: "limit inside a page", total: 95, maxLimit: 10, limit: 25, wantRows: 25, wantPages: 3, wantClosed: 1},
		{name: "offset kept", total: 25, maxLimit: 10, limit: 2000, offset: 20, wantRows: 5, wantPages: 1},
		{name: "offset past the end", total: 25, maxLimit: 10, limit: 2000, offset: 90, wantPages: 1},
		{name: "accepted limit is one read", total: 25, maxLimit: 10, limit: 10, wantRows: 10, wantPages: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &apiPagingVega{total: tc.total, defaultLimit: tc.maxLimit, maxLimit: tc.maxLimit}
			service := resourcePagingService(t, vega, 1)
			query := resourcePagingQuery(tc.limit)
			query.Offset, query.FollowPages = tc.offset, true
			got, err := service.GetObjectsByObjectTypeID(resourcePagingContext(), query)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Datas) != tc.wantRows || len(vega.pages) != tc.wantPages || vega.closed != tc.wantClosed {
				t.Fatalf("rows=%d pages=%v closed=%d", len(got.Datas), vega.pages, vega.closed)
			}
			for i, row := range got.Datas {
				if row["id"] != tc.offset+i {
					t.Fatalf("row %d = %v", i, row)
				}
			}
			if got.TotalCount == nil || *got.TotalCount != int64(tc.total) || got.Cursor != "" {
				t.Fatalf("total=%v cursor=%q", got.TotalCount, got.Cursor)
			}
		})
	}
}

// Regression for #3784: a caller's offset counts rows, so it may fall inside a
// page of the size the API pages by.
func TestInternalReadStartsInsideAnAPIPage(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		total, defaultLimit, maxLimit int
		byOffset                      bool
		limit, offset, wantRows       int
		wantPages                     []int
	}{
		{name: "issue: accepted size", total: 130, defaultLimit: 30, maxLimit: 100, limit: 100, offset: 100, wantRows: 30, wantPages: []int{30}},
		{name: "issue: offset 101", total: 130, defaultLimit: 30, maxLimit: 100, limit: 101, offset: 101, wantRows: 29, wantPages: []int{30, 30, 10}},
		{name: "issue: offset 110", total: 130, defaultLimit: 30, maxLimit: 100, limit: 110, offset: 110, wantRows: 20, wantPages: []int{30, 30, 10}},
		{name: "issue: offset on a page boundary", total: 130, defaultLimit: 30, maxLimit: 100, limit: 120, offset: 120, wantRows: 10, wantPages: []int{10}},
		{name: "issue: offset 125", total: 130, defaultLimit: 30, maxLimit: 100, limit: 125, offset: 125, wantRows: 5, wantPages: []int{30, 10}},
		{name: "accepted limit, offset in the first page", total: 130, defaultLimit: 30, maxLimit: 100, limit: 50, offset: 10, wantRows: 50, wantPages: []int{30, 30}},
		{name: "accepted limit, offset in a later page", total: 130, defaultLimit: 30, maxLimit: 100, limit: 50, offset: 40, wantRows: 50, wantPages: []int{30, 30, 30}},
		{name: "limit ends inside a page", total: 500, defaultLimit: 30, maxLimit: 100, limit: 101, offset: 101, wantRows: 101, wantPages: []int{30, 30, 30, 30, 30}},
		{name: "deep offset reads no page before it", total: 9000, defaultLimit: 30, maxLimit: 100, limit: 20, offset: 8005, wantRows: 20, wantPages: []int{30, 30, 30}},
		{name: "offset past the end", total: 130, defaultLimit: 30, maxLimit: 100, limit: 101, offset: 202, wantPages: []int{30, 0}},
		{name: "offset past the end of the last page", total: 130, defaultLimit: 30, maxLimit: 100, limit: 101, offset: 131, wantPages: []int{30, 10}},
		{name: "offset past the only page", total: 20, defaultLimit: 30, maxLimit: 100, limit: 101, offset: 101, wantPages: []int{20}},
		{name: "no rows", defaultLimit: 30, maxLimit: 100, limit: 101, offset: 101, wantPages: []int{0}},
		{name: "API that takes any offset", total: 130, defaultLimit: 30, maxLimit: 100, byOffset: true, limit: 101, offset: 101, wantRows: 29, wantPages: []int{29}},
		{name: "API without paging", total: 130, limit: 20, offset: 101, wantRows: 20, wantPages: []int{130}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &apiPagingVega{total: tc.total, defaultLimit: tc.defaultLimit, maxLimit: tc.maxLimit, byOffset: tc.byOffset}
			query := resourcePagingQuery(tc.limit)
			query.Offset, query.FollowPages = tc.offset, true
			got, err := resourcePagingService(t, vega, 1).GetObjectsByObjectTypeID(resourcePagingContext(), query)
			if err != nil {
				t.Fatalf("%v, requests %+v", err, vega.requests)
			}
			if len(got.Datas) != tc.wantRows || !slices.Equal(vega.pages, tc.wantPages) {
				t.Fatalf("rows=%d pages=%v requests=%+v", len(got.Datas), vega.pages, vega.requests)
			}
			for i, row := range got.Datas {
				if row["id"] != tc.offset+i {
					t.Fatalf("row %d = %v", i, row)
				}
			}
			if got.TotalCount == nil || *got.TotalCount != int64(tc.total) || got.Cursor != "" {
				t.Fatalf("total=%v cursor=%q", got.TotalCount, got.Cursor)
			}
			if vega.cursors != 0 {
				t.Fatalf("%d cursors left open", vega.cursors)
			}
		})
	}
}

// A public object query sends the caller's own page, so the caller hears that
// the API does not take it.
func TestPublicReadReportsAnUnalignedOffset(t *testing.T) {
	vega := &apiPagingVega{total: 130, defaultLimit: 30, maxLimit: 100}
	query := resourcePagingQuery(50)
	query.Offset = 10
	_, err := resourcePagingService(t, vega, 1).GetObjectsByObjectTypeID(resourcePagingContext(), query)
	if err == nil || len(vega.requests) != 1 {
		t.Fatalf("err=%v requests=%+v", err, vega.requests)
	}
}
