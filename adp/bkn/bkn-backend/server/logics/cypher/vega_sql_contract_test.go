// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	vega "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	vegabinding "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/binding"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
)

func TestCypherSQLAllowsReturnAliasMatchingSourceColumn(t *testing.T) {
	for _, test := range []struct {
		name, query, column string
	}{
		{"source column", "MATCH (o:Order) RETURN count(*) AS f_id", "f_id"},
		{"unmapped other column and sort", "MATCH (o:Order) RETURN o.id AS id, count(*) AS embedding ORDER BY embedding DESC", "embedding"},
		{"carried stage", "MATCH (o:Order) WITH o.id AS id, count(*) AS f_id RETURN max(f_id) AS largest", "largest"},
		{"carried stage in CASE condition", "MATCH (o:Order) WITH o.id AS id, count(*) AS f_id " +
			"RETURN sum(CASE WHEN f_id > 1 THEN 1 ELSE 0 END) AS matches", "matches"},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := &sqlBindingVega{t: t, resources: map[string]*vega.Resource{
				"res_order": {
					Category: vega.ResourceCategoryTable,
					SchemaDefinition: []*vega.Property{
						{Name: "f_id", Type: vega.DataType_String},
						{Name: "embedding", Type: vega.DataType_Other},
					},
				},
			}}
			service := testService(t, &source.recordingVega, &stubPermission{})
			service.vba = source
			result, err := service.Query(context.Background(), interfaces.CypherQuery{
				KNID: "kn_1", Branch: "main", Query: test.query,
			})
			require.NoError(t, err)
			require.Equal(t, 2, source.calls)
			require.Len(t, result.Entries, 1)
			require.Equal(t, 3, result.Entries[0][test.column])
			require.Equal(t, test.column, result.Columns[len(result.Columns)-1].Name)
		})
	}
}

type sqlBindingVega struct {
	recordingVega
	t         *testing.T
	resources map[string]*vega.Resource
	calls     int
}

func (v *sqlBindingVega) RawQuery(_ context.Context, req *interfaces.RawQueryRequest, _ bool) (*interfaces.RawQueryResponse, error) {
	v.calls++
	parsed, err := compiler.ParseSQL(req.Query)
	require.NoError(v.t, err, "%s", req.Query)
	err = vegabinding.BindColumns(parsed, v.resources)
	var conflict *vega.OutputFieldError
	if errors.As(err, &conflict) && conflict.Reason == vega.OutputFieldAliasConflict {
		return nil, interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencySQLSourceAliasConflict, http.StatusBadRequest)
	}
	require.NoError(v.t, err, "%s", req.Query)
	row := map[string]any{}
	var columns []interfaces.RawQueryColumn
	for _, node := range parsed.ColumnsPart {
		alias := node.(*sb.Alias)
		columns = append(columns, interfaces.RawQueryColumn{Name: alias.Name})
		row[alias.Name] = 3
	}
	return &interfaces.RawQueryResponse{Columns: columns, Entries: []map[string]any{row}}, nil
}

func TestCypherSQLProjectionNamesBindAcrossNestedQueries(t *testing.T) {
	orders := bindJoinSchema(t)
	alternatives := altSchema(t)
	for _, test := range []struct {
		name, query string
		schema      *Schema
	}{
		{"carried keys", "MATCH (o:Order)-[:PLACED_BY]->(c:Customer) WITH c, count(o) AS n ORDER BY n DESC LIMIT 1 " +
			"MATCH (o2:Order)-[:PLACED_BY]->(c) RETURN o2.id AS id, n", orders},
		{"semi-join", "MATCH (i:Item) WITH DISTINCT i.order_id AS oid MATCH (o:Order {id: oid}) RETURN DISTINCT o.region AS r ORDER BY r", orders},
		{"relationship branches", "MATCH (m:matches)-[:home_team|away_team]->(t:teams) RETURN t.code AS code, count(*) AS n ORDER BY n", alternatives},
		{"intersection", eastCustomers + westCustomers + "RETURN size([x IN a WHERE x IN b]) AS common, size(a) AS na, size(b) AS nb", orders},
		{"chosen graph rows", "MATCH (o:Order) RETURN o.id AS id, collect(o) AS orders ORDER BY id LIMIT 5", orders},
	} {
		t.Run(test.name, func(t *testing.T) {
			tree, err := Parse(test.query)
			require.NoError(t, err)
			analyzed, err := Analyze(tree)
			require.NoError(t, err)
			plan, err := Compile(analyzed, test.schema, CompileOptions{})
			require.NoError(t, err)
			const limit = interfaces.CYPHER_DEFAULT_LIMIT
			names := newSQLProjectionNames()
			var statement string
			if plan.HasGraphValues() {
				read, err := planGraphRead(plan, DialectMySQL, limit)
				require.NoError(t, err)
				statement, err = read.generate(DialectMySQL, limit, names)
				require.NoError(t, err)
			} else {
				statement, err = Generate(plan, GenerateOptions{DefaultLimit: limit, names: names})
				require.NoError(t, err)
			}
			parsed, err := compiler.ParseSQL(statement)
			require.NoError(t, err, "%s", statement)
			require.NoError(t, vegabinding.BindColumns(parsed, contractResources(test.schema)), "%s", statement)
		})
	}
}

// TestBKNVegaSQLContract reads with Vega's compiler the statements the SQL path
// sends for dates and for WITHs. It takes a list of functions and no other, so
// a statement that is good MySQL may still be refused before any database sees
// it.
func TestBKNVegaSQLContract(t *testing.T) {
	statements := map[string]string{}
	for _, tc := range dateArithmeticCases {
		plan, _, err := compileShipment(t, tc.query, tc.parameters, fixedNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if statements[tc.name], err = Generate(plan, GenerateOptions{}); err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
	}
	for _, tc := range stageCases {
		statements[tc.name] = tc.want
	}

	resources := contractResources(bindJoinSchema(t))
	for id, resource := range contractResources(shipmentSchema(t)) {
		resources[id] = resource
	}
	for name, statement := range statements {
		t.Run(name, func(t *testing.T) {
			parsed, err := compiler.ParseSQL(statement)
			if err != nil {
				t.Fatalf("Vega could not parse %s: %v", statement, err)
			}
			if err := vegabinding.BindColumns(parsed, resources); err != nil {
				t.Fatalf("Vega could not bind %s: %v", statement, err)
			}
		})
	}
}

func contractResources(schema *Schema) map[string]*vega.Resource {
	resources := map[string]*vega.Resource{}
	for _, objectType := range schema.objectTypesByID {
		resource := &vega.Resource{Category: vega.ResourceCategoryTable}
		for _, property := range objectType.DataProperties {
			resource.SchemaDefinition = append(resource.SchemaDefinition,
				&vega.Property{Name: property.MappedField.Name, Type: property.Type, OriginalType: property.Type})
		}
		resources[objectType.DataSource.ID] = resource
	}
	return resources
}
