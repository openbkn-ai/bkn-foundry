// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import "fmt"

// The types here are the compiler's own reading of a query, not the parse
// tree. The parse tree covers all of openCypher; this covers only what the
// subset accepts, so every later stage can assume it is looking at something
// compilable and does not have to re-check for constructs that were already
// refused.

// Position locates a construct in the submitted query text so a rejection can
// point at it.
type Position struct {
	Line   int
	Column int
}

// Direction is which way an edge in the pattern points. Undirected patterns
// are not part of the subset, so there is no third value.
type Direction int

const (
	// Outgoing is (a)-[:R]->(b): a is the relation's source.
	Outgoing Direction = iota
	// Incoming is (a)<-[:R]-(b): b is the relation's source.
	Incoming
	// Undirected is (a)-[:R]-(b): either node may be the source, and which
	// readings are possible depends on what the relation type connects.
	Undirected
)

// Query is one accepted read-only query.
type Query struct {
	Pattern  Pattern
	Where    Predicate // nil when the query has no WHERE
	Return   []Projection
	Distinct bool
	OrderBy  []SortKey
	Skip     *int64
	Limit    *int64
	// SkipParameter and LimitParameter are set for SKIP $name and LIMIT $name.
	// bindRowCounts puts the supplied value in Skip or Limit before the query
	// is planned, so everything after it reads one integer either way.
	SkipParameter  *ParameterRef
	LimitParameter *ParameterRef

	// The fields below come from a WITH that aggregates, which the reader
	// folds into this one query. GroupKeys are what the WITH grouped by,
	// whether or not RETURN shows them; Having is the part of the WITH's
	// WHERE that tests aggregates, applied to each group. Grouped says the
	// query aggregates even when RETURN itself shows no aggregate.
	Grouped   bool
	GroupKeys []GroupKey
	Having    Predicate

	// Intersection, when set, is the whole query: two lists, each collected
	// by a stage of its own, and the sizes RETURN asks of them. The other
	// fields are then empty; see analyzeIntersection.
	Intersection *Intersection

	// Carried, when set, is an earlier stage whose rows this query reads: those
	// a WITH passed on to a MATCH, which join the pattern, or, when the query
	// has no pattern of its own, those it aggregates, filters or sorts again.
	Carried *CarriedStage
	// Union, when set, is the whole query: queries of their own whose rows
	// are put together. Every other field is then empty; see Analyze.
	Union *Union
}

// CarriedStage is an earlier stage of a query, as in
//
//	MATCH (p)<-[:R]-(g) WITH p, count(g) AS total
//	MATCH (p)<-[:R]-(g2)-[:S]->(t) RETURN p, t, count(g2) AS n, total
//
// Stage is that stage with its WITH folded in: grouped as the WITH grouped,
// filtered by its WHERE, and returning the values it named. The query after it
// reads each as a property without a variable; see PropertyRef.
type CarriedStage struct {
	Stage *Query
	// Nodes are the passed-on nodes whose identity the query after the stage
	// needs: to join them to its pattern, to group by them or to count them.
	// The stage returns the primary key of each.
	Nodes []CarriedNode
	// passed maps the name of every node the WITH passed on to the node of the
	// stage it is, and columns the properties of those nodes the stage returns
	// for the query after it, by column name.
	passed  map[string]NodeRef
	columns map[string]string
}

// CarriedNode is a node a WITH passed on: the name it passed it on under, and
// the node of the stage before it.
type CarriedNode struct {
	Name string
	Node NodeRef
}

// Intersection compares two lists of values, each collected by a stage:
//
//	MATCH ... WITH collect(x.p) AS a
//	MATCH ... WITH a, collect(y.q) AS b
//	RETURN size([v IN a WHERE v IN b]) AS common, size(a) AS n
//
// Each of Lists returns its property as one column named "value", once per
// matched row; Distinct says the stage collected with DISTINCT.
type Intersection struct {
	Lists    [2]*Query
	Distinct [2]bool
	Items    []IntersectionItem
}

// IntersectionItem is one size RETURN asks for: of List itself, or, when
// Common is set, of the elements of List the other list also holds.
type IntersectionItem struct {
	List   int
	Common bool
	Alias  string
	Pos    Position
}

// GroupKey is one thing a WITH grouped by: a property, a node, which groups by
// the object it is, or a computed value.
type GroupKey struct {
	Property   *PropertyRef
	Node       string
	Expression Expression
	Pos        Position
}

// Pattern is what one MATCH describes: the nodes it names and the
// relationships between them. It is a graph rather than a path, because a
// query may write several paths that share a variable -- (a)-->(b), (a)-->(c)
// is one node with two relationships, and no ordering of a single chain says
// that.
type Pattern struct {
	Nodes []NodeRef
	Edges []EdgeRef
}

// NodeRef is one node of the pattern. Variable is empty for an anonymous node,
// which can be matched but not projected.
type NodeRef struct {
	Variable string
	Label    string
	// Optional marks a node an OPTIONAL MATCH introduced. Nothing that would
	// require it -- a later MATCH, or the query's WHERE -- may name it, since
	// requiring it is exactly what OPTIONAL MATCH asks not to do.
	Optional bool
	// Anonymous marks a variable the compiler invented for a node the query
	// did not name, so a message about it can say "the node" rather than
	// quote a name the author never wrote.
	Anonymous bool
	Pos       Position
}

// EdgeRef is one relationship of the pattern. Left and Right index into the
// pattern's nodes, so a relationship can connect any two of them rather than
// only neighbours in a list.
type EdgeRef struct {
	Type string
	// Alternatives are the relation types written when there are several, as
	// in -[:A|B]->: the relationship is one of any of them. Type is then the
	// first. Compile plans each choice as a branch of its own and puts the
	// branches' rows together; see alternatives.go.
	Alternatives []string
	Direction    Direction
	Left         int
	Right        int
	// Optional marks a relationship an OPTIONAL MATCH wrote: a node on the
	// other end of it may be missing without costing the row it hangs off.
	Optional bool
	// OptionalNode is the node the optional clause introduces, which is the
	// one that goes missing. It is meaningful only when Optional is set.
	OptionalNode int
	// Conditions are what the optional clause wrote beside the relationship:
	// its WHERE and any inline property map. They qualify the match rather
	// than the result, so they belong to this relationship and not to the
	// query's WHERE -- a row that fails them keeps its place and loses the
	// optional node, which is what OPTIONAL MATCH means.
	Conditions []Predicate
	// Variable names the relationship when the query binds it, as in
	// -[e:WORKS_AT]->, so RETURN can return it as a relationship value. It is
	// empty for an anonymous relationship.
	Variable string
	// Clause is which MATCH wrote this relationship. Several MATCH clauses
	// describe one shape, but Cypher's rule that a pattern may not traverse
	// the same relationship twice holds inside a single MATCH and not between
	// two of them, so the hops have to remember where they came from.
	Clause int
	Pos    Position
}

// PropertyRef is a variable.property reference. Without a variable it is a value
// an earlier stage passed on, by the name of the column that stage returns; it
// is then read, compared and grouped by like any other property.
type PropertyRef struct {
	Variable string
	Property string
	Pos      Position
}

func (p PropertyRef) carried() bool { return p.Variable == "" }

func (p PropertyRef) String() string {
	if p.carried() {
		return p.Property
	}
	return p.Variable + "." + p.Property
}

// Predicate is one node of a WHERE expression. The shapes below are the whole
// set: anything else the grammar allows is refused while reading the query, so
// later stages never meet a predicate they cannot generate.
type Predicate interface {
	predicatePosition() Position
}

// Comparison is a property against a value.
type Comparison struct {
	Left     PropertyRef
	Operator string
	Right    Operand
	Pos      Position
}

func (c Comparison) predicatePosition() Position { return c.Pos }

// PropertyComparison is one property against another, as in
// o.shipped < o.ordered or a.code = b.code.
type PropertyComparison struct {
	Left     PropertyRef
	Operator string
	Right    PropertyRef
	Pos      Position
}

func (c PropertyComparison) predicatePosition() Position { return c.Pos }

// ExpressionComparison is a comparison where at least one side is computed,
// as in o.amount * o.rate > $floor. A property against a value stays a
// Comparison, so every stage that reads those keeps seeing the same shape.
type ExpressionComparison struct {
	Left     Expression
	Operator string
	Right    Expression
	Pos      Position
}

func (c ExpressionComparison) predicatePosition() Position { return c.Pos }

// LogicalOperator is AND, OR or XOR over two or more predicates. It keeps the
// operands of one operator flat rather than nesting them pairwise, which is
// how the source reads and how the generated SQL is written.
type LogicalOperator struct {
	Operator string // AND, OR, XOR
	Operands []Predicate
	Pos      Position
}

func (l LogicalOperator) predicatePosition() Position { return l.Pos }

// Negation is NOT applied to one predicate.
type Negation struct {
	Operand Predicate
	Pos     Position
}

func (n Negation) predicatePosition() Position { return n.Pos }

// NullCheck is IS NULL, or IS NOT NULL when negated.
type NullCheck struct {
	Property PropertyRef
	Negated  bool
	Pos      Position
}

func (n NullCheck) predicatePosition() Position { return n.Pos }

// Membership is IN over a list written in the query, or over one parameter
// that carries the whole list. An empty list literal matches nothing, which is
// what Cypher says and what the generator has to write explicitly because SQL
// has no empty IN.
//
// When ListParameter is set, Values is empty: the planner expands the
// parameter into literals, so generation sees the same shape either way.
type Membership struct {
	Property      PropertyRef
	Values        []Operand
	ListParameter *ParameterRef
	// ListName is IN over a name a WITH introduced; see Operand.Name.
	ListName *NameRef
	Negated  bool
	Pos      Position
}

func (m Membership) predicatePosition() Position { return m.Pos }

// StringMatch is STARTS WITH, ENDS WITH or CONTAINS: a property against a
// string that is matched literally, never as a pattern. Value is a literal or
// a parameter; that it is a string is checked once the parameter is known.
type StringMatch struct {
	Property PropertyRef
	Operator StringMatchOperator
	Value    Operand
	Pos      Position
}

func (s StringMatch) predicatePosition() Position { return s.Pos }

// ExpressionStringMatch is a StringMatch over toUpper, toLower or toString
// instead of a bare property, as in toLower(o.region) CONTAINS 'east'.
type ExpressionStringMatch struct {
	Left     Expression
	Operator StringMatchOperator
	Value    Operand
	Pos      Position
}

func (s ExpressionStringMatch) predicatePosition() Position { return s.Pos }

// StringMatchOperator names one of the three string predicates.
type StringMatchOperator string

const (
	StartsWith StringMatchOperator = "STARTS WITH"
	EndsWith   StringMatchOperator = "ENDS WITH"
	Contains   StringMatchOperator = "CONTAINS"
)

// LiteralKind tags which field of Literal carries the value.
type LiteralKind int

const (
	LiteralString LiteralKind = iota
	LiteralInteger
	LiteralFloat
	LiteralBoolean
	LiteralNull
)

// Literal is a constant written in the query. It keeps the decoded Go value,
// not the source text: escaping belongs to the target dialect and is applied
// once, at SQL generation.
type Literal struct {
	Kind    LiteralKind
	String  string
	Integer int64
	Float   float64
	Boolean bool
	// Temporal names the function a date was written with, as in
	// date('2026-08-13'). The value stays the text it was written as, and is
	// compared only with a date or time property.
	Temporal string
	// Now is set for date() and datetime() with no argument: the start of the
	// query, which the planner writes into String when it knows the clock.
	Now bool
	Pos Position
}

func (l Literal) describe() string {
	switch l.Kind {
	case LiteralString:
		if l.Now {
			return l.Temporal + "()"
		}
		return fmt.Sprintf("string %q", l.String)
	case LiteralInteger:
		return fmt.Sprintf("integer %d", l.Integer)
	case LiteralFloat:
		return fmt.Sprintf("float %v", l.Float)
	case LiteralBoolean:
		return fmt.Sprintf("boolean %v", l.Boolean)
	default:
		return "null"
	}
}

// Operand is a value written in the query: a literal, or a parameter that the
// request supplies. Both are values and never identifiers -- a parameter can
// change which rows come back, never which table or column is read.
type Operand struct {
	Literal   *Literal
	Parameter *ParameterRef
	// Name is a name a WITH introduced, as in p.code = code where code came
	// from an earlier WITH. The reader resolves it before planning: to a
	// constant, or to a semi-join on the values an earlier stage produced.
	Name *NameRef
}

// NameRef is a bare name standing where a value is expected.
type NameRef struct {
	Name string
	Pos  Position
}

// ParameterRef is $name, resolved against the request's parameters before the
// statement is generated.
type ParameterRef struct {
	Name string
	// Temporal is set for date($name) and its kin; see Literal.Temporal.
	Temporal string
	Pos      Position
}

// Projection is one RETURN item: a property, an aggregate over one, or a value
// computed from those. Exactly one of the three is set. Alias is what the
// column is called in the result; it defaults to the source text of what was
// projected.
type Projection struct {
	Property  *PropertyRef
	Aggregate *Aggregate
	// Expression is set only for a computed value. A property or an aggregate
	// written on its own keeps its own field, so every stage that handled
	// those before arithmetic existed still sees them the same way.
	Expression Expression
	// Value is set for a graph value -- a node, a relationship, a constant, a
	// map or collect -- instead of any of the fields above.
	Value GraphExpression
	Alias string
	Pos   Position
}

// Aggregate is count, sum, avg, min or max. Property and Argument are both nil
// for count(*), which counts rows rather than values.
type Aggregate struct {
	// Function is the SQL spelling, taken from a fixed set. Name is what the
	// author wrote, which is what an unaliased column is called: a result read
	// by key should carry the name the query used.
	Function string
	Name     string
	Distinct bool
	Property *PropertyRef
	// Variable is set for count(n) and count(DISTINCT n), which count the
	// node n rather than a value of it.
	Variable string
	// Argument is set instead of Property when the aggregate is over a
	// computed value, as in sum(o.price * o.quantity). ArgumentText is that
	// value as it was written, for naming the column.
	Argument     Expression
	ArgumentText string
	Pos          Position
}

// String renders the aggregate the way it was written, which is what an
// unaliased column is named after.
func (a Aggregate) String() string {
	inner := "*"
	switch {
	case a.Property != nil:
		inner = a.Property.String()
	case a.Argument != nil:
		inner = a.ArgumentText
	case a.Variable != "":
		inner = a.Variable
	}
	if a.Distinct {
		inner = "DISTINCT " + inner
	}
	return a.Name + "(" + inner + ")"
}

// SortKey is one ORDER BY item. It is a property, an aggregate written out
// again, the name of something the query returns, or a value computed from
// those.
type SortKey struct {
	Property   *PropertyRef
	Aggregate  *Aggregate
	Expression Expression
	Alias      string
	Descending bool
	Pos        Position
}

// Expression is a value RETURN computes: arithmetic over properties,
// aggregates, numbers and parameters. A property, an aggregate, a literal or a
// parameter is an expression on its own; Arithmetic and Negative combine them.
//
// Only RETURN and the argument of an aggregate take one. A condition still
// compares a property against a value, because a computed condition would be
// evaluated per row with nothing the planner can check it against.
type Expression interface {
	expressionPosition() Position
}

func (p PropertyRef) expressionPosition() Position  { return p.Pos }
func (l Literal) expressionPosition() Position      { return l.Pos }
func (p ParameterRef) expressionPosition() Position { return p.Pos }
func (a Aggregate) expressionPosition() Position    { return a.Pos }

// Arithmetic is +, -, *, / or % over two values. Pos is the operator's, which
// is what a rejection of the operation points at.
type Arithmetic struct {
	Operator string
	Left     Expression
	Right    Expression
	Pos      Position
}

func (a Arithmetic) expressionPosition() Position { return a.Pos }

// Negative is a leading minus on something other than a number written in the
// query; a minus on a literal is folded into the literal while reading.
type Negative struct {
	Operand Expression
	Pos     Position
}

func (n Negative) expressionPosition() Position { return n.Pos }

// ConditionValue is a condition returned as a value, as in
// RETURN o.region STARTS WITH 'E' AS east: true, false, or null when the
// condition cannot be decided, which is what the same condition in WHERE
// treats as not matching. It is only ever a whole RETURN item, never part of a
// computation.
type ConditionValue struct {
	Predicate Predicate
	Pos       Position
}

func (c ConditionValue) expressionPosition() Position { return c.Pos }

// CaseValue is CASE: the result of the first branch whose condition holds,
// else Else, else null. The simple form, CASE x WHEN v THEN ..., is read as
// the searched one with the conditions x = v, so every later stage sees one
// shape.
type CaseValue struct {
	Whens []CaseWhen
	Else  Expression // nil when the query wrote no ELSE
	Pos   Position
}

// CaseWhen is one WHEN ... THEN ... branch.
type CaseWhen struct {
	Condition Predicate
	Result    Expression
}

func (c CaseValue) expressionPosition() Position { return c.Pos }

// Coalesce is coalesce(a, b, ...): the first argument that is not null.
type Coalesce struct {
	Arguments []Expression
	Pos       Position
}

func (c Coalesce) expressionPosition() Position { return c.Pos }

// SemiJoin keeps the rows whose property is among the values an earlier stage
// produced, as in
//
//	MATCH (b:BOM)-->(m:Material {code: '606'}) WITH DISTINCT b.product AS code
//	MATCH (p:Product) WHERE p.number = code RETURN p.name
//
// Each row is kept once however often its value occurs in that stage, which
// is what the WITH's DISTINCT or collect makes the query mean. Sub is the
// earlier stage, returning the values as its only column.
type SemiJoin struct {
	Outer PropertyRef
	Sub   *Query
	Pos   Position
}

func (s SemiJoin) predicatePosition() Position { return s.Pos }

// Union is UNION or UNION ALL over queries that each return the same columns.
// All keeps every row; without it repeated rows are returned once.
type Union struct {
	Parts []*Query
	All   bool
	// Sum, when set, says the parts are one count split by relation type;
	// see expandUntyped.
	Sum *UnionSum
}
