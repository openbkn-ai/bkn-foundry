// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

type streamedTraceSource interface {
	StreamTraceArchive(context.Context, string, time.Time, io.Writer) (Candidate, error)
	PurgeStreamedTrace(context.Context, Candidate) error
}

type chunkedTraceObjectStore interface {
	ChunkObjectStore
	TraceArchiveManifestRef(jobID string) string
}

const traceChunkStage = "chunked_trace_staging"

func (service *Service) stageChunkedTrace(ctx context.Context, job Job, create bool) (Job, error) {
	source, ok := service.source.(streamedTraceSource)
	objects, hasObjects := service.objectStore.(chunkedTraceObjectStore)
	if !ok || !hasObjects || !service.chunkedTraceWrites || job.BatchProgress == nil || len(job.CandidateIDs) != 1 {
		return job, ErrIncompleteCandidates
	}
	if create {
		job.ManifestRef = objects.TraceArchiveManifestRef(job.ID)
		if err := service.store.Create(job); err != nil {
			return Job{}, err
		}
	}
	reader, writer := io.Pipe()
	produced := make(chan Candidate, 1)
	go func() {
		candidate, err := source.StreamTraceArchive(ctx, job.CandidateIDs[0], job.Range.To, writer)
		produced <- candidate
		_ = writer.CloseWithError(err)
	}()
	digest, err := WriteChunkedTrace(ctx, objects, job, reader)
	_ = reader.CloseWithError(err)
	candidate := <-produced
	if errors.Is(err, ErrArchivePayloadTooLarge) {
		var blocked *PayloadBudgetError
		if !errors.As(err, &blocked) {
			budget := int64(maxArchiveChunks) * maxArchiveChunkBytes
			err = &PayloadBudgetError{InteractionID: job.CandidateIDs[0], Stage: "chunked_bytes", Actual: budget + 1, Limit: budget, Unit: "bytes", AtLeast: true}
		}
	}
	if err != nil {
		job.ErrorMessage = "large Trace archive staging failed; source data has been retained"
		job.UpdatedAt = service.now().UTC()
		return job, errors.Join(err, service.store.Update(job))
	}
	if candidate.ID != job.CandidateIDs[0] || candidate.OccurredAt.IsZero() || !candidate.OccurredAt.Before(job.Range.To) || len(candidate.Payload) == 0 {
		return job, ErrIncompleteCandidates
	}
	job.Candidates = []Candidate{candidate}
	job.Status = observabilityvo.ArchiveStatusCleanupIncomplete
	job.ErrorMessage = ""
	job.UpdatedAt = service.now().UTC()
	job.BatchProgress.Stage = "cleanup"
	job.BatchProgress.ChunkedSHA256 = digest
	job.BatchProgress.VerifiedCount = 1
	if err := service.store.Update(job); err != nil {
		return Job{}, err
	}
	return service.cleanBatch(ctx, job)
}

func (service *Service) startChunkedTrace(ctx context.Context, runID string, window observabilityvo.ArchiveRange, blocked *PayloadBudgetError, eligible, number, cleaned int) (Job, error) {
	if eligible < 1 {
		return Job{}, ErrIncompleteCandidates
	}
	job := newJob(observabilityvo.ArchiveKindTrace, window, nil, service.now().UTC())
	job.ID = fmt.Sprintf("%s_%06d", runID, number)
	job.CandidateIDs = []string{blocked.InteractionID}
	job.CandidateCount = 1
	job.BatchProgress = &BatchProgress{
		Stage: traceChunkStage, RunID: runID, BatchNumber: number,
		CleanedInRun: cleaned, EligibleAtSelection: eligible, RemainingAtSelection: eligible - 1,
	}
	return service.stageChunkedTrace(ctx, job, true)
}

// finishChunkedRetention records a bounded source/destination rejection and
// marks the staging checkpoint settled, so a restarted worker can advance.
func (service *Service) finishChunkedRetention(ctx context.Context, job Job, blocked *PayloadBudgetError) (Job, error) {
	if blocked.InteractionID == "" {
		blocked.InteractionID = job.CandidateIDs[0]
	}
	if blocked.InteractionID != job.CandidateIDs[0] {
		return job, ErrIncompleteCandidates
	}
	if !slices.Contains(ExcludedCandidates(ctx), blocked.InteractionID) {
		if retained, err := service.retainOversized(ctx, blocked); err != nil || !retained {
			return job, errors.Join(err, ErrIncompleteCandidates)
		}
	}
	job.ManifestRef = ""
	job.CandidateCount = 0
	job.BatchProgress.Stage = ""
	job.BatchProgress.Blocked = blocked
	job.ErrorMessage = blocked.Error()
	job.UpdatedAt = service.now().UTC()
	return job, service.store.Update(job)
}

func verifyChunkedTraceCleanup(ctx context.Context, store ReadStore, job Job) error {
	digest := job.BatchProgress.ChunkedSHA256
	if !validArchiveHash(digest) || len(job.Candidates) != 1 || len(job.CandidateIDs) != 1 ||
		job.Candidates[0].ID != job.CandidateIDs[0] || job.Candidates[0].ID == "" {
		return errCleanupRecoveryState
	}
	manifest, err := readArchiveManifest(ctx, store, job)
	if err != nil {
		return err
	}
	if manifest.Format != chunkedTraceArchiveV1 || manifest.Hash != digest {
		return errors.New("chunked trace archive differs from the saved checkpoint")
	}
	_, err = io.Copy(io.Discard, newChunkedArchiveReader(ctx, store, job, manifest))
	return err
}

type streamedTraceCheckpoint struct {
	Core      json.RawMessage `json:"core"`
	TraceIDs  []string        `json:"trace_ids,omitempty"`
	Technical json.RawMessage `json:"technical,omitempty"`
}

type guardedTraceCoreCleanup interface {
	PurgeStreamedArchiveCore(context.Context, Candidate, []string, func(context.Context, []string) error) error
}

func (source TraceBundleSource) StreamTraceArchive(ctx context.Context, id string, cutoff time.Time, output io.Writer) (Candidate, error) {
	core, ok := source.Core.(StreamedTraceCoreSource)
	if !ok {
		return Candidate{}, ErrIncompleteCandidates
	}
	state, err := core.StreamArchiveCore(ctx, id, cutoff, output)
	if err != nil {
		return Candidate{}, err
	}
	checkpoint := streamedTraceCheckpoint{Core: state.CleanupPayload, TraceIDs: state.TraceIDs}
	if len(state.TraceIDs) != 0 {
		technical, ok := source.Technical.(StreamedTraceTechnicalSource)
		if !ok {
			return Candidate{}, ErrIncompleteCandidates
		}
		checkpoint.Technical, err = technical.StreamArchiveTechnical(ctx, id, state.TraceIDs, output)
		if err != nil {
			return Candidate{}, err
		}
	}
	frozen, err := json.Marshal(checkpoint)
	if err != nil {
		return Candidate{}, err
	}
	if _, err := io.WriteString(output, "}\n"); err != nil {
		return Candidate{}, err
	}
	return Candidate{ID: id, OccurredAt: state.OccurredAt, Payload: frozen}, nil
}

func (source TraceBundleSource) PurgeStreamedTrace(ctx context.Context, candidate Candidate) error {
	core, ok := source.Core.(guardedTraceCoreCleanup)
	if !ok {
		return ErrIncompleteCandidates
	}
	var checkpoint streamedTraceCheckpoint
	if json.Unmarshal(candidate.Payload, &checkpoint) != nil || len(checkpoint.Core) == 0 || len(checkpoint.TraceIDs) != 0 && len(checkpoint.Technical) == 0 {
		return ErrIncompleteCandidates
	}
	candidate.Payload = checkpoint.Core
	return core.PurgeStreamedArchiveCore(ctx, candidate, checkpoint.TraceIDs, func(ctx context.Context, shared []string) error {
		if len(checkpoint.Technical) == 0 {
			return nil
		}
		technical, ok := source.Technical.(StreamedTraceTechnicalSource)
		if !ok {
			return ErrIncompleteCandidates
		}
		return technical.PurgeArchiveTechnical(ctx, checkpoint.Technical, checkpoint.TraceIDs, shared)
	})
}

func (router Router) StreamTraceArchive(ctx context.Context, id string, cutoff time.Time, output io.Writer) (Candidate, error) {
	trace, ok := router.Trace.(streamedTraceSource)
	if !ok {
		return Candidate{}, ErrIncompleteCandidates
	}
	return trace.StreamTraceArchive(ctx, id, cutoff, output)
}

func (router Router) PurgeStreamedTrace(ctx context.Context, candidate Candidate) error {
	trace, ok := router.Trace.(streamedTraceSource)
	if !ok {
		return ErrIncompleteCandidates
	}
	return trace.PurgeStreamedTrace(ctx, candidate)
}
