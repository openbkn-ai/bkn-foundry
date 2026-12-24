// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import "slices"

// patternComponents gives each table of a pattern the part it belongs to:
// tables a relationship or an equality between their properties connects
// share a part. An equality connects only when every row must meet it, so
// one under OR or NOT does not. Nodes a WITH passed on are joined to the
// same row of the carried stage, so they share a part too, as do nodes with a
// property equal to a value it passed on.
func patternComponents(plan *Plan) []int {
	parent := make([]int, len(plan.Tables))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for _, join := range plan.Joins {
		if join.Filtered && join.Filter == nil {
			// A filtered_cross_join whose conditions narrow neither end
			// pairs every row with every row; it connects the parts no more
			// than writing them side by side does, so the rule for parts
			// nothing connects decides whether it may run.
			continue
		}
		parent[find(join.Left)] = find(join.Right)
		if join.Backing != nil {
			// The backing table is read with its join, never on its own.
			parent[find(join.Backing.Table)] = find(join.Right)
		}
	}
	for _, term := range conjuncts(plan.Where) {
		if node, ok := term.(PlanColumnComparison); ok && node.Operator == "=" && node.LeftTable != node.RightTable {
			parent[find(node.LeftTable)] = find(node.RightTable)
		}
	}
	tied := carriedTables(plan)
	for _, table := range tied {
		parent[find(table)] = find(tied[0])
	}
	for i := range parent {
		parent[i] = find(i)
	}
	return parent
}

// carriedTables lists the tables joined to the carried stage's rows: those of
// the nodes it passed on, and those with a property every row must have equal
// to one of its values.
func carriedTables(plan *Plan) []int {
	if plan.Carried == nil {
		return nil
	}
	var tables []int
	for _, key := range plan.Carried.Keys {
		tables = append(tables, key.Table)
	}
	for _, term := range conjuncts(plan.Where) {
		comparison, ok := term.(PlanExpressionComparison)
		if !ok || comparison.Operator != "=" {
			continue
		}
		column, isColumn := comparison.Left.(PlanValueColumn)
		if _, isCarried := comparison.Right.(PlanCarriedValue); isColumn && isCarried {
			tables = append(tables, column.Table)
		}
	}
	return tables
}

// readsCarried reports whether a condition compares with a carried value.
func readsCarried(predicate PlanPredicate) bool {
	switch node := predicate.(type) {
	case PlanExpressionComparison:
		return len(ungroupedCarried(node.Left))+len(ungroupedCarried(node.Right)) > 0
	case PlanNegation:
		return readsCarried(node.Operand)
	case PlanLogical:
		return slices.ContainsFunc(node.Operands, readsCarried)
	default:
		return false
	}
}

// singleRow says a stage gives one row whatever it reads: it aggregates and
// groups by nothing.
func singleRow(stage *Plan) bool {
	aggregates := false
	for _, column := range stage.Select {
		if column.Aggregate == nil && (column.Expression == nil || !planContainsAggregate(column.Expression)) {
			return false
		}
		aggregates = true
	}
	return aggregates && len(stage.GroupBy) == 0
}

// patternParts counts the parts of a pattern that neither a relationship nor
// an equality between their properties connects. A table only some branches
// of a branched plan read is no part: see Plan.Branches.
func patternParts(plan *Plan) int {
	parts := map[int]bool{}
	for table, part := range patternComponents(plan) {
		if !plan.Tables[table].BranchOnly {
			parts[part] = true
		}
	}
	return len(parts)
}

// unnarrowedParts counts the parts of a pattern that no condition narrows. A
// part is narrowed by a condition every row must meet that reads its nodes
// and no others, such as an inline property or a WHERE term under AND.
//
// Rows of parts that nothing connects combine pairwise. One part read whole
// against narrowed ones is a listing the query asks for; two parts read whole
// are every row of one table against every row of another, which is refused.
func unnarrowedParts(plan *Plan) int {
	part := patternComponents(plan)
	narrowed := map[int]bool{}
	// The carried stage's rows bound the nodes tied to them, but only when that
	// stage is itself narrowed: one read whole passes whole tables on.
	bounded := plan.Carried != nil && (singleRow(plan.Carried.Stage) || stageNarrowed(plan.Carried.Stage))
	tied := carriedTables(plan)
	if bounded {
		for _, table := range tied {
			narrowed[part[table]] = true
		}
	}
	for _, term := range conjuncts(plan.Where) {
		if !bounded && readsCarried(term) {
			// It pairs the nodes with the stage's rows rather than choosing
			// among the nodes.
			continue
		}
		tables := predicateTables(term)
		if len(tables) == 0 {
			continue
		}
		own := part[tables[0]]
		for _, table := range tables[1:] {
			if part[table] != own {
				own = -1
				break
			}
		}
		if own >= 0 {
			narrowed[own] = true
		}
	}
	open := map[int]bool{}
	for table, p := range part {
		// A table only some branches read is part of the relationship they
		// read it for, never a part of its own.
		if !narrowed[p] && !plan.Tables[table].BranchOnly {
			open[p] = true
		}
	}
	if plan.Carried != nil && !bounded && len(tied) == 0 {
		// Rows of values that no equality ties to a node are a part too.
		return len(open) + 1
	}
	return len(open)
}

// stageNarrowed says an earlier stage yields fewer rows than its tables
// hold: every part of its pattern is narrowed, or its groups must meet a
// condition.
func stageNarrowed(stage *Plan) bool {
	return stage != nil && (unnarrowedParts(stage) == 0 || stage.Having != nil)
}

// crossProduct reports a plan, or a stage it reads first, whose pattern has
// two parts that nothing connects and no condition narrows.
func crossProduct(plan *Plan) bool {
	if plan == nil {
		return false
	}
	if unnarrowedParts(plan) > 1 {
		return true
	}
	if plan.Carried != nil && crossProduct(plan.Carried.Stage) {
		return true
	}
	if plan.Intersection != nil && (crossProduct(plan.Intersection.Lists[0]) || crossProduct(plan.Intersection.Lists[1])) {
		return true
	}
	if plan.Union != nil {
		for _, part := range plan.Union.Parts {
			if crossProduct(part) {
				return true
			}
		}
	}
	found := false
	var walk func(PlanPredicate)
	walk = func(predicate PlanPredicate) {
		switch node := predicate.(type) {
		case PlanSemiJoin:
			found = found || crossProduct(node.Sub)
		case PlanLogical:
			for _, operand := range node.Operands {
				walk(operand)
			}
		}
	}
	walk(plan.Where)
	return found
}
