// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// shipmentSchema has one object type with a date, a datetime and a second date
// property, which is what date arithmetic needs.
func shipmentSchema(t *testing.T) *Schema {
	t.Helper()
	return testSchema(t, &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{shipmentObjectType()}})
}

func shipmentObjectType() *interfaces.ObjectType {
	typed := func(name, column, kind string) *interfaces.DataProperty {
		p := dataProperty(name, column)
		p.Type = kind
		return p
	}
	shipment := objectType("ot_shipment", "Shipment", resource("res_shipment", "shipments"),
		typed("id", "f_id", "integer"),
		typed("ordered", "f_ordered", "date"),
		typed("delivered", "f_delivered", "datetime"),
		typed("due", "f_due", "date"),
		typed("stamp", "f_stamp", "timestamp"),
		typed("note", "f_note", "string"),
	)
	shipment.PrimaryKeys = []string{"id"}
	return shipment
}

// shipmentService runs queries over the shipment data in the bind-join
// executor, with the start of each query fixed at now.
func shipmentService(now time.Time) *cypherQueryService {
	service := bindJoinService(&accountDataAPI{api: newFakeDataAPI(shipmentData())}, nil)
	service.schema = &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{shipmentObjectType()}}
	service.now = func() time.Time { return now }
	return service
}

func shipmentData() map[string][]map[string]any {
	return map[string][]map[string]any{
		"res_shipment": {
			{"f_id": 1, "f_ordered": "2024-01-31", "f_delivered": "2024-03-01T10:30:00Z", "f_due": "2024-02-29", "f_stamp": "2024-01-31T23:00:00Z", "f_note": "a"},
			{"f_id": 2, "f_ordered": "2023-12-31T00:00:00Z", "f_delivered": "2024-01-01T00:00:00Z", "f_due": "2024-12-31", "f_stamp": "2024-12-31T12:00:00Z", "f_note": "b"},
			{"f_id": 3, "f_ordered": "2024-02-28", "f_delivered": nil, "f_due": nil, "f_stamp": nil, "f_note": "c"},
			{"f_id": 4, "f_ordered": nil, "f_delivered": "2024-05-05T05:05:05Z", "f_due": "2024-05-05", "f_stamp": nil, "f_note": "d"},
		},
	}
}

// compileShipment compiles a query against the shipment schema with a fixed
// start time.
func compileShipment(t *testing.T, query string, parameters map[string]any, now time.Time) (*Plan, *Schema, error) {
	t.Helper()
	tree, err := Parse(query)
	if err != nil {
		t.Fatalf("Parse(%q): %v", query, err)
	}
	analyzed, err := Analyze(tree)
	if err != nil {
		return nil, nil, err
	}
	schema := shipmentSchema(t)
	plan, err := Compile(analyzed, schema, CompileOptions{Parameters: parameters, Now: now})
	return plan, schema, err
}

func runShipment(t *testing.T, query string, parameters map[string]any, now time.Time) [][]any {
	t.Helper()
	plan, schema, err := compileShipment(t, query, parameters, now)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if plan.SQLOnly {
		t.Fatalf("%s: the plan is SQL-only, want it to run in memory", query)
	}
	api := newFakeDataAPI(shipmentData())
	_, entries, err := runBindJoin(context.Background(), plan, schema, api.read, nil, defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	rows := make([][]any, 0, len(entries))
	for _, entry := range entries {
		row := make([]any, 0, len(plan.Select))
		for _, column := range plan.Select {
			row = append(row, plainValue(entry[column.Alias]))
		}
		rows = append(rows, row)
	}
	return rows
}

var fixedNow = time.Date(2024, 2, 15, 9, 30, 0, 0, time.UTC)

// dateArithmeticCases are run in memory, and their SQL is checked, so that the
// two paths are held to the same expectations. The rows are those of
// shipmentData in order of id.
var dateArithmeticCases = []struct {
	name       string
	query      string
	parameters map[string]any
	want       [][]any
	sql        string
}{
	{
		name:  "date plus days crosses a month and a leap day",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: 30}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-03-01"}, {2, "2024-01-30"}, {3, "2024-03-29"}, {4, nil}},
		sql:   "SELECT t0.`f_id` AS `id`, t0.`f_ordered` AS `d`",
	},
	{
		name:  "date minus weeks and days",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered - duration({weeks: 1, days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-01-23"}, {2, "2023-12-23"}, {3, "2024-02-20"}, {4, nil}},
		sql:   "t0.`f_ordered` AS `d`",
	},
	{
		name:  "date plus a year of days crosses a year",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: 366}) AS d ORDER BY id",
		want:  [][]any{{1, "2025-01-31"}, {2, "2024-12-31"}, {3, "2025-02-28"}, {4, nil}},
		sql:   "t0.`f_ordered` AS `d`",
	},
	{
		name:  "datetime plus hours and minutes stays a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.delivered + duration({hours: 36, minutes: 30}) AS d ORDER BY id",
		want: [][]any{{1, "2024-03-02T23:00:00"}, {2, "2024-01-02T12:30:00"}, {3, nil},
			{4, "2024-05-06T17:35:05"}},
		sql: "t0.`f_delivered` AS `d`",
	},
	{
		name:  "datetime minus days keeps its time of day",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.delivered - duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-29T10:30:00"}, {2, "2023-12-31T00:00:00"}, {3, nil}, {4, "2024-05-04T05:05:05"}},
		sql:   "t0.`f_delivered` AS `d`",
	},
	{
		name:  "date plus hours becomes a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({hours: 12}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-01-31T12:00:00"}, {2, "2023-12-31T12:00:00"}, {3, "2024-02-28T12:00:00"}, {4, nil}},
		sql:   "t0.`f_ordered` AS `d`",
	},
	{
		name:  "timestamp property is a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.stamp + duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-01T23:00:00"}, {2, "2025-01-01T12:00:00"}, {3, nil}, {4, nil}},
		sql:   "t0.`f_stamp` AS `d`",
	},
	{
		name:       "amounts from parameters",
		query:      "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: $n, weeks: $w}) AS d ORDER BY id",
		parameters: map[string]any{"n": 3, "w": float64(2)},
		want:       [][]any{{1, "2024-02-17"}, {2, "2024-01-17"}, {3, "2024-03-16"}, {4, nil}},
		sql:        "t0.`f_ordered` AS `d`",
	},
	{
		name:  "a shift of a shift",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: 1}) + duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-02"}, {2, "2024-01-02"}, {3, "2024-03-01"}, {4, nil}},
		sql:   "t0.`f_ordered` AS `d`",
	},
	{
		name:  "days between two dates, partial days dropped",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.delivered).days AS n ORDER BY id",
		want:  [][]any{{1, 30}, {2, 1}, {3, nil}, {4, nil}},
		sql:   "% 86400000000) / 86400000000 AS SIGNED) AS `n`",
	},
	{
		name:  "days are negative when the second date is earlier, truncated toward zero",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.delivered, s.ordered).days AS n ORDER BY id",
		want:  [][]any{{1, -30}, {2, -1}, {3, nil}, {4, nil}},
		sql:   "% 86400000000) / 86400000000 AS SIGNED) AS `n`",
	},
	{
		name:  "days between two date properties over a leap year",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.due).days AS n ORDER BY id",
		want:  [][]any{{1, 29}, {2, 366}, {3, nil}, {4, nil}},
		sql:   "+ DAY(t0.`f_ordered`)) AS SIGNED) AS `n`",
	},
	{
		name:  "inDays over a shifted date",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.ordered + duration({days: 45})).days AS n ORDER BY id",
		want:  [][]any{{1, 45}, {2, 45}, {3, 45}, {4, nil}},
		sql:   "+ DAY(t0.`f_ordered`)) + 45 AS SIGNED) AS `n`",
	},
	{
		name:  "inDays is a number in arithmetic",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.due).days * 2 AS n ORDER BY id",
		want:  [][]any{{1, 58}, {2, 732}, {3, nil}, {4, nil}},
		sql:   "AS SIGNED) * 2 AS `n`",
	},
	{
		name:  "inDays in an aggregate",
		query: "MATCH (s:Shipment) RETURN avg(duration.inDays(s.ordered, s.due).days) AS n",
		want:  [][]any{{197.5}},
		sql:   "AVG(CAST(",
	},
	{
		name:  "inDays in sum and max",
		query: "MATCH (s:Shipment) RETURN sum(duration.inDays(s.ordered, s.due).days) AS total, max(duration.inDays(s.ordered, s.due).days) AS most",
		want:  [][]any{{395, 366}},
		sql:   "SUM(CAST(",
	},
	{
		name:  "a logic-property style condition: delivered 30 or more days after the order",
		query: "MATCH (s:Shipment) WHERE duration.inDays(s.ordered, s.delivered).days >= 30 RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "/ 86400000000 AS SIGNED) >= 30",
	},
	{
		name:  "a shifted date on one side of a comparison",
		query: "MATCH (s:Shipment) WHERE s.delivered > s.ordered + duration({days: 30}) RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "> 2592000000000",
	},
	{
		name:  "a shifted date on the left against a date constant",
		query: "MATCH (s:Shipment) WHERE s.due - duration({days: 1}) >= date('2024-02-28') RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {2}, {4}},
		sql:   "WHERE t0.`f_due` >= '2024-02-29'",
	},
	{
		name:       "a date constant plus days against a date parameter",
		query:      "MATCH (s:Shipment) WHERE s.ordered <= date('2024-02-26') + duration({days: 2}) AND s.ordered >= date($from) RETURN s.id AS id ORDER BY id",
		parameters: map[string]any{"from": "2024-02-01"},
		want:       [][]any{{3}},
		sql:        "WHERE t0.`f_ordered` <= '2024-02-28' AND t0.`f_ordered` >= '2024-02-01'",
	},
	{
		name:  "ordering by a shifted date",
		query: "MATCH (s:Shipment) WHERE s.ordered IS NOT NULL RETURN s.id AS id ORDER BY s.ordered + duration({days: 1}) DESC",
		want:  [][]any{{3}, {1}, {2}},
		sql:   "ORDER BY t0.`f_ordered` DESC",
	},
	{
		name:  "grouping by a shifted date",
		query: "MATCH (s:Shipment) WHERE s.due IS NOT NULL RETURN s.due + duration({days: 1}) AS d, count(*) AS n ORDER BY d",
		want:  [][]any{{"2024-03-01", 1}, {"2024-05-06", 1}, {"2025-01-01", 1}},
		sql:   "GROUP BY t0.`f_due`",
	},
	{
		name:  "date() is the start of the query",
		query: "MATCH (s:Shipment) WHERE s.due >= date() RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {2}, {4}},
		sql:   "WHERE t0.`f_due` >= '2024-02-15'",
	},
	{
		name:  "datetime() is the start of the query",
		query: "MATCH (s:Shipment) WHERE s.delivered < datetime() RETURN s.id AS id ORDER BY id",
		want:  [][]any{{2}},
		sql:   "WHERE t0.`f_delivered` < '2024-02-15T09:30:00'",
	},
	{
		name:  "inDays from date() uses one instant",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(date(), s.due).days AS n ORDER BY id",
		want:  [][]any{{1, 14}, {2, 320}, {3, nil}, {4, 80}},
		sql:   "+ DAY(t0.`f_due`)) - 739237 AS SIGNED) AS `n`",
	},
	{
		name:  "date() plus days",
		query: "MATCH (s:Shipment) WHERE s.due <= date() + duration({days: 14}) AND s.due >= date() RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "t0.`f_due` <= '2024-02-29'",
	},
	{
		name:  "a date moved into the day against a datetime constant",
		query: "MATCH (s:Shipment) WHERE s.ordered + duration({hours: 12}) >= datetime('2024-01-31T12:00:01') RETURN s.id AS id ORDER BY id",
		want:  [][]any{{3}},
		sql:   "WHERE t0.`f_ordered` > '2024-01-31'",
	},
	{
		name:  "a date is never equal to a time inside a day",
		query: "MATCH (s:Shipment) WHERE NOT s.ordered + duration({hours: 12}) = datetime('2024-01-31T12:00:01') RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {2}, {3}},
		sql:   "WHERE NOT t0.`f_ordered` <> t0.`f_ordered`",
	},
	{
		name:  "a constant on the left of a shifted datetime",
		query: "MATCH (s:Shipment) WHERE datetime('2024-01-02T01:00:00') < s.delivered + duration({hours: 25}) RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {4}},
		sql:   "WHERE t0.`f_delivered` > '2024-01-01T00:00:00'",
	},
	{
		name:  "two shifted dates",
		query: "MATCH (s:Shipment) WHERE s.ordered + duration({weeks: 5}) >= s.due + duration({days: 6}) RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   ">= -29",
	},
	{
		name:  "a comparison past the last year a date can be written in",
		query: "MATCH (s:Shipment) WHERE s.ordered < date('9999-12-31') + duration({days: 1}) RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {2}, {3}},
		sql:   "WHERE t0.`f_ordered` = t0.`f_ordered`",
	},
	{
		name:  "inDays with hours on a date",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered + duration({hours: 12}), s.due).days AS n ORDER BY id",
		want:  [][]any{{1, 28}, {2, 365}, {3, nil}, {4, nil}},
		sql:   "- 43200000000",
	},
	{
		name:  "the earliest and latest shifted dates",
		query: "MATCH (s:Shipment) RETURN min(s.ordered + duration({days: 1})) AS first, max(s.delivered - duration({hours: 1})) AS last, count(s.due + duration({days: 1})) AS n",
		want:  [][]any{{"2024-01-01", "2024-05-05T04:05:05", 3}},
		sql:   "SELECT MIN(t0.`f_ordered`) AS `first`, MAX(t0.`f_delivered`) AS `last`, COUNT(t0.`f_due`) AS `n`",
	},
	{
		name:  "the days between the first and the last date",
		query: "MATCH (s:Shipment) RETURN duration.inDays(min(s.ordered), max(s.ordered)).days AS n",
		want:  [][]any{{59}},
		sql:   "YEAR(MAX(t0.`f_ordered`))",
	},
	{
		name:  "a group whose latest date is long ago",
		query: "MATCH (s:Shipment) WITH s.id AS id, max(s.due) AS last WHERE last < date() + duration({days: 15}) RETURN id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "HAVING MAX(t0.`f_due`) < '2024-03-01'",
	},
	{
		name:  "a shifted date tested in RETURN",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.due > date() + duration({days: 15}) AS later ORDER BY id",
		want:  [][]any{{1, false}, {2, true}, {3, nil}, {4, true}},
		sql:   "CASE WHEN t0.`f_due` > '2024-03-01' THEN 1",
	},
	{
		name:  "the year, month and day of a date",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered.year AS y, s.ordered.month AS m, s.delivered.day AS d ORDER BY id",
		want:  [][]any{{1, 2024, 1, 1}, {2, 2023, 12, 1}, {3, 2024, 2, nil}, {4, nil, nil, 5}},
		sql:   "YEAR(t0.`f_ordered`) AS `y`, MONTH(t0.`f_ordered`) AS `m`, DAY(t0.`f_delivered`) AS `d`",
	},
	{
		name:  "grouping by a year",
		query: "MATCH (s:Shipment) WHERE s.ordered IS NOT NULL RETURN s.ordered.year AS y, count(*) AS n ORDER BY y DESC",
		want:  [][]any{{2024, 2}, {2023, 1}},
		sql:   "GROUP BY YEAR(t0.`f_ordered`) ORDER BY `y` DESC",
	},
	{
		name:  "testing and sorting by parts of a date",
		query: "MATCH (s:Shipment) WHERE s.ordered.year = 2024 AND s.ordered.month < 3 RETURN s.id AS id ORDER BY s.ordered.month DESC",
		want:  [][]any{{3}, {1}},
		sql:   "WHERE YEAR(t0.`f_ordered`) = 2024 AND MONTH(t0.`f_ordered`) < 3 ORDER BY MONTH(t0.`f_ordered`) DESC",
	},
	{
		name:  "a year among several",
		query: "MATCH (s:Shipment) WHERE NOT s.ordered.year IN [2023, 2025] RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {3}},
		sql:   "WHERE NOT (YEAR(t0.`f_ordered`) = 2023 OR YEAR(t0.`f_ordered`) = 2025)",
	},
	{
		name:  "last year, from today",
		query: "MATCH (s:Shipment) WHERE s.ordered.year = date().year - 1 RETURN s.id AS id",
		want:  [][]any{{2}},
		sql:   "WHERE YEAR(t0.`f_ordered`) = 2024 - 1",
	},
	{
		name:  "the year of the latest date, and of a date a parameter gives",
		query: "MATCH (s:Shipment) RETURN max(s.ordered).year - date($since).year AS years", parameters: map[string]any{"since": "2020-06-01"},
		want: [][]any{{4}},
		sql:  "YEAR(MAX(t0.`f_ordered`)) - 2020",
	},
	{
		name:  "the year of a date a WITH named",
		query: "MATCH (s:Shipment) WITH s.id AS id, s.ordered AS d, s RETURN id, d.year * 100 + s.ordered.month AS ym ORDER BY id",
		want:  [][]any{{1, 202401}, {2, 202312}, {3, 202402}, {4, nil}},
		sql:   "YEAR(t0.`f_ordered`) * 100 + MONTH(t0.`f_ordered`) AS `ym`",
	},
}

// vegaRefuses are the MySQL date functions vega-backend's SQL compiler does
// not take, on any data source.
var vegaRefuses = []string{"DATE_ADD", "DATE_SUB", "INTERVAL", "TIMESTAMPDIFF", "DATEDIFF"}

func TestDateArithmeticInMemory(t *testing.T) {
	for _, tc := range dateArithmeticCases {
		t.Run(tc.name, func(t *testing.T) {
			got := runShipment(t, tc.query, tc.parameters, fixedNow)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s\n got %v\nwant %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestDateArithmeticSQL(t *testing.T) {
	for _, tc := range dateArithmeticCases {
		t.Run(tc.name, func(t *testing.T) {
			plan, _, err := compileShipment(t, tc.query, tc.parameters, fixedNow)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if plan.SQLOnly {
				t.Fatalf("%s: the plan is SQL-only", tc.query)
			}
			sql, err := Generate(plan, GenerateOptions{})
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if !strings.Contains(sql, tc.sql) {
				t.Fatalf("%s\nSQL lacks %q:\n%s", tc.query, tc.sql, sql)
			}
			for _, refused := range vegaRefuses {
				if strings.Contains(sql, refused) {
					t.Fatalf("%s\nvega-backend refuses %s:\n%s", tc.query, refused, sql)
				}
			}
		})
	}
}

// date() is the wall clock of the platform time zone, whatever zone the
// instant is given in.
func TestCurrentDateUsesPlatformTimeZone(t *testing.T) {
	now := time.Date(2024, 2, 14, 20, 0, 0, 0, time.UTC) // 04:00 on the 15th in Shanghai
	for _, tc := range []struct {
		zone string
		want string
	}{
		{zone: "", want: "'2024-02-14'"},
		{zone: "UTC", want: "'2024-02-14'"},
		{zone: "Asia/Shanghai", want: "'2024-02-15'"},
		{zone: "No/Such_Zone", want: "'2024-02-14'"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			t.Setenv("TZ", tc.zone)
			plan, _, err := compileShipment(t, "MATCH (s:Shipment) WHERE s.due >= date() RETURN s.id AS id", nil, now)
			if err != nil {
				t.Fatal(err)
			}
			sql, err := Generate(plan, GenerateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sql, ">= "+tc.want) {
				t.Fatalf("SQL lacks %s:\n%s", tc.want, sql)
			}
		})
	}
}

// The same instant is used throughout a query, even one with a subquery.
func TestCurrentDateIsOneInstantPerQuery(t *testing.T) {
	plan, _, err := compileShipment(t,
		"MATCH (s:Shipment) WHERE s.due >= date() AND s.delivered < datetime() AND duration.inDays(date(), s.due).days > 0 RETURN s.id AS id",
		nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := Generate(plan, GenerateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"'2024-02-15'", "'2024-02-15T09:30:00'"} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL lacks %s:\n%s", want, sql)
		}
	}
	// With no start time given, the compiler reads the clock once.
	if _, _, err := compileShipment(t, "MATCH (s:Shipment) WHERE s.due >= date() RETURN s.id AS id", nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestDateArithmeticRefuses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "the year of a string",
			query: "MATCH (s:Shipment) RETURN s.note.year AS y",
			want:  []string{"s.note is string, which is not a date"},
		},
		{
			name:  "the year of a count a WITH named",
			query: "MATCH (s:Shipment) WITH count(*) AS n RETURN n.year AS y",
			want:  []string{"count(*) is not a date"},
		},
		{
			name:  "a null check of a year",
			query: "MATCH (s:Shipment) WHERE s.ordered.year IS NOT NULL RETURN s.id",
			want:  []string{"test the date itself"},
		},
		{
			name:  "a part of a date other than year, month and day",
			query: "MATCH (s:Shipment) RETURN s.ordered.quarter AS q",
			want:  []string{".year, .month and .day"},
		},
		{
			name:  "year() as a function",
			query: "MATCH (s:Shipment) RETURN year(s.ordered) AS y",
			want:  []string{".year, .month and .day"},
		},
		{
			name:  "the year of a shifted date",
			query: "MATCH (s:Shipment) RETURN (s.ordered + duration({days: 1})).year AS y",
			want:  []string{"a date plus or minus a duration"},
		},
		{
			name:  "date plus a bare number",
			query: "MATCH (s:Shipment) RETURN s.ordered + 30 AS d",
			want:  []string{"duration({days: 30})"},
		},
		{
			name:  "datetime plus a bare number",
			query: "MATCH (s:Shipment) RETURN s.delivered + 1 AS d",
			want:  []string{"duration({days: 30})"},
		},
		{
			name:  "months",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({months: 1}) AS d",
			want:  []string{"months", "convert to days"},
		},
		{
			name:  "years",
			query: "MATCH (s:Shipment) RETURN s.ordered - duration({years: 1}) AS d",
			want:  []string{"years", "convert to days"},
		},
		{
			name:  "a fractional amount",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({days: 1.5}) AS d",
			want:  []string{"must be an integer", "{days: 1, hours: 12}"},
		},
		{
			name:  "a fractional amount from a parameter",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({days: $n}) AS d",
			want:  []string{"must be an integer"},
		},
		{
			name:  "an unknown unit",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({fortnights: 1}) AS d",
			want:  []string{"fortnights"},
		},
		{
			name:  "inDays over numbers",
			query: "MATCH (s:Shipment) RETURN duration.inDays(s.id, s.ordered).days AS n",
			want:  []string{"both arguments must be dates"},
		},
		{
			name:  "inDays over strings",
			query: "MATCH (s:Shipment) RETURN duration.inDays(s.note, s.ordered).days AS n",
			want:  []string{"both arguments must be dates"},
		},
		{
			name:  "inDays over a string constant",
			query: "MATCH (s:Shipment) RETURN duration.inDays('2024-01-01', s.ordered).days AS n",
			want:  []string{"both arguments must be dates"},
		},
		{
			name:  "a bare duration returned",
			query: "MATCH (s:Shipment) RETURN duration({days: 1}) AS d",
			want:  []string{"durations are only for date arithmetic", ".days"},
		},
		{
			name:  "a bare inDays returned",
			query: "MATCH (s:Shipment) RETURN duration.inDays(s.ordered, s.delivered) AS d",
			want:  []string{"durations are only for date arithmetic", ".days"},
		},
		{
			name:  "inDays with another field",
			query: "MATCH (s:Shipment) RETURN duration.inDays(s.ordered, s.delivered).hours AS d",
			want:  []string{"durations are only for date arithmetic", ".days"},
		},
		{
			name:  "a duration summed over rows",
			query: "MATCH (s:Shipment) RETURN sum(duration({days: 1})) AS d",
			want:  []string{"durations are only for date arithmetic"},
		},
		{
			name:  "a duration on the left",
			query: "MATCH (s:Shipment) RETURN duration({days: 1}) + s.ordered AS d",
			want:  []string{"duration"},
		},
		{
			name:  "two dates subtracted",
			query: "MATCH (s:Shipment) RETURN s.delivered - s.ordered AS d",
			want:  []string{"duration.inDays"},
		},
		{
			name:  "a duration times a number",
			query: "MATCH (s:Shipment) RETURN s.ordered * duration({days: 1}) AS d",
			want:  []string{"duration"},
		},
		{
			name:  "a shift of a string",
			query: "MATCH (s:Shipment) RETURN s.note + duration({days: 1}) AS d",
			want:  []string{"date"},
		},
		{
			name:  "a shift of a number",
			query: "MATCH (s:Shipment) RETURN s.id + duration({days: 1}) AS d",
			want:  []string{"date"},
		},
		{
			name:  "a date compared with a number through a shift",
			query: "MATCH (s:Shipment) WHERE s.ordered + duration({days: 1}) > 5 RETURN s.id AS id",
			want:  []string{"date"},
		},
		{
			name:  "an empty duration",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({}) AS d",
			want:  []string{"duration"},
		},
		{
			name:  "a repeated unit",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({days: 1, days: 2}) AS d",
			want:  []string{"days"},
		},
		{
			name:  "an amount that is not a constant",
			query: "MATCH (s:Shipment) RETURN s.ordered + duration({days: s.id}) AS d",
			want:  []string{"amount"},
		},
		{
			name:  "localdatetime with no argument",
			query: "MATCH (s:Shipment) WHERE s.delivered < localdatetime() RETURN s.id AS id",
			want:  []string{"datetime()"},
		},
		{
			name:  "a date fraction of a second in a constant",
			query: "MATCH (s:Shipment) WHERE s.ordered < datetime('2024-01-01T00:00:00.5') + duration({days: 1}) RETURN s.id AS id",
			want:  []string{"fraction"},
		},
		{
			name:  "a shifted date inside coalesce",
			query: "MATCH (s:Shipment) RETURN coalesce(s.due + duration({days: 1}), s.ordered) AS d",
			want:  []string{"a date plus or minus a duration", "column of its own"},
		},
		{
			name:  "a shifted date as a branch of CASE",
			query: "MATCH (s:Shipment) RETURN CASE WHEN s.id > 1 THEN s.due + duration({days: 1}) END AS d",
			want:  []string{"a date plus or minus a duration", "column of its own"},
		},
		{
			name:  "a shifted date as text",
			query: "MATCH (s:Shipment) RETURN toString(s.due + duration({days: 1})) AS d",
			want:  []string{"a date plus or minus a duration", "column of its own"},
		},
		{
			name:  "shifted dates averaged",
			query: "MATCH (s:Shipment) RETURN avg(s.due + duration({days: 1})) AS d",
			want:  []string{"avg takes numbers"},
		},
		{
			name:  "a duration longer than the calendar",
			query: "MATCH (s:Shipment) RETURN s.due + duration({weeks: 1000000}) AS d",
			want:  []string{"10000 years"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parameters := map[string]any(nil)
			if strings.Contains(tc.query, "$n") {
				parameters = map[string]any{"n": 1.5}
			}
			_, _, err := compileShipment(t, tc.query, parameters, fixedNow)
			if err == nil {
				t.Fatalf("%s: compiled, want it refused", tc.query)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s\nerr = %v\nwant it to mention %q", tc.query, err, want)
				}
			}
		})
	}
}

// Date arithmetic reads the properties it uses, and nothing is pushed down.
func TestDateArithmeticReadsItsColumns(t *testing.T) {
	plan, schema, err := compileShipment(t,
		"MATCH (s:Shipment) WHERE s.delivered > s.ordered + duration({days: 30}) RETURN s.id AS id", nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeDataAPI(shipmentData())
	if _, _, err := runBindJoin(context.Background(), plan, schema, api.read, nil, defaultBindJoinLimits, interfaces.CYPHER_DEFAULT_LIMIT); err != nil {
		t.Fatal(err)
	}
	reads := api.readsOf("res_shipment")
	if len(reads) == 0 {
		t.Fatal("no read of the shipments")
	}
	fields := strings.Join(reads[0].OutputFields, ",")
	for _, want := range []string{"f_id", "f_ordered", "f_delivered"} {
		if !strings.Contains(fields, want) {
			t.Errorf("output fields %s lack %s", fields, want)
		}
	}
	if reads[0].FilterCondition != nil {
		t.Errorf("filter_condition = %v, want the comparison evaluated in memory", reads[0].FilterCondition)
	}
}

// Postgres is not submitted to, so counting days is not generated for it.
func TestDateArithmeticOnlyInMySQL(t *testing.T) {
	plan, _, err := compileShipment(t, "MATCH (s:Shipment) RETURN duration.inDays(s.ordered, s.due).days AS n", nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(plan, GenerateOptions{Dialect: DialectPostgres}); err == nil {
		t.Fatal("generated date arithmetic for Postgres, want it refused")
	}
}

func TestDateArithmeticTypes(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"MATCH (s:Shipment) RETURN s.ordered + duration({days: 1}) AS d, s.delivered - duration({hours: 1}) AS e, duration.inDays(s.ordered, s.due).days AS n",
			[]string{"date", "datetime", "integer"}},
		{"MATCH (s:Shipment) RETURN s.ordered + duration({hours: 1}) AS d, avg(duration.inDays(s.ordered, s.due).days) AS a",
			[]string{"datetime", "float"}},
		{"MATCH (s:Shipment) RETURN s.stamp + duration({days: 1}) AS d, sum(duration.inDays(s.ordered, s.due).days) AS a",
			[]string{"datetime", "integer"}},
		{"MATCH (s:Shipment) RETURN s.ordered.year AS y, max(s.stamp).month AS m", []string{"integer", "integer"}},
	} {
		plan, schema, err := compileShipment(t, tc.query, nil, fixedNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		var got []string
		for _, column := range plan.Select {
			got = append(got, columnType(plan, schema, column))
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s\n types %v, want %v", tc.query, got, tc.want)
		}
	}
}

// The service reads its clock once for a query, so date() on either path is
// the same day, and the result names the type of each column.
func TestDateArithmeticThroughTheService(t *testing.T) {
	service := shipmentService(fixedNow)
	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (s:Shipment) WHERE s.due >= date() " +
			"RETURN s.id AS id, s.due + duration({days: 1}) AS next, duration.inDays(date(), s.due).days AS left ORDER BY id",
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []map[string]any{
		{"id": json.Number("1"), "next": "2024-03-01", "left": json.Number("14")},
		{"id": json.Number("2"), "next": "2025-01-01", "left": json.Number("320")},
		{"id": json.Number("4"), "next": "2024-05-06", "left": json.Number("80")},
	}
	if !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %v, want %v", result.Entries, want)
	}
}

func TestExplainReportsDateArithmeticTypes(t *testing.T) {
	service := shipmentService(fixedNow)
	result, err := service.Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Explain: true,
		Query: "MATCH (s:Shipment) RETURN s.ordered + duration({days: 1}) AS a, s.delivered + duration({days: 1}) AS b, " +
			"duration.inDays(s.ordered, s.delivered).days AS c",
	})
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	plan := result.Plan
	if plan == nil {
		t.Fatal("explain returned no plan")
	}
	var got []string
	for _, column := range plan.Columns {
		if column.Type == nil {
			t.Fatalf("column %s has no type: %+v", column.Name, plan.Columns)
		}
		got = append(got, column.Type.Kind)
	}
	if want := []string{"date", "datetime", "integer"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("column types = %v, want %v", got, want)
	}
	if !slices.Contains(plan.Reads, "ot_shipment.ordered") || !slices.Contains(plan.Reads, "ot_shipment.delivered") {
		t.Errorf("reads = %v", plan.Reads)
	}
}

// A date computed in a WITH carries into the clause after it.
func TestDateArithmeticAfterWith(t *testing.T) {
	plan, _, err := compileShipment(t,
		"MATCH (s:Shipment) WITH s.id AS id, s.ordered + duration({days: 7}) AS week RETURN id, week ORDER BY id", nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := Generate(plan, GenerateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "t0.`f_ordered` AS `week`") {
		t.Fatalf("SQL lacks the date the shift is applied to:\n%s", sql)
	}
}

// A part of a date is an integer in the clauses after its WITH as well, where %
// asks for one.
func TestDatePartAfterWithIsAnInteger(t *testing.T) {
	for _, tc := range []struct{ query, sql string }{
		{"MATCH (s:Shipment) WITH s.ordered.year AS part, count(*) AS n RETURN part % 4 AS k, sum(n) AS total", "w.`part` % 4 AS `k`"},
		{"MATCH (s:Shipment) WITH s.ordered.month AS part, count(*) AS n RETURN part % 3 AS k, sum(n) AS total", "w.`part` % 3 AS `k`"},
		{"MATCH (s:Shipment) WITH s.delivered.day AS part, count(*) AS n RETURN part % 7 AS k, sum(n) AS total", "w.`part` % 7 AS `k`"},
		{"MATCH (s:Shipment) WITH s.due AS due, max(s.ordered).year AS part RETURN part % 4 AS k, count(due) AS total", "w.`part` % 4 AS `k`"},
		{"MATCH (s:Shipment) WITH s.ordered.year AS y, count(*) AS n WITH y - 1 AS part, n RETURN part % 2 AS k, sum(n) AS total", "(w.`y` - 1) % 2 AS `k`"},
	} {
		plan, schema, err := compileShipment(t, tc.query, nil, fixedNow)
		if err != nil {
			t.Errorf("%s: %v", tc.query, err)
			continue
		}
		if got := columnType(plan, schema, plan.Select[0]); got != "integer" {
			t.Errorf("%s\n k is %s, want integer", tc.query, got)
		}
		sql, err := Generate(plan, GenerateOptions{})
		if err != nil {
			t.Errorf("%s: %v", tc.query, err)
			continue
		}
		if !strings.Contains(sql, tc.sql) {
			t.Errorf("%s\n SQL lacks %s:\n%s", tc.query, tc.sql, sql)
		}
	}
}

// A constant is not a column: date() cannot be returned on its own, and the
// refusal names it rather than showing an empty string.
func TestCurrentDateAloneIsNotReturned(t *testing.T) {
	_, _, err := compileShipment(t, "MATCH (s:Shipment) RETURN date() AS today", nil, fixedNow)
	if err == nil || !strings.Contains(err.Error(), "date()") {
		t.Fatalf("err = %v, want it to name date()", err)
	}
}

// SQL returns the date a shift starts from, and the shift is applied to the
// rows as they come back, in the form the data source wrote the date in.
func TestShiftedDatesAreMovedInTheResult(t *testing.T) {
	plan, _, err := compileShipment(t, "MATCH (s:Shipment) RETURN s.ordered + duration({days: 30}) AS d, "+
		"s.ordered - duration({hours: 1}) AS h, s.delivered + duration({days: 1, seconds: 30}) AS t, s.due AS due", nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	columns := []interfaces.RawQueryColumn{{Name: "d", Type: "date"}, {Name: "h", Type: "date"},
		{Name: "t", Type: "timestamp"}, {Name: "due", Type: "date"}}
	entries := []map[string]any{
		{"d": "2024-01-31T00:00:00+08:00", "h": "2024-01-31T00:00:00+08:00", "t": "2024-02-28T23:59:59.25+08:00", "due": "2024-01-31T00:00:00+08:00"},
		{"d": "2024-01-31", "h": "2024-01-31", "t": "2024-02-28 23:59:59", "due": "2024-01-31"},
		{"d": "9999-12-31T00:00:00Z", "h": nil, "t": "2024-02-28T23:59:59", "due": nil},
	}
	finishComputedColumns(plan, columns, entries)
	if want := []map[string]any{
		{"d": "2024-03-01T00:00:00+08:00", "h": "2024-01-30T23:00:00+08:00", "t": "2024-03-01T00:00:29.25+08:00", "due": "2024-01-31T00:00:00+08:00"},
		{"d": "2024-03-01", "h": "2024-01-30T23:00:00", "t": "2024-03-01 00:00:29", "due": "2024-01-31"},
		{"d": nil, "h": nil, "t": "2024-03-01T00:00:29", "due": nil},
	}; !reflect.DeepEqual(entries, want) {
		t.Errorf("entries = %v\nwant %v", entries, want)
	}
	if columns[0].Type != "date" || columns[1].Type != "datetime" || columns[2].Type != "timestamp" {
		t.Errorf("columns = %v", columns)
	}
}

// A shift made before a WITH that groups again still moves the result.
func TestShiftedDatesArePassedOn(t *testing.T) {
	plan, _, err := compileShipment(t, "MATCH (s:Shipment) WITH s.due AS g, max(s.ordered) + duration({days: 7}) AS due "+
		"WITH min(due) AS first, max(g) AS last RETURN first, last", nil, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	columns := []interfaces.RawQueryColumn{{Name: "first", Type: "date"}, {Name: "last", Type: "date"}}
	entries := []map[string]any{{"first": "2024-01-31", "last": "2024-12-31"}}
	finishComputedColumns(plan, columns, entries)
	if want := (map[string]any{"first": "2024-02-07", "last": "2024-12-31"}); !reflect.DeepEqual(entries[0], want) {
		t.Fatalf("entries = %v, want %v", entries[0], want)
	}
}
