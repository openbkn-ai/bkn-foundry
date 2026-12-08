// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"sort"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// A relationship of any type, as in
//
//	MATCH (s:document)-[:document_has_block]->(t:block) WHERE s.id = $doc
//	OPTIONAL MATCH (t)-[]-(y)
//	RETURN t.id AS t_id, count(y) AS degree ORDER BY degree DESC LIMIT 50
//
// is accepted for one thing: counting the neighbours of a node over every
// relation type, its degree. Every relationship is a join to one table here, so
// a relationship of any type is not one statement. expandUntyped writes the
// query once per relation type that can reach the node, each part a query of
// its own with that type and the object type at its other end, and the counts
// the parts return are added up per group (UnionSum). Because a count over a
// union of relationships is the sum of the counts over each, the answer is the
// one the query asks for; anything that is not a count would not add up, and is
// refused.

// maxSumParts bounds the statements one degree query sends: one per relation
// type that reaches the node.
const maxSumParts = 20

// untypedShapeHint is the error for a relationship without a type that is not
// in the one shape expandUntyped accepts.
const untypedShapeHint = "a relationship without a type is accepted only to count the neighbours of a node, " +
	"as in OPTIONAL MATCH (t)-[]-(y) RETURN t.id AS id, count(y) AS degree; " +
	"name the relation type, as in -[:RELATION]->, for anything else"

// UnionSum says the parts of a UNION ALL are one count split by relation type:
// rows with equal Keys are one group, whose Counts are added up. OrderBy, Skip
// and Limit then apply to the groups. Keys and Counts index the columns every
// part returns.
type UnionSum struct {
	Keys    []int
	Counts  []int
	OrderBy []SumOrder
	Skip    *int64
	Limit   *int64
	// Empty says no relation type reaches the node under a MATCH, so no row
	// matches; the one part is read only for its columns.
	Empty bool
}

// SumOrder sorts the groups by one returned column.
type SumOrder struct {
	Column     int
	Descending bool
}

// untypedEdges lists the relationships of a pattern written without a type.
func untypedEdges(pattern Pattern) []int {
	var edges []int
	for i, edge := range pattern.Edges {
		if edge.Type == "" {
			edges = append(edges, i)
		}
	}
	return edges
}

// hasUntyped tells whether the query or any stage of it writes a relationship
// without a type.
func hasUntyped(query *Query) bool {
	if len(untypedEdges(query.Pattern)) > 0 {
		return true
	}
	for _, stage := range query.stages() {
		if hasUntyped(stage) {
			return true
		}
	}
	return false
}

// degreeShape is what expandUntyped reads off an accepted query.
type degreeShape struct {
	edge      int // the relationship without a type
	near, far int // its two ends: the node counted from, and the neighbour
	keys      []int
	counts    []int
	order     []SumOrder
}

// untypedNeighbourTypes lists the object types a degree query may reach on the
// far end of its relationship without a type, so that the caller's property
// levels for them can be loaded before the query is expanded. It returns
// nothing for a query without such a relationship, and leaves refusing a
// query it does not accept to expandUntyped.
func untypedNeighbourTypes(query *Query, schema *Schema) []*interfaces.ObjectType {
	shape, err := readDegreeShape(query)
	if err != nil || shape == nil {
		return nil
	}
	candidates, err := neighbourRelations(query, shape, schema)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var types []*interfaces.ObjectType
	for _, candidate := range candidates {
		if !seen[candidate.far.OTID] {
			seen[candidate.far.OTID] = true
			types = append(types, candidate.far)
		}
	}
	return types
}

// expandUntyped rewrites a degree query as a UNION ALL with a UnionSum, one
// part per relation type that reaches the counted node. A query without a
// relationship of any type comes back as it is. The caller's property levels
// for the neighbour object types must already be loaded, so that a property
// they may not see counts as one the object type does not have.
func expandUntyped(query *Query, schema *Schema) (*Query, error) {
	shape, err := readDegreeShape(query)
	if err != nil || shape == nil {
		return query, err
	}
	candidates, err := neighbourRelations(query, shape, schema)
	if err != nil {
		return nil, err
	}
	optional := query.Pattern.Edges[shape.edge].Optional

	var parts []*Query
	for _, candidate := range candidates {
		counted, ok := countedProperty(query, shape, candidate.far, schema)
		if !ok {
			if !optional {
				return nil, planErrorf(query.Pattern.Edges[shape.edge].Pos,
					"%s has no property %q to count; count the neighbour itself, as in count(%s), "+
						"or write OPTIONAL MATCH, which counts a missing property as 0",
					schema.objectTypeName(candidate.far.OTID), counted, query.Pattern.Nodes[shape.far].Variable)
			}
			// Under OPTIONAL MATCH a property the neighbour does not have is
			// null, which count skips: this relation type adds nothing.
			continue
		}
		parts = append(parts, typedPart(query, shape, candidate))
	}
	empty := false
	if len(parts) == 0 {
		// No relation type reaches the node. Under OPTIONAL MATCH every
		// counted node has 0; under MATCH nothing matches.
		parts = append(parts, zeroPart(query, shape))
		empty = !optional
	}
	if len(parts) > maxSumParts {
		return nil, planErrorf(query.Pattern.Edges[shape.edge].Pos,
			"%d relation types reach this node, more than the %d a count over every relation type reads; "+
				"give the neighbour a label, as in (y:ObjectType), to count fewer",
			len(parts), maxSumParts)
	}
	return &Query{Union: &Union{Parts: parts, All: true, Sum: &UnionSum{
		Keys: shape.keys, Counts: shape.counts, OrderBy: shape.order, Skip: query.Skip, Limit: query.Limit,
		Empty: empty,
	}}}, nil
}

// readDegreeShape checks that a query with a relationship without a type is a
// degree query, and says which nodes and columns are which. It returns nil for
// a query without such a relationship.
func readDegreeShape(query *Query) (*degreeShape, error) {
	edges := untypedEdges(query.Pattern)
	for _, stage := range query.stages() {
		if hasUntyped(stage) {
			return nil, planErrorf(Position{}, "%s; it cannot be part of a UNION, a WITH or a pattern predicate",
				untypedShapeHint)
		}
	}
	if len(edges) == 0 {
		return nil, nil
	}
	edge := query.Pattern.Edges[edges[0]]
	if len(edges) > 1 {
		return nil, planErrorf(query.Pattern.Edges[edges[1]].Pos,
			"a query may hold one relationship without a type; name the relation type of the others")
	}
	if query.Union != nil || query.Intersection != nil || query.Carried != nil ||
		query.Grouped || len(query.GroupKeys) > 0 || query.Having != nil || len(query.Totals) > 0 {
		return nil, planErrorf(edge.Pos, "%s; it cannot be combined with WITH or UNION", untypedShapeHint)
	}
	if len(edge.Conditions) > 0 {
		return nil, planErrorf(edge.Pos, "%s; a condition on the neighbour is not supported, "+
			"because the neighbour may be of any object type", untypedShapeHint)
	}

	shape := &degreeShape{edge: edges[0]}
	counted := countedVariables(query.Return)
	switch {
	case edge.Optional:
		shape.far = edge.OptionalNode
	case query.Pattern.Nodes[edge.Right].Label == "" || (counted[query.Pattern.Nodes[edge.Right].Variable] &&
		!counted[query.Pattern.Nodes[edge.Left].Variable]):
		shape.far = edge.Right
	default:
		shape.far = edge.Left
	}
	shape.near = edge.Left
	if shape.far == edge.Left {
		shape.near = edge.Right
	}
	near, far := query.Pattern.Nodes[shape.near], query.Pattern.Nodes[shape.far]
	if near.Label == "" {
		return nil, planErrorf(near.Pos, "the first mention of a node must name its object type, as in (n:ObjectType); "+
			"only the neighbour a relationship without a type reaches may leave it out")
	}
	for i, node := range query.Pattern.Nodes {
		if node.Label == "" && i != shape.far {
			return nil, planErrorf(node.Pos, "the first mention of a node must name its object type, as in (n:ObjectType)")
		}
	}
	for i, other := range query.Pattern.Edges {
		if i != shape.edge && (other.Left == shape.far || other.Right == shape.far) {
			return nil, planErrorf(other.Pos, "%s; the neighbour cannot be on another relationship", untypedShapeHint)
		}
	}
	if far.Variable == "" || far.Anonymous {
		return nil, planErrorf(far.Pos, "%s; name the neighbour, as in (y), and count it", untypedShapeHint)
	}
	if mentions(query.Where, far.Variable) {
		return nil, planErrorf(edge.Pos, "%s; a condition on the neighbour is not supported, "+
			"because the neighbour may be of any object type", untypedShapeHint)
	}
	for _, other := range query.Pattern.Edges {
		for _, condition := range other.Conditions {
			if mentions(condition, far.Variable) {
				return nil, planErrorf(other.Pos, "%s; a condition on the neighbour is not supported", untypedShapeHint)
			}
		}
	}

	for i, projection := range query.Return {
		switch {
		case isNeighbourCount(projection, far.Variable):
			shape.counts = append(shape.counts, i)
		case projection.Aggregate != nil && projection.Aggregate.Function == "COUNT" &&
			projection.Aggregate.Property == nil && projection.Aggregate.Variable == "" &&
			projection.Aggregate.Argument == nil && !projection.Aggregate.Distinct:
			if edge.Optional {
				// count(*) counts the row an OPTIONAL MATCH keeps without a
				// neighbour, once for each relation type the parts read.
				return nil, planErrorf(projection.Pos,
					"count(*) under an OPTIONAL MATCH without a relation type would count a node with no "+
						"neighbours once per relation type; count the neighbour instead, as in count(%s)", far.Variable)
			}
			shape.counts = append(shape.counts, i)
		case projection.Aggregate != nil || projection.Value != nil || (projection.Expression != nil && containsAggregate(projection.Expression)):
			return nil, planErrorf(projection.Pos,
				"%s; only count(%s), count(%s.property) and count(*) add up across relation types",
				untypedShapeHint, far.Variable, far.Variable)
		case projectionMentions(projection, far.Variable):
			return nil, planErrorf(projection.Pos, "%s; the neighbour may be counted but not returned", untypedShapeHint)
		default:
			shape.keys = append(shape.keys, i)
		}
	}
	if len(shape.counts) == 0 {
		return nil, planErrorf(edge.Pos, "%s; return a count of the neighbour, as in count(%s)",
			untypedShapeHint, far.Variable)
	}
	for _, key := range query.OrderBy {
		column, ok := sortColumn(query.Return, key)
		if !ok {
			return nil, planErrorf(key.Pos,
				"a query that counts over every relation type sorts by the columns it returns; return the value and sort by its name")
		}
		shape.order = append(shape.order, SumOrder{Column: column, Descending: key.Descending})
	}
	return shape, nil
}

// countedVariables lists the variables RETURN counts, by node or by property.
func countedVariables(projections []Projection) map[string]bool {
	counted := map[string]bool{}
	for _, projection := range projections {
		if aggregate := projection.Aggregate; aggregate != nil && aggregate.Function == "COUNT" {
			if aggregate.Variable != "" {
				counted[aggregate.Variable] = true
			}
			if aggregate.Property != nil {
				counted[aggregate.Property.Variable] = true
			}
		}
	}
	return counted
}

// isNeighbourCount tells whether a column is count(y) or count(y.property),
// without DISTINCT: a neighbour reached over two relation types is two
// neighbours to the sum, so a distinct count would not add up.
func isNeighbourCount(projection Projection, variable string) bool {
	aggregate := projection.Aggregate
	if aggregate == nil || aggregate.Function != "COUNT" || aggregate.Distinct {
		return false
	}
	return aggregate.Variable == variable || (aggregate.Property != nil && aggregate.Property.Variable == variable)
}

func mentions(predicate Predicate, variable string) bool {
	if predicate == nil {
		return false
	}
	for _, ref := range predicateProperties(predicate) {
		if ref.Variable == variable {
			return true
		}
	}
	return false
}

func projectionMentions(projection Projection, variable string) bool {
	if projection.Property != nil && projection.Property.Variable == variable {
		return true
	}
	if projection.Expression != nil {
		for _, ref := range expressionProperties(projection.Expression) {
			if ref.Variable == variable {
				return true
			}
		}
	}
	return false
}

// sortColumn finds the returned column a sort key names: by its name, or by
// writing out the property or the count the column returns.
func sortColumn(projections []Projection, key SortKey) (int, bool) {
	for i, projection := range projections {
		switch {
		case key.Property == nil && key.Aggregate == nil && key.Expression == nil && key.Alias == projection.Alias:
			return i, true
		case key.Property != nil && projection.Property != nil && projection.Aggregate == nil &&
			key.Property.Variable == projection.Property.Variable && key.Property.Property == projection.Property.Property:
			return i, true
		case key.Aggregate != nil && projection.Aggregate != nil && key.Aggregate.String() == projection.Aggregate.String():
			return i, true
		}
	}
	return 0, false
}

// neighbourRelation is one relation type that reaches the counted node: the
// relation type, and the object type at its other end.
type neighbourRelation struct {
	relation *interfaces.RelationType
	far      *interfaces.ObjectType
}

// neighbourRelations lists, in relation type id order, the relation types the
// caller may read that join the counted node's object type to a neighbour the
// way the relationship's arrow reads, and to the neighbour's object type when
// it is labelled.
func neighbourRelations(query *Query, shape *degreeShape, schema *Schema) ([]neighbourRelation, error) {
	edge := query.Pattern.Edges[shape.edge]
	near, err := schema.ResolveLabel(query.Pattern.Nodes[shape.near].Label)
	if err != nil {
		return nil, planErrorf(query.Pattern.Nodes[shape.near].Pos, "%s", err.Error())
	}
	var wanted *interfaces.ObjectType
	if label := query.Pattern.Nodes[shape.far].Label; label != "" {
		if wanted, err = schema.ResolveLabel(label); err != nil {
			return nil, planErrorf(query.Pattern.Nodes[shape.far].Pos, "%s", err.Error())
		}
	}
	// Seen from the counted node: out says a relation type it is the source
	// of reaches a neighbour, in one it is the target of.
	out, in := true, true
	switch {
	case edge.Direction == Outgoing && shape.near == edge.Left, edge.Direction == Incoming && shape.near == edge.Right:
		in = false
	case edge.Direction == Incoming && shape.near == edge.Left, edge.Direction == Outgoing && shape.near == edge.Right:
		out = false
	}

	ids := make([]string, 0, len(schema.relationTypesByID))
	for id := range schema.relationTypesByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var found []neighbourRelation
	for _, id := range ids {
		rt := schema.relationTypesByID[id]
		var farID string
		switch {
		case out && rt.SourceObjectTypeID == near.OTID:
			farID = rt.TargetObjectTypeID
		case in && rt.TargetObjectTypeID == near.OTID:
			farID = rt.SourceObjectTypeID
		default:
			continue
		}
		far, visible := schema.objectTypesByID[farID]
		if !visible || (wanted != nil && wanted.OTID != far.OTID) {
			continue
		}
		found = append(found, neighbourRelation{relation: rt, far: far})
	}
	return found, nil
}

// countedProperty checks that every property RETURN counts on the neighbour
// is one the neighbour's object type has, for this caller. It returns the
// first that is not.
func countedProperty(query *Query, shape *degreeShape, far *interfaces.ObjectType, schema *Schema) (string, bool) {
	for _, column := range shape.counts {
		aggregate := query.Return[column].Aggregate
		if aggregate.Property == nil {
			continue
		}
		if _, err := schema.PropertyColumn(far, aggregate.Property.Property); err != nil {
			return aggregate.Property.Property, false
		}
	}
	return "", true
}

// typedPart is the query with the relationship given one relation type and
// the neighbour the object type at its other end. It returns every group, for
// UnionSum to add up and then sort and cut.
func typedPart(query *Query, shape *degreeShape, candidate neighbourRelation) *Query {
	part := partOf(query)
	part.Pattern.Edges[shape.edge].Type = candidate.relation.RTID
	part.Pattern.Nodes[shape.far].Label = candidate.far.OTID
	return part
}

// zeroPart is the query without the OPTIONAL MATCH, returning 0 for every
// count: what the counted nodes have when no relation type reaches them.
func zeroPart(query *Query, shape *degreeShape) *Query {
	part := partOf(query)
	nodes := make([]NodeRef, 0, len(part.Pattern.Nodes)-1)
	for i, node := range part.Pattern.Nodes {
		if i != shape.far {
			nodes = append(nodes, node)
		}
	}
	edges := make([]EdgeRef, 0, len(part.Pattern.Edges)-1)
	for i, edge := range part.Pattern.Edges {
		if i == shape.edge {
			continue
		}
		for _, end := range []*int{&edge.Left, &edge.Right, &edge.OptionalNode} {
			if *end > shape.far {
				*end--
			}
		}
		edges = append(edges, edge)
	}
	part.Pattern = Pattern{Nodes: nodes, Edges: edges}
	for _, column := range shape.counts {
		projection := part.Return[column]
		part.Return[column] = Projection{
			Value: GraphConstant{Literal: &Literal{Kind: LiteralInteger, Integer: 0, Pos: projection.Pos}, Pos: projection.Pos},
			Alias: projection.Alias, Pos: projection.Pos,
		}
	}
	return part
}

// partOf copies what a part changes, and drops the sorting and paging that
// apply to the sum: a part returns every group, up to the largest LIMIT.
func partOf(query *Query) *Query {
	part := *query
	part.Pattern = Pattern{
		Nodes: append([]NodeRef(nil), query.Pattern.Nodes...),
		Edges: append([]EdgeRef(nil), query.Pattern.Edges...),
	}
	part.Return = append([]Projection(nil), query.Return...)
	part.OrderBy, part.Skip, part.Limit, part.SkipParameter, part.LimitParameter = nil, nil, nil, nil, nil
	limit := int64(interfaces.CYPHER_MAX_LIMIT)
	part.Limit = &limit
	part.Distinct = false
	return &part
}
