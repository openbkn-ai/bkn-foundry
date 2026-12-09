// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package conceptkind is the socket extension code plugs additional concept
// kinds into the knowledge-network retrieval (kn_search, search_schema,
// search_instance). A kind is a list of concepts, beyond object and relation
// types, that BKN can search and that points at object types.
//
// What a kind can do, each part optional:
//
//   - Pool: take part in the coarse recall that builds the candidate pool. The
//     object types its candidates point at are completed into the pool like
//     the endpoints of a relation, and the retrieval_config object-type scope
//     restricts the candidates to those that still point at an object type
//     the scope kept. What is left is presented in the answer under the
//     kind's key.
//   - Schema: resolve the kind's concepts for search_schema after the object
//     and relation recall, from the object types that recall produced.
//   - ScopeFlag: the search_scope switch that turns the kind's output on or
//     off in search_schema. A search_scope that enables only extension kinds is
//     valid as long as one of them is registered and licensed.
//
// Nothing here consults the licence at registration time; Kinds lists, on
// every call, only the kinds the licence in force covers, so a binary that is
// linked with an extension but not licensed behaves like one without it.
package conceptkind

import (
	"context"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// PoolRequest is what a Pool recall is asked.
type PoolRequest struct {
	KnID          string
	Query         string
	Limit         int
	ConceptGroups []string
}

// Pool is the candidate set of one kind in one retrieval.
type Pool interface {
	// ObjectTypeRefs are the object type ids the candidates point at, for
	// completion of the object type pool.
	ObjectTypeRefs() []string
	// Restrict keeps the candidates whose object type reachable accepts.
	Restrict(reachable func(objectTypeID string) bool) Pool
	// Present renders the candidates for the answer; objectTypes are the
	// object types of the pool after scoping, for naming.
	Present(knID string, objectTypes []*interfaces.ObjectType) []any
}

// PoolProvider recalls a kind's candidates into the pool.
type PoolProvider interface {
	Recall(ctx context.Context, in PoolRequest) (Pool, error)
}

// SchemaRequest is what a Schema resolution is asked.
type SchemaRequest struct {
	KnID          string
	Query         string
	MaxConcepts   int
	ConceptGroups []string
	// PoolItems are the kind's presented pool items, when it has a Pool.
	PoolItems []any
	// ObjectTypes are the object type items search_schema recalled, in order.
	ObjectTypes []any
}

// SchemaProvider resolves a kind's concepts for search_schema.
type SchemaProvider interface {
	Resolve(ctx context.Context, in SchemaRequest) ([]any, error)
}

// Kind is one extra concept kind.
type Kind struct {
	Capability string
	MinEdition licverify.Edition

	// Key is the response key, for example "action_types".
	Key string
	// ScopeFlag is the search_scope switch, for example "include_action_types".
	// The kind is on unless the request switches it off.
	ScopeFlag string
	// Lead writes the kind's list before the core's concept lists in every
	// answer, for short guidance the Agent should read first and that a client
	// showing only the start of a long answer must still see.
	Lead bool

	Pool   PoolProvider
	Schema SchemaProvider
}

// Allowed reports whether the licence in force covers the kind right now.
func (k Kind) Allowed() bool { return entitlement.AtLeast(k.MinEdition) }

var kinds = socket.New[Kind]("conceptkind")

// Register adds a concept kind. Assembly time only.
func Register(k Kind) {
	if strings.TrimSpace(k.Key) == "" || (k.Pool == nil && k.Schema == nil) {
		panic("conceptkind: Register needs a Key and a Pool or Schema provider")
	}
	kinds.Add(k.Key, k.Capability, k.MinEdition, k)
	if k.Lead {
		interfaces.LeadExtraKey(k.Key)
	}
}

// Active lists the registered kinds the licence covers, ordered by key.
func Active() []Kind {
	all := kinds.All()
	if len(all) == 0 {
		return nil
	}
	out := make([]Kind, 0, len(all))
	for _, k := range all {
		if k.Allowed() {
			out = append(out, k)
		}
	}
	return out
}

// Enabled reports whether the request's search_scope leaves the kind on.
func (k Kind) Enabled(flags map[string]bool) bool {
	if k.ScopeFlag == "" {
		return true
	}
	on, ok := flags[k.ScopeFlag]
	return !ok || on
}
