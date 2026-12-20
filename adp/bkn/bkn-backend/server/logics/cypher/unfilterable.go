// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

// A resource can keep a field readable while refusing a condition on it: vega-backend's
// filterable switch, false by default for JSON. The resource data API then rejects the
// whole read, which reached the caller as a failed query with no reason (#3365). The
// bind-join executor checks the conditions it pushes against the resources' own schemas
// first, and refuses the statement naming the property.
//
// Only a condition on the field itself is checked. The executor pushes comparisons
// (==, !=, in, like, prefix, null), and vega-backend checks those against the field,
// except on a dataset's text field with a keyword subfield in its queryable local
// index, which serves them instead (logics.VegaPropertyRefusesConditions). A condition kept as a
// residual is evaluated here and never reaches the data source.

// UnfilterableConditionError is a statement whose condition names a property the
// resource that stores it cannot filter on.
type UnfilterableConditionError struct {
	ObjectType string
	Property   string
}

func (e *UnfilterableConditionError) Error() string {
	return fmt.Sprintf("property %q of object type %q cannot be filtered on by its data source", e.Property, e.ObjectType)
}

// sourceFacts is what the resources a plan reads say about reading them through
// the resource data API: the columns they cannot filter on, and which of them are
// HTTP API resources and how those page.
type sourceFacts struct {
	unfilterable map[string]map[string]bool
	api          map[string]apiSource
}

// sourceFacts looks up the resources a plan reads, as the identity that will read
// them. A lookup that fails leaves the facts out: the data source still refuses a
// condition it cannot filter on, as a parameter error, and an API resource's
// cursor still pages within its paging rule.
func (s *cypherQueryService) sourceFacts(ctx context.Context, plan *Plan, isProxyReq bool) sourceFacts {
	ids := planResourceIDs(plan)
	if len(ids) == 0 {
		return sourceFacts{}
	}
	resources, err := s.vba.GetResourcesByIDs(ctx, ids, isProxyReq)
	if err != nil {
		logger.Infof("Cypher could not read the definitions of %d resources it reads: %s",
			len(ids), common.SafeErrorSummary(err))
		return sourceFacts{}
	}
	facts := sourceFacts{unfilterable: map[string]map[string]bool{}, api: map[string]apiSource{}}
	for _, resource := range resources {
		if resource == nil {
			continue
		}
		if resource.Category == interfaces.ResourceCategoryAPI {
			facts.api[resource.ID] = apiSourceOf(resource)
		}
		for _, property := range resource.SchemaDefinition {
			if !logics.VegaPropertyRefusesConditions(resource, property) {
				continue
			}
			if facts.unfilterable[resource.ID] == nil {
				facts.unfilterable[resource.ID] = map[string]bool{}
			}
			facts.unfilterable[resource.ID][property.Name] = true
		}
	}
	return facts
}

// withSources is the schema a query read through the resource data API runs
// with. It is a copy: the compiled query's schema is not changed.
func (s *Schema) withSources(facts sourceFacts) *Schema {
	if s == nil || (len(facts.unfilterable) == 0 && len(facts.api) == 0) {
		return s
	}
	copied := *s
	copied.unfilterable = facts.unfilterable
	copied.apiSources = facts.api
	return &copied
}

// keyUnfilterable reports whether a join meets table next on a column its
// resource cannot filter on, so its rows cannot be read by the bindings' keys.
func (e *bindJoinExecutor) keyUnfilterable(next int, sides []joinSide) bool {
	if e.schema == nil || len(e.schema.unfilterable) == 0 || next < 0 || next >= len(e.plan.Tables) {
		return false
	}
	columns := e.schema.unfilterable[e.plan.Tables[next].ResourceID]
	for _, side := range sides {
		for _, column := range side.next {
			if columns[column] {
				return true
			}
		}
	}
	return false
}

// checkFilterable refuses a condition that reads one table alone, whose resource
// cannot filter on a column it names. It does so whether or not the condition
// could be handed to the data source: a suffix, a date, a sum or two columns of
// the same row are evaluated here, but only after the table is read whole,
// which is what the refusal spares, and one rule for every operator is one the
// caller can follow. A condition that reads more than one table is evaluated
// here after they are all read, whatever their resources filter on, so it is
// not refused; among them is the one a pattern adds so that two hops are not
// the same relationship.
func (e *bindJoinExecutor) checkFilterable(tables []int, predicate PlanPredicate) error {
	if len(tables) != 1 {
		return nil
	}
	table := tables[0]
	if e.schema == nil || len(e.schema.unfilterable) == 0 || table < 0 || table >= len(e.plan.Tables) {
		return nil
	}
	planTable := e.plan.Tables[table]
	columns := e.schema.unfilterable[planTable.ResourceID]
	if len(columns) == 0 {
		return nil
	}
	var refused string
	walkPredicateColumns(predicate, func(_ int, column string) {
		if refused == "" && columns[column] {
			refused = column
		}
	})
	if refused == "" {
		return nil
	}
	objectType := e.schema.objectTypesByID[planTable.ObjectTypeID]
	if objectType == nil {
		// A backing resource is no object type the caller named; the data
		// source refuses the condition as a parameter error.
		return nil
	}
	property := refused
	for _, dp := range objectType.DataProperties {
		if dp != nil && dp.MappedField != nil && dp.MappedField.Name == refused {
			property = dp.Name
			break
		}
	}
	return &UnfilterableConditionError{ObjectType: objectType.OTName, Property: property}
}
