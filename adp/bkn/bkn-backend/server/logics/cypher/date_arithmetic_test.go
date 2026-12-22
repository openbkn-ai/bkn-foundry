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
		sql:   "DATE_ADD(t0.`f_ordered`, INTERVAL 30 DAY)",
	},
	{
		name:  "date minus weeks and days",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered - duration({weeks: 1, days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-01-23"}, {2, "2023-12-23"}, {3, "2024-02-20"}, {4, nil}},
		sql:   "DATE_SUB(t0.`f_ordered`, INTERVAL 8 DAY)",
	},
	{
		name:  "date plus a year of days crosses a year",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: 366}) AS d ORDER BY id",
		want:  [][]any{{1, "2025-01-31"}, {2, "2024-12-31"}, {3, "2025-02-28"}, {4, nil}},
		sql:   "INTERVAL 366 DAY",
	},
	{
		name:  "datetime plus hours and minutes stays a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.delivered + duration({hours: 36, minutes: 30}) AS d ORDER BY id",
		want: [][]any{{1, "2024-03-02T23:00:00"}, {2, "2024-01-02T12:30:00"}, {3, nil},
			{4, "2024-05-06T17:35:05"}},
		sql: "DATE_ADD(t0.`f_delivered`, INTERVAL 131400 SECOND)",
	},
	{
		name:  "datetime minus days keeps its time of day",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.delivered - duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-29T10:30:00"}, {2, "2023-12-31T00:00:00"}, {3, nil}, {4, "2024-05-04T05:05:05"}},
		sql:   "DATE_SUB(t0.`f_delivered`, INTERVAL 1 DAY)",
	},
	{
		name:  "date plus hours becomes a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({hours: 12}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-01-31T12:00:00"}, {2, "2023-12-31T12:00:00"}, {3, "2024-02-28T12:00:00"}, {4, nil}},
		sql:   "DATE_ADD(t0.`f_ordered`, INTERVAL 43200 SECOND)",
	},
	{
		name:  "timestamp property is a datetime",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.stamp + duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-01T23:00:00"}, {2, "2025-01-01T12:00:00"}, {3, nil}, {4, nil}},
		sql:   "DATE_ADD(t0.`f_stamp`, INTERVAL 1 DAY)",
	},
	{
		name:       "amounts from parameters",
		query:      "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: $n, weeks: $w}) AS d ORDER BY id",
		parameters: map[string]any{"n": 3, "w": float64(2)},
		want:       [][]any{{1, "2024-02-17"}, {2, "2024-01-17"}, {3, "2024-03-16"}, {4, nil}},
		sql:        "INTERVAL 17 DAY",
	},
	{
		name:  "a shift of a shift",
		query: "MATCH (s:Shipment) RETURN s.id AS id, s.ordered + duration({days: 1}) + duration({days: 1}) AS d ORDER BY id",
		want:  [][]any{{1, "2024-02-02"}, {2, "2024-01-02"}, {3, "2024-03-01"}, {4, nil}},
		sql:   "DATE_ADD(DATE_ADD(t0.`f_ordered`, INTERVAL 1 DAY), INTERVAL 1 DAY)",
	},
	{
		name:  "days between two dates, partial days dropped",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.delivered).days AS n ORDER BY id",
		want:  [][]any{{1, 30}, {2, 1}, {3, nil}, {4, nil}},
		sql:   "TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_delivered`)",
	},
	{
		name:  "days are negative when the second date is earlier, truncated toward zero",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.delivered, s.ordered).days AS n ORDER BY id",
		want:  [][]any{{1, -30}, {2, -1}, {3, nil}, {4, nil}},
		sql:   "TIMESTAMPDIFF(DAY, t0.`f_delivered`, t0.`f_ordered`)",
	},
	{
		name:  "days between two date properties over a leap year",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.due).days AS n ORDER BY id",
		want:  [][]any{{1, 29}, {2, 366}, {3, nil}, {4, nil}},
		sql:   "TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_due`)",
	},
	{
		name:  "inDays over a shifted date",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.ordered + duration({days: 45})).days AS n ORDER BY id",
		want:  [][]any{{1, 45}, {2, 45}, {3, 45}, {4, nil}},
		sql:   "TIMESTAMPDIFF(DAY, t0.`f_ordered`, DATE_ADD(t0.`f_ordered`, INTERVAL 45 DAY))",
	},
	{
		name:  "inDays is a number in arithmetic",
		query: "MATCH (s:Shipment) RETURN s.id AS id, duration.inDays(s.ordered, s.due).days * 2 AS n ORDER BY id",
		want:  [][]any{{1, 58}, {2, 732}, {3, nil}, {4, nil}},
		sql:   "TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_due`) * 2",
	},
	{
		name:  "inDays in an aggregate",
		query: "MATCH (s:Shipment) RETURN avg(duration.inDays(s.ordered, s.due).days) AS n",
		want:  [][]any{{197.5}},
		sql:   "AVG(TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_due`))",
	},
	{
		name:  "inDays in sum and max",
		query: "MATCH (s:Shipment) RETURN sum(duration.inDays(s.ordered, s.due).days) AS total, max(duration.inDays(s.ordered, s.due).days) AS most",
		want:  [][]any{{395, 366}},
		sql:   "SUM(TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_due`))",
	},
	{
		name:  "a logic-property style condition: delivered 30 or more days after the order",
		query: "MATCH (s:Shipment) WHERE duration.inDays(s.ordered, s.delivered).days >= 30 RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "WHERE TIMESTAMPDIFF(DAY, t0.`f_ordered`, t0.`f_delivered`) >= 30",
	},
	{
		name:  "a shifted date on one side of a comparison",
		query: "MATCH (s:Shipment) WHERE s.delivered > s.ordered + duration({days: 30}) RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "WHERE t0.`f_delivered` > DATE_ADD(t0.`f_ordered`, INTERVAL 30 DAY)",
	},
	{
		name:  "a shifted date on the left against a date constant",
		query: "MATCH (s:Shipment) WHERE s.due - duration({days: 1}) >= date('2024-02-28') RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}, {2}, {4}},
		sql:   "WHERE DATE_SUB(t0.`f_due`, INTERVAL 1 DAY) >= '2024-02-28'",
	},
	{
		name:       "a date constant plus days against a date parameter",
		query:      "MATCH (s:Shipment) WHERE s.ordered <= date('2024-02-26') + duration({days: 2}) AND s.ordered >= date($from) RETURN s.id AS id ORDER BY id",
		parameters: map[string]any{"from": "2024-02-01"},
		want:       [][]any{{3}},
		sql:        "DATE_ADD(CAST('2024-02-26' AS DATE), INTERVAL 2 DAY)",
	},
	{
		name:  "ordering by a shifted date",
		query: "MATCH (s:Shipment) WHERE s.ordered IS NOT NULL RETURN s.id AS id ORDER BY s.ordered + duration({days: 1}) DESC",
		want:  [][]any{{3}, {1}, {2}},
		sql:   "ORDER BY DATE_ADD(t0.`f_ordered`, INTERVAL 1 DAY) DESC",
	},
	{
		name:  "grouping by a shifted date",
		query: "MATCH (s:Shipment) WHERE s.due IS NOT NULL RETURN s.due + duration({days: 1}) AS d, count(*) AS n ORDER BY d",
		want:  [][]any{{"2024-03-01", 1}, {"2024-05-06", 1}, {"2025-01-01", 1}},
		sql:   "GROUP BY DATE_ADD(t0.`f_due`, INTERVAL 1 DAY)",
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
		sql:   "TIMESTAMPDIFF(DAY, CAST('2024-02-15' AS DATE), t0.`f_due`)",
	},
	{
		name:  "date() plus days",
		query: "MATCH (s:Shipment) WHERE s.due <= date() + duration({days: 14}) AND s.due >= date() RETURN s.id AS id ORDER BY id",
		want:  [][]any{{1}},
		sql:   "DATE_ADD(CAST('2024-02-15' AS DATE), INTERVAL 14 DAY)",
	},
}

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

// Postgres is not submitted to, so date arithmetic is not generated for it.
func TestDateArithmeticOnlyInMySQL(t *testing.T) {
	plan, _, err := compileShipment(t, "MATCH (s:Shipment) RETURN s.ordered + duration({days: 1}) AS d", nil, fixedNow)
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
	if !strings.Contains(sql, "DATE_ADD(t0.`f_ordered`, INTERVAL 7 DAY)") {
		t.Fatalf("SQL lacks the shift:\n%s", sql)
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
