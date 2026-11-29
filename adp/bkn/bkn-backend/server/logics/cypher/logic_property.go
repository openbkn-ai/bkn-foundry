// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"sort"

	"github.com/antlr4-go/antlr/v4"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// CheckStatement checks a logic property's statement without a network: it must parse, stay in the
// read-only subset the interface runs, and it returns the names of the $parameters it refers to,
// sorted and without repeats. Whether the object types, relation types and properties it names
// exist is decided against a network, by running the statement with explain.
//
// The error is a SyntaxErrors for a syntax problem and a *Unsupported for a statement outside
// the subset (a write, a procedure call and so on).
func CheckStatement(statement string) ([]string, error) {
	tree, err := Parse(statement)
	if err != nil {
		return nil, err
	}
	if _, err := Analyze(tree); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	if err := collectParameterNames(tree, seen); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// collectParameterNames walks the parse tree and records the name of every $parameter, read the
// way the statement binds it: a backticked name ($`order-no`) is recorded without its backticks.
func collectParameterNames(node antlr.Tree, into map[string]bool) error {
	if parameter, ok := node.(parsing.IOC_ParameterContext); ok {
		name, err := parameterName(parameter)
		if err != nil {
			return err
		}
		into[name] = true
		return nil
	}
	for _, child := range node.GetChildren() {
		if err := collectParameterNames(child, into); err != nil {
			return err
		}
	}
	return nil
}
