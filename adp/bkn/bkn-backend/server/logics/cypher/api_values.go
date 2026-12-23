// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// vega-backend takes at most apiListValues values in one list of a condition on
// an HTTP API resource, and a single one when the API takes the value as a
// request parameter rather than as part of a filter expression. Which of the
// two an API does is not in its definition as this service reads it, so it is
// learned from the first read: refused with a list, it is read again with one
// value at a time.
//
// Either way a table is read in at most maxAPIParts parts. Past that, the list
// that needs the most parts is left out of the reads and matched here.
const (
	apiListValues = 10
	maxAPIParts   = 100
)

// TooManyValuesError is a list longer than an HTTP API resource takes, in a
// condition that reading in parts cannot shorten: NOT IN, or an IN under OR.
type TooManyValuesError struct {
	ObjectType string
	Property   string
	Limit      int
	err        error
}

func (e *TooManyValuesError) Error() string {
	return fmt.Sprintf("a list on property %q of object type %q has more than %d values: %v",
		e.Property, e.ObjectType, e.Limit, e.err)
}

func (e *TooManyValuesError) Unwrap() error { return e.err }

// filterRefused reports the data source refusing the condition a read carried,
// as opposed to its page size or a continuation page.
func filterRefused(err error) bool {
	var paging *PagingRejectedError
	var unconditioned *ReadRejectedError
	return conditionRejected(err) && !errors.As(err, &paging) && !errors.As(err, &unconditioned)
}

// partedRead is a table read in parts: one read per condition, and the terms
// left out of them, which the rows still have to pass.
type partedRead struct {
	conditions []map[string]any
	left       []PlanPredicate
}

// readInParts reads an HTTP API resource by lists of the length it takes.
func (e *bindJoinExecutor) readInParts(ctx context.Context, table int, keys []joinKeys) ([]map[string]any, error) {
	read, err := e.partRead(table, keys, apiListValues)
	if err != nil {
		return nil, err
	}
	// The first part goes alone, so a list the API does not take is refused
	// once rather than by every part.
	first, err := e.readTable(ctx, table, read.conditions[0], e.windowOf(read))
	if err != nil && filterRefused(err) {
		single, partErr := e.partRead(table, keys, 1)
		if partErr != nil {
			return nil, partErr
		}
		if !reflect.DeepEqual(single.conditions[0], read.conditions[0]) {
			read = single
			first, err = e.readTable(ctx, table, read.conditions[0], e.windowOf(read))
		}
	}
	if err != nil {
		if filterRefused(err) {
			return nil, e.explainLongList(table, err)
		}
		return nil, err
	}
	rows := first
	if len(read.conditions) > 1 {
		rest, err := e.readAll(ctx, table, read.conditions[1:], e.windowOf(read))
		if err != nil {
			return nil, err
		}
		rows = e.mergeParts(table, append([][]map[string]any{first}, rest...))
	}
	if len(read.left) == 0 {
		return rows, nil
	}
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		b := make(binding, len(e.plan.Tables))
		b[table] = row
		keep, err := e.allHold(read.left, b)
		if err != nil {
			return nil, err
		}
		if keep {
			kept = append(kept, row)
		}
	}
	return kept, nil
}

// windowOf is the window a parted read keeps to. Rows still to be filtered here
// cannot be counted against it.
func (e *bindJoinExecutor) windowOf(read partedRead) *readWindow {
	if len(read.left) > 0 {
		return nil
	}
	return e.window
}

// partRead splits the join keys, and every IN with more than size values, into
// lists of size, and combines them into the conditions to read by.
func (e *bindJoinExecutor) partRead(table int, keys []joinKeys, size int) (partedRead, error) {
	type list struct {
		parts []map[string]any
		// term is the IN the list came from; join keys have none, as hop
		// matches them.
		term PlanPredicate
	}
	var lists []list
	var whole []pushedFilter
	for _, filter := range e.filters[table] {
		column, _ := filter.condition["field"].(string)
		values, _ := filter.condition["value"].([]any)
		if filter.condition["operation"] != "in" || len(values) <= size {
			whole = append(whole, filter)
			continue
		}
		tuples := make([][]any, 0, len(values))
		seen := map[string]bool{}
		for _, value := range values {
			if key := canonicalKey(value); !seen[key] {
				seen[key] = true
				tuples = append(tuples, []any{value})
			}
		}
		parts, err := joinKeys{columns: []string{column}, tuples: tuples}.conditions(size)
		if err != nil {
			return partedRead{}, err
		}
		lists = append(lists, list{parts: parts, term: filter.term})
	}
	if len(keys) > 0 {
		var byKey list
		for _, k := range keys {
			parts, err := k.conditions(size)
			if err != nil {
				return partedRead{}, err
			}
			byKey.parts = append(byKey.parts, parts...)
		}
		lists = append(lists, byKey)
	}

	var read partedRead
	for {
		// Checked at every factor, so the product cannot overflow.
		reads, longest := 1, 0
		for i, l := range lists {
			if reads <= maxAPIParts {
				reads *= len(l.parts)
			}
			if len(l.parts) > len(lists[longest].parts) {
				longest = i
			}
		}
		if reads <= maxAPIParts {
			break
		}
		if lists[longest].term != nil {
			read.left = append(read.left, lists[longest].term)
		}
		lists = append(lists[:longest], lists[longest+1:]...)
	}

	pushed, _ := andFilters(whole)
	read.conditions = []map[string]any{pushed}
	for _, l := range lists {
		combined := make([]map[string]any, 0, len(read.conditions)*len(l.parts))
		for _, condition := range read.conditions {
			for _, part := range l.parts {
				combined = append(combined, bothConditions(condition, part))
			}
		}
		read.conditions = combined
	}
	return read, nil
}

// mergeParts puts the parts of a read back together. Two parts can return the
// same row: a composite key is restricted column by column, an undirected
// relationship is read once per direction, and an API may match text without
// regard to case. A part that returns a row returns every row equal to it, so
// a row is kept as often as the part that has it most often: a link resource
// has no primary key to tell a repeated row from one read twice.
func (e *bindJoinExecutor) mergeParts(table int, parts [][]map[string]any) []map[string]any {
	var rows []map[string]any
	kept := map[string]int{}
	for _, part := range parts {
		found := map[string]int{}
		for _, row := range part {
			values := make([]any, len(e.fields[table]))
			for i, field := range e.fields[table] {
				values[i] = row[field]
			}
			key := canonicalTuple(values)
			found[key]++
			if found[key] > kept[key] {
				kept[key]++
				rows = append(rows, row)
			}
		}
	}
	return rows
}

// Vega's refusal of a list's length. Like its refusals of a page size it has no
// code of its own, so it is told by its text, around the field it names.
const (
	listRefusedStart = "API collection filter on field "
	listRefusedEnd   = " requires one to 10 values"
)

func listLengthRefused(err error) bool {
	var parameterErr *interfaces.VegaResourceQueryParameterError
	return errors.As(err, &parameterErr) && strings.HasPrefix(parameterErr.PublicDetails, listRefusedStart) &&
		strings.HasSuffix(parameterErr.PublicDetails, listRefusedEnd)
}

// explainLongList names the list behind a refusal of a list's length. A read
// refused for anything else is reported as it came, even when a condition on
// the table carries a long list: shortening it would not help.
func (e *bindJoinExecutor) explainLongList(table int, err error) error {
	if !listLengthRefused(err) {
		return err
	}
	for _, filter := range e.filters[table] {
		if filter.condition == nil || filter.condition["operation"] == "in" {
			// An IN on its own was split.
			continue
		}
		if property, found := longList(filter.term); found {
			return &TooManyValuesError{ObjectType: e.objectTypeName(table), Property: property, Limit: apiListValues, err: err}
		}
	}
	return err
}

func longList(predicate PlanPredicate) (string, bool) {
	switch node := predicate.(type) {
	case PlanMembership:
		return node.Property, len(node.Values) > apiListValues
	case PlanNegation:
		return longList(node.Operand)
	case PlanLogical:
		for _, operand := range node.Operands {
			if property, found := longList(operand); found {
				return property, true
			}
		}
	}
	return "", false
}
