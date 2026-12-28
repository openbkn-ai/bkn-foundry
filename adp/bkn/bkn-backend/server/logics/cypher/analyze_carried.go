// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"slices"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// A WITH that later clauses cannot be folded into ends a stage. The query after
// it reads the stage's rows, each value the WITH named as a column of its own,
// and joins them to the pattern of the next MATCH where there is one:
//
//	MATCH (p:players)<-[:R]-(g:goals) WITH p, count(g) AS total
//	MATCH (p)<-[:R]-(g2:goals)-[:S]->(t:teams)
//	RETURN p, t, count(g2) AS n, total
//
// Each of the stage's rows joins the rows of the next MATCH that share its
// nodes, which is what Cypher does with the rows a WITH passes on. A WITH that
// passes only values on joins each of its rows to every row of the next MATCH,
// and the conditions there choose which belong together.

// matches reports whether the query's own pattern has a node of that name.
func (q *Query) matches(variable string) bool {
	return slices.ContainsFunc(q.Pattern.Nodes, func(node NodeRef) bool { return node.Variable == variable })
}

// nodeIndex is where the stage's Nodes hold the node of that name, or -1.
func (c *CarriedStage) nodeIndex(name string) int {
	return slices.IndexFunc(c.Nodes, func(node CarriedNode) bool { return node.Name == name })
}

// pass makes a node of the stage one the WITH passes on under name.
func (c *CarriedStage) pass(node, name string) {
	passed := NodeRef{Variable: node}
	if i := slices.IndexFunc(c.Stage.Pattern.Nodes, func(each NodeRef) bool { return each.Variable == node }); i >= 0 {
		passed = c.Stage.Pattern.Nodes[i]
	} else if c.Stage.Carried != nil {
		passed = c.Stage.Carried.passed[node]
		passed.Variable = node
	}
	c.passed[name] = passed
}

// add makes the stage return one more value and names its column. A database
// does not tell column names apart by case, so a name taken in another case is
// not free either.
func (c *CarriedStage) add(name string, value Expression) string {
	taken := func(projection Projection) bool { return strings.EqualFold(projection.Alias, name) }
	for slices.ContainsFunc(c.Stage.Return, taken) {
		name += "_"
	}
	c.Stage.Return = append(c.Stage.Return, *valueProjection(value, name))
	return name
}

// nodeProperty reads a property of a node in scope: from the pattern that
// matches it, or from the stage that passed it on, which then returns it.
func (q *Query) nodeProperty(node, property string, pos Position) PropertyRef {
	if q.matches(node) || q.Carried == nil {
		return PropertyRef{Variable: node, Property: property, Pos: pos}
	}
	name := node + "." + property
	for column, read := range q.Carried.columns {
		if read == name {
			return PropertyRef{Property: column, Pos: pos}
		}
	}
	read := q.Carried.Stage.nodeProperty(q.Carried.passed[node].Variable, property, pos)
	column := q.Carried.add(name, read)
	q.Carried.columns[column] = name
	return PropertyRef{Property: column, Pos: pos}
}

// identify makes the stages before the query return what tells the objects of
// a node apart, which grouping by the node, counting it and matching it again
// need. A node of the query's own pattern has that at hand.
func (q *Query) identify(node string) {
	if q.matches(node) || q.Carried == nil || q.Carried.nodeIndex(node) >= 0 {
		return
	}
	passed := q.Carried.passed[node]
	q.Carried.Stage.identify(passed.Variable)
	q.Carried.Nodes = append(q.Carried.Nodes, CarriedNode{Name: node, Node: passed})
}

// passOn ends the stage read so far: every value in scope becomes a column of
// it, and what follows is read into a new query over its rows.
func (w *withScope) passOn() error {
	stage := w.query
	if err := refuseRequiredUseOfOptional(stage); err != nil {
		return err
	}
	carried := &CarriedStage{Stage: stage, passed: map[string]NodeRef{}, columns: map[string]string{}}
	items := make(map[string]withItem, len(w.items))
	for _, name := range w.names {
		entry := w.items[name]
		switch {
		case entry.node != "":
			carried.pass(entry.node, name)
			entry.node = name
		case entry.collected != nil:
			entry.collected = PropertyRef{Property: carried.add(name, entry.collected), Pos: entry.pos}
		case entry.projection.Value != nil:
			if _, ok := entry.projection.Value.(GraphConstant); !ok {
				return unsupportedAt(entry.pos, "passing a list or a map on",
					"return it from the RETURN that builds it, or pass on the properties it is built from")
			}
		default:
			// A database holds the date a shifted one starts from. The stage
			// returns that, and the shift stays with the name.
			base, shift := splitDateShift(entry.value())
			entry.projection = valueProjection(shift(PropertyRef{Property: carried.add(name, base), Pos: entry.pos}), name)
		}
		items[name] = entry
	}
	query := &Query{Carried: carried}
	for i, key := range stage.OrderBy {
		// The rows keep their order until a clause changes or sorts them.
		base, _ := splitDateShift(key.value())
		column := PropertyRef{Property: carried.add(fmt.Sprintf("_sort_%d", i), base), Pos: key.Pos}
		query.OrderBy = append(query.OrderBy, SortKey{Property: &column, Descending: key.Descending, Pos: key.Pos})
	}
	if !w.windowed() {
		stage.OrderBy = nil
	}
	w.query, w.items = query, items
	return nil
}

// value is what a sort key other than a returned column sorts by.
func (k SortKey) value() Expression {
	switch {
	case k.Property != nil:
		return *k.Property
	case k.Aggregate != nil:
		return *k.Aggregate
	default:
		return k.Expression
	}
}

// match reads the MATCH clauses after a WITH.
func (w *withScope) match(with parsing.IOC_WithContext, reading []parsing.IOC_ReadingClauseContext,
	at antlr.ParserRuleContext, constants nameScope) error {
	if body := with.OC_ProjectionBody(); body.OC_Order() != nil && body.OC_Limit() == nil {
		return unsupportedf(body, "ORDER BY on a WITH before MATCH", "sort in RETURN instead")
	}
	if err := w.passOn(); err != nil {
		return err
	}
	next := nameScope{}
	for name, binding := range constants {
		next[name] = binding
	}
	for _, name := range w.names {
		switch entry := w.items[name]; {
		case entry.node != "":
			w.query.identify(name)
			passed := w.query.Carried.passed[name]
			next[name] = &nameBinding{label: passed.Label, nullable: passed.Optional}
		case entry.collected != nil:
			if len(w.names) == 1 {
				return unsupportedf(with, "WHERE, ORDER BY, SKIP or LIMIT on a WITH that collects a list before MATCH",
					"write the condition on the first MATCH")
			}
			return unsupportedf(with, "a collected list passed on beside other values",
				"count in the WITH instead, as in count(DISTINCT x.p) AS %s", name)
		case entry.value() == nil:
			constant := entry.projection.Value.(GraphConstant)
			next[name] = &nameBinding{constant: &constantValue{value: Operand{Literal: constant.Literal, Parameter: constant.Parameter}}}
		default:
			next[name] = &nameBinding{value: entry.value(), condition: entry.condition}
		}
	}
	if err := refuseOptionalAfter(reading, len(w.query.Carried.Nodes) > 0); err != nil {
		return err
	}
	query, err := analyzeReading(reading, at, next)
	if err != nil {
		return err
	}
	for _, node := range w.query.Carried.Nodes {
		if !query.matches(node.Name) {
			return unsupportedf(with, "a node a WITH passes on and the next MATCH leaves out",
				"use %s in the next MATCH, as in MATCH (%s)-[:R]->(x), or leave it out of the WITH", node.Name, node.Name)
		}
	}
	query.Carried = w.query.Carried
	matched := matchedScope(query, w.items)
	matched.repeats = w.repeats
	*w = *matched
	return nil
}

// refuseOptionalAfter refuses an OPTIONAL MATCH right after a WITH that passes
// on no node for it to attach to.
func refuseOptionalAfter(reading []parsing.IOC_ReadingClauseContext, passesNode bool) error {
	if match := reading[0].OC_Match(); !passesNode && match != nil && match.OPTIONAL() != nil {
		return unsupportedf(match, "an OPTIONAL MATCH right after a WITH",
			"the WITH has to pass on the node it attaches to, as in "+
				"MATCH (a)-[:R]->(b) WITH a, count(b) AS bs OPTIONAL MATCH (a)-[:S]->(c)")
	}
	return nil
}

// dropUnread takes out of each stage the values nothing after it reads: a WITH
// may name more than the rest of the query uses.
func (q *Query) dropUnread() {
	if q.Carried == nil {
		return
	}
	read := map[string]bool{}
	mark := func(properties []PropertyRef) {
		for _, property := range properties {
			if property.carried() {
				read[property.Property] = true
			}
		}
	}
	mark(predicateProperties(q.Where))
	mark(predicateProperties(q.Having))
	for _, edge := range q.Pattern.Edges {
		for _, condition := range edge.Conditions {
			mark(predicateProperties(condition))
		}
	}
	for _, key := range q.GroupKeys {
		if key.Property != nil {
			mark([]PropertyRef{*key.Property})
		}
		mark(expressionProperties(key.Expression))
	}
	for _, projection := range q.Return {
		mark(expressionProperties(withItem{projection: &projection}.value()))
	}
	for _, key := range q.OrderBy {
		mark(expressionProperties(key.value()))
	}
	stage := q.Carried.Stage
	stage.Return = slices.DeleteFunc(stage.Return, func(projection Projection) bool { return !read[projection.Alias] })
	stage.dropUnread()
}

// patternVariables lists the variables a query's pattern names.
func patternVariables(query *Query) map[string]bool {
	variables := map[string]bool{}
	for _, node := range query.Pattern.Nodes {
		if node.Variable != "" && !node.Anonymous {
			variables[node.Variable] = true
		}
	}
	return variables
}

// mentionsAny reports whether a variable of one of the names appears under
// the tree.
func mentionsAny(tree antlr.Tree, names map[string]bool) bool {
	if variable, ok := tree.(parsing.IOC_VariableContext); ok && names[identifier(variable.GetText())] {
		return true
	}
	for _, child := range tree.GetChildren() {
		if mentionsAny(child, names) {
			return true
		}
	}
	return false
}
