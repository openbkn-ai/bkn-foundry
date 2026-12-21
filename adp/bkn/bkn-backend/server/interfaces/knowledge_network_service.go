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

//go:generate mockgen -source ../interfaces/knowledge_network_service.go -destination ../interfaces/mock/mock_knowledge_network_service.go
type KNService interface {
	CheckKNExistByID(ctx context.Context, knID string, branch string) (string, bool, error)
	CheckKNExistByName(ctx context.Context, knName string, branch string) (string, bool, error)
	// ResolveKNReadAccess returns full access when the caller can read the network
	// detail, navigation-only access when a visible child exposes only the shell,
	// and forbidden when neither condition is met. The network must already exist.
	ResolveKNReadAccess(ctx context.Context, knID string, branch string) (KNReadAccessMode, error)
	CreateKN(ctx context.Context, kn *KN, mode string, strictMode bool) (string, error)
	ListKNs(ctx context.Context, query KNsQueryParams) ([]*KN, int, error)
	ListAuthorizationResources(ctx context.Context, query AuthorizationResourcesQuery) ([]*AuthorizationResource, int, error)
	GetKNByID(ctx context.Context, knID string, branch string, mode string) (*KN, error)
	// ExportKNForProjection reads exactly one current main-branch network after
	// the HTTP boundary has verified a ProjectionReadGrant.
	ExportKNForProjection(ctx context.Context, knID string) (*KN, error)
	UpdateKN(ctx context.Context, tx *sql.Tx, kn *KN, strictMode bool) error
	UpdateKNDetail(ctx context.Context, knID string, branch string, detail string) error
	DeleteKN(ctx context.Context, kn *KN) error
	FinalizeKNProxyDeletion(ctx context.Context, knID string) error
	GetKNProxy(ctx context.Context, knID string) (*KNProxyAccount, error)
	GetGovernedKNProxy(ctx context.Context, knID string) (*KNProxyGovernanceView, error)
	ListGovernedKNProxies(ctx context.Context) (*KNProxyAccountList, error)
	ResolveKNProxyBinding(ctx context.Context, knID string, binding KNProxyBinding) (*KNProxyAccount, error)
	PlanKNProxySync(ctx context.Context, knID string) (*KNProxySyncPlan, error)
	RetryKNProxySync(ctx context.Context, knID string) (*KNProxyAccount, error)
	ReconcileKNProxies(ctx context.Context, requestedBy string) (*KNProxyReconcileReport, error)

	GetStatByKN(ctx context.Context, kn *KN) (*Statistics, error)
	GetRelationTypePaths(ctx context.Context, query RelationTypePathsBaseOnSource) ([]RelationTypePath, error)
	ListOverviewGraph(ctx context.Context, knID string, query OverviewGraphQuery) (*OverviewGraph, error)

	ListKnSrcs(ctx context.Context, query KNsQueryParams) ([]PermissionResource, int, error)

	// ValidateKN validates knowledge-network dependency existence only and does not persist data. mode matches the
	// import mode of CreateKN so name/ID and persistence-conflict semantics stay aligned.
	ValidateKN(ctx context.Context, kn *KN, strictMode bool, mode string) error

	// GetKNNamesByIDs gets knowledge-network names in batches by ID for object-level authorization pages. It bypasses
	// authorization filtering, skips missing IDs, and returns empty entries for empty IDs.
	GetKNNamesByIDs(ctx context.Context, ids []string) (*KNBatchNamesResp, error)

	// GetKNMCPIgnoreLocalIndex reports whether MCP instance queries on the network skip the
	// local index. It bypasses authorization: the query routes call it after they have
	// authorized the query itself. A missing network reads as false.
	GetKNMCPIgnoreLocalIndex(ctx context.Context, knID string) (bool, error)
}
