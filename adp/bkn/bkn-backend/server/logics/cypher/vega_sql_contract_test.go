// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"testing"

	vega "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vegabinding "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/binding"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/sql/compiler"
)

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

	resources := map[string]*vega.Resource{}
	for _, schema := range []*Schema{shipmentSchema(t), bindJoinSchema(t)} {
		for _, objectType := range schema.objectTypesByID {
			resource := &vega.Resource{Category: vega.ResourceCategoryTable}
			for _, property := range objectType.DataProperties {
				resource.SchemaDefinition = append(resource.SchemaDefinition,
					&vega.Property{Name: property.MappedField.Name, Type: property.Type, OriginalType: property.Type})
			}
			resources[objectType.DataSource.ID] = resource
		}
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
