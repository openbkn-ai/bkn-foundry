// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// runUnknownAPIFake runs a query with the named resources behaving as HTTP API
// resources while the executor does not know it, as when their definitions
// could not be read: it reads them by its own page size and window.
func runUnknownAPIFake(t *testing.T, apis map[string]fakeAPI, query string) ([][]any, *fakeDataAPI, error) {
	t.Helper()
	data := newFakeDataAPI(bindJoinData())
	data.apis = apis
	plan, schema := compileBindJoin(t, query, nil)
	_, entries, err := runBindJoin(context.Background(), plan, schema, data.read, data.close,
		defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		return nil, data, err
	}
	rows := make([][]any, 0, len(entries))
	for _, entry := range entries {
		row := make([]any, 0, len(plan.Select))
		for _, column := range plan.Select {
			row = append(row, plainValue(entry[column.Alias]))
		}
		rows = append(rows, row)
	}
	return rows, data, nil
}

// openbkn-ee#1840: an HTTP API resource refusing the page size it was read
// with is the executor's to fix, not the caller's. A read that follows a
// cursor anyway is read again once, leaving the page size to the API's own
// paging rule, and the query answers as it does when the rule is known.
func TestBindJoinReadsAgainAnAPIResourceThatRefusedItsPageSize(t *testing.T) {
	queries := []string{
		"MATCH (o:Order) RETURN o.id AS id",
		"MATCH (o:Order) RETURN o.id AS id LIMIT 3",
		"MATCH (o:Order) RETURN count(*) AS n LIMIT 10",
		"MATCH (o:Order) WHERE o.id > 1 RETURN o.id AS id",
		"MATCH (i:Item)-[:BELONGS_TO]->(o:Order) RETURN i.id AS item_id, o.id AS order_id ORDER BY item_id",
	}
	for name, apis := range map[string]map[string]fakeAPI{
		"paged":   {"res_order": {pageLimit: 2}, "res_item": {pageLimit: 2}},
		"unpaged": {"res_order": {}, "res_item": {}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, query := range queries {
				want, _, err := runAPIFake(t, apis, query)
				if err != nil {
					t.Fatalf("%s with the paging rule known: %v", query, err)
				}
				rows, data, err := runUnknownAPIFake(t, apis, query)
				if err != nil {
					t.Errorf("%s: %v", query, err)
					continue
				}
				if !reflect.DeepEqual(rows, want) {
					t.Errorf("%s: rows = %v, want %v", query, rows, want)
				}
				if len(data.pending) != 0 {
					t.Errorf("%s: cursors left open: %v", query, data.pending)
				}
			}
		})
	}
}

// A page that carried the query's ORDER BY cannot be read again any other way
// without losing its order, and an API that refuses the page its own rule
// chooses cannot be read at all. Either is reported as a refused page size,
// naming the object type, after one read again at most.
func TestBindJoinReportsAPageSizeItCannotRecoverFrom(t *testing.T) {
	t.Run("sorted window", func(t *testing.T) {
		_, data, err := runUnknownAPIFake(t, map[string]fakeAPI{"res_order": {pageLimit: 2}},
			"MATCH (o:Order) RETURN o.id AS id ORDER BY id LIMIT 3")
		var paging *PagingRejectedError
		if !errors.As(err, &paging) || paging.ObjectType != "Order" {
			t.Fatalf("err = %v, want a refused page size for Order", err)
		}
		if len(data.reads) != 1 {
			t.Errorf("reads = %d, want the one refused page", len(data.reads))
		}
	})
	t.Run("refused again", func(t *testing.T) {
		plan, schema := compileBindJoin(t, "MATCH (o:Order) RETURN o.id AS id", nil)
		reads := 0
		read := func(context.Context, string, *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			reads++
			return nil, &interfaces.VegaResourceQueryParameterError{PublicDetails: "API paging limit exceeds the Resource maximum"}
		}
		_, _, err := runBindJoin(context.Background(), plan, schema, read, nil,
			defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT)
		var paging *PagingRejectedError
		if !errors.As(err, &paging) || paging.ObjectType != "Order" {
			t.Fatalf("err = %v, want a refused page size for Order", err)
		}
		if reads != 2 {
			t.Errorf("reads = %d, want the refused page and one read again", reads)
		}
	})
}

// The caller is told the resource's paging is at fault, not WHERE or ORDER BY,
// even when the refused page carried a condition or the query's sort, and the
// refusal stays a server-side failure with a reason a client can test.
func TestQueryOutsideSQLReportsARefusedPageSizeAsTheResourcesPaging(t *testing.T) {
	for _, query := range []string{
		"MATCH (o:Order) RETURN o.id AS id",
		"MATCH (o:Order) WHERE o.id = 'o-1' RETURN o.id AS id",
		"MATCH (o:Order) RETURN o.id AS id ORDER BY o.amount LIMIT 10",
		"MATCH (o:Order) RETURN count(*) AS n LIMIT 10",
	} {
		for _, detail := range []string{"API paging limit exceeds the Resource maximum", "this API Resource does not support paging"} {
			vega := &rejectingVega{readErr: &interfaces.VegaResourceQueryParameterError{PublicDetails: detail}}
			vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
			service := datasetService(&vega.datasetVega)
			service.vba = vega
			_, err := service.Query(callerContext(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusInternalServerError ||
				httpErr.ErrorCode != "BknBackend.Cypher.QueryFailed" {
				t.Fatalf("%s (%s): err = %v, want a 500 query failure", query, detail, err)
			}
			want, renderErr := i18n.Render(i18n.GetLanguageByCtx(callerContext()),
				"BknBackend.Cypher.QueryFailed.Detail.PagingRejected", map[string]any{"objectType": "Order"})
			if renderErr != nil || want == "" || !strings.Contains(want, "Order") {
				t.Fatalf("render: %q, %v", want, renderErr)
			}
			if details, _ := httpErr.ErrorDetails.(string); details != want {
				t.Errorf("%s (%s): details = %q, want %q", query, detail, details, want)
			}
			if reason, _ := httpErr.Metadata["reason"].(string); reason != "paging_rejected" {
				t.Errorf("%s (%s): metadata = %v, want reason paging_rejected", query, detail, httpErr.Metadata)
			}
		}
	}
}

// A refused page size stays the resource's paging to check even when a
// property the query names has a mapping that went stale: the read failed on
// its paging, not on the mapping, so the stale-mapping lookup a failed read
// otherwise pays for does not replace the reason.
func TestQueryOutsideSQLKeepsARefusedPageSizeOverAStaleMapping(t *testing.T) {
	vega := &rejectingVega{readErr: &interfaces.VegaResourceQueryParameterError{
		PublicDetails: "API paging limit exceeds the Resource maximum"}}
	vega.resources = map[string]*interfaces.VegaResource{
		"res_order": {ID: "res_order", Category: "dataset"},
		// Customer.name is mapped to f_name; a new scan renamed it F_NAME.
		"res_customer": {ID: "res_customer", CatalogID: "cat_1", Category: "table", SchemaDefinition: []*interfaces.Property{
			{Name: "f_code", Type: "string"}, {Name: "F_NAME", Type: "string"},
		}},
	}
	service := datasetService(&vega.datasetVega)
	service.vba = vega
	_, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) RETURN o.id AS id, c.name AS name",
	})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusInternalServerError ||
		httpErr.ErrorCode != "BknBackend.Cypher.QueryFailed" {
		t.Fatalf("err = %v, want a 500 query failure", err)
	}
	if reason, _ := httpErr.Metadata["reason"].(string); reason != "paging_rejected" {
		t.Errorf("metadata = %v, want reason paging_rejected", httpErr.Metadata)
	}
	if _, ok := httpErr.Metadata["stale_mappings"]; ok {
		t.Errorf("metadata = %v, want no stale_mappings", httpErr.Metadata)
	}
}

// Any other refusal keeps its meaning: a sort or condition the data source
// will not take is still the caller's to change.
func TestQueryOutsideSQLKeepsOtherRefusalsTheCallersToChange(t *testing.T) {
	for query, code := range map[string]string{
		"MATCH (o:Order) WHERE o.id = 'o-1' RETURN o.id AS id":          "BknBackend.Cypher.InvalidParameter",
		"MATCH (o:Order) RETURN o.id AS id ORDER BY o.amount LIMIT 10":  "BknBackend.Cypher.InvalidParameter",
		"MATCH (o:Order) WHERE o.id = 'o-1' RETURN o.id AS id LIMIT 10": "BknBackend.Cypher.InvalidParameter",
	} {
		vega := &rejectingVega{readErr: &interfaces.VegaResourceQueryParameterError{PublicDetails: "field f_total cannot be sorted"}}
		vega.resources = map[string]*interfaces.VegaResource{"res_order": {ID: "res_order", Category: "dataset"}}
		service := datasetService(&vega.datasetVega)
		service.vba = vega
		_, err := service.Query(callerContext(), interfaces.CypherQuery{
			KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
		})
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest || httpErr.ErrorCode != code {
			t.Errorf("%s: err = %v, want 400 %s", query, err, code)
		}
	}
}

// The log of a refusal names the page asked for; a read made again asks for no
// page size, which is not a request for no rows.
func TestDescribePageNamesThePageAskedFor(t *testing.T) {
	for want, paging := range map[string]interfaces.ResourceDataPagingRequest{
		"a single page of 50 rows":                                     {Mode: interfaces.VEGA_PAGING_MODE_SINGLE, Limit: 50},
		"a cursor page of 5000 rows":                                   {Mode: "cursor", Limit: 5000},
		"a cursor page with no page size, left to its own paging rule": {Mode: "cursor"},
		"a continuation page":                                          {Cursor: "c-1"},
	} {
		if got := describePage(paging); got != want {
			t.Errorf("describePage(%+v) = %q, want %q", paging, got, want)
		}
	}
}
