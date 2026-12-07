// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// With include_logic_params an object read carries, for a Cypher logic property, the CypherProperty
// documented in ontology-query.yaml: `parameters` and, when the caller has to supply some, `inputs`.
func TestCypherPropertyIsServedAsDocumented(t *testing.T) {
	logicProperty := &interfaces.LogicProperty{
		Name: "open_orders", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
		Parameters: []interfaces.Parameter{
			{Name: "id", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_PROP, Value: "customer_id"},
			{Name: "status", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_CONST, Value: "open"},
			{Name: "since", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT, Type: "datetime"},
		},
	}
	row := map[string]any{"customer_id": "c1"}
	if err := (&objectTypeService{}).addLogicProperties(context.Background(), row, []*interfaces.LogicProperty{logicProperty}); err != nil {
		t.Fatalf("addLogicProperties() error = %v", err)
	}
	body, err := json.Marshal(row["open_orders"])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	parameters, _ := got["parameters"].(map[string]any)
	if len(got) != 2 || parameters["id"] != "c1" || parameters["status"] != "open" {
		t.Fatalf("parameters = %s", body)
	}
	inputs, _ := got["inputs"].([]any)
	if len(inputs) != 1 || inputs[0].(map[string]any)["name"] != "since" {
		t.Fatalf("inputs = %s", body)
	}

	row = map[string]any{"customer_id": "c1"}
	logicProperty.Parameters = logicProperty.Parameters[:2]
	_ = (&objectTypeService{}).addLogicProperties(context.Background(), row, []*interfaces.LogicProperty{logicProperty})
	body, _ = json.Marshal(row["open_orders"])
	if string(body) != `{"parameters":{"id":"c1","status":"open"}}` {
		t.Fatalf("a property with no inputs = %s", body)
	}
}
