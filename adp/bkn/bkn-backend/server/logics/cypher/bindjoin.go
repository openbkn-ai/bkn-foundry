// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

// The bind-join executor runs a compiled plan without SQL. It reads one table
// at a time through vega-backend's resource data API: the first table with the
// conditions the data source can evaluate, then each neighbour with its join
// keys restricted to the values already found (`key in (...)`, in batches),
// joining the rows in memory. It needs nothing the data API does not offer,
// reads tables in different catalogs as easily as in one, and pages through a
// table with a cursor rather than stopping at a row cap.
//
// What it reads is bounded by maxRows across every table. A query that would
// read more fails as a whole rather than answering from part of the data.

// dataReader reads one page of a resource through the data API.
type dataReader func(ctx context.Context, resourceID string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error)

// bindJoinLimits bounds one execution.
type bindJoinLimits struct {
	// batchSize is how many join keys one read carries in its `in` filter.
	batchSize int
	// pageSize is how many rows one cursor page asks for.
	pageSize int
	// maxRows bounds both the rows read from every table together and the
	// matched combinations held in memory.
	maxRows int
	// workers is how many batch reads run at once.
	workers int
}

var defaultBindJoinLimits = bindJoinLimits{batchSize: 500, pageSize: 5000, maxRows: 100000, workers: 4}

// cursorKeepAliveSec is the shortest cursor lifetime vega-backend accepts. A
// read follows its cursor straight through, so it never needs more.
const cursorKeepAliveSec = 60

// ReadBudgetError is a query that would read more rows than one execution may.
type ReadBudgetError struct {
	Limit int
	// ObjectType names the table whose rows went past the limit, or is empty
	// when the matched combinations did, or the backing resource of an
	// indirect relation.
	ObjectType string
}

func (e *ReadBudgetError) Error() string {
	if e.ObjectType != "" {
		return fmt.Sprintf("the query reads more than %d rows, passing it while reading %q; narrow it with conditions on that object type",
			e.Limit, e.ObjectType)
	}
	return fmt.Sprintf("the query reads more than %d rows; narrow it with conditions on the nodes it matches", e.Limit)
}

// ReadRejectedError is the data source refusing, as a bad request, a read that
// carried no condition: the first page of an unconditioned table, or any
// continuation page. Nothing the statement wrote reached the data source, so
// the refusal is the resource's, not the statement's. ObjectType is empty for
// the backing resource of an indirect relation.
type ReadRejectedError struct {
	ObjectType string
	err        error
}

func (e *ReadRejectedError) Error() string {
	if e.ObjectType == "" {
		return fmt.Sprintf("the data source rejected an unconditioned read: %v", e.err)
	}
	return fmt.Sprintf("the data source rejected an unconditioned read of object type %q: %v", e.ObjectType, e.err)
}

func (e *ReadRejectedError) Unwrap() error { return e.err }

// PagingRejectedError is an HTTP API resource refusing the page size it was
// read with: a page larger than its paging rule allows, or any page size when
// it has none. The executor chose that size, not the statement, so neither its
// conditions nor its sort are at fault, even when the page carried them; the
// resource's paging settings, or the executor's knowledge of them, are.
type PagingRejectedError struct {
	ObjectType string
	err        error
}

func (e *PagingRejectedError) Error() string {
	return fmt.Sprintf("the data source rejected the page size a read of object type %q asked for: %v", e.ObjectType, e.err)
}

func (e *PagingRejectedError) Unwrap() error { return e.err }

// SortedReadRejectedError is the data source refusing, as a bad request, the
// one page of a single-table window, which carries the query's ORDER BY as its
// sort. The sort, or the condition that went with it, is the statement's to
// change; Conditioned says whether a condition went with it.
type SortedReadRejectedError struct {
	Conditioned bool
	err         error
}

func (e *SortedReadRejectedError) Error() string {
	return fmt.Sprintf("the data source rejected a read sorted by the query's ORDER BY: %v", e.err)
}

func (e *SortedReadRejectedError) Unwrap() error { return e.err }

// residual is a condition the executor evaluates itself, as soon as every
// table it reads is bound.
type residual struct {
	predicate PlanPredicate
	tables    []int
	applied   bool
}

type bindJoinExecutor struct {
	plan        *Plan
	schema      *Schema
	read        dataReader
	closeCursor cursorCloser
	limits      bindJoinLimits
	dates       *dateEvaluation

	// fields lists, per table, the columns read from it.
	fields [][]string
	// primaryKeys lists, per table, the columns that identify a row.
	primaryKeys [][]string
	// filters holds, per table, the conditions the data source evaluates.
	filters [][]pushedFilter
	// residuals are the conditions evaluated here.
	residuals []*residual
	// joinResiduals are an optional join's conditions that read beyond the
	// table it attaches, keyed by join.
	joinResiduals map[int][]PlanPredicate
	// nothing is set when a condition can never hold, so no row can match.
	nothing bool
	// window, when set, reads the single table of the plan as one sorted,
	// limited page: the data source applies ORDER BY, SKIP and LIMIT, as the
	// SQL path's statement does, so nothing past the page is read. Over an
	// HTTP API it may follow its cursor instead; see apiWindow.
	window *readWindow

	rowsRead atomic.Int64
}

func newBindJoinExecutor(plan *Plan, schema *Schema, read dataReader, closeCursor cursorCloser,
	limits bindJoinLimits) (*bindJoinExecutor, error) {
	e := &bindJoinExecutor{
		plan:          plan,
		schema:        schema,
		read:          read,
		closeCursor:   closeCursor,
		limits:        limits,
		dates:         newDateEvaluation(plan, schema),
		fields:        make([][]string, len(plan.Tables)),
		primaryKeys:   make([][]string, len(plan.Tables)),
		filters:       make([][]pushedFilter, len(plan.Tables)),
		joinResiduals: map[int][]PlanPredicate{},
	}
	if err := e.prepare(); err != nil {
		return nil, err
	}
	return e, nil
}

// prepare splits the conditions between the data source and the executor and
// works out which columns each table has to be read with.
func (e *bindJoinExecutor) prepare() error {
	needed := make([]map[string]bool, len(e.plan.Tables))
	for i := range needed {
		needed[i] = map[string]bool{}
	}
	need := func(table int, column string) {
		if table >= 0 && table < len(needed) && column != "" {
			needed[table][column] = true
		}
	}

	for i, table := range e.plan.Tables {
		if table.Backing {
			// A backing resource is no object: it has no primary key, and
			// what it is read with is its join keys.
			continue
		}
		objectType := e.schema.objectTypesByID[table.ObjectTypeID]
		if objectType == nil {
			return fmt.Errorf("plan table %d has unknown object type %q", i, table.ObjectTypeID)
		}
		for _, key := range objectType.PrimaryKeys {
			column, err := e.schema.Column(objectType, key)
			if err != nil {
				return err
			}
			e.primaryKeys[i] = append(e.primaryKeys[i], column)
			need(i, column)
		}
	}

	for table, source := range e.plan.Tables {
		if source.PermissionFilter == nil {
			continue
		}
		pushed, ok := pushFilter(source.PermissionFilter, e.dates)
		if !ok {
			return fmt.Errorf("relation membership cannot be pushed to the resource query")
		}
		if err := e.checkFilterable([]int{table}, source.PermissionFilter); err != nil {
			return err
		}
		e.filters[table] = append(e.filters[table], pushed)
	}
	terms := conjuncts(e.plan.Where)
	for _, join := range e.plan.Joins {
		for _, reading := range join.Readings {
			for _, key := range reading {
				need(join.Left, key.LeftColumn)
				need(join.Right, key.RightColumn)
			}
		}
		if !join.Optional {
			// On an inner join a condition in ON and one in WHERE keep the same
			// rows, so they are handled together.
			for _, condition := range join.Conditions {
				terms = append(terms, conjuncts(condition)...)
			}
		}
	}

	for _, term := range terms {
		tables := predicateTables(term)
		walkPredicateColumns(term, need)
		if err := e.checkFilterable(tables, term); err != nil {
			return err
		}
		if len(tables) == 1 && !e.plan.Tables[tables[0]].Optional {
			if pushed, ok := pushFilter(term, e.dates); ok {
				pushed.term = term
				e.filters[tables[0]] = append(e.filters[tables[0]], pushed)
				continue
			}
		}
		if len(tables) == 0 {
			if pushed, ok := pushFilter(term, e.dates); ok && pushed.constant != nil {
				if !*pushed.constant {
					e.nothing = true
				}
				continue
			}
		}
		e.residuals = append(e.residuals, &residual{predicate: term, tables: tables})
	}

	for index, join := range e.plan.Joins {
		if !join.Optional {
			continue
		}
		for _, condition := range join.Conditions {
			for _, term := range conjuncts(condition) {
				tables := predicateTables(term)
				walkPredicateColumns(term, need)
				// A condition on the anchor alone is refused too, though it
				// narrows no read: one rule for every condition the caller
				// writes is one the caller can follow.
				if err := e.checkFilterable(tables, term); err != nil {
					return err
				}
				// A condition on the attached table alone narrows the rows it
				// can attach, which is exactly what reading it filtered does.
				if len(tables) == 1 && tables[0] == join.OptionalTable {
					if pushed, ok := pushFilter(term, e.dates); ok {
						pushed.term = term
						e.filters[join.OptionalTable] = append(e.filters[join.OptionalTable], pushed)
						continue
					}
				}
				e.joinResiduals[index] = append(e.joinResiduals[index], term)
			}
		}
	}

	// A required table whose own conditions can never hold leaves nothing to
	// match, so nothing is read at all.
	for i, table := range e.plan.Tables {
		if _, possible := andFilters(e.filters[i]); !possible && !table.Optional {
			e.nothing = true
		}
	}

	for _, column := range e.plan.Select {
		walkColumnColumns(column, need)
	}
	for _, column := range e.plan.GroupBy {
		walkColumnColumns(column, need)
	}
	if e.plan.Having != nil {
		walkPredicateColumns(e.plan.Having, need)
	}
	for _, order := range e.plan.OrderBy {
		switch {
		case order.Expression != nil:
			walkExpressionColumns(order.Expression, need)
		case order.Aggregate != nil:
			walkExpressionColumns(*order.Aggregate, need)
		case order.Alias == "":
			need(order.Table, order.Column)
		}
	}

	for i := range needed {
		fields := make([]string, 0, len(needed[i]))
		for column := range needed[i] {
			fields = append(fields, column)
		}
		sort.Strings(fields)
		e.fields[i] = fields
	}
	return nil
}

func walkColumnColumns(column PlanColumn, visit func(table int, column string)) {
	switch {
	case column.Graph != nil:
		walkGraphColumns(column.Graph, visit)
	case column.Expression != nil:
		walkExpressionColumns(column.Expression, visit)
	case column.Aggregate != nil:
		walkExpressionColumns(*column.Aggregate, visit)
	default:
		visit(column.Table, column.Column)
	}
}

// run matches the pattern and returns the rows it matched, before any
// projection.
func (e *bindJoinExecutor) run(ctx context.Context) ([]binding, error) {
	if e.nothing {
		return nil, nil
	}

	bound := make([]bool, len(e.plan.Tables))
	usedJoin := make([]bool, len(e.plan.Joins))

	start := e.startTable()
	if start < 0 {
		return nil, fmt.Errorf("the plan has no table to start from")
	}
	rows, err := e.readRows(ctx, start, nil)
	if err != nil {
		return nil, err
	}
	bindings := make([]binding, 0, len(rows))
	for _, row := range rows {
		b := make(binding, len(e.plan.Tables))
		b[start] = row
		bindings = append(bindings, b)
	}
	bound[start] = true
	if bindings, err = e.applyResiduals(bindings, bound); err != nil {
		return nil, err
	}

	for {
		// Nothing left to extend: every further read could only be wasted,
		// and could fail the budget for a query whose answer is empty.
		if len(bindings) == 0 {
			return nil, nil
		}
		index, next := e.nextJoin(bound, usedJoin)
		if index < 0 {
			next = e.unboundRequiredTable(bound)
			if next < 0 {
				break
			}
			// Nothing joins the next table to what is bound: the pattern has
			// two parts, which match as a cross product.
			if bindings, err = e.crossJoin(ctx, bindings, next); err != nil {
				return nil, err
			}
		} else {
			usedJoin[index] = true
			if next < 0 {
				// Both ends are bound already: a cycle in the pattern, or a
				// relationship from a node to itself. The join is a condition.
				bindings = e.keepJoined(bindings, e.plan.Joins[index])
			} else if bindings, err = e.hop(ctx, bindings, index, next); err != nil {
				return nil, err
			}
		}
		if next >= 0 {
			bound[next] = true
		}
		if bindings, err = e.applyResiduals(bindings, bound); err != nil {
			return nil, err
		}
	}

	// OPTIONAL MATCH attaches in the order the query wrote it, so whatever an
	// optional table hangs off is bound before it.
	for index, join := range e.plan.Joins {
		if !join.Optional || usedJoin[index] {
			continue
		}
		if len(bindings) == 0 {
			return nil, nil
		}
		table := join.OptionalTable
		if bound[table] {
			return nil, fmt.Errorf("optional join %d attaches table %d, which is already bound", index, table)
		}
		usedJoin[index] = true
		if bindings, err = e.hop(ctx, bindings, index, table); err != nil {
			return nil, err
		}
		bound[table] = true
		if bindings, err = e.applyResiduals(bindings, bound); err != nil {
			return nil, err
		}
	}
	for index, used := range usedJoin {
		if !used {
			return nil, fmt.Errorf("join %d attaches no table", index)
		}
	}
	return bindings, nil
}

// startTable picks the required table the data source can narrow the most,
// judged by the conditions pushed to it: an equality or IN first, then any
// condition, then the first table.
func (e *bindJoinExecutor) startTable() int {
	best, bestScore := -1, -1
	for i, table := range e.plan.Tables {
		if table.Optional {
			continue
		}
		if score := e.selectivity(i); score > bestScore {
			best, bestScore = i, score
		}
	}
	return best
}

func (e *bindJoinExecutor) selectivity(table int) int {
	score := 0
	for _, filter := range e.filters[table] {
		if filter.condition == nil {
			continue
		}
		score = max(score, 1)
		switch filter.condition["operation"] {
		case "==", "in":
			score = 2
		}
	}
	return score
}

// nextJoin finds an unused inner join with at least one end bound. It returns
// the table it attaches, or -1 when both ends are bound. A join whose new table
// carries conditions goes first, so the bindings shrink as early as they can.
func (e *bindJoinExecutor) nextJoin(bound, used []bool) (int, int) {
	bestJoin, bestTable, bestScore := -1, -1, -2
	for index, join := range e.plan.Joins {
		if used[index] || join.Optional {
			continue
		}
		left, right := bound[join.Left], bound[join.Right]
		switch {
		case left && right:
			return index, -1
		case left || right:
			next := join.Right
			if right {
				next = join.Left
			}
			if score := e.selectivity(next); score > bestScore {
				bestJoin, bestTable, bestScore = index, next, score
			}
		}
	}
	return bestJoin, bestTable
}

func (e *bindJoinExecutor) unboundRequiredTable(bound []bool) int {
	for i, table := range e.plan.Tables {
		if !table.Optional && !bound[i] {
			return i
		}
	}
	return -1
}

// readTable reads every row of a table that passes condition, or as many as
// window takes when it is set.
func (e *bindJoinExecutor) readTable(ctx context.Context, table int, condition map[string]any,
	window *readWindow) ([]map[string]any, error) {
	// vega-backend pages a table by re-running it with an offset, so the sort
	// has to be total or a page boundary can repeat or skip rows. A primary key
	// is; without one, every column read is the closest there is. An HTTP API
	// pages in its own order and ignores a sort, so it is sent none.
	var sortParams []*interfaces.SortParams
	if _, isAPI := e.apiSource(table); !isAPI {
		sortFields := e.primaryKeys[table]
		if len(sortFields) == 0 {
			sortFields = e.fields[table]
		}
		sortParams = make([]*interfaces.SortParams, 0, len(sortFields))
		for _, field := range sortFields {
			sortParams = append(sortParams, &interfaces.SortParams{Field: field, Direction: "asc"})
		}
	}
	paging := interfaces.ResourceDataPagingRequest{
		Mode: "cursor", Limit: e.pageLimit(table), KeepAliveSec: cursorKeepAliveSec,
	}
	if window != nil && !window.follow {
		sortParams = window.sort
		paging = interfaces.ResourceDataPagingRequest{Mode: interfaces.VEGA_PAGING_MODE_SINGLE, Limit: window.limit}
	}
	// The SQL path reads the data source itself, so this does too: a local
	// index may lag it, and may compare and match strings differently.
	ignoreLocalIndex := true
	params := &interfaces.ResourceDataQueryParams{
		FilterCondition:  condition,
		OutputFields:     e.fields[table],
		Sort:             sortParams,
		IgnoreLocalIndex: &ignoreLocalIndex,
		Paging:           paging,
	}

	// The statement reaches the data source as a condition, or as the sort
	// of a window's one page; a refused read that carries neither is the
	// read's own, not the statement's.
	statementSorted := window != nil && len(e.plan.OrderBy) > 0
	// follow reads the cursor's pages, all of them or a window's worth; a
	// window read as one page stops after it.
	follow := window == nil || window.follow
	first := true

	var rows []map[string]any
	resourceID := e.plan.Tables[table].ResourceID
	// open is the cursor to pages not read yet. However the read stops before
	// its last page (enough rows, the read budget, a failure, a cancellation),
	// the cursor is released rather than left open until it expires.
	var open string
	defer func() {
		if open != "" {
			e.releaseCursor(ctx, open)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		response, err := e.read(ctx, resourceID, params)
		if err != nil && first && pagingRejected(err) && e.mayReadAgain(params) {
			e.logPagingRejected(table, params.Paging, err, true)
			params = pageSizeLeftToTheSource(params)
			follow = true
			response, err = e.read(ctx, resourceID, params)
		}
		first = false
		if err != nil {
			if pagingRejected(err) {
				e.logPagingRejected(table, params.Paging, err, false)
				return nil, &PagingRejectedError{ObjectType: e.objectTypeName(table), err: err}
			}
			if statementSorted && conditionRejected(err) {
				return nil, &SortedReadRejectedError{Conditioned: params.FilterCondition != nil, err: err}
			}
			if params.FilterCondition == nil && conditionRejected(err) {
				return nil, &ReadRejectedError{ObjectType: e.objectTypeName(table), err: err}
			}
			return nil, err
		}
		// The page read took the cursor it continued; the one it returns, if
		// any, is the cursor now open.
		open = ""
		if response.Paging != nil && response.Paging.NextCursor != nil {
			open = *response.Paging.NextCursor
		}
		if e.rowsRead.Add(int64(len(response.Entries))) > int64(e.limits.maxRows) {
			return nil, &ReadBudgetError{Limit: e.limits.maxRows, ObjectType: e.objectTypeName(table)}
		}
		rows = append(rows, response.Entries...)
		if !follow || len(response.Entries) == 0 || open == "" {
			return rows, nil
		}
		if window != nil && len(rows) >= window.limit {
			return rows, nil
		}
		// A continuation carries the cursor alone; vega-backend refuses
		// anything else beside it.
		params = &interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{Cursor: open},
		}
	}
}

// joinSide is one reading of a join from the bound table's point of view: the
// columns the bound rows supply and the columns of the new table they meet.
type joinSide struct {
	bound []string
	next  []string
	// numeric marks the key pairs that compare as numbers: a string on one
	// side against a number on the other, which SQL compares by converting
	// the string. Pairs of the same kind compare exactly, as SQL does.
	numeric []bool
}

// settleKeyKinds decides, for each key pair of each side, whether it compares
// as numbers, from the kinds of value the two sides actually hold.
func settleKeyKinds(sides []joinSide, boundRows, nextRows func(yield func(map[string]any) bool)) {
	for s := range sides {
		sides[s].numeric = make([]bool, len(sides[s].bound))
		for i := range sides[s].bound {
			boundKind := firstKind(boundRows, sides[s].bound[i])
			nextKind := firstKind(nextRows, sides[s].next[i])
			sides[s].numeric[i] = boundKind != "" && nextKind != "" && boundKind != nextKind
		}
	}
}

// firstKind is "string" or "number" for the first non-null value of a column.
func firstKind(rows func(yield func(map[string]any) bool), column string) string {
	kind := ""
	rows(func(row map[string]any) bool {
		switch row[column].(type) {
		case nil:
			return true
		case string:
			kind = "string"
		default:
			kind = "number"
		}
		return false
	})
	return kind
}

func rowsOf(rows []map[string]any) func(yield func(map[string]any) bool) {
	return func(yield func(map[string]any) bool) {
		for _, row := range rows {
			if row != nil && !yield(row) {
				return
			}
		}
	}
}

func tableRowsOf(bindings []binding, table int) func(yield func(map[string]any) bool) {
	return func(yield func(map[string]any) bool) {
		for _, b := range bindings {
			if b[table] != nil && !yield(b[table]) {
				return
			}
		}
	}
}

func (e *bindJoinExecutor) joinSides(join PlanJoin, boundTable int) []joinSide {
	sides := make([]joinSide, 0, len(join.Readings))
	for _, reading := range join.Readings {
		side := joinSide{}
		for _, key := range reading {
			if join.Left == boundTable {
				side.bound = append(side.bound, key.LeftColumn)
				side.next = append(side.next, key.RightColumn)
			} else {
				side.bound = append(side.bound, key.RightColumn)
				side.next = append(side.next, key.LeftColumn)
			}
		}
		sides = append(sides, side)
	}
	return sides
}

// hop attaches table next to every binding through join index, reading only
// the rows whose keys the bindings hold.
func (e *bindJoinExecutor) hop(ctx context.Context, bindings []binding, index, next int) ([]binding, error) {
	join := e.plan.Joins[index]
	boundTable := join.Left
	if boundTable == next {
		boundTable = join.Right
	}
	sides := e.joinSides(join, boundTable)
	if len(sides) > 1 && len(e.primaryKeys[next]) == 0 {
		return nil, fmt.Errorf("object type %q has no primary key, so an undirected relationship to it cannot be matched",
			e.plan.Tables[next].ObjectTypeID)
	}

	rows, err := e.readKeyed(ctx, bindings, boundTable, next, sides)
	if err != nil {
		return nil, err
	}
	settleKeyKinds(sides, tableRowsOf(bindings, boundTable), rowsOf(rows))

	indexes := make([]map[string][]int, len(sides))
	for s, side := range sides {
		indexes[s] = map[string][]int{}
		for r, row := range rows {
			if key, ok := tupleKeyAs(row, side.next, side.numeric); ok {
				indexes[s][key] = append(indexes[s][key], r)
			}
		}
	}

	optional := join.Optional && join.OptionalTable == next
	conditions := e.joinResiduals[index]
	joined := make([]binding, 0, len(bindings))
	for _, b := range bindings {
		matched := false
		if b[boundTable] != nil {
			for _, r := range matchingRows(b[boundTable], sides, indexes) {
				candidate := extend(b, next, rows[r])
				if len(conditions) > 0 {
					keep, err := e.allHold(conditions, candidate)
					if err != nil {
						return nil, err
					}
					if !keep {
						continue
					}
				}
				matched = true
				joined = append(joined, candidate)
				if len(joined) > e.limits.maxRows {
					return nil, &ReadBudgetError{Limit: e.limits.maxRows}
				}
			}
		}
		if optional && !matched {
			joined = append(joined, extend(b, next, nil))
		}
	}
	return joined, nil
}

// matchingRows lists the rows of the new table a bound row joins to. With more
// than one reading -- an undirected relationship -- a row that matches several
// readings is listed once, as an OR in the join condition would.
func matchingRows(row map[string]any, sides []joinSide, indexes []map[string][]int) []int {
	if len(sides) == 1 {
		key, ok := tupleKeyAs(row, sides[0].bound, sides[0].numeric)
		if !ok {
			return nil
		}
		return indexes[0][key]
	}
	seen := map[int]bool{}
	var matches []int
	for s, side := range sides {
		key, ok := tupleKeyAs(row, side.bound, side.numeric)
		if !ok {
			continue
		}
		for _, r := range indexes[s][key] {
			if !seen[r] {
				seen[r] = true
				matches = append(matches, r)
			}
		}
	}
	sort.Ints(matches)
	return matches
}

// readKeyed reads the rows of table next whose join keys appear among the
// bindings, in batches of keys run workers at a time. A row read by
// more than one batch -- possible with a composite key or an undirected
// relationship -- is kept once, by primary key. A table whose resource cannot
// filter on a key column is read whole instead, but for its own conditions;
// hop matches its rows to the bindings either way.
func (e *bindJoinExecutor) readKeyed(ctx context.Context, bindings []binding, boundTable, next int,
	sides []joinSide) ([]map[string]any, error) {
	var keys []joinKeys
	for _, side := range sides {
		seen := map[string]bool{}
		var tuples [][]any
		for _, b := range bindings {
			row := b[boundTable]
			if row == nil {
				continue
			}
			values, ok := tupleValues(row, side.bound)
			if !ok {
				continue
			}
			key := canonicalTuple(values)
			if !seen[key] {
				seen[key] = true
				tuples = append(tuples, values)
			}
		}
		if len(tuples) > 0 {
			keys = append(keys, joinKeys{columns: side.next, tuples: tuples})
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	if e.keyUnfilterable(next, sides) {
		return e.readRows(ctx, next, nil)
	}
	return e.readRows(ctx, next, keys)
}

// joinKeys are the values one reading of a join looks a table up by.
type joinKeys struct {
	columns []string
	tuples  [][]any
}

// conditions restricts reads to the keys, size of them to a read.
func (k joinKeys) conditions(size int) ([]map[string]any, error) {
	var conditions []map[string]any
	for tuples := range slices.Chunk(k.tuples, size) {
		condition, err := keyInCondition(k.columns, tuples)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, condition)
	}
	return conditions, nil
}

// readRows reads the rows of a table that pass its pushed conditions and, when
// keys are given, carry one of them. An HTTP API resource takes far fewer
// values in one condition than a database, so it is read in smaller parts; so
// is a resource that may be one and refused the read.
func (e *bindJoinExecutor) readRows(ctx context.Context, table int, keys []joinKeys) ([]map[string]any, error) {
	pushed, possible := andFilters(e.filters[table])
	if !possible {
		return nil, nil
	}
	if _, isAPI := e.apiSource(table); isAPI {
		return e.readInParts(ctx, table, keys)
	}
	rows, err := e.readBatches(ctx, table, pushed, keys)
	if err != nil && e.sourceUnknown(table) && filterRefused(err) {
		return e.readInParts(ctx, table, keys)
	}
	return rows, err
}

// readBatches reads a table with batchSize keys to a read.
func (e *bindJoinExecutor) readBatches(ctx context.Context, table int, pushed map[string]any,
	keys []joinKeys) ([]map[string]any, error) {
	if len(keys) == 0 {
		return e.readTable(ctx, table, pushed, e.window)
	}
	var conditions []map[string]any
	for _, k := range keys {
		batches, err := k.conditions(e.limits.batchSize)
		if err != nil {
			return nil, err
		}
		for _, batch := range batches {
			conditions = append(conditions, bothConditions(pushed, batch))
		}
	}
	results, err := e.readAll(ctx, table, conditions, e.window)
	if err != nil {
		return nil, err
	}
	if len(results) == 1 {
		return results[0], nil
	}
	var rows []map[string]any
	primaryKeys := e.primaryKeys[table]
	seen := map[string]bool{}
	for _, part := range results {
		for _, row := range part {
			if len(primaryKeys) > 0 {
				identity, ok := tupleKey(row, primaryKeys)
				if ok {
					if seen[identity] {
						continue
					}
					seen[identity] = true
				}
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// readAll reads a table once per condition, workers reads at a time, and
// returns the rows of each.
func (e *bindJoinExecutor) readAll(ctx context.Context, table int, conditions []map[string]any,
	window *readWindow) ([][]map[string]any, error) {
	// The first failure stops the other batches; it is the one reported, not
	// the cancellations it caused.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([][]map[string]any, len(conditions))
	var (
		failure     error
		failureOnce sync.Once
		wg          sync.WaitGroup
	)
	slots := make(chan struct{}, max(e.limits.workers, 1))
	for i, condition := range conditions {
		wg.Add(1)
		go func(i int, condition map[string]any) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			var err error
			if results[i], err = e.readTable(ctx, table, condition, window); err != nil {
				failureOnce.Do(func() {
					failure = err
					cancel()
				})
			}
		}(i, condition)
	}
	wg.Wait()
	if failure != nil {
		return nil, failure
	}
	return results, nil
}

// crossJoin pairs every binding with every row of a table nothing joins to.
func (e *bindJoinExecutor) crossJoin(ctx context.Context, bindings []binding, next int) ([]binding, error) {
	rows, err := e.readRows(ctx, next, nil)
	if err != nil {
		return nil, err
	}
	if len(bindings)*len(rows) > e.limits.maxRows {
		return nil, &ReadBudgetError{Limit: e.limits.maxRows}
	}
	joined := make([]binding, 0, len(bindings)*len(rows))
	for _, b := range bindings {
		for _, row := range rows {
			joined = append(joined, extend(b, next, row))
		}
	}
	return joined, nil
}

// keepJoined keeps the bindings whose two bound rows a join connects.
func (e *bindJoinExecutor) keepJoined(bindings []binding, join PlanJoin) []binding {
	sides := e.joinSides(join, join.Left)
	settleKeyKinds(sides, tableRowsOf(bindings, join.Left), tableRowsOf(bindings, join.Right))
	kept := bindings[:0]
	for _, b := range bindings {
		left, right := b[join.Left], b[join.Right]
		if left == nil || right == nil {
			continue
		}
		for _, side := range sides {
			leftKey, leftOK := tupleKeyAs(left, side.bound, side.numeric)
			rightKey, rightOK := tupleKeyAs(right, side.next, side.numeric)
			if leftOK && rightOK && leftKey == rightKey {
				kept = append(kept, b)
				break
			}
		}
	}
	return kept
}

// applyResiduals evaluates every pending condition whose tables are all bound.
func (e *bindJoinExecutor) applyResiduals(bindings []binding, bound []bool) ([]binding, error) {
	var ready []PlanPredicate
	for _, r := range e.residuals {
		if r.applied {
			continue
		}
		complete := true
		for _, table := range r.tables {
			if !bound[table] {
				complete = false
				break
			}
		}
		if complete {
			r.applied = true
			ready = append(ready, r.predicate)
		}
	}
	if len(ready) == 0 {
		return bindings, nil
	}
	kept := bindings[:0]
	for _, b := range bindings {
		keep, err := e.allHold(ready, b)
		if err != nil {
			return nil, err
		}
		if keep {
			kept = append(kept, b)
		}
	}
	return kept, nil
}

// allHold reports whether every condition is true for a binding; unknown, as in
// WHERE, does not keep it.
func (e *bindJoinExecutor) allHold(conditions []PlanPredicate, b binding) (bool, error) {
	for _, condition := range conditions {
		value, err := evaluatePredicate(condition, scope{row: b, dates: e.dates})
		if err != nil {
			return false, err
		}
		if value != truthTrue {
			return false, nil
		}
	}
	return true, nil
}

func extend(b binding, table int, row map[string]any) binding {
	extended := make(binding, len(b))
	copy(extended, b)
	extended[table] = row
	return extended
}

// tupleValues reads key columns from a row. ok is false when one is NULL,
// which joins to nothing.
func tupleValues(row map[string]any, columns []string) ([]any, bool) {
	values := make([]any, len(columns))
	for i, column := range columns {
		value := row[column]
		if value == nil {
			return nil, false
		}
		values[i] = value
	}
	return values, true
}

func tupleKey(row map[string]any, columns []string) (string, bool) {
	return tupleKeyAs(row, columns, nil)
}

// tupleKeyAs is tupleKey with the columns marked numeric read as numbers the
// way SQL compares a string with a number: both sides as doubles. Converting
// only the string side would keep the number exact, and an id past 2^53 would
// no longer meet the string that SQL matches it to.
func tupleKeyAs(row map[string]any, columns []string, numeric []bool) (string, bool) {
	values, ok := tupleValues(row, columns)
	if !ok {
		return "", false
	}
	for i := range values {
		if i < len(numeric) && numeric[i] {
			if n, ok := coerceNumber(values[i]); ok {
				values[i] = number{f: n.float()}.value()
			}
		}
	}
	return canonicalTuple(values), true
}

// runBindJoin executes a compiled plan through the bind-join executor and
// returns the result in the shape the raw query route gives.
func runBindJoin(ctx context.Context, plan *Plan, schema *Schema, read dataReader, closeCursor cursorCloser,
	limits bindJoinLimits, defaultLimit int64) ([]interfaces.RawQueryColumn, []map[string]any, error) {
	if plan.SQLOnly {
		// The service sends these to SQL; answering one here would give a
		// wrong result, such as the groups rather than their totals.
		return nil, nil, fmt.Errorf("the bind-join executor does not run this query; the SQL path does")
	}
	if plan.Limit != nil && *plan.Limit == 0 {
		// LIMIT 0 keeps no row, whatever the rows are, so none is read. A
		// statement the executor refuses before reading is refused all the
		// same, as it is with any other LIMIT.
		if err := checkConditions(plan, schema); err != nil {
			return nil, nil, err
		}
		entries, _, err := finishRows(plan, nil, defaultLimit, false, newDateEvaluation(plan, schema))
		if err != nil {
			return nil, nil, err
		}
		return bindJoinColumns(plan, schema, entries), entries, nil
	}
	if len(plan.Branches) > 0 {
		rows, err := runBranches(ctx, plan, schema, read, closeCursor, limits)
		if err != nil {
			return nil, nil, err
		}
		dates := newDateEvaluation(plan, schema)
		entries, _, err := finishRows(plan, rows, defaultLimit, false, dates)
		if err != nil {
			return nil, nil, err
		}
		return bindJoinColumns(plan, schema, entries), entries, nil
	}
	plan = throughBackings(plan)
	plan, err := resolveSemiJoins(ctx, plan, schema, read, closeCursor, limits)
	if err != nil {
		return nil, nil, err
	}
	executor, err := newBindJoinExecutor(plan, schema, read, closeCursor, limits)
	if err != nil {
		return nil, nil, err
	}
	executor.window = executor.readWindowFor(defaultLimit)
	rows, err := executor.run(ctx)
	if err != nil {
		return nil, nil, err
	}
	entries, _, err := finishRows(plan, rows, defaultLimit, executor.window != nil, executor.dates)
	if err != nil {
		return nil, nil, err
	}
	return bindJoinColumns(plan, schema, entries), entries, nil
}

// checkConditions refuses, without reading anything, what running plan would
// refuse before its first read: a condition on a property its resource cannot
// filter on (checkFilterable). It looks at the plans runBindJoin runs: each
// branch of a branched plan, the stage of each semi-join, and the plan itself.
func checkConditions(plan *Plan, schema *Schema) error {
	if len(plan.Branches) > 0 {
		for _, branch := range plan.Branches {
			if err := checkConditions(branch.Plan, schema); err != nil {
				return err
			}
		}
		return nil
	}
	var stages []*Plan
	var walk func(PlanPredicate)
	walk = func(predicate PlanPredicate) {
		switch node := predicate.(type) {
		case PlanSemiJoin:
			stages = append(stages, node.Sub)
		case PlanLogical:
			for _, operand := range node.Operands {
				walk(operand)
			}
		case PlanNegation:
			walk(node.Operand)
		}
	}
	walk(plan.Where)
	for _, stage := range stages {
		if err := checkConditions(stage, schema); err != nil {
			return err
		}
	}
	_, err := newBindJoinExecutor(throughBackings(plan), schema, nil, nil, defaultBindJoinLimits)
	return err
}

// runBranches matches the pattern of a branched plan: each branch as a query
// of its own, sharing one read budget, its rows read as rows of the plan's
// tables with the branch's number on the first.
func runBranches(ctx context.Context, plan *Plan, schema *Schema, read dataReader, closeCursor cursorCloser,
	limits bindJoinLimits) ([]binding, error) {
	var rows []binding
	var spent int64
	for index, branch := range plan.Branches {
		matched := throughBackings(branch.Plan)
		matched, err := resolveSemiJoins(ctx, matched, schema, read, closeCursor, limits)
		if err != nil {
			return nil, err
		}
		executor, err := newBindJoinExecutor(matched, schema, read, closeCursor, limits)
		if err != nil {
			return nil, err
		}
		executor.rowsRead.Store(spent)
		found, err := executor.run(ctx)
		if err != nil {
			return nil, err
		}
		spent = executor.rowsRead.Load()
		if len(rows)+len(found) > limits.maxRows {
			return nil, &ReadBudgetError{Limit: limits.maxRows}
		}
		for _, local := range found {
			row := make(binding, len(plan.Tables))
			for table, values := range local {
				row[branch.Tables[table]] = values
			}
			first := make(map[string]any, len(row[0])+1)
			for column, value := range row[0] {
				first[column] = value
			}
			first[branchColumn] = index
			row[0] = first
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// throughBackings writes each join over an indirect relation as the two inner
// joins the SQL path writes it as: the left end to a backing row on the
// relation's source keys, and that row to the right end on its target keys.
// The backing table is then read like any other, by the keys the bound rows
// hold, and a link row matches only where both of its key sets do. A join
// keeps its index, since a relationship value names it by index; the second
// half is appended. An outer join over a backing row never comes here (the
// planner marks it SQLOnly). The plan is copied, as the caller still holds it.
func throughBackings(plan *Plan) *Plan {
	if !slices.ContainsFunc(plan.Joins, func(join PlanJoin) bool { return join.Backing != nil }) {
		return plan
	}
	copied := *plan
	copied.Joins = slices.Clone(plan.Joins)
	for index, join := range plan.Joins {
		link := join.Backing
		if link == nil {
			continue
		}
		near := join
		near.Right, near.Backing, near.Readings = link.Table, nil, [][]PlanJoinKey{link.LeftKeys}
		copied.Joins[index] = near
		copied.Joins = append(copied.Joins, PlanJoin{
			Left: link.Table, Right: join.Right, RelationTypeID: join.RelationTypeID,
			Direction: join.Direction, Readings: [][]PlanJoinKey{link.RightKeys},
		})
	}
	return &copied
}

// readWindow is a single sorted, limited read.
type readWindow struct {
	sort  []*interfaces.SortParams
	limit int
	// follow reads the cursor's pages until there are limit rows, rather than
	// one page of them, for an HTTP API that serves fewer at once.
	follow bool
}

// readWindowFor decides whether the data source can apply ORDER BY, SKIP and
// LIMIT itself: one table, every condition pushed, no aggregate or DISTINCT,
// and only plain columns of that table to sort by. Sorting there also keeps
// the database's collation, which is what the SQL path sorts strings by. The
// primary key follows the query's own keys so that ties come back in a fixed
// order. A page larger than one read can return is left to the full read.
func (e *bindJoinExecutor) readWindowFor(defaultLimit int64) *readWindow {
	plan := e.plan
	// A query that groups, as one after an aggregating WITH does even when
	// RETURN shows no aggregate, has to see every row before it can count or
	// test a group.
	if len(plan.Tables) != 1 || len(plan.Joins) != 0 || len(e.residuals) != 0 || e.nothing || plan.Distinct ||
		plan.Grouped || plan.Having != nil {
		return nil
	}
	for _, column := range plan.Select {
		if column.aggregates() {
			return nil
		}
	}
	limit := defaultLimit
	if plan.Limit != nil {
		limit = *plan.Limit
	}
	if plan.Skip != nil {
		limit += *plan.Skip
	}
	if limit <= 0 || limit > interfaces.CYPHER_MAX_LIMIT {
		return nil
	}
	if _, isAPI := e.apiSource(0); isAPI {
		return e.apiWindow(int(limit))
	}
	// A resource whose definition could not be read may be an HTTP API
	// resource, which returns rows in its own order whatever sort it is
	// asked for, and a page of a few rows cannot show whether it did. So its
	// rows are read and sorted here, as an API resource's are.
	if len(plan.OrderBy) > 0 && e.sourceUnknown(0) {
		return nil
	}

	var sortParams []*interfaces.SortParams
	sorted := map[string]bool{}
	for _, order := range plan.OrderBy {
		column, ok := plainOrderColumn(plan, order)
		if !ok {
			return nil
		}
		direction := "asc"
		if order.Descending {
			direction = "desc"
		}
		if !sorted[column] {
			sorted[column] = true
			sortParams = append(sortParams, &interfaces.SortParams{Field: column, Direction: direction})
		}
	}
	for _, key := range e.primaryKeys[0] {
		if !sorted[key] {
			sorted[key] = true
			sortParams = append(sortParams, &interfaces.SortParams{Field: key, Direction: "asc"})
		}
	}
	return &readWindow{sort: sortParams, limit: int(limit)}
}

// plainOrderColumn is the column of the plan's first table a sort key reads,
// when it reads exactly one column as it is.
func plainOrderColumn(plan *Plan, order PlanOrder) (string, bool) {
	switch {
	case order.Expression != nil, order.Aggregate != nil:
		return "", false
	case order.Alias != "":
		for _, column := range plan.Select {
			if column.Alias == order.Alias {
				if column.Expression != nil || column.Aggregate != nil || column.Table != 0 {
					return "", false
				}
				return column.Column, true
			}
		}
		return "", false
	default:
		return order.Column, order.Table == 0 && order.Column != ""
	}
}

// bindJoinColumns describes the result columns. No statement reports them, so
// a column takes the type of the values it holds, which is what the data
// source stored whatever the model declares; a column that is NULL throughout
// falls back to what the model says.
func bindJoinColumns(plan *Plan, schema *Schema, entries []map[string]any) []interfaces.RawQueryColumn {
	columns := make([]interfaces.RawQueryColumn, 0, len(plan.Select))
	for _, column := range plan.Select {
		kind := ""
		for _, entry := range entries {
			if kind = valueType(entry[column.Alias]); kind != "" {
				break
			}
		}
		if kind == "" {
			kind = columnType(plan, schema, column)
		}
		columns = append(columns, interfaces.RawQueryColumn{Name: column.Alias, Type: kind})
	}
	return columns
}

// valueType names the type of one value, or "" for NULL.
func valueType(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case interfaces.CypherObjectValue:
		return interfaces.CYPHER_KIND_OBJECT
	case interfaces.CypherRelationValue:
		return interfaces.CYPHER_KIND_RELATION
	case map[string]any:
		return interfaces.CYPHER_KIND_MAP
	case []any:
		return interfaces.CYPHER_KIND_LIST
	case string:
		return "string"
	case bool:
		return "boolean"
	default:
		if n, ok := asNumber(v); ok {
			if n.integer {
				return "integer"
			}
			return "float"
		}
		return "string"
	}
}

func columnType(plan *Plan, schema *Schema, column PlanColumn) string {
	switch {
	case column.Aggregate != nil:
		return aggregateType(plan, schema, *column.Aggregate)
	case column.Expression != nil:
		return expressionType(plan, schema, column.Expression)
	default:
		return propertyType(plan, schema, column.Table, column.Property)
	}
}

func propertyType(plan *Plan, schema *Schema, table int, property string) string {
	if table == carriedTable {
		// The value is a column the earlier stage selects, typed as that
		// stage types it.
		if column, known := plan.stageColumn(property); known {
			return columnType(plan.Carried.Stage, schema, column)
		}
	}
	if table >= 0 && table < len(plan.Tables) {
		if objectType := schema.objectTypesByID[plan.Tables[table].ObjectTypeID]; objectType != nil {
			for _, dp := range objectType.DataProperties {
				if dp != nil && dp.Name == property && dp.Type != "" {
					return dp.Type
				}
			}
		}
	}
	return "string"
}

func aggregateType(plan *Plan, schema *Schema, aggregate PlanAggregate) string {
	switch aggregate.Function {
	case "COUNT":
		return "integer"
	case "AVG":
		return "float"
	}
	over := "float"
	if aggregate.Argument != nil {
		over = expressionType(plan, schema, aggregate.Argument)
	} else if !aggregate.Star {
		over = propertyType(plan, schema, aggregate.Table, aggregate.Property)
	}
	if aggregate.Function == "SUM" && over != "integer" {
		return "float"
	}
	return over
}

// expressionType is "integer" when every part of a computation is a whole
// number and nothing in it divides, and "float" otherwise.
func expressionType(plan *Plan, schema *Schema, value PlanExpression) string {
	switch node := value.(type) {
	case PlanValueColumn:
		if propertyType(plan, schema, node.Table, node.Property) == "integer" {
			return "integer"
		}
		return "float"
	case PlanValueLiteral:
		if node.Value.Kind == LiteralInteger {
			return "integer"
		}
		return "float"
	case PlanAggregate:
		return aggregateType(plan, schema, node)
	case PlanNegative:
		return expressionType(plan, schema, node.Operand)
	case PlanConditionValue:
		return "boolean"
	case PlanDateShift:
		return node.Result
	case PlanDateDiff:
		return "integer"
	case PlanScalarFunction:
		if stringFunctions[node.Name] {
			return "string"
		}
		if dateParts[node.Name] != "" {
			return "integer"
		}
		return "float"
	case PlanArithmetic:
		if node.Operator == "/" {
			return "float"
		}
		if expressionType(plan, schema, node.Left) == "integer" && expressionType(plan, schema, node.Right) == "integer" {
			return "integer"
		}
		return "float"
	default:
		return "float"
	}
}

func newDateEvaluation(plan *Plan, schema *Schema) *dateEvaluation {
	return &dateEvaluation{
		columnKind: dateColumnCheck(plan, schema),
		location:   sync.OnceValues(queryLocation),
	}
}

// dateColumnCheck uses model property types to compare mapped columns.
func dateColumnCheck(plan *Plan, schema *Schema) func(table int, column string) calendarKind {
	dateColumns := make([]map[string]calendarKind, len(plan.Tables))
	for i, table := range plan.Tables {
		dateColumns[i] = map[string]calendarKind{}
		objectType := schema.objectTypesByID[table.ObjectTypeID]
		if objectType == nil {
			continue
		}
		for _, property := range objectType.DataProperties {
			if property == nil || property.MappedField == nil {
				continue
			}
			column := property.MappedField.Name
			switch strings.ToLower(property.Type) {
			case dtype.DATATYPE_DATE:
				dateColumns[i][column] = calendarDate
			case dtype.DATATYPE_DATETIME, dtype.DATATYPE_TIMESTAMP:
				dateColumns[i][column] = calendarDateTime
			case dtype.DATATYPE_TIME:
				dateColumns[i][column] = timeOfDay
			}
		}
	}
	return func(table int, column string) calendarKind {
		if table < 0 || table >= len(dateColumns) {
			return notCalendar
		}
		return dateColumns[table][column]
	}
}

// maxSemiJoinValues bounds the values one membership filter sends to the
// resource data API, which was measured to take 10000 in one read.
const maxSemiJoinValues = 10000

// resolveSemiJoins runs the earlier stage of each semi-join and puts its
// values in place of it, as an IN the data source can filter by. No values
// means no row can be kept, and more than one read takes falls back to SQL.
// The plan is copied, not changed.
func resolveSemiJoins(ctx context.Context, plan *Plan, schema *Schema, read dataReader, closeCursor cursorCloser,
	limits bindJoinLimits) (*Plan, error) {
	if len(plan.subPlans()) == 0 {
		return plan, nil
	}
	var resolve func(PlanPredicate) (PlanPredicate, error)
	resolve = func(predicate PlanPredicate) (PlanPredicate, error) {
		switch node := predicate.(type) {
		case PlanSemiJoin:
			_, entries, err := runBindJoin(ctx, node.Sub, schema, read, closeCursor, limits, -1)
			if err != nil {
				return nil, err
			}
			alias := node.Sub.Select[0].Alias
			values := make([]Literal, 0, len(entries))
			for _, entry := range entries {
				value := entry[alias]
				if value == nil {
					continue
				}
				literal, err := literalFromParameter(value)
				if err != nil {
					return nil, fmt.Errorf("a semi-join value: %w", err)
				}
				values = append(values, literal)
			}
			if len(values) == 0 {
				return PlanNever{}, nil
			}
			if len(values) > maxSemiJoinValues {
				// One membership filter carries every value; past what a
				// single read is known to take, the SQL path joins instead.
				return nil, &ReadBudgetError{Limit: maxSemiJoinValues}
			}
			return PlanMembership{Table: node.Table, Column: node.Column, Property: node.Property, Values: values}, nil
		case PlanLogical:
			operands := make([]PlanPredicate, len(node.Operands))
			for i, operand := range node.Operands {
				resolved, err := resolve(operand)
				if err != nil {
					return nil, err
				}
				operands[i] = resolved
			}
			return PlanLogical{Operator: node.Operator, Operands: operands}, nil
		case PlanNegation:
			operand, err := resolve(node.Operand)
			if err != nil {
				return nil, err
			}
			return PlanNegation{Operand: operand}, nil
		default:
			return predicate, nil
		}
	}
	where, err := resolve(plan.Where)
	if err != nil {
		return nil, err
	}
	copied := *plan
	copied.Where = where
	return &copied, nil
}
