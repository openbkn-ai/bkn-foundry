// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"fmt"
	"strings"
)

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

// IsSingleDocumentID reports whether Vega's delete reads docID as the ID of that one document. It
// takes a comma-separated list of IDs and trims each, so any other ID would name other documents.
func IsSingleDocumentID(docID string) bool {
	return docID != "" && !strings.Contains(docID, ",") && strings.TrimSpace(docID) == docID
}

// VegaIdentity is who a resource call goes out as when its caller resolves
// that itself rather than leaving it to the account and proxy in ctx.
type VegaIdentity struct {
	// Proxy sends the call through Vega's /proxy route.
	Proxy bool
	// Headers builds the call's headers. It runs inside the call's client
	// span, so trace headers it derives name that span as their parent.
	Headers func(ctx context.Context) (map[string]string, error)
}

// VegaRefusal is Vega answering a resource call with a status the call does
// not accept. Body is Vega's raw answer for the caller to map under its own
// disclosure rules; it never enters the error text.
type VegaRefusal struct {
	StatusCode int
	Body       []byte
}

func (e *VegaRefusal) Error() string {
	return fmt.Sprintf("vega answered HTTP %d", e.StatusCode)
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

	// ListLogicalCatalogs lists the logical catalogs the caller may see, with what the caller may do in each.
	ListLogicalCatalogs(ctx context.Context) ([]*Catalog, error)

	// DeleteCatalog deletes a catalog by ID. Vega refuses it with a conflict while the catalog holds Datasets.
	DeleteCatalog(ctx context.Context, id string) error

	// ListDatasets lists the Datasets the caller may see, without their fields.
	ListDatasets(ctx context.Context) ([]*VegaResource, error)

	// GetResourceByID gets resource by ID
	GetResourceByID(ctx context.Context, id string) (*VegaResource, error)

	// GetResourcesByIDs gets several resources in one request; missing ids are left out of the result.
	GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*VegaResource, error)

	// GetResourceSchema gets the minimal schema view after checking the exact operation.
	GetResourceSchema(ctx context.Context, id, operation string, isProxyReq bool) (*VegaResource, error)

	// HasResourceNamed reports whether a catalog has a resource of exactly this name that the caller may see.
	HasResourceNamed(ctx context.Context, catalogID, name string) (bool, error)

	// CreateResource creates a new resource
	CreateResource(ctx context.Context, req *VegaResource) error

	// DeleteResource deletes a resource by ID
	DeleteResource(ctx context.Context, id string) error

	// QueryResourceData reads Vega resource data using the caller and optional proxy from ctx.
	QueryResourceData(ctx context.Context, resourceID string, params *ResourceDataQueryParams, isProxyReq bool) (*DatasetQueryResponse, error)

	// CloseResourceDataCursor releases a cursor of QueryResourceData before its last page,
	// under the same identity that opened it. A cursor already gone is not an error.
	CloseResourceDataCursor(ctx context.Context, cursor string, isProxyReq bool) error

	// The ...As calls send as the given identity and hand failures back
	// unmapped, for callers with their own identity and error rules: Vega's
	// refusal as a *VegaRefusal, a request that got no answer wrapping its
	// cause, and an identity that cannot be built as Headers returned it.
	GetResourceSchemaAs(ctx context.Context, id, operation string, as VegaIdentity, schema any) error
	QueryResourceDataAs(ctx context.Context, resourceID string, params *ResourceDataQueryParams, as VegaIdentity) (*DatasetQueryResponse, error)
	CloseResourceDataCursorAs(ctx context.Context, cursor string, as VegaIdentity) error
	// WriteDatasetDocumentAs writes the whole document docID, replacing one already there.
	WriteDatasetDocumentAs(ctx context.Context, datasetID, docID string, document map[string]any, as VegaIdentity) error
	// DeleteDatasetDocumentAs deletes the document docID, for which IsSingleDocumentID must hold.
	DeleteDatasetDocumentAs(ctx context.Context, datasetID, docID string, as VegaIdentity) error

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
