// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// PlanUnion is UNION or UNION ALL: each part a plan of its own, compiled,
// authorized and filtered like any query. vega-backend runs one SELECT at a
// time, so each part runs as the query it would be on its own -- on SQL, as
// graph values or through the data API -- and the rows are put together.
type PlanUnion struct {
	Parts []*Plan
	All   bool
	// Sum adds up the parts' counts per group; see UnionSum.
	Sum *UnionSum
}

// maxUnionParts bounds the statements one UNION sends: each part is a query
// of its own, read one after another.
const maxUnionParts = 10

// limitExceeded tells whether the query, or any part of a UNION, asks for
// more rows than one query returns.
func limitExceeded(query *Query) bool {
	if query.Limit != nil && *query.Limit > interfaces.CYPHER_MAX_LIMIT {
		return true
	}
	if query.Union != nil {
		for _, part := range query.Union.Parts {
			if limitExceeded(part) {
				return true
			}
		}
	}
	return false
}

// compileUnion plans each part on its own. The parts must return as many
// columns as the first, which names them: a later part's columns take those
// names by position, as SQL's do, so 'b' AS kind, count(*) can follow
// 'a' AS kind, count(*) AS n. The parts must return values: a
// constant, such as 'open' AS kind, is one, while nodes, relationships and
// collect are not. Each part keeps its ORDER BY, SKIP and LIMIT, so the query
// returns at most what its parts do together.
func compileUnion(node *Union, schema *Schema, options CompileOptions) (*Plan, error) {
	if node.Sum == nil && len(node.Parts) > maxUnionParts {
		return nil, planErrorf(Position{}, "a UNION puts together at most %d parts; this one has %d, split it across queries",
			maxUnionParts, len(node.Parts))
	}
	if len(options.ObjectProperties) > 0 {
		return nil, planErrorf(Position{}, "object_properties names properties of returned nodes; a UNION returns values only")
	}
	union := &PlanUnion{All: node.All, Sum: node.Sum}
	plan := &Plan{NetworkID: schema.KNID, Branch: schema.Branch, Union: union}
	var rows int64
	for i, part := range node.Parts {
		if i > 0 {
			part = namesForRepeatedColumns(part, node.Parts[0])
		}
		sub, err := Compile(part, schema, CompileOptions{Parameters: options.Parameters, Now: options.Now})
		if err != nil {
			return nil, err
		}
		position := Position{}
		if len(part.Return) > 0 {
			position = part.Return[0].Pos
		}
		for _, column := range sub.Select {
			if _, constant := column.Graph.(PlanGraphConstant); column.Graph != nil && !constant {
				return nil, planErrorf(position, "a UNION of nodes, relationships or collect is not supported; "+
					"return their properties, as in RETURN n.name AS name")
			}
		}
		if i > 0 {
			if want, got := unionColumns(union.Parts[0]), unionColumns(sub); !unionColumnsAgree(want, got) {
				return nil, planErrorf(position, "every part of a UNION returns the same columns in the same order: "+
					"the first returns (%s), this one (%s); name them alike with AS",
					strings.Join(want, ", "), strings.Join(got, ", "))
			}
		}
		plan.Properties = append(plan.Properties, sub.Properties...)
		union.Parts = append(union.Parts, sub)
		rows += int64(pageSize(sub.Limit))
	}
	if rows > interfaces.CYPHER_MAX_LIMIT {
		rows = interfaces.CYPHER_MAX_LIMIT
	}
	plan.Limit = &rows
	if node.Sum != nil {
		// The sum is sorted and cut as the query asked; the parts each
		// return every group.
		plan.Limit = node.Sum.Limit
	}
	return plan, nil
}

// unionColumns names the columns a part returns, in order: the totals when
// it counts over groups, the list items when it compares two lists, and its
// selected columns otherwise.
func unionColumns(plan *Plan) []string {
	var names []string
	switch {
	case plan.Intersection != nil:
		for _, item := range plan.Intersection.Items {
			names = append(names, item.Alias)
		}
	case len(plan.Totals) > 0:
		for _, total := range plan.Totals {
			names = append(names, total.Alias)
		}
	default:
		for _, column := range plan.Select {
			names = append(names, column.Alias)
		}
	}
	return names
}

// namesForRepeatedColumns gives a later part's columns that share a name --
// the same property returned twice without AS -- the first part's names for
// their positions, which they take in the result anyway.
func namesForRepeatedColumns(part, first *Query) *Query {
	if len(part.Return) != len(first.Return) {
		return part
	}
	count := map[string]int{}
	for _, projection := range part.Return {
		count[projection.Alias]++
	}
	renamed := *part
	renamed.Return = slices.Clone(part.Return)
	changed := false
	for j := range renamed.Return {
		if count[renamed.Return[j].Alias] > 1 {
			renamed.Return[j].Alias = first.Return[j].Alias
			changed = true
		}
	}
	if !changed {
		return part
	}
	return &renamed
}

// unionColumnsAgree tells whether a later part's columns can take the first
// part's names by position: there are as many, and none of them bears a name
// the first part gives another position, which would put its values under
// another column's name.
func unionColumnsAgree(first, later []string) bool {
	if len(first) != len(later) {
		return false
	}
	for j, name := range later {
		if name != first[j] && slices.Contains(first, name) {
			return false
		}
	}
	return true
}

// semanticUnionDescriptor describes a UNION by its first part, which names
// the columns, with every further part recorded as a stage of its own.
func semanticUnionDescriptor(plan *Plan, query string) (*SemanticQueryDescriptor, error) {
	descriptor, err := BuildSemanticQueryDescriptor(plan.Union.Parts[0], query)
	if err != nil {
		return nil, err
	}
	explicit := true
	for i, part := range plan.Union.Parts {
		explicit = explicit && part.Limit != nil
		if i == 0 {
			continue
		}
		if err := appendSemanticStage(descriptor, part, fmt.Sprintf("union%d.", i)); err != nil {
			return nil, err
		}
	}
	descriptor.Limit = cloneInt64(plan.Limit)
	descriptor.LimitSource = "default"
	switch {
	case plan.Union.Sum != nil && plan.Limit == nil:
		// A count over every relation type is cut as the query asked, and
		// to the default when it asked nothing.
		descriptor.EffectiveLimit = interfaces.CYPHER_DEFAULT_LIMIT
	case plan.Union.Sum != nil:
		descriptor.EffectiveLimit = *plan.Limit
		descriptor.LimitSource = "explicit"
	default:
		descriptor.EffectiveLimit = *plan.Limit
		if explicit {
			descriptor.LimitSource = "explicit"
		}
	}
	raw, err := json.Marshal(descriptor)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSemanticDescriptorBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrSemanticDescriptorTooLarge, maxSemanticDescriptorBytes)
	}
	return descriptor, nil
}
