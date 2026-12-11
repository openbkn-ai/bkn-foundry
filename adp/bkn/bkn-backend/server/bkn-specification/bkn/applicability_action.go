// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"fmt"
	"strings"
)

// An action type that modifies or deletes objects, or a tool action type on an object type, may
// take the objects it applies to from a read-only Cypher query, or from a Cypher function of the
// network, instead of its Trigger Condition (SPECIFICATION.md §8.9, from 2.1):
// operation_config.targets holds the query or the function. An execution still names its targets,
// and each must be among the objects the query or the function returns.

// ApplicabilityTargets are the Cypher query or the function that give the objects an action type
// other than a recognition action applies to, or nil.
func (at *BknActionType) ApplicabilityTargets() *ActionEventTargets {
	if at == nil || at.OperationConfig == nil || at.IsRecognitionAction() {
		return nil
	}
	return at.OperationConfig.Targets
}

// HasApplicabilityTargets reports whether an action type of the network takes the objects it
// applies to from a Cypher query or a function, which only a 2.1 or later package holds.
func HasApplicabilityTargets(doc *BknNetwork) bool {
	for _, at := range doc.ActionTypes {
		if at.ApplicabilityTargets() != nil {
			return true
		}
	}
	return false
}

// checkApplicabilityTargets checks the targets of an action type that is not a recognition
// action: a Cypher query or a function, on an operation that acts on existing objects, in place of
// its Trigger Condition.
func checkApplicabilityTargets(at *BknActionType) error {
	cfg := at.OperationConfig
	targets := cfg.Targets
	if targets.Metric != nil || (targets.Cypher == nil) == (targets.Function == nil) {
		return fmt.Errorf("operation_config.targets of an action type that is not a recognition action holds either cypher or function: what returns the objects it applies to")
	}
	kind := strings.ToLower(strings.TrimSpace(at.ActionIntent))
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(at.ActionType))
	}
	switch {
	case cfg.Type == "object" && (kind == "modify" || kind == "delete"):
		if at.TriggerCondition != nil {
			return fmt.Errorf("an action type whose operation_config.targets give the objects it applies to has no Trigger Condition")
		}
	case cfg.Type == "tool":
		if !at.TriggerCondition.OnlyNamesObjectType() {
			return fmt.Errorf("a tool action type with operation_config.targets names the object type it acts on in a Trigger Condition without clauses")
		}
	default:
		return fmt.Errorf("operation_config.targets apply to object operations that modify or delete, and to tool operations on an object type")
	}
	if cypher := targets.Cypher; cypher != nil {
		query := strings.TrimSpace(cypher.Query)
		if query == "" {
			return fmt.Errorf("targets.cypher.query is required")
		}
		if len(query) > recognitionQueryMax {
			return fmt.Errorf("targets.cypher.query exceeds %d bytes", recognitionQueryMax)
		}
		return checkApplicabilityParameters(at, "targets.cypher", cypher.Parameters)
	}
	function := targets.Function
	if strings.TrimSpace(function.BoxID) == "" || strings.TrimSpace(function.ToolID) == "" {
		return fmt.Errorf("targets.function requires box_id and tool_id")
	}
	return checkApplicabilityParameters(at, "targets.function", function.Parameters)
}

// checkApplicabilityParameters allows the parameters of an applicability query or function a
// constant, or an input of the action type that the caller gives.
func checkApplicabilityParameters(at *BknActionType, path string, parameters map[string]ActionTargetParameter) error {
	if len(parameters) > recognitionParametersMax {
		return fmt.Errorf("%s takes at most %d parameters", path, recognitionParametersMax)
	}
	inputs := make(map[string]bool, len(at.Parameters))
	for _, parameter := range at.Parameters {
		if strings.EqualFold(strings.TrimSpace(parameter.ValueFrom), "input") {
			inputs[parameter.Name] = true
		}
	}
	for name, parameter := range parameters {
		if !targetParameterName.MatchString(name) {
			return fmt.Errorf("%s parameter name %q must be letters, digits and _", path, name)
		}
		switch parameter.ValueFrom {
		case "const":
			if parameter.Value == nil {
				return fmt.Errorf("%s parameter %q has no value", path, name)
			}
		case "input":
			input, ok := parameter.Value.(string)
			if !ok || !inputs[input] {
				return fmt.Errorf("%s parameter %q takes the name of an input of the action type, not %v", path, name, parameter.Value)
			}
		default:
			return fmt.Errorf("%s parameter %q takes value_from const or input, not %q", path, name, parameter.ValueFrom)
		}
	}
	return nil
}
