// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"strings"
	"testing"
)

func applicabilityFunction(parameters map[string]ActionTargetParameter) *ActionEventTargets {
	return &ActionEventTargets{Function: &ActionFunctionTargets{BoxID: "box", ToolID: "overdue", Parameters: parameters}}
}

func TestActionApplicabilityFunctionOnModifyAndDelete(t *testing.T) {
	for _, kind := range []string{ACTION_TYPE_MODIFY, ACTION_TYPE_DELETE} {
		at := &ActionType{ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: kind,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: applicabilityFunction(map[string]ActionTargetParameter{
				"days":   {ValueFrom: "const", Value: 3},
				"region": {ValueFrom: "input", Value: "region"},
			})},
			Parameters: []Parameter{{Name: "region", ValueFrom: "input", Type: "string"}},
		}}
		if err := ValidateActionOperation(at); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if ApplicabilityTargetsOf(at) == nil {
			t.Fatalf("%s: the applicability function is not found", kind)
		}
		at.OperationConfig.Targets = &ActionEventTargets{Cypher: &ActionCypherTargets{
			Query:      "MATCH (o:orders) WHERE o.region = $region RETURN o",
			Parameters: map[string]ActionTargetParameter{"region": {ValueFrom: "input", Value: "region"}},
		}}
		if err := ValidateActionOperation(at); err != nil {
			t.Fatalf("%s: a Cypher query in place of the condition: %v", kind, err)
		}
		at.Condition = &ActionCondCfg{Field: "status", Operation: "==", Value: "open"}
		if err := ValidateActionOperation(at); err == nil || !strings.Contains(err.Error(), "has no condition") {
			t.Fatalf("%s: a function in place of the condition must not come with one: %v", kind, err)
		}
	}
}

func TestToolActionApplicabilityFunctionNamesItsObjectType(t *testing.T) {
	at := &ActionType{ActionTypeWithKeyField: ActionTypeWithKeyField{
		OperationConfig: &ActionOperationConfig{Type: ActionOperationTool, Targets: applicabilityFunction(nil)},
		Condition:       &ActionCondCfg{ObjectTypeID: "hosts"},
		Parameters:      []Parameter{{Name: "host", ValueFrom: "property", Value: "name"}},
	}}
	if err := ValidateActionOperation(at); err != nil {
		t.Fatal(err)
	}
	at.Condition = nil
	at.Parameters = nil
	if err := ValidateActionOperation(at); err == nil {
		t.Fatal("a tool action with a function must name the object type the function returns")
	}
	at.Condition = &ActionCondCfg{ObjectTypeID: "hosts", Field: "cpu", Operation: ">", Value: 0.9}
	if err := ValidateActionOperation(at); err == nil {
		t.Fatal("a tool action takes a condition or a function, not both")
	}
}

func TestActionApplicabilityFunctionRefusals(t *testing.T) {
	cases := map[string]*ActionType{
		"creation has no applicability": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_ADD,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: applicabilityFunction(nil)},
		}},
		"relation operations keep their conditions": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders",
			OperationConfig: &ActionOperationConfig{Type: ActionOperationRelation, RelationTypeID: "supplier",
				RelationOperation: ActionRelationCreate, Targets: applicabilityFunction(nil)},
			Parameters: []Parameter{{Name: "a", ValueFrom: ActionValueSourceIdentity}, {Name: "b", ValueFrom: ActionValueTargetIdentity}},
		}},
		"a metric anomaly is a record-event basis": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Metric: &ActionMetricTargets{MetricID: "late", Version: 1}}},
		}},
		"a Cypher query or a function, not both": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Cypher:   &ActionCypherTargets{Query: "MATCH (o:orders) RETURN o"},
				Function: &ActionFunctionTargets{BoxID: "box", ToolID: "overdue"}}},
		}},
		"a Cypher query is written": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Cypher: &ActionCypherTargets{Query: "  "}}},
		}},
		"a Cypher parameter is a constant or an input": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Cypher: &ActionCypherTargets{Query: "MATCH (o:orders) WHERE o.due < $since RETURN o",
					Parameters: map[string]ActionTargetParameter{"since": {ValueFrom: "check_time"}}}}},
		}},
		"a Cypher input must be one of the action's": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Cypher: &ActionCypherTargets{Query: "MATCH (o:orders) WHERE o.region = $region RETURN o",
					Parameters: map[string]ActionTargetParameter{"region": {ValueFrom: "input", Value: "region"}}}}},
		}},
		"a function needs its tool": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: &ActionEventTargets{
				Function: &ActionFunctionTargets{BoxID: "box"}}},
		}},
		"the check time is a record-event value": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: applicabilityFunction(
				map[string]ActionTargetParameter{"since": {ValueFrom: "check_time", Value: "-PT48H"}})},
		}},
		"an input must be one of the action's": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: applicabilityFunction(
				map[string]ActionTargetParameter{"region": {ValueFrom: "input", Value: "region"}})},
		}},
		"a constant has a value": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, Targets: applicabilityFunction(
				map[string]ActionTargetParameter{"days": {ValueFrom: "const"}})},
		}},
		"an event class belongs to a record-event action": {ActionTypeWithKeyField: ActionTypeWithKeyField{
			ObjectTypeID: "orders", ActionType: ACTION_TYPE_MODIFY,
			OperationConfig: &ActionOperationConfig{Type: ActionOperationObject, EventClass: "overdue"},
		}},
	}
	for name, at := range cases {
		if err := ValidateActionOperation(at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestApplicabilityTargetsOfIgnoresRecognitionTargets(t *testing.T) {
	at := &ActionType{ActionTypeWithKeyField: ActionTypeWithKeyField{
		OperationConfig: &ActionOperationConfig{Type: ActionOperationEvent, Targets: applicabilityFunction(nil)},
	}}
	if ApplicabilityTargetsOf(at) != nil {
		t.Fatal("the targets of a recognition action select its events; they are not what an action applies to")
	}
}
