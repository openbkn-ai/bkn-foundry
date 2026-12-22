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

//go:generate mockgen -source ../interfaces/knowledge_network_access.go -destination ../interfaces/mock/mock_knowledge_network_access.go
type KNAccess interface {
	CheckKNExistByID(ctx context.Context, knID string, branch string) (string, bool, error)
	CheckKNExistByName(ctx context.Context, knName string, branch string) (string, bool, error)

	CreateKN(ctx context.Context, tx *sql.Tx, kn *KN) error
	ListKNs(ctx context.Context, query KNsQueryParams) ([]*KN, error)
	GetKNsTotal(ctx context.Context, query KNsQueryParams) (int, error)
	ListAuthorizationResources(ctx context.Context, query AuthorizationResourcesQuery) ([]*AuthorizationResource, int, error)
	GetKNByID(ctx context.Context, knID string, branch string) (*KN, error)
	UpdateKN(ctx context.Context, tx *sql.Tx, kn *KN) error
	UpdateKNDetail(ctx context.Context, tx *sql.Tx, knID string, branch string, detail string) error
	DeleteKN(ctx context.Context, tx *sql.Tx, knID string, branch string) (int64, error)
	// ListKNBranches returns every branch the network has a row on.
	ListKNBranches(ctx context.Context, knID string) ([]string, error)

	GetAllKNs(ctx context.Context) ([]*KN, error)
	GetAllMainBranchKNs(ctx context.Context) (map[string]*KN, error)
	GetNeighborPathsBatch(ctx context.Context, otIDs []string, query RelationTypePathsBaseOnSource) (map[string][]RelationTypePath, error)

	// GetKNNamesByIDs gets knowledge-network names in batches by ID. This lightweight query bypasses authorization
	// filtering and is only used to display names on object-level authorization pages. Missing IDs are skipped and
	// empty IDs return empty entries.
	GetKNNamesByIDs(ctx context.Context, ids []string, branch string) ([]*KNNameEntry, error)
	ListKNChildResourceCandidates(ctx context.Context, knIDs []string, branch string) ([]KNChildResourceCandidate, error)
	// GetKNMCPIgnoreLocalIndex reads whether MCP instance queries on the network's main branch
	// skip the local index. It reads that one column, without authorization; a missing network
	// reads as false.
	GetKNMCPIgnoreLocalIndex(ctx context.Context, knID string) (bool, error)

	ListKnSrcs(ctx context.Context, query KNsQueryParams) ([]PermissionResource, error)
}
