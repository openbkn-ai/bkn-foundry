// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// listRefusal is vega-backend's answer to a condition on an HTTP API resource:
// at most ten values in one list and fifty in all, and, when the API takes
// values as request parameters (direct), only AND, equality and lists of one.
func listRefusal(condition map[string]any, direct bool) string {
	total := 0
	var visit func(condition map[string]any) string
	visit = func(condition map[string]any) string {
		operation, _ := condition["operation"].(string)
		if operands, ok := condition["sub_conditions"].([]map[string]any); ok {
			if direct && operation != "and" {
				return "direct API binding only supports constant equality, single-value IN, and AND"
			}
			for _, operand := range operands {
				if refusal := visit(operand); refusal != "" {
					return refusal
				}
			}
			return ""
		}
		values, isList := condition["value"].([]any)
		total += len(values)
		switch {
		case isList && len(values) > 10:
			return fmt.Sprintf("API collection filter on field %q requires one to 10 values", condition["field"])
		case total > 50:
			return "API filter allows at most 50 collection values"
		case direct && operation != "==" && (operation != "in" || len(values) != 1):
			return "direct API binding only supports constant equality, single-value IN, and AND"
		}
		return ""
	}
	if condition == nil {
		return ""
	}
	return visit(condition)
}

// listData has n orders, each of its own customer and with one item.
func listData(n int) map[string][]map[string]any {
	data := map[string][]map[string]any{}
	for i := 1; i <= n; i++ {
		code := fmt.Sprintf("c%d", i)
		data["res_order"] = append(data["res_order"], map[string]any{
			"f_id": i, "f_prev": i - 1, "f_cust": code, "f_region": fmt.Sprintf("r%d", i%3), "f_amount": i})
		data["res_customer"] = append(data["res_customer"], map[string]any{
			"f_code": code, "f_region": fmt.Sprintf("r%d", i%3), "f_name": "n" + code})
		data["res_item"] = append(data["res_item"], map[string]any{"f_id": 1000 + i, "f_order": i})
	}
	return data
}

type listSource struct {
	name          string
	api, direct   bool
	definitionHid bool
}

var listSources = []listSource{
	{name: "table"},
	{name: "expression", api: true},
	{name: "direct", api: true, direct: true},
	{name: "expression, definition hidden", api: true, definitionHid: true},
	{name: "direct, definition hidden", api: true, direct: true, definitionHid: true},
}

// runListed runs a query over listData and returns its rows in a fixed order,
// the data source, and how many reads the source refused.
func runListed(t *testing.T, source listSource, tables map[string][]map[string]any, query string) ([]string, *fakeDataAPI, int, error) {
	t.Helper()
	data := newFakeDataAPI(tables)
	plan, schema := compileBindJoin(t, query, nil)
	if source.api {
		data.apis = map[string]fakeAPI{}
		facts := sourceFacts{api: map[string]apiSource{}, unknown: map[string]bool{}}
		for id := range tables {
			data.apis[id] = fakeAPI{pageLimit: 5000}
			if source.definitionHid {
				facts.unknown[id] = true
			} else {
				facts.api[id] = apiSource{pageLimit: 5000}
			}
		}
		schema = schema.withSources(facts)
	}
	refused := make(chan struct{}, 100000)
	read := func(ctx context.Context, id string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
		if source.api {
			if refusal := listRefusal(params.FilterCondition, source.direct); refusal != "" {
				refused <- struct{}{}
				return nil, &interfaces.VegaResourceQueryParameterError{PublicDetails: refusal}
			}
		}
		return data.read(ctx, id, params)
	}
	_, entries, err := runBindJoin(context.Background(), plan, schema, read, data.close,
		defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT)
	var rows []string
	for _, entry := range entries {
		var row []string
		for _, column := range plan.Select {
			row = append(row, fmt.Sprint(plainValue(entry[column.Alias])))
		}
		rows = append(rows, strings.Join(row, "|"))
	}
	sort.Strings(rows)
	return rows, data, len(refused), err
}

func numbers(from, to int) string {
	var list []string
	for i := from; i <= to; i++ {
		list = append(list, fmt.Sprint(i))
	}
	return strings.Join(list, ", ")
}

// An HTTP API resource gives the rows a table gives, however many values a
// join or an IN looks them up by.
func TestBindJoinReadsAnAPIResourceByListsItTakes(t *testing.T) {
	queries := func(n int) []string {
		return []string{
			"MATCH (i:Item)-[:BELONGS_TO]->(o:Order) RETURN i.id AS i, o.id AS o",
			"MATCH (i:Item) OPTIONAL MATCH (i)-[:BELONGS_TO]->(o:Order) WHERE o.region = 'r1' RETURN i.id AS i, o.id AS o",
			"MATCH (o:Order) WHERE o.id IN [" + numbers(1, n) + "] RETURN o.id AS o",
			"MATCH (o:Order) WHERE o.id IN [" + numbers(1, n) + "] AND o.region = 'r1' RETURN count(*) AS n",
			"MATCH (o:Order) WHERE NOT (NOT o.id IN [" + numbers(1, n) + "]) RETURN o.id AS o",
			// The same value twice returns its row once.
			"MATCH (o:Order) WHERE o.id IN [" + numbers(1, n) + ", 1, 1] RETURN o.id AS o",
			"MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WHERE o.id IN [" + numbers(1, n) + "] RETURN i.id AS i, o.id AS o",
			"MATCH (i:Item) WITH DISTINCT i.order_id AS oid MATCH (o:Order) WHERE o.id = oid RETURN o.id AS o",
			"MATCH (o:Order), (c:Customer) WHERE o.customer_code = c.code AND o.region = c.region RETURN o.id AS o, c.name AS c",
		}
	}
	for _, n := range []int{1, 2, 10, 11, 60, 250} {
		for q := range queries(n) {
			query := queries(n)[q]
			want, _, _, err := runListed(t, listSources[0], listData(n), query)
			if err != nil || len(want) == 0 {
				t.Fatalf("n=%d %s: table rows = %v, err = %v", n, query, want, err)
			}
			for _, source := range listSources[1:] {
				got, data, refused, err := runListed(t, source, listData(n), query)
				if err != nil {
					t.Errorf("n=%d %s, %.90s: %v", n, source.name, query, err)
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("n=%d %s, %.90s: %d rows, want %d", n, source.name, query, len(got), len(want))
				}
				// A form the source does not take is found out by one read,
				// or by one round of workers when it is not known to be an API.
				if limit := 2 * (2 + defaultBindJoinLimits.workers); refused > limit {
					t.Errorf("n=%d %s, %.90s: %d reads refused, want at most %d", n, source.name, query, refused, limit)
				}
				for id := range data.tables {
					if reads := len(data.readsOf(id)); reads > maxAPIParts {
						t.Errorf("n=%d %s, %.90s: %s read %d times, want at most %d", n, source.name, query, id, reads, maxAPIParts)
					}
				}
			}
		}
	}
}

// Past the most parts a table is read in, a list is left out of the reads: the
// table is read once and the list matched here, before LIMIT counts a row.
func TestBindJoinMatchesAListTooLongToReadBy(t *testing.T) {
	direct := listSource{name: "direct", api: true, direct: true}
	rows, data, _, err := runListed(t, direct, listData(300),
		"MATCH (o:Order) WHERE o.id IN ["+numbers(150, 270)+"] RETURN o.id AS o LIMIT 5")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"150", "151", "152", "153", "154"}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if reads := data.readsOf("res_order"); len(reads) != 1 || reads[0].FilterCondition != nil {
		t.Errorf("%d reads, want one without a condition", len(reads))
	}
}

// Parts restricted column by column overlap. Rows read twice count once, and
// rows that are equal at the source still count each.
func TestMergePartsKeepsEqualRowsOfTheSource(t *testing.T) {
	e := &bindJoinExecutor{fields: [][]string{{"a", "b"}}}
	row := func(a, b any) map[string]any { return map[string]any{"a": a, "b": b} }
	got := e.mergeParts(0, [][]map[string]any{
		{row(1, 1), row(1, 1), row(1, 2)},
		{row(1, 1), row(1, 1), row(2, nil)},
		{row(1, 2), row("1", 2)},
	})
	want := []map[string]any{row(1, 1), row(1, 1), row(1, 2), row(2, nil), row("1", 2)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// A long list that cannot be split is refused by name. A short one refused for
// another reason is not blamed on its length.
func TestBindJoinNamesAListAnAPIResourceDoesNotTake(t *testing.T) {
	expression := listSource{name: "expression", api: true}
	for _, query := range []string{
		"MATCH (o:Order) WHERE NOT o.id IN [" + numbers(1, 11) + "] RETURN o.id AS o",
		"MATCH (o:Order) WHERE o.id IN [" + numbers(1, 11) + "] OR o.region = 'r1' RETURN o.id AS o",
	} {
		_, _, _, err := runListed(t, expression, listData(20), query)
		var tooMany *TooManyValuesError
		if !errors.As(err, &tooMany) || tooMany.ObjectType != "Order" || tooMany.Property != "id" || tooMany.Limit != 10 {
			t.Errorf("%s: err = %v, want the property named", query, err)
			continue
		}
		var answer *httperrors.HTTPError
		if !errors.As(executionError(callerContext(), err), &answer) || answer.HTTPCode != http.StatusBadRequest ||
			!strings.Contains(fmt.Sprint(answer.ErrorDetails), "10") {
			t.Errorf("%s: answer = %+v, want a 400 naming the limit", query, answer)
		}
	}
	_, _, _, err := runListed(t, listSource{api: true, direct: true}, listData(20),
		"MATCH (o:Order) WHERE NOT o.id IN [1, 2] RETURN o.id AS o")
	var tooMany *TooManyValuesError
	if err == nil || errors.As(err, &tooMany) {
		t.Errorf("err = %v, want the refusal as it came", err)
	}
}

// A read refused for another reason keeps that reason, though a condition on
// the table carries a list longer than an API takes.
func TestBindJoinDoesNotBlameALongListForAnotherRefusal(t *testing.T) {
	query := "MATCH (o:Order) WHERE NOT o.id IN [" + numbers(1, 11) + "] RETURN o.id AS o"
	for name, facts := range map[string]sourceFacts{
		"known API":         {api: map[string]apiSource{"res_order": {pageLimit: 20}}},
		"definition hidden": {unknown: map[string]bool{"res_order": true}},
	} {
		for _, refusal := range []*interfaces.VegaResourceQueryParameterError{
			{PublicDetails: "invalid date", Kind: interfaces.DependencyInvalidTemporalFormat},
			{PublicDetails: "API field \"f_id\" is not filterable"},
		} {
			plan, schema := compileBindJoin(t, query, nil)
			read := func(context.Context, string, *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
				return nil, refusal
			}
			_, _, err := runBindJoin(context.Background(), plan, schema.withSources(facts), read, nil,
				defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT)
			var tooMany *TooManyValuesError
			if !errors.Is(err, refusal) || errors.As(err, &tooMany) {
				t.Errorf("%s, %s: err = %v, want the refusal as it came", name, refusal.PublicDetails, err)
			}
		}
	}
}
