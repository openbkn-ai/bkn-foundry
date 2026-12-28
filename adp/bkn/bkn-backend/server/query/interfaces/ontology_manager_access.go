// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
)

type metricExecutionModelAccessKey struct{}

// WithMetricExecutionModelAccess scopes internal model reads to a published metric's network.
// The model service authorizes these reads with the original caller's query_data permission.
func WithMetricExecutionModelAccess(ctx context.Context, knID string) context.Context {
	return context.WithValue(ctx, metricExecutionModelAccessKey{}, knID)
}

// UsesMetricExecutionModelAccess reports whether a published model read is for metric execution.
func UsesMetricExecutionModelAccess(ctx context.Context, knID, branch string) bool {
	network, _ := ctx.Value(metricExecutionModelAccessKey{}).(string)
	return network != "" && network == knID && branch == MAIN_BRANCH
}

// Request body for retrieving an object subgraph by source, direction, and path length.
type PathsQueryBaseOnSource struct {
	ConceptGroups     []string `json:"concept_groups,omitempty"`
	SourceObjecTypeId string   `json:"source_object_type_id"`
	Direction         string   `json:"direction"`
	PathLength        int      `json:"path_length"`

	KNID string `json:"-"`
	// IncludeTypeInfo bool   `json:"-"`
}

// Relationship-type list query parameters.
type RelationTypesQuery struct {
	// Query by one object-type ID for backward compatibility.
	SourceObjectTypeID string `json:"source_object_type_id,omitempty"`
	TargetObjectTypeID string `json:"target_object_type_id,omitempty"`

	// Query by multiple object-type IDs.
	SourceObjectTypeIDs []string `json:"source_object_type_ids,omitempty"`
	TargetObjectTypeIDs []string `json:"target_object_type_ids,omitempty"`
}

//go:generate mockgen -source ../interfaces/ontology_manager_access.go -destination ../interfaces/mock/mock_ontology_manager_access.go
type OntologyManagerAccess interface {
	GetObjectType(ctx context.Context, knID string, branch string, otId string) (ObjectType, bool, error)
	GetObjectMetricExecutionContext(ctx context.Context, knID string, branch string, metricID string, version int) (*ObjectMetricExecutionContextV1, error)
	GetRelationType(ctx context.Context, knID string, branch string, rtId string) (RelationType, bool, error)
	GetActionType(ctx context.Context, knID string, branch string, atId string) (ActionType, map[string]any, bool, error)
	GetRelationTypePathsBaseOnSource(ctx context.Context, knID string, branch string, query PathsQueryBaseOnSource) ([]RelationTypePath, error)
	ListRelationTypes(ctx context.Context, knID string, branch string, query RelationTypesQuery) ([]RelationType, error)
	// RunCypher runs a read-only Cypher statement in a network as the account in ctx, through the
	// internal route of bkn-backend. The statement is planned and authorized there like any
	// other Cypher query, so the caller's own permissions decide what it reads.
	RunCypher(ctx context.Context, knID string, branch string, query *CypherQueryRequest) (*CypherQueryResult, error)
	// MCPIgnoresLocalIndex reports whether the network's MCP instance queries read the data
	// sources instead of the local index. It does no authorization of its own: callers ask
	// for a query they have already authorized. A missing network reads as false.
	MCPIgnoresLocalIndex(ctx context.Context, knID string) (bool, error)
	// GetAccountNames fills in the display names of accounts that carry an ID and a type. An
	// account the directory does not know keeps the name it came with.
	GetAccountNames(ctx context.Context, accounts []*AccountInfo) error
}
