// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"reflect"
	"strings"
	"testing"
)

func assignment(actionType string, parameters ...Parameter) *ActionType {
	return &ActionType{ActionTypeWithKeyField: ActionTypeWithKeyField{
		ATID: "confirm", ActionType: actionType, ObjectTypeID: "purchase_order",
		OperationConfig: &ActionOperationConfig{Type: ActionOperationObject},
		ActionSource:    ActionSource{Type: ACTION_SOURCE_TYPE_ASSIGNMENT},
		Parameters:      parameters,
	}}
}

func TestAssignmentAcceptsEveryValueSource(t *testing.T) {
	at := assignment(ACTION_TYPE_MODIFY,
		Parameter{Name: "status", Type: "string", ValueFrom: VALUE_FROM_CONST, Value: "open"},
		Parameter{Name: "quantity", Type: "integer", ValueFrom: VALUE_FROM_INPUT, Required: true},
		Parameter{Name: "previous_owner", Type: "string", ValueFrom: VALUE_FROM_PROPERTY, Value: "owner"},
		Parameter{Name: "updated_at", Type: "datetime", ValueFrom: ActionValueCurrentTime},
		Parameter{Name: "updated_by", Type: "string", ValueFrom: ActionValueCurrentUser},
	)
	if err := ValidateActionOperation(at); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActionOperation(assignment(ACTION_TYPE_DELETE)); err != nil {
		t.Fatalf("a deletion needs no configuration: %v", err)
	}
	if err := ValidateActionOperation(assignment(ACTION_TYPE_ADD, at.Parameters[1])); err != nil {
		t.Fatal(err)
	}
}

func TestAssignmentRefusesWhatItCannotRun(t *testing.T) {
	input := Parameter{Name: "quantity", Type: "integer", ValueFrom: VALUE_FROM_INPUT}
	for name, tc := range map[string]struct {
		change func(*ActionType)
		want   string
	}{
		"tool binding":           {func(at *ActionType) { at.ActionSource.ToolID = "t1" }, "calls no tool"},
		"MCP binding":            {func(at *ActionType) { at.ActionSource.McpID = "m1" }, "calls no tool"},
		"no properties":          {func(at *ActionType) { at.Parameters = nil }, "at least one parameter"},
		"deletion with inputs":   {func(at *ActionType) { at.ActionType = ACTION_TYPE_DELETE }, "takes no parameters"},
		"tool operation":         {func(at *ActionType) { at.ObjectTypeID = ""; at.OperationConfig.Type = ActionOperationTool }, "must be object"},
		"constant without value": {func(at *ActionType) { at.Parameters[0].ValueFrom = VALUE_FROM_CONST }, "requires a constant value"},
		"time with a value": {func(at *ActionType) {
			at.Parameters[0].ValueFrom, at.Parameters[0].Value = ActionValueCurrentTime, "now"
		}, "takes no value"},
		"unknown value source": {func(at *ActionType) { at.Parameters[0].ValueFrom = "sequence" }, "unsupported value_from"},
		"property of new objects": {func(at *ActionType) {
			at.ActionType = ACTION_TYPE_ADD
			at.Parameters[0].ValueFrom, at.Parameters[0].Value = VALUE_FROM_PROPERTY, "owner"
		}, "a new object has none yet"},
		"relation operation": {func(at *ActionType) {
			at.OperationConfig = &ActionOperationConfig{Type: ActionOperationRelation, RelationTypeID: "r1", RelationOperation: ActionRelationCreate}
		}, "must be object"},
	} {
		t.Run(name, func(t *testing.T) {
			at := assignment(ACTION_TYPE_MODIFY, input)
			tc.change(at)
			if err := ValidateActionOperation(at); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestToolActionsDoNotTakeAssignmentValueSources(t *testing.T) {
	for _, source := range []string{ActionValueCurrentTime, ActionValueCurrentUser} {
		at := assignment(ACTION_TYPE_MODIFY, Parameter{Name: "at", Type: "string", ValueFrom: source})
		at.ActionSource = ActionSource{Type: ACTION_SOURCE_TYPE_TOOL, BoxID: "b1", ToolID: "t1"}
		if err := ValidateActionOperation(at); err == nil {
			t.Fatalf("a tool parameter took its value from %s, which the executor does not fill in", source)
		}
	}
}

func TestAssignmentImpactsFollowTheDefinition(t *testing.T) {
	at := assignment(ACTION_TYPE_MODIFY, Parameter{Name: "status"}, Parameter{Name: "updated_at"})
	want := []ImpactContractItem{{ObjectTypeID: "purchase_order", ExpectedOperation: ACTION_TYPE_MODIFY, AffectedFields: []string{"status", "updated_at"}}}
	if got := AssignmentImpacts(at); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := at.WrittenObjectTypes(); !reflect.DeepEqual(got, []string{"purchase_order"}) {
		t.Fatalf("written object types %v", got)
	}
	at.ActionSource = ActionSource{Type: ACTION_SOURCE_TYPE_TOOL}
	if got := at.WrittenObjectTypes(); got != nil {
		t.Fatalf("the platform writes nothing for a tool, got %v", got)
	}
}
