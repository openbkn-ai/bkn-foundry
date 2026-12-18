// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

// ResourceDataService defines resource data query behavior.
//
//go:generate mockgen -source ../interfaces/resource_data_service.go -destination ../interfaces/mock/mock_resource_data_service.go
type ResourceDataService interface {
	// QueryByID authorizes, loads and validates a resource-data request before executing it.
	QueryByID(ctx context.Context, resourceID string, params *ResourceDataQueryParams) (result *ResourceDataQueryResult, category string, err error)
	// QueryWithPaging queries resource data and returns cursor paging state when supported.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// QueryLocalIndexWithPaging reads the published index after the logical-view service authorizes the query.
	QueryLocalIndexWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// QuerySourcePage executes one physical resource page after the enclosing view has been authorized.
	// It does not check permissions or manage cursor sessions.
	// Execution errors retain their original types and condition origins for view mapping at the public boundary.
	QuerySourcePage(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
}
