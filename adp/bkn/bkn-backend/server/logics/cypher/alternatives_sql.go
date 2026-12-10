// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"slices"
	"strconv"
	"strings"
)

// A branched plan is one statement: the branches' matched rows as a derived
// table, UNION ALL of one SELECT per branch, and the plan's own SELECT,
// GROUP BY, HAVING, ORDER BY and LIMIT over it, as in
//
//	SELECT u._c0 AS code, COUNT(*) AS played FROM (
//	  SELECT t1.f_code AS _c0 FROM {{matches}} t0 JOIN {{teams}} t1 ON t0.home = t1.f_code WHERE ...
//	  UNION ALL
//	  SELECT t1.f_code AS _c0 FROM {{matches}} t0 JOIN {{teams}} t1 ON t0.away = t1.f_code WHERE ...
//	) u GROUP BY u._c0
//
// Each branch keeps its own conditions, row filters and joins, so a data
// source reads it as it reads any query; only the rows it matched reach the
// derived table, carrying the columns the plan's own clauses name.

// branchesAlias names the derived table of a branched plan's rows.
const branchesAlias = "u"

// carriedTable stands, among the columns of a branched plan's rows, for the
// values a carried stage named: they are no table's.
const carriedTable = -1

// branchColumns are the columns a branched plan's rows carry: every table
// column, carried value or branch number its statement names, in the order
// first named, each under an alias of its own.
type branchColumns struct {
	keys    []branchKey
	aliases map[branchKey]string
}

type branchKey struct {
	table  int
	column string
}

// column names a column of the branches' rows, adding it the first time.
func (c *branchColumns) column(g *generator, table int, column string) string {
	key := branchKey{table: table, column: column}
	alias, ok := c.aliases[key]
	if !ok {
		if c.aliases == nil {
			c.aliases = map[branchKey]string{}
		}
		alias = "_c" + strconv.Itoa(len(c.keys))
		c.aliases[key] = alias
		c.keys = append(c.keys, key)
	}
	return branchesAlias + "." + g.identifier(alias)
}

// generateBranches writes a branched plan. Its own clauses are written first,
// so that the columns they name are known before the branches are.
func generateBranches(plan *Plan, dialect Dialect, options GenerateOptions) (string, error) {
	g := &generator{dialect: dialect, plan: plan, conclusions: options.conclusions, branches: &branchColumns{}}
	g.writeSelect()
	head := g.out.String()
	g.out.Reset()
	// The chosen conclusions name columns of the branches' rows too.
	g.writeConclusions()
	g.writeGroupBy()
	if err := g.writeHaving(); err != nil {
		return "", err
	}
	g.writeOrderBy()
	g.writeLimit(options.DefaultLimit)
	if g.err != nil {
		return "", g.err
	}
	tail := g.out.String()

	pushed := pushedWindow(plan, options)
	parts := make([]string, len(plan.Branches))
	for i := range plan.Branches {
		part, err := generateBranch(plan, i, g.branches, dialect, pushed)
		if err != nil {
			return "", err
		}
		parts[i] = part
	}
	return head + " FROM (" + strings.Join(parts, " UNION ALL ") + ") " + branchesAlias + tail, nil
}

// branchWindow is the ORDER BY and LIMIT each branch can apply itself: a
// result of plain rows, sorted by columns of the pattern's nodes, takes its
// first rows from among the first rows of every branch.
type branchWindow struct {
	order []PlanOrder
	limit int64
}

// pushedWindow is the window the branches apply, or nil when the plan's rows
// cannot be cut before they are put together: when it groups, aggregates or
// removes duplicates, sorts by anything but a column, or reads every row.
func pushedWindow(plan *Plan, options GenerateOptions) *branchWindow {
	if plan.Distinct || plan.Grouped || len(plan.GroupBy) > 0 || plan.Having != nil || len(plan.Totals) > 0 ||
		options.conclusions != nil {
		return nil
	}
	for _, column := range plan.Select {
		if column.aggregates() || (column.Graph != nil && planGraphCollects(column.Graph)) {
			return nil
		}
	}
	limit := options.DefaultLimit
	if plan.Limit != nil {
		limit = *plan.Limit
	}
	if limit <= 0 {
		return nil
	}
	if plan.Skip != nil {
		limit += *plan.Skip
	}
	window := &branchWindow{limit: limit}
	for _, order := range plan.OrderBy {
		key := PlanOrder{Table: order.Table, Column: order.Column, Descending: order.Descending}
		switch {
		case order.Expression != nil || order.Aggregate != nil:
			return nil
		case order.Alias != "":
			column, ok := selectByAlias(plan, order.Alias)
			if !ok || column.Expression != nil || column.Aggregate != nil || column.Graph != nil {
				return nil
			}
			key.Table, key.Column = column.Table, column.Column
		}
		if key.Column == "" || !readByEveryBranch(plan, key.Table) {
			return nil
		}
		window.order = append(window.order, key)
	}
	return window
}

// readByEveryBranch tells whether every branch reads a table of the plan, as
// every branch reads the pattern's nodes.
func readByEveryBranch(plan *Plan, table int) bool {
	for _, branch := range plan.Branches {
		if !slices.Contains(branch.Tables, table) {
			return false
		}
	}
	return true
}

func selectByAlias(plan *Plan, alias string) (PlanColumn, bool) {
	for _, column := range plan.Select {
		if column.Alias == alias {
			return column, true
		}
	}
	return PlanColumn{}, false
}

// generateBranch writes one branch: its pattern, returning the columns the
// branched plan's statement names, a column of a table it does not read as
// NULL and the branch number as a constant.
func generateBranch(plan *Plan, index int, columns *branchColumns, dialect Dialect, window *branchWindow) (string, error) {
	branch := plan.Branches[index]
	local := make(map[int]int, len(branch.Tables))
	for table, outer := range branch.Tables {
		local[outer] = table
	}
	read := *branch.Plan
	read.Select = make([]PlanColumn, 0, len(columns.keys)+1)
	number := PlanValueLiteral{Value: Literal{Kind: LiteralInteger, Integer: int64(index)}}
	for _, key := range columns.keys {
		alias := columns.aliases[key]
		switch table, reads := local[key.table]; {
		case key.table == 0 && key.column == branchColumn:
			read.Select = append(read.Select, PlanColumn{Expression: number, Alias: alias})
		case key.table == carriedTable:
			read.Select = append(read.Select, PlanColumn{Expression: PlanCarriedValue{Alias: key.column}, Alias: alias})
		case reads:
			read.Select = append(read.Select, PlanColumn{Table: table, Column: key.column, Alias: alias})
		default:
			read.Select = append(read.Select, PlanColumn{
				Expression: PlanValueLiteral{Value: Literal{Kind: LiteralNull}}, Alias: alias,
			})
		}
	}
	if len(read.Select) == 0 {
		// The statement counts rows and names no column; each still needs
		// one to be a SELECT.
		read.Select = append(read.Select, PlanColumn{Expression: number, Alias: "_branch"})
	}
	read.GroupBy, read.Having, read.Grouped, read.Distinct, read.Totals = nil, nil, false, false, nil
	read.OrderBy, read.Skip, read.Limit = nil, nil, nil
	if window != nil {
		for _, order := range window.order {
			order.Table = local[order.Table]
			read.OrderBy = append(read.OrderBy, order)
		}
		limit := window.limit
		read.Limit = &limit
	}
	statement, err := Generate(&read, GenerateOptions{Dialect: dialect})
	if err != nil {
		return "", err
	}
	if window != nil {
		// A part of a UNION with its own ORDER BY and LIMIT is written in
		// parentheses, or they would apply to the whole UNION.
		statement = "(" + statement + ")"
	}
	return statement, nil
}
