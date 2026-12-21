// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// runAPIFake runs a query through the bind-join executor with the named
// resources behaving as HTTP API resources, and the executor told so, as the
// query service tells it from the resources' own definitions.
func runAPIFake(t *testing.T, apis map[string]fakeAPI, query string) ([][]any, *fakeDataAPI, error) {
	t.Helper()
	data := newFakeDataAPI(bindJoinData())
	data.apis = apis
	plan, schema := compileBindJoin(t, query, nil)
	sources := map[string]apiSource{}
	for resourceID, api := range apis {
		sources[resourceID] = apiSource(api)
	}
	schema = schema.withSources(sourceFacts{api: sources})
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

// An HTTP API resource serves at most its paging rule's maximum per page, and
// one with no paging rule takes no page size at all. The executor reads every
// page it needs within that, whatever the query's LIMIT, and leaves no cursor
// open behind it (openbkn-ee#1837).
func TestBindJoinReadsAPIResourcesWithinTheirPaging(t *testing.T) {
	queries := map[string][][]any{
		"MATCH (o:Order) RETURN o.id AS id":                     {{1}, {2}, {3}, {4}},
		"MATCH (o:Order) RETURN o.id AS id LIMIT 1":             {{1}},
		"MATCH (o:Order) RETURN o.id AS id LIMIT 3":             {{1}, {2}, {3}},
		"MATCH (o:Order) RETURN o.id AS id SKIP 3 LIMIT 5":      {{4}},
		"MATCH (o:Order) RETURN o.id AS id SKIP 1 LIMIT 2":      {{2}, {3}},
		"MATCH (o:Order) RETURN count(*) AS n":                  {{4}},
		"MATCH (o:Order) RETURN DISTINCT o.region AS r LIMIT 2": {{"east"}, {"west"}},
		"MATCH (i:Item)-[:BELONGS_TO]->(o:Order) RETURN i.id AS item_id, o.id AS order_id ORDER BY item_id": {
			{11, 1}, {12, 1}, {13, 2}},
		"MATCH (o:Order) OPTIONAL MATCH (o)<-[:BELONGS_TO]-(i:Item) RETURN o.id AS id, count(i) AS n ORDER BY id": {
			{1, 2}, {2, 1}, {3, 0}, {4, 0}},
	}
	for name, apis := range map[string]map[string]fakeAPI{
		"paged":   {"res_order": {pageLimit: 1}, "res_item": {pageLimit: 2}},
		"unpaged": {"res_order": {}, "res_item": {}},
	} {
		t.Run(name, func(t *testing.T) {
			for query, want := range queries {
				rows, data, err := runAPIFake(t, apis, query)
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

// A page the API can serve at once is read as one page; past that the cursor
// is followed only until the query has its rows, and then released.
func TestBindJoinStopsReadingAnAPIResourceOnceItHasItsRows(t *testing.T) {
	apis := map[string]fakeAPI{"res_order": {pageLimit: 1}}

	_, data, err := runAPIFake(t, apis, "MATCH (o:Order) RETURN o.id AS id LIMIT 1")
	if err != nil {
		t.Fatal(err)
	}
	if reads := data.readsOf("res_order"); len(data.reads) != 1 ||
		reads[0].Paging.Mode != interfaces.VEGA_PAGING_MODE_SINGLE || reads[0].Paging.Limit != 1 {
		t.Fatalf("reads = %+v, want one single page of one row", data.reads)
	}

	_, data, err = runAPIFake(t, apis, "MATCH (o:Order) RETURN o.id AS id LIMIT 2")
	if err != nil {
		t.Fatal(err)
	}
	if len(data.reads) != 2 {
		t.Fatalf("reads = %d, want the two pages that hold the rows", len(data.reads))
	}
	if first := data.reads[0].params.Paging; first.Mode == interfaces.VEGA_PAGING_MODE_SINGLE || first.Limit != 1 {
		t.Fatalf("first page = %+v, want a cursor of one-row pages", first)
	}
	if !reflect.DeepEqual(data.closed, []string{"c2"}) {
		t.Fatalf("closed = %v, want the cursor the read stopped following", data.closed)
	}
}

// An HTTP API returns rows in its own order whatever sort it is asked for, so
// a query that orders them reads every row and sorts them here; it never asks
// the API to sort (openbkn-ee#1838).
func TestBindJoinSortsAPIResourcesItself(t *testing.T) {
	apis := map[string]fakeAPI{"res_order": {pageLimit: 2}}
	for query, want := range map[string][][]any{
		"MATCH (o:Order) RETURN o.id AS id ORDER BY id DESC LIMIT 2":           {{4}, {3}},
		"MATCH (o:Order) RETURN o.id AS id ORDER BY o.id DESC SKIP 1 LIMIT 2":  {{3}, {2}},
		"MATCH (o:Order) RETURN o.id AS id ORDER BY o.id DESC SKIP 3 LIMIT 10": {{1}},
		"MATCH (o:Order) WHERE o.amount IS NOT NULL RETURN o.id AS id, o.amount AS a ORDER BY a DESC LIMIT 2": {
			{2, 70}, {1, 50}},
		"MATCH (o:Order) WHERE o.amount IS NOT NULL RETURN o.id AS id ORDER BY o.amount, o.id DESC": {
			{3}, {1}, {2}},
	} {
		rows, data, err := runAPIFake(t, apis, query)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("%s: rows = %v, want %v", query, rows, want)
		}
		for _, read := range data.readsOf("res_order") {
			if read.Sort != nil {
				t.Errorf("%s: asked the API to sort by %v", query, read.Sort)
			}
		}
	}
}

// LIMIT 0 asks for no rows, so nothing is read, from any data source.
func TestBindJoinReadsNothingForLimitZero(t *testing.T) {
	for _, query := range []string{
		"MATCH (o:Order) RETURN o.id AS id LIMIT 0",
		"MATCH (o:Order) RETURN o.id AS id ORDER BY id SKIP 2 LIMIT 0",
		"MATCH (o:Order) RETURN count(*) AS n LIMIT 0",
		"MATCH (i:Item)-[:BELONGS_TO]->(o:Order) RETURN i.id AS item_id, o.id AS order_id LIMIT 0",
	} {
		rows, data := mustRunFake(t, query, nil)
		if len(rows) != 0 || len(data.reads) != 0 {
			t.Errorf("%s: rows = %v after %d reads, want none of either", query, rows, len(data.reads))
		}
	}
}

// apiVega serves the query service resources that are HTTP API resources: it
// answers their definitions to whoever may view them and records the cursors
// released and under which identity.
type apiVega struct {
	datasetVega
	lookups []bool
	closed  []bool
}

func (v *apiVega) GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*interfaces.VegaResource, error) {
	v.mu.Lock()
	v.lookups = append(v.lookups, isProxyReq)
	v.mu.Unlock()
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if !isProxyReq && v.refused[account.ID] {
		return nil, interfaces.NewDependencyError("vega", "resource", interfaces.DependencyForbidden, http.StatusForbidden)
	}
	return v.accountDataAPI.GetResourcesByIDs(ctx, ids, isProxyReq)
}

func (v *apiVega) CloseResourceDataCursor(ctx context.Context, cursor string, isProxyReq bool) error {
	v.mu.Lock()
	v.closed = append(v.closed, isProxyReq)
	v.mu.Unlock()
	v.api.close(ctx, cursor)
	return nil
}

func newAPIVega(refused map[string]bool) *apiVega {
	data := newFakeDataAPI(map[string][]map[string]any{
		"res_order": {
			{"f_id": "o-1", "f_cust_code": "c-1", "f_total": 5},
			{"f_id": "o-2", "f_cust_code": "c-9", "f_total": 7},
			{"f_id": "o-3", "f_cust_code": "c-1", "f_total": 3},
		},
		"res_customer": {{"f_code": "c-1", "f_name": "Ann"}},
	})
	data.apis = map[string]fakeAPI{"res_order": {pageLimit: 1}, "res_customer": {}}
	return &apiVega{datasetVega: datasetVega{accountDataAPI: accountDataAPI{
		api: data, refused: refused,
		resources: map[string]*interfaces.VegaResource{
			"res_order": {ID: "res_order", Category: interfaces.ResourceCategoryAPI,
				APIDefinition: &interfaces.VegaAPIDefinition{PagingRule: &interfaces.VegaAPIPagingRule{
					Mode: "page", DefaultLimit: 1, MaxLimit: 1}}},
			"res_customer": {ID: "res_customer", Category: interfaces.ResourceCategoryAPI,
				APIDefinition: &interfaces.VegaAPIDefinition{}},
		},
	}}}
}

// apiService is the query service over apiVega's resources.
func apiService(vega *apiVega, proxies interfaces.KNProxyBindingResolver) *cypherQueryService {
	service := datasetService(&vega.datasetVega)
	service.vba = vega
	service.proxies = proxies
	return service
}

// The query service reads the paging rule off each resource and the executor
// follows it, under the caller and, after a refusal, under the proxy, which
// looks the resources up again as itself.
func TestQueryOutsideSQLReadsAPIResourcesByTheirOwnRules(t *testing.T) {
	sorted := interfaces.CypherQuery{KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order) RETURN o.id AS id ORDER BY id DESC LIMIT 2"}
	want := []map[string]any{{"id": "o-3"}, {"id": "o-2"}}

	t.Run("caller", func(t *testing.T) {
		vega := newAPIVega(nil)
		result, err := apiService(vega, nil).Query(callerContext(), sorted)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		if !reflect.DeepEqual(result.Entries, want) {
			t.Fatalf("entries = %v, want %v", result.Entries, want)
		}
		for _, read := range vega.api.reads {
			if read.params.Sort != nil {
				t.Fatalf("asked the API to sort by %v", read.params.Sort)
			}
		}
	})

	t.Run("cursor released", func(t *testing.T) {
		vega := newAPIVega(nil)
		result, err := apiService(vega, nil).Query(callerContext(), interfaces.CypherQuery{
			KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) RETURN o.id AS id LIMIT 2"})
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		if len(result.Entries) != 2 || !reflect.DeepEqual(vega.closed, []bool{false}) {
			t.Fatalf("entries = %v, closed = %v, want two rows and the cursor released as the caller",
				result.Entries, vega.closed)
		}
	})

	t.Run("proxy", func(t *testing.T) {
		caller, _ := callerContext().Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
		vega := newAPIVega(map[string]bool{caller.ID: true})
		result, err := apiService(vega, &stubProxies{mapping: readyProxy()}).Query(callerContext(), sorted)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		if !reflect.DeepEqual(result.Entries, want) {
			t.Fatalf("entries = %v, want %v", result.Entries, want)
		}
		if last := len(vega.lookups) - 1; last < 1 || !vega.lookups[last] {
			t.Fatalf("lookups = %v, want the caller's refused and then the proxy's", vega.lookups)
		}
	})
}

// Under the bind-join executor, the query service reads the paging rule too.
func TestBindJoinExecutorReadsAPIResourcesByTheirOwnRules(t *testing.T) {
	vega := newAPIVega(nil)
	service := apiService(vega, nil)
	service.appSetting = &common.AppSetting{ServerSetting: common.ServerSetting{CypherExecutor: common.CypherExecutorBindJoin}}
	result, err := service.Query(callerContext(), interfaces.CypherQuery{KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order) RETURN o.id AS id ORDER BY id DESC LIMIT 2"})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []map[string]any{{"id": "o-3"}, {"id": "o-2"}}; !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
}

// hiddenAPIVega is apiVega for a caller who may read the resources' data but
// not their definitions: query_data without view_detail.
type hiddenAPIVega struct {
	*apiVega
	hidden map[string]bool
}

func (v *hiddenAPIVega) GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*interfaces.VegaResource, error) {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if !isProxyReq && v.hidden[account.ID] {
		return nil, interfaces.NewDependencyError("vega", "resource", interfaces.DependencyForbidden, http.StatusForbidden)
	}
	return v.apiVega.GetResourcesByIDs(ctx, ids, isProxyReq)
}

// A caller who may read a resource's data but not its definition leaves the
// executor unable to tell an HTTP API resource from a table. An API ignores the
// sort it is asked for, so the executor does not rely on one: it reads the rows
// and orders them itself, and a Top N is the right N.
func TestQueryOutsideSQLSortsRowsWhoseSourceItCannotSee(t *testing.T) {
	caller, _ := callerContext().Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	for query, want := range map[string][]map[string]any{
		"MATCH (o:Order) RETURN o.id AS id ORDER BY id DESC LIMIT 1":       {{"id": "o-3"}},
		"MATCH (o:Order) RETURN o.id AS id ORDER BY o.amount DESC LIMIT 1": {{"id": "o-2"}},
	} {
		vega := newAPIVega(nil)
		// The API takes any page size, so only its order is at issue.
		vega.api.apis["res_order"] = fakeAPI{pageLimit: defaultBindJoinLimits.pageSize}
		service := apiService(vega, nil)
		service.vba = &hiddenAPIVega{apiVega: vega, hidden: map[string]bool{caller.ID: true}}
		result, err := service.Query(callerContext(), interfaces.CypherQuery{
			KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query})
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if !reflect.DeepEqual(result.Entries, want) {
			t.Errorf("%s: entries = %v, want %v", query, result.Entries, want)
		}
		for _, read := range vega.api.readsOf("res_order") {
			if read.Paging.Mode == interfaces.VEGA_PAGING_MODE_SINGLE {
				t.Errorf("%s: relied on one sorted page %+v", query, read.Paging)
			}
		}
	}
}

// A read that stops before its cursor's last page releases the cursor, however
// it stops: with enough rows, past the read budget, or cancelled. The release
// outlives the query's own context, which a cancelled read has already ended.
func TestBindJoinReleasesTheCursorOfAReadThatStopsEarly(t *testing.T) {
	read := func(t *testing.T, limits bindJoinLimits, cancelAfter int) (*fakeDataAPI, []string, error) {
		t.Helper()
		data := newFakeDataAPI(bindJoinData())
		plan, schema := compileBindJoin(t, "MATCH (o:Order) RETURN count(*) AS n", nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reads := 0
		reader := func(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			response, err := data.read(ctx, resourceID, params)
			if reads++; reads == cancelAfter {
				cancel()
			}
			return response, err
		}
		var releasedLive []string
		closer := func(ctx context.Context, cursor string) {
			if ctx.Err() == nil {
				releasedLive = append(releasedLive, cursor)
			}
			data.close(ctx, cursor)
		}
		_, _, err := runBindJoin(ctx, plan, schema, reader, closer, limits, interfaces.CYPHER_DEFAULT_LIMIT)
		return data, releasedLive, err
	}

	t.Run("read budget", func(t *testing.T) {
		data, released, err := read(t, bindJoinLimits{batchSize: 10, pageSize: 1, maxRows: 2, workers: 1}, 0)
		var budget *ReadBudgetError
		if !errors.As(err, &budget) {
			t.Fatalf("err = %v, want the read budget", err)
		}
		if len(data.pending) != 0 || len(released) != 1 {
			t.Fatalf("cursors left open: %v, released: %v", data.pending, released)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		data, released, err := read(t, bindJoinLimits{batchSize: 10, pageSize: 1, maxRows: 100, workers: 1}, 1)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancellation", err)
		}
		if len(data.pending) != 0 || len(released) != 1 {
			t.Fatalf("cursors left open: %v, released while the context was live: %v", data.pending, released)
		}
	})
}
