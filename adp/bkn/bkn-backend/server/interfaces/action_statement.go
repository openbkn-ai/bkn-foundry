// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// ACTION_SOURCE_TYPE_CYPHER is a Cypher statement the platform runs to write objects. Each
// parameter of the action is a $parameter of the statement.
const ACTION_SOURCE_TYPE_CYPHER = "cypher"

// maxActionStatementLength keeps a statement, in characters, within what the concept index takes as
// one value (32766 bytes).
const maxActionStatementLength = 10000

// IsCypher reports whether the action runs a Cypher statement.
func (at *ActionType) IsCypher() bool {
	return at.ActionSource.Type == ACTION_SOURCE_TYPE_CYPHER
}

// IsPlatformWrite reports whether the platform itself works out and writes the changes, by property
// assignment or by a Cypher statement. What such an action writes follows from its definition.
func (at *ActionType) IsPlatformWrite() bool {
	return at.IsAssignment() || at.IsCypher()
}

// AppliesEdits reports whether the action calls a function that returns the changes and the
// platform writes them.
func (at *ActionType) AppliesEdits() bool {
	return at.ActionSource.Type == ACTION_SOURCE_TYPE_TOOL && at.ActionSource.ApplyEdits
}

// WrittenObjectTypes are the object types the platform itself writes when the action runs, each
// once. A function that returns changes may write only those its impact contracts name. Any other
// action that calls a tool writes none: the tool uses its own access.
func (at *ActionType) WrittenObjectTypes() []string {
	var written []string
	add := func(id string) {
		if id != "" && !slices.Contains(written, id) {
			written = append(written, id)
		}
	}
	switch {
	case at.IsAssignment():
		add(at.ObjectTypeID)
	case at.IsCypher(), at.AppliesEdits():
		for _, impact := range at.ImpactContracts {
			add(impact.ObjectTypeID)
		}
	}
	return written
}

// validateWriteSource checks the fields of an action source that say how the platform writes.
func validateWriteSource(at *ActionType) error {
	source := at.ActionSource
	if source.Statement != "" && !at.IsCypher() {
		return fmt.Errorf("action_source.statement is only valid when action_source.type is %s", ACTION_SOURCE_TYPE_CYPHER)
	}
	if source.ApplyEdits && source.Type != ACTION_SOURCE_TYPE_TOOL {
		return fmt.Errorf("action_source.apply_edits is only valid when action_source.type is %s", ACTION_SOURCE_TYPE_TOOL)
	}
	switch {
	case at.IsAssignment():
		return validateAssignment(at)
	case at.IsCypher():
		return validateCypherSource(at)
	}
	return nil
}

// validateCypherSource checks what can be told without reading the statement.
func validateCypherSource(at *ActionType) error {
	if at.ActionSource != (ActionSource{Type: ACTION_SOURCE_TYPE_CYPHER, Statement: at.ActionSource.Statement}) {
		return fmt.Errorf("a Cypher statement calls no tool: leave box_id, tool_id, mcp_id and tool_name empty")
	}
	if strings.TrimSpace(at.ActionSource.Statement) == "" {
		return fmt.Errorf("an action of source type %s requires action_source.statement", ACTION_SOURCE_TYPE_CYPHER)
	}
	if length := utf8.RuneCountInString(at.ActionSource.Statement); length > maxActionStatementLength {
		return fmt.Errorf("action_source.statement has %d characters, more than %d", length, maxActionStatementLength)
	}
	if at.OperationConfig.Type != ActionOperationObject && at.OperationConfig.Type != ActionOperationRelation {
		return fmt.Errorf("a Cypher statement writes objects: operation_config.type must be object or relation")
	}
	return validateWrittenParameters(at)
}

// validateWrittenParameters checks the values of an action the platform writes by itself.
func validateWrittenParameters(at *ActionType) error {
	creates := at.OperationConfig.Type == ActionOperationObject && at.ActionType == ACTION_TYPE_ADD
	for _, parameter := range at.Parameters {
		switch parameter.ValueFrom {
		case VALUE_FROM_PROPERTY:
			if creates {
				return fmt.Errorf("parameter %q cannot take a property: a new object has none yet; use input", parameter.Name)
			}
		case VALUE_FROM_CONST:
			if parameter.Value == nil {
				return fmt.Errorf("parameter %q requires a constant value", parameter.Name)
			}
		}
	}
	return nil
}
