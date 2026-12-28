// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

// The DatasetService defines the dataset business logic interface
//
//go:generate mockgen -source ../interfaces/dataset_service.go -destination ../interfaces/mock/mock_dataset_service.go
type DatasetService interface {
	Create(ctx context.Context, res *Resource) error
	Update(ctx context.Context, res *Resource, previousSchema []*Property) error
	Delete(ctx context.Context, res *Resource) error

	ListDocuments(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	CountDocuments(ctx context.Context, res *Resource) (int64, error)
	// GetDocuments retrieves documents by unique IDs supplied by the caller.
	GetDocuments(ctx context.Context, res *Resource, docIDs []string, ignoreMissing bool) ([]map[string]any, error)
	CreateDocument(ctx context.Context, res *Resource, document map[string]any) (string, error)
	ReplaceDocument(ctx context.Context, res *Resource, docID string, document map[string]any) error
	// DeleteDocuments deletes documents by unique IDs supplied by the caller.
	DeleteDocuments(ctx context.Context, res *Resource, docIDs []string, ignoreMissing bool) error
	// BulkReplaceDocuments 接收调用方已完成 data_write 鉴权的 Dataset。
	BulkReplaceDocuments(ctx context.Context, res *Resource, documents []map[string]any) ([]DocumentWriteResult, error)
	DeleteDocumentsByQuery(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*DeleteByQueryResult, error)
}
