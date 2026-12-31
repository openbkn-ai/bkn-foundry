// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"

	bkninterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// Resource data reads share bkn-backend's Vega wire types.
type (
	DatasetQueryResponse       = bkninterfaces.DatasetQueryResponse
	ResourceDataPagingResponse = bkninterfaces.ResourceDataPagingResult
	ResourceDataPagingRequest  = bkninterfaces.ResourceDataPagingRequest
	ResourceDataPagingMode     = bkninterfaces.ResourceDataPagingMode
	ResourceDataQueryParams    = bkninterfaces.ResourceDataQueryParams
)

const (
	ResourceDataPagingModeSingle = bkninterfaces.ResourceDataPagingModeSingle
	ResourceDataPagingModeCursor = bkninterfaces.ResourceDataPagingModeCursor
)

// ResourceSchemaResponse is the restricted subset of Vega resource detail
// that ontology-query may expose in an object-type context.
type ResourceSchemaResponse struct {
	// Category is the resource's kind, for internal reads only.
	Category             string                         `json:"category,omitempty"`
	SchemaDefinition     []map[string]any               `json:"schema_definition"`
	EffectivePermissions map[string]PropertyAccessLevel `json:"effective_permissions,omitempty"`
}

//go:generate mockgen -source vega_backend_access.go -destination mock/mock_vega_backend_access.go -package mock_interfaces
type VegaBackendAccess interface {
	GetResourceSchema(ctx context.Context, resourceID string) (*ResourceSchemaResponse, error)
	QueryResourceData(ctx context.Context, resourceID string, params *ResourceDataQueryParams) (*DatasetQueryResponse, error)
	// WriteDatasetRow writes the whole row docID of a dataset, replacing one already there, and
	// DeleteDatasetRow deletes it. Both go out as the proxy bound to write that dataset, or as
	// the caller on the draft and history versions.
	WriteDatasetRow(ctx context.Context, resourceID, docID string, row map[string]any) error
	DeleteDatasetRow(ctx context.Context, resourceID, docID string) error
}
