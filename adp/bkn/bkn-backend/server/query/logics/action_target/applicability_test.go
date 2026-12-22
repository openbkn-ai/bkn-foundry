// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package action_target

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"go.uber.org/mock/gomock"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// overdueFunction returns the purchase orders overdue by the days given, in the region the caller
// gives.
func overdueFunction() *interfaces.ActionEventTargets {
	return &interfaces.ActionEventTargets{Function: &interfaces.ActionFunctionTargets{
		BoxID: "box", ToolID: "overdue_orders",
		Parameters: map[string]interfaces.ActionTargetParameter{
			"days":   {ValueFrom: "const", Value: json.Number("3")},
			"region": {ValueFrom: "input", Value: "region"},
		},
	}}
}

func closeOrder() *interfaces.ActionType {
	return &interfaces.ActionType{
		ATID: "close_order", ActionType: "modify", ObjectTypeID: "purchase_order",
		OperationConfig: &interfaces.ActionOperationConfig{Type: "object", Targets: overdueFunction()},
		Parameters:      []interfaces.Parameter{{Name: "region", ValueFrom: "input", Type: "string"}},
	}
}

func notifyOwner() *interfaces.ActionType {
	return &interfaces.ActionType{
		ATID:            "notify_owner",
		OperationConfig: &interfaces.ActionOperationConfig{Type: "tool", Targets: overdueFunction()},
		Condition:       &cond.CondCfg{ObjectTypeID: "purchase_order"},
		ActionSource:    interfaces.ActionSource{Type: "tool", BoxID: "notify", ToolID: "send"},
		Parameters: []interfaces.Parameter{
			{Name: "region", ValueFrom: "input", Type: "string"},
			{Name: "order", ValueFrom: "property", Value: "po_name"},
		},
	}
}

// overdueTable is what the function returns: the orders 1 and 2, cut at its limit when limited.
func overdueTable(t *testing.T, tools *omock.MockAgentOperatorAccess, region string, limited bool) {
	t.Helper()
	tools.EXPECT().ExecuteTool(gomock.Any(), "box", "overdue_orders", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, request interfaces.ToolExecutionRequest) (any, error) {
			if request.Body["region"] != region || request.Body["days"] != json.Number("3") {
				t.Errorf("arguments = %v", request.Body)
			}
			return map[string]any{
				"columns": []any{"key", "name"},
				"entries": []any{map[string]any{"key": "1", "name": "PO 1"}, map[string]any{"key": 2, "name": "PO 2"}},
				"limited": limited,
			}, nil
		}).Times(1)
}

func newApplicabilityResolver(t *testing.T) (*Resolver, *omock.MockObjectTypeService, *omock.MockAgentOperatorAccess) {
	t.Helper()
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	objects := omock.NewMockObjectTypeService(ctrl)
	tools := omock.NewMockAgentOperatorAccess(ctrl)
	models.EXPECT().GetObjectType(gomock.Any(), "kn", "main", "purchase_order").Return(purchaseOrder, true, nil).AnyTimes()
	objects.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
			id := query.ObjectQueryInfo.InstanceIdentity[0]["po_id"]
			data := order(0, "")
			data["po_id"] = id
			data[interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY] = map[string]any{"po_id": id}
			return interfaces.Objects{Datas: []map[string]any{data}}, nil
		}).AnyTimes()
	return &Resolver{Models: models, Objects: objects, Tools: tools}, objects, tools
}

func applicabilityRequest(ids ...any) *interfaces.ActionExecutionRequest {
	req := &interfaces.ActionExecutionRequest{KNID: "kn", Branch: "main", DynamicParams: map[string]any{"region": "east"}}
	for _, id := range ids {
		req.InstanceIdentities = append(req.InstanceIdentities, map[string]any{"po_id": id})
	}
	return req
}

func TestApplicabilityFunctionAdmitsTheTargetsItReturns(t *testing.T) {
	for _, action := range []*interfaces.ActionType{closeOrder(), notifyOwner()} {
		t.Run(action.ATID, func(t *testing.T) {
			resolver, _, tools := newApplicabilityResolver(t)
			overdueTable(t, tools, "east", false)
			instances, _, err := resolver.Resolve(context.Background(), action,
				applicabilityRequest(json.Number("1"), json.Number("2")))
			if err != nil {
				t.Fatal(err)
			}
			if len(instances) != 2 {
				t.Fatalf("instances = %+v", instances)
			}
		})
	}
}

func TestApplicabilityFunctionRefusesATargetItDoesNotReturn(t *testing.T) {
	for _, action := range []*interfaces.ActionType{closeOrder(), notifyOwner()} {
		t.Run(action.ATID, func(t *testing.T) {
			resolver, _, tools := newApplicabilityResolver(t)
			overdueTable(t, tools, "east", false)
			_, _, err := resolver.Resolve(context.Background(), action, applicabilityRequest(json.Number("1"), json.Number("3")))
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				!strings.Contains(err.Error(), "target 3 is not among the objects the applicability function overdue_orders returns") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestACutApplicabilityResultCannotRefuseATargetItLacks(t *testing.T) {
	resolver, _, tools := newApplicabilityResolver(t)
	overdueTable(t, tools, "east", true)
	_, _, err := resolver.Resolve(context.Background(), closeOrder(), applicabilityRequest(json.Number("3")))
	if err == nil || !strings.Contains(err.Error(), "cut result without target 3") {
		t.Fatalf("err = %v", err)
	}

	resolver, _, tools = newApplicabilityResolver(t)
	overdueTable(t, tools, "east", true)
	if _, _, err := resolver.Resolve(context.Background(), closeOrder(), applicabilityRequest(json.Number("2"))); err != nil {
		t.Fatalf("a target the cut result has applies: %v", err)
	}
}

func TestApplicabilityFunctionInputs(t *testing.T) {
	resolver, _, _ := newApplicabilityResolver(t)
	req := applicabilityRequest(json.Number("1"))
	req.DynamicParams = nil
	if _, _, err := resolver.Resolve(context.Background(), closeOrder(), req); err == nil ||
		!strings.Contains(err.Error(), "which has no value") {
		t.Fatalf("a missing input is refused before the function is called: %v", err)
	}

	// An event handling that binds the input to a constant gives the function that constant.
	resolver, _, tools := newApplicabilityResolver(t)
	overdueTable(t, tools, "west", false)
	bound := closeOrder()
	bound.Parameters[0] = interfaces.Parameter{Name: "region", ValueFrom: "const", Value: "west", Type: "string"}
	if _, _, err := resolver.Resolve(context.Background(), bound, req); err != nil {
		t.Fatal(err)
	}

	resolver, _, _ = newApplicabilityResolver(t)
	bound.Parameters[0] = interfaces.Parameter{Name: "region", ValueFrom: "property", Value: "status"}
	if _, _, err := resolver.Resolve(context.Background(), bound, req); err == nil ||
		!strings.Contains(err.Error(), "binds to a property of each object") {
		t.Fatalf("an input that differs from object to object cannot be given to one call: %v", err)
	}
}

func TestAFunctionThatCannotAnswerForNowIsUnavailable(t *testing.T) {
	resolver, _, tools := newApplicabilityResolver(t)
	tools.EXPECT().ExecuteTool(gomock.Any(), "box", "overdue_orders", gomock.Any()).
		Return(nil, interfaces.ErrDependencyUnavailable)
	_, _, err := resolver.Resolve(context.Background(), closeOrder(), applicabilityRequest(json.Number("1")))
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestApplicabilityDefinition(t *testing.T) {
	for _, action := range []*interfaces.ActionType{closeOrder(), notifyOwner(), withOverdueQuery(closeOrder()), withOverdueQuery(notifyOwner())} {
		if err := ValidateDefinition(action); err != nil {
			t.Fatalf("%s: %v", action.ATID, err)
		}
	}
	refused := map[string]func(*interfaces.ActionType){
		"a condition as well": func(a *interfaces.ActionType) {
			a.Condition = &cond.CondCfg{Name: "status", Operation: "==", Value: "open"}
		},
		"creation": func(a *interfaces.ActionType) { a.ActionType = "add" },
		"a Cypher query and a function": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets.Cypher = &interfaces.ActionCypherTargets{Query: "MATCH (o) RETURN o"}
		},
		"an empty Cypher query": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets = &interfaces.ActionEventTargets{Cypher: &interfaces.ActionCypherTargets{Query: " "}}
		},
		"a metric anomaly": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets = &interfaces.ActionEventTargets{Metric: &interfaces.ActionMetricTargets{MetricID: "late", Version: 1}}
		},
		"the check time": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets.Function.Parameters["days"] = interfaces.ActionTargetParameter{ValueFrom: "check_date"}
		},
		"an event class": func(a *interfaces.ActionType) { a.OperationConfig.EventClass = "po_overdue" },
	}
	for name, change := range refused {
		action := closeOrder()
		change(action)
		if err := ValidateDefinition(action); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// What saving refuses, a trial refuses too.
	bounds := map[string]func(*interfaces.ActionType){
		"exceeds 16384 bytes": func(a *interfaces.ActionType) {
			withOverdueQuery(a).OperationConfig.Targets.Cypher.Query = "MATCH (o) RETURN o // " + strings.Repeat("x", 16<<10)
		},
		"at most 32 parameters": func(a *interfaces.ActionType) {
			for index := range 31 {
				a.OperationConfig.Targets.Function.Parameters["p"+strconv.Itoa(index)] = interfaces.ActionTargetParameter{ValueFrom: "const", Value: 1}
			}
		},
		"must be letters, digits and _": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets.Function.Parameters["due-days"] = interfaces.ActionTargetParameter{ValueFrom: "const", Value: 3}
		},
		"not a parameter of the action": func(a *interfaces.ActionType) {
			a.OperationConfig.Targets.Function.Parameters["region"] = interfaces.ActionTargetParameter{ValueFrom: "input", Value: "zone"}
		},
	}
	for reason, change := range bounds {
		action := closeOrder()
		change(action)
		if err := ValidateDefinition(action); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", reason, err)
		}
	}
	atBound := closeOrder()
	for index := range 30 {
		atBound.OperationConfig.Targets.Function.Parameters["p"+strconv.Itoa(index)] = interfaces.ActionTargetParameter{ValueFrom: "const", Value: 1}
	}
	if err := ValidateDefinition(atBound); err != nil {
		t.Errorf("32 parameters: %v", err)
	}
	tool := notifyOwner()
	tool.Condition = &cond.CondCfg{ObjectTypeID: "purchase_order", Name: "status", Operation: "==", Value: "open"}
	if err := ValidateDefinition(tool); err == nil {
		t.Error("a tool action takes a condition or a function, not both")
	}
}

func TestTryApplicabilityByFunction(t *testing.T) {
	selector, m := newSelector(t, 100)
	overdueTable(t, m.tools, "east", false)
	selection, err := selector.TryApplicability(context.Background(), "kn", "main", closeOrder(), map[string]any{"region": "east"})
	if err != nil {
		t.Fatal(err)
	}
	trial := TrialResult(selection)
	if trial.Subject != "purchase_order" || trial.HitCount != 2 || trial.Hits[0].Key != "1" || trial.Hits[0].Name != "PO 1" {
		t.Fatalf("trial = %+v", trial)
	}
	if _, err := selector.TryApplicability(context.Background(), "kn", "main", closeOrder(), nil); err == nil ||
		!strings.Contains(err.Error(), "has no value") {
		t.Fatalf("an input without a value cannot be tried: %v", err)
	}
}

// A trial says what the ledger's limits would cut, and says nothing when they cut nothing.
func TestATrialSaysWhatTheLedgerWouldCut(t *testing.T) {
	clipped := interfaces.EventClipped{Attributes: []string{"c65"}, Values: []string{"note"}}
	selection := &Selection{Subject: &purchaseOrder, Clipped: clipped,
		Targets: []EventTarget{{EventHit: interfaces.EventHit{Key: "1", Name: "PO 1"}}}}
	encoded, err := json.Marshal(TrialResult(selection))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"clipped":{"attributes":["c65"],"values":["note"]}`) {
		t.Fatalf("trial = %s", encoded)
	}
	selection.Clipped = interfaces.EventClipped{}
	if encoded, _ = json.Marshal(TrialResult(selection)); strings.Contains(string(encoded), "clipped") {
		t.Fatalf("a trial nothing was cut from has no clipped: %s", encoded)
	}
}

func TestTryApplicabilityByCondition(t *testing.T) {
	selector, m := newSelector(t, 100)
	action := closeOrder()
	action.OperationConfig.Targets = nil
	action.Condition = &cond.CondCfg{Operation: "and", SubConds: []*cond.CondCfg{
		{Name: "status", Operation: "==", ValueFrom: "input", Value: "region"},
		{Name: "ship_time", Operation: ">", ValueFrom: "property", Value: "due_time"},
	}}
	var query *interfaces.ObjectQueryBaseOnObjectType
	m.objects.EXPECT().ScanObjectsByObjectTypeID(gomock.Any(), gomock.Any(), 100).DoAndReturn(
		func(_ context.Context, q *interfaces.ObjectQueryBaseOnObjectType, _ int) (interfaces.Objects, error) {
			query = q
			return interfaces.Objects{Datas: []map[string]any{order(1, "PO 1")}}, nil
		})
	selection, err := selector.TryApplicability(context.Background(), "kn", "main", action, map[string]any{"region": "east"})
	if err != nil {
		t.Fatal(err)
	}
	subs := query.ActualCondition.SubConds
	if subs[0].ValueFrom != "const" || subs[0].Value != "east" || subs[1].ValueFrom != cond.ValueFrom_Field {
		t.Fatalf("condition = %+v %+v", subs[0], subs[1])
	}
	if len(selection.Targets) != 1 || selection.Targets[0].Key != "1" {
		t.Fatalf("selection = %+v", selection)
	}
	if _, err := selector.TryApplicability(context.Background(), "kn", "main", action, nil); err == nil ||
		!strings.Contains(err.Error(), `give it a value`) {
		t.Fatalf("an input without a value cannot be tried: %v", err)
	}
}

func TestTryApplicabilityKeepsToActionsOnExistingObjects(t *testing.T) {
	selector, _ := newSelector(t, 100)
	create := closeOrder()
	create.ActionType, create.OperationConfig.Targets = "add", nil
	if _, err := selector.TryApplicability(context.Background(), "kn", "main", create, nil); err == nil {
		t.Fatal("a creation applies to no existing object")
	}
	if _, err := selector.TryApplicability(context.Background(), "kn", "main", eventAction(), nil); err == nil {
		t.Fatal("a record-event action is tried by its check")
	}
}

// overdueQueryText returns the overdue purchase orders of the region the caller gives.
const overdueQueryText = "MATCH (o:purchase_order) WHERE o.region = $region AND o.overdue_days >= $days RETURN o"

// withOverdueQuery is the action with the Cypher query in place of the function.
func withOverdueQuery(action *interfaces.ActionType) *interfaces.ActionType {
	action.OperationConfig.Targets = &interfaces.ActionEventTargets{Cypher: &interfaces.ActionCypherTargets{
		Query: overdueQueryText,
		Parameters: map[string]interfaces.ActionTargetParameter{
			"days":   {ValueFrom: "const", Value: json.Number("3")},
			"region": {ValueFrom: "input", Value: "region"},
		},
	}}
	return action
}

// overdueRows is what the query returns: the nodes of orders 1 and 2, cut at its limit when
// limited.
func overdueRows(t *testing.T, rules *omock.MockEventRuleAccess, region string, limited bool) {
	t.Helper()
	rules.EXPECT().QueryCypher(gomock.Any(), "kn", "main", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
			if query.Query != overdueQueryText || query.Parameters["region"] != region || query.Parameters["days"] != json.Number("3") {
				t.Errorf("query = %+v", query)
			}
			node := func(id string) map[string]any {
				return map[string]any{"kind": "object", "object_type_id": "purchase_order",
					"key": map[string]any{"po_id": map[string]any{"type": "integer", "value": id}}}
			}
			return &interfaces.CypherQueryResult{
				Columns:    []interfaces.CypherColumn{{Name: "o"}, {Name: "name"}},
				Entries:    []map[string]any{{"o": node("1"), "name": "PO 1"}, {"o": node("2"), "name": "PO 2"}},
				ValueTypes: map[string]*interfaces.CypherValueType{"o": {Kind: "object", ObjectTypeID: "purchase_order"}},
				Limited:    limited,
			}, nil
		}).Times(1)
}

func newCypherApplicabilityResolver(t *testing.T) (*Resolver, *omock.MockEventRuleAccess) {
	t.Helper()
	resolver, _, _ := newApplicabilityResolver(t)
	rules := omock.NewMockEventRuleAccess(gomock.NewController(t))
	resolver.Rules = rules
	return resolver, rules
}

func TestApplicabilityQueryAdmitsTheTargetsItReturns(t *testing.T) {
	for _, action := range []*interfaces.ActionType{withOverdueQuery(closeOrder()), withOverdueQuery(notifyOwner())} {
		t.Run(action.ATID, func(t *testing.T) {
			resolver, rules := newCypherApplicabilityResolver(t)
			overdueRows(t, rules, "east", false)
			instances, _, err := resolver.Resolve(context.Background(), action,
				applicabilityRequest(json.Number("1"), json.Number("2")))
			if err != nil {
				t.Fatal(err)
			}
			if len(instances) != 2 {
				t.Fatalf("instances = %+v", instances)
			}
		})
	}
}

func TestApplicabilityQueryRefusesATargetItDoesNotReturn(t *testing.T) {
	for _, limited := range []bool{false, true} {
		resolver, rules := newCypherApplicabilityResolver(t)
		overdueRows(t, rules, "east", limited)
		_, _, err := resolver.Resolve(context.Background(), withOverdueQuery(closeOrder()), applicabilityRequest(json.Number("3")))
		want := "target 3 is not among the objects the applicability query returns"
		if limited {
			want = "the applicability query returned a cut result without target 3"
		}
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest || !strings.Contains(err.Error(), want) {
			t.Fatalf("limited %v: err = %v", limited, err)
		}
	}
}

func TestApplicabilityQueryInputs(t *testing.T) {
	resolver, rules := newCypherApplicabilityResolver(t)
	action := withOverdueQuery(closeOrder())
	request := applicabilityRequest(json.Number("1"))
	request.DynamicParams = nil
	_, _, err := resolver.Resolve(context.Background(), action, request)
	if err == nil || !strings.Contains(err.Error(), "the applicability query takes input") || !strings.Contains(err.Error(), "which has no value") {
		t.Fatalf("err = %v", err)
	}
	// An input an event handling binds to a constant takes it.
	action.Parameters[0].ValueFrom, action.Parameters[0].Value = "const", "west"
	overdueRows(t, rules, "west", false)
	if _, _, err := resolver.Resolve(context.Background(), action, request); err != nil {
		t.Fatal(err)
	}
}

func TestAnApplicabilityQueryWithoutCypherIsUnavailable(t *testing.T) {
	resolver, _, _ := newApplicabilityResolver(t)
	_, _, err := resolver.Resolve(context.Background(), withOverdueQuery(closeOrder()), applicabilityRequest(json.Number("1")))
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestTryApplicabilityByQuery(t *testing.T) {
	selector, m := newSelector(t, 100)
	overdueRows(t, m.rules, "east", false)
	selection, err := selector.TryApplicability(context.Background(), "kn", "main", withOverdueQuery(closeOrder()), map[string]any{"region": "east"})
	if err != nil {
		t.Fatal(err)
	}
	trial := TrialResult(selection)
	if trial.Subject != "purchase_order" || trial.HitCount != 2 || trial.Hits[0].Key != "1" || trial.Hits[0].Name != "PO 1" {
		t.Fatalf("trial = %+v", trial)
	}
	if _, err := selector.TryApplicability(context.Background(), "kn", "main", withOverdueQuery(closeOrder()), nil); err == nil ||
		!strings.Contains(err.Error(), "has no value") {
		t.Fatalf("an input without a value cannot be tried: %v", err)
	}
}
