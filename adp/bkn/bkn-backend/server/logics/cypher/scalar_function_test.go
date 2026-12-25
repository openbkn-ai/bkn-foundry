// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"reflect"
	"strings"
	"testing"
)

// Each scalar function is written in MySQL 5.7 with the functions vega-backend
// accepts, in the form that keeps its Cypher meaning.
func TestScalarFunctionSQL(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{"round gives a float", "MATCH (o:Order) RETURN round(o.amount) AS r", "(ROUND(t0.`f_amount`) + 0E0) AS `r`"},
		{"round to places", "MATCH (o:Order) RETURN round(o.amount, 2) AS r", "(ROUND(t0.`f_amount`, 2) + 0E0) AS `r`"},
		{"abs", "MATCH (o:Order) RETURN abs(o.amount) AS a", "ABS(t0.`f_amount`) AS `a`"},
		{"toUpper", "MATCH (o:Order) RETURN toUpper(o.region) AS u", "UPPER(t0.`f_region`) AS `u`"},
		{"toLower", "MATCH (o:Order) RETURN tolower(o.region) AS l", "LOWER(t0.`f_region`) AS `l`"},
		{"toString", "MATCH (o:Order) RETURN toString(o.id) AS s", "CAST(t0.`f_id` AS CHAR) AS `s`"},
		{"toInteger truncates toward zero", "MATCH (o:Order) RETURN toInteger(o.amount) AS i",
			"CAST(CASE WHEN t0.`f_amount` < 0 THEN CEIL(t0.`f_amount`) ELSE FLOOR(t0.`f_amount`) END AS SIGNED) AS `i`"},
		{"toFloat", "MATCH (o:Order) RETURN toFloat(o.amount) AS f", "(t0.`f_amount` + 0E0) AS `f`"},
		{"over an aggregate", "MATCH (o:Order) RETURN o.region AS region, round(sum(o.amount), 1) AS total",
			"(ROUND(SUM(t0.`f_amount`), 1) + 0E0) AS `total`"},
		{"inside an aggregate", "MATCH (o:Order) RETURN sum(round(o.amount)) AS total", "SUM((ROUND(t0.`f_amount`) + 0E0))"},
		{"in WHERE", "MATCH (o:Order) WHERE toUpper(o.region) = 'EAST' RETURN o.id", "WHERE UPPER(t0.`f_region`) = 'EAST'"},
		{"CONTAINS", "MATCH (o:Order) WHERE toLower(o.region) CONTAINS 'e_a' RETURN o.id",
			"WHERE LOWER(t0.`f_region`) LIKE '%e!_a%' ESCAPE '!'"},
		{"STARTS WITH", "MATCH (o:Order) WHERE toUpper(o.region) STARTS WITH 'EA' RETURN o.id",
			"WHERE UPPER(t0.`f_region`) LIKE 'EA%' ESCAPE '!'"},
		{"ENDS WITH over a number as a string", "MATCH (o:Order) WHERE toString(o.id) ENDS WITH '7' RETURN o.id",
			"WHERE CAST(t0.`f_id` AS CHAR) LIKE '%7' ESCAPE '!'"},
		{"string match in parentheses", "MATCH (o:Order) WHERE (toLower(o.region)) CONTAINS 'east' RETURN o.id",
			"WHERE LOWER(t0.`f_region`) LIKE '%east%' ESCAPE '!'"},
		{"string match over nested functions", "MATCH (o:Order) WHERE toLower(coalesce(o.region, 'NONE')) CONTAINS 'no' RETURN o.id",
			"WHERE LOWER(COALESCE(t0.`f_region`, 'NONE')) LIKE '%no%' ESCAPE '!'"},
		{"string match under NOT and OR", "MATCH (o:Order) WHERE NOT toLower(o.region) CONTAINS 'a' OR o.amount > 1 RETURN o.id",
			"WHERE NOT LOWER(t0.`f_region`) LIKE '%a%' ESCAPE '!' OR t0.`f_amount` > 1"},
		{"string match in CASE", "MATCH (o:Order) RETURN sum(CASE WHEN toLower(o.region) CONTAINS 'a' THEN 1 ELSE 0 END) AS n",
			"CASE WHEN LOWER(t0.`f_region`) LIKE '%a%' ESCAPE '!' THEN 1"},
		{"string match in RETURN", "MATCH (o:Order) RETURN toLower(o.region) CONTAINS 'a' AS hit",
			"LOWER(t0.`f_region`) LIKE '%a%' ESCAPE '!'"},
		{"string match in OPTIONAL MATCH", "MATCH (i:Item) OPTIONAL MATCH (i)-[:BELONGS_TO]->(o:Order) WHERE toLower(o.region) CONTAINS 'a' RETURN i.id, o.id",
			"AND LOWER(t1.`f_region`) LIKE '%a%' ESCAPE '!'"},
		{"in ORDER BY", "MATCH (o:Order) RETURN o.id ORDER BY round(o.amount) DESC", "ORDER BY (ROUND(t0.`f_amount`) + 0E0) DESC"},
		{"inside coalesce", "MATCH (o:Order) RETURN coalesce(toUpper(o.region), 'NONE') AS r", "COALESCE(UPPER(t0.`f_region`), 'NONE')"},
		// round gives a float, so a division by it is not an integer one.
		{"divided after round", "MATCH (o:Order) RETURN round(o.amount) / 2 AS half", "(ROUND(t0.`f_amount`) + 0E0) / 2"},
		{"after a WITH", "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WITH o, count(i) AS n RETURN o.id AS id, toFloat(o.amount) / n AS per",
			"(t1.`f_amount` + 0E0) / COUNT("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, err := compileComparison(t, tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sql, tc.want) {
				t.Fatalf("SQL lacks %q:\n%s", tc.want, sql)
			}
		})
	}
}

func TestScalarFunctionRejections(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{"round of a string", "MATCH (o:Order) RETURN round(o.region) AS r", "round() takes a number"},
		{"toInteger of a string", "MATCH (o:Order) RETURN toInteger(o.region) AS r", "toInteger() takes a number"},
		{"toUpper of a number", "MATCH (o:Order) RETURN toUpper(o.amount) AS r", "toUpper() takes a string; write toString(x) first"},
		{"fractional places", "MATCH (o:Order) RETURN round(o.amount, 2.5) AS r", "an integer from 0 to 30"},
		{"negative places", "MATCH (o:Order) RETURN round(o.amount, -1) AS r", "an integer from 0 to 30"},
		{"too many places", "MATCH (o:Order) RETURN round(o.amount, 31) AS r", "an integer from 0 to 30"},
		{"places as a parameter", "MATCH (o:Order) RETURN round(o.amount, $p) AS r", "an integer from 0 to 30"},
		{"no argument", "MATCH (o:Order) RETURN round() AS r", "write round(x) or round(x, 2)"},
		{"too many arguments", "MATCH (o:Order) RETURN abs(o.amount, 1) AS r", "write abs(x)"},
		{"DISTINCT", "MATCH (o:Order) RETURN round(DISTINCT o.amount) AS r", "DISTINCT belongs in an aggregate"},
		{"string arithmetic", "MATCH (o:Order) RETURN toString(o.id) + 1 AS r", "arithmetic"},
		{"a function still missing", "MATCH (o:Order) RETURN sqrt(o.amount) AS r", "the function sqrt() is not supported"},
		{"CONTAINS over a number", "MATCH (o:Order) WHERE toLower(o.amount) CONTAINS '1' RETURN o.id", "toLower() takes a string"},
		{"CONTAINS over coalesce", "MATCH (o:Order) WHERE coalesce(o.region, 'x') CONTAINS 'x' RETURN o.id", "coalesce() here is not supported"},
		{"CONTAINS over a constant", "MATCH (o:Order) WHERE toLower('A') CONTAINS 'a' RETURN o.id", "a condition over constants"},
		{"CONTAINS an integer", "MATCH (o:Order) WHERE toLower(o.region) CONTAINS 1 RETURN o.id", "CONTAINS takes a string literal or a parameter"},
		// A function the subset has is refused for its place, never listed
		// as unsupported and callable in one message.
		{"IN over a function", "MATCH (o:Order) WHERE toLower(o.region) IN ['a'] RETURN o.id", "toLower() here is not supported: in a condition"},
		{"IS NULL over a function", "MATCH (o:Order) WHERE toString(o.id) IS NULL RETURN o.id", "toString() here is not supported: in a condition"},
		// Truncating gives an integer, so dividing by one still has to say
		// which division it means.
		{"integer division after toInteger", "MATCH (o:Order) RETURN toInteger(o.amount) / 2 AS r", "dividing values that may both be integers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileComparison(t, tc.query, map[string]any{"p": 2})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// A function may sit in an optional condition: given a value, it filters;
// left out, the condition is dropped with the function in it.
func TestScalarFunctionInOptionalCondition(t *testing.T) {
	query := "MATCH (o:Order) WHERE ($r IS NULL OR toUpper(o.region) = $r) RETURN o.id"
	sql, err := compileComparison(t, query, map[string]any{"r": "EAST"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "UPPER(t0.`f_region`) = ") {
		t.Fatalf("given a value, SQL lacks the function condition:\n%s", sql)
	}
	sql, err = compileComparison(t, query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "UPPER") || strings.Contains(sql, "WHERE") {
		t.Fatalf("left out, SQL still filters:\n%s", sql)
	}
}

// The executor computes the string functions over a string property, or
// toString over a whole number, the way every data source does. Any other call
// is left to SQL, so a query on a dataset or an index is refused rather than
// answered differently.
func TestScalarFunctionPaths(t *testing.T) {
	for query, only := range map[string]bool{
		"MATCH (o:Order) RETURN toUpper(o.region) AS u":                                false,
		"MATCH (o:Order) RETURN toLower(toString(o.id)) AS u":                          false,
		"MATCH (o:Order) RETURN toString(o.placed_at) AS u":                            true,
		"MATCH (o:Order) RETURN toLower(coalesce(o.region, 'x')) AS u":                 true,
		"MATCH (o:Order) RETURN abs(o.amount) AS u":                                    true,
		"MATCH (o:Order) WHERE toLower(o.region) = 'a' RETURN round(o.amount, 1) AS u": true,
	} {
		plan, _ := compileBindJoin(t, query, nil)
		if plan.SQLOnly != only {
			t.Errorf("%s: SQLOnly = %v, want %v", query, plan.SQLOnly, only)
		}
		if !only && !plan.SQLPreferred {
			t.Errorf("%s: a source SQL can read must keep the SQL path", query)
		}
	}
}

func TestStringFunctionsEvaluate(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  [][]any
	}{
		{"MATCH (o:Order) WHERE toUpper(o.region) = 'EAST' RETURN o.id AS id ORDER BY id", [][]any{{1}, {3}}},
		{"MATCH (o:Order) WHERE toUpper(o.region) CONTAINS 'ES' RETURN o.id AS id ORDER BY id", [][]any{{2}}},
		{"MATCH (o:Order) WHERE NOT toLower(o.region) STARTS WITH 'e' RETURN o.id AS id ORDER BY id", [][]any{{2}}},
		{"MATCH (o:Order) WHERE toString(o.id) ENDS WITH '4' RETURN o.id AS id", [][]any{{4}}},
		{"MATCH (o:Order) RETURN toUpper(o.region) AS r, count(*) AS n ORDER BY r", [][]any{{nil, 1}, {"EAST", 2}, {"WEST", 1}}},
		{"MATCH (o:Order) OPTIONAL MATCH (o)<-[:BELONGS_TO]-(i:Item) WHERE toUpper(o.region) = 'WEST' " +
			"RETURN o.id AS ord, i.id AS item ORDER BY ord", [][]any{{1, nil}, {2, 13}, {3, nil}, {4, nil}}},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n WHERE toLower(r) CONTAINS 'as' AND n IN [2] RETURN r, n", [][]any{{"east", 2}}},
	} {
		rows, _ := mustRunFake(t, tc.query, nil)
		if !reflect.DeepEqual(rows, tc.want) {
			t.Errorf("%s: rows = %v, want %v", tc.query, rows, tc.want)
		}
	}
}
