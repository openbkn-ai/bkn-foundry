// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package action_target

import (
	"context"
	"reflect"
	"testing"

	"go.uber.org/mock/gomock"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

// Whoever runs an action learns from the schema which inputs of a property assignment may be left
// out. A tool still gets every input, whatever its parameters say.
func TestOptionalInputsOfAnAssignmentMayBeLeftOut(t *testing.T) {
	models := omock.NewMockOntologyManagerAccess(gomock.NewController(t))
	models.EXPECT().GetObjectType(gomock.Any(), "kn", "main", "orders").Return(interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "orders", PrimaryKeys: []string{"id"},
			DataProperties: []cond.DataProperty{{Name: "id", Type: "string"}, {Name: "quantity", Type: "unsigned integer", DisplayName: "数量"},
				{Name: "due_at", Type: "timestamp"}}},
	}, true, nil).AnyTimes()
	comment := "收货后填写"
	action := &interfaces.ActionType{ActionType: "modify", ObjectTypeID: "orders",
		OperationConfig: &interfaces.ActionOperationConfig{Type: "object"},
		ActionSource:    interfaces.ActionSource{Type: interfaces.ActionSourceTypeAssignment},
		Parameters: []interfaces.Parameter{
			{Name: "quantity", Type: "unsigned integer", ValueFrom: "input", Required: true, Comment: &comment},
			{Name: "due_at", Type: "timestamp", ValueFrom: "input", Required: true},
			{Name: "note", Type: "string", ValueFrom: "input"},
			{Name: "updated_at", Type: "datetime", ValueFrom: interfaces.ActionValueFromCurrentTime},
		}}
	inputs := func() (map[string]any, []string) {
		t.Helper()
		schema, err := (&Resolver{Models: models}).ExecutionSchema(context.Background(), action, "kn", "main")
		if err != nil {
			t.Fatal(err)
		}
		return schema["properties"].(map[string]any)["dynamic_params"].(map[string]any), schema["required"].([]string)
	}

	dynamic, required := inputs()
	fields := dynamic["properties"].(map[string]any)
	if len(fields) != 3 || !reflect.DeepEqual(dynamic["required"], []string{"quantity", "due_at"}) {
		t.Fatalf("dynamic_params=%#v", dynamic)
	}
	// No tool describes these inputs, so the property and the parameter's comment do.
	if want := map[string]any{"type": "integer", "title": "数量", "description": comment}; !reflect.DeepEqual(fields["quantity"], want) {
		t.Fatalf("quantity=%#v, want %#v", fields["quantity"], want)
	}
	if want := map[string]any{"type": "string", "format": "date-time"}; !reflect.DeepEqual(fields["due_at"], want) {
		t.Fatalf("due_at=%#v, want %#v", fields["due_at"], want)
	}
	if got := fields["note"].(map[string]any)["type"]; !reflect.DeepEqual(got, []any{"string", "null"}) {
		t.Fatalf("an optional input takes null to clear the property, type=%#v", got)
	}
	if !reflect.DeepEqual(required, []string{"dynamic_params", "_instance_identities"}) {
		t.Fatalf("required=%v", required)
	}
	if got := logics.MissingActionInputDynamicParamNames(action, nil); !reflect.DeepEqual(got, []string{"quantity", "due_at"}) {
		t.Fatalf("missing=%v", got)
	}

	// The parameters of a statement are named by whoever wrote it, not after properties.
	action.ActionSource = interfaces.ActionSource{Type: interfaces.ActionSourceTypeCypher, Statement: "..."}
	dynamic, _ = inputs()
	if want := map[string]any{"type": "integer", "description": comment}; !reflect.DeepEqual(dynamic["properties"].(map[string]any)["quantity"], want) ||
		!reflect.DeepEqual(dynamic["required"], []string{"quantity", "due_at"}) {
		t.Fatalf("dynamic_params of a statement=%#v", dynamic)
	}

	action.Parameters[0].Required, action.Parameters[1].Required = false, false
	if _, required = inputs(); !reflect.DeepEqual(required, []string{"_instance_identities"}) {
		t.Fatalf("nothing has to be given, required=%v", required)
	}

	action.ActionSource.Type = interfaces.ActionSourceTypeTool
	dynamic, _ = inputs()
	if !reflect.DeepEqual(dynamic["required"], []string{"quantity", "due_at", "note"}) {
		t.Fatalf("a tool gets every input, required=%#v", dynamic["required"])
	}
	if got := logics.MissingActionInputDynamicParamNames(action, nil); len(got) != 3 {
		t.Fatalf("missing=%v", got)
	}
}

// The two types are read for assignments only: what a tool action asks for, and the keys events
// were recorded under, stay as they were.
func TestToolInputsKeepTheirSchema(t *testing.T) {
	for _, declared := range []string{"unsigned integer", "timestamp"} {
		if got, want := schemaForType(declared), (map[string]any{"type": "string"}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %#v, want %#v", declared, got, want)
		}
	}
	subject := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		DataProperties: []cond.DataProperty{{Name: "id", Type: "unsigned integer"}}}}
	if got := typedKeyValue(subject, "id", "5"); got != "5" {
		t.Errorf("key %#v, want the text", got)
	}
}
