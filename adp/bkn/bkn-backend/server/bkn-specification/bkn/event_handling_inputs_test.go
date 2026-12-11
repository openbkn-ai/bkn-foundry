// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// handlingNetwork is a network whose event class scrap_alert, about machines, handles its events
// with the action type given.
func handlingNetwork(at *BknActionType, parameters map[string]EventHandlingParameter) *BknNetwork {
	machines := &BknObjectType{
		BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{Type: "object_type", ID: "machines", Name: "machines"},
		DataProperties:           []*DataProperty{{Name: "machine_id"}, {Name: "line"}},
		LogicProperties: []*LogicProperty{
			{Name: "owner_no", Type: "cypher", Parameters: []Parameter{{Name: "id", ValueFrom: "property", Value: "machine_id"}}},
			{Name: "scrap_in_days", Type: "cypher", Parameters: []Parameter{{Name: "days", ValueFrom: "input"}}},
		},
	}
	class := &BknObjectType{
		BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{Type: "object_type", ID: "scrap_alert", Name: "scrap_alert", Kinds: []string{ObjectTypeKindEvent}},
		Event: &ObjectTypeEvent{Source: EventSourceRule, Subject: "machines", Handlings: []EventHandling{
			{ActionTypeID: at.ID, Mode: EventHandlingAuto, Parameters: parameters},
		}},
	}
	return &BknNetwork{ObjectTypes: []*BknObjectType{machines, class}, ActionTypes: []*BknActionType{at}}
}

func ticketTool(condition *ActionCondCfg) *BknActionType {
	return &BknActionType{
		BknActionTypeFrontmatter: BknActionTypeFrontmatter{Type: "action_type", ID: "create_ticket", Name: "create_ticket"},
		OperationConfig:          &ActionOperationConfig{Type: "tool"},
		TriggerCondition:         condition,
		ActionSource:             &ActionSource{Type: "tool", BoxID: "box", ToolID: "tool"},
		Parameters: []Parameter{
			{Name: "machine", ValueFrom: "property", Value: "machine_id"},
			{Name: "event", ValueFrom: "input"},
		},
	}
}

func handlingErrors(doc *BknNetwork) []string {
	result := &ValidationResult{}
	validateEventHandlingActions(result, doc)
	var messages []string
	for _, e := range result.Errors {
		messages = append(messages, e.Message)
	}
	return messages
}

func TestToolActionWithConditionHandlesEvents(t *testing.T) {
	given := map[string]EventHandlingParameter{"event": {ValueFrom: EventHandlingFromEvent, Value: "id"}}
	onMachines := ticketTool(&ActionCondCfg{ObjectTypeID: "machines"})
	assert.Equal(t, "machines", onMachines.ActsOn())
	assert.Empty(t, handlingErrors(handlingNetwork(onMachines, given)))

	unconditioned := ticketTool(nil)
	assert.Empty(t, unconditioned.ActsOn())
	errs := handlingErrors(handlingNetwork(unconditioned, given))
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0], "acts on no object type")
	}

	elsewhere := ticketTool(&ActionCondCfg{ObjectTypeID: "lines"})
	errs = handlingErrors(handlingNetwork(elsewhere, given))
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0], `acts on "lines"`)
	}
}

// A bound input takes a logic property that asks its caller for nothing; one that asks for an
// input is refused, since nobody gives it when an event is handled.
func TestHandlingTakesLogicPropertiesWithoutInput(t *testing.T) {
	at := ticketTool(&ActionCondCfg{ObjectTypeID: "machines"})
	owner := map[string]EventHandlingParameter{"event": {ValueFrom: EventHandlingFromProperty, Value: "owner_no"}}
	assert.Empty(t, handlingErrors(handlingNetwork(at, owner)))
	scrap := map[string]EventHandlingParameter{"event": {ValueFrom: EventHandlingFromProperty, Value: "scrap_in_days"}}
	errs := handlingErrors(handlingNetwork(at, scrap))
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0], `takes property "scrap_in_days"`)
	}
	assert.ElementsMatch(t, []string{"machine_id", "line", "owner_no"}, HandlingPropertyNames(handlingNetwork(at, owner).ObjectTypes[0]))
}

func TestEventValueNames(t *testing.T) {
	for _, name := range []string{"id", "title", "severity", "occurred_at", "object_key", "object_name", "attributes.value", "attributes.scrap rate"} {
		assert.Empty(t, EventValueProblem(name), name)
	}
	assert.Contains(t, EventValueProblem("detail"), "not a field of an event")
	assert.Contains(t, EventValueProblem("attributes."), "names no attribute")

	assert.Empty(t, HandlingParameterProblem(map[string]EventHandlingParameter{"note": {ValueFrom: EventHandlingFromEvent, Value: "attributes.threshold"}}))
	assert.Contains(t, HandlingParameterProblem(map[string]EventHandlingParameter{"note": {ValueFrom: EventHandlingFromEvent, Value: "detail"}}),
		"input note takes \"detail\"")
	assert.Contains(t, HandlingParameterProblem(map[string]EventHandlingParameter{"note": {ValueFrom: EventHandlingFromEvent}}),
		"needs the name of the event field")
	assert.Contains(t, HandlingParameterProblem(map[string]EventHandlingParameter{"note": {ValueFrom: "agent", Value: "x"}}),
		"must be const, property or event")

	assert.Equal(t, "threshold", EventAttributeKey(EventHandlingParameter{ValueFrom: EventHandlingFromEvent, Value: "attributes.threshold"}))
	assert.Empty(t, EventAttributeKey(EventHandlingParameter{ValueFrom: EventHandlingFromEvent, Value: "id"}))
	assert.Empty(t, EventAttributeKey(EventHandlingParameter{ValueFrom: EventHandlingFromConst, Value: "attributes.threshold"}))

	trimmed := TrimHandlingParameters(map[string]EventHandlingParameter{" note ": {ValueFrom: " event ", Value: " attributes.value "}})
	assert.Equal(t, EventHandlingParameter{ValueFrom: EventHandlingFromEvent, Value: "attributes.value"}, trimmed["note"])
}

// A tool action type binds no object type: with a trigger condition that names one, even with no
// clause, its parameters take the object's properties.
func TestToolActionTypeDeepValidation(t *testing.T) {
	codes := func(at *BknActionType) []string {
		result := &ValidationResult{}
		validateActionTypeDeep(result, "action_type:create_ticket", at)
		var messages []string
		for _, e := range result.Errors {
			messages = append(messages, e.Message)
		}
		return messages
	}
	assert.Empty(t, codes(ticketTool(&ActionCondCfg{ObjectTypeID: "machines"})))
	assert.Empty(t, codes(ticketTool(&ActionCondCfg{ObjectTypeID: "machines", Field: "line", Operation: "==", Value: "L1"})))
	errs := codes(ticketTool(nil))
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0], "value_from property needs an object type")
	}
	errs = codes(ticketTool(&ActionCondCfg{Field: "line", Operation: "==", Value: "L1"}))
	assert.Contains(t, errs, "when bound object is empty, the trigger condition must name the object type it applies to (object_type_id)")

	// A bound action's condition needs a clause, as importing it does.
	bound := ticketTool(&ActionCondCfg{ObjectTypeID: "machines"})
	bound.BoundObject = "machines"
	assert.Contains(t, codes(bound), "operation must not be empty")
}

// An input of a class whose rule is a metric anomaly takes only an attribute the rule records;
// what other rules record is known when they run.
func TestMetricRuleClassTakesOnlyRecordedAttributes(t *testing.T) {
	recognition := func(targets *ActionEventTargets) *BknActionType {
		return &BknActionType{
			BknActionTypeFrontmatter: BknActionTypeFrontmatter{Type: "action_type", ID: "find_scrap", Name: "find_scrap"},
			OperationConfig:          &ActionOperationConfig{Type: ActionOperationEvent, EventClass: "scrap_alert", Targets: targets},
		}
	}
	network := func(targets *ActionEventTargets, attribute string) *BknNetwork {
		doc := handlingNetwork(ticketTool(&ActionCondCfg{ObjectTypeID: "machines"}),
			map[string]EventHandlingParameter{"event": {ValueFrom: EventHandlingFromEvent, Value: "attributes." + attribute}})
		doc.ActionTypes = append(doc.ActionTypes, recognition(targets))
		return doc
	}
	metric := &ActionEventTargets{Metric: &ActionMetricTargets{MetricID: "scrap_rate", Version: 1, Operator: ">", Value: 0.3}}
	assert.Empty(t, handlingErrors(network(metric, "threshold")))
	errs := handlingErrors(network(metric, "line"))
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0], `takes attribute "line", which the rule of the class does not record`)
	}
	cypher := &ActionEventTargets{Cypher: &ActionCypherTargets{}}
	assert.Empty(t, handlingErrors(network(cypher, "line")))
}

func TestEventAttributeRefusal(t *testing.T) {
	use := EventActionUse{Field: "handlings[0]", Parameters: map[string]EventHandlingParameter{
		"rate":  {ValueFrom: EventHandlingFromEvent, Value: "attributes.value"},
		"event": {ValueFrom: EventHandlingFromEvent, Value: "id"},
	}}
	assert.Empty(t, EventAttributeRefusal(use, MetricEventAttributes))
	use.Parameters["line"] = EventHandlingParameter{ValueFrom: EventHandlingFromEvent, Value: "attributes.line"}
	assert.Contains(t, EventAttributeRefusal(use, MetricEventAttributes), `input "line" takes attribute "line"`)
}
