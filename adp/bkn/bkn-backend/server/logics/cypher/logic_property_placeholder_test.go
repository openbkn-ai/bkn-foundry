// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

// Saving a logic property explains its statement with a placeholder for every parameter. The
// placeholder of each type must pass every check the planner makes on a parameter of that type.
func TestPlaceholderValuesPlan(t *testing.T) {
	typed := func(name, column, dataType string) *interfaces.DataProperty {
		property := dataProperty(name, column)
		property.Type = dataType
		return property
	}
	order := objectType("ot_order", "order", resource("res_order", "orders"),
		typed("id", "f_id", "integer"),
		typed("day", "f_day", "date"),
		typed("created_at", "f_created", "datetime"),
		typed("stamp", "f_stamp", "timestamp"),
		typed("region", "f_region", "string"),
		typed("amount", "f_amount", "float"),
	)
	schema := testSchema(t, &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{order}})

	for _, tc := range []struct {
		name      string
		query     string
		paramType string
	}{
		{"date property", "MATCH (o:order) WHERE o.day >= $p RETURN count(o)", "date"},
		{"datetime property", "MATCH (o:order) WHERE o.created_at >= $p RETURN count(o)", "datetime"},
		{"timestamp property", "MATCH (o:order) WHERE o.stamp >= $p RETURN count(o)", "timestamp"},
		{"string in date()", "MATCH (o:order) WHERE o.day >= date($p) RETURN count(o)", "string"},
		{"untyped in date()", "MATCH (o:order) WHERE o.day >= date($p) RETURN count(o)", ""},
		{"string in datetime()", "MATCH (o:order) WHERE o.created_at >= datetime($p) RETURN count(o)", "string"},
		{"datetime in date()", "MATCH (o:order) WHERE o.day >= date($p) RETURN count(o)", "datetime"},
		{"datetime in datetime()", "MATCH (o:order) WHERE o.created_at >= datetime($p) RETURN count(o)", "datetime"},
		{"string against a string", "MATCH (o:order) WHERE o.region = $p RETURN count(o)", "string"},
		{"integer", "MATCH (o:order) WHERE o.id = $p RETURN count(o)", "integer"},
		{"float", "MATCH (o:order) WHERE o.amount > $p RETURN count(o)", "float"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			analyzed, err := Analyze(tree)
			if err != nil {
				t.Fatalf("Analyze: %v", err)
			}
			if _, err := Compile(analyzed, schema, CompileOptions{
				Parameters: map[string]any{"p": data_type.PlaceholderValue(tc.paramType)},
			}); err != nil {
				t.Fatalf("a %q placeholder %v was refused: %v", tc.paramType, data_type.PlaceholderValue(tc.paramType), err)
			}
		})
	}
}
