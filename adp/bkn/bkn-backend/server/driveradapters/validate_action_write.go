// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"fmt"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher"
)

// declareWrites fills in the impact contracts of an action the platform writes by itself. The
// definition says what is written, so whatever the caller declared is replaced.
func declareWrites(at *interfaces.ActionType) error {
	switch {
	case at.IsAssignment():
		at.ImpactContracts = interfaces.AssignmentImpacts(at)
	case at.IsCypher():
		statement, err := cypher.ParseWrite(at.ActionSource.Statement)
		if err != nil {
			return fmt.Errorf("action_source.statement: %w", err)
		}
		if err := checkStatementParameters(at.Parameters, statement.Parameters); err != nil {
			return err
		}
		at.ImpactContracts = statement.Impacts()
	default:
		return nil
	}
	at.Affect = nil
	return nil
}

// checkStatementParameters requires the parameters of the action to be those of the statement. An
// input that may be left out has to be one the statement can do without.
func checkStatementParameters(declared []interfaces.Parameter, used []cypher.WriteParameter) error {
	for _, parameter := range used {
		if !slices.ContainsFunc(declared, func(p interfaces.Parameter) bool { return p.Name == parameter.Name }) {
			return fmt.Errorf("the statement uses $%s, which is not a parameter of the action", parameter.Name)
		}
	}
	for _, parameter := range declared {
		index := slices.IndexFunc(used, func(p cypher.WriteParameter) bool { return p.Name == parameter.Name })
		if index < 0 {
			return fmt.Errorf("parameter %q is not used in the statement: write it as $%s, or remove it", parameter.Name, parameter.Name)
		}
		if parameter.ValueFrom == interfaces.VALUE_FROM_INPUT && !parameter.Required && !used[index].Optional {
			return fmt.Errorf("parameter %q must be required: the statement cannot do without it, because a condition or a calculation takes it", parameter.Name)
		}
	}
	return nil
}
