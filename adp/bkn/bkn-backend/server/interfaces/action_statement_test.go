// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"reflect"
	"strings"
	"testing"
)

func cypherAction(actionType string, parameters ...Parameter) *ActionType {
	return &ActionType{ActionTypeWithKeyField: ActionTypeWithKeyField{
		ATID: "confirm", ActionType: actionType, ObjectTypeID: "purchase_order",
		OperationConfig: &ActionOperationConfig{Type: ActionOperationObject},
		ActionSource:    ActionSource{Type: ACTION_SOURCE_TYPE_CYPHER, Statement: "MATCH (p:purchase_order {po_no: $po_no}) SET p.status = 'open'"},
		Parameters:      parameters,
	}}
}

func TestCypherSourceStructure(t *testing.T) {
	poNo := Parameter{Name: "po_no", Type: "string", ValueFrom: VALUE_FROM_PROPERTY, Value: "po_no"}
	relation := func(at *ActionType) {
		at.OperationConfig = &ActionOperationConfig{Type: ActionOperationRelation, RelationTypeID: "supplied_by", RelationOperation: ActionRelationCreate}
		at.Parameters = []Parameter{{Name: "po_no", Type: "string", ValueFrom: ActionValueSourceIdentity}, {Name: "supplier", Type: "string", ValueFrom: ActionValueTargetIdentity}}
	}
	for name, tc := range map[string]struct {
		change func(*ActionType)
		want   string // empty when the definition is fine
	}{
		"modify": {func(*ActionType) {}, ""},
		"delete": {func(at *ActionType) { at.ActionType = ACTION_TYPE_DELETE }, ""},
		"time and person": {func(at *ActionType) {
			at.Parameters = append(at.Parameters, Parameter{Name: "now", ValueFrom: ActionValueCurrentTime}, Parameter{Name: "me", ValueFrom: ActionValueCurrentUser})
		}, ""},
		"relation":     {relation, ""},
		"no statement": {func(at *ActionType) { at.ActionSource.Statement = " \n" }, "requires action_source.statement"},
		"long statement": {func(at *ActionType) { at.ActionSource.Statement = strings.Repeat("长", maxActionStatementLength+1) },
			"has 10001 characters, more than 10000"},
		"tool binding": {func(at *ActionType) { at.ActionSource.ToolID = "t1" }, "calls no tool"},
		"apply_edits":  {func(at *ActionType) { at.ActionSource.ApplyEdits = true }, "only valid when action_source.type is tool"},
		"tool operation": {func(at *ActionType) {
			at.ObjectTypeID, at.Parameters = "", nil
			at.OperationConfig.Type = ActionOperationTool
		}, "must be object or relation"},
		"constant without value":  {func(at *ActionType) { at.Parameters[0].ValueFrom, at.Parameters[0].Value = VALUE_FROM_CONST, nil }, "requires a constant value"},
		"property of new objects": {func(at *ActionType) { at.ActionType = ACTION_TYPE_ADD }, "a new object has none yet"},
		"statement of an assignment": {func(at *ActionType) { at.ActionSource.Type = ACTION_SOURCE_TYPE_ASSIGNMENT },
			"statement is only valid when action_source.type is cypher"},
		"statement of a tool": {func(at *ActionType) { at.ActionSource.Type = ACTION_SOURCE_TYPE_TOOL },
			"statement is only valid when action_source.type is cypher"},
		"apply_edits of MCP": {func(at *ActionType) { at.ActionSource = ActionSource{Type: ACTION_SOURCE_TYPE_MCP, ApplyEdits: true} },
			"only valid when action_source.type is tool"},
	} {
		t.Run(name, func(t *testing.T) {
			at := cypherAction(ACTION_TYPE_MODIFY, poNo)
			tc.change(at)
			err := ValidateActionOperation(at)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWrittenObjectTypesComeFromTheImpacts(t *testing.T) {
	impacts := []ImpactContractItem{
		{ObjectTypeID: "purchase_line", ExpectedOperation: ACTION_TYPE_DELETE},
		{ObjectTypeID: "purchase_order", ExpectedOperation: ACTION_TYPE_MODIFY},
		{ObjectTypeID: "purchase_line", ExpectedOperation: ACTION_TYPE_ADD},
	}
	want := []string{"purchase_line", "purchase_order"}
	for name, tc := range map[string]struct {
		source ActionSource
		want   []string
	}{
		"cypher":                     {ActionSource{Type: ACTION_SOURCE_TYPE_CYPHER}, want},
		"function returning changes": {ActionSource{Type: ACTION_SOURCE_TYPE_TOOL, ApplyEdits: true}, want},
		"tool writing by itself":     {ActionSource{Type: ACTION_SOURCE_TYPE_TOOL}, nil},
		"MCP":                        {ActionSource{Type: ACTION_SOURCE_TYPE_MCP}, nil},
	} {
		at := cypherAction(ACTION_TYPE_MODIFY)
		at.ActionSource, at.ImpactContracts = tc.source, impacts
		if got := at.WrittenObjectTypes(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: written object types %v, want %v", name, got, tc.want)
		}
	}
}
