// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// The cases below are about values a caller passes rather than ones written in
// the query. A statement saved as a function gets them from a script or a
// model, so a value that cannot mean what the statement compares it with has
// to be refused, and an ordinary value such as an empty list has to work.

// A string compared with a date property has to be a date. The data source
// would otherwise read one it cannot parse as some fixed instant -- MySQL as
// the earliest -- and return every row, or none, without a word.
func TestDateComparedWithAStringThatIsNotADate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		query      string
		parameters map[string]any
	}{
		{"compact date", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "20240101"}},
		{"a word", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "not-a-date"}},
		{"a date in words", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024年1月1日"}},
		{"empty", "MATCH (o:Order) WHERE o.placed_at < $since RETURN o.id", map[string]any{"since": ""}},
		{"no such day", "MATCH (o:Order) WHERE o.placed_at = $since RETURN o.id", map[string]any{"since": "2024-13-45"}},
		{"a month", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024-01"}},
		{"slashes", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024/01/01"}},
		{"too many fractional digits", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024-01-01T00:00:00.1234567891"}},
		{"too many fractional digits with an offset", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024-01-01T00:00:00.1234567890+08:00"}},
		{"too many fractional digits with a legacy comma", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": "2024-01-01T00:00:00,1234567890Z"}},
		{"written in the query", "MATCH (o:Order) WHERE o.placed_at >= 'soon' RETURN o.id", nil},
		{"value on the left", "MATCH (o:Order) WHERE $since <= o.placed_at RETURN o.id", map[string]any{"since": "soon"}},
		{"in a list", "MATCH (o:Order) WHERE o.placed_at IN ['2024-01-01', 'soon'] RETURN o.id", nil},
		{"now literal", "MATCH (o:Order) WHERE o.placed_at >= 'now' RETURN o.id", nil},
		{"now parameter", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id", map[string]any{"since": " NOW "}},
		{"now in a list", "MATCH (o:Order) WHERE o.placed_at IN ['2024-01-01', 'now'] RETURN o.id", nil},
		{"now against a date aggregate", "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last WHERE last > 'now' RETURN r", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileComparison(t, tc.query, tc.parameters)
			if err == nil || !strings.Contains(err.Error(), "is not a date") || !strings.Contains(err.Error(), "placed_at") {
				t.Fatalf("err = %v, want it refused as not a date, naming placed_at", err)
			}
		})
	}
}

// The forms a date already reaches the executor in keep working, and only
// date properties are checked.
func TestDateComparedWithADateString(t *testing.T) {
	t.Setenv("TZ", "")
	for _, tc := range []struct {
		name       string
		query      string
		parameters map[string]any
		want       string
	}{
		{"a day", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id",
			map[string]any{"since": "2024-01-31"}, "WHERE t0.`f_placed` >= '2024-01-31'"},
		{"a time", "MATCH (o:Order) WHERE o.placed_at < $before RETURN o.id",
			map[string]any{"before": "2024-01-31T12:00:00"}, "WHERE t0.`f_placed` < '2024-01-31T12:00:00'"},
		{"a time with a space", "MATCH (o:Order) WHERE o.placed_at < $before RETURN o.id",
			map[string]any{"before": " 2024-01-31 12:00:00.123456789 "}, "WHERE t0.`f_placed` < '2024-01-31T12:00:00.123456789'"},
		{"a constructor with a date literal", "MATCH (o:Order) WHERE o.placed_at >= date(' 2024-01-31 ') RETURN o.id",
			nil, "WHERE t0.`f_placed` >= '2024-01-31'"},
		{"a constructor with a datetime parameter", "MATCH (o:Order) WHERE o.placed_at >= datetime($since) RETURN o.id",
			map[string]any{"since": " 2024-01-31 12:00:00.012300 "}, "WHERE t0.`f_placed` >= '2024-01-31T12:00:00.012300'"},
		{"a datetime constructor with only a day", "MATCH (o:Order) WHERE o.placed_at >= datetime('2024-01-31') RETURN o.id",
			nil, "WHERE t0.`f_placed` >= '2024-01-31'"},
		{"dates in a literal list", "MATCH (o:Order) WHERE o.placed_at IN [' 2024-01-31 ', '2024-02-01 12:00:00'] RETURN o.id",
			nil, "IN ('2024-01-31', '2024-02-01T12:00:00')"},
		{"dates in a list parameter", "MATCH (o:Order) WHERE o.placed_at IN $dates RETURN o.id",
			map[string]any{"dates": []any{" 2024-01-31 ", "2024-02-01 12:00:00"}}, "IN ('2024-01-31', '2024-02-01T12:00:00')"},
		{"a date aggregate", "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last WHERE last > $since RETURN r",
			map[string]any{"since": " 2024-01-31 12:00:00 "}, "> '2024-01-31T12:00:00'"},
		{"a date aggregate with milliseconds", "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last WHERE last > $since RETURN r",
			map[string]any{"since": int64(1704067200000)}, "> '2024-01-01T00:00:00.000'"},
		{"a date constructor against a date aggregate", "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last WHERE last > datetime('2024-01-31 12:00:00') RETURN r",
			nil, "HAVING MAX(t0.`f_placed`) > '2024-01-31T12:00:00'"},
		{"a date constructor against a parenthesized column", "MATCH (o:Order) WHERE localdatetime('2024-01-31 12:00:00') > (o.placed_at) RETURN o.id",
			nil, "WHERE '2024-01-31T12:00:00' > t0.`f_placed`"},
		{"with an offset", "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id",
			map[string]any{"since": "2024-01-31T00:00:00.123456780+08:00"}, "WHERE t0.`f_placed` >= '2024-01-30T16:00:00.123456780'"},
		{"a string property is not a date", "MATCH (o:Order) WHERE o.region = $region RETURN o.id",
			map[string]any{"region": "not-a-date"}, "WHERE t0.`f_region` = 'not-a-date'"},
		{"now stays text on a string property", "MATCH (o:Order) WHERE o.region = 'now' RETURN o.id",
			nil, "WHERE t0.`f_region` = 'now'"},
		{"a date-looking string property", "MATCH (o:Order) WHERE o.region = $region RETURN o.id",
			map[string]any{"region": " 2024-01-31 12:00:00 "}, "WHERE t0.`f_region` = ' 2024-01-31 12:00:00 '"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, err := compileComparison(t, tc.query, tc.parameters)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if !strings.Contains(sql, tc.want) {
				t.Fatalf("SQL lacks %q:\n%s", tc.want, sql)
			}
		})
	}
}

func TestDateComparisonPreservesNanosecondsInMemory(t *testing.T) {
	rows, _ := mustRunFake(t, "MATCH (o:Order) WHERE o.placed_at >= datetime($since) RETURN o.id ORDER BY o.id",
		map[string]any{"since": " 2024-01-31 23:59:59.000000001 "})
	if want := [][]any{{3}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
}

func TestTemporalInputContract(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	for _, tc := range []struct {
		value any
		want  string
	}{
		{"2024-01-31 23:59:59.123456780+08:00", "2024-01-31T23:59:59.123456780"},
		{"2024-01-01T00:00:00.000Z", "2024-01-01T08:00:00.000"},
		{"2024-01-01T08:00:00.000+08:00", "2024-01-01T08:00:00.000"},
		{int64(1704067200000), "2024-01-01T08:00:00.000"},
	} {
		analyzed, err := Parse("MATCH (o:Order) WHERE o.placed_at >= $at RETURN o.id")
		if err != nil {
			t.Fatal(err)
		}
		query, err := Analyze(analyzed)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := Compile(query, bindJoinSchema(t), CompileOptions{
			Parameters: map[string]any{"at": tc.value},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.Where.(PlanCondition).Value; got.Kind != LiteralString || got.String != tc.want {
			t.Errorf("input %v resolved to %#v, want %q", tc.value, got, tc.want)
		}
	}
}

func TestDatePredicateUsesGoTimeAcrossDSTGap(t *testing.T) {
	const zone = "America/New_York"
	const input = "2024-03-10T02:30:00.123456780"
	t.Setenv("TZ", zone)
	location, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := time.ParseInLocation(plainDateTimeLayout, input, location)
	if err != nil {
		t.Fatal(err)
	}

	sql, err := compileComparison(t, "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id",
		map[string]any{"since": input})
	if err != nil {
		t.Fatal(err)
	}
	want := "WHERE t0.`f_placed` >= '" + resolved.Format(wholeDateTimeLayout+".000000000") + "'"
	if !strings.Contains(sql, want) {
		t.Fatalf("SQL lacks %q:\n%s", want, sql)
	}
}

func TestDatePredicateKeepsDateAcrossLocalCalendarGap(t *testing.T) {
	t.Setenv("TZ", "Pacific/Apia")
	sql, err := compileComparison(t, "MATCH (o:Order) WHERE o.placed_at >= $since RETURN o.id",
		map[string]any{"since": "2011-12-30"})
	if err != nil {
		t.Fatal(err)
	}
	const want = "WHERE t0.`f_placed` >= '2011-12-30'"
	if !strings.Contains(sql, want) {
		t.Fatalf("SQL lacks %q:\n%s", want, sql)
	}
}

func TestDateComparisonUsesSameInstantInMemory(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	rows, _ := mustRunFake(t, "MATCH (o:Order) WHERE o.placed_at >= datetime($since) RETURN o.id ORDER BY o.id",
		map[string]any{"since": "2024-01-31T16:00:00Z"})
	if want := [][]any{{3}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
}

func TestDatetimeComparisonMatchesOffsetValueReturnedBySource(t *testing.T) {
	t.Setenv("TZ", "UTC")
	data := bindJoinData()
	const returned = "2024-02-01T05:00:00.123456789+08:00"
	data["res_order"][0]["f_placed"] = returned
	data["res_order"][1]["f_placed"] = "2024-01-31T21:00:00.123456788Z"
	query := "MATCH (o:Order) WHERE o.placed_at = $at RETURN o.id"

	for _, operand := range []string{returned, "2024-01-31T21:00:00.123456789Z"} {
		t.Run(operand, func(t *testing.T) {
			rows, err := runFake(t, newFakeDataAPI(data), defaultBindJoinLimits, query, map[string]any{"at": operand})
			if err != nil {
				t.Fatal(err)
			}
			if want := [][]any{{1}}; !reflect.DeepEqual(rows, want) {
				t.Fatalf("rows = %v, want %v", rows, want)
			}
		})
	}
}

func TestDateComparisonUsesDeploymentCalendar(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	for _, model := range []string{"date", "datetime", "timestamp"} {
		t.Run(model, func(t *testing.T) {
			orders := objectType("ot_order", "Order", resource("res_order", "orders"), dataProperty("placed_at", "f_placed"))
			orders.DataProperties[0].Type = model
			schema := testSchema(t, &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{orders}})
			plan := &Plan{Tables: []PlanTable{{ResourceID: "res_order", ObjectTypeID: "ot_order"}}}
			const instant = "2024-01-31T22:00:00Z"
			dates := newDateEvaluation(plan, schema)
			compare, err := dates.comparator(dates.column(0, "f_placed"), notCalendar)
			if err != nil {
				t.Fatal(err)
			}
			zonedOrder := 1
			nativeOrder := 0
			if model == "date" {
				zonedOrder = -1
				nativeOrder = -1
			}
			for _, tc := range []struct {
				row  any
				want int
			}{
				{"2024-02-01T05:00:00", -1},
				{"2024-02-01T05:00:00+08:00", -1},
				{"2024-02-01T05:00:00Z", zonedOrder},
				{time.Date(2024, time.January, 31, 22, 0, 0, 0, time.UTC), nativeOrder},
				{int64(1706738400000), 0},
				{"1706738400000", 0},
			} {
				order, ok := compare(tc.row, instant)
				if !ok || order != tc.want {
					t.Errorf("%v compared against %s = %v (%v), want %v", tc.row, instant, order, ok, tc.want)
				}
			}
		})
	}
}

func TestDateAggregateComparisonProjectionAndOrdering(t *testing.T) {
	t.Setenv("TZ", "UTC")
	data := bindJoinData()
	early := "2024-01-31T00:00:00"
	middle := "2024-02-01T10:00:00+12:00"
	late := "2024-02-01T07:00:00+08:00"
	data["res_order"][0]["f_placed"] = early
	data["res_order"][1]["f_placed"] = middle
	data["res_order"][2]["f_placed"] = late
	query := "MATCH (o:Order) WITH o.region AS r, min(o.placed_at) AS first, max(o.placed_at) AS last " +
		"WHERE last > '2024-01-31T12:00:00' RETURN r, first, last ORDER BY last DESC"
	rows, err := runFake(t, newFakeDataAPI(data), defaultBindJoinLimits, query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]any{{"east", early, late}, {"west", middle, middle}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
}

func TestDateColumnOrderingInMemory(t *testing.T) {
	t.Setenv("TZ", "UTC")
	data := bindJoinData()
	data["res_order"][0]["f_placed"] = "2024-01-31T00:00:00"
	data["res_order"][1]["f_placed"] = "2024-01-31T22:00:00"
	data["res_order"][2]["f_placed"] = "2024-01-31 23:00:00"
	want := [][]any{{"2024-01-31T00:00:00"}, {"2024-01-31T22:00:00"}}

	for _, key := range []string{"o.placed_at", "placed"} {
		t.Run(key, func(t *testing.T) {
			query := "MATCH (o:Order) WHERE o.placed_at >= '2024-01-01' " +
				"RETURN o.placed_at AS placed ORDER BY " + key + " LIMIT 2"
			rows, err := runFake(t, newFakeDataAPI(data), defaultBindJoinLimits, query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rows, want) {
				t.Fatalf("rows = %v, want %v", rows, want)
			}
		})
	}
}

func TestFixedDatesReachVegaInEachUnionPart(t *testing.T) {
	plan, _ := compileBindJoin(t, "MATCH (o:Order) WHERE o.placed_at >= $at RETURN o.id UNION ALL "+
		"MATCH (o:Order) WHERE o.placed_at <= datetime($at) RETURN o.id", map[string]any{"at": "2024-01-31 12:00:00"})
	patterns := []string{"`f_placed` >= '2024-01-31T12:00:00'", "`f_placed` <= '2024-01-31T12:00:00'"}
	if len(plan.Union.Parts) != len(patterns) {
		t.Fatalf("got %d UNION parts, want %d", len(plan.Union.Parts), len(patterns))
	}
	for i, part := range plan.Union.Parts {
		sql, err := Generate(part, GenerateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sql, patterns[i]) {
			t.Fatalf("UNION part %d lacks %q: %s", i, patterns[i], sql)
		}
	}
}

func TestFixedDatesInResidualPredicates(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		want        [][]any
	}{
		{"required match", "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WHERE o.placed_at < '2024-02-01' RETURN i.id ORDER BY i.id", [][]any{{11}, {12}, {13}}},
		{"optional match", "MATCH (i:Item) OPTIONAL MATCH (i)-[:BELONGS_TO]->(o:Order) WHERE o.placed_at >= '2024-01-31' RETURN i.id, o.id ORDER BY i.id", [][]any{{11, nil}, {12, nil}, {13, 2}, {14, nil}}},
		{"membership", "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WHERE o.placed_at IN ['2024-01-01', '2024-02-01'] RETURN i.id ORDER BY i.id", [][]any{{11}, {12}}},
		{"cross-table OR", "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WHERE o.placed_at > '2024-01-31' OR i.id = 11 RETURN i.id ORDER BY i.id", [][]any{{11}, {13}}},
		{"aggregate", "MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last WHERE last < '2024-02-01' RETURN r ORDER BY r", [][]any{{"west"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, _ := mustRunFake(t, tc.query, nil)
			if !reflect.DeepEqual(rows, tc.want) {
				t.Fatalf("rows = %v, want %v", rows, tc.want)
			}
		})
	}
}

// A time of day is not a date: "09:30:00" is a value a time property holds.
func TestTimePropertyTakesATimeOfDay(t *testing.T) {
	shift := objectType("ot_shift", "Shift", resource("res_shift", "shifts"),
		dataProperty("id", "f_id"), dataProperty("starts", "f_starts"))
	shift.DataProperties[0].Type = "integer"
	shift.DataProperties[1].Type = "time"
	shift.PrimaryKeys = []string{"id"}
	schema := testSchema(t, &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{shift}})
	tree, err := Parse("MATCH (s:Shift) WHERE s.starts >= $at RETURN s.id")
	if err != nil {
		t.Fatal(err)
	}
	analyzed, err := Analyze(tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(analyzed, schema, CompileOptions{Parameters: map[string]any{"at": "09:30:00"}}); err != nil {
		t.Fatalf("a time of day against a time property: %v", err)
	}
}

// An empty list is what a caller passes when there is nothing to look for, and
// IN over it matches nothing -- as the same list written in the query does.
func TestEmptyListParameterMatchesNothing(t *testing.T) {
	empty := map[string]any{"ids": []any{}}
	rows, _ := mustRunFake(t, "MATCH (o:Order) WHERE o.id IN $ids RETURN o.id", empty)
	if len(rows) != 0 {
		t.Fatalf("IN an empty list: rows = %v, want none", rows)
	}
	rows, _ = mustRunFake(t, "MATCH (o:Order) WHERE NOT o.id IN $ids RETURN o.id AS id ORDER BY id", empty)
	if want := [][]any{{1}, {2}, {3}, {4}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("NOT IN an empty list: rows = %v, want %v", rows, want)
	}
	sql, err := compileComparison(t, "MATCH (o:Order) WHERE o.id IN $ids RETURN count(o) AS n", empty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "WHERE 1 = 0") {
		t.Fatalf("SQL lacks the constant that matches nothing:\n%s", sql)
	}
}

// A WITH that groups by a node has one value of each of its properties per
// group, so a later stage may compute with one and an aggregate together.
func TestArithmeticOverAPropertyOfAGroupedNode(t *testing.T) {
	query := "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WITH o, count(i) AS items " +
		"WITH o.id AS ord, o.amount AS amount, items RETURN ord, amount - items AS rest ORDER BY ord"
	rows, _ := mustRunFake(t, query, nil)
	if want := [][]any{{1, 48}, {2, 69}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	// Without the id beside it, the property is still one value per order.
	query = "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WITH o, count(i) AS items " +
		"WITH o.amount AS amount, items RETURN amount - items AS rest ORDER BY rest"
	rows, _ = mustRunFake(t, query, nil)
	if want := [][]any{{48}, {69}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	sql, err := compileComparison(t, query, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Grouped by the order's key and the property it reads, so a database that
	// insists on every read column being grouped accepts the statement.
	if !strings.Contains(sql, "GROUP BY t1.`f_id`, t1.`f_amount`") {
		t.Fatalf("SQL does not group by the order and its amount:\n%s", sql)
	}
}

// A property of a node nobody grouped by still has no one value per group.
func TestArithmeticOverAPropertyOfAnUngroupedNode(t *testing.T) {
	query := "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WITH o.region AS region, count(i) AS items " +
		"RETURN o.amount - items AS rest"
	if _, err := compileComparison(t, query, nil); err == nil {
		t.Fatal("compiled, want it refused")
	}
	query = "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) RETURN i.id - count(o) AS n"
	if _, err := compileComparison(t, query, nil); err == nil || !strings.Contains(err.Error(), "outside an aggregate") {
		t.Fatalf("err = %v, want it refused as outside an aggregate", err)
	}
}
