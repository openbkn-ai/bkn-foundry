// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// ScalarFunction is a call to one of the scalar functions a query may make:
// round, abs, toUpper, toLower, toString, toInteger and toFloat, or a part of a
// date, as in n.placed_at.year. It is a value like CASE and coalesce, and is
// written wherever they may be. Name is the function's name in lower case.
type ScalarFunction struct {
	Name      string
	Arguments []Expression
	Pos       Position
}

func (f ScalarFunction) expressionPosition() Position { return f.Pos }

// PlanScalarFunction is a ScalarFunction once its arguments are planned. The
// string functions over a string property and the parts of a date are evaluated
// in memory too; any other is generated as SQL only, as CASE and coalesce are.
type PlanScalarFunction struct {
	Name      string
	Arguments []PlanExpression
}

func (PlanScalarFunction) planExpression() {}

// scalarFunctions names each function by its lower-case name, as it is
// written in an error, with how many arguments it takes.
var scalarFunctions = map[string]struct {
	written      string
	minArguments int
	maxArguments int
}{
	"round":     {"round", 1, 2},
	"abs":       {"abs", 1, 1},
	"toupper":   {"toUpper", 1, 1},
	"tolower":   {"toLower", 1, 1},
	"tostring":  {"toString", 1, 1},
	"tointeger": {"toInteger", 1, 1},
	"tofloat":   {"toFloat", 1, 1},
}

// maxRoundPrecision is the most decimal places round() keeps; MySQL keeps at
// most 30 for a DECIMAL.
const maxRoundPrecision = 30

func isScalarFunction(invocation parsing.IOC_FunctionInvocationContext) bool {
	_, ok := scalarFunctions[strings.ToLower(identifier(invocation.OC_FunctionName().GetText()))]
	return ok
}

func analyzeScalarFunction(invocation parsing.IOC_FunctionInvocationContext, readers caseReaders) (Expression, error) {
	name := strings.ToLower(identifier(invocation.OC_FunctionName().GetText()))
	function := scalarFunctions[name]
	arguments := invocation.AllOC_Expression()
	if invocation.DISTINCT() != nil {
		return nil, unsupportedf(invocation, "DISTINCT in "+function.written+"()", "DISTINCT belongs in an aggregate")
	}
	if len(arguments) < function.minArguments || len(arguments) > function.maxArguments {
		usage := function.written + "(x)"
		if name == "round" {
			usage = "round(x) or round(x, 2)"
		}
		return nil, unsupportedf(invocation, "this "+function.written+"()", "write %s", usage)
	}
	value := ScalarFunction{Name: name, Pos: positionOf(invocation)}
	for _, argument := range arguments {
		read, err := caseResult(argument, readers)
		if err != nil {
			return nil, err
		}
		value.Arguments = append(value.Arguments, read)
	}
	return value, nil
}

// stringFunctions are the scalar functions that always give a string.
var stringFunctions = map[string]bool{"toupper": true, "tolower": true, "tostring": true}

// analyzeStringFunction reads the left side of a string match when it is a
// call to toUpper, toLower or toString over a property, and gives nil for
// anything else. A CASE or coalesce is left out because it need not give a
// string; toString around one does.
func analyzeStringFunction(sum parsing.IOC_AddOrSubtractExpressionContext) (Expression, error) {
	if !computedSum(sum) {
		return nil, nil
	}
	value, err := analyzeSum(sum)
	if err != nil {
		return nil, err
	}
	function, ok := value.(ScalarFunction)
	if !ok || !stringFunctions[function.Name] {
		return nil, nil
	}
	if containsAggregate(function) {
		return nil, unsupportedf(sum, "an aggregate in a condition",
			"a condition is tested on each row before anything is aggregated; aggregates belong in RETURN")
	}
	if len(expressionProperties(function)) == 0 {
		return nil, unsupportedf(sum, "a condition over constants",
			"a condition has to read a property to say anything about the rows")
	}
	return function, nil
}

// planScalarFunction plans a call and says what kind of value it gives. A
// function over numbers refuses a string and one over strings a number, rather
// than letting the database convert one into the other as MySQL would.
func (p *planner) planScalarFunction(node ScalarFunction) (PlanExpression, numberKind, error) {
	if dateParts[node.Name] != "" {
		return p.planDatePart(node)
	}
	written := scalarFunctions[node.Name].written
	argument, kind, err := p.planResult(node.Arguments[0])
	if err != nil {
		return nil, kindUnknown, err
	}
	planned := PlanScalarFunction{Name: node.Name, Arguments: []PlanExpression{argument}}
	if p.evaluatesString(planned, kind) {
		p.plan.SQLPreferred = true
	} else {
		p.plan.SQLOnly = true
	}
	numeric := kind == kindInteger || kind == kindFloat || kind == kindNull
	switch node.Name {
	case "round", "abs", "tointeger", "tofloat":
		if !numeric {
			return nil, kindUnknown, planErrorf(node.Pos, "%s() takes a number", written)
		}
	case "toupper", "tolower":
		if kind != kindNotNumber && kind != kindNull {
			return nil, kindUnknown, planErrorf(node.Pos, "%s() takes a string; write toString(x) first for a number", written)
		}
	}
	switch node.Name {
	case "round":
		// Cypher's round gives a float whatever it is given, so a division
		// by its result is never taken for an integer one.
		resultKind := kindFloat
		if kind == kindNull {
			resultKind = kindNull
		}
		if len(node.Arguments) == 2 {
			precision, ok := node.Arguments[1].(Literal)
			if !ok || precision.Kind != LiteralInteger || precision.Integer < 0 || precision.Integer > maxRoundPrecision {
				return nil, kindUnknown, planErrorf(node.Pos,
					"the second argument of round() is how many decimal places to keep: an integer from 0 to %d, as in round(x, 2)",
					maxRoundPrecision)
			}
			planned.Arguments = append(planned.Arguments, PlanValueLiteral{Value: precision, InputPointer: "$.query"})
		}
		return planned, resultKind, nil
	case "abs":
		return planned, kind, nil
	case "tointeger":
		return planned, kindInteger, nil
	case "tofloat":
		return planned, kindFloat, nil
	default:
		return planned, kindNotNumber, nil
	}
}

// evaluatesString reports whether the bind-join executor can compute a call and
// give what the database would: one that gives a string, over a string property
// or another such call. toString takes a whole number as well; how a fraction,
// a date or a boolean is written differs between data sources.
func (p *planner) evaluatesString(call PlanScalarFunction, over numberKind) bool {
	if !stringFunctions[call.Name] {
		return false
	}
	switch argument := call.Arguments[0].(type) {
	case PlanValueColumn:
		if call.Name == "tostring" && over == kindInteger {
			return true
		}
		declared, known := p.dataPropertyType(argument.Table, argument.Property)
		return known && valueFamily(declared) == "string"
	case PlanScalarFunction:
		return stringFunctions[argument.Name]
	default:
		return false
	}
}

// evaluateStringFunction computes one of the string functions. Null gives null.
func evaluateStringFunction(call PlanScalarFunction, s scope) (any, error) {
	if !stringFunctions[call.Name] || len(call.Arguments) != 1 {
		return nil, fmt.Errorf("cannot evaluate %s()", call.Name)
	}
	value, err := evaluateExpression(call.Arguments[0], s)
	if err != nil || value == nil {
		return nil, err
	}
	text, ok := value.(string)
	if !ok {
		if n, isNumber := asNumber(value); isNumber {
			text = n.value().String()
		} else {
			text = fmt.Sprint(value)
		}
	}
	switch call.Name {
	case "toupper":
		return strings.ToUpper(text), nil
	case "tolower":
		return strings.ToLower(text), nil
	default:
		return text, nil
	}
}

// scalarFunctionSQL writes a call in MySQL 5.7 with the functions vega-backend
// accepts. Each form keeps the Cypher meaning where SQL's differs: round gives
// a float, rounded on the exact value first; toInteger truncates toward zero,
// while CAST rounds; toFloat makes a double, which 5.7 cannot CAST to.
func scalarFunctionSQL(name string, arguments []string) string {
	if function := dateParts[name]; function != "" {
		return function + "(" + arguments[0] + ")"
	}
	switch name {
	case "round":
		if len(arguments) == 2 {
			return fmt.Sprintf("(ROUND(%s, %s) + 0E0)", arguments[0], arguments[1])
		}
		return fmt.Sprintf("(ROUND(%s) + 0E0)", arguments[0])
	case "abs":
		return fmt.Sprintf("ABS(%s)", arguments[0])
	case "toupper":
		return fmt.Sprintf("UPPER(%s)", arguments[0])
	case "tolower":
		return fmt.Sprintf("LOWER(%s)", arguments[0])
	case "tostring":
		return fmt.Sprintf("CAST(%s AS CHAR)", arguments[0])
	case "tointeger":
		return fmt.Sprintf("CAST(CASE WHEN %[1]s < 0 THEN CEIL(%[1]s) ELSE FLOOR(%[1]s) END AS SIGNED)", arguments[0])
	case "tofloat":
		return fmt.Sprintf("(%s + 0E0)", arguments[0])
	}
	panic("scalarFunctionSQL: unplanned function " + name)
}
