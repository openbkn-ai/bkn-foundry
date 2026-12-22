// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	modelmaskrule "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/maskrule"
)

// maskedColumn is a column of the result that returns a property the caller
// may see only masked. Its values are masked with the property's own rule once
// the query has run, the way an object type read masks them, so the raw value
// never leaves the service.
type maskedColumn struct {
	alias        string
	objectTypeID string
	property     string
	propertyType string
	rule         *maskrule.Rule
}

// maskableReturns lists, by property, the aliases of the columns a property
// the caller may see only masked can be returned through, masked. A property
// is listed only when every place the query names it is a column that returns
// it as it is -- the property alone, under its own name or an alias -- and no
// raw value has shaped the answer by the time it is masked:
//
//   - the rows are the matched rows, not collapsed by an aggregate, grouping
//     or DISTINCT, nor combined by UNION or carried through WITH, where equal
//     raw values would show as one;
//   - nothing sorts by such a column, under its alias or otherwise;
//   - the query returns no graph value, whose properties are read their own
//     way.
//
// A filter, a sort key, an aggregate, a computed value or a WITH that names the
// property is a use of its raw value: it is recorded in plan.Properties like
// any other mention, so the property is named more often than it is returned
// and is left out here, to be refused. That holds for a query this function
// does not know about too, which is what keeps the rule on the safe side.
func maskableReturns(compiled *compiledQuery) map[PlanProperty][]string {
	plan := compiled.plan
	if compiled.parts != nil || compiled.graph != nil || plan.Union != nil || plan.Intersection != nil ||
		plan.Carried != nil || plan.Distinct || plan.Grouped || len(plan.GroupBy) > 0 ||
		len(plan.Totals) > 0 || plan.Having != nil {
		return nil
	}

	named := make(map[PlanProperty]int, len(plan.Properties))
	for _, property := range plan.Properties {
		named[property]++
	}
	returned := map[PlanProperty]int{}
	aliases := map[PlanProperty][]string{}
	type tableColumn struct {
		table  int
		column string
	}
	columns := map[PlanProperty][]tableColumn{}
	// A pattern with several relation types is read through branches, each
	// planned, and its properties recorded, as the query would be with one
	// choice of relation types. Their columns are the query's columns.
	plans := []*Plan{plan}
	for _, branch := range plan.Branches {
		plans = append(plans, branch.Plan)
	}
	for i, of := range plans {
		for _, column := range of.Select {
			if column.aggregates() {
				return nil
			}
			if column.Expression != nil || column.Graph != nil || column.Property == "" ||
				column.Table < 0 || column.Table >= len(of.Tables) {
				continue
			}
			property := PlanProperty{ObjectTypeID: of.Tables[column.Table].ObjectTypeID, Property: column.Property}
			returned[property]++
			if i == 0 {
				aliases[property] = append(aliases[property], column.Alias)
				columns[property] = append(columns[property], tableColumn{table: column.Table, column: column.Column})
			}
		}
	}

	maskable := make(map[PlanProperty][]string, len(aliases))
	for property, propertyAliases := range aliases {
		if returned[property] != named[property] {
			continue
		}
		sorted := false
		for _, order := range plan.OrderBy {
			for i, alias := range propertyAliases {
				at := columns[property][i]
				if (order.Alias != "" && order.Alias == alias) ||
					(order.Alias == "" && order.Aggregate == nil && order.Expression == nil &&
						order.Table == at.table && order.Column == at.column) {
					sorted = true
				}
			}
		}
		if !sorted {
			maskable[property] = propertyAliases
		}
	}
	return maskable
}

// usableMaskRule returns the rule a property's values are masked with, or nil
// when it has none, or one that does not fit its type. Such a property cannot
// be returned masked; it is refused like any property the caller may not read
// in full. The rule is checked the way the object type read checks it when it
// masks a value.
func usableMaskRule(knID, objectTypeID string, property *interfaces.DataProperty) *maskrule.Rule {
	if property == nil {
		return nil
	}
	rule := resultMaskRule(property.MaskRule)
	if err := maskrule.Validate(property.Type, rule); err != nil {
		logger.Warnf("Data property [%s/%s/%s] is at the masked level but has no usable mask rule, "+
			"so Cypher refuses to return it: %v", knID, objectTypeID, property.Name, err)
		return nil
	}
	return rule
}

// resultMaskRule converts a property's mask rule as the model stores it into
// the one result assembly applies. The two declare the same fields.
func resultMaskRule(rule *modelmaskrule.Rule) *maskrule.Rule {
	if rule == nil {
		return nil
	}
	converted := maskrule.Rule(*rule)
	return &converted
}

// maskResult masks the columns of a result that return a property the caller
// may see only masked. Masking finds such a column by the alias the query gave
// it, so before anything is masked every column of the result must be one the
// query returns, under that alias: a column the data source returned under
// another name -- a connector that truncates or rewrites a long identifier,
// say -- would otherwise pass through as it is. Such a result is refused, never
// returned. A query with nothing to mask is left as it was.
func maskResult(ctx context.Context, knID string, compiled *compiledQuery, result *interfaces.CypherQueryResult) error {
	if len(compiled.masked) == 0 {
		return nil
	}
	if name, found := unexpectedColumn(compiled.plan, result.Columns, result.Entries); found {
		logger.Errorf("Cypher query on knowledge network %s returns a masked property, and its result holds the "+
			"column [%s] the query did not name, so it is refused rather than returned unmasked", knID, name)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_Cypher_InternalError)
	}
	maskEntries(knID, compiled.masked, result.Entries)
	return nil
}

// unexpectedColumn returns the name of a column of the result, in its column
// list or in any row, that is not one of the aliases the query returns.
func unexpectedColumn(plan *Plan, columns []interfaces.RawQueryColumn, entries []map[string]any) (string, bool) {
	expected := make(map[string]bool, len(plan.Select))
	for _, column := range plan.Select {
		expected[column.Alias] = true
	}
	for _, column := range columns {
		if !expected[column.Name] {
			return column.Name, true
		}
	}
	for _, entry := range entries {
		for name := range entry {
			if !expected[name] {
				return name, true
			}
		}
	}
	return "", false
}

// maskEntries replaces, in every row, the value of each masked column by its
// masked form. A value the rule cannot mask is left out of its row rather than
// returned as it is, as an object type read leaves it out; the warning names
// the property, never the value.
func maskEntries(knID string, columns []maskedColumn, entries []map[string]any) {
	for _, column := range columns {
		failed := 0
		var lastErr error
		for _, entry := range entries {
			value, present := entry[column.alias]
			if !present {
				continue
			}
			masked, err := maskrule.Apply(column.propertyType, column.rule, value)
			if err != nil {
				delete(entry, column.alias)
				failed++
				lastErr = err
				continue
			}
			entry[column.alias] = masked
		}
		if failed > 0 {
			logger.Warnf("Masking data property [%s/%s/%s] failed for %d Cypher rows and the values were omitted: %v",
				knID, column.objectTypeID, column.property, failed, lastErr)
		}
	}
}

// dataPropertyNamed returns the data property of an object type by name.
func dataPropertyNamed(objectType *interfaces.ObjectType, name string) *interfaces.DataProperty {
	for _, property := range objectType.DataProperties {
		if property != nil && property.Name == name {
			return property
		}
	}
	return nil
}
