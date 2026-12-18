// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"fmt"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
)

// HasAvailableLocalIndex reports whether a resource may use its managed local index for queries.
func HasAvailableLocalIndex(res *interfaces.Resource) bool {
	return res != nil &&
		IsReadableLocalIndexStatus(res.LocalIndexStatus) &&
		res.LocalIndexName != ""
}

// IsReadableLocalIndexStatus reports whether the published index can serve queries.
func IsReadableLocalIndexStatus(status string) bool {
	return status == interfaces.ResourceLocalIndexStatusAvailable || status == interfaces.ResourceLocalIndexStatusReadOnly
}

// HasWritableLocalIndex reports whether an incremental build may target the published index.
func HasWritableLocalIndex(res *interfaces.Resource) bool {
	return res != nil &&
		res.LocalIndexStatus == interfaces.ResourceLocalIndexStatusAvailable &&
		res.LocalIndexName != ""
}

// IsSQLView reports whether the resource is a Query View or Composite View.
func IsSQLView(res *interfaces.Resource) bool {
	if res == nil || res.Category != interfaces.ResourceCategoryLogicalView {
		return false
	}
	kind := res.LogicalType
	if kind == "" {
		kind = res.LogicType
	}
	return kind == "query" || kind == "composite"
}

// SupportsIndexBuild reports whether the resource type permits the requested build execution type.
func SupportsIndexBuild(res *interfaces.Resource, executeType string) bool {
	if res == nil {
		return false
	}
	switch executeType {
	case interfaces.BuildTaskExecuteTypeFull:
		return res.Category == interfaces.ResourceCategoryTable || UsesResourceDataForIndexBuild(res)
	case interfaces.BuildTaskExecuteTypeIncremental, interfaces.BuildTaskExecuteTypeKeys:
		return res.Category == interfaces.ResourceCategoryTable
	default:
		return false
	}
}

// UsesResourceDataForIndexBuild identifies API and SQL views that use Resource Data to scan their source.
func UsesResourceDataForIndexBuild(res *interfaces.Resource) bool {
	return res != nil && (res.Category == interfaces.ResourceCategoryAPI || IsSQLView(res))
}

// ShouldIgnoreLocalIndex applies source routing rules for Resource Data queries.
func ShouldIgnoreLocalIndex(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) bool {
	if params == nil {
		return false
	}
	if params.IgnoreLocalIndex != nil && *params.IgnoreLocalIndex {
		return true
	}
	if res == nil {
		return false
	}
	sqlView := IsSQLView(res)
	if sqlView && (params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil) {
		return true
	}
	if (res.Category == interfaces.ResourceCategoryAPI || sqlView) &&
		params.Paging.Mode == interfaces.PagingModeCursor && params.Paging.Cursor == "" &&
		(len(params.Sort) == 0 || len(local_index.CursorPrimaryKeyFields(res)) == 0) {
		return true
	}
	return res.Category == interfaces.ResourceCategoryTable &&
		params.Aggregation != nil && params.Aggregation.Aggr == "count_distinct" &&
		params.Aggregation.AllowApproximate != nil && !*params.Aggregation.AllowApproximate
}

// EnsureResourceQueryable validates that a resource is in a queryable state and has usable metadata.
//
//	enabled=false        → return 409 HTTPError (VegaBackend.Resource.NotQueryable)
//	stale                → return 409 HTTPError (VegaBackend.Resource.NotQueryable)
//	missing              → return 409 HTTPError (VegaBackend.Resource.MetadataUnavailable)
//	empty schema         → return 409 HTTPError (VegaBackend.Resource.MetadataUnavailable)
//	deprecated           → pass, return non-empty warning string
//	active / other state → pass, no warning
//
// Unknown statuses are treated as queryable to avoid blocking legitimate
// traffic when new statuses are introduced.
func EnsureResourceQueryable(ctx context.Context, r *interfaces.Resource) (string, error) {
	if r == nil {
		return "", nil
	}
	if !r.Enabled {
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_NotQueryable).
			WithErrorDetails(fmt.Sprintf("resource %s is disabled and cannot be queried", r.ID))
	}
	if r.Status == interfaces.ResourceStatusStale {
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_NotQueryable).
			WithErrorDetails(fmt.Sprintf("resource %s is %s and cannot be queried", r.ID, r.Status))
	}
	if r.LastDiscoverStatus == interfaces.DiscoverStatusMissing {
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_MetadataUnavailable).
			WithErrorDetails("resource is missing from its source; run discovery and restore the source resource before querying")
	}
	if len(r.SchemaDefinition) == 0 {
		details := "resource schema definition is empty; refresh the resource schema before querying"
		if r.LastDiscoverStatus == interfaces.DiscoverStatusError {
			details = "resource metadata discovery failed; refresh the resource schema before querying"
		}
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_MetadataUnavailable).
			WithErrorDetails(details)
	}
	if r.Status == interfaces.ResourceStatusDeprecated {
		return fmt.Sprintf("resource %s (%s) is deprecated", r.ID, r.Name), nil
	}
	return "", nil
}

// EnsureResourcesQueryable applies EnsureResourceQueryable across a slice and
// aggregates warnings. Returns the first error encountered.
func EnsureResourcesQueryable(ctx context.Context, resources []*interfaces.Resource) ([]string, error) {
	var warnings []string
	for _, r := range resources {
		w, err := EnsureResourceQueryable(ctx, r)
		if err != nil {
			return nil, err
		}
		if w != "" {
			warnings = append(warnings, w)
		}
	}
	return warnings, nil
}
