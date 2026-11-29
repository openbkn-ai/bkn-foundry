// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knsearch

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/conceptkind"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// extraPool is one registered concept kind's candidates in one retrieval.
type extraPool struct {
	key  string
	pool conceptkind.Pool
}

// recallExtraPools recalls the candidates of every active concept kind that
// takes part in the pool. It is a no-op without an extension.
func (s *localSearchImpl) recallExtraPools(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	config *interfaces.KnSearchConceptRetrievalConfig,
) ([]extraPool, error) {
	var pools []extraPool
	for _, kind := range conceptkind.Active() {
		if kind.Pool == nil {
			continue
		}
		pool, err := kind.Pool.Recall(ctx, conceptkind.PoolRequest{
			KnID: req.KnID, Query: req.Query,
			// The kinds have no limit of their own: the object type limit is
			// of the same magnitude and keeps the configuration surface small.
			Limit:         config.CoarseObjectLimit,
			ConceptGroups: config.ConceptGroups,
		})
		if err != nil {
			s.logger.WithContext(ctx).Errorf("[ConceptRetrieval][Groups] recall of %s failed: %v", kind.Key, err)
			return nil, err
		}
		if pool != nil {
			pools = append(pools, extraPool{key: kind.Key, pool: pool})
		}
	}
	return pools, nil
}

func extraPoolRefs(pools []extraPool) []string {
	var refs []string
	for _, p := range pools {
		refs = append(refs, p.pool.ObjectTypeRefs()...)
	}
	return refs
}

func restrictExtraPools(pools []extraPool, reachable func(string) bool) []extraPool {
	for i := range pools {
		pools[i].pool = pools[i].pool.Restrict(reachable)
	}
	return pools
}

func presentExtraPools(knID string, pools []extraPool, objects []*interfaces.ObjectType) interfaces.ExtraConcepts {
	if len(pools) == 0 {
		return nil
	}
	out := make(interfaces.ExtraConcepts, len(pools))
	for _, p := range pools {
		out[p.key] = p.pool.Present(knID, objects)
	}
	return out
}
