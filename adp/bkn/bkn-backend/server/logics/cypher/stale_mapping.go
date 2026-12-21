// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

// A property can keep a mapping to a field its resource no longer has: the column was
// renamed at the source, or the resource was scanned again and the field's name changed,
// its case included. The compiler still writes the mapped name into the statement, the
// data source refuses it, and vega-backend reports an unknown column without naming it.
// The caller read "the compiled query failed, retry later" and could only find the
// property by trying them one at a time (#3515).
//
// A read that failed at its data source is therefore checked against the resources' own
// fields, and a property whose mapped field is not among them is named. Only a failed
// read pays for the lookup. Only resources in a SQL data source are checked, as
// logics.MappingFields judges them; saving a definition refuses such a mapping by the
// same judgement (#3516), so what is found here went stale after it was saved.

// explainSourceFailure names the properties whose mappings no longer match their
// resources when a run failed or was refused without a reason the caller can act on.
// Any other error, or one no stale mapping explains, is returned as it is.
func (s *cypherQueryService) explainSourceFailure(ctx context.Context, compiled *compiledQuery, err error) error {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || (httpErr.ErrorCode != berrors.BknBackend_Cypher_QueryFailed &&
		httpErr.ErrorCode != berrors.BknBackend_Cypher_InvalidParameter) {
		return err
	}
	// A failure already given its reason keeps it: a stale mapping elsewhere in
	// the plan did not cause it. A refused page size is the resource's paging,
	// whatever the query's properties are mapped to.
	switch httpErr.Metadata["reason"] {
	case string(interfaces.DependencyInvalidTemporalFormat), string(interfaces.DependencyUnsupportedViewSQLSource),
		string(interfaces.DependencyViewSourceFieldMismatch), pagingRejectedReason:
		return err
	}
	stale := s.staleMappings(ctx, compiled)
	if len(stale) == 0 {
		return err
	}
	names := make([]string, len(stale))
	for i, property := range stale {
		names[i] = property.ObjectTypeID + "." + property.Property
	}
	localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx),
		"BknBackend.Cypher.InvalidQuery.Detail.StaleMapping", map[string]any{"properties": strings.Join(names, ", ")})
	if renderErr != nil {
		logger.Errorf("localized message rendering failed: %v", renderErr)
	}
	// The list travels as data too, so a client can take the user to each
	// object type to map the property again.
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_Cypher_InvalidQuery).
		WithErrorDetails(localizedText).
		WithMetadata(map[string]any{"stale_mappings": stale})
}

// StaleMapping is a property whose mapped field its resource no longer has.
type StaleMapping struct {
	ObjectTypeID string `json:"object_type_id"`
	Property     string `json:"property"`
}

// staleMappings lists the properties the query names whose mapped field is not a field
// of the resource behind their object type, ordered by object type and property. Fields
// are matched by name exactly, as vega-backend binds a statement's columns. A failed
// lookup, a resource the caller may not look up and one without a schema leave the
// check out. The mapped field itself is not reported: it is the column the statement reads.
func (s *cypherQueryService) staleMappings(ctx context.Context, compiled *compiledQuery) []StaleMapping {
	plan, schema := compiled.plan, compiled.schema
	type mapping struct {
		property StaleMapping
		field    string
	}
	byResource := map[string][]mapping{}
	seen := make(map[PlanProperty]bool, len(plan.Properties))
	for _, property := range plan.Properties {
		if seen[property] {
			continue
		}
		seen[property] = true
		objectType := schema.objectTypesByID[property.ObjectTypeID]
		if objectType == nil {
			continue
		}
		resourceID, err := schema.ResourceID(objectType)
		if err != nil {
			continue
		}
		field, err := schema.Column(objectType, property.Property)
		if err != nil {
			continue
		}
		byResource[resourceID] = append(byResource[resourceID], mapping{
			property: StaleMapping{ObjectTypeID: property.ObjectTypeID, Property: property.Property},
			field:    field,
		})
	}
	if len(byResource) == 0 {
		return nil
	}
	ids := make([]string, 0, len(byResource))
	for id := range byResource {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	resources, err := s.vba.GetResourcesByIDs(ctx, ids, false)
	if err != nil {
		logger.Infof("Cypher could not read the schemas of %d resources to check a failed query's mappings: %s",
			len(ids), common.SafeErrorSummary(err))
		return nil
	}
	var stale []StaleMapping
	for _, resource := range resources {
		fields := logics.MappingFields(resource)
		if fields == nil {
			continue
		}
		for _, mapped := range byResource[resource.ID] {
			if !fields[mapped.field] {
				stale = append(stale, mapped.property)
			}
		}
	}
	sort.Slice(stale, func(i, j int) bool {
		if stale[i].ObjectTypeID != stale[j].ObjectTypeID {
			return stale[i].ObjectTypeID < stale[j].ObjectTypeID
		}
		return stale[i].Property < stale[j].Property
	})
	return stale
}
