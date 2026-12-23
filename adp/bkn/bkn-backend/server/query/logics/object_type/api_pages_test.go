// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// apiPagingVega is an HTTP API resource of total rows whose paging rule allows
// at most maxLimit rows a page and defaults to the same.
type apiPagingVega struct {
	total, maxLimit int
	pages           []int
	closed          int
}

func (v *apiPagingVega) GetResourceSchema(context.Context, string) (*interfaces.ResourceSchemaResponse, error) {
	return nil, fmt.Errorf("not used")
}

func (v *apiPagingVega) CloseResourceDataCursor(_ context.Context, cursor string) error {
	if cursor != "" {
		v.closed++
	}
	return nil
}

func (v *apiPagingVega) QueryResourceData(_ context.Context, _ string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	limit, offset := params.Paging.Limit, params.Paging.Offset
	if limit > v.maxLimit {
		return nil, interfaces.NewVegaDownstreamError(http.StatusBadRequest,
			`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":"API paging limit exceeds the Resource maximum","metadata":{"stage":"request"}}`)
	}
	if limit == 0 {
		limit = v.maxLimit
	}
	if params.Paging.Cursor != "" {
		offset, _ = strconv.Atoi(params.Paging.Cursor)
	}
	end := min(offset+limit, v.total)
	response := &interfaces.DatasetQueryResponse{TotalCount: new(int64(v.total)), QuerySource: "source",
		Paging: &interfaces.ResourceDataPagingResponse{}}
	for id := offset; id < end; id++ {
		response.Entries = append(response.Entries, map[string]any{"customer_id": id})
	}
	v.pages = append(v.pages, len(response.Entries))
	if end < v.total {
		response.Paging.NextCursor = new(strconv.Itoa(end))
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
			vega := &apiPagingVega{total: tc.total, maxLimit: tc.maxLimit}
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
