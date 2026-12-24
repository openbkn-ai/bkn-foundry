// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// A WITH that passes nodes on becomes a derived table with one row per row
// it passes on, joined to the next MATCH on every primary key column of those
// nodes; what it named is read from that table.
func TestCarriedStageGenerates(t *testing.T) {
	stage := "SELECT COUNT(t0.`f_id`) AS `total`, t1.`f_code` AS `_key_0_0`, t1.`f_region` AS `_key_0_1` " +
		"FROM {{res_order}} t0 JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
		"GROUP BY t1.`f_code`, t1.`f_region`"
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{
			name: "a count per node, read beside the next MATCH's own",
			query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total " +
				"MATCH (i:Item)-[:BELONGS_TO]->(o2:Order)-[:PLACED_BY]->(c) " +
				"RETURN c.name AS name, count(i) AS items, total, count(i) * 1.0 / total AS share ORDER BY total DESC, name",
			want: "SELECT t2.`f_name` AS `name`, COUNT(t0.`f_id`) AS `items`, w.`total` AS `total`, " +
				"COUNT(t0.`f_id`) * 1E+00 / w.`total` AS `share` FROM {{res_item}} t0 " +
				"JOIN {{res_order}} t1 ON t0.`f_order` = t1.`f_id` " +
				"JOIN {{res_customer}} t2 ON t1.`f_cust` = t2.`f_code` AND t1.`f_region` = t2.`f_region` " +
				"JOIN (" + stage + ") w ON t2.`f_code` = w.`_key_0_0` AND t2.`f_region` = w.`_key_0_1` " +
				"GROUP BY t2.`f_name`, w.`total` ORDER BY `total` DESC, `name` LIMIT 1000",
		},
		{
			name: "the WITH's condition on an aggregate stays in the stage",
			query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total WHERE total > 2 " +
				"MATCH (o2:Order)-[:PLACED_BY]->(c) WHERE o2.amount > 10 RETURN c.name AS name, o2.id AS id",
			want: "SELECT t1.`f_name` AS `name`, t0.`f_id` AS `id` FROM {{res_order}} t0 " +
				"JOIN {{res_customer}} t1 ON t0.`f_cust` = t1.`f_code` AND t0.`f_region` = t1.`f_region` " +
				"JOIN (" + stage + " HAVING COUNT(t0.`f_id`) > 2) w ON t1.`f_code` = w.`_key_0_0` AND t1.`f_region` = w.`_key_0_1` " +
				"WHERE t0.`f_amount` > 10 LIMIT 1000",
		},
		{
			name: "an OPTIONAL MATCH keeps every row the WITH passed on",
			query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total " +
				"OPTIONAL MATCH (o2:Order)-[:PLACED_BY]->(c) WHERE o2.amount > 10 " +
				"RETURN c.name AS name, total, count(o2) AS large",
			want: "SELECT t0.`f_name` AS `name`, w.`total` AS `total`, COUNT(t1.`f_id`) AS `large` FROM {{res_customer}} t0 " +
				"JOIN (" + stage + ") w ON t0.`f_code` = w.`_key_0_0` AND t0.`f_region` = w.`_key_0_1` " +
				"LEFT JOIN {{res_order}} t1 ON t1.`f_cust` = t0.`f_code` AND t1.`f_region` = t0.`f_region` AND t1.`f_amount` > 10 " +
				"GROUP BY t0.`f_name`, w.`total` LIMIT 1000",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			analyzed, err := Analyze(tree)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			plan, err := Compile(analyzed, bindJoinSchema(t), CompileOptions{})
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if !plan.SQLOnly {
				t.Errorf("a plan with a carried stage is not marked SQL-only")
			}
			sql, err := Generate(plan, GenerateOptions{DefaultLimit: 1000})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if sql != tc.want {
				t.Errorf("SQL =\n%s\nwant\n%s", sql, tc.want)
			}
		})
	}
}

func TestCarriedStageRefuses(t *testing.T) {
	stage := "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total "
	for _, tc := range []struct {
		query string
		want  string
	}{
		{stage + "MATCH (i:Item) RETURN count(i) AS n", "a node a WITH passes on and the next MATCH leaves out"},
		{"MATCH (c:Customer) OPTIONAL MATCH (o:Order)-[:PLACED_BY]->(c) WITH o, count(*) AS n " +
			"OPTIONAL MATCH (i:Item)-[:BELONGS_TO]->(o) RETURN n, i.id AS id", "passes on a node that may be missing"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH o, c, count(*) AS n " +
			"MATCH (i:Item)-[:BELONGS_TO]->(o) OPTIONAL MATCH (o)-[:PLACED_BY]->(c) RETURN n", "an OPTIONAL MATCH that introduces no node"},
		{stage + "WITH c, total OPTIONAL MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN total", "an OPTIONAL MATCH right after a WITH"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c) WHERE o2.amount IN total RETURN count(*) AS n", "IN over a single value"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c) WHERE o2.region = total RETURN count(*) AS n",
			"comparing a number with a value that is not one"},
		{"MATCH (o:Order) WITH o.region AS r, max(o.placed_at) AS last MATCH (o2:Order) WHERE o2.region = last RETURN r",
			"the two are never equal or ordered"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n ORDER BY n DESC LIMIT 1 MATCH (c:Customer) WHERE c.region = r RETURN c.name",
			"SKIP or LIMIT on a WITH before MATCH"},
		{"MATCH (o:Order) WITH DISTINCT o.region AS r, o.customer_code AS code MATCH (c:Customer) WHERE c.region = r RETURN c.name",
			"WITH DISTINCT before a MATCH"},
		{"MATCH (o:Order) WITH o.region AS r, count(*) AS n OPTIONAL MATCH (c:Customer)<-[:PLACED_BY]-(x:Order) RETURN r",
			"an OPTIONAL MATCH right after a WITH"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c:Order) RETURN count(*) AS n", "one variable with two labels"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c AS k, count(o) AS total MATCH (o2:Order)-[:PLACED_BY]->(k) RETURN total",
			"renaming a node a WITH passes on"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, collect(o.id) AS ids MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN size(ids) AS n",
			"a collected list passed on beside other values"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c) WITH c, total RETURN total", "a WITH after the MATCH that follows a WITH"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN c.name AS name, count(o2) * 1.0 / total AS share",
			"return total as a column of its own"},
		{stage + "MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN c.name AS name, count(o2) AS n ORDER BY total DESC",
			"add total to RETURN"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH DISTINCT c MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN count(o2) AS n",
			"aggregate in the WITH instead"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total ORDER BY total DESC LIMIT 3 " +
			"MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN count(o2) AS n", "filter them with the WITH's WHERE instead"},
		{"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total ORDER BY total DESC " +
			"MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN count(o2) AS n", "sort in RETURN instead"},
	} {
		_, err := compileWithClause(t, tc.query)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s:\nerr = %v, want it to mention %q", tc.query, err, tc.want)
		}
	}
}

// A node passed on can be returned after the WITH, as a graph value, with or
// without another MATCH; the query then runs on the SQL path whatever the
// executor, and the stage is read under the caller's row filters.
func TestCarriedStageReturnsNodesOnTheSQLPath(t *testing.T) {
	east := "east"
	permission := &stubPermission{rowFilters: map[string]interfaces.RowFilterPredicate{
		"kn_1/ot_order":    {Kind: "in", Property: "region", Values: []interfaces.RowFilterValue{{Type: "string", String: &east}}},
		"kn_1/ot_customer": {Kind: "true"},
	}}
	for _, query := range []string{
		"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS total WHERE total > 1 " +
			"MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN c AS source, 'PLACED' AS relationType, o2 AS target, total",
		"MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH o, c, count(*) AS n WHERE n > 1 " +
			"RETURN c AS source, 'PLACED' AS relationType, o AS target, n",
	} {
		vega := &recordingVega{response: &interfaces.RawQueryResponse{Entries: []map[string]any{}}}
		service := graphService(vega)
		service.ps = permission
		order := service.schema.(*fakeSchemaSource).objectTypes[0]
		order.DataProperties = append(order.DataProperties, dataProperty("region", "f_region"))
		result, err := service.Query(callerContext(), interfaces.CypherQuery{KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query})
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		statement := vega.request.Query
		// Orders are t0 in each part of the statement that reads them.
		if all, kept := strings.Count(statement, "{{res_order}} t0"),
			strings.Count(statement, "t0.`f_region` IN ('east')"); all == 0 || kept != all {
			t.Errorf("orders read %d times, filtered %d:\n%s", all, kept, statement)
		}
		if result.ValueTypes["source"] == nil || result.ValueTypes["source"].Kind != "object" {
			t.Errorf("value types = %+v", result.ValueTypes)
		}
		if total := result.ValueTypes["total"]; total != nil && total.Kind != "integer" {
			t.Errorf("total is a count, typed %+v", total)
		}
		impacted := make([]string, 0, len(result.PermissionImpacts))
		for _, impact := range result.PermissionImpacts {
			impacted = append(impacted, impact.ObjectTypeID)
		}
		if !slices.Contains(impacted, "ot_order") {
			t.Errorf("permission impacts = %+v", result.PermissionImpacts)
		}
		var descriptor SemanticQueryDescriptor
		if err := json.Unmarshal(result.TraceDescriptor, &descriptor); err != nil {
			t.Fatalf("descriptor: %v", err)
		}
	}
}

func TestCarriedStageProxyBindingsCoverTheStage(t *testing.T) {
	plan, _ := compileBindJoin(t, "MATCH (i:Item)-[:BELONGS_TO]->(o:Order) WITH o, count(i) AS n "+
		"MATCH (o)-[:PLACED_BY]->(c:Customer) RETURN c.name AS name, n", nil)
	resources := planResourceIDs(plan)
	for _, want := range []string{"res_item", "res_order", "res_customer"} {
		if !slices.Contains(resources, want) {
			t.Errorf("resources = %v, want %s", resources, want)
		}
	}
	var objectTypes []string
	for _, binding := range proxyBindings(plan) {
		objectTypes = append(objectTypes, binding.ChildID)
	}
	if !slices.Contains(objectTypes, "ot_item") {
		t.Errorf("proxy bindings = %v, want the stage's object type", objectTypes)
	}
}

// A WITH that aggregates and passes only values on becomes a derived table
// too. No key ties it to the next MATCH; the conditions there do.
func TestCarriedValuesGenerate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "one total, compared with each row",
			query: "MATCH (o:Order) WITH avg(o.amount) AS mean MATCH (o2:Order) WHERE o2.amount > mean RETURN o2.id AS id, mean",
			want: "SELECT t0.`f_id` AS `id`, w.`mean` AS `mean` FROM {{res_order}} t0 " +
				"CROSS JOIN (SELECT AVG(t0.`f_amount`) AS `mean` FROM {{res_order}} t0) w WHERE t0.`f_amount` > w.`mean`",
		},
		{
			name: "totals per value, read beside the objects that share it",
			query: "MATCH (o:Order) WITH o.region AS r, sum(o.amount) AS total WHERE total > 60 " +
				"MATCH (c:Customer) WHERE c.region = r RETURN c.name AS name, total",
			want: "SELECT t0.`f_name` AS `name`, w.`total` AS `total` FROM {{res_customer}} t0 " +
				"CROSS JOIN (SELECT t0.`f_region` AS `r`, SUM(t0.`f_amount`) AS `total` FROM {{res_order}} t0 " +
				"GROUP BY t0.`f_region` HAVING SUM(t0.`f_amount`) > 60) w WHERE t0.`f_region` = w.`r`",
		},
		{
			name: "a value compared with in the condition of an OPTIONAL MATCH",
			query: "MATCH (o:Order) WITH avg(o.amount) AS mean MATCH (c:Customer) " +
				"OPTIONAL MATCH (o2:Order)-[:PLACED_BY]->(c) WHERE o2.amount > mean RETURN c.name AS name, count(o2) AS n",
			want: "SELECT t0.`f_name` AS `name`, COUNT(t1.`f_id`) AS `n` FROM {{res_customer}} t0 " +
				"CROSS JOIN (SELECT AVG(t0.`f_amount`) AS `mean` FROM {{res_order}} t0) w " +
				"LEFT JOIN {{res_order}} t1 ON t1.`f_cust` = t0.`f_code` AND t1.`f_region` = t0.`f_region` " +
				"AND t1.`f_amount` > w.`mean` GROUP BY t0.`f_name`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, err := compileWithClause(t, tc.query)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			if sql != tc.want {
				t.Errorf("SQL =\n%s\nwant\n%s", sql, tc.want)
			}
		})
	}
}

// Rows of values that nothing ties to the next MATCH pair with every row of
// it, which is refused like any two parts of a pattern read whole.
func TestCarriedValuesCrossProduct(t *testing.T) {
	stage := "MATCH (o:Order) WITH o.region AS r, avg(o.amount) AS mean "
	for _, tc := range []struct {
		query string
		cross bool
	}{
		{stage + "MATCH (c:Customer) RETURN c.name, r", true},
		{stage + "MATCH (o2:Order) WHERE o2.amount > mean RETURN o2.id, r", true},
		{stage + "MATCH (c:Customer) WHERE c.region = r OR c.name = 'x' RETURN c.name", true},
		{stage + "MATCH (o2:Order) WHERE o2.region = r AND o2.amount > mean RETURN o2.id", false},
		{stage + "MATCH (o2:Order), (c:Customer) WHERE o2.region = r AND c.region = r RETURN o2.id, c.name", false},
		{stage + "MATCH (o2:Order), (c:Customer) WHERE o2.region = r RETURN o2.id, c.name", true},
		{stage + "MATCH (c:Customer) WHERE c.code = 'c1' RETURN c.name, r", false},
		{stage + "WHERE mean > 10 MATCH (c:Customer) RETURN c.name, r", false},
		{"MATCH (o:Order) WITH count(*) AS n MATCH (c:Customer) RETURN c.name, n", false},
		{"MATCH (o:Order) WITH count(*) AS n MATCH (c:Customer), (i:Item) RETURN c.name, n, i.id", true},
	} {
		tree, err := Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.query, err)
		}
		analyzed, err := Analyze(tree)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		plan, err := Compile(analyzed, bindJoinSchema(t), CompileOptions{})
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if got := crossProduct(plan); got != tc.cross {
			t.Errorf("%s: crossProduct = %v, want %v", tc.query, got, tc.cross)
		}
	}
}

func TestCarriedValuesDescriptor(t *testing.T) {
	query := "MATCH (o:Order) WITH o.region AS r, avg(o.amount) AS mean " +
		"MATCH (o2:Order) WHERE o2.region = r AND o2.amount > mean RETURN o2.id AS id"
	plan, _ := compileBindJoin(t, query, nil)
	if !plan.SQLOnly {
		t.Error("a plan with a carried stage is not marked SQL-only")
	}
	descriptor, err := BuildSemanticQueryDescriptor(plan, query)
	if err != nil {
		t.Fatal(err)
	}
	compared := 0
	for _, predicate := range descriptor.Predicates {
		if len(predicate.PropertyRefs) > 0 && (predicate.Operator == "=" || predicate.Operator == ">") {
			compared++
		}
	}
	if compared != 2 {
		t.Errorf("predicates = %+v, want both comparisons with the stage's values", descriptor.Predicates)
	}
}
