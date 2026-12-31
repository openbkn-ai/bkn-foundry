// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"database/sql"
)

// ResourceService defines resource business logic interface.
//
//go:generate mockgen -source ../interfaces/resource_service.go -destination ../interfaces/mock/mock_resource_service.go
type ResourceService interface {
	// Create creates a user-defined Dataset or logical view after catalog authorization.
	Create(ctx context.Context, req *CreateResourceRequest) (*Resource, error)
	// Preview 根据当前完整配置预览草稿，不持久化。
	Preview(ctx context.Context, req *CreateResourceRequest) (*ResourcePreview, error)
	// Get retrieves a Resource by ID.
	GetByID(ctx context.Context, id string) (*Resource, error)
	// GetByIDs retrieves Resources by IDs. Callers must provide unique IDs;
	// includeRowCount controls whether source metadata counts and dataset document counts are included.
	GetByIDs(ctx context.Context, ids []string, includeRowCount bool) ([]*Resource, error)
	// List lists resource summaries with filters.
	List(ctx context.Context, params ResourcesQueryParams) ([]*ResourceSummary, int64, error)
	// Update 按 req.ID 更新资源。
	Update(ctx context.Context, req *UpdateResourceRequest) error
	// SetEnabled enables or disables a Resource without changing its discovery status or metadata.
	SetEnabled(ctx context.Context, id string, enabled bool) (*Resource, error)
	// UpdateStatus updates a Resource's status.
	UpdateStatus(ctx context.Context, id string, status string, statusMessage string) error
	// UpdateDiscoverStatus updates a Resource's last discover status.
	UpdateDiscoverStatus(ctx context.Context, id string, status string) error
	// DeleteByIDs deletes Resources by IDs. Callers must provide unique IDs;
	// missing resources are skipped when ignoreMissing is true, while onlyIfStale
	// requires every resource to be stale and missing.
	DeleteByIDs(ctx context.Context, ids []string, ignoreMissing, onlyIfStale bool) error

	// ListAuthResourceEntries lists resource authorization entries with filters.
	ListAuthResourceEntries(ctx context.Context, params AuthResourceQueryParams) ([]*AuthResourceEntry, int64, error)

	// CheckExistByCategories checks if Resources exists by catalog ID and categories.
	CheckExistByCategories(ctx context.Context, catalogID string, categories []string) (bool, error)

	// CheckResourcePermission reports whether the caller may perform op on the
	// resource, falling back to the owning catalog exactly as the resource's own
	// endpoints do (#817). Task services use it so a build, discover or semantic
	// task is authorized by the table it belongs to rather than by nothing at all.
	CheckResourcePermission(ctx context.Context, resourceID string, op string) error

	// GetAuthorizedResource checks all requested operations using the summary before loading the full Resource.
	GetAuthorizedResource(ctx context.Context, resourceID string, ops ...string) (*Resource, error)
	// GetAuthorizedResources checks access in ID order using summaries before loading the full batch.
	GetAuthorizedResources(ctx context.Context, ids []string, op string) (map[string]*Resource, error)

	// InternalGetByID retrieves a Resource for internal workers, using tx when provided.
	InternalGetByID(ctx context.Context, tx *sql.Tx, id string) (*Resource, error)
	// InternalList retrieves resource summaries for internal workers without permission filtering.
	InternalList(ctx context.Context, params ResourcesQueryParams) ([]*ResourceSummary, error)
	// InternalGetByIDs retrieves Resources keyed by ID for internal callers without permission filtering.
	InternalGetByIDs(ctx context.Context, ids []string) (map[string]*Resource, error)
	// InternalGetByCatalogID retrieves all Resources under a Catalog for internal callers.
	InternalGetByCatalogID(ctx context.Context, catalogID string) ([]*Resource, error)
	// InternalUpdateLocalIndexName updates only a Resource's local index name for internal workers.
	InternalUpdateLocalIndexName(ctx context.Context, tx *sql.Tx, id, localIndexName string) error
	// InternalPublishLocalIndex publishes a full build only if the Resource version still matches.
	InternalPublishLocalIndex(ctx context.Context, tx *sql.Tx, id, indexName, syncMark string,
		expectedUpdateTime int64) (bool, error)
	// InternalUpdateSemanticMetadata updates only Resource metadata owned by semantic understanding.
	InternalUpdateSemanticMetadata(ctx context.Context, tx *sql.Tx, res *Resource, expectedUpdateTime int64) error
	// InternalUpdateDiscoveryMetadata 仅保存发现元数据。
	InternalUpdateDiscoveryMetadata(ctx context.Context, tx *sql.Tx, res *Resource, expectedUpdateTime int64) error
	// InternalUpdateRowCount 仅写入精确数量及时间；tx 为 nil 时直接写库，不创建、提交或回滚事务。
	InternalUpdateRowCount(ctx context.Context, tx *sql.Tx, res *Resource, count, countTime int64) error
	// InternalCreate creates an already-authorized resource and manages its transaction and failure cleanup.
	InternalCreate(ctx context.Context, req *CreateResourceRequest) (*Resource, error)
	// InternalUpdateStatus updates a Resource status for internal workers within a transaction.
	InternalUpdateStatus(ctx context.Context, tx *sql.Tx, id string, status string, statusMessage string) error
}
