// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

// Router keeps the two archive populations isolated while preserving one small
// archive workflow and task store.
type Router struct {
	Log   Source
	Trace Source
}

// TraceBundleSource keeps the core Interaction package and its OpenSearch
// technical traces in one frozen archive unit.  It never recalculates a time
// window during cleanup: the enriched candidate is the cleanup contract.
type TraceBundleSource struct {
	Core      Source
	Technical TraceTechnicalStore
}

type TraceTechnicalStore interface {
	Enrich(context.Context, []Candidate) ([]Candidate, error)
	Purge(context.Context, []Candidate) error
}

// Production core stores can guard technical cleanup with the same SQL source
// fence used for interaction cleanup. Other implementations keep their existing
// synchronous contract.
type guardedBatchTraceCoreCleanup interface {
	PurgeTraceArchiveCore(context.Context, []Candidate, func(context.Context, []Candidate, func([]string) ([]string, error)) error) error
}

type guardedBatchTraceTechnicalCleanup interface {
	PurgeArchiveBatch(context.Context, []Candidate, func([]string) ([]string, error)) error
}

func (source TraceBundleSource) Freeze(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) ([]Candidate, error) {
	batch, err := source.FreezeBatch(ctx, kind, archiveRange)
	if err != nil {
		return nil, err
	}
	if batch.EligibleCount != len(batch.Candidates) {
		return nil, ErrIncompleteCandidates
	}
	return batch.Candidates, nil
}

func (source TraceBundleSource) Count(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) (int, error) {
	counter, ok := source.Core.(CandidateCounter)
	if !ok {
		return 0, fmt.Errorf("trace archive source does not support candidate count")
	}
	return counter.Count(ctx, kind, archiveRange)
}

func (source TraceBundleSource) Purge(ctx context.Context, kind observabilityvo.ArchiveKind, candidates []Candidate) error {
	if source.Technical != nil {
		if core, ok := source.Core.(guardedBatchTraceCoreCleanup); ok {
			technical, ok := source.Technical.(guardedBatchTraceTechnicalCleanup)
			if !ok {
				return ErrIncompleteCandidates
			}
			return core.PurgeTraceArchiveCore(ctx, candidates, technical.PurgeArchiveBatch)
		}
		if err := source.Technical.Purge(ctx, candidates); err != nil {
			return err
		}
	}
	return source.Core.Purge(ctx, kind, candidates)
}

func (router Router) source(kind observabilityvo.ArchiveKind) (Source, error) {
	if kind == observabilityvo.ArchiveKindLog && router.Log != nil {
		return router.Log, nil
	}
	if kind == observabilityvo.ArchiveKindTrace && router.Trace != nil {
		return router.Trace, nil
	}
	return nil, fmt.Errorf("archive source for %s is unavailable", kind)
}

func (router Router) Freeze(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) ([]Candidate, error) {
	source, err := router.source(kind)
	if err != nil {
		return nil, err
	}
	return source.Freeze(ctx, kind, archiveRange)
}

func (router Router) Count(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) (int, error) {
	source, err := router.source(kind)
	if err != nil {
		return 0, err
	}
	if counter, ok := source.(CandidateCounter); ok {
		return counter.Count(ctx, kind, archiveRange)
	}
	candidates, err := source.Freeze(ctx, kind, archiveRange)
	return len(candidates), err
}

func (router Router) Purge(ctx context.Context, kind observabilityvo.ArchiveKind, candidates []Candidate) error {
	source, err := router.source(kind)
	if err != nil {
		return err
	}
	return source.Purge(ctx, kind, candidates)
}

func (router Router) FreezeBatch(ctx context.Context, kind observabilityvo.ArchiveKind, window observabilityvo.ArchiveRange) (Batch, error) {
	source, err := router.source(kind)
	if err != nil {
		return Batch{}, err
	}
	if batchSource, ok := source.(BatchSource); ok {
		return batchSource.FreezeBatch(ctx, kind, window)
	}
	candidates, err := source.Freeze(ctx, kind, window)
	return Batch{Candidates: candidates, EligibleCount: len(candidates)}, err
}
