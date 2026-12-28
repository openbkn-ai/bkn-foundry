// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/antlr4-go/antlr/v4"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// The parser accepts all of openCypher; this file decides what the compiler
// will actually run. Everything outside the subset is refused here, by name
// and with a position, so an author reads "OPTIONAL MATCH is not supported"
// rather than a syntax error or, worse, silently different results.

// Unsupported reports a construct that is valid openCypher but outside the
// subset this compiler implements.
type Unsupported struct {
	Pos     Position
	Feature string
	Detail  string
}

func (u *Unsupported) Error() string {
	msg := fmt.Sprintf("line %d:%d: %s is not supported", u.Pos.Line, u.Pos.Column, u.Feature)
	if u.Detail != "" {
		msg += ": " + u.Detail
	}
	return msg
}

func positionOf(ctx antlr.ParserRuleContext) Position {
	token := ctx.GetStart()
	if token == nil {
		return Position{}
	}
	return Position{Line: token.GetLine(), Column: token.GetColumn()}
}

func unsupported(ctx antlr.ParserRuleContext, feature string) error {
	return &Unsupported{Pos: positionOf(ctx), Feature: feature}
}

func unsupportedf(ctx antlr.ParserRuleContext, feature, detail string, args ...any) error {
	return &Unsupported{Pos: positionOf(ctx), Feature: feature, Detail: fmt.Sprintf(detail, args...)}
}

// unsupportedAt is unsupportedf for a construct the reader already reduced to
// its own terms, where a parse tree node is no longer at hand.
func unsupportedAt(pos Position, feature, detail string, args ...any) error {
	return &Unsupported{Pos: pos, Feature: feature, Detail: fmt.Sprintf(detail, args...)}
}

// Analyze reads a parse tree as a query in the supported subset.
func Analyze(tree parsing.IOC_CypherContext) (*Query, error) {
	statement := tree.OC_Statement()
	if statement == nil {
		return nil, &Unsupported{Feature: "empty query"}
	}
	regular := statement.OC_Query().OC_RegularQuery()
	if regular == nil {
		return nil, unsupported(statement.OC_Query(), "procedure calls")
	}
	unions := regular.AllOC_Union()
	if len(unions) == 0 {
		return analyzeSingle(regular.OC_SingleQuery())
	}
	first, err := analyzeSingle(regular.OC_SingleQuery())
	if err != nil {
		return nil, err
	}
	union := &Union{Parts: []*Query{first}, All: unions[0].ALL() != nil}
	for _, next := range unions {
		// openCypher does not let the two be mixed: which rows repeat would
		// depend on the order the parts are put together in.
		if (next.ALL() != nil) != union.All {
			return nil, unsupportedf(next, "mixing UNION and UNION ALL", "write UNION ALL between every part, or UNION between every part")
		}
		part, err := analyzeSingle(next.OC_SingleQuery())
		if err != nil {
			return nil, err
		}
		union.Parts = append(union.Parts, part)
	}
	return &Query{Union: union}, nil
}

// analyzeSingle reads one query: a part of a UNION, or the whole query.
func analyzeSingle(single parsing.IOC_SingleQueryContext) (*Query, error) {
	if multi := single.OC_MultiPartQuery(); multi != nil {
		return analyzeMultiPart(multi)
	}
	part := single.OC_SinglePartQuery()
	returning, err := readOnlyReturn(part)
	if err != nil {
		return nil, err
	}
	query, err := analyzeReading(part.AllOC_ReadingClause(), part, nameScope{})
	if err != nil {
		return nil, err
	}
	if err := analyzeProjectionBody(query, returning.OC_ProjectionBody(), nil); err != nil {
		return nil, err
	}
	return query, nil
}

// readOnlyReturn checks that the last part of a query writes nothing and
// returns something.
func readOnlyReturn(part parsing.IOC_SinglePartQueryContext) (parsing.IOC_ReturnContext, error) {
	if updating := part.AllOC_UpdatingClause(); len(updating) > 0 {
		// The subset is read-only by construction, not by permission check, so
		// a write clause is refused before anything is bound or generated.
		return nil, unsupportedf(updating[0], "writing", "this interface only runs read-only queries")
	}
	returning := part.OC_Return()
	if returning == nil {
		return nil, unsupportedf(part, "a query without RETURN", "add a RETURN clause")
	}
	return returning, nil
}

// analyzeReading reads MATCH clauses into a pattern and its conditions, with
// the names an earlier WITH introduced resolved.
func analyzeReading(reading []parsing.IOC_ReadingClauseContext, at antlr.ParserRuleContext, scope nameScope) (*Query, error) {
	if len(reading) == 0 {
		return nil, unsupportedf(at, "a query without MATCH", "add a MATCH clause")
	}

	query := &Query{}
	builder := newPatternBuilder()
	for name, binding := range scope {
		if binding.label != "" {
			builder.carried[name] = binding
		}
	}
	var inline []Predicate
	var lastMatch parsing.IOC_MatchContext

	// Several MATCH clauses describe one shape, the same way several
	// comma-separated paths inside one MATCH do: a variable written in both
	// is the same node, so they meet at it rather than multiplying.
	for _, clause := range reading {
		match := clause.OC_Match()
		if match == nil {
			if clause.OC_Unwind() != nil {
				return nil, unwindError(clause)
			}
			return nil, unsupported(clause, "procedure calls")
		}
		if match.OPTIONAL() != nil {
			if err := builder.addCarriedNodes(match); err != nil {
				return nil, err
			}
			if err := builder.addOptionalMatch(match); err != nil {
				return nil, err
			}
			lastMatch = match
			continue
		}
		if err := builder.addPattern(match.OC_Pattern()); err != nil {
			return nil, err
		}
		if where := match.OC_Where(); where != nil {
			written, err := analyzePredicate(where.OC_Expression())
			if err != nil {
				return nil, err
			}
			inline = append(inline, written)
		}
		lastMatch = match
	}
	query.Pattern = builder.pattern
	inline = append(builder.inline, inline...)

	// Conditions from the pattern and from WHERE mean the same thing and are
	// joined the way Cypher joins them.
	query.Where = combine("AND", inline, positionOf(lastMatch))
	if err := refuseBareNullChecks(query.Where); err != nil {
		return nil, err
	}
	if err := scope.resolve(query); err != nil {
		return nil, err
	}
	if err := refuseRequiredUseOfOptional(query); err != nil {
		return nil, err
	}
	return query, nil
}

// refuseRequiredUseOfOptional keeps what an OPTIONAL MATCH introduced out of
// everything that would require it: a later MATCH that walks through it, or a
// WHERE that tests it. Either one is an inner condition over an outer join, so
// the rows the OPTIONAL MATCH set out to keep would be dropped again -- quietly,
// and exactly where the author asked for the opposite.
func refuseRequiredUseOfOptional(query *Query) error {
	optional := map[string]NodeRef{}
	for _, node := range query.Pattern.Nodes {
		if node.Optional && node.Variable != "" {
			optional[node.Variable] = node
		}
	}
	if len(optional) == 0 {
		return nil
	}
	for _, edge := range query.Pattern.Edges {
		if edge.Optional {
			continue
		}
		for _, side := range [2]int{edge.Left, edge.Right} {
			if node := query.Pattern.Nodes[side]; node.Optional {
				return requiredOptionalError(edge.Pos, node)
			}
		}
	}
	for _, ref := range predicateProperties(query.Where) {
		if node, isOptional := optional[ref.Variable]; isOptional {
			return requiredOptionalError(ref.Pos, node)
		}
	}
	return nil
}

func requiredOptionalError(pos Position, node NodeRef) error {
	name := node.Variable
	if name == "" || node.Anonymous {
		name = "the node " + node.Label
	} else {
		name = "\"" + name + "\""
	}
	return unsupportedAt(pos, "requiring what an OPTIONAL MATCH introduced",
		"%s may be missing, so a MATCH or a WHERE over it would drop the rows the OPTIONAL MATCH keeps", name)
}

// predicateProperties lists every property a condition reads, which is how a
// stage that cares about where a variable came from finds the mentions of it.
func predicateProperties(predicate Predicate) []PropertyRef {
	switch node := predicate.(type) {
	case nil:
		return nil
	case Comparison:
		return []PropertyRef{node.Left}
	case NullCheck:
		return []PropertyRef{node.Property}
	case Membership:
		return []PropertyRef{node.Property}
	case StringMatch:
		return []PropertyRef{node.Property}
	case ExpressionStringMatch:
		return expressionProperties(node.Left)
	case ExpressionComparison:
		return append(expressionProperties(node.Left), expressionProperties(node.Right)...)
	case PropertyComparison:
		return []PropertyRef{node.Left, node.Right}
	case SemiJoin:
		return []PropertyRef{node.Outer}
	case Negation:
		return predicateProperties(node.Operand)
	case LogicalOperator:
		var refs []PropertyRef
		for _, operand := range node.Operands {
			refs = append(refs, predicateProperties(operand)...)
		}
		return refs
	default:
		return nil
	}
}

// patternBuilder collects everything the MATCH clauses describe into one
// pattern. It exists because a variable written twice means one node: the
// second mention joins to the first rather than introducing another table,
// and that is true across comma-separated parts and across MATCH clauses
// alike.
type patternBuilder struct {
	pattern   Pattern
	inline    []Predicate
	nodeOf    map[string]int
	anonymous int
	// clause counts the MATCH clauses read so far, and stamps the
	// relationships each one writes. Nodes are deliberately not stamped: a
	// variable is one node wherever it is written, which is what makes several
	// MATCH clauses one shape.
	clause int
	// carried holds the nodes a carried stage passed on, which a MATCH may
	// name without writing their label again.
	carried map[string]*nameBinding
}

func newPatternBuilder() *patternBuilder {
	return &patternBuilder{nodeOf: map[string]int{}, carried: map[string]*nameBinding{}}
}

// addPattern reads one MATCH's worth of comma-separated paths. Everything it
// reads belongs to one clause, which is what the uniqueness rule is scoped to.
func (b *patternBuilder) addPattern(ctx parsing.IOC_PatternContext) error {
	defer func() { b.clause++ }()
	for _, part := range ctx.AllOC_PatternPart() {
		if part.OC_Variable() != nil {
			return unsupported(part, "path variables")
		}
		element := part.OC_AnonymousPatternPart().OC_PatternElement()
		// A parenthesized pattern element wraps the real one; unwrap to the node.
		for element.OC_NodePattern() == nil {
			element = element.OC_PatternElement()
		}
		if err := b.addPath(element); err != nil {
			return err
		}
	}
	return nil
}

// addCarriedNodes puts the nodes a WITH passed on into the pattern before an
// OPTIONAL MATCH reads it, as if a MATCH had named them again: they are found
// already, and the clause may only attach something to them. One the stage may
// have left null is refused, since matching it again would drop the row that
// the OPTIONAL MATCH has to keep.
func (b *patternBuilder) addCarriedNodes(match parsing.IOC_MatchContext) error {
	names := make([]string, 0, len(b.carried))
	for name := range b.carried {
		if _, named := b.nodeOf[name]; !named {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if b.carried[name].nullable {
			return unsupportedf(match, "an OPTIONAL MATCH after a WITH that passes on a node that may be missing",
				"%s comes from an OPTIONAL MATCH itself; name it in a MATCH after the WITH to drop the rows without one, "+
					"or write both OPTIONAL MATCH clauses before the WITH", name)
		}
		b.nodeOf[name] = len(b.pattern.Nodes)
		b.pattern.Nodes = append(b.pattern.Nodes, NodeRef{Variable: name, Label: b.carried[name].label, Pos: positionOf(match)})
	}
	if len(names) > 0 {
		b.clause++
	}
	return nil
}

// addOptionalMatch reads one OPTIONAL MATCH. The subset accepts the shape a
// left join has and no more: one relationship attaching one new node to
// something an earlier clause already found. A wider optional pattern matches
// as a whole or not at all -- two hops where the second fails leave the first
// unbound too -- and a flat list of joins cannot say that, so it is refused
// rather than approximated into something that quietly returns other rows.
//
// What the clause writes beside the relationship, its WHERE and any inline
// property map, moves onto the relationship. Those conditions decide whether
// the optional node is found, not whether the row survives: that is the
// difference between an ON and a WHERE, and it is the whole point of the
// clause.
func (b *patternBuilder) addOptionalMatch(match parsing.IOC_MatchContext) error {
	if b.clause == 0 {
		return unsupportedf(match, "a query that starts with OPTIONAL MATCH",
			"an OPTIONAL MATCH attaches to what an earlier clause found; write the first clause as MATCH")
	}
	edgesBefore, nodesBefore, inlineBefore := len(b.pattern.Edges), len(b.pattern.Nodes), len(b.inline)

	if err := b.addPattern(match.OC_Pattern()); err != nil {
		return err
	}
	switch written := len(b.pattern.Edges) - edgesBefore; {
	case written == 0:
		return unsupportedf(match, "an OPTIONAL MATCH over anything but one relationship",
			"an OPTIONAL MATCH may hold exactly one relationship, got 0; write the relationship "+
				"that ties its new node to a node an earlier clause found, as in OPTIONAL MATCH (a)-[:R]->(b)")
	case written > 1:
		// Name the rewrite, so whoever wrote the query -- often a model -- can
		// fix it in one step. It is not the same query: b stays bound when
		// no c is found, which is what a caller reaching for related rows
		// usually wants, and the hint says so.
		return unsupportedf(match, "an OPTIONAL MATCH over anything but one relationship",
			"an OPTIONAL MATCH may hold exactly one relationship, got %d; write one OPTIONAL MATCH per "+
				"relationship, each starting from a node already found, as in "+
				"OPTIONAL MATCH (a)-[:R1]->(b) OPTIONAL MATCH (b)-[:R2]->(c), which keeps b when no c is found",
			written)
	}
	switch introduced := len(b.pattern.Nodes) - nodesBefore; {
	case introduced == 0:
		return unsupportedf(match, "an OPTIONAL MATCH that introduces no node",
			"both ends of this relationship are already matched, so there is nothing for it to leave missing")
	case introduced > 1:
		return unsupportedf(match, "an OPTIONAL MATCH that introduces more than one node",
			"an OPTIONAL MATCH must attach to a node an earlier clause already found, and may introduce one node of its own")
	}

	edge := &b.pattern.Edges[edgesBefore]
	node := nodesBefore
	if edge.Left != node && edge.Right != node {
		return unsupportedf(match, "an OPTIONAL MATCH whose new node is not on its relationship",
			"the node this clause introduces has to be an end of the relationship it writes")
	}
	b.pattern.Nodes[node].Optional = true
	edge.Optional, edge.OptionalNode = true, node
	edge.Conditions = append(edge.Conditions, b.inline[inlineBefore:]...)
	b.inline = b.inline[:inlineBefore]

	if where := match.OC_Where(); where != nil {
		written, err := analyzePredicate(where.OC_Expression())
		if err != nil {
			return err
		}
		edge.Conditions = append(edge.Conditions, written)
	}
	return refuseConstantConditions(edge)
}

// refuseConstantConditions turns away a condition written inside an OPTIONAL
// MATCH that reads no property at all.
//
// openCypher scopes a WHERE to the clause it is written on, so one written
// here decides what the optional match looks for and never which rows come
// back. That holds for a condition on an earlier node too: in `MATCH (s)
// OPTIONAL MATCH (s)<--(x) WHERE s.kind = 'a'` every s comes back, and x is
// looked for beside those of kind a only.
func refuseConstantConditions(edge *EdgeRef) error {
	for _, condition := range edge.Conditions {
		if len(predicateProperties(condition)) > 0 {
			continue
		}
		return unsupportedAt(condition.predicatePosition(),
			"a condition in an OPTIONAL MATCH that reads no property",
			"compare a property of a node, as in WHERE n.property = 1")
	}
	return nil
}

func (b *patternBuilder) addPath(element parsing.IOC_PatternElementContext) error {
	chains := element.AllOC_PatternElementChain()
	// A node at the end of a relationship of any type may leave its label
	// out: it stands for a neighbour of whatever type, which expandUntyped
	// settles per relation type.
	firstUntyped := false
	if len(chains) > 0 {
		first, err := analyzeRelationship(chains[0].OC_RelationshipPattern())
		if err != nil {
			return err
		}
		firstUntyped = first.Type == ""
	}
	left, err := b.addNode(element.OC_NodePattern(), firstUntyped)
	if err != nil {
		return err
	}

	for _, chain := range chains {
		edge, err := analyzeRelationship(chain.OC_RelationshipPattern())
		if err != nil {
			return err
		}
		right, err := b.addNode(chain.OC_NodePattern(), edge.Type == "")
		if err != nil {
			return err
		}
		if len(b.pattern.Edges) >= interfaces.CYPHER_MAX_PATH_LENGTH {
			// Every relationship is a join. The row limit bounds what comes
			// back, not what the database does to produce it, so the number of
			// relationships is bounded here instead.
			return unsupportedf(chain, "a pattern this large",
				"a pattern may hold at most %d relationships",
				interfaces.CYPHER_MAX_PATH_LENGTH)
		}
		edge.Left, edge.Right = left, right
		edge.Clause = b.clause
		b.pattern.Edges = append(b.pattern.Edges, *edge)
		left = right
	}
	return nil
}

// addNode returns the index of the node this pattern position refers to. A
// variable already seen names the node it named before -- that is how two
// paths become one shape -- and a label written again there has to agree with
// the one it was declared with.
func (b *patternBuilder) addNode(ctx parsing.IOC_NodePatternContext, untypedNeighbour bool) (int, error) {
	node, conditions, err := analyzeNode(ctx, b.anonymous)
	if err != nil {
		return 0, err
	}
	if node.Anonymous {
		b.anonymous++
	}

	if node.Variable != "" && !node.Anonymous {
		if existing, seen := b.nodeOf[node.Variable]; seen {
			declared := b.pattern.Nodes[existing]
			if node.Label != "" && node.Label != declared.Label {
				return 0, unsupportedf(ctx, "one variable with two labels",
					"%q is already %q here", node.Variable, declared.Label)
			}
			b.inline = append(b.inline, conditions...)
			return existing, nil
		}
	}
	if passed, carried := b.carried[node.Variable]; carried && node.Variable != "" && !node.Anonymous {
		if node.Label != "" && node.Label != passed.label {
			return 0, unsupportedf(ctx, "one variable with two labels",
				"%q is already %q here", node.Variable, passed.label)
		}
		node.Label = passed.label
	}
	if node.Label == "" && !untypedNeighbour {
		// A first mention has to say what it is: without a label there is no
		// object type, and without an object type there is no table to read.
		return 0, unsupportedf(ctx, "a node that names nothing",
			"the first mention of a node must name its object type, as in (n:ObjectType)")
	}

	if len(b.pattern.Nodes) >= interfaces.CYPHER_MAX_PATTERN_NODES {
		// Every node is a table. One that no relationship reaches is joined to
		// the rest by nothing at all, so it multiplies the rows the database
		// walks; an aggregate then leaves the trailing LIMIT with nothing to
		// cut. The relationship bound above does not see those nodes, so the
		// count of tables is bounded here.
		return 0, unsupportedf(ctx, "a pattern this large",
			"a pattern may name at most %d nodes",
			interfaces.CYPHER_MAX_PATTERN_NODES)
	}

	index := len(b.pattern.Nodes)
	b.pattern.Nodes = append(b.pattern.Nodes, *node)
	if node.Variable != "" {
		b.nodeOf[node.Variable] = index
	}
	b.inline = append(b.inline, conditions...)
	return index, nil
}

func analyzeNode(ctx parsing.IOC_NodePatternContext, index int) (*NodeRef, []Predicate, error) {
	node := &NodeRef{Pos: positionOf(ctx)}
	if variable := ctx.OC_Variable(); variable != nil {
		name, err := namedIdentifier(variable, "variable name")
		if err != nil {
			return nil, nil, err
		}
		node.Variable = name
	}

	var conditions []Predicate
	if properties := ctx.OC_Properties(); properties != nil {
		if node.Variable == "" {
			// An inline map on an anonymous node still has to name something
			// the planner can resolve. The name is unwritable in Cypher, so it
			// cannot collide with one the author chose.
			node.Variable = anonymousVariable(index)
			node.Anonymous = true
		}
		var err error
		conditions, err = analyzeInlineProperties(properties, node.Variable)
		if err != nil {
			return nil, nil, err
		}
	}

	labels := ctx.OC_NodeLabels()
	if labels == nil {
		// A node with no label may still be a second mention of one already
		// declared; the builder decides, because only it knows what came
		// before.
		return node, conditions, nil
	}
	all := labels.AllOC_NodeLabel()
	if len(all) != 1 {
		return nil, nil, unsupportedf(ctx, "multiple labels on one node",
			"a node maps to exactly one object type, got %d labels", len(all))
	}
	label, err := namedIdentifier(all[0].OC_LabelName(), "label")
	if err != nil {
		return nil, nil, err
	}
	node.Label = label
	return node, conditions, nil
}

// anonymousVariable names a node the query did not name. A backtick cannot
// appear unescaped in a Cypher identifier, so the name is unreachable from a
// query and cannot shadow one.
func anonymousVariable(index int) string {
	return "`anonymous-" + strconv.Itoa(index)
}

// analyzeInlineProperties reads (n:Label {a: 1, b: $b}) as the equalities it
// stands for. Cypher defines it as exactly that, and turning it into
// conditions here means the planner and the generator have one shape to
// handle rather than two.
func analyzeInlineProperties(ctx parsing.IOC_PropertiesContext, variable string) ([]Predicate, error) {
	if ctx.OC_Parameter() != nil {
		return nil, unsupportedf(ctx, "a parameter in place of a property map",
			"write the properties out, as in {name: $name}")
	}
	literal := ctx.OC_MapLiteral()
	if literal == nil {
		return nil, unsupported(ctx, "this property map")
	}

	keys := literal.AllOC_PropertyKeyName()
	values := literal.AllOC_Expression()
	conditions := make([]Predicate, 0, len(keys))
	for i, key := range keys {
		value, err := analyzeOperand(values[i])
		if err != nil {
			if value, err = nameOperand(values[i], err); err != nil {
				return nil, err
			}
		}
		if value.operand() == nil {
			return nil, unsupportedf(values[i], "a property map holding something other than a value",
				"inline properties take literals or parameters")
		}
		if value.literal != nil && value.literal.Kind == LiteralNull {
			return nil, unsupportedf(values[i], "null in a property map",
				"a null there matches nothing; write IS NULL in WHERE if that is the intent")
		}
		property, err := namedIdentifier(key, "property name")
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, Comparison{
			Left: PropertyRef{
				Variable: variable,
				Property: property,
				Pos:      positionOf(key),
			},
			Operator: "=",
			Right:    *value.operand(),
			Pos:      positionOf(key),
		})
	}
	return conditions, nil
}

func analyzeRelationship(ctx parsing.IOC_RelationshipPatternContext) (*EdgeRef, error) {
	edge := &EdgeRef{Pos: positionOf(ctx)}
	left, right := ctx.OC_LeftArrowHead() != nil, ctx.OC_RightArrowHead() != nil
	switch {
	case left && right:
		return nil, unsupportedf(ctx, "a relationship pointing both ways",
			"write either -[:TYPE]-> or <-[:TYPE]-")
	case right:
		edge.Direction = Outgoing
	case left:
		edge.Direction = Incoming
	default:
		edge.Direction = Undirected
	}

	detail := ctx.OC_RelationshipDetail()
	if detail == nil {
		// -- or --> with no brackets: a relationship of any type, which
		// expandUntyped accepts only for counting neighbours.
		return edge, nil
	}
	if variable := detail.OC_Variable(); variable != nil {
		name, err := namedIdentifier(variable, "relationship variable")
		if err != nil {
			return nil, err
		}
		edge.Variable = name
	}
	if detail.OC_RangeLiteral() != nil {
		return nil, unsupported(detail, "variable-length relationships")
	}
	if detail.OC_Properties() != nil {
		return nil, unsupportedf(detail, "inline property maps", "write the condition in WHERE instead")
	}

	types := detail.OC_RelationshipTypes()
	if types == nil {
		if edge.Variable != "" {
			return nil, unsupportedf(detail, "relationships without a type",
				"a relationship variable needs one relation type, as in -[r:RELATION]->; "+
					"to count the neighbours of a node over every relation type, write -[]- without a variable")
		}
		// -[]- : a relationship of any type; see expandUntyped.
		return edge, nil
	}
	// -[:A|B]-> is a relationship of either type. A type written twice is one
	// choice, as openCypher reads it.
	var written []string
	for _, name := range types.AllOC_RelTypeName() {
		relationshipType, err := namedIdentifier(name, "relationship type")
		if err != nil {
			return nil, err
		}
		if !slices.Contains(written, relationshipType) {
			written = append(written, relationshipType)
		}
	}
	edge.Type = written[0]
	if len(written) > 1 {
		edge.Alternatives = written
	}
	return edge, nil
}

// analyzeProjectionBody reads RETURN after a MATCH. passed is the scope there
// when an earlier WITH passed values on, which RETURN and ORDER BY may use
// beside the pattern.
func analyzeProjectionBody(query *Query, ctx parsing.IOC_ProjectionBodyContext, passed *withScope) error {
	values := passed.valueNames()
	query.Distinct = ctx.DISTINCT() != nil

	items := ctx.OC_ProjectionItems()
	if strings.HasPrefix(strings.TrimSpace(items.GetText()), "*") {
		// RETURN * would return whole nodes, and a node here is a row of a
		// table rather than a value the result format can carry.
		return unsupportedf(items, "RETURN *", "list the properties to return")
	}
	for _, item := range items.AllOC_ProjectionItem() {
		read := analyzeProjection
		if mentionsAny(item.OC_Expression(), values) {
			read = passed.returned
		} else if testsAggregate(item.OC_Expression()) {
			// Only what reads a WITH's groups reads an aggregate in a
			// condition, and RETURN groups the same way.
			read = matchedScope(query, nil).returned
		}
		projection, err := read(item.OC_Expression())
		if err != nil {
			return err
		}
		if variable := item.OC_Variable(); variable != nil {
			alias, err := namedIdentifier(variable, "column name")
			if err != nil {
				return err
			}
			projection.Alias = alias
		}
		query.Return = append(query.Return, *projection)
	}

	if order := ctx.OC_Order(); order != nil {
		for _, item := range order.AllOC_SortItem() {
			read := analyzeSortKey
			if mentionsAny(item.OC_Expression(), values) {
				read = func(ctx parsing.IOC_ExpressionContext) (*SortKey, error) { return passed.sortKey(ctx, query) }
			}
			key, err := read(item.OC_Expression())
			if err != nil {
				return err
			}
			key.Descending = item.DESCENDING() != nil || item.DESC() != nil
			query.OrderBy = append(query.OrderBy, *key)
		}
	}
	return analyzeRowWindow(query, ctx)
}

// analyzeRowCount reads SKIP and LIMIT: a non-negative integer, or a parameter
// that bindRowCounts replaces with one before the query is planned. Anything
// computed would have to be evaluated before the query is generated.
func analyzeRowCount(ctx parsing.IOC_ExpressionContext, clause string, count **int64, parameter **ParameterRef) error {
	value, err := analyzeOperand(ctx)
	if err != nil {
		return err
	}
	if value.parameter != nil && value.parameter.Temporal == "" {
		ref := *value.parameter
		*parameter = &ref
		return nil
	}
	if value.literal == nil || value.literal.Kind != LiteralInteger {
		return unsupportedf(ctx, "a non-integer "+clause, "%s takes an integer or a $parameter", clause)
	}
	if value.literal.Integer < 0 {
		return unsupportedf(ctx, "a negative "+clause, "%s must not be negative", clause)
	}
	integer := value.literal.Integer
	*count = &integer
	return nil
}

// bindRowCounts puts the values of SKIP $name and LIMIT $name in place, in the
// query and in each part of a UNION. A bound value follows the rules of one
// written in the query, a non-negative integer, and is bound before the LIMIT
// ceiling is checked, so it meets the same ceiling. Binding twice changes
// nothing: a count already in place is kept.
func bindRowCounts(query *Query, parameters map[string]any) error {
	if query.Union != nil {
		for _, part := range query.Union.Parts {
			if err := bindRowCounts(part, parameters); err != nil {
				return err
			}
		}
	}
	for _, slot := range []struct {
		clause    string
		parameter *ParameterRef
		count     **int64
	}{
		{"SKIP", query.SkipParameter, &query.Skip},
		{"LIMIT", query.LimitParameter, &query.Limit},
	} {
		if slot.parameter == nil || *slot.count != nil {
			continue
		}
		value, err := rowCountFromParameter(*slot.parameter, slot.clause, parameters)
		if err != nil {
			return err
		}
		*slot.count = &value
	}
	return nil
}

func rowCountFromParameter(parameter ParameterRef, clause string, parameters map[string]any) (int64, error) {
	supplied, ok := parameters[parameter.Name]
	if !ok {
		return 0, planErrorf(parameter.Pos, "parameter %q was not supplied", parameter.Name)
	}
	got := describeParameterValue(supplied)
	literal, err := literalFromParameter(supplied)
	if err == nil {
		if literal.Kind == LiteralInteger && literal.Integer >= 0 {
			return literal.Integer, nil
		}
		got = literal.describe()
	}
	return 0, planErrorf(parameter.Pos, "parameter %q is used as %s, which takes a non-negative integer; got %s",
		parameter.Name, clause, got)
}

// analyzeProjection reads one RETURN item: a property, an aggregate over one,
// or a value computed from those. The alias defaults to what was written,
// which is how Cypher names a column nobody named.
func analyzeProjection(ctx parsing.IOC_ExpressionContext) (*Projection, error) {
	if projection, ok, err := analyzeGraphProjection(ctx); ok || err != nil {
		return projection, err
	}
	if _, err := valueChain(ctx); err != nil {
		return analyzeConditionProjection(ctx)
	}
	if computed(ctx) {
		return analyzeComputedProjection(ctx)
	}
	if aggregate, ok, err := analyzeAggregate(ctx); err != nil {
		return nil, err
	} else if ok {
		return &Projection{Aggregate: aggregate, Alias: aggregate.String()}, nil
	}

	property, err := analyzePropertyRef(ctx)
	if err != nil {
		return nil, err
	}
	return &Projection{Property: property, Alias: property.String()}, nil
}

// analyzeConditionProjection reads a RETURN item that is a condition, which
// returns whether each row meets it. It is read exactly as WHERE reads one, so
// it accepts and refuses the same things.
func analyzeConditionProjection(ctx parsing.IOC_ExpressionContext) (*Projection, error) {
	predicate, err := analyzePredicate(ctx)
	if err != nil {
		return nil, err
	}
	// A bare name reads as a WITH's value only in WHERE; here it would
	// silently compare with nothing.
	if err := refuseNames(predicate); err != nil {
		return nil, err
	}
	return &Projection{
		Expression: ConditionValue{Predicate: predicate, Pos: positionOf(ctx)},
		Alias:      sourceText(ctx),
		Pos:        positionOf(ctx),
	}, nil
}

// analyzeSortKey reads one ORDER BY item. Besides a property it accepts the
// name of a returned column and an aggregate written out again, because with
// aggregates in RETURN those are the only ways to say what to sort by.
func analyzeSortKey(ctx parsing.IOC_ExpressionContext) (*SortKey, error) {
	if _, err := valueChain(ctx); err != nil {
		return nil, unsupportedf(ctx, "sorting by a condition",
			"return the condition with an alias, as in RETURN ... AS flag, and sort by the alias")
	}
	if computed(ctx) {
		value, err := analyzeExpression(ctx)
		if err != nil {
			return nil, err
		}
		switch value := value.(type) {
		case PropertyRef:
			return &SortKey{Property: &value, Pos: value.Pos}, nil
		case Aggregate:
			return &SortKey{Aggregate: &value, Pos: value.Pos}, nil
		case Arithmetic, Negative, CaseValue, Coalesce, ScalarFunction, DateShift, DateDiffDays:
		default:
			return nil, unsupportedf(ctx, "sorting by a constant", "sort by a property, an aggregate or a returned column")
		}
		if len(expressionProperties(value)) == 0 && !containsAggregate(value) {
			return nil, unsupportedf(ctx, "sorting by a constant", "sort by a property, an aggregate or a returned column")
		}
		return &SortKey{Expression: value, Pos: positionOf(ctx)}, nil
	}
	if aggregate, ok, err := analyzeAggregate(ctx); err != nil {
		return nil, err
	} else if ok {
		return &SortKey{Aggregate: aggregate, Pos: aggregate.Pos}, nil
	}

	if name, ok := bareVariable(ctx); ok {
		return &SortKey{Alias: name, Pos: positionOf(ctx)}, nil
	}

	property, err := analyzePropertyRef(ctx)
	if err != nil {
		return nil, err
	}
	return &SortKey{Property: property, Pos: property.Pos}, nil
}

// bareVariable reports a term that is nothing but a name. In ORDER BY that is
// a reference to a returned column; everywhere else it is a whole node, which
// the analyzer refuses.
func bareVariable(ctx parsing.IOC_ExpressionContext) (string, bool) {
	atom, ok := singleExpressionAtom(ctx)
	if !ok || len(atom.propertyLookups) > 0 {
		return "", false
	}
	variable := atom.atom.OC_Variable()
	if variable == nil {
		return "", false
	}
	name := identifier(variable.GetText())
	// The grammar allows a pair of backticks with nothing between them. An
	// empty name refers to nothing, so it is left for the property path to
	// refuse by name rather than taken as a reference.
	return name, name != ""
}

// aggregateFunctions are the ones whose SQL spelling is the same and whose
// meaning over a grouped result matches. Anything else stays a function call,
// which is refused.
var aggregateFunctions = map[string]string{
	"count": "COUNT",
	"sum":   "SUM",
	"avg":   "AVG",
	"min":   "MIN",
	"max":   "MAX",
}

// analyzeAggregate reads count(*), count(x.p), sum(x.p) and their DISTINCT
// forms. It reports whether the term was an aggregate at all, so a caller can
// fall through to reading a plain property.
func analyzeAggregate(ctx parsing.IOC_ExpressionContext) (*Aggregate, bool, error) {
	term, ok := singleExpressionAtom(ctx)
	if !ok {
		return nil, false, nil
	}
	if len(term.propertyLookups) > 0 {
		return nil, false, nil
	}
	return analyzeAggregateAtom(term.atom)
}

// analyzeAggregateAtom reads an atom that may be an aggregate. The argument is
// a property, or a value computed from properties: sum(o.price * o.quantity)
// is the usual way to total a line, and it is still one aggregate over one
// value per row.
func analyzeAggregateAtom(atom parsing.IOC_AtomContext) (*Aggregate, bool, error) {
	return readAggregateAtom(atom, func(ctx parsing.IOC_ExpressionContext) (string, Expression, error) {
		if computed(ctx) {
			value, err := analyzeExpression(ctx)
			return "", value, err
		}
		if variable, ok := bareVariable(ctx); ok {
			return variable, nil, nil
		}
		property, err := analyzePropertyRef(ctx)
		if err != nil {
			return "", nil, err
		}
		return "", *property, nil
	})
}

// readAggregateAtom reads an aggregate, leaving what it is over to argument: a
// node or relationship, by its variable, or a value.
func readAggregateAtom(atom parsing.IOC_AtomContext,
	argument func(parsing.IOC_ExpressionContext) (string, Expression, error)) (*Aggregate, bool, error) {
	// count(*) is its own shape in the grammar rather than a function call.
	if count := atom.COUNT(); count != nil {
		return &Aggregate{Function: "COUNT", Name: count.GetText(), Pos: positionOf(atom)}, true, nil
	}

	invocation := atom.OC_FunctionInvocation()
	if invocation == nil {
		return nil, false, nil
	}
	written := identifier(invocation.OC_FunctionName().GetText())
	name := strings.ToLower(written)
	function, isAggregate := aggregateFunctions[name]
	if !isAggregate {
		return nil, false, nil
	}

	arguments := invocation.AllOC_Expression()
	if len(arguments) != 1 {
		return nil, false, unsupportedf(invocation, "an aggregate over "+strconv.Itoa(len(arguments))+" arguments",
			"%s takes one property", name)
	}
	aggregate := &Aggregate{
		Function: function,
		Name:     written,
		Distinct: invocation.DISTINCT() != nil,
		Pos:      positionOf(invocation),
	}
	variable, value, err := argument(arguments[0])
	if err != nil {
		return nil, false, err
	}
	if variable != "" {
		if function != "COUNT" {
			return nil, false, unsupportedf(arguments[0], name+" over a whole node or relationship",
				"%s takes a value; aggregate a property of a node, as in %s(%s.property), "+
					"or count it with count(%s)", name, name, variable, variable)
		}
		aggregate.Variable = variable
		return aggregate, true, nil
	}
	if property, ok := value.(PropertyRef); ok {
		aggregate.Property = &property
		return aggregate, true, nil
	}
	if containsAggregate(value) {
		return nil, false, unsupportedf(arguments[0], "an aggregate inside an aggregate",
			"aggregate a property or a value computed from properties")
	}
	if len(expressionProperties(value)) == 0 {
		return nil, false, unsupportedf(arguments[0], "an aggregate over a constant",
			"aggregate a property or a value computed from properties")
	}
	aggregate.Argument, aggregate.ArgumentText = value, sourceText(arguments[0])
	return aggregate, true, nil
}

// computed reports whether a term is a value built from others rather than one
// written on its own: it carries an arithmetic operator, a minus in front of
// something other than a number, or parentheses. Anything else keeps the path
// it had before arithmetic existed, so the messages for what is still refused
// do not change.
func computed(ctx parsing.IOC_ExpressionContext) bool {
	sum, err := valueChain(ctx)
	if err != nil {
		return false
	}
	return computedSum(sum)
}

// computedSum is computed for one side of a comparison, where the grammar has
// already split the operator off.
func computedSum(sum parsing.IOC_AddOrSubtractExpressionContext) bool {
	products := sum.AllOC_MultiplyDivideModuloExpression()
	if len(products) != 1 {
		return true
	}
	powers := products[0].AllOC_PowerOfExpression()
	if len(powers) != 1 {
		return true
	}
	unaries := powers[0].AllOC_UnaryAddOrSubtractExpression()
	if len(unaries) != 1 {
		return true
	}
	listOperator := unaries[0].OC_ListOperatorExpression()
	if listOperator.GetChildCount() > 1 {
		return false
	}
	term := listOperator.OC_PropertyOrLabelsExpression()
	atom := term.OC_Atom()
	if atom.OC_ParenthesizedExpression() != nil || caseOrCoalesce(atom) || durationAtom(atom) != "" ||
		datePartRead(atom, term.AllOC_PropertyLookup()) != "" {
		return true
	}
	return negates(unaries[0]) && atom.OC_Literal() == nil
}

// valueChain descends an expression that is one value to the arithmetic under
// it, refusing the boolean operators and predicates the grammar allows above.
func valueChain(ctx parsing.IOC_ExpressionContext) (parsing.IOC_AddOrSubtractExpressionContext, error) {
	orExpression := ctx.OC_OrExpression()
	xorExpressions := orExpression.AllOC_XorExpression()
	if len(xorExpressions) != 1 {
		return nil, unsupported(orExpression, "OR")
	}
	andExpressions := xorExpressions[0].AllOC_AndExpression()
	if len(andExpressions) != 1 {
		return nil, unsupported(xorExpressions[0], "XOR")
	}
	notExpressions := andExpressions[0].AllOC_NotExpression()
	if len(notExpressions) != 1 {
		return nil, unsupported(andExpressions[0], "AND")
	}
	if len(notExpressions[0].AllNOT()) > 0 {
		return nil, unsupported(notExpressions[0], "NOT")
	}
	comparison := notExpressions[0].OC_ComparisonExpression()
	if len(comparison.AllOC_PartialComparisonExpression()) > 0 {
		return nil, unsupportedf(comparison, "a comparison here", "expected a value, not a condition")
	}
	stringListNull := comparison.OC_StringListNullPredicateExpression()
	if len(stringListNull.AllOC_StringPredicateExpression())+
		len(stringListNull.AllOC_ListPredicateExpression())+
		len(stringListNull.AllOC_NullPredicateExpression()) > 0 {
		return nil, unsupportedf(comparison, "a condition here", "expected a value")
	}
	return stringListNull.OC_AddOrSubtractExpression(), nil
}

// analyzeComputedProjection reads a RETURN item that computes something. A
// property or an aggregate that only sat inside parentheses is returned as
// itself, so it is planned, grouped and described exactly as it would be
// without them.
func analyzeComputedProjection(ctx parsing.IOC_ExpressionContext) (*Projection, error) {
	value, err := analyzeExpression(ctx)
	if err != nil {
		return nil, err
	}
	alias := sourceText(ctx)
	switch value := value.(type) {
	case PropertyRef:
		return &Projection{Property: &value, Alias: alias, Pos: value.Pos}, nil
	case Aggregate:
		return &Projection{Aggregate: &value, Alias: alias, Pos: value.Pos}, nil
	case Arithmetic, Negative, CaseValue, Coalesce, ScalarFunction, DateShift, DateDiffDays:
	default:
		return nil, unsupportedf(ctx, "an expression here", "only variable.property references are supported")
	}
	if len(expressionProperties(value)) == 0 && !containsAggregate(value) {
		// A column that is the same on every row says nothing about the rows,
		// and grouping by one is not portable: some databases read a bare
		// number in GROUP BY as a column position.
		return nil, unsupportedf(ctx, "returning a constant",
			"a computed column must use a property or an aggregate")
	}
	return &Projection{Expression: value, Alias: alias, Pos: positionOf(ctx)}, nil
}

// analyzeExpression reads a value RETURN computes. The arithmetic grammar is a
// chain of one rule per precedence level, so the descent below is the grammar
// read downwards: + and - over *, / and % over ^ over a signed term.
func analyzeExpression(ctx parsing.IOC_ExpressionContext) (Expression, error) {
	sum, err := valueChain(ctx)
	if err != nil {
		return nil, err
	}
	return analyzeSum(sum)
}

func analyzeSum(ctx parsing.IOC_AddOrSubtractExpressionContext) (Expression, error) {
	return readSum(ctx, analyzeTerm)
}

// termReader reads one term of an arithmetic expression: what a name means
// depends on where the expression stands, so the descent below leaves that to
// its caller. analyzeTerm reads the names of the pattern; after a WITH, the
// names are what the WITH passed on.
//
// lookups are the properties read of the term, less the one that names a part
// of a date.
type termReader func(ctx parsing.IOC_PropertyOrLabelsExpressionContext, atom parsing.IOC_AtomContext,
	lookups []parsing.IOC_PropertyLookupContext) (Expression, error)

func readSum(ctx parsing.IOC_AddOrSubtractExpressionContext, term termReader) (Expression, error) {
	products := ctx.AllOC_MultiplyDivideModuloExpression()
	operators := operatorTokens(ctx)
	left, err := readProduct(products[0], term)
	if err != nil {
		return nil, err
	}
	for i, product := range products[1:] {
		right, err := readProduct(product, term)
		if err != nil {
			return nil, err
		}
		if left, err = arithmetic(operators[i], left, right); err != nil {
			return nil, err
		}
	}
	if err := refuseBareDuration(left); err != nil {
		return nil, err
	}
	return left, nil
}

func readProduct(ctx parsing.IOC_MultiplyDivideModuloExpressionContext, term termReader) (Expression, error) {
	powers := ctx.AllOC_PowerOfExpression()
	operators := operatorTokens(ctx)
	left, err := readPower(powers[0], term)
	if err != nil {
		return nil, err
	}
	for i, power := range powers[1:] {
		right, err := readPower(power, term)
		if err != nil {
			return nil, err
		}
		if left, err = arithmetic(operators[i], left, right); err != nil {
			return nil, err
		}
	}
	return left, nil
}

// readPower refuses ^. Cypher computes it in floating point, MySQL reads ^
// as bitwise XOR, and the portable spelling is a function call; none of that
// is worth the surprise for something this rare.
func readPower(ctx parsing.IOC_PowerOfExpressionContext, term termReader) (Expression, error) {
	unaries := ctx.AllOC_UnaryAddOrSubtractExpression()
	if len(unaries) != 1 {
		return nil, unsupportedf(ctx, "exponentiation", "multiply the value out instead of using ^")
	}
	return readSignedTerm(unaries[0], term)
}

// readSignedTerm reads one term and the sign in front of it. A minus on a
// number written in the query is folded into the number, as it is everywhere
// else; on anything else it stays an operation.
func readSignedTerm(ctx parsing.IOC_UnaryAddOrSubtractExpressionContext, term termReader) (Expression, error) {
	listOperator := ctx.OC_ListOperatorExpression()
	if listOperator.GetChildCount() > 1 {
		return nil, unsupported(listOperator, "list indexing and slicing")
	}
	propertyOrLabels := listOperator.OC_PropertyOrLabelsExpression()
	if propertyOrLabels.OC_NodeLabels() != nil {
		return nil, unsupported(propertyOrLabels, "label predicates")
	}
	atom := propertyOrLabels.OC_Atom()
	read := func() (Expression, error) {
		lookups := propertyOrLabels.AllOC_PropertyLookup()
		part := datePartRead(atom, lookups)
		if part == "" {
			return term(propertyOrLabels, atom, lookups)
		}
		date, err := term(propertyOrLabels, atom, lookups[:len(lookups)-1])
		if err != nil {
			return nil, err
		}
		return ScalarFunction{Name: part, Arguments: []Expression{date}, Pos: positionOf(propertyOrLabels)}, nil
	}
	if !negates(ctx) {
		return read()
	}
	if atom.OC_Literal() != nil {
		value, err := analyzeUnaryOperand(ctx)
		if err != nil {
			return nil, err
		}
		return *value.literal, nil
	}
	operand, err := read()
	if err != nil {
		return nil, err
	}
	if err := refuseNonNumeric(operand); err != nil {
		return nil, err
	}
	return Negative{Operand: operand, Pos: positionOf(ctx)}, nil
}

func analyzeTerm(ctx parsing.IOC_PropertyOrLabelsExpressionContext, atom parsing.IOC_AtomContext,
	lookups []parsing.IOC_PropertyLookupContext) (Expression, error) {

	if value, ok, err := analyzeDateAtom(ctx, atom, lookups, patternCaseReaders()); ok || err != nil {
		return value, err
	}
	if len(lookups) == 0 {
		if parenthesized := atom.OC_ParenthesizedExpression(); parenthesized != nil {
			return analyzeExpression(parenthesized.OC_Expression())
		}
		if caseOrCoalesce(atom) {
			return analyzeCaseOrCoalesce(atom, patternCaseReaders())
		}
		aggregate, ok, err := analyzeAggregateAtom(atom)
		if err != nil {
			return nil, err
		}
		if ok {
			return *aggregate, nil
		}
	}
	value, err := analyzeAtomOperand(ctx, lookups)
	if err != nil {
		return nil, err
	}
	switch {
	case value.property != nil:
		return *value.property, nil
	case value.parameter != nil:
		return *value.parameter, nil
	default:
		return *value.literal, nil
	}
}

// arithmetic combines two values under one operator. What can be known from
// the query text alone is checked here: a string, a boolean or a null written
// as an operand, and a literal zero on the right of / or %. Properties and
// parameters are checked once the planner knows their types.
func arithmetic(operator antlr.Token, left, right Expression) (Expression, error) {
	at := Position{Line: operator.GetLine(), Column: operator.GetColumn()}
	if shift, ok, err := dateOperation(operator.GetText(), at, left, right); ok || err != nil {
		return shift, err
	}
	if err := refuseNonNumeric(left); err != nil {
		return nil, err
	}
	if err := refuseNonNumeric(right); err != nil {
		return nil, err
	}
	written := operator.GetText()
	if literal, ok := right.(Literal); ok && (written == "/" || written == "%") &&
		((literal.Kind == LiteralInteger && literal.Integer == 0) ||
			(literal.Kind == LiteralFloat && literal.Float == 0)) {
		return nil, unsupportedAt(literal.Pos, "division by zero",
			"Cypher and SQL databases disagree on what it gives")
	}
	return Arithmetic{
		Operator: written, Left: left, Right: right,
		Pos: Position{Line: operator.GetLine(), Column: operator.GetColumn()},
	}, nil
}

// refuseNonNumeric turns away a literal arithmetic cannot use. Cypher would
// concatenate strings with + and SQL would quietly convert them to numbers, so
// a string is refused rather than given either reading.
func refuseNonNumeric(value Expression) error {
	if duration, ok := value.(Duration); ok {
		return errBareDurationAt(duration.Pos)
	}
	literal, ok := value.(Literal)
	if !ok || literal.Kind == LiteralInteger || literal.Kind == LiteralFloat {
		return nil
	}
	if literal.Temporal != "" {
		return unsupportedAt(literal.Pos, "arithmetic on a date",
			"arithmetic takes numbers; add days to a date with a duration, as in date('2026-08-13') + duration({days: 30})")
	}
	if literal.Kind == LiteralNull {
		return unsupportedAt(literal.Pos, "arithmetic on null", "the result would be null on every row")
	}
	return unsupportedAt(literal.Pos, "arithmetic on a non-numeric value",
		"arithmetic takes numbers, got %s", literal.describe())
}

// operatorTokens lists the operator tokens between the operands of one
// precedence level, in order. The whitespace tokens the grammar allows around
// them are skipped.
func operatorTokens(ctx antlr.ParserRuleContext) []antlr.Token {
	var operators []antlr.Token
	for i := 0; i < ctx.GetChildCount(); i++ {
		terminal, ok := ctx.GetChild(i).(antlr.TerminalNode)
		if !ok || strings.TrimSpace(terminal.GetText()) == "" {
			continue
		}
		operators = append(operators, terminal.GetSymbol())
	}
	return operators
}

// negates reports a leading minus. The grammar allows one sign at most; a plus
// changes nothing.
func negates(ctx parsing.IOC_UnaryAddOrSubtractExpressionContext) bool {
	for _, operator := range operatorTokens(ctx) {
		if operator.GetText() == "-" {
			return true
		}
	}
	return false
}

// sourceText is a construct exactly as it was written, whitespace included,
// which is what Cypher names an unaliased column after.
func sourceText(ctx antlr.ParserRuleContext) string {
	start, stop := ctx.GetStart(), ctx.GetStop()
	if start == nil || stop == nil || start.GetInputStream() == nil {
		return ctx.GetText()
	}
	if stream, ok := start.GetInputStream().(*writtenStream); ok {
		return stream.writtenText(start.GetStart(), stop.GetStop())
	}
	return start.GetInputStream().GetTextFromInterval(antlr.NewInterval(start.GetStart(), stop.GetStop()))
}

// expressionProperties lists every property a value reads, inside aggregates
// or not.
func expressionProperties(value Expression) []PropertyRef {
	switch node := value.(type) {
	case PropertyRef:
		return []PropertyRef{node}
	case Aggregate:
		if node.Property != nil {
			return []PropertyRef{*node.Property}
		}
		return expressionProperties(node.Argument)
	case Arithmetic:
		return append(expressionProperties(node.Left), expressionProperties(node.Right)...)
	case Negative:
		return expressionProperties(node.Operand)
	default:
		conditions, values, _ := caseParts(value)
		var refs []PropertyRef
		for _, condition := range conditions {
			refs = append(refs, predicateProperties(condition)...)
		}
		for _, part := range values {
			refs = append(refs, expressionProperties(part)...)
		}
		return refs
	}
}

func containsAggregate(value Expression) bool {
	switch node := value.(type) {
	case Aggregate:
		return true
	case Arithmetic:
		return containsAggregate(node.Left) || containsAggregate(node.Right)
	case Negative:
		return containsAggregate(node.Operand)
	default:
		conditions, values, ok := caseParts(value)
		if !ok {
			return false
		}
		for _, condition := range conditions {
			if predicateAggregates(condition) {
				return true
			}
		}
		for _, part := range values {
			if containsAggregate(part) {
				return true
			}
		}
		return false
	}
}

// expressionAtom is one term stripped of the precedence chain around it: the
// atom itself and the property lookups applied to it.
type expressionAtom struct {
	atom            parsing.IOC_AtomContext
	propertyLookups []parsing.IOC_PropertyLookupContext
}

// singleExpressionAtom descends an expression that is one term, reporting
// false for anything with an operator in it.
func singleExpressionAtom(ctx parsing.IOC_ExpressionContext) (expressionAtom, bool) {
	xors := ctx.OC_OrExpression().AllOC_XorExpression()
	if len(xors) != 1 {
		return expressionAtom{}, false
	}
	ands := xors[0].AllOC_AndExpression()
	if len(ands) != 1 {
		return expressionAtom{}, false
	}
	nots := ands[0].AllOC_NotExpression()
	if len(nots) != 1 || len(nots[0].AllNOT()) > 0 {
		return expressionAtom{}, false
	}
	comparison := nots[0].OC_ComparisonExpression()
	if len(comparison.AllOC_PartialComparisonExpression()) > 0 {
		return expressionAtom{}, false
	}
	stringListNull := comparison.OC_StringListNullPredicateExpression()
	if len(stringListNull.AllOC_StringPredicateExpression())+
		len(stringListNull.AllOC_ListPredicateExpression())+
		len(stringListNull.AllOC_NullPredicateExpression()) > 0 {
		return expressionAtom{}, false
	}
	multiplications := stringListNull.OC_AddOrSubtractExpression().AllOC_MultiplyDivideModuloExpression()
	if len(multiplications) != 1 {
		return expressionAtom{}, false
	}
	powers := multiplications[0].AllOC_PowerOfExpression()
	if len(powers) != 1 {
		return expressionAtom{}, false
	}
	unaries := powers[0].AllOC_UnaryAddOrSubtractExpression()
	if len(unaries) != 1 {
		return expressionAtom{}, false
	}
	listOperator := unaries[0].OC_ListOperatorExpression()
	if listOperator.GetChildCount() > 1 {
		return expressionAtom{}, false
	}
	propertyOrLabels := listOperator.OC_PropertyOrLabelsExpression()
	if propertyOrLabels.OC_NodeLabels() != nil {
		return expressionAtom{}, false
	}
	return expressionAtom{atom: propertyOrLabels.OC_Atom(),
		propertyLookups: propertyOrLabels.AllOC_PropertyLookup()}, true
}

func analyzePropertyRef(ctx parsing.IOC_ExpressionContext) (*PropertyRef, error) {
	value, err := analyzeOperand(ctx)
	if err != nil {
		return nil, err
	}
	if value.property == nil {
		if value.literal == nil {
			return nil, unsupportedf(ctx, "an expression here",
				"only variable.property references are supported")
		}
		return nil, unsupportedf(ctx, "an expression here",
			"only variable.property references are supported, got %s", value.literal.describe())
	}
	return value.property, nil
}

// analyzePredicate reads the WHERE expression as a tree. The boolean grammar
// is a chain of one rule per precedence level, so the descent below is the
// grammar read downwards: OR over XOR over AND over NOT over comparison.
func analyzePredicate(ctx parsing.IOC_ExpressionContext) (Predicate, error) {
	return analyzeOrPredicate(ctx.OC_OrExpression())
}

func analyzeOrPredicate(ctx parsing.IOC_OrExpressionContext) (Predicate, error) {
	operands := make([]Predicate, 0, len(ctx.AllOC_XorExpression()))
	for _, xor := range ctx.AllOC_XorExpression() {
		operand, err := analyzeXorPredicate(xor)
		if err != nil {
			return nil, err
		}
		operands = append(operands, operand)
	}
	return combine("OR", operands, positionOf(ctx)), nil
}

func analyzeXorPredicate(ctx parsing.IOC_XorExpressionContext) (Predicate, error) {
	// XOR has no portable spelling: MySQL has the operator, PostgreSQL does
	// not, and the rewrites differ in how they treat a null operand. It is
	// rare enough to refuse rather than to guess at.
	if len(ctx.AllOC_AndExpression()) > 1 {
		return nil, unsupportedf(ctx, "XOR", "write it with AND, OR and NOT")
	}
	operands := make([]Predicate, 0, len(ctx.AllOC_AndExpression()))
	for _, and := range ctx.AllOC_AndExpression() {
		operand, err := analyzeAndPredicate(and)
		if err != nil {
			return nil, err
		}
		operands = append(operands, operand)
	}
	return combine("XOR", operands, positionOf(ctx)), nil
}

func analyzeAndPredicate(ctx parsing.IOC_AndExpressionContext) (Predicate, error) {
	operands := make([]Predicate, 0, len(ctx.AllOC_NotExpression()))
	for _, not := range ctx.AllOC_NotExpression() {
		operand, err := analyzeNotPredicate(not)
		if err != nil {
			return nil, err
		}
		operands = append(operands, operand)
	}
	return combine("AND", operands, positionOf(ctx)), nil
}

// combine keeps a single operand as itself rather than wrapping it in an
// operator with nothing to combine, so the tree carries only what was written.
func combine(operator string, operands []Predicate, pos Position) Predicate {
	switch len(operands) {
	case 0:
		// A query with neither a WHERE nor inline properties has no condition
		// at all, which is not the same as one that is always true.
		return nil
	case 1:
		return operands[0]
	}
	return LogicalOperator{Operator: operator, Operands: operands, Pos: pos}
}

func analyzeNotPredicate(ctx parsing.IOC_NotExpressionContext) (Predicate, error) {
	inner, err := analyzeComparison(ctx.OC_ComparisonExpression())
	if err != nil {
		return nil, err
	}
	// Two NOTs cancel, which is worth doing here rather than emitting them:
	// the generated SQL should read like the condition, not like its history.
	if len(ctx.AllNOT())%2 == 1 {
		return Negation{Operand: inner, Pos: positionOf(ctx)}, nil
	}
	return inner, nil
}

func analyzeComparison(ctx parsing.IOC_ComparisonExpressionContext) (Predicate, error) {
	if predicate, ok, err := analyzeExpressionComparison(ctx); ok || err != nil {
		return predicate, err
	}
	// The left side is read first so that a predicate written with IN or IS
	// NULL is recognised as one: those forms carry no comparison operator, and
	// reporting the missing operator instead would point at the wrong thing.
	left, leftValue, err := analyzeStringListNullPredicate(ctx.OC_StringListNullPredicateExpression(), groupsConditions)
	if err != nil {
		return nil, err
	}

	partials := ctx.AllOC_PartialComparisonExpression()
	switch {
	case len(partials) == 0:
		if left == nil {
			return nil, unsupportedf(ctx, "a non-comparison predicate",
				"WHERE takes comparisons such as n.property = 'value'")
		}
		return left, nil
	case len(partials) > 1:
		return nil, unsupportedf(ctx, "chained comparisons",
			"write a < b AND b < c instead")
	}
	if left != nil {
		return nil, unsupportedf(ctx, "comparing a condition",
			"a comparison must be variable.property against a value")
	}

	right, rightValue, err := analyzeStringListNullPredicate(partials[0].OC_StringListNullPredicateExpression(), groupsConditions)
	if err != nil {
		return nil, err
	}
	if right != nil {
		return nil, unsupportedf(ctx, "comparing a condition",
			"a comparison must be variable.property against a value")
	}
	operator := comparisonOperator(partials[0])
	if leftValue.property != nil && rightValue.property != nil {
		return PropertyComparison{
			Left: *leftValue.property, Operator: operator, Right: *rightValue.property, Pos: positionOf(ctx),
		}, nil
	}
	if leftValue.property == nil && rightValue.property != nil && leftValue.operand() != nil {
		// A value on the left reads the same turned around: 5 < o.amount is
		// o.amount > 5.
		leftValue, rightValue = rightValue, leftValue
		operator = mirroredOperators[operator]
	}
	if leftValue.property == nil || rightValue.operand() == nil {
		// One side has to be a column; two values say nothing about the rows.
		return nil, unsupportedf(ctx, "this comparison",
			"a comparison must read a property, as in n.property = 'value' or n.a < n.b")
	}
	if rightValue.literal != nil && rightValue.literal.Kind == LiteralNull {
		return nil, unsupportedf(ctx, "comparing against null",
			"write IS NULL or IS NOT NULL instead")
	}
	return Comparison{
		Left:     *leftValue.property,
		Operator: operator,
		Right:    *rightValue.operand(),
		Pos:      positionOf(ctx),
	}, nil
}

// mirroredOperators turns a comparison around, for a value written on the
// left.
var mirroredOperators = map[string]string{"=": "=", "<>": "<>", "<": ">", ">": "<", "<=": ">=", ">=": "<="}

// analyzeExpressionComparison reads a comparison with arithmetic on either
// side. It reports false for anything else, which keeps the path every other
// condition takes -- and the messages it gives -- as they were.
//
// Parentheses on a side are part of the value here: with an operator between
// the sides, (o.a + 1) > 3 cannot be a grouped condition.
func analyzeExpressionComparison(ctx parsing.IOC_ComparisonExpressionContext) (Predicate, bool, error) {
	partials := ctx.AllOC_PartialComparisonExpression()
	if len(partials) != 1 {
		return nil, false, nil
	}
	left, right := ctx.OC_StringListNullPredicateExpression(), partials[0].OC_StringListNullPredicateExpression()
	for _, side := range []parsing.IOC_StringListNullPredicateExpressionContext{left, right} {
		if len(side.AllOC_StringPredicateExpression())+len(side.AllOC_ListPredicateExpression())+
			len(side.AllOC_NullPredicateExpression()) > 0 {
			return nil, false, nil
		}
	}
	if !computedSum(left.OC_AddOrSubtractExpression()) && !computedSum(right.OC_AddOrSubtractExpression()) {
		return nil, false, nil
	}
	for _, side := range []parsing.IOC_StringListNullPredicateExpressionContext{left, right} {
		// A parenthesised condition compared with another is not a value; the
		// ordinary path names it as what it is.
		if inner, ok := parenthesizedExpression(side.OC_AddOrSubtractExpression()); ok {
			if _, err := valueChain(inner); err != nil {
				return nil, false, nil
			}
		}
	}

	values := make([]Expression, 2)
	for i, side := range []parsing.IOC_StringListNullPredicateExpressionContext{left, right} {
		value, err := analyzeSum(side.OC_AddOrSubtractExpression())
		if err != nil {
			return nil, true, err
		}
		if containsAggregate(value) {
			return nil, true, unsupportedf(side, "an aggregate in a condition",
				"a condition is tested on each row before anything is aggregated; aggregates belong in RETURN")
		}
		if literal, ok := value.(Literal); ok && literal.Kind == LiteralNull {
			return nil, true, unsupportedf(ctx, "comparing against null", "write IS NULL or IS NOT NULL instead")
		}
		values[i] = value
	}
	operator := comparisonOperator(partials[0])
	// A property that only sat in parentheses against a value is the plain
	// comparison it always was.
	if property, ok := values[0].(PropertyRef); ok {
		switch value := values[1].(type) {
		case Literal:
			return Comparison{Left: property, Operator: operator, Right: Operand{Literal: &value}, Pos: positionOf(ctx)}, true, nil
		case ParameterRef:
			return Comparison{Left: property, Operator: operator, Right: Operand{Parameter: &value}, Pos: positionOf(ctx)}, true, nil
		}
	}
	if len(expressionProperties(values[0]))+len(expressionProperties(values[1])) == 0 {
		return nil, true, unsupportedf(ctx, "a condition over constants",
			"a condition has to read a property to say anything about the rows")
	}
	return ExpressionComparison{Left: values[0], Operator: operator, Right: values[1], Pos: positionOf(ctx)}, true, nil
}

// analyzeStringListNullPredicate reads one side of a comparison. A side that
// carries an IN or IS NULL suffix is a predicate in its own right and is
// returned as one; otherwise it is a value.
// grouping says whether parentheses at this position mean a grouped condition.
// In a WHERE they do, and refusing them would leave OR and AND stuck in their
// default precedence. In a projection they do not: there is nothing there to
// group, so they are refused by name.
type grouping bool

const (
	groupsConditions   grouping = true
	refusesParentheses grouping = false
)

func analyzeStringListNullPredicate(ctx parsing.IOC_StringListNullPredicateExpressionContext,
	parentheses grouping) (Predicate, operand, error) {

	if len(ctx.AllOC_StringPredicateExpression()) > 0 {
		return analyzeStringMatch(ctx)
	}

	// Parentheses are how a reader groups OR against AND, so a parenthesised
	// condition is read as one rather than refused: without it the operators
	// below could only ever be written in their default precedence.
	if parentheses == groupsConditions &&
		len(ctx.AllOC_ListPredicateExpression())+len(ctx.AllOC_NullPredicateExpression()) == 0 {
		if inner, ok := parenthesizedExpression(ctx.OC_AddOrSubtractExpression()); ok {
			predicate, err := analyzePredicate(inner)
			if err != nil {
				return nil, operand{}, err
			}
			return predicate, operand{}, nil
		}
	}

	if len(ctx.AllOC_ListPredicateExpression())+len(ctx.AllOC_NullPredicateExpression()) == 1 {
		if part, err := analyzeSum(ctx.OC_AddOrSubtractExpression()); err == nil && isDatePart(part) {
			predicate, err := analyzeDatePartPredicate(ctx, part)
			return predicate, operand{}, err
		}
	}

	subject, err := analyzeAddOrSubtractOperand(ctx.OC_AddOrSubtractExpression())
	if err != nil {
		// A bare name is kept only as one side of a condition, where an
		// earlier WITH may have given it a value.
		if parentheses != groupsConditions {
			return nil, operand{}, err
		}
		if subject, err = nameOperand(ctx.OC_AddOrSubtractExpression(), err); err != nil {
			return nil, operand{}, err
		}
	}

	lists := ctx.AllOC_ListPredicateExpression()
	nulls := ctx.AllOC_NullPredicateExpression()
	if len(lists)+len(nulls) == 0 {
		return nil, subject, nil
	}
	if len(lists)+len(nulls) > 1 {
		return nil, operand{}, unsupportedf(ctx, "combining IN and IS NULL in one term",
			"write them as separate terms joined by AND")
	}
	// $name IS NULL makes the condition beside it optional; see optional_filter.go.
	if len(nulls) == 1 && subject.parameter != nil && subject.parameter.Temporal == "" &&
		parentheses == groupsConditions {
		return ParameterNullCheck{
			Parameter: *subject.parameter,
			Negated:   nulls[0].NOT() != nil,
			Pos:       positionOf(ctx),
		}, operand{}, nil
	}
	if subject.property == nil {
		return nil, operand{}, unsupportedf(ctx, "this predicate",
			"IN applies to variable.property, and IS NULL to variable.property or $parameter")
	}

	if len(nulls) == 1 {
		return NullCheck{
			Property: *subject.property,
			Negated:  nulls[0].NOT() != nil,
			Pos:      positionOf(ctx),
		}, operand{}, nil
	}

	if name, ok := sumBareVariable(lists[0].OC_AddOrSubtractExpression()); ok && parentheses == groupsConditions {
		return Membership{
			Property: *subject.property, ListName: &NameRef{Name: name, Pos: positionOf(lists[0])}, Pos: positionOf(ctx),
		}, operand{}, nil
	}
	values, listParameter, err := analyzeListOperands(lists[0].OC_AddOrSubtractExpression())
	if err != nil {
		return nil, operand{}, err
	}
	return Membership{
		Property: *subject.property, Values: values, ListParameter: listParameter, Pos: positionOf(ctx),
	}, operand{}, nil
}

// analyzeStringMatch reads STARTS WITH, ENDS WITH or CONTAINS. The left side
// has to be a property, or a function that gives a string, and the right side a
// string written in the query or a parameter; a parameter's type is checked
// when it is resolved.
func analyzeStringMatch(ctx parsing.IOC_StringListNullPredicateExpressionContext) (Predicate, operand, error) {
	predicates := ctx.AllOC_StringPredicateExpression()
	if len(predicates)+len(ctx.AllOC_ListPredicateExpression())+len(ctx.AllOC_NullPredicateExpression()) > 1 {
		return nil, operand{}, unsupportedf(ctx, "combining string predicates, IN and IS NULL in one term",
			"write them as separate terms joined by AND")
	}
	computed, err := analyzeStringFunction(ctx.OC_AddOrSubtractExpression())
	if err != nil {
		return nil, operand{}, err
	}
	var subject operand
	if computed == nil {
		if subject, err = analyzeAddOrSubtractOperand(ctx.OC_AddOrSubtractExpression()); err != nil {
			return nil, operand{}, err
		}
	}
	operator := stringMatchOperator(predicates[0])
	if computed == nil && subject.property == nil {
		return nil, operand{}, unsupportedf(ctx, "this predicate",
			"%s applies to variable.property, or to toUpper, toLower or toString of one", operator)
	}
	value, err := analyzeMatchedString(predicates[0], operator)
	if err != nil {
		return nil, operand{}, err
	}
	if computed != nil {
		return ExpressionStringMatch{
			Left: computed, Operator: operator, Value: value, Pos: positionOf(ctx),
		}, operand{}, nil
	}
	return StringMatch{
		Property: *subject.property,
		Operator: operator,
		Value:    value,
		Pos:      positionOf(ctx),
	}, operand{}, nil
}

func stringMatchOperator(predicate parsing.IOC_StringPredicateExpressionContext) StringMatchOperator {
	switch {
	case predicate.STARTS() != nil:
		return StartsWith
	case predicate.ENDS() != nil:
		return EndsWith
	default:
		return Contains
	}
}

// analyzeMatchedString reads the right side of a string predicate: a string
// written in the query or a parameter.
func analyzeMatchedString(predicate parsing.IOC_StringPredicateExpressionContext, operator StringMatchOperator) (Operand, error) {
	value, err := analyzeAddOrSubtractOperand(predicate.OC_AddOrSubtractExpression())
	if err != nil {
		return Operand{}, err
	}
	switch {
	case value.parameter != nil:
	case value.literal != nil && value.literal.Kind == LiteralString:
	case value.literal != nil && value.literal.Kind == LiteralNull:
		return Operand{}, unsupportedf(predicate, "matching against null",
			"%s takes a string; write IS NULL or IS NOT NULL to test for null", operator)
	case value.literal != nil:
		return Operand{}, unsupportedf(predicate, string(operator)+" against a non-string value",
			"%s takes a string literal or a parameter, got %s", operator, value.literal.describe())
	default:
		return Operand{}, unsupportedf(predicate, string(operator)+" against a property",
			"%s takes a string literal or a parameter", operator)
	}
	return *value.operand(), nil
}

// analyzeListOperands reads the right side of IN, which has to be a list
// written in the query or one parameter carrying the whole list. A list
// computed at run time would need evaluation the compiler does not do. A list
// parameter is only named here; the planner checks and expands it.
func analyzeListOperands(ctx parsing.IOC_AddOrSubtractExpressionContext) ([]Operand, *ParameterRef, error) {
	multiplications := ctx.AllOC_MultiplyDivideModuloExpression()
	if len(multiplications) != 1 {
		return nil, nil, unsupported(ctx, "arithmetic")
	}
	atom, err := singleAtom(multiplications[0])
	if err != nil {
		return nil, nil, unsupportedf(ctx, "IN over something other than a list",
			"write the values as a list, as in n.property IN [1, 2], or pass one list parameter, as in n.property IN $values")
	}
	if parameter := atom.OC_Parameter(); parameter != nil {
		name, err := parameterName(parameter)
		if err != nil {
			return nil, nil, err
		}
		return nil, &ParameterRef{Name: name, Pos: positionOf(parameter)}, nil
	}
	literal := atom.OC_Literal()
	if literal == nil || literal.OC_ListLiteral() == nil {
		return nil, nil, unsupportedf(ctx, "IN over something other than a list",
			"write the values as a list, as in n.property IN [1, 2], or pass one list parameter, as in n.property IN $values")
	}

	var values []Operand
	for _, element := range literal.OC_ListLiteral().AllOC_Expression() {
		value, err := analyzeOperand(element)
		if err != nil {
			return nil, nil, err
		}
		if value.operand() == nil || value.property != nil {
			return nil, nil, unsupportedf(element, "a list holding something other than values",
				"IN takes literals or parameters")
		}
		if value.literal != nil && value.literal.Kind == LiteralNull {
			return nil, nil, unsupportedf(element, "null in an IN list",
				"a null there matches nothing and hides a mistake")
		}
		values = append(values, *value.operand())
	}
	return values, nil, nil
}

// parenthesizedExpression reports the expression inside ( ), when the term is
// nothing but a parenthesised one.
func parenthesizedExpression(ctx parsing.IOC_AddOrSubtractExpressionContext) (parsing.IOC_ExpressionContext, bool) {
	multiplications := ctx.AllOC_MultiplyDivideModuloExpression()
	if len(multiplications) != 1 {
		return nil, false
	}
	atom, err := singleAtom(multiplications[0])
	if err != nil || atom == nil {
		return nil, false
	}
	parenthesized := atom.OC_ParenthesizedExpression()
	if parenthesized == nil {
		return nil, false
	}
	return parenthesized.OC_Expression(), true
}

// singleAtom descends the arithmetic chain to the one atom under it, refusing
// anything that is an operation rather than a value.
func singleAtom(ctx parsing.IOC_MultiplyDivideModuloExpressionContext) (parsing.IOC_AtomContext, error) {
	powers := ctx.AllOC_PowerOfExpression()
	if len(powers) != 1 {
		return nil, unsupported(ctx, "arithmetic")
	}
	unaries := powers[0].AllOC_UnaryAddOrSubtractExpression()
	if len(unaries) != 1 {
		return nil, unsupported(powers[0], "arithmetic")
	}
	listOperator := unaries[0].OC_ListOperatorExpression()
	if listOperator.GetChildCount() > 1 {
		return nil, unsupported(listOperator, "list indexing and slicing")
	}
	propertyOrLabels := listOperator.OC_PropertyOrLabelsExpression()
	if len(propertyOrLabels.AllOC_PropertyLookup()) > 0 {
		return nil, unsupportedf(propertyOrLabels, "a property here", "expected a value")
	}
	return propertyOrLabels.OC_Atom(), nil
}

// comparisonOperator reads the operator token of a partial comparison. The
// whitespace tokens the grammar allows around it are skipped.
func comparisonOperator(ctx parsing.IOC_PartialComparisonExpressionContext) string {
	for i := 0; i < ctx.GetChildCount(); i++ {
		terminal, ok := ctx.GetChild(i).(antlr.TerminalNode)
		if !ok {
			continue
		}
		if text := strings.TrimSpace(terminal.GetText()); text != "" {
			return text
		}
	}
	return ""
}

// operand is what one side of a comparison reads as: a column reference, a
// constant, or a parameter the request supplies. Exactly one field is set.
type operand struct {
	property  *PropertyRef
	literal   *Literal
	parameter *ParameterRef
	// name is a bare name, which only an earlier WITH can give a value; see
	// resolveNames.
	name *NameRef
}

// operand returns the value this side carries, or nil when it is a column.
func (o operand) operand() *Operand {
	switch {
	case o.literal != nil:
		return &Operand{Literal: o.literal}
	case o.parameter != nil:
		return &Operand{Parameter: o.parameter}
	case o.name != nil:
		return &Operand{Name: o.name}
	default:
		return nil
	}
}

// nameOperand reads a bare name where a value is expected. The analyzer
// refuses one everywhere else; here it is kept, so that a name an earlier
// WITH introduced can be resolved, and an unknown one is refused then.
func nameOperand(ctx antlr.ParserRuleContext, err error) (operand, error) {
	expression, ok := ctx.(parsing.IOC_ExpressionContext)
	var name string
	if ok {
		name, ok = bareVariable(expression)
	} else if sum, isSum := ctx.(parsing.IOC_AddOrSubtractExpressionContext); isSum {
		name, ok = sumBareVariable(sum)
	}
	if !ok {
		return operand{}, err
	}
	return operand{name: &NameRef{Name: name, Pos: positionOf(ctx)}}, nil
}

// refuseNames refuses a bare name anywhere in a condition, the way a name
// nothing introduced is refused in WHERE.
func refuseNames(predicate Predicate) error {
	switch node := predicate.(type) {
	case Comparison:
		if node.Right.Name != nil {
			return unsupportedAt(node.Right.Name.Pos, "referring to a node as a value", "use %s.property", node.Right.Name.Name)
		}
	case Membership:
		if node.ListName != nil {
			return unsupportedAt(node.ListName.Pos, "IN over something other than a list",
				"write the values as a list, as in n.property IN [1, 2], or pass one list parameter, as in n.property IN $values")
		}
	case ParameterNullCheck:
		return refuseParameterNullChecks(node)
	case Negation:
		return refuseNames(node.Operand)
	case LogicalOperator:
		for _, operand := range node.Operands {
			if err := refuseNames(operand); err != nil {
				return err
			}
		}
	}
	return nil
}

// sumBareVariable is bareVariable for one side of a comparison.
func sumBareVariable(sum parsing.IOC_AddOrSubtractExpressionContext) (string, bool) {
	if computedSum(sum) {
		return "", false
	}
	listOperator := sum.AllOC_MultiplyDivideModuloExpression()[0].AllOC_PowerOfExpression()[0].
		AllOC_UnaryAddOrSubtractExpression()[0].OC_ListOperatorExpression()
	if listOperator.GetChildCount() > 1 {
		// An index or a slice, as in ids[0] or ids[0..2], is not the name.
		return "", false
	}
	atom := listOperator.OC_PropertyOrLabelsExpression()
	if len(atom.AllOC_PropertyLookup()) > 0 || atom.OC_NodeLabels() != nil || atom.OC_Atom().OC_Variable() == nil {
		return "", false
	}
	name := identifier(atom.OC_Atom().OC_Variable().GetText())
	return name, name != ""
}

func analyzeOperand(ctx parsing.IOC_ExpressionContext) (operand, error) {
	orExpression := ctx.OC_OrExpression()
	xorExpressions := orExpression.AllOC_XorExpression()
	if len(xorExpressions) != 1 {
		return operand{}, unsupported(orExpression, "OR")
	}
	andExpressions := xorExpressions[0].AllOC_AndExpression()
	if len(andExpressions) != 1 {
		return operand{}, unsupported(xorExpressions[0], "XOR")
	}
	notExpressions := andExpressions[0].AllOC_NotExpression()
	if len(notExpressions) != 1 {
		return operand{}, unsupported(andExpressions[0], "AND")
	}
	if len(notExpressions[0].AllNOT()) > 0 {
		return operand{}, unsupported(notExpressions[0], "NOT")
	}
	comparisonExpression := notExpressions[0].OC_ComparisonExpression()
	if len(comparisonExpression.AllOC_PartialComparisonExpression()) > 0 {
		return operand{}, unsupportedf(comparisonExpression, "a comparison here",
			"expected a value, not a condition")
	}
	predicate, value, err := analyzeStringListNullPredicate(comparisonExpression.OC_StringListNullPredicateExpression(), refusesParentheses)
	if err != nil {
		return operand{}, err
	}
	if predicate != nil {
		return operand{}, unsupportedf(comparisonExpression, "a condition here", "expected a value")
	}
	return value, nil
}

// analyzeAddOrSubtractOperand reads a value, refusing the arithmetic the
// grammar allows around it.
func analyzeAddOrSubtractOperand(ctx parsing.IOC_AddOrSubtractExpressionContext) (operand, error) {
	multiplications := ctx.AllOC_MultiplyDivideModuloExpression()
	if len(multiplications) != 1 {
		return operand{}, arithmeticOutsideReturn(ctx)
	}
	powers := multiplications[0].AllOC_PowerOfExpression()
	if len(powers) != 1 {
		return operand{}, arithmeticOutsideReturn(multiplications[0])
	}
	unaries := powers[0].AllOC_UnaryAddOrSubtractExpression()
	if len(unaries) != 1 {
		return operand{}, arithmeticOutsideReturn(powers[0])
	}
	return analyzeUnaryOperand(unaries[0])
}

// arithmeticOutsideReturn refuses arithmetic where a plain value is expected:
// an inline property map, an IN list, a string predicate, SKIP or LIMIT.
func arithmeticOutsideReturn(ctx antlr.ParserRuleContext) error {
	return unsupportedf(ctx, "arithmetic here",
		"values are computed in RETURN, ORDER BY and the two sides of a comparison")
}

func analyzeUnaryOperand(ctx parsing.IOC_UnaryAddOrSubtractExpressionContext) (operand, error) {
	negated := false
	for i := 0; i < ctx.GetChildCount(); i++ {
		terminal, ok := ctx.GetChild(i).(antlr.TerminalNode)
		if !ok {
			continue
		}
		if strings.TrimSpace(terminal.GetText()) == "-" {
			negated = !negated
		}
	}

	listOperator := ctx.OC_ListOperatorExpression()
	propertyOrLabels := listOperator.OC_PropertyOrLabelsExpression()
	if listOperator.GetChildCount() > 1 {
		return operand{}, unsupported(listOperator, "list indexing and slicing")
	}
	if propertyOrLabels.OC_NodeLabels() != nil {
		return operand{}, unsupported(propertyOrLabels, "label predicates")
	}

	value, err := analyzeAtomOperand(propertyOrLabels, propertyOrLabels.AllOC_PropertyLookup())
	if err != nil {
		return operand{}, err
	}
	if !negated {
		return value, nil
	}
	if value.parameter != nil {
		return operand{}, unsupportedf(ctx, "negating a parameter",
			"pass the negative value instead")
	}
	// A leading minus only means anything on a number; on anything else it is
	// arithmetic the subset does not generate.
	if value.literal == nil {
		return operand{}, arithmeticOutsideReturn(ctx)
	}
	switch value.literal.Kind {
	case LiteralInteger:
		value.literal.Integer = -value.literal.Integer
	case LiteralFloat:
		value.literal.Float = -value.literal.Float
	default:
		return operand{}, unsupportedf(ctx, "negating a non-numeric literal",
			"cannot negate %s", value.literal.describe())
	}
	return value, nil
}

func analyzeAtomOperand(ctx parsing.IOC_PropertyOrLabelsExpressionContext, lookups []parsing.IOC_PropertyLookupContext) (operand, error) {
	atom := ctx.OC_Atom()
	switch len(lookups) {
	case 0:
		if parameter := atom.OC_Parameter(); parameter != nil {
			name, err := parameterName(parameter)
			if err != nil {
				return operand{}, err
			}
			return operand{parameter: &ParameterRef{Name: name, Pos: positionOf(parameter)}}, nil
		}
		if variable := atom.OC_Variable(); variable != nil {
			name, err := namedIdentifier(variable, "variable name")
			if err != nil {
				return operand{}, err
			}
			// A bare variable is a whole node, which cannot be projected or
			// compared as a value, or a value an earlier WITH named, which the
			// next MATCH only compares.
			return operand{}, unsupportedf(ctx, "referring to a node as a value",
				"use %s.property; if a WITH before this MATCH named the value %s, compute with it in that WITH, as in "+
					"WITH max(n.property) * 2 AS top MATCH (m:Label) WHERE m.property > top", name, name)
		}
		return analyzeAtomLiteral(atom)
	case 1:
		variable := atom.OC_Variable()
		if variable == nil {
			return operand{}, unsupportedf(ctx, "property access on an expression",
				"only variable.property references are supported")
		}
		name, err := namedIdentifier(variable, "variable name")
		if err != nil {
			return operand{}, err
		}
		property, err := namedIdentifier(lookups[0].OC_PropertyKeyName(), "property name")
		if err != nil {
			return operand{}, err
		}
		return operand{property: &PropertyRef{
			Variable: name,
			Property: property,
			Pos:      positionOf(ctx),
		}}, nil
	default:
		return operand{}, unsupportedf(ctx, "nested property access",
			"only a date has parts to read, as in n.placed_at.year: .year, .month and .day")
	}
}

func analyzeAtomLiteral(ctx parsing.IOC_AtomContext) (operand, error) {
	if invocation := ctx.OC_FunctionInvocation(); invocation != nil {
		return analyzeTemporal(invocation)
	}
	if ctx.COUNT() != nil {
		return operand{}, aggregateHere(ctx, "count(*)", "count(*)")
	}
	literal := ctx.OC_Literal()
	if literal == nil {
		return operand{}, unsupported(ctx, describeAtom(ctx))
	}

	value := Literal{Pos: positionOf(literal)}
	switch {
	case literal.OC_BooleanLiteral() != nil:
		value.Kind = LiteralBoolean
		value.Boolean = literal.OC_BooleanLiteral().TRUE() != nil
	case literal.NULL() != nil:
		value.Kind = LiteralNull
	case literal.StringLiteral() != nil:
		decoded, err := decodeStringLiteral(literal.StringLiteral().GetText())
		if err != nil {
			return operand{}, unsupportedf(literal, "this string literal", "%v", err)
		}
		value.Kind = LiteralString
		value.String = decoded
	case literal.OC_NumberLiteral() != nil:
		number := literal.OC_NumberLiteral()
		if double := number.OC_DoubleLiteral(); double != nil {
			parsed, err := strconv.ParseFloat(double.GetText(), 64)
			if err != nil {
				return operand{}, unsupportedf(literal, "this number", "%v", err)
			}
			value.Kind = LiteralFloat
			value.Float = parsed
		} else {
			// Base 0 covers the decimal, hexadecimal and octal forms the
			// grammar allows, with the same reading Cypher gives them.
			parsed, err := strconv.ParseInt(number.GetText(), 0, 64)
			if err != nil {
				return operand{}, unsupportedf(literal, "this number", "%v", err)
			}
			value.Kind = LiteralInteger
			value.Integer = parsed
		}
	default:
		return operand{}, unsupported(literal, "list and map literals")
	}
	return operand{literal: &value}, nil
}

// supportedFunctions lists, for a refusal, the functions a query may call.
// size() is left out: it is read only in the shapes analyzeIntersection and
// the WITH reader name, not as a function of any value.
const supportedFunctions = "the aggregates count, sum, avg, min, max and collect, coalesce, " +
	"round, abs, toUpper, toLower, toString, toInteger and toFloat, " +
	"date and datetime with no argument, date, datetime and localdatetime over a date string, " +
	"and duration({...}) and duration.inDays(a, b).days in date arithmetic; " +
	"a date has .year, .month and .day, as in n.placed_at.year"

// aggregateHere refuses an aggregate where rows are not grouped yet.
func aggregateHere(ctx antlr.ParserRuleContext, name, call string) error {
	return unsupportedf(ctx, name+" here",
		"aggregate in a WITH and test the name it gives in that WITH's WHERE, as in "+
			"WITH o, %s AS v WHERE v > o.property", call)
}

// unsupportedFunction refuses a call to a function the subset does not have,
// naming it: in a statement with several calls, "function calls" alone does
// not say which one to change.
func unsupportedFunction(invocation parsing.IOC_FunctionInvocationContext) error {
	name := identifier(invocation.OC_FunctionName().GetText())
	if _, aggregate := aggregateFunctions[strings.ToLower(name)]; aggregate {
		// The function is known; the place is not. Listing it as callable
		// would leave the author no way to tell what to change.
		return aggregateHere(invocation, name+"()", name+"(...)")
	}
	if strings.EqualFold(name, "collect") {
		return unsupportedf(invocation, "collect() here",
			"collect in a RETURN that follows MATCH; in a WITH, collect(n.property) AS list gives only its size, as in size(list)")
	}
	if lower := strings.ToLower(name); isScalarFunction(invocation) || lower == "coalesce" || lower == "duration" {
		return unsupportedf(invocation, name+"() here",
			"in a condition a function may be compared with =, <>, <, >, <= or >=, and toUpper, toLower and "+
				"toString may be matched with STARTS WITH, ENDS WITH or CONTAINS; in place of an IN, write "+
				"toLower(n.property) = 'a' OR toLower(n.property) = 'b'")
	}
	return unsupportedf(invocation, "the function "+name+"()", "a query may call %s", supportedFunctions)
}

// describeAtom names the construct found where a value was expected, so the
// rejection says what was written rather than that something was wrong.
func describeAtom(ctx parsing.IOC_AtomContext) string {
	switch {
	case ctx.OC_FunctionInvocation() != nil:
		return "the function " + identifier(ctx.OC_FunctionInvocation().OC_FunctionName().GetText()) + "()"
	case ctx.COUNT() != nil:
		return "count(*)"
	case ctx.OC_Parameter() != nil:
		return "query parameters"
	case ctx.OC_CaseExpression() != nil:
		return "CASE"
	case ctx.OC_ListComprehension() != nil:
		return "list comprehensions"
	case ctx.OC_PatternComprehension() != nil:
		return "pattern comprehensions"
	case ctx.OC_Quantifier() != nil:
		return "quantified expressions"
	case ctx.OC_PatternPredicate() != nil:
		return "pattern predicates"
	case ctx.OC_ExistentialSubquery() != nil:
		return "EXISTS subqueries"
	case ctx.OC_ParenthesizedExpression() != nil:
		return "parenthesized expressions"
	default:
		return "this expression"
	}
}

// parameterName reads $name. A name may be a reserved word, as in $end or
// $limit, and is kept as written: $END and $end are two parameters. The
// numeric form ($0) is refused: it is a positional parameter, and the request
// carries parameters by name.
func parameterName(ctx parsing.IOC_ParameterContext) (string, error) {
	if symbolic := ctx.OC_SymbolicName(); symbolic != nil {
		return namedIdentifier(symbolic, "parameter name")
	}
	if reserved := ctx.OC_ReservedWord(); reserved != nil {
		return reserved.GetText(), nil
	}
	return "", unsupportedf(ctx, "positional parameters", "name the parameter, as in $value")
}

// identifier strips the backticks of an escaped symbolic name, where a literal
// backtick is written doubled.
//
// The grammar allows a pair of backticks with nothing between them, so this can
// produce an empty name. Callers reject that: an empty name matches nothing in
// the model, and letting one through reaches SQL as an empty identifier, which
// the database rejects with an error the caller cannot act on.
func identifier(text string) string {
	if len(text) >= 2 && strings.HasPrefix(text, "`") && strings.HasSuffix(text, "`") {
		return strings.ReplaceAll(text[1:len(text)-1], "``", "`")
	}
	return text
}

// namedIdentifier is identifier for the places where an empty name is not a
// name at all: a variable, a label, a property, an alias.
func namedIdentifier(ctx antlr.ParserRuleContext, kind string) (string, error) {
	name := identifier(ctx.GetText())
	if name == "" {
		return "", unsupportedf(ctx, "an empty "+kind,
			"a pair of backticks with nothing between them names nothing")
	}
	return name, nil
}

// decodeStringLiteral turns the source form of a string literal into its
// value. Decoding here means the target dialect escapes a Go string once, at
// generation, instead of trying to translate Cypher escapes into SQL ones.
func decodeStringLiteral(text string) (string, error) {
	if len(text) < 2 {
		return "", fmt.Errorf("malformed string literal %s", text)
	}
	body := text[1 : len(text)-1]

	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); {
		if body[i] != '\\' {
			out.WriteByte(body[i])
			i++
			continue
		}
		i++
		if i >= len(body) {
			return "", fmt.Errorf("string literal ends with a trailing backslash")
		}
		switch escape := body[i]; escape {
		case '\\', '\'', '"':
			out.WriteByte(escape)
			i++
		case 'b', 'B':
			out.WriteByte('\b')
			i++
		case 'f', 'F':
			out.WriteByte('\f')
			i++
		case 'n', 'N':
			out.WriteByte('\n')
			i++
		case 'r', 'R':
			out.WriteByte('\r')
			i++
		case 't', 'T':
			out.WriteByte('\t')
			i++
		case 'u', 'U':
			i++
			consumed, decoded, err := decodeUnicodeEscape(body[i:])
			if err != nil {
				return "", err
			}
			out.WriteRune(decoded)
			i += consumed
		default:
			return "", fmt.Errorf("unknown escape sequence \\%c", escape)
		}
	}
	return out.String(), nil
}

// decodeUnicodeEscape reads the four- or eight-digit form after \u. The
// eight-digit form is tried first because the lexer matches greedily: eight
// hex digits are one escape, not a four-digit escape followed by four literal
// characters, and reading them the other way would silently produce a
// different string.
func decodeUnicodeEscape(rest string) (int, rune, error) {
	if len(rest) >= 8 {
		if value, err := strconv.ParseUint(rest[:8], 16, 32); err == nil {
			decoded, err := codePoint(value, rest[:8])
			if err != nil {
				return 0, 0, err
			}
			return 8, decoded, nil
		}
	}
	if len(rest) < 4 {
		return 0, 0, fmt.Errorf("incomplete unicode escape sequence")
	}
	value, err := strconv.ParseUint(rest[:4], 16, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid unicode escape sequence \\u%s", rest[:4])
	}
	decoded, err := codePoint(value, rest[:4])
	if err != nil {
		return 0, 0, err
	}
	return 4, decoded, nil
}

// codePoint turns a parsed escape into a rune, refusing the values that are
// not one. Eight hex digits reach well past the last code point, and a rune is
// a signed 32-bit value, so converting without this check would wrap a large
// escape into a negative rune that later encodes as a replacement character --
// a query that silently means something else instead of an error.
func codePoint(value uint64, digits string) (rune, error) {
	if value > unicode.MaxRune {
		return 0, fmt.Errorf("unicode escape sequence \\u%s is beyond the last code point", digits)
	}
	decoded := rune(value)
	if utf16.IsSurrogate(decoded) {
		return 0, fmt.Errorf("unpaired surrogate in unicode escape sequence \\u%s", digits)
	}
	return decoded, nil
}

// temporalFunctions are the date constructors a comparison may use, as in
// f.due <= date('2026-08-13'). Each takes one calendar input.
var temporalFunctions = map[string]bool{"date": true, "datetime": true, "localdatetime": true}

// analyzeTemporal reads date('...') and its kin as a date constant. Every
// other function is still refused. date() and datetime() with no argument are
// the start of the query, in the platform's time zone.
func analyzeTemporal(invocation parsing.IOC_FunctionInvocationContext) (operand, error) {
	name := strings.ToLower(identifier(invocation.OC_FunctionName().GetText()))
	if !temporalFunctions[name] {
		return operand{}, unsupportedFunction(invocation)
	}
	arguments := invocation.AllOC_Expression()
	if len(arguments) == 0 && invocation.DISTINCT() == nil {
		if name == "localdatetime" {
			return operand{}, unsupportedf(invocation, "localdatetime() with no argument",
				"write datetime() for the start of the query")
		}
		// The start of the query, read when the query is planned.
		return operand{literal: &Literal{Kind: LiteralString, Temporal: name, Now: true, Pos: positionOf(invocation)}}, nil
	}
	if len(arguments) != 1 || invocation.DISTINCT() != nil {
		return operand{}, unsupportedf(invocation, name+"() without one string or integer timestamp",
			"write the date itself, as in %s('2026-08-13')", name)
	}
	value, err := analyzeOperand(arguments[0])
	if err != nil {
		return operand{}, err
	}
	switch {
	case value.parameter != nil:
		value.parameter.Temporal = name
		return value, nil
	case value.literal != nil && (value.literal.Kind == LiteralString || value.literal.Kind == LiteralInteger):
		value.literal.Temporal = name
		return value, nil
	default:
		return operand{}, unsupportedf(invocation, name+"() over something other than a calendar input",
			"use a date string or integer Unix milliseconds")
	}
}
