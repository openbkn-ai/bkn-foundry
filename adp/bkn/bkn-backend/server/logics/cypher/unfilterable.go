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
// the resource data API: the columns they cannot filter on, which of them are
// HTTP API resources and how those page, and which could not be looked up.
type sourceFacts struct {
	unfilterable map[string]map[string]bool
	api          map[string]apiSource
	// unknown lists the resources whose definitions could not be read, so
	// whether each is an HTTP API resource is not known.
	unknown map[string]bool
}

// sourceFacts looks up the resources a plan reads, as the identity that will read
// them. Reading a definition takes view_detail, and reading data query_data, so
// a caller may hold the second alone. A resource that cannot be looked up is
// listed as unknown: the data source still refuses a condition it cannot filter
// on, as a parameter error, but whether it applies a sort is not known, so the
// executor sorts its rows itself (readWindowFor).
func (s *cypherQueryService) sourceFacts(ctx context.Context, plan *Plan, isProxyReq bool) sourceFacts {
	ids := planResourceIDs(plan)
	if len(ids) == 0 {
		return sourceFacts{}
	}
	unknown := make(map[string]bool, len(ids))
	for _, id := range ids {
		unknown[id] = true
	}
	resources, err := s.vba.GetResourcesByIDs(ctx, ids, isProxyReq)
	if err != nil {
		logger.Infof("Cypher could not read the definitions of %d resources it reads, so it sorts their rows itself: %s",
			len(ids), common.SafeErrorSummary(err))
		return sourceFacts{unknown: unknown}
	}
	facts := sourceFacts{unfilterable: map[string]map[string]bool{}, api: map[string]apiSource{}, unknown: unknown}
	for _, resource := range resources {
		if resource == nil {
			continue
		}
		delete(unknown, resource.ID)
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
	if s == nil || (len(facts.unfilterable) == 0 && len(facts.api) == 0 && len(facts.unknown) == 0) {
		return s
	}
	copied := *s
	copied.unfilterable = facts.unfilterable
	copied.apiSources = facts.api
	copied.unknownSources = facts.unknown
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

// checkFilterable refuses a condition the executor would push to a table whose
// resource cannot filter on one of the columns it names.
func (e *bindJoinExecutor) checkFilterable(table int, predicate PlanPredicate) error {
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
