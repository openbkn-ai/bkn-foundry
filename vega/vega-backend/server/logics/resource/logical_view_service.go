// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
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
func ValidateLogicalViewRequest(ctx context.Context, req *interfaces.CreateResourceRequest) error {
	if lvs := GetLogicalViewService(); lvs != nil {
		return lvs.ValidateRequest(ctx, req)
	}
	return logicalViewServiceUnavailable(ctx)
}

func logicalViewUpdateDraft(current *interfaces.Resource, req *interfaces.UpdateResourceRequest) *interfaces.CreateResourceRequest {
	metadata := req.EntityMetadata
	metadata.ID = current.ID
	return &interfaces.CreateResourceRequest{
		EntityMetadata:        metadata,
		CatalogID:             current.CatalogID,
		Category:              current.Category,
		LogicalType:           current.LogicalType,
		SchemaDefinition:      req.SchemaDefinition,
		IndexConfig:           req.IndexConfig,
		LogicalViewDefinition: req.LogicalViewDefinition,
	}
}

// PrepareLogicalView prepares a view request with the registered service.
func PrepareLogicalView(ctx context.Context, req *interfaces.CreateResourceRequest) (*interfaces.PreparedLogicalView, error) {
	lvs := GetLogicalViewService()
	if lvs == nil {
		return nil, logicalViewServiceUnavailable(ctx)
	}
	return prepareLogicalView(ctx, lvs, req)
}

func prepareLogicalView(ctx context.Context, lvs interfaces.LogicalViewService, req *interfaces.CreateResourceRequest) (*interfaces.PreparedLogicalView, error) {
	draft := *req
	draft.SourceMetadata = nil
	return lvs.Prepare(ctx, &draft)
}

// QueryLogicalViewWithPaging queries a view with the registered service.
func QueryLogicalViewWithPaging(ctx context.Context, view *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	if lvs := GetLogicalViewService(); lvs != nil {
		return lvs.QueryWithPaging(ctx, view, params)
	}
	return nil, logicalViewServiceUnavailable(ctx)
}
