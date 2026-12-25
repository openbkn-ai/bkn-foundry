// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// A query with one WITH, as in
//
//	MATCH (g:goals)-[:R]->(t:teams)
//	WITH t, count(*) AS n WHERE n > 200
//	RETURN t.team_name AS team, n ORDER BY n DESC
//
// is read as one query: the WITH's grouping becomes the query's grouping, the
// parts of its WHERE that test aggregates become a condition on each group,
// and RETURN is read in terms of what the WITH named. A WITH that neither
// groups nor limits rows only names values, so any number of them, as in
//
//	WITH m.code AS code, b.usage AS usage, sum(i.qty) AS stock
//	WITH code, stock - usage * 50 AS shortage WHERE shortage < 0
//
// still describe one query, which both executors answer the way they answer
// any aggregation: each name stands for what it was computed from.
//
// What does not fold is a clause that needs the finished rows of the WITH
// before it: one that aggregates groups again, that tests, sorts or counts only
// the rows a LIMIT kept, or that matches more of the pattern. The query read so
// far then becomes a stage, whose rows the rest reads; see withScope.passOn.

// withItem is one thing a WITH passes on: a node, or a value it names.
type withItem struct {
	node       string      // the node's name in the query, for a node passed on
	projection *Projection // the named value otherwise
	// collected is set instead of projection for collect([DISTINCT] n.p),
	// which is read only through size(): the count of what it collected.
	collected Expression
	// condition marks a value that is true or false. SQL holds one as 1 or 0,
	// so it is returned, sorted and grouped by, and never compared.
	condition bool
	pos       Position
}

func (i withItem) aggregates() bool {
	return (i.collected != nil && containsAggregate(i.collected)) ||
		(i.projection != nil && projectionAggregates(*i.projection))
}

// value is the expression a named value stands for, or nil for one that is not
// a value to compute with.
func (i withItem) value() Expression {
	switch {
	case i.projection == nil:
		return nil
	case i.projection.Property != nil:
		return *i.projection.Property
	case i.projection.Aggregate != nil:
		return *i.projection.Aggregate
	default:
		return i.projection.Expression
	}
}

// withScope is the state of a query that has WITHs, read clause by clause:
// the query so far, and what the clause read last left visible.
type withScope struct {
	query *Query
	items map[string]withItem
	// names lists the items in the order the WITH wrote them, so the statement
	// is the same every time it is generated.
	names []string
	// matched says the last clause was a MATCH: the variables of its pattern
	// are then visible, beside the values an earlier WITH passed on.
	matched bool
	// repeats is set when a WITH supplied a value once per row it matched: the
	// refusal of a query whose result shows how often.
	repeats error
}

// rereads reports whether a projection needs the rows of the query read so far
// finished: to aggregate groups again, or to change the rows a LIMIT kept.
func (w *withScope) rereads(body parsing.IOC_ProjectionBodyContext, aggregates bool) bool {
	return (aggregates && w.query.Grouped) || (w.windowed() && (aggregates || body.DISTINCT() != nil ||
		body.OC_Order() != nil || body.OC_Skip() != nil || body.OC_Limit() != nil))
}

// matchedScope is the scope right after a MATCH.
func matchedScope(query *Query, passed map[string]withItem) *withScope {
	w := &withScope{query: query, items: map[string]withItem{}, matched: true}
	for name, entry := range passed {
		if entry.node == "" {
			w.items[name] = entry
		}
	}
	for name := range patternVariables(query) {
		w.items[name] = withItem{node: name}
	}
	return w
}

// valueNames are the names in scope that stand for values.
func (w *withScope) valueNames() map[string]bool {
	names := map[string]bool{}
	if w != nil {
		for name, entry := range w.items {
			if entry.projection != nil {
				names[name] = true
			}
		}
	}
	return names
}

// windowed says SKIP or LIMIT chose the rows of the query read so far.
func (w *withScope) windowed() bool {
	q := w.query
	return q.Skip != nil || q.Limit != nil || q.SkipParameter != nil || q.LimitParameter != nil
}

// withAlias is the name a WITH item is passed on as, or empty when it has none.
func withAlias(item parsing.IOC_ProjectionItemContext) (string, error) {
	variable := item.OC_Variable()
	if variable == nil {
		return "", nil
	}
	return namedIdentifier(variable, "column name")
}

func unnamedWithValue(expression parsing.IOC_ExpressionContext) error {
	return unsupportedf(expression, "an unnamed value in WITH",
		"name it with AS, as in WITH %s AS name", sourceText(expression))
}

// with reads a WITH: what it passes on, what it groups by, which rows it keeps
// and its WHERE.
func (w *withScope) with(with parsing.IOC_WithContext) error {
	body := with.OC_ProjectionBody()
	items := body.OC_ProjectionItems()
	if strings.HasPrefix(strings.TrimSpace(items.GetText()), "*") {
		return unsupportedf(items, "WITH *", "name what the WITH passes on")
	}
	// DISTINCT keeps each combination of what the WITH names once, which is
	// what grouping by all of it does.
	groups := body.DISTINCT() != nil || mentionsAggregate(items)
	if w.rereads(body, groups) {
		if err := w.passOn(); err != nil {
			return err
		}
	}
	before := *w
	w.items, w.names, w.matched = map[string]withItem{}, nil, false
	for _, item := range items.AllOC_ProjectionItem() {
		alias, entry, err := before.item(item)
		if err != nil {
			return err
		}
		if _, taken := w.items[alias]; taken {
			return unsupportedf(item, "a name WITH uses twice", "%q is named twice; give each value its own name", alias)
		}
		w.items[alias] = entry
		w.names = append(w.names, alias)
	}
	computed := false
	if groups {
		var err error
		if computed, err = w.group(); err != nil {
			return err
		}
	}
	order := body.OC_Order()
	if order != nil && !groups && mentionsAggregate(order) {
		return unsupportedf(order, "sorting by an aggregate the WITH does not compute",
			"name the aggregate in the WITH and sort by the name")
	}
	// Not every database lets a condition or a sort key read a value the groups
	// were computed by, so what follows reads it by name. Sorting the groups by
	// an aggregate is part of making them.
	if computed && (order == nil || !mentionsAggregate(order)) {
		if err := w.passOn(); err != nil {
			return err
		}
		computed = false
	}
	if err := w.window(body, &before); err != nil {
		return err
	}
	if computed {
		if err := w.passOn(); err != nil {
			return err
		}
	}
	where := with.OC_Where()
	if where == nil {
		return nil
	}
	if w.windowed() {
		// The condition tests only the rows LIMIT kept.
		if err := w.passOn(); err != nil {
			return err
		}
	}
	return w.filter(where)
}

// item reads one item of a WITH in terms of what was visible before it.
func (w *withScope) item(item parsing.IOC_ProjectionItemContext) (string, withItem, error) {
	expression := item.OC_Expression()
	alias, err := withAlias(item)
	if err != nil {
		return "", withItem{}, err
	}
	if name, ok := bareVariable(expression); ok {
		entry, known := w.items[name]
		switch {
		case !known && w.matched:
			return "", withItem{}, unsupportedf(expression, "WITH of "+name,
				"%q is not a node of the MATCH pattern; WITH passes on nodes and named values", name)
		case !known:
			return "", withItem{}, w.notPassedOn(expression, name)
		}
		if alias == "" {
			alias = name
		}
		entry.pos = positionOf(expression)
		return alias, entry, nil
	}
	if alias == "" {
		return "", withItem{}, unnamedWithValue(expression)
	}
	entry := withItem{pos: positionOf(expression)}
	if collected, ok, err := w.collectedCount(expression); ok || err != nil {
		if err != nil {
			return "", withItem{}, err
		}
		entry.collected = *collected
		return alias, entry, nil
	}
	var projection *Projection
	if w.matched && !testsAggregate(expression) && !mentionsAny(expression, w.valueNames()) {
		projection, err = analyzeProjection(expression)
	} else {
		projection, err = w.projection(expression, "a constant in WITH", "write the value where it is used")
	}
	if err != nil {
		return "", withItem{}, err
	}
	projection.Alias = alias
	entry.projection = projection
	_, entry.condition = projection.Expression.(ConditionValue)
	return alias, entry, nil
}

// group makes the query group by everything the WITH names that is not an
// aggregate. It reports whether one of those is computed.
func (w *withScope) group() (bool, error) {
	w.query.Grouped = true
	// The rows are grouped, so an order an earlier WITH gave them says nothing.
	w.query.OrderBy = nil
	computed := false
	var constant *withItem
	for _, name := range w.names {
		entry := w.items[name]
		key := GroupKey{Pos: entry.pos}
		switch {
		case entry.aggregates():
			continue
		case entry.node != "":
			w.query.identify(entry.node)
			key.Node = entry.node
		case entry.collected != nil:
			return false, unsupportedAt(entry.pos, "using a list a WITH collected",
				"%s cannot be grouped by; name its size, as in WITH size(%s) AS n", name, name)
		case entry.projection.Value != nil:
			if _, ok := entry.projection.Value.(GraphConstant); !ok {
				return false, unsupportedAt(entry.pos, "grouping by a list or a map", "group by properties, nodes or computed values")
			}
			constant = &entry
			continue
		default:
			base, _ := splitDateShift(entry.value())
			if property, ok := base.(PropertyRef); ok {
				key.Property = &property
			} else {
				key.Expression, computed = base, true
			}
		}
		w.query.GroupKeys = append(w.query.GroupKeys, key)
	}
	if constant != nil && len(w.query.GroupKeys) == 0 {
		// Grouped by a constant alone, no rows give no group, while SQL gives
		// one row for an aggregate over nothing.
		return false, unsupportedAt(constant.pos, "a constant in WITH", "write the value where it is used")
	}
	return computed, nil
}

// window reads the ORDER BY, SKIP and LIMIT of a WITH. A sort key may read
// what the WITH named and, through older, what was visible before it.
func (w *withScope) window(body parsing.IOC_ProjectionBodyContext, older *withScope) error {
	order := body.OC_Order()
	if order == nil && body.OC_Skip() == nil && body.OC_Limit() == nil {
		return nil
	}
	if body.OC_Limit() == nil && body.OC_Skip() != nil {
		return unsupportedf(body.OC_Skip(), "SKIP without LIMIT on WITH", "write LIMIT beside it")
	}
	if order != nil {
		w.query.OrderBy = nil
		for _, item := range order.AllOC_SortItem() {
			key, err := w.sortKey(item.OC_Expression(), nil)
			if err != nil && older.query == w.query {
				if read, olderErr := older.sortKey(item.OC_Expression(), nil); olderErr == nil {
					key, err = read, nil
				}
			}
			if err != nil {
				return err
			}
			key.Descending = item.DESCENDING() != nil || item.DESC() != nil
			w.query.OrderBy = append(w.query.OrderBy, *key)
		}
	}
	return analyzeRowWindow(w.query, body)
}

// filter adds a WITH's WHERE to the query.
func (w *withScope) filter(where parsing.IOC_WhereContext) error {
	if mentionsAggregate(where) {
		return unsupportedf(where, "an aggregate in the WHERE of a WITH",
			"name the aggregate in the WITH and test the name, as in WITH count(*) AS n WHERE n > 1")
	}
	condition, err := w.predicate(where.OC_Expression())
	if err != nil {
		return err
	}
	var before, after, switches []Predicate
	for _, term := range conjunctsOf(condition) {
		switch {
		case predicateAggregates(term):
			after = append(after, term)
		case hasParameterNullCheck(term) && len(predicateProperties(term)) == 0:
			// $min IS NOT NULL AND n >= $min guards the aggregate beside
			// it, so it stays with it: tested apart, the guard would
			// decide nothing about the comparison that needs it.
			switches = append(switches, term)
		default:
			before = append(before, term)
		}
	}
	if len(after) > 0 {
		after = append(switches, after...)
	} else {
		before = append(before, switches...)
	}
	// A condition on what the WITH grouped by holds for every row of a
	// group or for none, so it can filter the rows before grouping.
	if len(before) > 0 {
		w.query.Where = combine("AND", append(conjunctsOf(w.query.Where), before...), positionOf(where))
	}
	if len(after) > 0 {
		w.query.Having = combine("AND", append(conjunctsOf(w.query.Having), after...), positionOf(where))
	}
	return nil
}

// mentionsAggregate reports whether an aggregate function is called anywhere
// under a tree.
func mentionsAggregate(tree antlr.Tree) bool {
	if atom, ok := tree.(parsing.IOC_AtomContext); ok {
		if atom.COUNT() != nil {
			return true
		}
		if invocation := atom.OC_FunctionInvocation(); invocation != nil {
			name := strings.ToLower(identifier(invocation.OC_FunctionName().GetText()))
			if _, known := aggregateFunctions[name]; known || name == "collect" {
				return true
			}
		}
	}
	for _, child := range tree.GetChildren() {
		if mentionsAggregate(child) {
			return true
		}
	}
	return false
}

// testsAggregate reports whether a returned value is a condition over an
// aggregate, or a CASE that decides by one.
func testsAggregate(expression parsing.IOC_ExpressionContext) bool {
	if _, err := valueChain(expression); err != nil {
		return mentionsAggregate(expression)
	}
	return caseTestsAggregate(expression)
}

func caseTestsAggregate(tree antlr.Tree) bool {
	if choice, ok := tree.(parsing.IOC_CaseExpressionContext); ok {
		first := choice.OC_CaseAlternative(0).GetStart().GetTokenIndex()
		for _, expression := range choice.AllOC_Expression() {
			if expression.GetStart().GetTokenIndex() < first && mentionsAggregate(expression) {
				return true
			}
		}
		for _, alternative := range choice.AllOC_CaseAlternative() {
			if mentionsAggregate(alternative.OC_Expression(0)) {
				return true
			}
		}
	}
	for _, child := range tree.GetChildren() {
		if caseTestsAggregate(child) {
			return true
		}
	}
	return false
}

// valueProjection keeps a property or an aggregate that stands on its own in
// its own field, as analyzeComputedProjection does.
func valueProjection(value Expression, alias string) *Projection {
	switch value := value.(type) {
	case PropertyRef:
		return &Projection{Property: &value, Alias: alias, Pos: value.Pos}
	case Aggregate:
		return &Projection{Aggregate: &value, Alias: alias, Pos: value.Pos}
	default:
		return &Projection{Expression: value, Alias: alias, Pos: value.expressionPosition()}
	}
}

// collectedCount reads collect([DISTINCT] n.p) in a WITH as the count size()
// gives of it: collect skips nulls as count does, and DISTINCT means the same
// in both.
func (w *withScope) collectedCount(expression parsing.IOC_ExpressionContext) (*Aggregate, bool, error) {
	term, single := singleExpressionAtom(expression)
	if !single || len(term.propertyLookups) > 0 {
		return nil, false, nil
	}
	invocation := term.atom.OC_FunctionInvocation()
	if invocation == nil || !strings.EqualFold(identifier(invocation.OC_FunctionName().GetText()), "collect") {
		return nil, false, nil
	}
	if arguments := invocation.AllOC_Expression(); len(arguments) == 1 {
		if _, whole := bareVariable(arguments[0]); !whole || !w.matched {
			if value, err := w.expression(arguments[0]); err == nil {
				if property, ok := value.(PropertyRef); ok {
					return &Aggregate{
						Function: "COUNT", Name: "count", Distinct: invocation.DISTINCT() != nil,
						Property: &property, Pos: positionOf(invocation),
					}, true, nil
				}
			}
		}
	}
	return nil, true, unsupportedf(expression, "this collect in WITH",
		"collect one property, as in collect(DISTINCT n.code) AS codes, and test its size, as in WHERE size(codes) = 3")
}

func projectionAggregates(projection Projection) bool {
	return projection.Aggregate != nil || (projection.Expression != nil && containsAggregate(projection.Expression))
}

// returning reads the RETURN that ends a query whose last clause is a WITH.
func (w *withScope) returning(body parsing.IOC_ProjectionBodyContext) error {
	items, order := body.OC_ProjectionItems(), body.OC_Order()
	if strings.HasPrefix(strings.TrimSpace(items.GetText()), "*") {
		return unsupportedf(items, "RETURN * after WITH", "list what to return")
	}
	distinct := body.DISTINCT() != nil
	aggregates := mentionsAggregate(items) || (order != nil && mentionsAggregate(order))
	if w.rereads(body, aggregates) {
		if err := w.passOn(); err != nil {
			return err
		}
	}
	query := w.query
	query.Distinct = distinct
	if aggregates || distinct || order != nil {
		// The order a WITH gave the rows holds until the rows change or are
		// sorted again.
		query.OrderBy = nil
	}
	for _, item := range items.AllOC_ProjectionItem() {
		projection, err := w.returned(item.OC_Expression())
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
	if order != nil {
		for _, item := range order.AllOC_SortItem() {
			key, err := w.sortKey(item.OC_Expression(), query)
			if err != nil {
				return err
			}
			key.Descending = item.DESCENDING() != nil || item.DESC() != nil
			query.OrderBy = append(query.OrderBy, *key)
		}
	}
	return analyzeRowWindow(query, body)
}

// analyzeRowWindow reads SKIP and LIMIT after a WITH.
func analyzeRowWindow(query *Query, body parsing.IOC_ProjectionBodyContext) error {
	if skip := body.OC_Skip(); skip != nil {
		if err := analyzeRowCount(skip.OC_Expression(), "SKIP", &query.Skip, &query.SkipParameter); err != nil {
			return err
		}
	}
	if limit := body.OC_Limit(); limit != nil {
		if err := analyzeRowCount(limit.OC_Expression(), "LIMIT", &query.Limit, &query.LimitParameter); err != nil {
			return err
		}
	}
	return nil
}

// returned reads one RETURN item in terms of the names in scope.
func (w *withScope) returned(expression parsing.IOC_ExpressionContext) (*Projection, error) {
	if name, ok := bareVariable(expression); ok {
		entry, known := w.items[name]
		switch {
		case !known:
			return nil, w.notPassedOn(expression, name)
		case entry.node != "" && !w.query.matches(entry.node):
			return nil, unsupportedf(expression, "returning a whole node here",
				"return its properties, as in %s.property, or match it again after the WITH, as in WITH %s MATCH (%s)-[:R]->(x)",
				name, name, name)
		case entry.node != "":
			return &Projection{Value: GraphVariable{Name: entry.node, Pos: positionOf(expression)}, Alias: name, Pos: positionOf(expression)}, nil
		case entry.collected != nil:
			return nil, collectedListError(expression, name)
		}
		projection := *entry.projection
		projection.Alias = name
		return &projection, nil
	}
	if constant, ok := literalOrParameterAtom(expression); ok {
		return &Projection{Value: constant, Alias: sourceText(expression), Pos: constant.Pos}, nil
	}
	return w.projection(expression, "returning a constant", "a computed column must use a property or an aggregate")
}

// projection reads a value or a condition computed from the names in scope.
// constant and hint word the refusal of one that reads none of them.
func (w *withScope) projection(expression parsing.IOC_ExpressionContext, constant, hint string) (*Projection, error) {
	if _, err := valueChain(expression); err != nil {
		predicate, err := w.caseCondition(expression)
		if err != nil {
			return nil, err
		}
		return &Projection{
			Expression: ConditionValue{Predicate: predicate, Pos: positionOf(expression)},
			Alias:      sourceText(expression), Pos: positionOf(expression),
		}, nil
	}
	value, err := w.expression(expression)
	if err != nil {
		return nil, err
	}
	if len(expressionProperties(value)) == 0 && !containsAggregate(value) {
		return nil, unsupportedf(expression, constant, "%s", hint)
	}
	return valueProjection(value, sourceText(expression)), nil
}

func collectedListError(at antlr.ParserRuleContext, name string) error {
	return unsupportedf(at, "using a list a WITH collected",
		"test or return its size, as in size(%s); to return the list itself, collect in RETURN", name)
}

func (w *withScope) notPassedOn(at antlr.ParserRuleContext, name string) error {
	if w.matched {
		return unsupportedf(at, "this name", "%q is not a node of the MATCH pattern or a value a WITH named", name)
	}
	return unsupportedf(at, "a variable WITH did not pass on",
		"%q is not visible after the WITH; list it in the WITH to use it later", name)
}

// sortKey reads an ORDER BY item in terms of the names in scope: a column
// query returns, when it is given, a value a WITH named, or one computed from
// them.
func (w *withScope) sortKey(expression parsing.IOC_ExpressionContext, query *Query) (*SortKey, error) {
	if name, ok := bareVariable(expression); ok {
		if query != nil && returnsAlias(query, name) {
			return &SortKey{Alias: name, Pos: positionOf(expression)}, nil
		}
		entry, known := w.items[name]
		switch {
		case !known:
			return nil, w.notPassedOn(expression, name)
		case entry.node != "":
			return nil, unsupportedf(expression, "sorting by a whole node", "sort by one of its properties")
		case entry.collected != nil:
			return nil, collectedListError(expression, name)
		case entry.value() == nil:
			return nil, unsupportedf(expression, "sorting by "+name, "%q is not a property, a number or an aggregate", name)
		}
		return sortKeyOf(entry.value(), positionOf(expression)), nil
	}
	value, err := w.expression(expression)
	if err != nil {
		return nil, err
	}
	if len(expressionProperties(value)) == 0 && !containsAggregate(value) {
		return nil, unsupportedf(expression, "sorting by a constant", "sort by something that differs between rows")
	}
	return sortKeyOf(value, positionOf(expression)), nil
}

func sortKeyOf(value Expression, pos Position) *SortKey {
	switch value := value.(type) {
	case PropertyRef:
		return &SortKey{Property: &value, Pos: pos}
	case Aggregate:
		return &SortKey{Aggregate: &value, Pos: pos}
	default:
		return &SortKey{Expression: value, Pos: pos}
	}
}

// caseCondition reads a CASE condition after a WITH. A parameter null check is
// refused there, as in RETURN: only a WHERE decides one.
func (w *withScope) caseCondition(ctx parsing.IOC_ExpressionContext) (Predicate, error) {
	predicate, err := w.predicate(ctx)
	if err != nil {
		return nil, err
	}
	if err := refuseParameterNullChecks(predicate); err != nil {
		return nil, err
	}
	return predicate, nil
}

// predicate reads a condition in terms of the names in scope.
func (w *withScope) predicate(ctx parsing.IOC_ExpressionContext) (Predicate, error) {
	or := ctx.OC_OrExpression()
	operands := make([]Predicate, 0, len(or.AllOC_XorExpression()))
	for _, xor := range or.AllOC_XorExpression() {
		if len(xor.AllOC_AndExpression()) > 1 {
			return nil, unsupportedf(xor, "XOR", "write it with AND, OR and NOT")
		}
		and := xor.AllOC_AndExpression()[0]
		terms := make([]Predicate, 0, len(and.AllOC_NotExpression()))
		for _, not := range and.AllOC_NotExpression() {
			term, err := w.comparison(not.OC_ComparisonExpression())
			if err != nil {
				return nil, err
			}
			if len(not.AllNOT())%2 == 1 {
				term = Negation{Operand: term, Pos: positionOf(not)}
			}
			terms = append(terms, term)
		}
		operands = append(operands, combine("AND", terms, positionOf(and)))
	}
	return combine("OR", operands, positionOf(or)), nil
}

func (w *withScope) comparison(ctx parsing.IOC_ComparisonExpressionContext) (Predicate, error) {
	partials := ctx.AllOC_PartialComparisonExpression()
	left := ctx.OC_StringListNullPredicateExpression()
	if len(left.AllOC_StringPredicateExpression())+len(left.AllOC_ListPredicateExpression()) > 0 {
		if len(partials) > 0 {
			return nil, unsupportedf(ctx, "comparing a condition", "compare values")
		}
		return w.stringOrListPredicate(left)
	}
	nulls := left.AllOC_NullPredicateExpression()
	switch {
	case len(partials) == 0 && len(nulls) == 0:
		if inner, ok := parenthesizedExpression(left.OC_AddOrSubtractExpression()); ok {
			return w.predicate(inner)
		}
		return nil, unsupportedf(ctx, "a non-comparison predicate", "compare values, as in n > 10")
	case len(partials) == 0:
		value, err := w.value(left.OC_AddOrSubtractExpression())
		if err != nil {
			return nil, err
		}
		if parameter, ok := value.(ParameterRef); ok && parameter.Temporal == "" {
			return ParameterNullCheck{Parameter: parameter, Negated: nulls[0].NOT() != nil, Pos: positionOf(ctx)}, nil
		}
		property, ok := value.(PropertyRef)
		if !ok {
			return nil, unsupportedf(ctx, "IS NULL over an aggregate", "test a property, as in n.property IS NULL")
		}
		return NullCheck{Property: property, Negated: nulls[0].NOT() != nil, Pos: positionOf(ctx)}, nil
	case len(partials) > 1:
		return nil, unsupportedf(ctx, "chained comparisons", "write a < b AND b < c instead")
	case len(nulls) > 0:
		return nil, unsupportedf(ctx, "comparing a condition", "compare values")
	}
	right := partials[0].OC_StringListNullPredicateExpression()
	if len(right.AllOC_StringPredicateExpression())+len(right.AllOC_ListPredicateExpression())+
		len(right.AllOC_NullPredicateExpression()) > 0 {
		return nil, unsupportedf(ctx, "comparing a condition", "compare values")
	}
	leftValue, err := w.value(left.OC_AddOrSubtractExpression())
	if err != nil {
		return nil, err
	}
	rightValue, err := w.value(right.OC_AddOrSubtractExpression())
	if err != nil {
		return nil, err
	}
	operator := comparisonOperator(partials[0])
	if _, isProperty := leftValue.(PropertyRef); !isProperty {
		if _, rightIsProperty := rightValue.(PropertyRef); rightIsProperty {
			leftValue, rightValue, operator = rightValue, leftValue, mirroredOperators[operator]
		}
	}
	if literal, ok := rightValue.(Literal); ok && literal.Kind == LiteralNull {
		return nil, unsupportedf(ctx, "comparing against null", "write IS NULL or IS NOT NULL instead")
	}
	if property, ok := leftValue.(PropertyRef); ok {
		switch value := rightValue.(type) {
		case Literal:
			return Comparison{Left: property, Operator: operator, Right: Operand{Literal: &value}, Pos: positionOf(ctx)}, nil
		case ParameterRef:
			return Comparison{Left: property, Operator: operator, Right: Operand{Parameter: &value}, Pos: positionOf(ctx)}, nil
		case PropertyRef:
			return PropertyComparison{Left: property, Operator: operator, Right: value, Pos: positionOf(ctx)}, nil
		}
	}
	if len(expressionProperties(leftValue))+len(expressionProperties(rightValue)) == 0 &&
		!containsAggregate(leftValue) && !containsAggregate(rightValue) {
		return nil, unsupportedf(ctx, "a condition over constants",
			"a condition has to read a property or an aggregate to say anything about the rows")
	}
	return ExpressionComparison{Left: leftValue, Operator: operator, Right: rightValue, Pos: positionOf(ctx)}, nil
}

// stringOrListPredicate reads STARTS WITH, ENDS WITH, CONTAINS or IN over what
// the WITH passed on.
func (w *withScope) stringOrListPredicate(ctx parsing.IOC_StringListNullPredicateExpressionContext) (Predicate, error) {
	matches, lists := ctx.AllOC_StringPredicateExpression(), ctx.AllOC_ListPredicateExpression()
	if len(matches)+len(lists)+len(ctx.AllOC_NullPredicateExpression()) > 1 {
		return nil, unsupportedf(ctx, "combining string predicates, IN and IS NULL in one term",
			"write them as separate terms joined by AND")
	}
	subject, err := w.value(ctx.OC_AddOrSubtractExpression())
	if err != nil {
		return nil, err
	}
	property, isProperty := subject.(PropertyRef)
	if !isProperty && len(expressionProperties(subject)) == 0 && !containsAggregate(subject) {
		return nil, unsupportedf(ctx, "a condition over constants",
			"a condition has to read a property or an aggregate to say anything about the rows")
	}

	if len(matches) == 1 {
		operator := stringMatchOperator(matches[0])
		function, isFunction := subject.(ScalarFunction)
		if !isProperty && (!isFunction || !stringFunctions[function.Name]) {
			return nil, unsupportedf(ctx, "this predicate",
				"%s applies to a property the WITH passed on, or to toUpper, toLower or toString of a value", operator)
		}
		value, err := analyzeMatchedString(matches[0], operator)
		if err != nil {
			return nil, err
		}
		if isProperty {
			return StringMatch{Property: property, Operator: operator, Value: value, Pos: positionOf(ctx)}, nil
		}
		return ExpressionStringMatch{Left: function, Operator: operator, Value: value, Pos: positionOf(ctx)}, nil
	}

	values, listParameter, err := analyzeListOperands(lists[0].OC_AddOrSubtractExpression())
	if err != nil {
		return nil, err
	}
	if isProperty {
		return Membership{Property: property, Values: values, ListParameter: listParameter, Pos: positionOf(ctx)}, nil
	}
	if listParameter != nil {
		return nil, listParameterError(lists[0])
	}
	return equalsAny(subject, values, positionOf(ctx)), nil
}

func listParameterError(at antlr.ParserRuleContext) error {
	return unsupportedf(at, "a list parameter against a computed value",
		"write the values as a list, as in n IN [1, 2] or n IN [$a, $b]")
}

// equalsAny is an IN over an aggregate or a computed value. It has no column
// to test a list against, so it is compared with each value.
func equalsAny(subject Expression, values []Operand, pos Position) Predicate {
	if len(values) == 0 {
		return NeverMatches{Pos: pos}
	}
	equals := make([]Predicate, 0, len(values))
	for _, value := range values {
		var right Expression
		if value.Parameter != nil {
			right = *value.Parameter
		} else {
			right = *value.Literal
		}
		equals = append(equals, ExpressionComparison{Left: subject, Operator: "=", Right: right, Pos: pos})
	}
	return combine("OR", equals, pos)
}

// value reads one side of a comparison in a WITH's WHERE.
func (w *withScope) value(ctx parsing.IOC_AddOrSubtractExpressionContext) (Expression, error) {
	return readSum(ctx, w.term)
}

// expression reads a value computed from what a WITH passed on.
func (w *withScope) expression(ctx parsing.IOC_ExpressionContext) (Expression, error) {
	sum, err := valueChain(ctx)
	if err != nil {
		return nil, err
	}
	return readSum(sum, w.term)
}

// term reads one term of a value in terms of the names in scope: a value a WITH
// named, a property of a node, an aggregate over either, the size of a list a
// WITH collected, a literal or a parameter.
func (w *withScope) term(ctx parsing.IOC_PropertyOrLabelsExpressionContext, atom parsing.IOC_AtomContext,
	lookups []parsing.IOC_PropertyLookupContext) (Expression, error) {

	if value, ok, err := analyzeDateAtom(ctx, atom, lookups, w.readers()); ok || err != nil {
		return value, err
	}
	if variable := atom.OC_Variable(); variable != nil {
		name := identifier(variable.GetText())
		entry, known := w.items[name]
		switch {
		case !known:
			return nil, w.notPassedOn(ctx, name)
		case len(lookups) == 1 && entry.node != "":
			property := identifier(lookups[0].OC_PropertyKeyName().GetText())
			return w.query.nodeProperty(entry.node, property, positionOf(ctx)), nil
		case len(lookups) == 1 && entry.value() != nil && datePart(lookups[0]) != "":
			return ScalarFunction{Name: datePart(lookups[0]), Arguments: []Expression{entry.value()}, Pos: positionOf(ctx)}, nil
		case len(lookups) > 0:
			return nil, unsupportedf(ctx, "a property of a value", "%q is a value the WITH named, not a node", name)
		case entry.node != "":
			return nil, unsupportedf(ctx, "comparing a whole node", "compare one of its properties")
		case entry.collected != nil:
			return nil, collectedListError(ctx, name)
		case entry.condition:
			return nil, unsupportedf(ctx, "comparing a condition", "test the condition itself in WHERE")
		case entry.value() == nil:
			return nil, unsupportedf(ctx, "computing with "+name, "%q is not a property, a number or an aggregate", name)
		}
		return entry.value(), nil
	}
	if len(lookups) == 0 {
		if parenthesized := atom.OC_ParenthesizedExpression(); parenthesized != nil {
			return w.expression(parenthesized.OC_Expression())
		}
		if caseOrCoalesce(atom) {
			// CASE after a WITH reads the WITH's names in its conditions as
			// well, so CASE WHEN n > 10 THEN ... can test an aggregate.
			return analyzeCaseOrCoalesce(atom, w.readers())
		}
		if invocation := atom.OC_FunctionInvocation(); invocation != nil &&
			strings.EqualFold(identifier(invocation.OC_FunctionName().GetText()), "size") {
			return w.size(invocation)
		}
		if aggregate, ok, err := readAggregateAtom(atom, w.aggregateArgument); ok || err != nil {
			if err != nil {
				return nil, err
			}
			return *aggregate, nil
		}
	}
	operand, err := analyzeAtomOperand(ctx, lookups)
	if err != nil {
		return nil, err
	}
	switch {
	case operand.literal != nil:
		return *operand.literal, nil
	case operand.parameter != nil:
		return *operand.parameter, nil
	default:
		return nil, unsupportedf(ctx, "this value after WITH",
			"use a name the WITH passed on, a literal or a parameter")
	}
}

func (w *withScope) readers() caseReaders {
	return caseReaders{value: w.expression, condition: w.caseCondition}
}

// aggregateArgument reads what an aggregate is over: a node, by its name in the
// query, or a value.
func (w *withScope) aggregateArgument(ctx parsing.IOC_ExpressionContext) (string, Expression, error) {
	if name, ok := bareVariable(ctx); ok {
		if entry := w.items[name]; entry.node != "" {
			w.query.identify(entry.node)
			return entry.node, nil, nil
		}
	}
	value, err := w.expression(ctx)
	return "", value, err
}

// size reads size(list) over a list a WITH collected, which is the count of
// what it collected.
func (w *withScope) size(invocation parsing.IOC_FunctionInvocationContext) (Expression, error) {
	if arguments := invocation.AllOC_Expression(); len(arguments) == 1 {
		if name, ok := bareVariable(arguments[0]); ok {
			entry, passed := w.items[name]
			if !passed {
				return nil, w.notPassedOn(arguments[0], name)
			}
			if entry.collected != nil {
				return entry.collected, nil
			}
		}
	}
	return nil, unsupportedf(invocation, "this size()",
		"size() takes a list a WITH collected, as in WITH collect(DISTINCT n.code) AS codes ... size(codes)")
}

// predicateAggregates reports whether a condition tests an aggregate, which
// only a group can answer.
func predicateAggregates(predicate Predicate) bool {
	switch node := predicate.(type) {
	case ExpressionComparison:
		return containsAggregate(node.Left) || containsAggregate(node.Right)
	case ExpressionStringMatch:
		return containsAggregate(node.Left)
	case Negation:
		return predicateAggregates(node.Operand)
	case LogicalOperator:
		for _, operand := range node.Operands {
			if predicateAggregates(operand) {
				return true
			}
		}
	}
	return false
}

// conjunctsOf splits a condition at its top-level ANDs.
func conjunctsOf(predicate Predicate) []Predicate {
	switch node := predicate.(type) {
	case nil:
		return nil
	case LogicalOperator:
		if node.Operator == "AND" {
			return node.Operands
		}
	}
	return []Predicate{predicate}
}

// literalOrParameterAtom reads a literal or a parameter written on its own as
// a graph constant, as in RETURN 'USES' AS relationType.
func literalOrParameterAtom(expression parsing.IOC_ExpressionContext) (GraphConstant, bool) {
	term, single := singleExpressionAtom(expression)
	if !single || len(term.propertyLookups) > 0 || (term.atom.OC_Literal() == nil && term.atom.OC_Parameter() == nil) ||
		(term.atom.OC_Literal() != nil && (term.atom.OC_Literal().OC_MapLiteral() != nil || term.atom.OC_Literal().OC_ListLiteral() != nil)) {
		return GraphConstant{}, false
	}
	constant, err := analyzeGraphConstant(expression)
	return constant, err == nil
}
