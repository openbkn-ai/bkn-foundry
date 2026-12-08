// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// degreeService is a network where Customer is reached by two relation types
// (Order PLACED_BY, Invoice BILLED_TO) and reaches one (LOCATED_IN Region).
// Invoice has no "id"; Region has no relation type reaching it but LOCATED_IN.
func degreeService(vega interfaces.VegaBackendAccess, permission *stubPermission) *cypherQueryService {
	order := objectType("ot_order", "Order", resource("res_order", "res_order"),
		dataProperty("id", "f_id"), dataProperty("customer_code", "f_cust_code"))
	invoice := objectType("ot_invoice", "Invoice", resource("res_invoice", "res_invoice"),
		dataProperty("number", "f_number"), dataProperty("customer_code", "f_cust_code"))
	customer := objectType("ot_customer", "Customer", resource("res_customer", "customers"),
		dataProperty("id", "f_id"), dataProperty("code", "f_code"), dataProperty("region", "f_region"))
	region := objectType("ot_region", "Region", resource("res_region", "res_region"),
		dataProperty("id", "f_id"), dataProperty("name", "f_name"))
	relation := func(id, name, source, target, sourceProp, targetProp string) *interfaces.RelationType {
		rt := relationType(id, name)
		rt.SourceObjectTypeID, rt.TargetObjectTypeID = source, target
		rt.MappingRules = []interfaces.Mapping{{
			SourceProp: interfaces.SimpleProperty{Name: sourceProp},
			TargetProp: interfaces.SimpleProperty{Name: targetProp},
		}}
		return rt
	}
	for _, ot := range []*interfaces.ObjectType{order, invoice, customer, region} {
		ot.PrimaryKeys = []string{"id"}
	}
	invoice.PrimaryKeys = []string{"number"}
	if permission == nil {
		permission = &stubPermission{}
	}
	return &cypherQueryService{
		ps: permission,
		schema: &fakeSchemaSource{
			objectTypes: []*interfaces.ObjectType{order, invoice, customer, region},
			relationTypes: []*interfaces.RelationType{
				relation("rt_placed_by", "PLACED_BY", "ot_order", "ot_customer", "customer_code", "code"),
				relation("rt_billed_to", "BILLED_TO", "ot_invoice", "ot_customer", "customer_code", "code"),
				relation("rt_located_in", "LOCATED_IN", "ot_customer", "ot_region", "region", "id"),
			},
		},
		vba: vega,
	}
}

func degrees(rows ...any) *interfaces.RawQueryResponse {
	entries := []map[string]any{}
	for i := 0; i < len(rows); i += 2 {
		entries = append(entries, map[string]any{"code": rows[i], "degree": json.Number(fmt.Sprint(rows[i+1]))})
	}
	return &interfaces.RawQueryResponse{
		Columns: []interfaces.RawQueryColumn{{Name: "code"}, {Name: "degree"}}, Entries: entries,
	}
}

func runDegree(t *testing.T, vega *partsVega, query string) (*interfaces.CypherQueryResult, error) {
	t.Helper()
	return degreeService(vega, nil).Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
	})
}

func degreeRows(result *interfaces.CypherQueryResult) []string {
	var got []string
	for _, entry := range result.Entries {
		got = append(got, fmt.Sprintf("%v=%v", entry["code"], entry["degree"]))
	}
	return got
}

// #1793: a relationship without a type counts the neighbours over every
// relation type that reaches the node: one statement per relation type, and
// the counts added up per group before ORDER BY and LIMIT apply.
func TestUntypedRelationshipCountsOverEveryRelationType(t *testing.T) {
	vega := &partsVega{answers: []*interfaces.RawQueryResponse{
		// Parts run in relation type id order: rt_billed_to, rt_located_in, rt_placed_by.
		degrees("c-1", 1, "c-2", 0, "c-3", 2),
		degrees("c-1", 1, "c-2", 1, "c-3", 1),
		degrees("c-1", 3, "c-2", 0, "c-3", 1),
	}}
	result, err := runDegree(t, vega, "MATCH (c:Customer) OPTIONAL MATCH (c)-[]-(y) "+
		"RETURN c.code AS code, count(y) AS degree ORDER BY degree DESC, code LIMIT 2")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []string{"c-1=5", "c-3=4"}; !reflect.DeepEqual(degreeRows(result), want) {
		t.Fatalf("rows = %v, want %v", degreeRows(result), want)
	}
	if len(vega.statements) != 3 {
		t.Fatalf("statements = %d, want 3", len(vega.statements))
	}
	for i, table := range []string{"res_invoice", "res_region", "res_order"} {
		statement := vega.statements[i].Query
		if !strings.Contains(statement, table) || !strings.Contains(statement, "LEFT JOIN") ||
			!strings.Contains(statement, "LIMIT 10000") || strings.Contains(statement, "ORDER BY") {
			t.Errorf("part %d reads %s: %s", i, table, statement)
		}
	}
}

// The arrow and a label on the neighbour narrow the relation types read.
func TestUntypedRelationshipFollowsTheArrowAndTheLabel(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		tables  []string
	}{
		{pattern: "(c)<-[]-(y)", tables: []string{"res_invoice", "res_order"}},
		{pattern: "(y)-->(c)", tables: []string{"res_invoice", "res_order"}},
		{pattern: "(c)-[]->(y)", tables: []string{"res_region"}},
		{pattern: "(c)--(y:Order)", tables: []string{"res_order"}},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			vega := &partsVega{}
			if _, err := runDegree(t, vega, "MATCH (c:Customer) OPTIONAL MATCH "+tc.pattern+
				" RETURN c.code AS code, count(y) AS degree"); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if len(vega.statements) != len(tc.tables) {
				t.Fatalf("statements = %d, want %d", len(vega.statements), len(tc.tables))
			}
			for i, table := range tc.tables {
				if !strings.Contains(vega.statements[i].Query, table) {
					t.Errorf("part %d: %s", i, vega.statements[i].Query)
				}
			}
		})
	}
}

// Under OPTIONAL MATCH a property the neighbour does not have is null, which
// count skips, so that relation type is not read; under MATCH it is refused.
func TestUntypedRelationshipCountsAPropertySomeNeighboursLack(t *testing.T) {
	vega := &partsVega{}
	if _, err := runDegree(t, vega, "MATCH (c:Customer) OPTIONAL MATCH (c)<-[]-(y) "+
		"RETURN c.code AS code, count(y.id) AS degree"); err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(vega.statements) != 1 || !strings.Contains(vega.statements[0].Query, "res_order") {
		t.Fatalf("statements = %+v", vega.statements)
	}

	_, err := runDegree(t, &partsVega{}, "MATCH (c:Customer)<-[]-(y) RETURN c.code AS code, count(y.id) AS degree")
	if err == nil || !strings.Contains(err.Error(), `has no property \"id\" to count`) {
		t.Fatalf("err = %v", err)
	}
}

// With no relation type reaching the node, OPTIONAL MATCH still returns every
// counted node with 0, and MATCH returns nothing.
func TestUntypedRelationshipWithNothingToReach(t *testing.T) {
	vega := &partsVega{answers: []*interfaces.RawQueryResponse{{
		Columns: []interfaces.RawQueryColumn{{Name: "code"}, {Name: "degree"}},
		Entries: []map[string]any{{"code": "r-1", "degree": json.Number("0")}},
	}}}
	result, err := runDegree(t, vega, "MATCH (r:Region) OPTIONAL MATCH (r)-[]->(y) "+
		"RETURN r.name AS code, count(y) AS degree")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []string{"r-1=0"}; !reflect.DeepEqual(degreeRows(result), want) {
		t.Fatalf("rows = %v, want %v", degreeRows(result), want)
	}
	if len(vega.statements) != 1 || strings.Contains(vega.statements[0].Query, "JOIN") {
		t.Fatalf("statements = %+v", vega.statements)
	}

	result, err = runDegree(t, &partsVega{answers: []*interfaces.RawQueryResponse{degrees("r-1", 0)}},
		"MATCH (r:Region)-[]->(y) RETURN r.name AS code, count(*) AS degree")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(result.Entries) != 0 {
		t.Fatalf("rows = %v, want none", degreeRows(result))
	}
}

// A part cut at the largest LIMIT would leave groups out of the sum.
func TestUntypedRelationshipRefusesATruncatedPart(t *testing.T) {
	rows := make([]any, 0, 2*interfaces.CYPHER_MAX_LIMIT)
	for i := 0; i < interfaces.CYPHER_MAX_LIMIT; i++ {
		rows = append(rows, fmt.Sprintf("c-%d", i), 1)
	}
	_, err := runDegree(t, &partsVega{answers: []*interfaces.RawQueryResponse{degrees(rows...)}},
		"MATCH (c:Customer) OPTIONAL MATCH (c)--(y:Order) RETURN c.code AS code, count(y) AS degree")
	if err == nil || !strings.Contains(err.Error(), "narrow the MATCH") {
		t.Fatalf("err = %v", err)
	}
}

func TestUntypedRelationshipRefuses(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"MATCH (c:Customer)-[r]-(y) RETURN count(y)", "relationships without a type"},
		{"MATCH (a:Order)-->(b:Customer) RETURN a.id", "accepted only to count the neighbours"},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) RETURN c.code, y.id", "accepted only to count the neighbours"},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) RETURN c.code, count(DISTINCT y) AS n", "only count("},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) RETURN c.code, max(y.id) AS n", "only count("},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) RETURN c.code, count(*) AS n", "once per relation type"},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) WHERE y.id = 'x' RETURN c.code, count(y) AS n", "condition on the neighbour"},
		{"MATCH (c:Customer)--(y) WHERE y.id = 'x' RETURN c.code, count(y) AS n", "condition on the neighbour"},
		{"MATCH (c:Customer) OPTIONAL MATCH (c)--(y) RETURN count(y) AS n ORDER BY c.id", "sorts by the columns it returns"},
		{"MATCH (c:Customer)--(y), (c)--(z) RETURN count(y) AS n", "one relationship without a type"},
		{"MATCH (a)--(y) RETURN count(y) AS n", "must name its object type"},
		{"MATCH (c:Customer)--(y) RETURN c.code AS code UNION ALL MATCH (o:Order) RETURN o.id AS code", "UNION"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			vega := &partsVega{}
			_, err := runDegree(t, vega, tc.query)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if len(vega.statements) != 0 {
				t.Fatalf("a refused query ran %d statements", len(vega.statements))
			}
		})
	}
}

// A neighbour's property the caller may not see is one it does not have.
func TestUntypedRelationshipHidesPropertiesTheCallerMayNotSee(t *testing.T) {
	permission := &stubPermission{levels: map[string]string{
		interfaces.KNChildResourceID("kn_1", "ot_order") + ".id": interfaces.PROPERTY_ACCESS_NONE,
	}}
	vega := &partsVega{}
	_, err := degreeService(vega, permission).Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (c:Customer)<-[]-(y:Order) RETURN c.code AS code, count(y.id) AS degree",
	})
	if err == nil || !strings.Contains(err.Error(), `Order has no property \"id\"`) {
		t.Fatalf("err = %v", err)
	}
}

// The shape #1793 asks for: a first MATCH that reaches the counted nodes over
// a relation type, filtered by a parameter, then their degree over every
// relation type, sorted by it.
func TestUntypedRelationshipAfterATypedMatch(t *testing.T) {
	vega := &partsVega{answers: []*interfaces.RawQueryResponse{
		degrees("c-1", 1), degrees("c-1", 2),
	}}
	result, err := degreeService(vega, nil).Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH,
		Query: "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WHERE o.id = $id " +
			"OPTIONAL MATCH (c)-[]-(y) RETURN c.code AS code, count(y.id) AS degree ORDER BY degree DESC, code LIMIT 50",
		Parameters: map[string]any{"id": "o-1"},
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []string{"c-1=3"}; !reflect.DeepEqual(degreeRows(result), want) {
		t.Fatalf("rows = %v, want %v", degreeRows(result), want)
	}
	// Invoice has no id, so BILLED_TO is not read.
	if len(vega.statements) != 2 {
		t.Fatalf("statements = %d, want 2", len(vega.statements))
	}
	for _, statement := range vega.statements {
		if !strings.Contains(statement.Query, "'o-1'") || !strings.Contains(statement.Query, "LEFT JOIN") {
			t.Errorf("statement: %s", statement.Query)
		}
	}
}
