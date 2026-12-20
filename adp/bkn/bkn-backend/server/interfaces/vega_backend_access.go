// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

// Vega raw-query format and paging constants.
const (
	VEGA_QUERY_FORMAT_SQL = "sql"

	// VEGA_PAGING_MODE_SINGLE asks vega-backend for one page rather than a
	// cursor session, which is what a compiled statement with its own LIMIT
	// needs.
	VEGA_PAGING_MODE_SINGLE = "single"
)

// RawQueryColumn describes one projected column of a raw query result.
type RawQueryColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// RawQueryRequest is a read-only SQL query submitted to vega-backend. Table
// references are placeholders of the form {{<resource_id>}} that vega expands
// into physical names after checking the caller may read each one.
// SQL uses Vega's shared parser; the Catalog selects the output dialect.
type RawQueryRequest struct {
	Query           string                    `json:"query"`
	QueryFormat     string                    `json:"query_format"`
	Paging          ResourceDataPagingRequest `json:"paging"`
	QueryTimeoutSec int                       `json:"query_timeout_sec,omitzero"`
	NeedTotal       bool                      `json:"need_total,omitzero"`
}

// RawQueryResponse carries the projected columns alongside the rows so a
// caller can map physical column names back to what the query asked for.
type RawQueryResponse struct {
	Columns    []RawQueryColumn          `json:"columns"`
	Entries    []map[string]any          `json:"entries"`
	TotalCount int64                     `json:"total_count"`
	Paging     *ResourceDataPagingResult `json:"paging,omitzero"`
}

// VegaBackendAccess calls Vega's internal API. A true isProxyReq selects a
// delegated route and requires a proxy account in ctx.
//
//go:generate mockgen -source ../interfaces/vega_backend_access.go -destination ../interfaces/mock/mock_vega_backend_access.go
type VegaBackendAccess interface {
	// GetCatalogByID gets catalog by ID
	GetCatalogByID(ctx context.Context, id string) (*Catalog, error)

	// CreateCatalog creates a new catalog
	CreateCatalog(ctx context.Context, req *CatalogRequest) (*Catalog, error)

	// GetResourceByID gets resource by ID
	GetResourceByID(ctx context.Context, id string) (*VegaResource, error)

	// GetResourcesByIDs gets several resources in one request; missing ids are left out of the result.
	GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*VegaResource, error)

	// GetResourceSchema gets the minimal schema view after checking the exact operation.
	GetResourceSchema(ctx context.Context, id, operation string, isProxyReq bool) (*VegaResource, error)

	// CreateResource creates a new resource
	CreateResource(ctx context.Context, req *VegaResource) error

	// DeleteResource deletes a resource by ID
	DeleteResource(ctx context.Context, id string) error

	// QueryResourceData reads Vega resource data using the caller and optional proxy from ctx.
	QueryResourceData(ctx context.Context, resourceID string, params *ResourceDataQueryParams, isProxyReq bool) (*DatasetQueryResponse, error)

	// CloseResourceDataCursor releases a cursor of QueryResourceData before its last page,
	// under the same identity that opened it. A cursor already gone is not an error.
	CloseResourceDataCursor(ctx context.Context, cursor string, isProxyReq bool) error

	// RawQuery runs a read-only statement using the caller and optional managed proxy from ctx.
	RawQuery(ctx context.Context, req *RawQueryRequest, isProxyReq bool) (*RawQueryResponse, error)

	// WriteDatasetDocument writes one document to a dataset.
	WriteDatasetDocument(ctx context.Context, datasetID, docID string, document map[string]any, isProxyReq bool) error

	// DeleteDatasetDocumentByID deletes a document by ID from dataset
	DeleteDatasetDocumentByID(ctx context.Context, datasetID string, docID string, isProxyReq bool) error
	// DeleteDatasetDocumentsByIDs deletes a batch and tolerates missing documents.
	DeleteDatasetDocumentsByIDs(ctx context.Context, datasetID string, docIDs []string, isProxyReq bool) error

	// DeleteDatasetDocumentsByQuery deletes documents by query condition from dataset
	DeleteDatasetDocumentsByQuery(ctx context.Context, datasetID string, filterCondition map[string]any, isProxyReq bool) error
}
