// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"slices"
	"strings"

	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

// PlanCarried is an earlier stage: Stage selects, per row the WITH passed on,
// the values it named and the primary key of each node the plan needs to tell
// apart. The statement reads it as a derived table, joined to the tables of
// its own pattern on Keys, or to every row when there are none.
type PlanCarried struct {
	Stage *Plan
	Keys  []PlanCarriedKey
}

// PlanCarriedKey is one primary key column of a passed-on node: the column of
// the outer table, and the alias the stage selects it under.
type PlanCarriedKey struct {
	Table  int
	Column string
	Alias  string
}

// carriedAlias names the derived table an earlier stage becomes.
const carriedAlias = "w"

// carriedTable stands for that derived table where a column names the table it
// is read from. It is not among the plan's tables: it has no resource, no
// object type and no policy of its own, since the stage brings those.
const carriedTable = -1

// stageRowsColumn is what a stage returns when nothing of its rows is read,
// as when they are only counted: each still has to be a row.
const stageRowsColumn = "group_rows"

// planCarried plans an earlier stage as a plan of its own, as a semi-join's
// stage is, so what it reads is authorized and filtered like any other part
// of the query. A passed-on node is selected by its primary key, which is
// what joins the stage's rows to the rows of the outer pattern, and what tells
// its objects apart where the plan has no pattern.
func (p *planner) planCarried(node *CarriedStage) error {
	stage := *node.Stage
	stage.Return = append([]Projection(nil), node.Stage.Return...)
	var keys []PlanCarriedKey
	p.passedKeys = map[string][]string{}
	for i, passed := range node.Nodes {
		objectType, err := p.schema.ResolveLabel(passed.Node.Label)
		if err != nil {
			return &PlanError{Pos: passed.Node.Pos, Err: err}
		}
		if len(objectType.PrimaryKeys) == 0 {
			return planErrorf(Position{}, "object type %q has no primary key, so %s cannot be passed on by a WITH",
				objectType.OTID, passed.Name)
		}
		table, matched := p.tableOf[passed.Name]
		for j, key := range objectType.PrimaryKeys {
			alias := passedKeyColumn(i, j)
			read := PropertyRef{Variable: passed.Node.Variable, Property: key}
			if inner := node.Stage.Carried; inner != nil && !node.Stage.matches(passed.Node.Variable) {
				read = PropertyRef{Property: passedKeyColumn(inner.nodeIndex(passed.Node.Variable), j)}
			}
			stage.Return = append(stage.Return, Projection{Property: &read, Alias: alias})
			p.passedKeys[passed.Name] = append(p.passedKeys[passed.Name], alias)
			if !matched {
				continue
			}
			column, err := p.resolvePropertyColumn(table, key, Position{})
			if err != nil {
				return err
			}
			keys = append(keys, PlanCarriedKey{Table: table, Column: column, Alias: alias})
		}
	}
	if len(stage.Return) == 0 {
		stage.Return = []Projection{{Expression: Literal{Kind: LiteralInteger, Integer: 1}, Alias: stageRowsColumn}}
		if stage.Grouped {
			stage.Return = []Projection{{Aggregate: &Aggregate{Function: "COUNT", Name: "count"}, Alias: stageRowsColumn}}
		}
	}
	sub, err := Compile(&stage, p.schema, CompileOptions{Parameters: p.parameters, Now: p.now})
	if err != nil {
		return err
	}
	p.plan.Properties = append(p.plan.Properties, sub.Properties...)
	p.plan.Carried = &PlanCarried{Stage: sub, Keys: keys}
	p.plan.SQLOnly = true
	p.carriedTypes, p.passedColumns = map[string]string{}, node.columns
	for _, column := range sub.Select {
		p.carriedTypes[column.Alias] = declaredType(sub, p.schema, columnExpression(column))
	}
	return nil
}

// passedKeyColumn names the column a stage returns the j-th primary key of the
// i-th node it identifies under.
func passedKeyColumn(i, j int) string { return fmt.Sprintf("_key_%d_%d", i, j) }

// passedNodeColumns are the columns that tell apart the objects of a node an
// earlier stage passed on and this plan's pattern does not match.
func (p *planner) passedNodeColumns(name string) ([]PlanColumn, bool) {
	if _, matched := p.tableOf[name]; matched {
		return nil, false
	}
	aliases, passed := p.passedKeys[name]
	columns := make([]PlanColumn, len(aliases))
	for i, alias := range aliases {
		columns[i] = PlanColumn{Table: carriedTable, Column: alias, Property: alias}
	}
	return columns, passed
}

// stageColumn is the column of the plan's earlier stage a name reads.
func (plan *Plan) stageColumn(name string) (PlanColumn, bool) {
	if plan.Carried == nil {
		return PlanColumn{}, false
	}
	for _, column := range plan.Carried.Stage.Select {
		if column.Alias == name {
			return column, true
		}
	}
	return PlanColumn{}, false
}

// columnExpression is what an output column gives, as one value.
func columnExpression(column PlanColumn) PlanExpression {
	switch {
	case column.Aggregate != nil:
		return *column.Aggregate
	case column.Expression != nil:
		return column.Expression
	default:
		return PlanValueColumn{Table: column.Table, Column: column.Column, Property: column.Property}
	}
}

// declaredType is the type a value has as the model would declare it, or empty
// where the model does not say. A value a stage passes on is planned by it the
// way a property is by the type the model gives it.
func declaredType(plan *Plan, schema *Schema, value PlanExpression) string {
	number := func(parts ...PlanExpression) string {
		result := dtype.DATATYPE_INTEGER
		for _, part := range parts {
			switch declared := strings.ToLower(declaredType(plan, schema, part)); {
			case isIn(floatTypes, declared):
				return dtype.DATATYPE_FLOAT
			case !isIn(integerTypes, declared):
				result = ""
			}
		}
		return result
	}
	switch node := value.(type) {
	case PlanValueColumn:
		if node.Table == carriedTable {
			column, known := plan.stageColumn(node.Column)
			if !known {
				return ""
			}
			return declaredType(plan.Carried.Stage, schema, columnExpression(column))
		}
		return schema.declaredPropertyType(plan.Tables[node.Table].ObjectTypeID, node.Property)
	case PlanAggregate:
		switch node.Function {
		case "COUNT":
			return dtype.DATATYPE_INTEGER
		case "AVG":
			return dtype.DATATYPE_FLOAT
		}
		over := node.Argument
		if over == nil {
			over = PlanValueColumn{Table: node.Table, Column: node.Column, Property: node.Property}
		}
		if node.Function == "SUM" {
			return number(over)
		}
		return declaredType(plan, schema, over)
	case PlanArithmetic:
		if node.Operator == "/" {
			return dtype.DATATYPE_FLOAT
		}
		return number(node.Left, node.Right)
	case PlanNegative:
		return number(node.Operand)
	case PlanConditionValue:
		return dtype.DATATYPE_BOOLEAN
	case PlanDateDiff:
		return dtype.DATATYPE_INTEGER
	case PlanValueLiteral:
		switch node.Value.Kind {
		case LiteralInteger:
			return dtype.DATATYPE_INTEGER
		case LiteralFloat:
			return dtype.DATATYPE_FLOAT
		case LiteralString:
			return dtype.DATATYPE_STRING
		}
		return ""
	case PlanScalarFunction:
		if stringFunctions[node.Name] {
			return dtype.DATATYPE_STRING
		}
		if dateParts[node.Name] != "" {
			return dtype.DATATYPE_INTEGER
		}
		return number(node.Arguments...)
	case PlanCase, PlanCoalesce:
		// The planner made sure the results are all numbers or all something
		// else; a null result fits either.
		results := slices.DeleteFunc(slices.Clone(caseValues(value)), func(result PlanExpression) bool {
			literal, ok := result.(PlanValueLiteral)
			return ok && literal.Value.Kind == LiteralNull
		})
		if len(results) == 0 {
			return ""
		}
		first := declaredType(plan, schema, results[0])
		for _, result := range results[1:] {
			if declaredType(plan, schema, result) != first {
				return number(results...)
			}
		}
		return first
	default:
		return ""
	}
}

// declaredPropertyType is the type the model declares for a property, or empty
// when it declares none.
func (s *Schema) declaredPropertyType(objectTypeID, property string) string {
	objectType := s.objectTypesByID[objectTypeID]
	if objectType == nil {
		return ""
	}
	for _, dp := range objectType.DataProperties {
		if dp != nil && dp.Name == property {
			return dp.Type
		}
	}
	return ""
}
