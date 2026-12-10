// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"net/http"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

var lvService interfaces.LogicalViewService

// SetLogicalViewService registers the service during application assembly.
func SetLogicalViewService(service interfaces.LogicalViewService) {
	lvService = service
}

// GetLogicalViewService returns the registered service, or nil when unavailable.
func GetLogicalViewService() interfaces.LogicalViewService {
	return lvService
}

func logicalViewServiceUnavailable(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusNotImplemented, httperrors.PublicError_NotImplemented).
		WithErrorDetails("logical view service is unavailable")
}

// ValidateLogicalViewRequest validates a view request with the registered service.
func ValidateLogicalViewRequest(ctx context.Context, req *interfaces.ResourceRequest) error {
	if lvs := GetLogicalViewService(); lvs != nil {
		return lvs.ValidateRequest(ctx, req)
	}
	return logicalViewServiceUnavailable(ctx)
}

// PrepareLogicalView prepares a view request with the registered service.
func PrepareLogicalView(ctx context.Context, req *interfaces.ResourceRequest) (*interfaces.PreparedLogicalView, error) {
	lvs := GetLogicalViewService()
	if lvs == nil {
		return nil, logicalViewServiceUnavailable(ctx)
	}
	draft := *req
	draft.SourceMetadata = nil
	prepared, err := lvs.Prepare(ctx, &draft)
	if err != nil {
		return nil, err
	}
	if prepared == nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
			WithErrorDetails("logical view service did not provide a prepared definition")
	}
	switch prepared.LogicalType {
	case interfaces.LogicalType_Derived:
		source, ok := prepared.SourceMetadata["source_resource"].(map[string]any)
		if !ok || len(source) == 0 {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("logical view service did not provide source_resource metadata")
		}
	case interfaces.LogicalType_Query:
		definition, ok := prepared.Definition.(*interfaces.QueryLogicalViewDefinition)
		if !ok || definition == nil || len(definition.SourceResourceIDs) == 0 || slices.Contains(definition.SourceResourceIDs, "") {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_Resource_InternalError).
				WithErrorDetails("logical view service did not provide source resource IDs")
		}
	}
	return prepared, nil
}

// QueryLogicalViewWithPaging queries a view with the registered service.
func QueryLogicalViewWithPaging(ctx context.Context, view *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if lvs := GetLogicalViewService(); lvs != nil {
		return lvs.QueryWithPaging(ctx, view, params)
	}
	return nil, logicalViewServiceUnavailable(ctx)
}
