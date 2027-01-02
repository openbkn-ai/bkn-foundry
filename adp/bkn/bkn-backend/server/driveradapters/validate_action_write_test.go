// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func confirmOrder(statement string, parameters ...interfaces.Parameter) *interfaces.ActionType {
	return &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
		ATID: "confirm", ATName: "Confirm", ActionType: interfaces.ACTION_TYPE_MODIFY, ObjectTypeID: "purchase_order",
		OperationConfig: &interfaces.ActionOperationConfig{Type: interfaces.ActionOperationObject},
		ActionSource:    interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_CYPHER, Statement: statement},
		Parameters:      parameters,
	}}
}

func detailOf(err error) string {
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) {
		return fmt.Sprint(httpErr.ErrorDetails)
	}
	return ""
}

// What a statement writes is read from it, whatever the caller sent: it decides which data the
// network may write.
func TestValidateActionTypeFillsInStatementImpacts(t *testing.T) {
	at := confirmOrder("MATCH (p:purchase_order {po_no: $po_no})-[:has_line]->(l:purchase_line)\nSET p.status = 'open', p.note = $note, l.status = 'open'",
		interfaces.Parameter{Name: "po_no", Type: "string", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "po_no"},
		interfaces.Parameter{Name: "note", Type: "string", ValueFrom: interfaces.VALUE_FROM_INPUT})
	at.Affect = &interfaces.ActionAffect{ObjectTypeID: "supplier"}
	at.ImpactContracts = []interfaces.ImpactContractItem{{ObjectTypeID: "invoice", ExpectedOperation: interfaces.ACTION_TYPE_DELETE}}
	if err := ValidateActionType(t.Context(), at, true); err != nil {
		t.Fatal(detailOf(err))
	}
	want := []interfaces.ImpactContractItem{
		{ObjectTypeID: "purchase_order", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY, AffectedFields: []string{"status", "note"}},
		{ObjectTypeID: "purchase_line", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY, AffectedFields: []string{"status"}},
	}
	if at.Affect != nil || !reflect.DeepEqual(at.ImpactContracts, want) {
		t.Fatalf("affect %+v, impacts %+v", at.Affect, at.ImpactContracts)
	}
}

// A wrong statement is refused when the action is saved, strict or not: nothing else would notice
// before somebody runs it.
func TestValidateActionTypeRefusesWrongStatements(t *testing.T) {
	key := interfaces.Parameter{Name: "po_no", Type: "string", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "po_no"}
	quantity := interfaces.Parameter{Name: "quantity", Type: "integer", ValueFrom: interfaces.VALUE_FROM_INPUT}
	for name, tc := range map[string]struct {
		statement  string
		parameters []interfaces.Parameter
		want       string
	}{
		"syntax":               {"MATCH (p:purchase_order {po_no: $po_no}) SET p.status", []interfaces.Parameter{key}, "action_source.statement: "},
		"a query":              {"MATCH (p:purchase_order {po_no: $po_no}) RETURN p.status", []interfaces.Parameter{key}, "add SET, CREATE or DELETE"},
		"undeclared parameter": {"MATCH (p:purchase_order {po_no: $po_no}) SET p.quantity = $quantity", []interfaces.Parameter{key}, "uses $quantity"},
		"unused parameter":     {"MATCH (p:purchase_order {po_no: $po_no}) SET p.status = 'open'", []interfaces.Parameter{key, quantity}, `parameter "quantity" is not used`},
		"optional input in a calculation": {"MATCH (p:purchase_order {po_no: $po_no}) SET p.quantity = p.quantity + $quantity",
			[]interfaces.Parameter{key, quantity}, `parameter "quantity" must be required`},
	} {
		for _, strict := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/strict=%v", name, strict), func(t *testing.T) {
				err := ValidateActionType(t.Context(), confirmOrder(tc.statement, tc.parameters...), strict)
				if detail := detailOf(err); !strings.Contains(detail, tc.want) {
					t.Fatalf("got %v: %s, want %q", err, detail, tc.want)
				}
			})
		}
	}
	quantity.Required = true
	at := confirmOrder("MATCH (p:purchase_order {po_no: $po_no}) SET p.quantity = p.quantity + $quantity", key, quantity)
	if err := ValidateActionType(t.Context(), at, true); err != nil {
		t.Fatal(detailOf(err))
	}
}

// The platform refuses changes to object types a function did not declare, so the declaration
// cannot be missing.
func TestValidateActionTypeRequiresTheImpactsOfAFunctionReturningChanges(t *testing.T) {
	at := confirmOrder("")
	at.ActionSource = interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_TOOL, BoxID: "b1", ToolID: "t1", ApplyEdits: true}
	if detail := detailOf(ValidateActionType(t.Context(), at, false)); !strings.Contains(detail, "requires impact_contracts") {
		t.Fatalf("got %q", detail)
	}
	at.ImpactContracts = []interfaces.ImpactContractItem{{ObjectTypeID: "purchase_line", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY}}
	if err := ValidateActionType(t.Context(), at, true); err != nil {
		t.Fatal(detailOf(err))
	}
	if got := at.WrittenObjectTypes(); !reflect.DeepEqual(got, []string{"purchase_line"}) {
		t.Fatalf("written object types %v", got)
	}
}
