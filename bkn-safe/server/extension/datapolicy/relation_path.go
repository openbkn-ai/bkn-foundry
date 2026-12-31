// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package datapolicy

import (
	"context"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
)

// RelationPath identifies a published, directed path inside the target knowledge
// network. The last edge must reach the object being authorized. Version binds
// the approved model, relation definitions and actual resource field types.
type RelationPath struct {
	StartObjectTypeID string         `json:"start_object_type_id"`
	StartProperty     string         `json:"start_property"`
	StartType         string         `json:"start_type"`
	Edges             []RelationEdge `json:"edges"`
	Strategy          string         `json:"strategy,omitempty"`
	Version           string         `json:"version,omitempty"`
}

type RelationEdge struct {
	RelationTypeID string `json:"relation_type_id"`
	Direction      string `json:"direction"`
}

type RelationPathRequest struct {
	ObjectTypeRef string       `json:"object_type_ref"`
	Property      string       `json:"property"`
	Type          string       `json:"type"`
	Path          RelationPath `json:"path"`
	Values        []string     `json:"values,omitempty"`
	RowBudget     int          `json:"row_budget,omitempty"`
	ValidateOnly  bool         `json:"validate_only,omitempty"`
}

type RelationPathResponse struct {
	Relation *relationfilter.Filter `json:"relation,omitempty"`
	Version  string                 `json:"version"`
	RowsRead int                    `json:"rows_read,omitempty"`
	Values   []string               `json:"values,omitempty"`
}

// RelationPathResolver runs only on the trusted BKN service-to-service route.
// At runtime actor is the publisher of the immutable permission configuration.
// The final effective row filter never contains a backend-specific expression.
type RelationPathResolver interface {
	ResolveRelationPath(context.Context, string, RelationPathRequest) (RelationPathResponse, error)
}

type relationPathsKey struct{}

func WithRelationPaths(ctx context.Context, resolver RelationPathResolver) context.Context {
	return context.WithValue(ctx, relationPathsKey{}, resolver)
}

func RelationPathsFromContext(ctx context.Context) RelationPathResolver {
	resolver, _ := ctx.Value(relationPathsKey{}).(RelationPathResolver)
	return resolver
}
