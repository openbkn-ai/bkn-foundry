// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
)

const (
	conceptCleanupBatchLimit   = 10
	conceptCleanupBatchTimeout = 2 * time.Second
	conceptCleanupRoundLimit   = 50
	conceptCleanupRoundTimeout = 10 * time.Second
)

type conceptOrphan struct {
	kind string
	id   string
}

type conceptCleanupScope struct {
	branch     knBranch
	candidates []conceptOrphan
}

func findConceptOrphans[T any](kind string, definitions, indexed map[string]T) []conceptOrphan {
	var missing []conceptOrphan
	for id := range indexed {
		if _, exists := definitions[id]; !exists && id != "" {
			missing = append(missing, conceptOrphan{kind: kind, id: id})
			if len(missing) == conceptCleanupRoundLimit {
				break
			}
		}
	}
	slices.SortFunc(missing, func(a, b conceptOrphan) int {
		return cmp.Compare(a.id, b.id)
	})
	return missing
}

func (cs *ConceptSyncer) reconcileConceptOrphans(ctx context.Context, scopes []conceptCleanupScope) {
	if len(scopes) == 0 || cs.knva == nil || cs.db == nil {
		return
	}
	compareBranch := func(a, b knBranch) int {
		return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(a.branch, b.branch))
	}
	slices.SortFunc(scopes, func(a, b conceptCleanupScope) int {
		return compareBranch(a.branch, b.branch)
	})
	start, found := slices.BinarySearchFunc(scopes, cs.cleanupAfter, func(a conceptCleanupScope, b knBranch) int {
		return compareBranch(a.branch, b)
	})
	if found {
		start++
	}
	// Give each branch a turn before it can consume a second batch. Resume after
	// the last attempt next round even if it failed or that branch no longer exists.
	scopes = slices.Concat(scopes[start:], scopes[:start])
	remaining := conceptCleanupRoundLimit
	deadline := time.Now().Add(conceptCleanupRoundTimeout)
	for len(scopes) > 0 && remaining > 0 && ctx.Err() == nil {
		timeLeft := time.Until(deadline)
		if timeLeft <= 0 {
			break
		}
		scope := scopes[0]
		scopes = scopes[1:]
		size := min(conceptCleanupBatchLimit, remaining, len(scope.candidates))
		batchCtx, cancel := context.WithTimeout(ctx, min(conceptCleanupBatchTimeout, timeLeft))
		deleted, err := cs.deleteConceptOrphanBatch(batchCtx, scope.branch, scope.candidates[:size])
		cancel()
		cs.cleanupAfter = scope.branch
		remaining -= size
		if err != nil {
			logger.Warnf("Concept index cleanup failed for network %s branch %s: %v", scope.branch.id, scope.branch.branch, err)
		}
		logger.Infof("Concept index cleanup for network %s branch %s: checked=%d deleted=%d",
			scope.branch.id, scope.branch.branch, size, deleted)
		if size < len(scope.candidates) {
			scope.candidates = scope.candidates[size:]
			scopes = append(scopes, scope)
		}
	}
}

func (cs *ConceptSyncer) deleteConceptOrphanBatch(ctx context.Context, kn knBranch, candidates []conceptOrphan) (int, error) {
	tx, err := cs.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	// Definition writers take this same network lock before changing SQL or Vega.
	exists, err := cs.knva.LockNetwork(ctx, tx, kn.id, true)
	if err != nil || !exists {
		return 0, err
	}
	state, err := cs.knva.GetState(ctx, tx, kn.id, false)
	if err != nil || state != nil {
		return 0, err
	}

	var confirmed []conceptOrphan
	var objectIDs []string
	for start := 0; start < len(candidates); {
		kind := candidates[start].kind
		end := start
		var ids []string
		for end < len(candidates) && candidates[end].kind == kind {
			ids = append(ids, candidates[end].id)
			end++
		}
		existing, err := cs.knva.DefinitionRevisionsInTx(ctx, tx, kind, kn.id, kn.branch, ids)
		if err != nil {
			return 0, err
		}
		for _, candidate := range candidates[start:end] {
			if _, live := existing[candidate.id]; live {
				continue
			}
			confirmed = append(confirmed, candidate)
			if kind == interfaces.MODULE_TYPE_OBJECT_TYPE {
				objectIDs = append(objectIDs, candidate.id)
			}
		}
		start = end
	}

	ctx = conceptSyncVegaContext(ctx)
	// Keep object documents as retry candidates if removing their properties fails.
	var cleanupErr error
	propertyErr := object_type.DeletePropertyIndex(ctx, cs.vbs, kn.id, kn.branch, objectIDs)
	if propertyErr != nil {
		cleanupErr = fmt.Errorf("delete orphan property documents: %w", propertyErr)
	}
	docIDs := make([]string, 0, len(confirmed))
	for _, candidate := range confirmed {
		if propertyErr != nil && candidate.kind == interfaces.MODULE_TYPE_OBJECT_TYPE {
			continue
		}
		docIDs = append(docIDs, interfaces.GenerateConceptDocuemtnID(kn.id, candidate.kind, candidate.id, kn.branch))
	}
	if len(docIDs) == 0 {
		return 0, cleanupErr
	}
	if err := ctx.Err(); err != nil {
		return 0, errors.Join(cleanupErr, err)
	}
	if err := cs.vbs.DeleteConceptDatasetDocumentsByIDs(ctx, docIDs); err != nil {
		return 0, errors.Join(cleanupErr, fmt.Errorf("delete orphan concept documents %v: %w", docIDs, err))
	}
	return len(docIDs), cleanupErr
}
