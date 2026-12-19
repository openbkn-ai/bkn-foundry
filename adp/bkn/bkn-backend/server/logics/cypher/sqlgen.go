// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
)

// Generation is the last stage and the only one that writes SQL text. Every
// name it prints was resolved by the planner against the model, and every
// value it prints is a decoded literal that is escaped here, once, for the
// dialect being written. Nothing from the request reaches the output without
// passing through one of those two paths.

// Dialect is the SQL dialect the generated statement is written in.
type Dialect string

const (
	// DialectMySQL is what we submit today. vega-backend parses the statement
	// in this dialect and translates it to whatever the resource's connector
	// speaks, which is also the path the platform's own SQL tool takes.
	DialectMySQL Dialect = "mysql"
	// DialectPostgres is generated but not submitted yet; it exists so that
	// writing the target dialect directly, and skipping the translation, is a
	// configuration change rather than a rewrite.
	DialectPostgres Dialect = "postgres"
)

// GenerateOptions carries the choices that are not the query's to make.
type GenerateOptions struct {
	Dialect Dialect
	// DefaultLimit caps a query that did not ask for a limit. Without it a
	// pattern over two large resources would stream an unbounded result
	// through the whole path.
	//
	// It also keeps ORDER BY meaningful: vega-backend runs this statement
	// inside a derived table, and MySQL is free to drop the ordering of one
	// that has no LIMIT. Removing the default would therefore cost sorted
	// results, not just a row cap.
	DefaultLimit int64

	// conclusions, when set, keeps only the rows of the conclusions a
	// derived table chose; see planGraphRead.
	conclusions *conclusionJoin
}

// Generate writes the plan as one SQL statement. Resources appear as
// {{resource_id}} placeholders, which vega-backend replaces with the quoted
// physical table name, so no table name is ever composed here.
func Generate(plan *Plan, options GenerateOptions) (string, error) {
	dialect := options.Dialect
	if dialect == "" {
		dialect = DialectMySQL
	}
	if dialect != DialectMySQL && dialect != DialectPostgres {
		return "", fmt.Errorf("unsupported SQL dialect %q", dialect)
	}
	if plan.Intersection != nil {
		return generateIntersection(plan.Intersection, dialect)
	}
	if plan.Union != nil {
		return "", fmt.Errorf("a UNION runs part by part, each as its own statement")
	}
	if len(plan.Tables) == 0 || len(plan.Select) == 0 {
		return "", fmt.Errorf("cannot generate SQL for an empty plan")
	}
	if len(plan.Totals) > 0 {
		return generateTotals(plan, dialect, options.DefaultLimit)
	}
	if len(plan.Branches) > 0 {
		return generateBranches(plan, dialect, options)
	}

	g := &generator{dialect: dialect, plan: plan, conclusions: options.conclusions}
	g.where, g.semiJoins = splitSemiJoins(plan.Where)
	g.writeSelect()
	g.writeFrom()
	if err := g.writeWhere(); err != nil {
		return "", err
	}
	g.writeGroupBy()
	if err := g.writeHaving(); err != nil {
		return "", err
	}
	g.writeOrderBy()
	g.writeLimit(options.DefaultLimit)
	if g.err != nil {
		return "", g.err
	}
	return g.out.String(), nil
}

// groupsAlias names the derived table whose rows are a WITH's groups.
const groupsAlias = "g"

// generateTotals writes a query whose RETURN aggregates the groups a WITH
// made. The grouped query becomes a derived table with one row per group, and
// the totals aggregate its rows -- MySQL 5.7 has no CTE, and a derived table
// is how it nests one aggregation in another. The derived table takes no
// LIMIT: capping it would count only some of the groups.
func generateTotals(plan *Plan, dialect Dialect, defaultLimit int64) (string, error) {
	groups := *plan
	groups.Totals, groups.Skip, groups.Limit = nil, nil, nil
	inner, err := Generate(&groups, GenerateOptions{Dialect: dialect})
	if err != nil {
		return "", err
	}
	g := &generator{dialect: dialect, plan: plan}
	g.out.WriteString("SELECT ")
	for i, total := range plan.Totals {
		if i > 0 {
			g.out.WriteString(", ")
		}
		argument := "*"
		if total.Of != "" {
			argument = groupsAlias + "." + g.identifier(total.Of)
		}
		if total.Distinct {
			argument = "DISTINCT " + argument
		}
		g.out.WriteString(total.Function + "(" + argument + ") AS " + g.identifier(total.Alias))
	}
	g.out.WriteString(" FROM (" + inner + ") " + groupsAlias)
	g.writeLimit(defaultLimit)
	if g.err != nil {
		return "", g.err
	}
	return g.out.String(), nil
}

type generator struct {
	dialect Dialect
	plan    *Plan
	out     strings.Builder
	err     error
	// deferred holds joins whose tables are both in the statement already, or
	// which connect a table to itself. They carry a condition but attach no
	// table, so they belong in WHERE rather than in the FROM list -- appending
	// them there produced SQL that does not parse.
	deferred []PlanJoin
	// semiJoins are the conditions on an earlier stage's values, written as
	// joins to that stage; where is the rest of the plan's condition.
	semiJoins         []PlanSemiJoin
	permissionAliases map[*PlanRelationMembership]string
	where             PlanPredicate
	// conclusions is joined after the semi-joins, when set.
	conclusions *conclusionJoin
	// branches, when set, is the derived table a branched plan's rows are
	// read from: every column the statement names is one of its columns.
	branches *branchColumns
}

// splitSemiJoins takes the semi-joins out of a condition. The analyzer only
// lets one stand on its own at the top of WHERE, so each is a conjunct here.
func splitSemiJoins(predicate PlanPredicate) (PlanPredicate, []PlanSemiJoin) {
	switch node := predicate.(type) {
	case PlanSemiJoin:
		return nil, []PlanSemiJoin{node}
	case PlanLogical:
		if node.Operator != "AND" {
			return predicate, nil
		}
		var rest []PlanPredicate
		var semiJoins []PlanSemiJoin
		for _, operand := range node.Operands {
			remaining, found := splitSemiJoins(operand)
			semiJoins = append(semiJoins, found...)
			if remaining != nil {
				rest = append(rest, remaining)
			}
		}
		switch len(rest) {
		case 0:
			return nil, semiJoins
		case 1:
			return rest[0], semiJoins
		default:
			return PlanLogical{Operator: "AND", Operands: rest}, semiJoins
		}
	default:
		return predicate, nil
	}
}

func (g *generator) writeSelect() {
	g.out.WriteString("SELECT ")
	if g.plan.Distinct {
		g.out.WriteString("DISTINCT ")
	}
	for i, column := range g.plan.Select {
		if i > 0 {
			g.out.WriteString(", ")
		}
		g.out.WriteString(g.selectExpression(column))
		g.out.WriteString(" AS ")
		g.out.WriteString(g.identifier(column.Alias))
	}
}

func (g *generator) selectExpression(column PlanColumn) string {
	switch {
	case column.Expression != nil:
		return g.expression(column.Expression)
	case column.Aggregate != nil:
		return g.aggregate(*column.Aggregate)
	default:
		return g.column(column.Table, column.Column)
	}
}

// operatorPrecedence ranks the arithmetic operators the way both Cypher and
// SQL do, which is what lets the generated text follow the plan's tree with
// parentheses only where the tree needs them.
var operatorPrecedence = map[string]int{"+": 1, "-": 1, "*": 2, "/": 2, "%": 2}

// expression writes a computed value. Operators come from a fixed set and
// values are columns, numbers and aggregates, so nothing the caller wrote
// reaches the statement as SQL.
func (g *generator) expression(value PlanExpression) string {
	switch node := value.(type) {
	case PlanValueColumn:
		return g.column(node.Table, node.Column)
	case PlanValueLiteral:
		if node.Value.Kind == LiteralInteger || node.Value.Kind == LiteralFloat {
			return g.number(node.Value)
		}
		// Only a branch of CASE or an argument of coalesce carries a string
		// or a null; arithmetic was given numbers alone.
		if node.Value.Kind == LiteralNull {
			return "NULL"
		}
		written, err := g.literal(node.Value)
		if err != nil {
			g.fail(err)
		}
		return written
	case PlanAggregate:
		return g.aggregate(node)
	case PlanCarriedValue:
		if g.branches != nil {
			return g.branches.column(g, carriedTable, node.Alias)
		}
		return carriedAlias + "." + g.identifier(node.Alias)
	case PlanCase:
		var out strings.Builder
		out.WriteString("CASE")
		for _, when := range node.Whens {
			out.WriteString(" WHEN " + g.condition(when.Condition) + " THEN " + g.expression(when.Result))
		}
		if node.Else != nil {
			out.WriteString(" ELSE " + g.expression(node.Else))
		}
		out.WriteString(" END")
		return out.String()
	case PlanCoalesce:
		arguments := make([]string, len(node.Arguments))
		for i, argument := range node.Arguments {
			arguments[i] = g.expression(argument)
		}
		return "COALESCE(" + strings.Join(arguments, ", ") + ")"
	case PlanScalarFunction:
		arguments := make([]string, len(node.Arguments))
		for i, argument := range node.Arguments {
			arguments[i] = g.expression(argument)
		}
		return scalarFunctionSQL(node.Name, arguments)
	case PlanDateShift:
		return g.dateShiftSQL(node)
	case PlanDateDiff:
		return g.dateDiffSQL(node)
	case PlanNegative:
		if column, ok := node.Operand.(PlanValueColumn); ok {
			return "-" + g.column(column.Table, column.Column)
		}
		return "-(" + g.expression(node.Operand) + ")"
	case PlanArithmetic:
		precedence, ok := operatorPrecedence[node.Operator]
		if !ok {
			g.fail(fmt.Errorf("cannot generate the %q operator", node.Operator))
			return ""
		}
		return g.operand(node.Left, precedence, false) + " " + node.Operator + " " +
			g.operand(node.Right, precedence, true)
	case PlanConditionValue:
		// A condition is written as CASE rather than as a bare predicate: some
		// dialects vega-backend translates into, such as SQL Server and Oracle,
		// do not allow a predicate as a value. It gives 1, 0, or NULL when the
		// condition cannot be decided, which the caller turns back into a
		// boolean. The condition is written by the same code that writes WHERE,
		// so it reads the same in both places.
		written := g.condition(node.Predicate)
		return "CASE WHEN " + written + " THEN 1 WHEN NOT (" + written + ") THEN 0 END"
	default:
		g.fail(fmt.Errorf("cannot generate a %T value", value))
		return ""
	}
}

// operand writes one side of an operation, in parentheses when the tree binds
// it tighter than the text would: a looser operator on either side, or an
// equal one on the right, since a - (b - c) is not a - b - c.
// condition writes a condition where a value is being written, as CASE needs
// one, with the same code that writes WHERE so it reads the same in both.
func (g *generator) condition(predicate PlanPredicate) string {
	condition := &generator{dialect: g.dialect, plan: g.plan, branches: g.branches}
	if err := condition.writePredicate(predicate, true); err != nil {
		g.fail(err)
		return ""
	}
	if condition.err != nil {
		g.fail(condition.err)
		return ""
	}
	return condition.out.String()
}

func (g *generator) operand(value PlanExpression, parent int, right bool) string {
	written := g.expression(value)
	if inner, ok := value.(PlanArithmetic); ok {
		precedence := operatorPrecedence[inner.Operator]
		if precedence < parent || (right && precedence == parent) {
			return "(" + written + ")"
		}
	}
	return written
}

// number writes a number inside a computation. A float keeps a fractional
// form even when it is whole, and an exponent besides: 1.0 printed as 1 would
// turn a division the planner accepted as fractional back into an integer
// one, and MySQL reads a number with an exponent as a double rather than as a
// decimal rounded to four places.
func (g *generator) number(value Literal) string {
	switch value.Kind {
	case LiteralInteger:
		return strconv.FormatInt(value.Integer, 10)
	case LiteralFloat:
		if math.IsInf(value.Float, 0) || math.IsNaN(value.Float) {
			g.fail(fmt.Errorf("cannot generate the number %v", value.Float))
			return ""
		}
		return strconv.FormatFloat(value.Float, 'E', -1, 64)
	default:
		// The planner accepts numbers only, so reaching here means the stages
		// disagree rather than that the query was unusual.
		g.fail(fmt.Errorf("cannot compute with a %s", value.describe()))
		return ""
	}
}

// aggregate writes COUNT, SUM, AVG, MIN or MAX. The function name comes from a
// fixed set rather than from the query, so nothing the caller wrote reaches
// the statement as SQL.
func (g *generator) aggregate(aggregate PlanAggregate) string {
	if aggregate.Star {
		return aggregate.Function + "(*)"
	}
	inner := g.column(aggregate.Table, aggregate.Column)
	if aggregate.Argument != nil {
		inner = g.expression(aggregate.Argument)
	}
	if len(aggregate.Keys) > 0 {
		columns := []string{inner}
		for _, key := range aggregate.Keys {
			columns = append(columns, g.column(key.Table, key.Column))
		}
		inner = strings.Join(columns, ", ")
		// MySQL counts distinct column lists, skipping any with a NULL in it.
		// Postgres counts distinct rows, and a row with NULL fields is not
		// itself NULL, so the row is written only when every field is there:
		// a missing optional end then counts nothing, as it does on MySQL.
		if g.dialect == DialectPostgres {
			present := make([]string, len(columns))
			for i, column := range columns {
				present[i] = column + " IS NOT NULL"
			}
			inner = "CASE WHEN " + strings.Join(present, " AND ") + " THEN (" + inner + ") END"
		}
	}
	if aggregate.Distinct {
		inner = "DISTINCT " + inner
	}
	return aggregate.Function + "(" + inner + ")"
}

// writeHaving writes the condition each group must meet, which reads
// aggregates and so cannot go in WHERE.
func (g *generator) writeHaving() error {
	if g.plan.Having == nil {
		return nil
	}
	g.out.WriteString(" HAVING ")
	return g.writePredicate(g.plan.Having, false)
}

// writeGroupBy writes the grouping the planner derived from what is returned.
func (g *generator) writeGroupBy() {
	if len(g.plan.GroupBy) == 0 {
		return
	}
	g.out.WriteString(" GROUP BY ")
	for i, column := range g.plan.GroupBy {
		if i > 0 {
			g.out.WriteString(", ")
		}
		g.out.WriteString(g.selectExpression(column))
	}
}

func (g *generator) writeFrom() {
	g.out.WriteString(" FROM ")
	g.out.WriteString(g.table(0))

	joined := make([]bool, len(g.plan.Tables))
	joined[0] = true
	used := make([]bool, len(g.plan.Joins))

	// A pattern is a graph, not a chain, so the tables are emitted in an order
	// where each one joins to a table already in the statement. Anything left
	// over belongs to a shape the query never connected, and is written as a
	// cross join rather than silently dropped.
	//
	// Only the required tables take part in this. An outer join has a side that
	// may go null, so it cannot be reordered in among the inner ones: everything
	// it hangs off has to be in the statement before it is written.
	//
	// A backing table is not counted: it is written with the join it belongs
	// to, never on its own.
	required := 0
	for _, table := range g.plan.Tables {
		if !table.Optional && !table.Backing {
			required++
		}
	}
	for pending := required - 1; pending > 0; pending-- {
		next, join := g.nextJoinable(joined, used)
		if join < 0 {
			next = g.firstUnjoined(joined)
			g.out.WriteString(" CROSS JOIN ")
			g.out.WriteString(g.table(next))
			joined[next] = true
			continue
		}
		g.writeJoin(g.plan.Joins[join], next)
		g.markBacking(g.plan.Joins[join], joined)
		joined[next] = true
		used[join] = true
	}
	g.writeSemiJoins()
	g.writeCarried()
	g.writeOptionalJoins(joined, used)
	g.writeClosingBackings(joined, used)
	// The chosen conclusions may name a node an OPTIONAL MATCH attached, or a
	// backing table a relationship value reads, so they join after both.
	g.writeConclusions()

	// A join that attached no table still carries a condition: a cycle closing
	// on tables already read, or a relationship from a node to itself. It is
	// kept for WHERE, where a condition can stand on its own.
	for i, join := range g.plan.Joins {
		if !used[i] {
			if join.Optional {
				// An outer join's condition cannot stand in WHERE: there it
				// filters the rows the join kept instead of deciding what it
				// matched. The planner attaches every optional join to a table,
				// so this is a broken plan rather than a query to reject.
				g.fail(fmt.Errorf("optional join %d attaches no table", i))
				return
			}
			g.deferred = append(g.deferred, join)
		}
	}
}

// writeClosingBackings joins the backing table of each indirect relationship
// whose ends are both read already, as a cycle has: it is the one table such a
// relationship has left to attach, joined on both of its rule sets at once.
func (g *generator) writeClosingBackings(joined, used []bool) {
	for i, join := range g.plan.Joins {
		if used[i] || join.Backing == nil || join.Optional {
			continue
		}
		g.writeClosingBacking(join)
		joined[join.Backing.Table] = true
		used[i] = true
	}
}

// writeSemiJoins joins each earlier stage as a derived table of its distinct
// values, so a row matches at most once and is kept exactly when its value is
// among them. It is written as a join rather than as IN (SELECT ...): both
// mean the same, and a derived table is the form every SQL target vega-backend
// compiles to accepts. The stage is unlimited, since a LIMIT would cut the set.
func (g *generator) writeSemiJoins() {
	for i, semiJoin := range g.semiJoins {
		sub, err := Generate(semiJoin.Sub, GenerateOptions{Dialect: g.dialect})
		if err != nil {
			g.fail(err)
			return
		}
		alias := "s" + strconv.Itoa(i)
		g.out.WriteString(" JOIN (")
		g.out.WriteString(sub)
		g.out.WriteString(") ")
		g.out.WriteString(alias)
		g.out.WriteString(" ON ")
		g.out.WriteString(g.column(semiJoin.Table, semiJoin.Column))
		g.out.WriteString(" = ")
		g.out.WriteString(alias + "." + g.identifier(semiJoin.Sub.Select[0].Alias))
	}
}

// writeCarried joins a carried stage on the primary keys of the nodes it
// passed on. The stage has one row per row its WITH passed on, so each of
// those rows meets the outer rows of its nodes, as in Cypher; it is unlimited,
// since a LIMIT would drop some of them.
func (g *generator) writeCarried() {
	carried := g.plan.Carried
	if carried == nil {
		return
	}
	sub, err := Generate(carried.Stage, GenerateOptions{Dialect: g.dialect})
	if err != nil {
		g.fail(err)
		return
	}
	g.out.WriteString(" JOIN (" + sub + ") " + carriedAlias + " ON ")
	for i, key := range carried.Keys {
		if i > 0 {
			g.out.WriteString(" AND ")
		}
		g.out.WriteString(g.column(key.Table, key.Column) + " = " + carriedAlias + "." + g.identifier(key.Alias))
	}
}

// writeOptionalJoins writes the outer joins, in the order the pattern wrote
// them. That order is what makes them safe to chain: an OPTIONAL MATCH may
// only attach to a node an earlier clause found, so whatever one hangs off is
// already in the statement, and a second optional join hanging off the first
// goes null with it.
func (g *generator) writeOptionalJoins(joined, used []bool) {
	for i, join := range g.plan.Joins {
		if !join.Optional || used[i] {
			continue
		}
		table := join.OptionalTable
		anchor := join.Left
		if anchor == table {
			anchor = join.Right
		}
		if table < 0 || table >= len(joined) || joined[table] || !joined[anchor] {
			g.fail(fmt.Errorf("optional join %d does not attach a new table to one already read", i))
			return
		}
		g.writeJoin(join, table)
		g.markBacking(join, joined)
		joined[table] = true
		used[i] = true
	}
}

// markBacking records that a join over an indirect relation wrote its
// backing table along with the table it attached.
func (g *generator) markBacking(join PlanJoin, joined []bool) {
	if join.Backing != nil {
		joined[join.Backing.Table] = true
	}
}

// nextJoinable finds a required table not yet in the statement that some unused
// required join attaches to one that is.
func (g *generator) nextJoinable(joined, used []bool) (table int, join int) {
	for i, candidate := range g.plan.Joins {
		if used[i] || candidate.Optional {
			continue
		}
		if joined[candidate.Left] && !joined[candidate.Right] {
			return candidate.Right, i
		}
		if joined[candidate.Right] && !joined[candidate.Left] {
			return candidate.Left, i
		}
	}
	return -1, -1
}

func (g *generator) firstUnjoined(joined []bool) int {
	for i, in := range joined {
		if !in && !g.plan.Tables[i].Optional && !g.plan.Tables[i].Backing {
			return i
		}
	}
	return 0
}

func (g *generator) writeJoin(join PlanJoin, table int) {
	if join.Backing != nil {
		g.writeBackingJoin(join, table)
		return
	}
	if join.Optional {
		g.out.WriteString(" LEFT JOIN ")
	} else {
		g.out.WriteString(" JOIN ")
	}
	g.out.WriteString(g.table(table))
	g.out.WriteString(" ON ")
	// The key pairs are a disjunction when the relationship is undirected, so
	// they are parenthesised before anything is ANDed onto them.
	group := len(join.Readings) > 1 && len(join.Conditions) > 0
	if group {
		g.out.WriteString("(")
	}
	g.writeJoinCondition(join)
	if group {
		g.out.WriteString(")")
	}
	for _, condition := range join.Conditions {
		g.out.WriteString(" AND ")
		if err := g.writePredicate(condition, true); err != nil {
			g.fail(err)
			return
		}
	}
}

// writeBackingJoin attaches table through an indirect relation's backing
// table: the backing row has to match the side already read on one rule set
// and table on the other.
//
// An inner join is two joins in a row. An outer join nests them, as in
// LEFT JOIN (backing JOIN table ON ...) ON ..., so that only a backing row
// that reaches a matching table row counts as a match: written as two outer
// joins, a link row whose other end is missing or filtered out would come
// back as a row of its own with nothing attached, beside the real matches.
func (g *generator) writeBackingJoin(join PlanJoin, table int) {
	link := join.Backing
	// nearKeys join the backing table to the side already read, farKeys to
	// the table being attached, each written backing column first.
	anchor, nearKeys, farKeys := join.Left, link.LeftKeys, link.RightKeys
	nearFlipped, farFlipped := true, false
	if table == join.Left {
		anchor, nearKeys, farKeys = join.Right, link.RightKeys, link.LeftKeys
		nearFlipped, farFlipped = false, true
	}
	if join.Optional {
		g.out.WriteString(" LEFT JOIN (")
		g.out.WriteString(g.table(link.Table))
		g.out.WriteString(" JOIN ")
		g.out.WriteString(g.table(table))
		g.out.WriteString(" ON ")
		g.writeBackingKeys(link.Table, table, farKeys, farFlipped)
		g.out.WriteString(") ON ")
		g.writeBackingKeys(link.Table, anchor, nearKeys, nearFlipped)
	} else {
		g.out.WriteString(" JOIN ")
		g.out.WriteString(g.table(link.Table))
		g.out.WriteString(" ON ")
		g.writeBackingKeys(link.Table, anchor, nearKeys, nearFlipped)
		g.out.WriteString(" JOIN ")
		g.out.WriteString(g.table(table))
		g.out.WriteString(" ON ")
		g.writeBackingKeys(link.Table, table, farKeys, farFlipped)
	}
	for _, condition := range join.Conditions {
		g.out.WriteString(" AND ")
		if err := g.writePredicate(condition, true); err != nil {
			g.fail(err)
			return
		}
	}
}

// writeClosingBacking joins the backing table of a relationship both of whose
// ends are already read, as a cycle or a node linked to itself has.
func (g *generator) writeClosingBacking(join PlanJoin) {
	link := join.Backing
	g.out.WriteString(" JOIN ")
	g.out.WriteString(g.table(link.Table))
	g.out.WriteString(" ON ")
	g.writeBackingKeys(link.Table, join.Left, link.LeftKeys, true)
	g.out.WriteString(" AND ")
	g.writeBackingKeys(link.Table, join.Right, link.RightKeys, false)
	for _, condition := range join.Conditions {
		g.out.WriteString(" AND ")
		if err := g.writePredicate(condition, true); err != nil {
			g.fail(err)
			return
		}
	}
}

// writeBackingKeys writes the equalities between the backing table and one
// end. Keys keep pattern order, so the backing column is the right column of
// the left end's keys (flipped) and the left column of the right end's.
func (g *generator) writeBackingKeys(backing, end int, keys []PlanJoinKey, flipped bool) {
	for i, key := range keys {
		if i > 0 {
			g.out.WriteString(" AND ")
		}
		backingColumn, endColumn := key.LeftColumn, key.RightColumn
		if flipped {
			backingColumn, endColumn = key.RightColumn, key.LeftColumn
		}
		g.out.WriteString(g.column(backing, backingColumn))
		g.out.WriteString(" = ")
		g.out.WriteString(g.column(end, endColumn))
	}
}

// fail records the first generation failure. Generate checks it once, after
// every part of the statement has been written.
func (g *generator) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

func (g *generator) writeJoinCondition(join PlanJoin) {
	if join.Filtered {
		// The two ends' conditions are the whole link.
		if join.Filter == nil {
			g.out.WriteString("1 = 1")
			return
		}
		if err := g.writePredicate(join.Filter, true); err != nil {
			g.fail(err)
		}
		return
	}
	for r, reading := range join.Readings {
		if r > 0 {
			g.out.WriteString(" OR ")
		}
		// One reading needs no parentheses; several do, because they are
		// joined by OR and each is a conjunction of key pairs.
		if len(join.Readings) > 1 {
			g.out.WriteString("(")
		}
		for i, key := range reading {
			if i > 0 {
				g.out.WriteString(" AND ")
			}
			g.out.WriteString(g.column(join.Left, key.LeftColumn))
			g.out.WriteString(" = ")
			g.out.WriteString(g.column(join.Right, key.RightColumn))
		}
		if len(join.Readings) > 1 {
			g.out.WriteString(")")
		}
	}
}

func (g *generator) writeWhere() error {
	if g.where == nil && len(g.deferred) == 0 {
		return nil
	}
	g.out.WriteString(" WHERE ")

	for i, join := range g.deferred {
		if i > 0 {
			g.out.WriteString(" AND ")
		}
		// A deferred join's condition is a disjunction when the relationship
		// is undirected, so it is parenthesised beside the rest.
		if len(join.Readings) > 1 {
			g.out.WriteString("(")
		}
		g.writeJoinCondition(join)
		if len(join.Readings) > 1 {
			g.out.WriteString(")")
		}
	}
	if g.where == nil {
		return nil
	}
	if len(g.deferred) > 0 {
		g.out.WriteString(" AND ")
	}
	return g.writePredicate(g.where, len(g.deferred) > 0)
}

// writePredicate writes one node of the condition tree. Parentheses are added
// where an operator sits inside another one, rather than everywhere: a reader
// comparing the statement to the query should see the same shape.
func (g *generator) writePredicate(predicate PlanPredicate, nested bool) error {
	switch node := predicate.(type) {
	case PlanCondition:
		value, err := g.literal(node.Value)
		if err != nil {
			return err
		}
		g.out.WriteString(g.column(node.Table, node.Column))
		g.out.WriteString(" ")
		g.out.WriteString(node.Operator)
		g.out.WriteString(" ")
		g.out.WriteString(value)
		return nil

	case PlanExpressionComparison:
		g.out.WriteString(g.expression(node.Left))
		g.out.WriteString(" ")
		g.out.WriteString(node.Operator)
		g.out.WriteString(" ")
		g.out.WriteString(g.expression(node.Right))
		return nil

	case PlanColumnComparison:
		g.out.WriteString(g.column(node.LeftTable, node.LeftColumn))
		g.out.WriteString(" ")
		g.out.WriteString(node.Operator)
		g.out.WriteString(" ")
		g.out.WriteString(g.column(node.RightTable, node.RightColumn))
		return nil

	case PlanNever:
		g.out.WriteString("1 = 0")
		return nil

	case *PlanRelationMembership:
		alias, ok := g.permissionAliases[node]
		if !ok {
			return fmt.Errorf("relation membership must be applied before joining the table")
		}
		g.out.WriteString(alias + "." + g.identifier("permission_key") + " IS NOT NULL")
		return nil

	case PlanSemiJoin:
		// writeSemiJoins writes every semi-join the analyzer allows; one
		// left in a condition sits under OR or NOT, which a join cannot say.
		return fmt.Errorf("a semi-join must be a condition of its own")

	case PlanNullCheck:
		g.out.WriteString(g.column(node.Table, node.Column))
		if node.Negated {
			g.out.WriteString(" IS NOT NULL")
			return nil
		}
		g.out.WriteString(" IS NULL")
		return nil

	case PlanMembership:
		return g.writeMembership(node)

	case PlanStringMatch:
		return g.writeStringMatch(node)

	case PlanNegation:
		g.out.WriteString("NOT ")
		return g.writePredicate(node.Operand, true)

	case PlanLogical:
		if nested {
			g.out.WriteString("(")
		}
		for i, operand := range node.Operands {
			if i > 0 {
				g.out.WriteString(" ")
				g.out.WriteString(node.Operator)
				g.out.WriteString(" ")
			}
			if err := g.writePredicate(operand, true); err != nil {
				return err
			}
		}
		if nested {
			g.out.WriteString(")")
		}
		return nil

	default:
		return fmt.Errorf("cannot generate a %T condition", predicate)
	}
}

func (g *generator) writeMembership(node PlanMembership) error {
	if len(node.Values) == 0 {
		// SQL has no empty IN list. Cypher says an empty list matches nothing,
		// so that is written out as a constant rather than left to the parser
		// of whichever database receives it.
		if node.Negated {
			g.out.WriteString("1 = 1")
			return nil
		}
		g.out.WriteString("1 = 0")
		return nil
	}

	g.out.WriteString(g.column(node.Table, node.Column))
	if node.Negated {
		g.out.WriteString(" NOT IN (")
	} else {
		g.out.WriteString(" IN (")
	}
	for i, value := range node.Values {
		if i > 0 {
			g.out.WriteString(", ")
		}
		written, err := g.literal(value)
		if err != nil {
			return err
		}
		g.out.WriteString(written)
	}
	g.out.WriteString(")")
	return nil
}

// likeEscape is the escape character of every generated LIKE. It is not a
// backslash: MySQL also reads a backslash as a string escape, so a pattern
// escaped with one would be unescaped twice, and the statement is transpiled
// to other dialects on the way to the database, each with its own reading.
// '!' means nothing to any of them outside LIKE.
const likeEscape = "!"

// likePatternEscaper makes a value match itself under LIKE ... ESCAPE '!'.
// '%' and '_' are the standard wildcards; '[' opens a character class in SQL
// Server, which receives these statements transpiled. ']' needs no escape once
// '[' has one, and escaping a character that is not special is not portable.
var likePatternEscaper = strings.NewReplacer(
	likeEscape, likeEscape+likeEscape,
	"%", likeEscape+"%",
	"_", likeEscape+"_",
	"[", likeEscape+"[",
)

// likePattern turns a string predicate into the LIKE pattern that matches it
// literally. An empty value gives '%%' for CONTAINS, which matches any
// non-null string, as Cypher does.
func likePattern(operator StringMatchOperator, value string) string {
	escaped := likePatternEscaper.Replace(value)
	switch operator {
	case StartsWith:
		return escaped + "%"
	case EndsWith:
		return "%" + escaped
	default:
		return "%" + escaped + "%"
	}
}

// writeStringMatch writes Cypher string matches and stored LIKE patterns. The
// pattern is escaped for SQL first and then written as any other string, so
// the quoting rules of the dialect apply to it unchanged. Whether the match
// ignores case is up to the column's collation, as it is for =.
func (g *generator) writeStringMatch(node PlanStringMatch) error {
	switch node.Operator {
	case StartsWith, EndsWith, Contains, LikePattern:
	default:
		return fmt.Errorf("cannot generate a %q string predicate", node.Operator)
	}
	value := likePattern(node.Operator, node.Value)
	if node.Operator == LikePattern {
		value = cond.SQLLikeToBangPattern(node.Value)
	}
	pattern, err := g.stringLiteral(value)
	if err != nil {
		return err
	}
	g.out.WriteString(g.column(node.Table, node.Column))
	g.out.WriteString(" LIKE ")
	g.out.WriteString(pattern)
	g.out.WriteString(" ESCAPE '" + likeEscape + "'")
	return nil
}

func (g *generator) writeOrderBy() {
	if len(g.plan.OrderBy) == 0 {
		return
	}
	g.out.WriteString(" ORDER BY ")
	for i, order := range g.plan.OrderBy {
		if i > 0 {
			g.out.WriteString(", ")
		}
		switch {
		case order.Expression != nil:
			g.out.WriteString(g.expression(order.Expression))
		case order.Aggregate != nil:
			g.out.WriteString(g.aggregate(*order.Aggregate))
		case order.Alias != "":
			// Sorting by the output name rather than by the expression: both
			// dialects accept it, and it keeps a grouped result from
			// computing the same aggregate twice.
			g.out.WriteString(g.identifier(order.Alias))
		default:
			g.out.WriteString(g.column(order.Table, order.Column))
		}
		if order.Descending {
			g.out.WriteString(" DESC")
		}
	}
}

func (g *generator) writeLimit(defaultLimit int64) {
	limit := g.plan.Limit
	if limit == nil && defaultLimit > 0 {
		limit = &defaultLimit
	}
	if limit != nil {
		g.out.WriteString(" LIMIT ")
		g.out.WriteString(strconv.FormatInt(*limit, 10))
	}
	if g.plan.Skip != nil {
		// MySQL only accepts OFFSET together with LIMIT. A plan that skips
		// without a limit therefore relies on one being injected, which the
		// service always does.
		if limit == nil {
			g.err = fmt.Errorf("SKIP requires a LIMIT")
			return
		}
		g.out.WriteString(" OFFSET ")
		g.out.WriteString(strconv.FormatInt(*g.plan.Skip, 10))
	}
}

// table writes the placeholder and its alias. The alias is generated (t0, t1),
// never taken from the query, so it cannot collide with anything the author
// wrote or carry anything the author controls.
func (g *generator) table(index int) string {
	t := g.plan.Tables[index]
	base := "{{" + t.ResourceID + "}} " + t.Alias
	if t.PermissionFilter == nil {
		return base
	}
	// A derived table is filtered before any optional or ordinary pattern
	// join. Each distinct permission key is joined at most once, so duplicate
	// path rows cannot multiply target instances or aggregate counts.
	filter := &generator{dialect: g.dialect, plan: g.plan, permissionAliases: map[*PlanRelationMembership]string{}}
	filter.out.WriteString("SELECT " + t.Alias + ".* FROM " + base)
	for i, membership := range relationMemberships(t.PermissionFilter) {
		alias := fmt.Sprintf("permission_set_%d", i)
		filter.permissionAliases[membership] = alias
		filter.out.WriteString(" LEFT JOIN (" + filter.relationKeyQuery(membership) + ") " + alias + " ON ")
		filter.out.WriteString(filter.column(index, membership.Column) + " = " + alias + "." + filter.identifier("permission_key"))
	}
	filter.out.WriteString(" WHERE ")
	if err := filter.writePredicate(t.PermissionFilter, false); err != nil {
		g.fail(err)
	}
	if filter.err != nil {
		g.fail(filter.err)
	}
	return "(" + filter.out.String() + ") " + t.Alias
}

func (g *generator) relationKeyQuery(membership *PlanRelationMembership) string {
	stages := membership.Scope.Stages
	last := "permission_stage_" + strconv.Itoa(len(stages)-1)
	var sql strings.Builder
	sql.WriteString("SELECT DISTINCT " + last + "." + g.identifier(stages[len(stages)-1].OutputField) + " AS " + g.identifier("permission_key"))
	for i, stage := range stages {
		alias := "permission_stage_" + strconv.Itoa(i)
		if i == 0 {
			sql.WriteString(" FROM {{" + stage.ResourceID + "}} " + alias)
			continue
		}
		previous := "permission_stage_" + strconv.Itoa(i-1)
		sql.WriteString(" JOIN {{" + stage.ResourceID + "}} " + alias + " ON " +
			previous + "." + g.identifier(stages[i-1].OutputField) + " = " + alias + "." + g.identifier(stage.FilterField))
	}
	sql.WriteString(" WHERE permission_stage_0." + g.identifier(stages[0].FilterField) + " IN (")
	for i, raw := range membership.Scope.Values {
		if i > 0 {
			sql.WriteString(", ")
		}
		value := Literal{Kind: LiteralString, String: raw}
		if membership.Scope.InputType == "integer" {
			number, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				g.fail(err)
				return ""
			}
			value = Literal{Kind: LiteralInteger, Integer: number}
		}
		literal, err := g.literal(value)
		if err != nil {
			g.fail(err)
			return ""
		}
		sql.WriteString(literal)
	}
	sql.WriteString(")")
	return sql.String()
}

func (g *generator) column(table int, column string) string {
	if g.branches != nil {
		return g.branches.column(g, table, column)
	}
	return g.plan.Tables[table].Alias + "." + g.identifier(column)
}

// identifier quotes a column or alias. Names here come from the model or from
// an AS in the query, and both can contain the quote character itself, so it
// is doubled the way each dialect expects.
func (g *generator) identifier(name string) string {
	if strings.ContainsRune(name, 0) {
		// A NUL would truncate the statement in the client libraries below,
		// and no real column is named this way.
		g.err = fmt.Errorf("identifier %q contains a null byte", name)
		return ""
	}
	if g.dialect == DialectPostgres {
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func (g *generator) literal(value Literal) (string, error) {
	switch value.Kind {
	case LiteralString:
		return g.stringLiteral(value.String)
	case LiteralInteger:
		return strconv.FormatInt(value.Integer, 10), nil
	case LiteralFloat:
		return strconv.FormatFloat(value.Float, 'g', -1, 64), nil
	case LiteralBoolean:
		if value.Boolean {
			return "TRUE", nil
		}
		return "FALSE", nil
	default:
		// The analyzer refuses null comparisons, so reaching here means the
		// stages disagree rather than that the query was unusual.
		return "", fmt.Errorf("cannot generate a %s literal", value.describe())
	}
}

// stringLiteral escapes a decoded Go string for the dialect. This is the one
// place a caller-supplied value becomes SQL text, so the rules are spelled out
// rather than delegated.
func (g *generator) stringLiteral(value string) (string, error) {
	if strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("string literals must not contain a null byte")
	}
	if g.dialect == DialectPostgres {
		// With standard_conforming_strings on, which has been the default
		// since PostgreSQL 9.1, a backslash is an ordinary character and only
		// the quote is doubled.
		return "'" + strings.ReplaceAll(value, "'", "''") + "'", nil
	}
	// MySQL and MariaDB treat a backslash as an escape character inside a
	// string, so it has to be doubled before the quote is doubled. Both were
	// checked against a live MariaDB, including a trailing backslash, which is
	// the case that swallows the closing quote when it is missed.
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "'", "''")
	return "'" + escaped + "'", nil
}
