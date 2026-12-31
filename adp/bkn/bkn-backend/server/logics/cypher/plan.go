// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"errors"
	"fmt"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

// The planner turns an accepted query plus the model into the shape of one
// SELECT: which resources are read, how they are joined, and which columns
// come out. It resolves every name against the schema, so generation after it
// only formats -- it never has to look anything up, and cannot invent a column
// that the model does not have.

// Plan is one SELECT statement, still in terms the generator can format for
// any dialect.
type Plan struct {
	NetworkID string
	Branch    string
	Tables    []PlanTable
	Joins     []PlanJoin
	Where     PlanPredicate
	GroupBy   []PlanColumn
	Select    []PlanColumn
	Distinct  bool
	OrderBy   []PlanOrder
	Skip      *int64
	Limit     *int64

	// Grouped says the query aggregates even when no returned column does,
	// as when a WITH aggregated and RETURN shows only what it grouped by.
	// Having is the condition each group must meet, from the WHERE of that
	// WITH; it reads aggregates over the group.
	Grouped bool
	Having  PlanPredicate

	// Intersection, when set, is the whole statement; see Query.Intersection.
	Intersection *PlanIntersection
	// Union, when set, is the whole statement; see Query.Union.
	Union *PlanUnion

	// Carried is an earlier stage whose rows the statement reads, joined to
	// Tables, or alone when there are none; see Query.Carried.
	Carried *PlanCarried

	// Branches, when set, read the rows of a pattern whose relationships may
	// be of several relation types (-[:A|B]->): each is the plan of one
	// choice of relation types, and their matched rows are put together
	// before Select, GroupBy, Having, Distinct, OrderBy, Skip and Limit
	// apply to all of them. Tables, Joins and Where are then the query
	// as written, each such relationship standing as its first relation type,
	// for what describes the query; only the branches are read. See
	// alternatives.go.
	Branches []PlanBranch

	// SQLOnly marks a plan only the SQL path answers: one that reads an
	// earlier stage, CASE and coalesce.
	SQLOnly bool
	// SQLPreferred marks a plan the bind-join executor answers too, but by
	// reading rows the SQL path would filter where they are stored: it goes to
	// SQL wherever SQL can read its resources.
	SQLPreferred bool

	// Properties lists, in the model's own terms, every property the query
	// names: what it returns, filters on, sorts by or aggregates over. Join
	// keys and the primary keys that keep relationships distinct are not in
	// it -- they come from the model, not from the query. Generation ignores
	// it; it is what the caller must be allowed to read before the statement
	// runs.
	Properties []PlanProperty
}

// PlanProperty is one property the query names, on one object type.
type PlanProperty struct {
	ObjectTypeID string
	Property     string
}

// PlanTable is one node of the pattern, bound to the resource behind its
// object type. ResourceID goes into the {{resource_id}} placeholder that
// vega-backend substitutes, so the physical table name never appears here.
type PlanTable struct {
	Alias        string
	Variable     string
	ObjectTypeID string
	ResourceID   string
	Label        string
	// Optional marks a table an OPTIONAL MATCH introduced: it is read through
	// an outer join, so its columns are null on a row that found nothing. Every
	// condition over it belongs to that join rather than to WHERE.
	Optional bool
	// Backing marks the resource an indirect relation reads its links from.
	// It is not a node: it has no object type, no variable and no row policy
	// of its own, and it is read only through the join it belongs to.
	Backing bool
	// BranchOnly marks a table of a branched plan that only one branch reads:
	// a backing table of one of its relation types, or a node a branch adds
	// to find no relationship of any type. It is not part of the query as
	// written.
	BranchOnly bool
	// PermissionFilter restricts this table before it participates in any join.
	PermissionFilter PlanPredicate
}

// PlanJoin joins two tables on the key pairs of a relation type.
//
// Readings holds one set of key pairs per way a direct relation can be read.
// A directed pattern has one; an undirected one between two nodes of the same
// object type has two, and a row matches if either holds.
//
// An indirect relation has no key pairs between its ends: it links them
// through a row of its backing resource, which Backing describes, and
// Readings stays empty.
type PlanJoin struct {
	Left           int
	Right          int
	RelationTypeID string
	// Alternatives are the relation types the relationship may be, first
	// RelationTypeID, when it may be several; the plan's branches read them.
	Alternatives []string
	Direction    Direction
	// Variable is the relationship's name when the query binds it.
	Variable string
	Readings [][]PlanJoinKey
	// Optional makes this an outer join: the row on the anchor side survives
	// whether or not the other side has a match.
	Optional bool
	// OptionalTable is the table the outer join attaches, which is the side
	// that goes null. It is meaningful only when Optional is set.
	OptionalTable int
	// Conditions qualify the match rather than the result, so they are written
	// into the join and not into WHERE. On an outer join that difference is
	// the whole semantics: in WHERE they would turn it back into an inner one
	// and drop the rows it exists to keep.
	Conditions []PlanPredicate
	// Backing is set for an indirect relation.
	Backing *PlanBacking
	// Filtered marks a filtered_cross_join relation: it has no key pairs, and
	// Filter -- both ends' conditions together, nil when they always hold --
	// is what links two rows.
	Filtered bool
	Filter   PlanPredicate
}

// PlanBacking is how an indirect relation links its two ends: a row of the
// backing table matches the left table on LeftKeys and the right table on
// RightKeys, in pattern order. Every key pair of both sides has to hold on the
// same backing row, so a link row that matches one end on part of its keys
// links nothing.
type PlanBacking struct {
	Table int
	// LeftKeys pair a column of the left table (LeftColumn) with a column of
	// the backing table (RightColumn).
	LeftKeys []PlanJoinKey
	// RightKeys pair a column of the backing table (LeftColumn) with a column
	// of the right table (RightColumn).
	RightKeys []PlanJoinKey
}

// PlanJoinKey is one equality between a column of the left table and a column
// of the right one.
type PlanJoinKey struct {
	LeftColumn  string
	RightColumn string
}

// PlanColumn is one output column: a column of a table, an aggregate over
// one, or a value computed from those. Exactly one of the three is set.
type PlanColumn struct {
	Table      int
	Column     string
	Property   string
	Alias      string
	Aggregate  *PlanAggregate
	Expression PlanExpression
	// Graph is set for a graph value instead of the fields above.
	Graph PlanGraph
}

// aggregates reports whether the column collapses rows: it is an aggregate, it
// computes something from one, or it collects.
func (c PlanColumn) aggregates() bool {
	return c.Aggregate != nil || (c.Expression != nil && planContainsAggregate(c.Expression)) ||
		(c.Graph != nil && planGraphCollects(c.Graph))
}

// PlanAggregate is COUNT, SUM, AVG, MIN or MAX. Star is count(*), which counts
// rows and names no column. Argument is set instead of a column when the
// aggregate is over a computed value.
type PlanAggregate struct {
	Function string
	Distinct bool
	Star     bool
	Table    int
	Column   string
	Property string
	Argument PlanExpression
	// Keys are the further primary key columns counted with Column: those of
	// a node whose object type has more than one, or both ends' keys for
	// count(DISTINCT r). Each combination is counted once.
	Keys []PlanAggregateKey
}

// PlanAggregateKey is one further primary key column of what is counted.
// Table is the aggregate's own table for a node, and either end's table for
// count(DISTINCT r), which tells relationships apart by both ends' keys.
type PlanAggregateKey struct {
	Table    int
	Column   string
	Property string
}

func (PlanAggregate) planExpression() {}

// PlanExpression is a computed value with every name resolved and every
// parameter bound, like PlanPredicate is for conditions.
type PlanExpression interface {
	planExpression()
}

// PlanValueColumn is a column read as a value inside a computation.
type PlanValueColumn struct {
	Table    int
	Column   string
	Property string
	// DateKind is "date" or "datetime" where date arithmetic reads the column,
	// and empty elsewhere.
	DateKind string
}

func (PlanValueColumn) planExpression() {}

// PlanValueLiteral is a number written in the query or bound from a parameter.
// InputPointer says which of the two, the way a condition's does.
type PlanValueLiteral struct {
	Value        Literal
	InputPointer string
}

func (PlanValueLiteral) planExpression() {}

// PlanArithmetic is +, -, *, / or % over two values.
type PlanArithmetic struct {
	Operator string
	Left     PlanExpression
	Right    PlanExpression
}

func (PlanArithmetic) planExpression() {}

// PlanNegative is a leading minus on a value.
type PlanNegative struct {
	Operand PlanExpression
}

func (PlanNegative) planExpression() {}

// PlanConditionValue is a condition returned as a value: true, false, or null
// when it cannot be decided.
type PlanConditionValue struct {
	Predicate PlanPredicate
}

func (PlanConditionValue) planExpression() {}

func planContainsAggregate(value PlanExpression) bool {
	switch node := value.(type) {
	case PlanAggregate:
		return true
	case PlanArithmetic:
		return planContainsAggregate(node.Left) || planContainsAggregate(node.Right)
	case PlanNegative:
		return planContainsAggregate(node.Operand)
	case PlanCase, PlanCoalesce, PlanScalarFunction, PlanDateShift, PlanDateDiff, PlanConditionValue:
		for _, part := range caseValues(value) {
			if planContainsAggregate(part) {
				return true
			}
		}
		for _, condition := range caseConditions(value) {
			if planPredicateAggregates(condition) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// PlanPredicate is the WHERE tree with every name resolved and every parameter
// bound. Generation walks it and formats; it looks nothing up.
type PlanPredicate interface {
	planPredicate()
}

// PlanCondition is one comparison of a column against a value.
type PlanCondition struct {
	Table        int
	Column       string
	Property     string
	Operator     string
	Value        Literal
	InputPointer string
}

func (PlanCondition) planPredicate() {}

// PlanLogical is AND or OR over two or more conditions.
type PlanLogical struct {
	Operator string
	Operands []PlanPredicate
}

func (PlanLogical) planPredicate() {}

// PlanNegation is NOT over one condition.
type PlanNegation struct {
	Operand PlanPredicate
}

func (PlanNegation) planPredicate() {}

// PlanNullCheck is IS NULL, or IS NOT NULL when negated.
type PlanNullCheck struct {
	Table    int
	Column   string
	Property string
	Negated  bool
}

func (PlanNullCheck) planPredicate() {}

// PlanMembership is IN over values written in the query or carried by one
// list parameter.
type PlanMembership struct {
	Table         int
	Column        string
	Property      string
	Values        []Literal
	InputPointers []string
	// ListInputPointer is set when the whole list came from one parameter
	// (IN $name); it points at that parameter, and InputPointers is empty.
	ListInputPointer string
	Negated          bool
}

func (PlanMembership) planPredicate() {}

// PlanRelationMembership carries a trusted, source-local relationship constraint.
type PlanRelationMembership struct {
	Table  int
	Column string
	Scope  relationfilter.Filter
}

func (*PlanRelationMembership) planPredicate() {}

// LikePattern marks a stored filter condition whose value is already a complete
// SQL LIKE pattern. It is not a Cypher operator and is never parsed from text.
const LikePattern StringMatchOperator = "LIKE PATTERN"

// PlanStringMatch is a Cypher string match or a stored complete LIKE pattern.
// The value is kept as written; generation handles the two meanings separately.
type PlanStringMatch struct {
	Table        int
	Column       string
	Property     string
	Operator     StringMatchOperator
	Value        string
	InputPointer string
}

func (PlanStringMatch) planPredicate() {}

// PlanExpressionStringMatch is a Cypher string match over a computed string.
type PlanExpressionStringMatch struct {
	Left         PlanExpression
	Operator     StringMatchOperator
	Value        string
	InputPointer string
}

func (PlanExpressionStringMatch) planPredicate() {}

// PlanExpressionComparison compares two values when at least one of them is
// computed.
type PlanExpressionComparison struct {
	Left     PlanExpression
	Operator string
	Right    PlanExpression
}

func (PlanExpressionComparison) planPredicate() {}

// PlanColumnComparison compares two columns: one property against another as
// the query wrote it, or two hops the planner requires to differ so that a
// pattern does not traverse the same relationship twice.
type PlanColumnComparison struct {
	LeftTable   int
	LeftColumn  string
	Operator    string
	RightTable  int
	RightColumn string
	// LeftProperty and RightProperty are set when the query wrote the
	// comparison, and empty when the planner added it.
	LeftProperty  string
	RightProperty string
}

func (PlanColumnComparison) planPredicate() {}

// PlanSemiJoin keeps a row when its column's value is among the values Sub
// returns. Sub is a complete plan of its own with one DISTINCT column; it is
// authorized and row-filtered like the plan it belongs to.
type PlanSemiJoin struct {
	Table    int
	Column   string
	Property string
	Sub      *Plan
}

func (PlanSemiJoin) planPredicate() {}

// PlanNever is a condition that never holds. It says so explicitly rather than
// leaving an empty operator list behind, which would generate SQL that does
// not parse.
type PlanNever struct{}

func (PlanNever) planPredicate() {}

// PlanOrder is one ORDER BY term: a column, an aggregate, or the name of an
// output column. Ordering by the output name is how a grouped result is sorted
// by something the query already computed, without computing it twice.
type PlanOrder struct {
	Table      int
	Column     string
	Property   string
	Aggregate  *PlanAggregate
	Expression PlanExpression
	Alias      string
	Descending bool
}

// PlanError is a query that parses and is inside the subset but does not fit
// the model it was run against: an unknown label, a relationship whose
// endpoints do not line up, a property that is not there.
type PlanError struct {
	Pos Position
	Err error
}

func (e *PlanError) Error() string {
	// Something outside the query text, such as object_properties, has no
	// position to point at.
	if e.Pos == (Position{}) {
		return e.Err.Error()
	}
	return fmt.Sprintf("line %d:%d: %v", e.Pos.Line, e.Pos.Column, e.Err)
}

func (e *PlanError) Unwrap() error { return e.Err }

func planErrorf(pos Position, format string, args ...any) error {
	return &PlanError{Pos: pos, Err: fmt.Errorf(format, args...)}
}

// planner carries the state that resolution needs: the schema, the tables
// built so far, and which variable names them.
type planner struct {
	schema     *Schema
	parameters map[string]any
	// now is the start of the query; see CompileOptions.Now.
	now  time.Time
	plan *Plan
	// hops records what each relationship of the pattern ended up connecting,
	// which is what the relationship-uniqueness rule compares.
	hops []plannedHop
	// distinctness holds the conditions that keep one pattern from traversing
	// the same relationship twice. They are conditions, but they come from the
	// pattern rather than from anything the author wrote.
	distinctness []PlanPredicate
	objectType   []*interfaces.ObjectType // per table, parallel to plan.Tables
	tableOf      map[string]int           // variable name to table index
	// groupKeys are what a WITH grouped by, resolved to columns.
	groupKeys []PlanColumn
	// groupedNodes are the nodes a WITH grouped by as a whole. Grouped by its
	// keys, each group holds one object, so every property of it has one value
	// per group.
	groupedNodes map[string]bool
	// relationshipOf maps a relationship variable to the join it names.
	relationshipOf map[string]joinVariable
	// snapshotProperties are the properties object_properties asks of each
	// node variable, and snapshotUsed which of them the query returns.
	snapshotProperties map[string][]string
	snapshotUsed       map[string]bool
	// carriedTypes are the types of the columns an earlier stage returns, empty
	// where the model does not say one, and passedColumns the nodes those that
	// hold a property of a passed-on node belong to.
	carriedTypes  map[string]string
	passedColumns map[string]string
	// passedKeys are the columns that identify each node the stage passed on.
	passedKeys map[string][]string
}

// CompileOptions carries what the query itself does not: the values its
// parameters stand for.
type CompileOptions struct {
	Parameters map[string]any
	// ObjectProperties names, per node variable, the properties a returned
	// node value carries besides its identity.
	ObjectProperties map[string][]string
	// Now is the start of the query, which date() and datetime() with no
	// argument stand for. It is read once and passed to every part of the
	// query, so each of them sees the same instant; the current time is used
	// when it is zero.
	Now time.Time
}

// Compile binds a query to a knowledge network and produces its plan.
func Compile(query *Query, schema *Schema, options CompileOptions) (*Plan, error) {
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	if err := bindRowCounts(query, options.Parameters); err != nil {
		return nil, err
	}
	if err := bindNullChecks(query, options.Parameters); err != nil {
		return nil, err
	}
	if hasUntyped(query) {
		expanded, err := expandUntyped(query, schema)
		if err != nil {
			return nil, err
		}
		query = expanded
	}
	if query.Intersection != nil {
		return compileIntersection(query.Intersection, schema, options)
	}
	if query.Union != nil {
		return compileUnion(query.Union, schema, options)
	}
	if hasAlternatives(query.Pattern) {
		return compileAlternatives(query, schema, options)
	}
	return compilePattern(query, schema, options)
}

// compilePattern plans a query that is one pattern: no UNION, no comparison
// of two lists, and every relationship planned as one relation type -- the
// first, where it lists several.
func compilePattern(query *Query, schema *Schema, options CompileOptions) (*Plan, error) {
	p := &planner{
		schema:     schema,
		parameters: options.Parameters,
		now:        options.Now,
		plan: &Plan{
			NetworkID: schema.KNID, Branch: schema.Branch,
			Distinct: query.Distinct, Skip: query.Skip, Limit: query.Limit,
			Grouped: query.Grouped,
		},
		tableOf:            map[string]int{},
		relationshipOf:     map[string]joinVariable{},
		snapshotProperties: options.ObjectProperties,
		snapshotUsed:       map[string]bool{},
	}
	if err := p.planPattern(query.Pattern, query.Carried); err != nil {
		return nil, err
	}
	if err := p.aliasedSnapshots(query.Return); err != nil {
		return nil, err
	}
	if err := p.planWhere(query.Where); err != nil {
		return nil, err
	}
	if err := p.planGroupKeys(query.GroupKeys); err != nil {
		return nil, err
	}
	if err := p.planReturn(query.Return); err != nil {
		return nil, err
	}
	if query.Having != nil {
		having, err := p.planPredicate(query.Having)
		if err != nil {
			return nil, err
		}
		p.plan.Having = having
		// A property the condition reads outside an aggregate belongs to a
		// node the WITH grouped by, so grouping by it as well changes no
		// group; it is what lets the database read it for the group.
		for _, column := range havingColumns(having) {
			if !hasColumn(p.plan.GroupBy, column) {
				p.plan.GroupBy = append(p.plan.GroupBy, column)
			}
		}
	}
	if err := p.planOrderBy(query.OrderBy); err != nil {
		return nil, err
	}
	if err := p.checkGraphReturn(query.Return); err != nil {
		return nil, err
	}
	return p.plan, nil
}

// planPattern plans the tables and joins of a pattern. The carried stage is
// planned between them: it joins on the tables, and the condition of an
// OPTIONAL MATCH may read a value it named.
func (p *planner) planPattern(pattern Pattern, carried *CarriedStage) error {
	for _, node := range pattern.Nodes {
		if err := p.addTable(node); err != nil {
			return err
		}
	}
	if carried != nil {
		if err := p.planCarried(carried); err != nil {
			return err
		}
	}
	// Arrows written the wrong way round are reported together, so a query with
	// several is put right in one go.
	var reversed []string
	var first Position
	for _, edge := range pattern.Edges {
		if err := p.addJoin(edge, edge.Left, edge.Right); err != nil {
			var arrow reversedArrow
			if !errors.As(err, &arrow) {
				return err
			}
			if len(reversed) == 0 {
				first = edge.Pos
			}
			reversed = append(reversed, arrow.Error())
			continue
		}
		// A relationship of several relation types stands here as the first;
		// the join records them all for what describes the query.
		p.plan.Joins[len(p.plan.Joins)-1].Alternatives = edge.Alternatives
	}
	if len(reversed) > 0 {
		return planErrorf(first, "%s", strings.Join(reversed, "; "))
	}
	return p.keepRelationshipsDistinct(pattern)
}

// keepRelationshipsDistinct adds what Cypher requires and SQL has no notion
// of: one MATCH may not traverse the same relationship twice.
//
// A relationship here is a pair of rows -- one on the relation's source side,
// one on its target side -- so two hops over the same relation type are the
// same relationship exactly when both pairs coincide. Every pair of such hops
// within one MATCH is compared, not only neighbouring ones: hops with another
// hop between them can coincide just as easily, and two hops in the same
// direction coincide on a row that points at itself.
//
// Hops from different MATCH clauses are left alone. The rule is scoped to a
// clause in openCypher, and applying it across clauses would quietly drop rows
// a caller asked for: `MATCH (a)-[:R]->(b) MATCH (a)-[:R]->(c)` is how one asks
// for every pair of things a reaches, b = c included.
func (p *planner) keepRelationshipsDistinct(pattern Pattern) error {
	if err := p.refuseUndirectedRepeats(pattern); err != nil {
		return err
	}
	for i := 0; i < len(p.hops); i++ {
		for j := i + 1; j < len(p.hops); j++ {
			if p.hops[i].clause != p.hops[j].clause ||
				p.hops[i].relationType != p.hops[j].relationType ||
				p.hops[i].optional || p.hops[j].optional {
				continue
			}
			distinct, err := p.differentEdges(p.hops[i], p.hops[j])
			if err != nil {
				return err
			}
			p.distinctness = append(p.distinctness, distinct)
		}
	}
	return nil
}

// refuseUndirectedRepeats turns away the one shape the rule cannot be stated
// for: which reading of an undirected hop matched decides whether it repeats
// another hop, and a condition cannot ask that after the fact. Like the rule
// itself this looks inside one MATCH only -- two undirected hops in separate
// clauses never had to be distinct.
//
// Hops are compared by the relation type they resolved to, not by what the
// query wrote: one relation type may be written by id in one hop and by name in
// the other, and two relation types may share a name.
func (p *planner) refuseUndirectedRepeats(pattern Pattern) error {
	relationTypes := make([]string, len(pattern.Edges))
	for i, edge := range pattern.Edges {
		relationType, err := p.relationTypeOf(edge, edge.Left, edge.Right)
		if err != nil {
			return err
		}
		relationTypes[i] = relationType.RTID
	}
	for i, edge := range pattern.Edges {
		if edge.Direction != Undirected {
			continue
		}
		for j, other := range pattern.Edges {
			if i == j || other.Clause != edge.Clause || relationTypes[j] != relationTypes[i] {
				continue
			}
			return planErrorf(edge.Pos,
				"a pattern with two hops over %q cannot have one of them undirected; write the directions out",
				edge.Type)
		}
	}
	return nil
}

// differentEdges says two hops did not traverse the same relationship: their
// source rows and their target rows are not both the same.
func (p *planner) differentEdges(first, second plannedHop) (PlanPredicate, error) {
	var same []PlanPredicate
	for _, side := range [][2]int{{first.source, second.source}, {first.target, second.target}} {
		if side[0] == side[1] {
			// Both hops meet the same table on this side, so the rows are the
			// same by construction and there is nothing to compare.
			continue
		}
		equal, err := p.sameRow(side[0], side[1], second.pos)
		if err != nil {
			return nil, err
		}
		same = append(same, equal...)
	}
	switch len(same) {
	case 0:
		// The two hops meet the same tables on both sides, so they are the
		// same relationship by construction. Cypher requires them to be
		// different, which nothing can satisfy.
		return PlanNever{}, nil
	case 1:
		return PlanNegation{Operand: same[0]}, nil
	default:
		return PlanNegation{Operand: PlanLogical{Operator: "AND", Operands: same}}, nil
	}
}

// sameRow compares two tables of one object type by primary key, which is the
// only thing that identifies a row here.
func (p *planner) sameRow(left, right int, pos Position) ([]PlanPredicate, error) {
	keys := p.objectType[left].PrimaryKeys
	if len(keys) == 0 {
		return nil, planErrorf(pos,
			"object type %q has no primary key, so this pattern cannot be checked for traversing the same relationship twice",
			p.objectType[left].OTID)
	}

	equal := make([]PlanPredicate, 0, len(keys))
	for _, key := range keys {
		leftColumn, err := p.schema.Column(p.objectType[left], key)
		if err != nil {
			return nil, &PlanError{Pos: pos, Err: err}
		}
		rightColumn, err := p.schema.Column(p.objectType[right], key)
		if err != nil {
			return nil, &PlanError{Pos: pos, Err: err}
		}
		equal = append(equal, PlanColumnComparison{
			LeftTable: left, LeftColumn: leftColumn,
			Operator:   "=",
			RightTable: right, RightColumn: rightColumn,
		})
	}
	return equal, nil
}

// plannedHop is one relationship of the pattern after direction is settled:
// which table holds the relation's source rows and which holds its targets.
type plannedHop struct {
	relationType string
	source       int
	target       int
	clause       int
	// optional marks a hop an OPTIONAL MATCH wrote. The uniqueness rule does
	// not reach it: the condition it would add belongs in WHERE, where it
	// would drop the very rows the outer join kept.
	optional bool
	pos      Position
}

func (p *planner) addTable(node NodeRef) error {
	objectType, err := p.schema.ResolveLabel(node.Label)
	if err != nil {
		return &PlanError{Pos: node.Pos, Err: err}
	}
	resourceID, err := p.schema.ResourceID(objectType)
	if err != nil {
		return &PlanError{Pos: node.Pos, Err: err}
	}

	index := len(p.plan.Tables)
	if node.Variable != "" {
		if previous, taken := p.tableOf[node.Variable]; taken {
			// Reusing a variable means the same rows on both sides, which is a
			// self-join the planner does not build yet -- and silently
			// treating it as two independent nodes would return the wrong
			// rows.
			return planErrorf(node.Pos, "variable %q is already bound to %q; use a different name",
				node.Variable, p.plan.Tables[previous].Label)
		}
		p.tableOf[node.Variable] = index
	}
	p.plan.Tables = append(p.plan.Tables, PlanTable{
		Alias:        fmt.Sprintf("t%d", index),
		Variable:     node.Variable,
		ObjectTypeID: objectType.OTID,
		ResourceID:   resourceID,
		Label:        node.Label,
		Optional:     node.Optional,
	})
	p.objectType = append(p.objectType, objectType)
	return nil
}

// addJoin turns one relationship of the pattern into a join. The relation type
// decides which side is source and which is target; the arrow in the query
// decides which pattern node plays which role. An undirected relationship
// leaves that open, so every reading the object types allow is kept and the
// row matches if any of them holds.
func (p *planner) addJoin(edge EdgeRef, left, right int) error {
	relationType, err := p.relationTypeOf(edge, left, right)
	if err != nil {
		return err
	}
	switch relationType.Type {
	case interfaces.RELATION_TYPE_DIRECT:
	case interfaces.RELATION_TYPE_INDIRECT:
		return p.addIndirectJoin(edge, relationType, left, right)
	case interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN:
		return p.addFilteredCrossJoin(edge, relationType, left, right)
	default:
		return planErrorf(edge.Pos, "relation type %q is a %s relation, which a pattern cannot use",
			relationType.RTName, relationType.Type)
	}

	mappings, ok := relationType.MappingRules.([]interfaces.Mapping)
	if !ok || len(mappings) == 0 {
		return planErrorf(edge.Pos, "relation type %q has no key mapping to join on", relationType.RTName)
	}

	join := PlanJoin{
		Left: left, Right: right, RelationTypeID: relationType.RTID, Direction: edge.Direction,
		Optional: edge.Optional, OptionalTable: edge.OptionalNode, Variable: edge.Variable,
	}
	var readForwards []bool
	for _, forwards := range p.readings(edge.Direction) {
		source, target := left, right
		if !forwards {
			source, target = right, left
		}
		if p.objectType[source].OTID != relationType.SourceObjectTypeID ||
			p.objectType[target].OTID != relationType.TargetObjectTypeID {
			continue
		}
		keys, err := p.joinKeys(mappings, source, target, forwards)
		if err != nil {
			return err
		}
		join.Readings = append(join.Readings, keys)
		readForwards = append(readForwards, forwards)
		// One hop is recorded per edge, not per reading. An undirected edge
		// has two readings and no recorded hop: a lone one has nothing to
		// coincide with, and one beside another over the same relation type
		// is refused before this.
		if edge.Direction != Undirected {
			p.hops = append(p.hops, plannedHop{
				relationType: relationType.RTID,
				source:       source,
				target:       target,
				clause:       edge.Clause,
				optional:     edge.Optional,
				pos:          edge.Pos,
			})
		}
	}

	if len(join.Readings) == 0 {
		return p.unconnected(edge, relationType, left, right)
	}
	if edge.Variable != "" {
		if err := p.bindRelationship(edge, relationType, mappings, readForwards, left, right); err != nil {
			return err
		}
	}
	for _, condition := range edge.Conditions {
		planned, err := p.planPredicate(condition)
		if err != nil {
			return err
		}
		join.Conditions = append(join.Conditions, planned)
	}
	p.plan.Joins = append(p.plan.Joins, join)
	return nil
}

// bindRelationship records a relationship variable. Its value says which end
// is the source, so a relationship whose direction the model leaves open --
// an undirected one between two nodes of the same object type -- is refused
// rather than given a direction it may not have.
func (p *planner) bindRelationship(edge EdgeRef, relationType *interfaces.RelationType, mappings []interfaces.Mapping,
	readForwards []bool, left, right int) error {
	if _, taken := p.tableOf[edge.Variable]; taken {
		return planErrorf(edge.Pos, "variable %q names a node already; use a different name for the relationship",
			edge.Variable)
	}
	if _, taken := p.relationshipOf[edge.Variable]; taken {
		return planErrorf(edge.Pos, "relationship variable %q is bound twice; use a different name", edge.Variable)
	}
	if len(readForwards) != 1 {
		return planErrorf(edge.Pos,
			"relationship %q could run either way between these nodes; write its direction to return it", edge.Variable)
	}
	source, target := left, right
	if !readForwards[0] {
		source, target = right, left
	}
	p.relationshipOf[edge.Variable] = joinVariable{
		join: len(p.plan.Joins), sourceTable: source, targetTable: target,
		mappings: mappings, digest: relationDigest(relationType, mappings), pos: edge.Pos,
	}
	return nil
}

// relationTypeOf resolves the relation type an edge names. A name several
// relation types share settles on the one that joins the object types at the
// edge's ends the way its arrow reads.
func (p *planner) relationTypeOf(edge EdgeRef, left, right int) (*interfaces.RelationType, error) {
	if edge.Type == "" {
		// expandUntyped gives every relationship of the queries it accepts a
		// type; one still without a type is in a query it does not accept.
		return nil, planErrorf(edge.Pos, untypedShapeHint)
	}
	relationType, err := p.schema.ResolveRelationType(edge.Type, func(rt *interfaces.RelationType) bool {
		for _, forwards := range p.readings(edge.Direction) {
			source, target := left, right
			if !forwards {
				source, target = right, left
			}
			if p.objectType[source].OTID == rt.SourceObjectTypeID &&
				p.objectType[target].OTID == rt.TargetObjectTypeID {
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, &PlanError{Pos: edge.Pos, Err: err}
	}
	return relationType, nil
}

// reversedArrow is the refusal of an arrow that only runs the wrong way.
type reversedArrow string

func (a reversedArrow) Error() string { return string(a) }

// unconnected refuses a relationship whose relation type does not join the
// object types at its ends the way its arrow reads. An arrow that is only the
// wrong way round is answered with the pattern to write instead, and ends the
// relation type does not join with the relation types that do.
func (p *planner) unconnected(edge EdgeRef, relationType *interfaces.RelationType, left, right int) error {
	joins := func(rt *interfaces.RelationType, source, target int) bool {
		return rt.SourceObjectTypeID == p.objectType[source].OTID && rt.TargetObjectTypeID == p.objectType[target].OTID
	}
	source, target := p.schema.objectTypeName(relationType.SourceObjectTypeID), p.schema.objectTypeName(relationType.TargetObjectTypeID)
	for _, ends := range [][2]int{{left, right}, {right, left}} {
		if joins(relationType, ends[0], ends[1]) {
			return &PlanError{Pos: edge.Pos, Err: reversedArrow(fmt.Sprintf(
				"relation type %q goes from %q to %q, so this arrow is the wrong way round; write %s-[%s:%s]->%s",
				relationType.RTName, source, target,
				p.nodePattern(ends[0]), cypherName(edge.Variable), cypherName(edge.Type), p.nodePattern(ends[1])))}
		}
	}
	others := ", and neither does any other relation type"
	if fitting := p.schema.fittingRelationTypes(func(rt *interfaces.RelationType) bool {
		return joins(rt, left, right) || joins(rt, right, left)
	}); fitting != "" {
		others = "; what does: " + fitting
	}
	return planErrorf(edge.Pos, "relation type %q goes from %q to %q, which does not connect %q and %q%s",
		relationType.RTName, source, target,
		p.schema.objectTypeName(p.objectType[left].OTID), p.schema.objectTypeName(p.objectType[right].OTID), others)
}

// nodePattern writes a node of the pattern the way the query wrote it, without
// its conditions.
func (p *planner) nodePattern(index int) string {
	table := p.plan.Tables[index]
	variable := table.Variable
	if strings.HasPrefix(variable, "`") {
		variable = "" // anonymousVariable
	}
	return "(" + cypherName(variable) + ":" + cypherName(table.Label) + ")"
}

var plainCypherName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// cypherName writes a name for a query, in backticks when it needs them.
func cypherName(name string) string {
	if name == "" || plainCypherName.MatchString(name) {
		return name
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// readings lists the ways an edge may be read: one for a directed pattern,
// both for an undirected one.
func (p *planner) readings(direction Direction) []bool {
	return directionReadings(direction)
}

// directionReadings lists, as readings does, the ways a direction reads an
// edge: forwards from its left node, backwards, or both.
func directionReadings(direction Direction) []bool {
	switch direction {
	case Outgoing:
		return []bool{true}
	case Incoming:
		return []bool{false}
	default:
		return []bool{true, false}
	}
}

func (p *planner) joinKeys(mappings []interfaces.Mapping, source, target int, forwards bool) ([]PlanJoinKey, error) {
	keys := make([]PlanJoinKey, 0, len(mappings))
	for _, mapping := range mappings {
		sourceColumn, err := p.schema.Column(p.objectType[source], mapping.SourceProp.Name)
		if err != nil {
			return nil, &PlanError{Err: err}
		}
		targetColumn, err := p.schema.Column(p.objectType[target], mapping.TargetProp.Name)
		if err != nil {
			return nil, &PlanError{Err: err}
		}
		// Keys are stored left-to-right in pattern order, so the generator
		// does not have to know the direction again.
		leftColumn, rightColumn := sourceColumn, targetColumn
		if !forwards {
			leftColumn, rightColumn = targetColumn, sourceColumn
		}
		keys = append(keys, PlanJoinKey{LeftColumn: leftColumn, RightColumn: rightColumn})
	}
	return keys, nil
}

func (p *planner) planWhere(predicate Predicate) error {
	conditions := p.distinctness
	if predicate != nil {
		planned, err := p.planPredicate(predicate)
		if err != nil {
			return err
		}
		conditions = append(conditions, planned)
	}

	switch len(conditions) {
	case 0:
	case 1:
		p.plan.Where = conditions[0]
	default:
		p.plan.Where = PlanLogical{Operator: "AND", Operands: conditions}
	}
	return nil
}

func (p *planner) planPredicate(predicate Predicate) (PlanPredicate, error) {
	switch node := predicate.(type) {
	case Comparison:
		if node.Right.Name != nil {
			return nil, fmt.Errorf("name %q was not resolved before planning", node.Right.Name.Name)
		}
		table, column, err := p.resolveProperty(node.Left)
		if err != nil {
			return nil, err
		}
		value, err := p.resolveValue(node.Right, node.Pos)
		if err != nil {
			return nil, err
		}
		if err := p.normalizeDateComparison(table, node.Left.Property, &value, node.Right); err != nil {
			return nil, err
		}
		return PlanCondition{
			Table: table, Column: column, Property: node.Left.Property,
			Operator: node.Operator, Value: value, InputPointer: operandInputPointer(node.Right),
		}, nil

	case LogicalOperator:
		operands := make([]PlanPredicate, 0, len(node.Operands))
		for _, operand := range node.Operands {
			planned, err := p.planPredicate(operand)
			if err != nil {
				return nil, err
			}
			operands = append(operands, planned)
		}
		return PlanLogical{Operator: node.Operator, Operands: operands}, nil

	case Negation:
		operand, err := p.planPredicate(node.Operand)
		if err != nil {
			return nil, err
		}
		return PlanNegation{Operand: operand}, nil

	case NeverMatches:
		return PlanNever{}, nil

	case NullCheck:
		table, column, err := p.resolveProperty(node.Property)
		if err != nil {
			return nil, err
		}
		return PlanNullCheck{Table: table, Column: column, Property: node.Property.Property, Negated: node.Negated}, nil

	case Membership:
		if node.ListName != nil {
			return nil, fmt.Errorf("name %q was not resolved before planning", node.ListName.Name)
		}
		table, column, err := p.resolveProperty(node.Property)
		if err != nil {
			return nil, err
		}
		if node.ListParameter != nil {
			values, err := p.resolveListParameter(*node.ListParameter)
			if err != nil {
				return nil, err
			}
			for i := range values {
				if err := p.normalizeDateComparison(table, node.Property.Property, &values[i],
					Operand{Parameter: node.ListParameter}); err != nil {
					return nil, err
				}
			}
			return PlanMembership{
				Table: table, Column: column, Property: node.Property.Property,
				Values: values, Negated: node.Negated,
				ListInputPointer: parameterInputPointer(node.ListParameter.Name),
			}, nil
		}
		values := make([]Literal, 0, len(node.Values))
		inputPointers := make([]string, 0, len(node.Values))
		for _, value := range node.Values {
			resolved, err := p.resolveValue(value, node.Pos)
			if err != nil {
				return nil, err
			}
			if err := p.normalizeDateComparison(table, node.Property.Property, &resolved, value); err != nil {
				return nil, err
			}
			values = append(values, resolved)
			inputPointers = append(inputPointers, operandInputPointer(value))
		}
		return PlanMembership{
			Table: table, Column: column, Property: node.Property.Property,
			Values: values, InputPointers: inputPointers, Negated: node.Negated,
		}, nil

	case ExpressionComparison:
		return p.planExpressionComparison(node)

	case PropertyComparison:
		return p.planPropertyComparison(node)

	case SemiJoin:
		return p.planSemiJoin(node)

	case StringMatch:
		table, column, err := p.resolveProperty(node.Property)
		if err != nil {
			return nil, err
		}
		if propertyType, known := p.dataPropertyType(table, node.Property.Property); known && !stringMatchable(propertyType) {
			// MySQL casts a number to text and matches it; PostgreSQL and SQL
			// Server refuse the statement. Refusing here keeps every data
			// source to the same answer, and says why.
			return nil, planErrorf(node.Pos, "%s applies to string properties; %q is %s",
				node.Operator, node.Property.Property, propertyType)
		}
		value, err := p.matchedString(node.Operator, node.Value, node.Pos)
		if err != nil {
			return nil, err
		}
		return PlanStringMatch{
			Table: table, Column: column, Property: node.Property.Property,
			Operator: node.Operator, Value: value, InputPointer: operandInputPointer(node.Value),
		}, nil

	case ExpressionStringMatch:
		left, _, err := p.planResult(node.Left)
		if err != nil {
			return nil, err
		}
		value, err := p.matchedString(node.Operator, node.Value, node.Pos)
		if err != nil {
			return nil, err
		}
		return PlanExpressionStringMatch{
			Left: left, Operator: node.Operator, Value: value, InputPointer: operandInputPointer(node.Value),
		}, nil

	default:
		return nil, planErrorf(predicate.predicatePosition(), "unsupported predicate %T", predicate)
	}
}

// matchedString resolves the right side of a string match.
func (p *planner) matchedString(operator StringMatchOperator, operand Operand, pos Position) (string, error) {
	value, err := p.resolveValue(operand, pos)
	if err != nil {
		return "", err
	}
	if value.Kind != LiteralString {
		// Only a parameter gets here with another type: a literal was
		// checked while the query was read.
		return "", planErrorf(value.Pos, "%s takes a string, got %s", operator, value.describe())
	}
	return value.String, nil
}

// planExpressionComparison plans a comparison with a computed value on a side.
// The two sides have to be the same kind of value: MySQL would compare a
// number against a string by converting the string, which Cypher never does.
// A CASE or coalesce may give a string, so a string literal or parameter is
// planned as one and compared with it.
func (p *planner) planExpressionComparison(node ExpressionComparison) (PlanPredicate, error) {
	if isDateArithmetic(node.Left) || isDateArithmetic(node.Right) {
		return p.planDateComparison(node)
	}
	sides := [2]Expression{node.Left, node.Right}
	planned := [2]PlanExpression{}
	kinds := [2]numberKind{}
	for i, side := range sides {
		value, kind, err := p.planComparedValue(side)
		if err != nil {
			return nil, err
		}
		planned[i], kinds[i] = value, kind
	}
	if err := p.normalizeComparedDate(sides, &planned); err != nil {
		return nil, err
	}
	for i := range sides {
		if value, ok := planned[i].(PlanValueLiteral); ok {
			kinds[i] = literalKind(value.Value)
		}
	}
	for i, side := range sides {
		other := kinds[1-i]
		if kinds[i] != kindNotNumber || (other != kindInteger && other != kindFloat) {
			continue
		}
		if literal, ok := side.(Literal); ok {
			return nil, planErrorf(literal.Pos, "comparing a computed number with %s", literal.describe())
		}
		return nil, planErrorf(side.expressionPosition(), "comparing a number with a value that is not one")
	}
	return PlanExpressionComparison{Left: planned[0], Operator: node.Operator, Right: planned[1]}, nil
}

// normalizeComparedDate applies the property's date comparison rules to
// parenthesized columns and to MIN and MAX over a property.
func (p *planner) normalizeComparedDate(sides [2]Expression, planned *[2]PlanExpression) error {
	for i := range sides {
		constant, ok := planned[1-i].(PlanValueLiteral)
		if !ok {
			continue
		}
		var table int
		var property string
		switch source := planned[i].(type) {
		case PlanValueColumn:
			table, property = source.Table, source.Property
		case PlanAggregate:
			if source.Star || source.Argument != nil || source.Property == "" || (source.Function != "MIN" && source.Function != "MAX") {
				continue
			}
			table, property = source.Table, source.Property
		default:
			continue
		}
		var written Operand
		if parameter, ok := sides[1-i].(ParameterRef); ok {
			written.Parameter = &parameter
		}
		if err := p.normalizeDateComparison(table, property, &constant.Value, written); err != nil {
			return err
		}
		planned[1-i] = constant
	}
	return nil
}

// planComparedValue plans one side of a computed comparison. Unlike a term of
// arithmetic it may be a string. A boolean is refused on either side: MySQL
// stores one as 1 or 0 and would compare that.
func (p *planner) planComparedValue(side Expression) (PlanExpression, numberKind, error) {
	switch node := side.(type) {
	case Literal:
		literal, err := p.resolveTemporalLiteral(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		if literal.Kind == LiteralBoolean {
			return nil, kindUnknown, planErrorf(node.Pos, "comparing a computed value with %s", node.describe())
		}
		return PlanValueLiteral{Value: literal, InputPointer: "$.query"}, literalKind(literal), nil
	case ParameterRef:
		literal, err := p.resolveValue(Operand{Parameter: &node}, node.Pos)
		if err != nil {
			return nil, kindUnknown, err
		}
		if literal.Kind == LiteralBoolean || literal.Kind == LiteralNull {
			return nil, kindUnknown, planErrorf(node.Pos,
				"parameter %q is compared with a computed value, which takes a number or a string; got %s",
				node.Name, literal.describe())
		}
		return PlanValueLiteral{Value: literal, InputPointer: parameterInputPointer(node.Name)}, literalKind(literal), nil
	case PropertyRef:
		table, column, err := p.resolveProperty(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		kind, declared := p.propertyKind(table, node.Property)
		if strings.ToLower(declared) == dtype.DATATYPE_BOOLEAN {
			return nil, kindUnknown, planErrorf(node.Pos,
				"comparing a computed value with %s, which is boolean; compare it on its own", node)
		}
		return PlanValueColumn{Table: table, Column: column, Property: node.Property}, kind, nil
	case Aggregate:
		if node.Function != "MIN" && node.Function != "MAX" {
			return p.planExpression(side)
		}
		// min and max give what they are over, so max(s.shipped_on) is a
		// date and compares as one; only arithmetic needs a number.
		planned, kind, err := p.planAggregateOver(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		if planned.Argument == nil {
			if _, declared := p.propertyKind(planned.Table, planned.Property); strings.ToLower(declared) == dtype.DATATYPE_BOOLEAN {
				return nil, kindUnknown, planErrorf(node.Pos,
					"comparing a computed value with %s, which is boolean; compare it on its own", node)
			}
		}
		return *planned, kind, nil
	default:
		return p.planExpression(side)
	}
}

// stringMatchTypes are the property types STARTS WITH, ENDS WITH and CONTAINS
// accept. The shared string-type helper is not used: it leaves out "string",
// which is what most modelled properties are.
var stringMatchTypes = map[string]struct{}{
	dtype.DATATYPE_STRING:  {},
	dtype.DATATYPE_TEXT:    {},
	dtype.DATATYPE_KEYWORD: {},
}

func stringMatchable(propertyType string) bool {
	_, ok := stringMatchTypes[strings.ToLower(propertyType)]
	return ok
}

// dataPropertyType returns the declared type of a data property on the object
// type bound to table. known is false when the model does not declare one, in
// which case the data source decides.
func (p *planner) dataPropertyType(table int, property string) (string, bool) {
	if table == carriedTable {
		declared := p.carriedTypes[property]
		return declared, declared != ""
	}
	for _, dp := range p.objectType[table].DataProperties {
		if dp != nil && dp.Name == property {
			return dp.Type, dp.Type != ""
		}
	}
	return "", false
}

func operandInputPointer(value Operand) string {
	if value.Parameter != nil {
		return parameterInputPointer(value.Parameter.Name)
	}
	return "$.query"
}

func parameterInputPointer(name string) string {
	return "$.parameters." + name
}

// resolveListParameter expands `IN $name` into the literals the list carries,
// through the same conversion as a scalar parameter, so each element is
// escaped exactly as a list literal written in the query would be. The list is
// recorded by one pointer to the parameter, ListInputPointer, rather than one
// per element.
func (p *planner) resolveListParameter(parameter ParameterRef) ([]Literal, error) {
	name := parameter.Name
	supplied, ok := p.parameters[name]
	if !ok {
		return nil, planErrorf(parameter.Pos, "parameter %q was not supplied", name)
	}
	literals, err := literalsFromListParameter(supplied)
	if err != nil {
		return nil, planErrorf(parameter.Pos, "parameter %q %v", name, err)
	}
	for i := range literals {
		literals[i].Pos = parameter.Pos
	}
	return literals, nil
}

// resolveValue turns what the query wrote into the value the statement will
// carry. A parameter is looked up here, once, so generation only ever sees
// literals and the escaping rules apply to both the same way.
func (p *planner) resolveValue(value Operand, pos Position) (Literal, error) {
	if value.Literal != nil {
		return p.resolveTemporalLiteral(*value.Literal)
	}
	if value.Parameter == nil {
		return Literal{}, planErrorf(pos, "a comparison with no value")
	}

	name := value.Parameter.Name
	supplied, ok := p.parameters[name]
	if !ok {
		return Literal{}, planErrorf(value.Parameter.Pos, "parameter %q was not supplied", name)
	}
	literal, err := literalFromParameter(supplied)
	if err != nil {
		return Literal{}, planErrorf(value.Parameter.Pos, "parameter %q %v", name, err)
	}
	literal.Pos = value.Parameter.Pos
	literal.Temporal = value.Parameter.Temporal
	if resolved, err := p.resolveTemporalLiteral(literal); err == nil {
		return resolved, nil
	}
	return Literal{}, dateFormatErrorf(literal.Pos, "parameter %q is used as %s(), which takes a date string or integer Unix milliseconds; got %s. Use %s",
		name, literal.Temporal, literal.describe(), queryDateFormats)
}

func (p *planner) resolveTemporalLiteral(value Literal) (Literal, error) {
	if value.Temporal == "" {
		return value, nil
	}
	value = p.currentDate(value)
	text, ok := normalizeQueryDate(value)
	if !ok {
		return Literal{}, dateFormatErrorf(value.Pos, "%s is not a date; use %s", value.describe(), queryDateFormats)
	}
	value.Kind, value.String = LiteralString, text
	return value, nil
}

// calendarTypes are the property types a string compared with them has to be a
// date for. A time of day is left out: "09:30:00" is what such a property
// holds, and it is not a date.
var calendarTypes = map[string]struct{}{
	dtype.DATATYPE_DATE:      {},
	dtype.DATATYPE_DATETIME:  {},
	dtype.DATATYPE_TIMESTAMP: {},
}

// normalizeDateComparison keeps SQL and in-memory execution on the same date
// value. Explicit constructors were normalized when resolved.
func (p *planner) normalizeDateComparison(table int, property string, value *Literal, written Operand) error {
	declared, known := p.dataPropertyType(table, property)
	if value.Temporal != "" {
		if known && valueFamily(declared) != "" && valueFamily(declared) != "date" {
			return planErrorf(value.Pos, "%s() is compared with %q, which holds %s rather than dates",
				value.Temporal, property, declared)
		}
		return nil
	}
	if !known || !isIn(calendarTypes, strings.ToLower(declared)) || value.Kind == LiteralNull {
		return nil
	}
	if normalized, ok := normalizeQueryDate(*value); ok {
		value.Kind, value.String = LiteralString, normalized
		return nil
	}
	what := value.describe()
	if value.Kind == LiteralString {
		what = fmt.Sprintf("%q", value.String)
	}
	if written.Parameter != nil {
		what = fmt.Sprintf("parameter %q, %s,", written.Parameter.Name, what)
	}
	return dateFormatErrorf(value.Pos, "%s is not a date, and %q holds %s values; use %s", what, property, declared, queryDateFormats)
}

func (p *planner) planReturn(projections []Projection) error {
	seen := make(map[string]bool, len(projections))
	for _, projection := range projections {
		column, err := p.planProjection(projection)
		if err != nil {
			return err
		}
		if seen[projection.Alias] {
			// Two columns with one name would make the result unreadable by
			// key, and the caller reads rows as objects.
			return planErrorf(projectionPosition(projection),
				"column name %q is returned twice; give one of them a different alias", projection.Alias)
		}
		seen[projection.Alias] = true
		p.plan.Select = append(p.plan.Select, *column)
	}
	if err := p.refuseUngroupedProperties(projections); err != nil {
		return err
	}
	p.planGrouping()
	return nil
}

// refuseUngroupedProperties turns away a column that mixes an aggregate with a
// property read outside it, as in o.amount - avg(o.amount), unless that
// property is also returned on its own. Returned, it is a grouping key and has
// one value per group; otherwise there is no one value for it to take, and
// databases differ on whether they refuse the statement or pick a row.
func (p *planner) refuseUngroupedProperties(projections []Projection) error {
	for i, column := range p.plan.Select {
		if column.Expression == nil || !planContainsAggregate(column.Expression) {
			continue
		}
		for _, bare := range ungroupedColumns(column.Expression) {
			if !p.isProjected(bare.Table, bare.Column) && !p.isGroupKey(bare.Table, bare.Column) &&
				!p.ofGroupedNode(bare.Table, bare.Column) {
				return planErrorf(projectionPosition(projections[i]),
					"%q reads %s outside an aggregate; return %s as a column of its own so the result is grouped by it",
					projections[i].Alias, bare.Property, bare.Property)
			}
		}
	}
	return nil
}

// ungroupedColumns lists the columns a value reads outside any aggregate.
func ungroupedColumns(value PlanExpression) []PlanValueColumn {
	switch node := value.(type) {
	case PlanValueColumn:
		return []PlanValueColumn{node}
	case PlanArithmetic:
		return append(ungroupedColumns(node.Left), ungroupedColumns(node.Right)...)
	case PlanNegative:
		return ungroupedColumns(node.Operand)
	case PlanCase, PlanCoalesce, PlanScalarFunction, PlanDateShift, PlanDateDiff, PlanConditionValue:
		var columns []PlanValueColumn
		for _, condition := range caseConditions(value) {
			for _, column := range havingColumns(condition) {
				columns = append(columns, PlanValueColumn{Table: column.Table, Column: column.Column, Property: column.Property})
			}
		}
		for _, part := range caseValues(value) {
			columns = append(columns, ungroupedColumns(part)...)
		}
		return columns
	default:
		return nil
	}
}

func (p *planner) planProjection(projection Projection) (*PlanColumn, error) {
	if projection.Value != nil {
		return p.planGraphColumn(projection)
	}
	if projection.Expression != nil {
		value, _, err := p.planExpression(projection.Expression)
		if err != nil {
			return nil, err
		}
		return &PlanColumn{Alias: projection.Alias, Expression: value}, nil
	}
	if projection.Aggregate != nil {
		aggregate, err := p.planAggregate(*projection.Aggregate)
		if err != nil {
			return nil, err
		}
		return &PlanColumn{Alias: projection.Alias, Aggregate: aggregate}, nil
	}

	table, column, err := p.resolveProperty(*projection.Property)
	if err != nil {
		return nil, err
	}
	return &PlanColumn{Table: table, Column: column, Property: projection.Property.Property, Alias: projection.Alias}, nil
}

func (p *planner) planAggregate(aggregate Aggregate) (*PlanAggregate, error) {
	planned, _, err := p.planAggregateOver(aggregate)
	return planned, err
}

// planAggregateOver plans an aggregate and says what kind of number it is
// over, which is unknown for count(*) and for a property the model does not
// type.
func (p *planner) planAggregateOver(aggregate Aggregate) (*PlanAggregate, numberKind, error) {
	if aggregate.Argument != nil {
		argument, kind, err := p.planExpression(aggregate.Argument)
		if err != nil {
			return nil, kindUnknown, err
		}
		if (kind == kindNotNumber || kind == kindDate) && (aggregate.Function == "SUM" || aggregate.Function == "AVG") {
			// A CASE or coalesce that gives strings, or a shifted date; min,
			// max and count take those, and sum and avg do not.
			return nil, kindUnknown, planErrorf(aggregate.Pos, "%s takes numbers; %s gives something else",
				strings.ToLower(aggregate.Function), aggregate.ArgumentText)
		}
		return &PlanAggregate{Function: aggregate.Function, Distinct: aggregate.Distinct, Argument: argument}, kind, nil
	}
	planned, err := p.planAggregateProperty(aggregate)
	if err != nil || planned.Star {
		return planned, kindUnknown, err
	}
	kind, _ := p.propertyKind(planned.Table, planned.Property)
	return planned, kind, nil
}

func (p *planner) planAggregateProperty(aggregate Aggregate) (*PlanAggregate, error) {
	if aggregate.Variable != "" {
		return p.planNodeCount(aggregate)
	}
	if aggregate.Property == nil {
		return &PlanAggregate{Function: aggregate.Function, Star: true}, nil
	}
	table, column, err := p.resolveProperty(*aggregate.Property)
	if err != nil {
		return nil, err
	}
	return &PlanAggregate{
		Function: aggregate.Function,
		Distinct: aggregate.Distinct,
		Table:    table,
		Column:   column,
		Property: aggregate.Property.Property,
	}, nil
}

// planGrouping derives GROUP BY from what is returned, which is where Cypher
// puts it: aggregating anything groups by everything else returned. Deriving
// it rather than accepting one is also what stops a statement from grouping by
// something the caller never sees.
func (p *planner) planGrouping() {
	if p.plan.Grouped {
		// A WITH said what to group by. Returned columns that are not
		// aggregates are among its keys or properties of a node it grouped
		// by, so grouping by them as well changes no group.
		p.plan.GroupBy = append([]PlanColumn(nil), p.groupKeys...)
		for _, column := range p.plan.Select {
			if !column.aggregates() && !hasColumn(p.plan.GroupBy, column) {
				p.plan.GroupBy = append(p.plan.GroupBy, column)
			}
		}
		// A column that computes with an aggregate may read a property of a
		// node grouped as a whole. The property has one value per group, so
		// grouping by it changes no group, and it lets a database that wants
		// every column it reads grouped accept the statement.
		for _, column := range p.plan.Select {
			if column.Expression == nil || !planContainsAggregate(column.Expression) {
				continue
			}
			for _, bare := range ungroupedColumns(column.Expression) {
				read := PlanColumn{Table: bare.Table, Column: bare.Column, Property: bare.Property}
				if p.ofGroupedNode(bare.Table, bare.Column) && !hasColumn(p.plan.GroupBy, read) {
					p.plan.GroupBy = append(p.plan.GroupBy, read)
				}
			}
		}
		return
	}
	aggregates := 0
	for _, column := range p.plan.Select {
		if column.aggregates() {
			aggregates++
		}
	}
	// Either nothing is aggregated, or everything is and the result is one
	// row. Neither needs a GROUP BY.
	if aggregates == 0 || aggregates == len(p.plan.Select) {
		return
	}
	for _, column := range p.plan.Select {
		if !column.aggregates() {
			p.plan.GroupBy = append(p.plan.GroupBy, column)
		}
	}
}

func projectionPosition(projection Projection) Position {
	switch {
	case projection.Value != nil:
		return projection.Pos
	case projection.Expression != nil:
		return projection.Pos
	case projection.Aggregate != nil:
		return projection.Aggregate.Pos
	default:
		return projection.Property.Pos
	}
}

// numberKind is what the planner knows about a value's type, which is as much
// as arithmetic needs: whether it is whole, fractional, not a number at all,
// or something the model does not say.
type numberKind int

const (
	kindUnknown numberKind = iota
	kindInteger
	kindFloat
	kindNotNumber
	// kindNull is a null literal, which only CASE and coalesce take as a value.
	kindNull
	// kindDate is what date arithmetic gives: a date or a datetime, which no
	// arithmetic on numbers takes.
	kindDate
)

var integerTypes = map[string]struct{}{
	dtype.DATATYPE_INTEGER:          {},
	dtype.DATATYPE_UNSIGNED_INTEGER: {},
}

// floatTypes includes decimal: Cypher has no decimal type and reads one as a
// float, while the database computes it exactly, which only ever differs in
// the digits a float could not hold.
var floatTypes = map[string]struct{}{
	dtype.DATATYPE_FLOAT:   {},
	dtype.DATATYPE_DECIMAL: {},
}

func (p *planner) propertyKind(table int, property string) (numberKind, string) {
	declared, known := p.dataPropertyType(table, property)
	if !known {
		return kindUnknown, ""
	}
	lowered := strings.ToLower(declared)
	if _, ok := integerTypes[lowered]; ok {
		return kindInteger, declared
	}
	if _, ok := floatTypes[lowered]; ok {
		return kindFloat, declared
	}
	return kindNotNumber, declared
}

// planExpression resolves a computed value and works out what kind of number
// it gives, refusing what Cypher and SQL would compute differently.
func (p *planner) planExpression(value Expression) (PlanExpression, numberKind, error) {
	switch node := value.(type) {
	case PropertyRef:
		table, column, err := p.resolveProperty(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		kind, declared := p.propertyKind(table, node.Property)
		if kind == kindNotNumber {
			if isIn(calendarTypes, strings.ToLower(declared)) {
				return nil, kindUnknown, planErrorf(node.Pos,
					"arithmetic takes numbers; %s is %s. To move a date by days, write %s + duration({days: 30}), and to count days between two dates, write duration.inDays(a, b).days",
					node, declared, node)
			}
			return nil, kindUnknown, planErrorf(node.Pos,
				"arithmetic takes numbers; %s is %s", node, declared)
		}
		return PlanValueColumn{Table: table, Column: column, Property: node.Property}, kind, nil

	case Literal:
		literal, err := p.resolveTemporalLiteral(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		return PlanValueLiteral{Value: literal, InputPointer: "$.query"}, literalKind(literal), nil

	case ParameterRef:
		literal, err := p.resolveValue(Operand{Parameter: &node}, node.Pos)
		if err != nil {
			return nil, kindUnknown, err
		}
		kind := literalKind(literal)
		if kind == kindNotNumber {
			return nil, kindUnknown, planErrorf(node.Pos,
				"parameter %q is used in arithmetic, which takes numbers; got %s", node.Name, literal.describe())
		}
		return PlanValueLiteral{Value: literal, InputPointer: parameterInputPointer(node.Name)}, kind, nil

	case Aggregate:
		return p.planAggregateValue(node)

	case Negative:
		operand, kind, err := p.planExpression(node.Operand)
		if err != nil {
			return nil, kindUnknown, err
		}
		if kind == kindNotNumber || kind == kindDate {
			return nil, kindUnknown, planErrorf(node.Pos, "arithmetic takes numbers; this value is not one")
		}
		return PlanNegative{Operand: operand}, kind, nil

	case Arithmetic:
		return p.planArithmetic(node)

	case ConditionValue:
		predicate, err := p.planPredicate(node.Predicate)
		if err != nil {
			return nil, kindUnknown, err
		}
		return PlanConditionValue{Predicate: predicate}, kindNotNumber, nil

	case CaseValue:
		return p.planCase(node)

	case Coalesce:
		return p.planCoalesce(node)

	case ScalarFunction:
		return p.planScalarFunction(node)

	case DateShift:
		planned, err := p.planDateShift(node)
		if err != nil {
			return nil, kindUnknown, err
		}
		return planned, kindDate, nil

	case DateDiffDays:
		return p.planDateDiff(node)

	case Duration:
		return nil, kindUnknown, errBareDurationAt(node.Pos)

	default:
		return nil, kindUnknown, planErrorf(value.expressionPosition(), "unsupported expression %T", value)
	}
}

func literalKind(literal Literal) numberKind {
	switch literal.Kind {
	case LiteralInteger:
		return kindInteger
	case LiteralFloat:
		return kindFloat
	default:
		return kindNotNumber
	}
}

// planAggregateValue plans an aggregate used inside a computation, where what
// it gives has to be a number. count gives a whole number; avg a fraction;
// sum, min and max give whatever they are over.
func (p *planner) planAggregateValue(aggregate Aggregate) (PlanExpression, numberKind, error) {
	planned, over, err := p.planAggregateOver(aggregate)
	if err != nil {
		return nil, kindUnknown, err
	}
	// count is a number whatever it counts.
	if aggregate.Function == "COUNT" {
		return *planned, kindInteger, nil
	}
	if over == kindNotNumber {
		if planned.Argument != nil {
			// A CASE or coalesce that gives strings.
			return nil, kindUnknown, planErrorf(aggregate.Pos, "arithmetic takes numbers; %s(%s) gives something else",
				strings.ToLower(aggregate.Function), aggregate.ArgumentText)
		}
		_, declared := p.propertyKind(planned.Table, planned.Property)
		return nil, kindUnknown, planErrorf(aggregate.Pos, "arithmetic takes numbers; %s is over %s", aggregate, declared)
	}
	switch aggregate.Function {
	case "AVG":
		return *planned, kindFloat, nil
	default:
		return *planned, over, nil
	}
}

// planArithmetic plans one operation. + - and * agree between Cypher and SQL
// on every kind of number. Division and remainder do not, and are refused
// where they would differ:
//
//   - Cypher divides two integers without a remainder, 7 / 2 = 3, while MySQL
//     gives 3.5 and PostgreSQL gives 3. A division is only accepted when one
//     side is known to be a fraction, which every database computes the same.
//   - Cypher takes the remainder of fractions too, and PostgreSQL has no %
//     over double precision. Remainder is only accepted over whole numbers.
func (p *planner) planArithmetic(node Arithmetic) (PlanExpression, numberKind, error) {
	left, leftKind, err := p.planExpression(node.Left)
	if err != nil {
		return nil, kindUnknown, err
	}
	right, rightKind, err := p.planExpression(node.Right)
	if err != nil {
		return nil, kindUnknown, err
	}
	if leftKind == kindDate || rightKind == kindDate {
		return nil, kindUnknown, planErrorf(node.Pos,
			"arithmetic takes numbers; a date plus a duration is a date. For the days between two dates, "+
				"write duration.inDays(a, b).days")
	}
	if leftKind == kindNotNumber || rightKind == kindNotNumber {
		// Only CASE and coalesce get here with something else: every other
		// term was refused as it was planned.
		return nil, kindUnknown, planErrorf(node.Pos, "arithmetic takes numbers; a CASE, coalesce or function call here gives something else")
	}
	planned := PlanArithmetic{Operator: node.Operator, Left: left, Right: right}
	switch node.Operator {
	case "/":
		if leftKind != kindFloat && rightKind != kindFloat {
			return nil, kindUnknown, planErrorf(node.Pos,
				"dividing values that may both be integers: Cypher drops the remainder and SQL databases do not agree; "+
					"multiply one side by 1.0 for a fractional result")
		}
		return planned, kindFloat, nil
	case "%":
		if leftKind != kindInteger || rightKind != kindInteger {
			return nil, kindUnknown, planErrorf(node.Pos,
				"%% takes integers, and both sides here are not known to be integers")
		}
		return planned, kindInteger, nil
	}
	switch {
	case leftKind == kindFloat || rightKind == kindFloat:
		return planned, kindFloat, nil
	case leftKind == kindInteger && rightKind == kindInteger:
		return planned, kindInteger, nil
	default:
		return planned, kindUnknown, nil
	}
}

func (p *planner) planOrderBy(keys []SortKey) error {
	for _, key := range keys {
		order, err := p.planSortKey(key)
		if err != nil {
			return err
		}
		order.Descending = key.Descending
		p.plan.OrderBy = append(p.plan.OrderBy, *order)
	}
	return nil
}

func (p *planner) planSortKey(key SortKey) (*PlanOrder, error) {
	switch {
	case key.Aggregate != nil:
		// Sorting by an aggregate over a projection that has none would group
		// the whole result into one row on the way to ordering it, quietly
		// answering a different question than the one asked.
		if !p.aggregating() {
			return nil, planErrorf(key.Pos,
				"sorting by %s needs the query to return an aggregate too; add it to RETURN",
				key.Aggregate)
		}
		aggregate, err := p.planAggregate(*key.Aggregate)
		if err != nil {
			return nil, err
		}
		return &PlanOrder{Aggregate: aggregate}, nil

	case key.Expression != nil:
		return p.planSortExpression(key)

	case key.Alias != "":
		// An empty name never reaches here: the analyzer refuses one.
		// A bare name in ORDER BY is a returned column. It is the only way to
		// sort a grouped result by something the query already computed, and
		// checking it here keeps an unknown name from reaching the database.
		for _, column := range p.plan.Select {
			if column.Alias == key.Alias {
				return &PlanOrder{Alias: key.Alias}, nil
			}
		}
		return nil, p.unknownSortName(key)

	case key.Property != nil:
		table, column, err := p.resolveProperty(*key.Property)
		if err != nil {
			return nil, err
		}
		// DISTINCT and aggregation both collapse rows before they are
		// ordered, so sorting by a value that survived neither has no defined
		// answer, and both MySQL and PostgreSQL refuse the statement. The
		// test is on aggregating rather than on GROUP BY, because a query
		// that aggregates every column derives no GROUP BY and collapses just
		// as hard.
		if (p.plan.Distinct || p.aggregating()) && !p.isProjected(table, column) &&
			(p.plan.Distinct || !p.isGroupKey(table, column)) {
			collapsed := "DISTINCT"
			if p.aggregating() {
				collapsed = "an aggregate"
			}
			return nil, planErrorf(key.Property.Pos,
				"%s is not returned, and a query with %s can only be sorted by a returned value; add it to RETURN",
				key.Property, collapsed)
		}
		return &PlanOrder{Table: table, Column: column, Property: key.Property.Property}, nil

	default:
		// The three forms above are the whole set the analyzer produces.
		// Saying so here means a fourth one added later fails as an error
		// rather than as a nil dereference in whichever branch it fell into.
		return nil, planErrorf(key.Pos, "this sort key names nothing to sort by")
	}
}

// planSortExpression plans a computed sort key, such as a weighted score
// count(g.id) * 0.5 + p.rank * 0.3. It follows the rules a property or an
// aggregate follows as a sort key, applied to each part:
//
//   - an aggregate in it needs the query to aggregate;
//   - once rows are collapsed, a property read outside an aggregate has to be
//     one the query returns, since it is a grouping key only then;
//   - under DISTINCT a computed key is refused outright. PostgreSQL requires
//     the key itself to be in the select list, so sorting by the alias of a
//     returned column is the portable way to say it.
func (p *planner) planSortExpression(key SortKey) (*PlanOrder, error) {
	if containsAggregate(key.Expression) && !p.aggregating() {
		return nil, planErrorf(key.Pos,
			"sorting by an aggregate needs the query to return an aggregate too; add it to RETURN")
	}
	if p.plan.Distinct && !p.aggregating() {
		return nil, planErrorf(key.Pos,
			"a DISTINCT result cannot be sorted by a computed value; return it with an alias and sort by the alias")
	}
	value, _, err := p.planExpression(key.Expression)
	if err != nil {
		return nil, err
	}
	if p.aggregating() {
		for _, bare := range ungroupedColumns(value) {
			if !p.isProjected(bare.Table, bare.Column) && (p.plan.Distinct || !p.isGroupKey(bare.Table, bare.Column)) {
				return nil, planErrorf(key.Pos,
					"this sort key reads %s outside an aggregate, and a query with an aggregate can only be sorted by a returned value; add %s to RETURN",
					bare.Property, bare.Property)
			}
		}
	}
	return &PlanOrder{Expression: value}, nil
}

// aggregating reports whether the projection collapses rows. A GROUP BY is not
// the test: aggregating every column derives no GROUP BY and still collapses
// the result to a single row.
func (p *planner) aggregating() bool {
	if p.plan.Grouped {
		return true
	}
	for _, column := range p.plan.Select {
		if column.aggregates() {
			return true
		}
	}
	return false
}

// isGroupKey reports whether a column is one a WITH grouped by, which has one
// value per group whether or not RETURN shows it. Under DISTINCT that is not
// enough to sort by: a sort key there has to be returned.
func (p *planner) isGroupKey(table int, column string) bool {
	return hasColumn(p.groupKeys, PlanColumn{Table: table, Column: column})
}

func (p *planner) isProjected(table int, column string) bool {
	for _, projected := range p.plan.Select {
		if projected.Aggregate == nil && projected.Expression == nil &&
			projected.Table == table && projected.Column == column {
			return true
		}
	}
	return false
}

// ofGroupedNode reports whether a column belongs to a node the query groups by
// as a whole.
func (p *planner) ofGroupedNode(table int, column string) bool {
	if table == carriedTable {
		return p.groupedNodes[p.passedColumns[column]]
	}
	return p.groupedNodes[p.plan.Tables[table].Variable]
}

func (p *planner) resolveProperty(ref PropertyRef) (int, string, error) {
	if ref.carried() {
		if _, known := p.carriedTypes[ref.Property]; !known {
			return 0, "", planErrorf(ref.Pos, "%s is not a value the WITH passed on", ref.Property)
		}
		return carriedTable, ref.Property, nil
	}
	table, bound := p.tableOf[ref.Variable]
	if _, isRelationship := p.relationshipOf[ref.Variable]; !bound && isRelationship {
		return 0, "", planErrorf(ref.Pos,
			"relationship %q has no properties: a relation here is a join between two object types", ref.Variable)
	}
	if !bound {
		return 0, "", planErrorf(ref.Pos, "variable %q is not defined in the MATCH pattern", ref.Variable)
	}
	column, err := p.tableProperty(table, ref.Property, ref.Pos)
	return table, column, err
}

// tableProperty resolves a property of one table of the pattern to its column
// and records it as read, whether or not a variable names the table.
func (p *planner) tableProperty(table int, property string, pos Position) (string, error) {
	column, err := p.schema.PropertyColumn(p.objectType[table], property)
	if err != nil {
		return "", &PlanError{Pos: pos, Err: err}
	}
	p.plan.Properties = append(p.plan.Properties, PlanProperty{
		ObjectTypeID: p.objectType[table].OTID,
		Property:     property,
	})
	return column, nil
}

// unknownSortName refuses ORDER BY on a name nothing is returned as, and says
// what could be sorted by instead. Naming an aggregate function, as in
// ORDER BY count, is the usual slip: the aggregate needs a name of its own.
func (p *planner) unknownSortName(key SortKey) error {
	names := make([]string, 0, len(p.plan.Select))
	for _, column := range p.plan.Select {
		names = append(names, strconv.Quote(column.Alias))
	}
	if _, aggregate := aggregateFunctions[strings.ToLower(key.Alias)]; aggregate {
		return planErrorf(key.Pos,
			"%q is not returned by this query, so there is nothing to sort by; to sort by an aggregate, "+
				"name it in RETURN, as in %s(*) AS n, and ORDER BY n (returned: %s)",
			key.Alias, strings.ToLower(key.Alias), strings.Join(names, ", "))
	}
	return planErrorf(key.Pos,
		"%q is not returned by this query, so there is nothing to sort by (returned: %s)",
		key.Alias, strings.Join(names, ", "))
}

// planPropertyComparison plans one property against another. Properties the
// model types differently are refused: Cypher says a string is never a number,
// while MySQL converts one to compare it, so the two would answer differently.
func (p *planner) planPropertyComparison(node PropertyComparison) (PlanPredicate, error) {
	leftTable, leftColumn, err := p.resolveProperty(node.Left)
	if err != nil {
		return nil, err
	}
	rightTable, rightColumn, err := p.resolveProperty(node.Right)
	if err != nil {
		return nil, err
	}
	leftType, leftKnown := p.dataPropertyType(leftTable, node.Left.Property)
	rightType, rightKnown := p.dataPropertyType(rightTable, node.Right.Property)
	if leftKnown && rightKnown {
		leftFamily, rightFamily := valueFamily(leftType), valueFamily(rightType)
		if leftFamily != "" && rightFamily != "" && leftFamily != rightFamily {
			return nil, planErrorf(node.Pos, "comparing %s (%s) with %s (%s): the two are never equal or ordered",
				node.Left, leftType, node.Right, rightType)
		}
	}
	return PlanColumnComparison{
		LeftTable: leftTable, LeftColumn: leftColumn, LeftProperty: node.Left.Property,
		Operator:   node.Operator,
		RightTable: rightTable, RightColumn: rightColumn, RightProperty: node.Right.Property,
	}, nil
}

// valueFamily groups the declared types whose values compare with each other,
// or is empty for a type it does not place.
func valueFamily(declared string) string {
	lowered := strings.ToLower(declared)
	switch {
	case lowered == "":
		return ""
	case isIn(integerTypes, lowered), isIn(floatTypes, lowered):
		return "number"
	case isIn(stringMatchTypes, lowered):
		return "string"
	case lowered == dtype.DATATYPE_BOOLEAN:
		return "boolean"
	case lowered == dtype.DATATYPE_DATE, lowered == dtype.DATATYPE_DATETIME,
		lowered == dtype.DATATYPE_TIMESTAMP, lowered == dtype.DATATYPE_TIME:
		return "date"
	default:
		return ""
	}
}

func isIn(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

// planNodeCount plans count(n) and count(DISTINCT n). A node is there when its
// key is, so counting n counts its key: a row an OPTIONAL MATCH found nothing
// for has none and is not counted, and DISTINCT counts each object once. A
// node that must match is on every row, so without a key count(n) is count(*).
func (p *planner) planNodeCount(aggregate Aggregate) (*PlanAggregate, error) {
	if columns, passed := p.passedNodeColumns(aggregate.Variable); passed {
		planned := &PlanAggregate{
			Function: aggregate.Function, Distinct: aggregate.Distinct,
			Table: carriedTable, Column: columns[0].Column, Property: columns[0].Property,
		}
		if aggregate.Distinct {
			for _, key := range columns[1:] {
				planned.Keys = append(planned.Keys, PlanAggregateKey{Table: carriedTable, Column: key.Column, Property: key.Property})
			}
		}
		return planned, nil
	}
	table, bound := p.tableOf[aggregate.Variable]
	if relationship, isRelationship := p.relationshipOf[aggregate.Variable]; !bound && isRelationship {
		return p.planRelationshipCount(aggregate, relationship)
	}
	if !bound {
		return nil, planErrorf(aggregate.Pos, "variable %q is not defined in the MATCH pattern", aggregate.Variable)
	}
	keys := p.objectType[table].PrimaryKeys
	switch {
	case aggregate.Distinct && len(keys) == 0:
		return nil, planErrorf(aggregate.Pos,
			"count(DISTINCT %s) needs the object type to have a primary key to tell its objects apart; "+
				"count a property that identifies %s instead, as in count(DISTINCT %s.property)",
			aggregate.Variable, aggregate.Variable, aggregate.Variable)
	case len(keys) == 0 && p.plan.Tables[table].Optional:
		return nil, planErrorf(aggregate.Pos,
			"count(%s) needs a primary key to tell a found %s from a missing one; count one of its properties instead",
			aggregate.Variable, aggregate.Variable)
	case len(keys) == 0:
		return &PlanAggregate{Function: aggregate.Function, Star: true}, nil
	}
	key := PropertyRef{Variable: aggregate.Variable, Property: keys[0], Pos: aggregate.Pos}
	_, column, err := p.resolveProperty(key)
	if err != nil {
		return nil, err
	}
	planned := &PlanAggregate{
		Function: aggregate.Function, Distinct: aggregate.Distinct,
		Table: table, Column: column, Property: keys[0],
	}
	// The first key column says whether the node is there; DISTINCT tells
	// objects apart by all of them.
	if aggregate.Distinct {
		for _, property := range keys[1:] {
			_, column, err := p.resolveProperty(PropertyRef{Variable: aggregate.Variable, Property: property, Pos: aggregate.Pos})
			if err != nil {
				return nil, err
			}
			planned.Keys = append(planned.Keys, PlanAggregateKey{Table: table, Column: column, Property: property})
		}
	}
	return planned, nil
}

// planRelationshipCount plans count(r) and count(DISTINCT r). A relationship
// here is a join between two objects, so it is there when both ends are: on
// every row of a MATCH, and on a row of an OPTIONAL MATCH when the node that
// clause attaches is, which its key says. DISTINCT tells relationships apart
// by both ends' keys, since one pair of objects is one relationship of the
// type, and a row whose optional end is missing has no key to count.
func (p *planner) planRelationshipCount(aggregate Aggregate, relationship joinVariable) (*PlanAggregate, error) {
	join := p.plan.Joins[relationship.join]
	if !aggregate.Distinct {
		if !join.Optional {
			return &PlanAggregate{Function: aggregate.Function, Star: true}, nil
		}
		return p.planEndCount(aggregate, join.OptionalTable)
	}
	var planned *PlanAggregate
	for _, table := range []int{relationship.sourceTable, relationship.targetTable} {
		keys := p.objectType[table].PrimaryKeys
		if len(keys) == 0 {
			return nil, planErrorf(aggregate.Pos,
				"count(DISTINCT %s) needs both ends to have a primary key to tell its relationships apart; "+
					"the object type %q has none",
				aggregate.Variable, p.objectType[table].OTName)
		}
		for _, property := range keys {
			column, err := p.tableProperty(table, property, aggregate.Pos)
			if err != nil {
				return nil, err
			}
			if planned == nil {
				planned = &PlanAggregate{
					Function: aggregate.Function, Distinct: true,
					Table: table, Column: column, Property: property,
				}
				continue
			}
			planned.Keys = append(planned.Keys, PlanAggregateKey{Table: table, Column: column, Property: property})
		}
	}
	if len(join.Alternatives) > 1 {
		// Two ends linked under two of its relation types are two
		// relationships: the branch that matched each tells them apart.
		planned.Keys = append(planned.Keys, PlanAggregateKey{Table: 0, Column: branchColumn})
	}
	return planned, nil
}

// planEndCount counts the rows on which the optional end of a relationship
// was found, by its first key.
func (p *planner) planEndCount(aggregate Aggregate, table int) (*PlanAggregate, error) {
	keys := p.objectType[table].PrimaryKeys
	if len(keys) == 0 {
		return nil, planErrorf(aggregate.Pos,
			"count(%s) needs the object type %q to have a primary key to tell a found relationship from a missing one; "+
				"count one of its properties instead",
			aggregate.Variable, p.objectType[table].OTName)
	}
	column, err := p.tableProperty(table, keys[0], aggregate.Pos)
	if err != nil {
		return nil, err
	}
	return &PlanAggregate{Function: aggregate.Function, Table: table, Column: column, Property: keys[0]}, nil
}

// planGroupKeys resolves what a WITH grouped by. A node groups by its primary
// key, so two objects that share a name stay two groups.
func (p *planner) planGroupKeys(keys []GroupKey) error {
	for _, key := range keys {
		if key.Property != nil {
			table, column, err := p.resolveProperty(*key.Property)
			if err != nil {
				return err
			}
			p.groupKeys = append(p.groupKeys, PlanColumn{Table: table, Column: column, Property: key.Property.Property})
			continue
		}
		if key.Expression != nil {
			value, _, err := p.planExpression(key.Expression)
			if err != nil {
				return err
			}
			p.groupKeys = append(p.groupKeys, PlanColumn{Expression: value})
			continue
		}
		if p.groupedNodes == nil {
			p.groupedNodes = map[string]bool{}
		}
		p.groupedNodes[key.Node] = true
		if columns, passed := p.passedNodeColumns(key.Node); passed {
			p.groupKeys = append(p.groupKeys, columns...)
			continue
		}
		table, bound := p.tableOf[key.Node]
		if !bound {
			return planErrorf(key.Pos, "variable %q is not defined in the MATCH pattern", key.Node)
		}
		primaryKeys := p.objectType[table].PrimaryKeys
		if len(primaryKeys) == 0 {
			return planErrorf(key.Pos, "grouping by %s needs its object type to have a primary key; "+
				"WITH one of its properties instead, as in WITH %s.property AS name", key.Node, key.Node)
		}
		for _, primaryKey := range primaryKeys {
			_, column, err := p.resolveProperty(PropertyRef{Variable: key.Node, Property: primaryKey, Pos: key.Pos})
			if err != nil {
				return err
			}
			p.groupKeys = append(p.groupKeys, PlanColumn{Table: table, Column: column, Property: primaryKey})
		}
	}
	return nil
}

func hasColumn(columns []PlanColumn, column PlanColumn) bool {
	if column.Expression != nil {
		return slices.ContainsFunc(columns, func(existing PlanColumn) bool {
			return reflect.DeepEqual(existing.Expression, column.Expression)
		})
	}
	if column.Aggregate != nil {
		return false
	}
	for _, existing := range columns {
		if existing.Expression == nil && existing.Aggregate == nil &&
			existing.Table == column.Table && existing.Column == column.Column {
			return true
		}
	}
	return false
}

// havingColumns lists the columns a per-group condition reads outside any
// aggregate.
func havingColumns(predicate PlanPredicate) []PlanColumn {
	var columns []PlanColumn
	add := func(table int, column, property string) {
		columns = append(columns, PlanColumn{Table: table, Column: column, Property: property})
	}
	var walk func(PlanPredicate)
	walk = func(predicate PlanPredicate) {
		switch node := predicate.(type) {
		case PlanCondition:
			add(node.Table, node.Column, node.Property)
		case PlanNullCheck:
			add(node.Table, node.Column, node.Property)
		case PlanMembership:
			add(node.Table, node.Column, node.Property)
		case PlanStringMatch:
			add(node.Table, node.Column, node.Property)
		case PlanColumnComparison:
			add(node.LeftTable, node.LeftColumn, node.LeftProperty)
			add(node.RightTable, node.RightColumn, node.RightProperty)
		case PlanExpressionStringMatch:
			for _, bare := range ungroupedColumns(node.Left) {
				add(bare.Table, bare.Column, bare.Property)
			}
		case PlanExpressionComparison:
			for _, bare := range append(ungroupedColumns(node.Left), ungroupedColumns(node.Right)...) {
				add(bare.Table, bare.Column, bare.Property)
			}
		case PlanNegation:
			walk(node.Operand)
		case PlanLogical:
			for _, operand := range node.Operands {
				walk(operand)
			}
		}
	}
	walk(predicate)
	return columns
}

// planSemiJoin plans the earlier stage as a plan of its own and keeps the rows
// whose property is among its values. What that stage reads is part of what
// the query reads, so its properties join this plan's.
func (p *planner) planSemiJoin(node SemiJoin) (PlanPredicate, error) {
	table, column, err := p.resolveProperty(node.Outer)
	if err != nil {
		return nil, err
	}
	sub, err := Compile(node.Sub, p.schema, CompileOptions{Parameters: p.parameters, Now: p.now})
	if err != nil {
		return nil, err
	}
	p.plan.Properties = append(p.plan.Properties, sub.Properties...)
	// Only SQL answers the earlier stage, then only SQL answers the query.
	p.plan.SQLOnly = p.plan.SQLOnly || sub.SQLOnly
	p.plan.SQLPreferred = p.plan.SQLPreferred || sub.SQLPreferred
	value := sub.Select[0]
	if outerType, known := p.dataPropertyType(table, node.Outer.Property); known {
		innerType := declaredType(sub, p.schema, columnExpression(value))
		outer, inner := valueFamily(outerType), valueFamily(innerType)
		if outer != "" && inner != "" && outer != inner {
			return nil, planErrorf(node.Pos, "comparing %s (%s) with values of %s (%s): the two are never equal",
				node.Outer, outerType, value.Property, innerType)
		}
	}
	return PlanSemiJoin{Table: table, Column: column, Property: node.Outer.Property, Sub: sub}, nil
}

// subPlans lists the plans a plan reads besides its own tables: those of the
// semi-joins in its conditions, the two lists of an intersection, and an
// earlier stage.
func (plan *Plan) subPlans() []*Plan {
	var subs []*Plan
	if plan.Intersection != nil {
		subs = append(subs, plan.Intersection.Lists[:]...)
	}
	if plan.Carried != nil {
		subs = append(subs, plan.Carried.Stage)
	}
	if plan.Union != nil {
		subs = append(subs, plan.Union.Parts...)
	}
	for _, branch := range plan.Branches {
		subs = append(subs, branch.Plan)
	}
	var walk func(PlanPredicate)
	walk = func(predicate PlanPredicate) {
		switch node := predicate.(type) {
		case PlanSemiJoin:
			subs = append(subs, node.Sub)
		case PlanLogical:
			for _, operand := range node.Operands {
				walk(operand)
			}
		case PlanNegation:
			walk(node.Operand)
		}
	}
	walk(plan.Where)
	return subs
}
