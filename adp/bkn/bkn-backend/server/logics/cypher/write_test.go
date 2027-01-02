// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// writeSchema has purchase orders with lines, whose key has two properties.
func writeSchema(t *testing.T) (*Schema, map[string][]string) {
	t.Helper()
	typed := func(name, kind string) *interfaces.DataProperty {
		property := dataProperty(name, "f_"+name)
		property.Type = kind
		return property
	}
	order := objectType("purchase_order", "采购单", resource("res_order", "orders"),
		typed("po_no", "string"), typed("status", "string"), typed("total", "decimal"), typed("updated_at", "datetime"))
	line := objectType("purchase_line", "采购明细", resource("res_line", "lines"),
		typed("po_no", "string"), typed("line-no", "integer"), typed("quantity", "integer"), typed("price", "decimal"),
		typed("amount", "decimal"), typed("status", "string"))
	hasLine := relationType("has_line", "HAS_LINE")
	hasLine.SourceObjectTypeID, hasLine.TargetObjectTypeID = "purchase_order", "purchase_line"
	hasLine.MappingRules = []interfaces.Mapping{
		{SourceProp: interfaces.SimpleProperty{Name: "po_no"}, TargetProp: interfaces.SimpleProperty{Name: "po_no"}},
	}
	return testSchema(t, &fakeSchemaSource{
			objectTypes: []*interfaces.ObjectType{order, line}, relationTypes: []*interfaces.RelationType{hasLine},
		}), map[string][]string{
			"purchase_order": {"po_no"}, "purchase_line": {"po_no", "line-no"},
		}
}

// compileRead plans the read of a write statement, as a query of its text is planned.
func compileRead(t *testing.T, write *WriteStatement, parameters map[string]any) ([]string, error) {
	t.Helper()
	schema, keys := writeSchema(t)
	read, err := write.Read(keys)
	require.NoError(t, err)
	tree, err := Parse(read)
	require.NoError(t, err, read)
	query, err := Analyze(tree)
	require.NoError(t, err, read)
	plan, err := Compile(query, schema, CompileOptions{Parameters: parameters})
	if err != nil {
		return nil, err
	}
	_, err = Generate(plan, GenerateOptions{})
	require.NoError(t, err, read)
	columns := make([]string, 0, len(plan.Select))
	for _, column := range plan.Select {
		columns = append(columns, column.Alias)
	}
	return columns, nil
}

func TestParseWriteChangesMatchedObjects(t *testing.T) {
	write, err := ParseWrite("MATCH (p:purchase_order {po_no: $po_no})-[:has_line]->(l:purchase_line)\n" +
		"WHERE l.status <> 'done' // open lines\n" +
		"SET p.status = '待到货', p.updated_at = $now, l.amount = l.quantity * l.price\n" +
		"SET l.status = p.status")
	require.NoError(t, err)

	assert.Equal(t, []WriteParameter{{Name: "now", Optional: true}, {Name: "po_no"}}, write.Parameters)
	require.Len(t, write.Changes, 2)
	order, line := write.Changes[0], write.Changes[1]
	assert.Equal(t, interfaces.ACTION_TYPE_MODIFY, order.Operation)
	assert.Equal(t, "purchase_order", order.ObjectTypeID)
	assert.Equal(t, "purchase_line", line.ObjectTypeID)
	assert.Equal(t, []interfaces.ImpactContractItem{
		{ObjectTypeID: "purchase_order", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY, AffectedFields: []string{"status", "updated_at"}},
		{ObjectTypeID: "purchase_line", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY, AffectedFields: []string{"amount", "status"}},
	}, write.Impacts())

	columns, err := compileRead(t, write, map[string]any{"po_no": "PO-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{order.KeyColumn(0), line.KeyColumn(0), line.KeyColumn(1), "value_1_0", "value_1_1"}, columns)

	row := map[string]any{"value_1_0": json.Number("0.30000000000000004"), "value_1_1": "open"}
	parameters := map[string]any{"po_no": "PO-1"}
	for _, tc := range []struct {
		value WriteValue
		want  any
		given bool
	}{
		{order.Values[0], "待到货", true},
		{order.Values[1], nil, false}, // $now was left out: the property keeps its value
		{line.Values[0], json.Number("0.3"), true},
		{line.Values[1], "open", true},
	} {
		got, given, err := tc.value.Of(row, parameters)
		require.NoError(t, err)
		assert.Equal(t, tc.given, given, tc.value.Property)
		assert.Equal(t, tc.want, got, tc.value.Property)
	}
	got, given, err := order.Values[1].Of(row, map[string]any{"now": nil})
	require.NoError(t, err)
	assert.True(t, given, "null given on purpose clears the property")
	assert.Nil(t, got)
}

func TestParseWriteDeletesObjectsWithWhatTheyOwn(t *testing.T) {
	write, err := ParseWrite("MATCH (p:purchase_order {po_no: $po_no}) OPTIONAL MATCH (p)-[:has_line]->(l:purchase_line) DELETE l, p")
	require.NoError(t, err)
	assert.Equal(t, []interfaces.ImpactContractItem{
		{ObjectTypeID: "purchase_line", ExpectedOperation: interfaces.ACTION_TYPE_DELETE},
		{ObjectTypeID: "purchase_order", ExpectedOperation: interfaces.ACTION_TYPE_DELETE},
	}, write.Impacts())
	columns, err := compileRead(t, write, map[string]any{"po_no": "PO-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"key_0_0", "key_0_1", "key_1_0"}, columns)
}

func TestParseWriteCreatesWithoutReading(t *testing.T) {
	write, err := ParseWrite("CREATE (:purchase_order {po_no: $po_no, status: 'new', total: $quantity * $price * 1.0}) " +
		"CREATE (l:purchase_line {po_no: $po_no, `line-no`: 1, quantity: $quantity, price: -$price})")
	require.NoError(t, err)
	assert.Equal(t, []WriteParameter{{Name: "po_no", Optional: true}, {Name: "price"}, {Name: "quantity"}}, write.Parameters)
	require.Len(t, write.Changes, 2)
	assert.Equal(t, interfaces.ACTION_TYPE_ADD, write.Changes[0].Operation)
	assert.Equal(t, []string{"po_no", "line-no", "quantity", "price"}, write.Impacts()[1].AffectedFields)

	_, keys := writeSchema(t)
	read, err := write.Read(keys)
	require.NoError(t, err)
	assert.Empty(t, read)

	parameters := map[string]any{"po_no": "PO-1", "quantity": json.Number("3"), "price": json.Number("0.1")}
	total, given, err := write.Changes[0].Values[2].Of(nil, parameters)
	require.NoError(t, err)
	assert.True(t, given)
	assert.Equal(t, json.Number("0.3"), total)
	price, _, err := write.Changes[1].Values[3].Of(nil, parameters)
	require.NoError(t, err)
	assert.Equal(t, json.Number("-0.1"), price)
	number, _, err := write.Changes[1].Values[1].Of(nil, parameters)
	require.NoError(t, err)
	assert.Equal(t, int64(1), number)

	_, _, err = write.Changes[0].Values[2].Of(nil, map[string]any{"quantity": json.Number("3")})
	assert.ErrorContains(t, err, `parameter "price" was not supplied`)
	_, _, err = write.Changes[0].Values[2].Of(nil, map[string]any{"quantity": "three", "price": 1})
	assert.ErrorContains(t, err, "takes numbers")
}

// A new object can take values from the objects the statement matches.
func TestParseWriteCreatesFromMatchedObjects(t *testing.T) {
	write, err := ParseWrite("MATCH (p:采购单 {po_no: $from}) CREATE (n:purchase_order {po_no: $po_no, total: p.total, status: 'copy'})")
	require.NoError(t, err)
	columns, err := compileRead(t, write, map[string]any{"from": "PO-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"value_0_1"}, columns)
}

// A matched object whose values need nothing of the read is still looked for.
func TestParseWriteReadsWhenOnlyCreatingFromAMatch(t *testing.T) {
	write, err := ParseWrite("MATCH (p:purchase_order {po_no: $from}) CREATE (:purchase_order {po_no: $po_no})")
	require.NoError(t, err)
	columns, err := compileRead(t, write, map[string]any{"from": "PO-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"matches"}, columns)
	assert.False(t, write.Matched([]map[string]any{{"matches": json.Number("0")}}))
	assert.True(t, write.Matched([]map[string]any{{"matches": json.Number("2")}}))
	assert.False(t, write.Matched(nil))
	assert.True(t, write.Matched([]map[string]any{{"key_0_0": "PO-1"}}))
}

func TestParseWriteRefuses(t *testing.T) {
	match := "MATCH (p:purchase_order {po_no: $po_no})-[:has_line]->(l:purchase_line) "
	for _, tc := range []struct{ name, statement, want string }{
		{"a query", match + "RETURN p.status", "writes nothing"},
		{"merge", "MERGE (p:purchase_order {po_no: $po_no})", "MERGE"},
		{"remove", match + "REMOVE p.status", "SET p.property = null"},
		{"detach delete", match + "DETACH DELETE p", "DETACH DELETE"},
		{"returning", match + "DELETE p RETURN p.po_no", "RETURN"},
		{"with", match + "WITH p, sum(l.amount) AS total SET p.total = total", "WITH"},
		{"writing before with", "CREATE (p:purchase_order {po_no: $po_no}) WITH p MATCH (l:purchase_line) DELETE l", "WITH"},
		{"union", match + "DELETE p UNION MATCH (l:purchase_line) DELETE l", "UNION"},
		{"unwind", "UNWIND $rows AS row CREATE (p:purchase_order {po_no: $po_no})", "UNWIND"},
		{"a whole object", match + "SET p = $values", "SET of a whole object"},
		{"adding a map", match + "SET p += $values", "SET of a whole object"},
		{"a label", match + "SET p:closed", "changing the object type"},
		{"a nested property", match + "SET p.address.city = 'x'", "nested"},
		{"an unknown variable", match + "SET x.status = 'x'", `"x"`},
		{"a value of an unknown variable", match + "SET p.status = x.status", `"x"`},
		{"one property twice", match + "SET p.status = 'a' SET p.status = 'b'", "twice"},
		{"set and delete", match + "SET p.status = 'a' DELETE p", "both"},
		{"delete twice", match + "DELETE p, p", "twice"},
		{"deleting a value", match + "DELETE p.status", "DELETE"},
		{"deleting a relationship", "MATCH (p:purchase_order)-[r:has_line]->(l:purchase_line) DELETE r", "relationship"},
		{"creating a relationship", match + "CREATE (p)-[:has_line]->(:purchase_line {po_no: $po_no})", "relationship"},
		{"creating a matched object", match + "CREATE (p:purchase_order {po_no: '1'})", "already"},
		{"creating without a label", "CREATE (p {po_no: '1'})", "object type"},
		{"creating with two labels", "CREATE (p:purchase_order:urgent {po_no: '1'})", "labels"},
		{"creating an empty object", "CREATE (p:purchase_order)", "properties"},
		{"creating from a map", "CREATE (p:purchase_order $values)", "map"},
		{"creating a property twice", "CREATE (p:purchase_order {po_no: '1', po_no: '2'})", "twice"},
		{"changing a created object", "CREATE (p:purchase_order {po_no: '1'}) SET p.status = 'x'", "created"},
		{"reading a created object", "CREATE (p:purchase_order {po_no: '1'}) CREATE (:purchase_order {po_no: p.po_no})", "created"},
		{"an aggregate", match + "SET p.total = sum(l.amount)", "aggregate"},
		{"a function", match + "SET p.status = toUpper(p.status)", "value"},
		{"the clock", match + "SET p.updated_at = datetime()", "current_time"},
		{"a date", match + "SET p.updated_at = date($day)", "text"},
		{"text in a calculation", match + "SET p.status = p.status + 'x'", "arithmetic"},
		{"a list", match + "SET p.status = ['a']", "list"},
		{"a variable with no label", "MATCH (p:purchase_order)-->(x) DELETE x", "object type"},
		{"a syntax error", "MATCH (p:purchase_order SET p.status = 'x'", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseWrite(tc.statement)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			var refused *Unsupported
			var syntax SyntaxErrors
			assert.True(t, errors.As(err, &refused) || errors.As(err, &syntax), "%T", err)
		})
	}
}

// A statement that only reads stays the only thing the query interface runs.
func TestQueriesStillRefuseToWrite(t *testing.T) {
	for _, statement := range []string{
		"MATCH (p:purchase_order) SET p.status = 'x'", "CREATE (p:purchase_order {po_no: '1'})", "MATCH (p:purchase_order) DELETE p",
	} {
		_, err := CheckStatement(statement)
		assert.ErrorContains(t, err, "only runs read-only queries")
	}
}

func TestWriteReadNeedsPrimaryKeys(t *testing.T) {
	write, err := ParseWrite("MATCH (p:purchase_order {po_no: $po_no}) DELETE p")
	require.NoError(t, err)
	_, err = write.Read(map[string][]string{})
	assert.ErrorContains(t, err, "purchase_order")

	// What is written is named by ID, which a rename leaves alone.
	write, err = ParseWrite("MATCH (p:采购单 {po_no: $po_no}) DELETE p")
	require.NoError(t, err)
	_, keys := writeSchema(t)
	_, err = write.Read(keys)
	assert.ErrorContains(t, err, "ID")
}
