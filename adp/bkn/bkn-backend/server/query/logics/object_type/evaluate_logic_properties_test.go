// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"net/http"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// An action reads a logic property of its target: the statement runs with the target's values, and
// the computed value replaces the parameters the object query placed.
func TestEvaluateLogicPropertiesComputesPlacedProperties(t *testing.T) {
	service, omAccess, _ := newCypherLogicService(t, fullPropertyAccessStub{})
	object := cypherLogicObjectType()
	omAccess.EXPECT().RunCypher(gomock.Any(), "kn1", "main", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, request *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
			if request.Parameters["id"] != "123" || request.Parameters["region"] != "north" {
				t.Fatalf("the statement must bind the target's values: %#v", request.Parameters)
			}
			return &interfaces.CypherQueryResult{Columns: []interfaces.CypherColumn{{Name: "c"}}, Entries: []map[string]any{{"c": 7}}}, nil
		})
	data := map[string]any{"id": "123", "logic_prop1": interfaces.CypherProperty{Parameters: map[string]any{"id": "123", "region": "north"}}}
	if err := service.EvaluateLogicProperties(context.Background(), "kn1", "main", &object, data, []string{"logic_prop1"}); err != nil {
		t.Fatal(err)
	}
	if data["logic_prop1"] != 7 {
		t.Fatalf("logic_prop1 = %#v, want the computed value", data["logic_prop1"])
	}
}

// A logic property the query did not place, because the caller cannot read what it is computed
// from, fails rather than passing nothing to the action: as a property unavailable to the caller
// (400), not as a fault of the service.
func TestEvaluateLogicPropertiesRefusesAnUnplacedProperty(t *testing.T) {
	service, _, _ := newCypherLogicService(t, fullPropertyAccessStub{})
	object := cypherLogicObjectType()
	err := service.EvaluateLogicProperties(context.Background(), "kn1", "main", &object, map[string]any{"id": "123"}, []string{"logic_prop1"})
	refused := httpErrorOf(t, err)
	if refused.HTTPCode != http.StatusBadRequest || refused.Metadata["reason"] != "property_unavailable" {
		t.Fatalf("err = %v", err)
	}
}

// Nobody gives the input of a logic property an action reads: one that asks for an input without a
// default fails, naming the input.
func TestEvaluateLogicPropertiesNeedsNoCallerInput(t *testing.T) {
	service, _, _ := newCypherLogicService(t, fullPropertyAccessStub{})
	object := cypherLogicObjectType()
	data := map[string]any{"logic_prop1": interfaces.CypherProperty{
		Parameters: map[string]any{"id": "123"}, Inputs: []interfaces.Parameter{{Name: "days", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT}},
	}}
	err := service.EvaluateLogicProperties(context.Background(), "kn1", "main", &object, data, []string{"logic_prop1"})
	if httpErrorOf(t, err).HTTPCode != http.StatusBadRequest {
		t.Fatalf("err = %v", err)
	}
}
