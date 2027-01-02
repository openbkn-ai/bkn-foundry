// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import "fmt"

const (
	// ACTION_SOURCE_TYPE_ASSIGNMENT is a property assignment: the platform writes the object
	// itself. Each parameter names a property and says where its value comes from.
	ACTION_SOURCE_TYPE_ASSIGNMENT = "assignment"

	// Value sources only the platform's own writing fills in: the time of the execution, and the
	// ID of the person who runs it. Neither takes a value.
	ActionValueCurrentTime = "current_time"
	ActionValueCurrentUser = "current_user"
)

// IsAssignment reports whether the platform writes the object by property assignment.
func (at *ActionType) IsAssignment() bool {
	return at.ActionSource.Type == ACTION_SOURCE_TYPE_ASSIGNMENT
}

// AssignmentImpacts is what a property assignment changes. It follows from the definition, so
// the server fills it in and a caller does not have to repeat it.
func AssignmentImpacts(at *ActionType) []ImpactContractItem {
	impact := ImpactContractItem{ObjectTypeID: at.ObjectTypeID, ExpectedOperation: at.ActionType}
	for _, parameter := range at.Parameters {
		impact.AffectedFields = append(impact.AffectedFields, parameter.Name)
	}
	return []ImpactContractItem{impact}
}

// validateAssignment checks what can be told without the object type. Whether the properties
// exist, their types match and a new object is complete is checked against the object type.
func validateAssignment(at *ActionType) error {
	if at.ActionSource != (ActionSource{Type: ACTION_SOURCE_TYPE_ASSIGNMENT}) {
		return fmt.Errorf("a property assignment calls no tool: leave box_id, tool_id, mcp_id and tool_name empty")
	}
	if at.OperationConfig.Type != ActionOperationObject {
		return fmt.Errorf("a property assignment writes one object: operation_config.type must be object")
	}
	if at.ActionType == ACTION_TYPE_DELETE {
		if len(at.Parameters) > 0 {
			return fmt.Errorf("a property assignment that deletes objects takes no parameters")
		}
		return nil
	}
	if len(at.Parameters) == 0 {
		return fmt.Errorf("a property assignment requires at least one parameter: each names a property to write")
	}
	return validateWrittenParameters(at)
}
