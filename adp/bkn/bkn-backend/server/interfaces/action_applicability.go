// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"fmt"
	"strings"
)

// An action that modifies or deletes objects, or a tool action on an object type, may take the
// objects it applies to from a read-only Cypher query, or from a Cypher function of the network,
// instead of a condition: its operation_config.targets holds the query or the function. An
// execution still names its targets; each must be among the objects the query or the function
// returns when it runs, once, for that execution.

// ApplicabilityTargetsOf is the Cypher query or the function that gives the objects an action
// other than a record-event action applies to, or nil.
func ApplicabilityTargetsOf(at *ActionType) *ActionEventTargets {
	if at == nil || at.OperationConfig == nil || at.OperationConfig.Type == ActionOperationEvent {
		return nil
	}
	return at.OperationConfig.Targets
}

// validateApplicabilityTargets checks the targets of an action that is not a record-event action:
// a Cypher query or a function, on an operation that acts on existing objects, in place of the
// condition. inputs names the action's parameters, true for those the caller gives.
func validateApplicabilityTargets(at *ActionType, inputs map[string]bool) error {
	cfg := at.OperationConfig
	targets := cfg.Targets
	if targets.Metric != nil || (targets.Cypher == nil) == (targets.Function == nil) {
		return fmt.Errorf("operation_config.targets of an action that is not a record-event action holds either cypher or function: what returns the objects it applies to")
	}
	switch {
	case cfg.Type == ActionOperationObject && (at.ActionType == ACTION_TYPE_MODIFY || at.ActionType == ACTION_TYPE_DELETE):
		if at.Condition != nil {
			return fmt.Errorf("an action whose operation_config.targets give the objects it applies to has no condition")
		}
	case cfg.Type == ActionOperationTool:
		if at.Condition == nil || !at.Condition.OnlyNamesObjectType() {
			return fmt.Errorf("a tool operation with operation_config.targets names the object type it acts on in a condition without clauses")
		}
	default:
		return fmt.Errorf("operation_config.targets apply to object operations that modify or delete, and to tool operations on an object type")
	}
	if cypher := targets.Cypher; cypher != nil {
		query := strings.TrimSpace(cypher.Query)
		if query == "" {
			return fmt.Errorf("targets.cypher.query is required")
		}
		if len(query) > actionCypherQueryMax {
			return fmt.Errorf("targets.cypher.query exceeds %d bytes", actionCypherQueryMax)
		}
		return validateApplicabilityParameters("targets.cypher", cypher.Parameters, inputs)
	}
	function := targets.Function
	if strings.TrimSpace(function.BoxID) == "" || strings.TrimSpace(function.ToolID) == "" {
		return fmt.Errorf("targets.function requires box_id and tool_id")
	}
	return validateApplicabilityParameters("targets.function", function.Parameters, inputs)
}

// validateApplicabilityParameters allows the parameters of an applicability query or function a
// constant, or an input of the action that the caller gives.
func validateApplicabilityParameters(path string, parameters map[string]ActionTargetParameter, inputs map[string]bool) error {
	if len(parameters) > actionCypherParameterMax {
		return fmt.Errorf("%s takes at most %d parameters", path, actionCypherParameterMax)
	}
	for name, parameter := range parameters {
		if !targetParameterName.MatchString(name) {
			return fmt.Errorf("target parameter name %q must be letters, digits and _", name)
		}
		switch parameter.ValueFrom {
		case "const":
			if parameter.Value == nil {
				return fmt.Errorf("%s parameter %q has no value", path, name)
			}
		case "input":
			input, ok := parameter.Value.(string)
			if !ok || input == "" {
				return fmt.Errorf("%s parameter %q takes the name of an input of the action", path, name)
			}
			if !inputs[input] {
				return fmt.Errorf("%s parameter %q references unknown dynamic parameter %q", path, name, input)
			}
		default:
			return fmt.Errorf("%s parameter %q takes value_from const or input, not %q", path, name, parameter.ValueFrom)
		}
	}
	return nil
}
