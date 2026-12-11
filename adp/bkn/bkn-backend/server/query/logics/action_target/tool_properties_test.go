// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package action_target

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
	"go.uber.org/mock/gomock"
)

func machines() interfaces.ObjectType {
	return interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "machines", PrimaryKeys: []string{"machine_id"},
		DataProperties: []cond.DataProperty{
			{Name: "machine_id", Type: "string"}, {Name: "line", Type: "string"},
		},
		LogicProperties: []*interfaces.LogicProperty{{Name: "owner_no", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER}},
	}}
}

func toolAction(condition *cond.CondCfg, parameters ...interfaces.Parameter) *interfaces.ActionType {
	return &interfaces.ActionType{
		OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"},
		Condition:       condition, Parameters: parameters,
	}
}

func TestToolPropertyParametersNeedACondition(t *testing.T) {
	property := interfaces.Parameter{Name: "machine", ValueFrom: "property", Value: "machine_id"}
	if err := ValidateDefinition(toolAction(nil, property)); err == nil {
		t.Fatal("a tool action without a condition has no object to take a property from")
	}
	if err := ValidateDefinition(toolAction(&cond.CondCfg{ObjectTypeID: "machines"}, property)); err != nil {
		t.Fatalf("a tool action with a condition takes the properties of its object type: %v", err)
	}
}

// A condition that only names its object type limits nothing: each target of that type passes, and
// the tool receives the target's properties.
func TestToolActionTakesTargetProperties(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	objects := omock.NewMockObjectTypeService(ctrl)
	models.EXPECT().GetObjectType(gomock.Any(), "kn", "main", "machines").Return(machines(), true, nil).AnyTimes()
	var asked []string
	objects.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
			asked = query.ObjectQueryInfo.Properties
			return interfaces.Objects{Datas: []map[string]any{{"machine_id": "MILL-02", "line": "L1"}}}, nil
		})
	action := toolAction(&cond.CondCfg{ObjectTypeID: "machines"},
		interfaces.Parameter{Name: "machine", ValueFrom: "property", Value: "machine_id"},
		interfaces.Parameter{Name: "line", ValueFrom: "property", Value: "line"},
		interfaces.Parameter{Name: "note", ValueFrom: "const", Value: "check"},
	)
	req := &interfaces.ActionExecutionRequest{KNID: "kn", Branch: "main", InstanceIdentities: []map[string]any{{"machine_id": "MILL-02"}}}
	instances, datas, err := (&Resolver{Models: models, Objects: objects}).Resolve(context.Background(), action, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 1 || datas[0]["machine_id"] != "MILL-02" || datas[0]["line"] != "L1" {
		t.Fatalf("instances=%#v datas=%#v", instances, datas)
	}
	if !slices.Contains(asked, "line") {
		t.Fatalf("the target query must read the properties the parameters take: %v", asked)
	}

	unknown := toolAction(&cond.CondCfg{ObjectTypeID: "machines"}, interfaces.Parameter{Name: "x", ValueFrom: "property", Value: "missing"})
	if _, _, err := (&Resolver{Models: models, Objects: objects}).Resolve(context.Background(), unknown, req); err == nil ||
		!strings.Contains(err.Error(), "unknown object property") {
		t.Fatalf("a property the condition's object type lacks must be refused: %v", err)
	}
}

func TestConditionClauses(t *testing.T) {
	if ConditionClauses(&cond.CondCfg{ObjectTypeID: "machines"}) != nil {
		t.Fatal("a condition that only names its object type has no clause")
	}
	clause := &cond.CondCfg{ObjectTypeID: "machines", Name: "line", Operation: "==", Value: "L1"}
	if ConditionClauses(clause) != clause {
		t.Fatal("a condition with a clause is kept")
	}
	if ConditionClauses(nil) != nil {
		t.Fatal("no condition, no clause")
	}
}

// A parameter that takes a logic property gets its computed value, not the parameters the object
// query placed for it; a failure to compute it fails the execution.
func TestTargetLogicPropertiesAreEvaluated(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	objects := omock.NewMockObjectTypeService(ctrl)
	object := machines()
	object.ObjectTypeWithKeyField.OTID = "machines"
	models.EXPECT().GetObjectType(gomock.Any(), "kn", "main", "machines").Return(object, true, nil).AnyTimes()
	objects.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
			// The logic property is returned for its value; only data properties must be read in
			// full, or the query refuses the request as one with a property it cannot read.
			if slices.Contains(query.RequiredFullProperties, "owner_no") || !slices.Contains(query.ObjectQueryInfo.Properties, "owner_no") {
				t.Fatalf("logic properties are returned, not required in full: %v / %v", query.RequiredFullProperties, query.ObjectQueryInfo.Properties)
			}
			return interfaces.Objects{Datas: []map[string]any{{
				"machine_id": "MILL-02", "owner_no": interfaces.CypherProperty{Parameters: map[string]any{"id": "MILL-02"}},
			}}}, nil
		}).Times(2)
	objects.EXPECT().EvaluateLogicProperties(gomock.Any(), "kn", "main", gomock.Any(), gomock.Any(), []string{"owner_no"}).DoAndReturn(
		func(_ context.Context, _, _ string, _ *interfaces.ObjectType, data map[string]any, _ []string) error {
			data["owner_no"] = "E1024"
			return nil
		})
	action := toolAction(&cond.CondCfg{ObjectTypeID: "machines"}, interfaces.Parameter{Name: "owner", ValueFrom: "property", Value: "owner_no"})
	req := &interfaces.ActionExecutionRequest{KNID: "kn", Branch: "main", InstanceIdentities: []map[string]any{{"machine_id": "MILL-02"}}}
	resolver := &Resolver{Models: models, Objects: objects}
	_, datas, err := resolver.Resolve(context.Background(), action, req)
	if err != nil {
		t.Fatal(err)
	}
	if datas[0]["owner_no"] != "E1024" {
		t.Fatalf("the parameter must take the computed value: %#v", datas[0])
	}

	failure := errors.New("the Cypher query failed")
	objects.EXPECT().EvaluateLogicProperties(gomock.Any(), "kn", "main", gomock.Any(), gomock.Any(), []string{"owner_no"}).Return(failure)
	if _, _, err := resolver.Resolve(context.Background(), action, req); !errors.Is(err, failure) {
		t.Fatalf("a logic property that cannot be computed fails the execution: %v", err)
	}
}
