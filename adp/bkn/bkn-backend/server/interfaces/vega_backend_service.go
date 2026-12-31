// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

// DatasetDocument is one document in a Vega dataset write batch.
type DatasetDocument struct {
	ID       string
	Document map[string]any
}

//go:generate mockgen -source ../interfaces/vega_backend_service.go -destination ../interfaces/mock/mock_vega_backend_service.go

// VegaBackendService defines the business-facing operations provided by vega-backend.
type VegaBackendService interface {
	GetCatalogByID(ctx context.Context, id string) (*Catalog, error)
	CreateCatalog(ctx context.Context, req *CatalogRequest) (*Catalog, error)
	ListLogicalCatalogs(ctx context.Context) ([]*Catalog, error)
	DeleteCatalog(ctx context.Context, id string) error
	ListDatasets(ctx context.Context) ([]*VegaResource, error)
	GetResourceByID(ctx context.Context, id string) (*VegaResource, error)
	GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*VegaResource, error)
	GetResourceSchema(ctx context.Context, id, operation string, isProxyReq bool) (*VegaResource, error)
	HasResourceNamed(ctx context.Context, catalogID, name string) (bool, error)
	CreateResource(ctx context.Context, req *VegaResource) error
	DeleteResource(ctx context.Context, id string) error

	QueryResourceData(ctx context.Context, resourceID string, params *ResourceDataQueryParams) (*DatasetQueryResponse, error)
	WriteDatasetDocument(ctx context.Context, datasetID string, document DatasetDocument) error
	WriteDatasetDocuments(ctx context.Context, datasetID string, documents []DatasetDocument) error
	DeleteDatasetDocumentByID(ctx context.Context, datasetID, docID string) error
	DeleteDatasetDocumentsByQuery(ctx context.Context, datasetID string, filterCondition map[string]any) error

	QueryConceptDatasetData(ctx context.Context, params *ResourceDataQueryParams) (*DatasetQueryResponse, error)
	WriteConceptDatasetDocument(ctx context.Context, document DatasetDocument) error
	WriteConceptDatasetDocuments(ctx context.Context, documents []DatasetDocument) error
	DeleteConceptDatasetDocumentByID(ctx context.Context, docID string) error
	DeleteConceptDatasetDocumentsByIDs(ctx context.Context, docIDs []string) error
	DeleteConceptDatasetDocumentsByQuery(ctx context.Context, filterCondition map[string]any) error
}
