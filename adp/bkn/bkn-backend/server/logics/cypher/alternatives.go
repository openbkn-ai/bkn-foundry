// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// A relationship of one of several relation types, as in
//
//	MATCH (m:matches)-[:home_team|away_team]->(t:teams) WHERE t.code IN $codes
//	RETURN t.code AS code, count(m) AS played
//
// is a relationship of any of them, as openCypher reads -[:A|B]->. Every
// relationship is a join to one relation type here, so the query is planned
// once per choice of relation types -- a branch, each relationship given one
// -- and the rows the branches match are put together before anything else is
// computed: grouping, aggregates, DISTINCT, ORDER BY, SKIP and LIMIT see every
// row the pattern matches, whichever relation type matched it. Two nodes
// linked under two of the relation types are two relationships, and so two
// rows.
//
// An OPTIONAL MATCH over several relation types keeps a row without its node
// only when none of them matches. Its branches are one per relation type, in
// which the relationship is required, and one in which every relation type is
// looked for and none is found. A relation type that cannot connect the nodes
// the way the pattern reads it matches nothing and makes no branch.

// maxBranches bounds the choices of relation types one query is read as: each
// is a part of the one statement the query runs as.
const maxBranches = 20

// branchColumn is the column of a branched plan's first table that numbers
// the branch a row came from. No column of the model has a NUL in its name.
const branchColumn = "\x00branch"

// PlanBranch is one branch of a branched plan: its plan, and where each of its
// tables is among the branched plan's.
type PlanBranch struct {
	Plan   *Plan
	Tables []int
}

// PlanGraphChoice is a graph value every branch of a branched plan builds its
// own way -- a relationship, of the branch's relation type -- one per branch.
// A row takes the one of the branch that matched it.
type PlanGraphChoice struct {
	Values []PlanGraph
}

func (PlanGraphChoice) planGraph() {}

// hasAlternatives tells whether a pattern writes a relationship of several
// relation types.
func hasAlternatives(pattern Pattern) bool {
	for _, edge := range pattern.Edges {
		if len(edge.Alternatives) > 0 {
			return true
		}
	}
	return false
}

// branching is one relationship of several relation types: which edge of the
// pattern, and the relation types that can connect its ends.
type branching struct {
	edge     int
	types    []string
	optional bool
}

// compileAlternatives plans a query with relationships of several relation
// types as one plan per choice of them, put together under the query as
// written; see Plan.Branches.
func compileAlternatives(query *Query, schema *Schema, options CompileOptions) (*Plan, error) {
	nodeTypes := make([]*interfaces.ObjectType, len(query.Pattern.Nodes))
	for i, node := range query.Pattern.Nodes {
		objectType, err := schema.ResolveLabel(node.Label)
		if err != nil {
			return nil, &PlanError{Pos: node.Pos, Err: err}
		}
		nodeTypes[i] = objectType
	}

	// The query as written, each relationship of several relation types
	// standing as the first that connects its ends and listing them all.
	written := copyPattern(query)
	var branchings []branching
	for i, edge := range query.Pattern.Edges {
		if len(edge.Alternatives) == 0 {
			continue
		}
		types, err := connectingTypes(edge, nodeTypes, schema)
		if err != nil {
			return nil, err
		}
		stand := &written.Pattern.Edges[i]
		stand.Type, stand.Alternatives = types[0], nil
		if len(types) > 1 {
			stand.Alternatives = types
			branchings = append(branchings, branching{edge: i, types: types, optional: edge.Optional})
		}
	}
	if len(branchings) == 0 {
		return compilePattern(written, schema, options)
	}

	queries, err := branchQueries(written, branchings, nodeTypes)
	if err != nil {
		return nil, err
	}
	plan, err := compilePattern(written, schema, options)
	if err != nil {
		return nil, err
	}
	branches := make([]*Plan, len(queries))
	for i, branch := range queries {
		if branches[i], err = compilePattern(branch, schema, options); err != nil {
			return nil, err
		}
	}
	if err := joinBranches(plan, branches, len(query.Pattern.Nodes)); err != nil {
		return nil, err
	}
	return plan, nil
}

// connectingTypes resolves the relation types a relationship names to the
// ones that connect its ends the way the pattern reads it, in the order
// written, each once. A name the network does not have is an error, as it is
// for a relationship of one type; one that cannot connect these ends matches
// nothing, and is only an error when none of them can.
func connectingTypes(edge EdgeRef, nodeTypes []*interfaces.ObjectType, schema *Schema) ([]string, error) {
	fits := func(rt *interfaces.RelationType) bool {
		for _, forwards := range directionReadings(edge.Direction) {
			source, target := edge.Left, edge.Right
			if !forwards {
				source, target = target, source
			}
			if nodeTypes[source].OTID == rt.SourceObjectTypeID && nodeTypes[target].OTID == rt.TargetObjectTypeID {
				return true
			}
		}
		return false
	}
	var types []string
	for _, name := range edge.Alternatives {
		candidates := schema.relationTypesByName[name]
		if byID, ok := schema.relationTypesByID[name]; ok {
			candidates = append(candidates, byID)
		}
		relationType, err := schema.ResolveRelationType(name, fits)
		if err != nil {
			fitting := false
			for _, candidate := range candidates {
				fitting = fitting || fits(candidate)
			}
			if len(candidates) == 0 || fitting {
				// Unknown, or ambiguous among those that connect these ends.
				return nil, &PlanError{Pos: edge.Pos, Err: err}
			}
			continue
		}
		if fits(relationType) && !containsString(types, relationType.RTID) {
			types = append(types, relationType.RTID)
		}
	}
	if len(types) == 0 {
		return nil, planErrorf(edge.Pos,
			"none of the relation types %s connects %q and %q the way this pattern reads it",
			strings.Join(edge.Alternatives, "|"), nodeTypes[edge.Left].OTID, nodeTypes[edge.Right].OTID)
	}
	return types, nil
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// branchQueries writes the query once per choice of relation types. A
// relationship an OPTIONAL MATCH wrote has one more choice besides its
// relation types: none of them found. Where it is found under one of them it
// is required, and so is whatever optional node it hangs off; a choice in
// which that node's own relationship is found under none matches nothing, and
// makes no branch.
func branchQueries(query *Query, branchings []branching, nodeTypes []*interfaces.ObjectType) ([]*Query, error) {
	choices := make([]int, len(branchings))
	total := 1
	for i, b := range branchings {
		choices[i] = len(b.types)
		if b.optional {
			choices[i]++
		}
		total *= choices[i]
		if total > maxBranches*maxBranches {
			break
		}
	}
	byEdge := map[int]int{}
	for i, b := range branchings {
		byEdge[b.edge] = i
	}

	var queries []*Query
	choice := make([]int, len(branchings))
	for {
		branch, ok, err := branchQuery(query, branchings, byEdge, choice, nodeTypes)
		if err != nil {
			return nil, err
		}
		if ok {
			if len(queries) == maxBranches {
				return nil, planErrorf(query.Pattern.Edges[branchings[0].edge].Pos,
					"these relationships of several relation types make more than %d choices of relation types "+
						"to read; name fewer relation types, or split the query", maxBranches)
			}
			queries = append(queries, branch)
		}
		// The next choice, counting the last relationship fastest.
		i := len(choice) - 1
		for ; i >= 0; i-- {
			choice[i]++
			if choice[i] < choices[i] {
				break
			}
			choice[i] = 0
		}
		if i < 0 {
			return queries, nil
		}
	}
}

// branchQuery writes one choice of relation types. ok is false for a choice
// that matches nothing.
func branchQuery(query *Query, branchings []branching, byEdge map[int]int, choice []int,
	nodeTypes []*interfaces.ObjectType) (*Query, bool, error) {
	branch := copyPattern(query)
	edges := branch.Pattern.Edges
	found := func(edge int) bool {
		at, branched := byEdge[edge]
		return !branched || choice[at] < len(branchings[at].types)
	}

	// The optional relationships found under a relation type are required,
	// with every optional node they hang off.
	required := map[int]bool{}
	for i, b := range branchings {
		if !b.optional || choice[i] == len(b.types) {
			continue
		}
		for edge := b.edge; edge >= 0; {
			required[edge] = true
			anchor := edges[edge].Left
			if anchor == edges[edge].OptionalNode {
				anchor = edges[edge].Right
			}
			edge = -1
			if !branch.Pattern.Nodes[anchor].Optional {
				break
			}
			for j, other := range edges {
				if other.Optional && other.OptionalNode == anchor {
					edge = j
				}
			}
			if edge >= 0 && !found(edge) {
				return nil, false, nil
			}
		}
	}

	var absent []Predicate
	for i, b := range branchings {
		edge := &edges[b.edge]
		edge.Alternatives = nil
		if choice[i] < len(b.types) {
			edge.Type = b.types[choice[i]]
			continue
		}
		// Found under none: the node is looked for under every relation type,
		// each from a node of its own, and every one of them is missing.
		edge.Type = b.types[0]
		node := branch.Pattern.Nodes[edge.OptionalNode]
		keys := nodeTypes[edge.OptionalNode].PrimaryKeys
		if len(keys) == 0 {
			return nil, false, planErrorf(edge.Pos,
				"the object type %q has no primary key, which an OPTIONAL MATCH over several relation types "+
					"needs to tell a node it found from one it did not", nodeTypes[edge.OptionalNode].OTID)
		}
		absent = append(absent, NullCheck{Property: PropertyRef{Variable: node.Variable, Property: keys[0]}, Pos: edge.Pos})
		for _, relationType := range b.types[1:] {
			look := node
			look.Variable = freshVariable(branch.Pattern, node.Variable)
			look.Anonymous = true
			lookEdge := *edge
			lookEdge.Type, lookEdge.Variable = relationType, ""
			lookEdge.Conditions = make([]Predicate, len(edge.Conditions))
			for c, condition := range edge.Conditions {
				renamed, err := renamePredicate(condition, node.Variable, look.Variable)
				if err != nil {
					return nil, false, err
				}
				lookEdge.Conditions[c] = renamed
			}
			index := len(branch.Pattern.Nodes)
			if lookEdge.Left == edge.OptionalNode {
				lookEdge.Left = index
			} else {
				lookEdge.Right = index
			}
			lookEdge.OptionalNode = index
			branch.Pattern.Nodes = append(branch.Pattern.Nodes, look)
			edges = append(edges, lookEdge)
			edge = &edges[b.edge]
			absent = append(absent, NullCheck{Property: PropertyRef{Variable: look.Variable, Property: keys[0]}, Pos: edge.Pos})
		}
	}
	for edge := range required {
		edges[edge].Optional = false
		branch.Pattern.Nodes[edges[edge].OptionalNode].Optional = false
	}
	branch.Pattern.Edges = edges
	if len(absent) > 0 {
		conditions := absent
		if branch.Where != nil {
			conditions = append([]Predicate{branch.Where}, absent...)
		}
		branch.Where = LogicalOperator{Operator: "AND", Operands: conditions}
		if len(conditions) == 1 {
			branch.Where = conditions[0]
		}
	}
	return branch, true, nil
}

// copyPattern copies a query so that its pattern can be changed.
func copyPattern(query *Query) *Query {
	copied := *query
	copied.Pattern = Pattern{
		Nodes: append([]NodeRef(nil), query.Pattern.Nodes...),
		Edges: append([]EdgeRef(nil), query.Pattern.Edges...),
	}
	return &copied
}

// freshVariable names a node a branch adds after the one it stands for, with
// a name no node of the pattern has.
func freshVariable(pattern Pattern, variable string) string {
	taken := map[string]bool{}
	for _, node := range pattern.Nodes {
		taken[node.Variable] = true
	}
	for n := 2; ; n++ {
		name := variable + "#" + strconv.Itoa(n)
		if !taken[name] {
			return name
		}
	}
}

// renamePredicate writes a condition over another node: every property of
// variable is read from to instead.
func renamePredicate(predicate Predicate, variable, to string) (Predicate, error) {
	ref := func(p PropertyRef) PropertyRef {
		if p.Variable == variable {
			p.Variable = to
		}
		return p
	}
	switch node := predicate.(type) {
	case Comparison:
		node.Left = ref(node.Left)
		return node, nil
	case PropertyComparison:
		node.Left, node.Right = ref(node.Left), ref(node.Right)
		return node, nil
	case ExpressionComparison:
		left, err := renameExpression(node.Left, variable, to)
		if err != nil {
			return nil, err
		}
		right, err := renameExpression(node.Right, variable, to)
		if err != nil {
			return nil, err
		}
		node.Left, node.Right = left, right
		return node, nil
	case ExpressionStringMatch:
		left, err := renameExpression(node.Left, variable, to)
		if err != nil {
			return nil, err
		}
		node.Left = left
		return node, nil
	case NullCheck:
		node.Property = ref(node.Property)
		return node, nil
	case Membership:
		node.Property = ref(node.Property)
		return node, nil
	case StringMatch:
		node.Property = ref(node.Property)
		return node, nil
	case Negation:
		operand, err := renamePredicate(node.Operand, variable, to)
		if err != nil {
			return nil, err
		}
		node.Operand = operand
		return node, nil
	case LogicalOperator:
		operands := make([]Predicate, len(node.Operands))
		for i, operand := range node.Operands {
			renamed, err := renamePredicate(operand, variable, to)
			if err != nil {
				return nil, err
			}
			operands[i] = renamed
		}
		node.Operands = operands
		return node, nil
	case NeverMatches:
		return node, nil
	default:
		return nil, planErrorf(predicate.predicatePosition(),
			"this condition in an OPTIONAL MATCH over several relation types is not supported; "+
				"write the OPTIONAL MATCH once per relation type")
	}
}

func renameExpression(value Expression, variable, to string) (Expression, error) {
	switch node := value.(type) {
	case PropertyRef:
		if node.Variable == variable {
			node.Variable = to
		}
		return node, nil
	case Literal, ParameterRef, CarriedValue:
		return node, nil
	case Arithmetic:
		left, err := renameExpression(node.Left, variable, to)
		if err != nil {
			return nil, err
		}
		right, err := renameExpression(node.Right, variable, to)
		if err != nil {
			return nil, err
		}
		node.Left, node.Right = left, right
		return node, nil
	case Negative:
		operand, err := renameExpression(node.Operand, variable, to)
		if err != nil {
			return nil, err
		}
		node.Operand = operand
		return node, nil
	default:
		return nil, planErrorf(value.expressionPosition(),
			"this value in an OPTIONAL MATCH over several relation types is not supported; "+
				"write the OPTIONAL MATCH once per relation type")
	}
}

// joinBranches puts the branches under the plan of the query as written. Its
// tables gain those only some branches read, each at an index of its own, so
// that a row of any branch is a row of the plan; and a graph value a branch
// builds its own way -- a relationship of the branch's relation type -- is
// chosen per row.
func joinBranches(plan *Plan, branches []*Plan, nodes int) error {
	plan.Branches = make([]PlanBranch, len(branches))
	for i, branch := range branches {
		if len(branch.Select) != len(plan.Select) || len(branch.GroupBy) != len(plan.GroupBy) {
			return fmt.Errorf("branch %d returns %d columns, the query %d", i, len(branch.Select), len(plan.Select))
		}
		tables := make([]int, len(branch.Tables))
		for local, table := range branch.Tables {
			if local < nodes {
				tables[local] = local
				continue
			}
			tables[local] = len(plan.Tables)
			table.Alias = "t" + strconv.Itoa(len(plan.Tables))
			table.BranchOnly = true
			plan.Tables = append(plan.Tables, table)
		}
		plan.Branches[i] = PlanBranch{Plan: branch, Tables: tables}
		plan.Properties = append(plan.Properties, branch.Properties...)
		plan.SQLOnly = plan.SQLOnly || branch.SQLOnly
		plan.SQLPreferred = plan.SQLPreferred || branch.SQLPreferred
	}
	choose := func(columns []PlanColumn, ofBranch func(*Plan) []PlanColumn) {
		for j := range columns {
			if columns[j].Graph == nil {
				continue
			}
			values := make([]PlanGraph, len(plan.Branches))
			for i, branch := range plan.Branches {
				values[i] = remapGraph(ofBranch(branch.Plan)[j].Graph, branch.Tables)
			}
			columns[j].Graph = chooseGraph(values)
		}
	}
	choose(plan.Select, func(branch *Plan) []PlanColumn { return branch.Select })
	choose(plan.GroupBy, func(branch *Plan) []PlanColumn { return branch.GroupBy })
	return nil
}

// chooseGraph is one graph value for the branches' own: the same value where
// they agree, and a choice per row where they do not. A map or collect is
// chosen field by field and inside, so a collect gathers each row's own.
func chooseGraph(values []PlanGraph) PlanGraph {
	same := true
	for _, value := range values[1:] {
		same = same && reflect.DeepEqual(value, values[0])
	}
	if same {
		return values[0]
	}
	switch first := values[0].(type) {
	case PlanGraphMap:
		fields := make([]PlanGraph, len(first.Values))
		for k := range first.Values {
			field := make([]PlanGraph, len(values))
			for i, value := range values {
				field[i] = value.(PlanGraphMap).Values[k]
			}
			fields[k] = chooseGraph(field)
		}
		return PlanGraphMap{Keys: first.Keys, Values: fields}
	case PlanGraphCollect:
		arguments := make([]PlanGraph, len(values))
		for i, value := range values {
			arguments[i] = value.(PlanGraphCollect).Argument
		}
		return PlanGraphCollect{Argument: chooseGraph(arguments)}
	default:
		return PlanGraphChoice{Values: values}
	}
}

// remapGraph reads a graph value of a branch from the branched plan's tables.
func remapGraph(value PlanGraph, tables []int) PlanGraph {
	identity := func(id PlanIdentity) PlanIdentity {
		id.Table = tables[id.Table]
		return id
	}
	switch node := value.(type) {
	case PlanNodeValue:
		node.Table = tables[node.Table]
		node.Identity = identity(node.Identity)
		return node
	case PlanRelationValue:
		node.Source, node.Target = identity(node.Source), identity(node.Target)
		basis := make([]PlanRelationKey, len(node.Basis))
		for i, key := range node.Basis {
			key.SourceTable, key.TargetTable = tables[key.SourceTable], tables[key.TargetTable]
			basis[i] = key
		}
		node.Basis = basis
		return node
	case PlanGraphProperty:
		node.Table = tables[node.Table]
		return node
	case PlanGraphMap:
		fields := make([]PlanGraph, len(node.Values))
		for i, field := range node.Values {
			fields[i] = remapGraph(field, tables)
		}
		node.Values = fields
		return node
	case PlanGraphCollect:
		node.Argument = remapGraph(node.Argument, tables)
		return node
	default:
		return value
	}
}

// branchOf reads the branch a row came from.
func branchOf(s scope) (int, error) {
	switch value := s.column(0, branchColumn).(type) {
	case int:
		return value, nil
	case nil:
		return 0, fmt.Errorf("a row of a branched plan says no branch")
	default:
		branch, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(value)))
		if err != nil {
			return 0, fmt.Errorf("a row of a branched plan names branch %v", value)
		}
		return branch, nil
	}
}
