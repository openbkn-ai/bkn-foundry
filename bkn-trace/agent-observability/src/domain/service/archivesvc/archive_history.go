// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

const ArchiveHistoryPageSize = 20
const MaxArchiveHistoryPageSize = 100

type ArchiveHistoryPage struct {
	Jobs  []Job
	Total int
}

type archiveHistoryStore interface {
	ArchiveHistory(context.Context, observabilityvo.ArchiveKind, int, int) (ArchiveHistoryPage, error)
}

// ArchiveHistory returns a page across all kinds when kind is empty.
func (service *Service) ArchiveHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (ArchiveHistoryPage, error) {
	if !validArchiveHistoryPage(kind, offset, limit) {
		return ArchiveHistoryPage{}, errors.New("invalid archive history page")
	}
	store, ok := service.store.(archiveHistoryStore)
	if !ok {
		return ArchiveHistoryPage{}, errors.New("paged archive history is unavailable")
	}
	return store.ArchiveHistory(ctx, kind, offset, limit)
}

func validArchiveHistoryPage(kind observabilityvo.ArchiveKind, offset, limit int) bool {
	return (kind == "" || kind.Valid()) && offset >= 0 && limit >= 1 && limit <= MaxArchiveHistoryPageSize
}

func archiveJobNeedsAttention(job Job) bool {
	return job.Status == observabilityvo.ArchiveStatusCleanupIncomplete ||
		(job.BatchProgress != nil && job.BatchProgress.Blocked != nil)
}

func (store *memoryStore) ArchiveHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (ArchiveHistoryPage, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveHistoryPage{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	jobs := make([]Job, 0)
	for _, job := range store.jobs {
		if kind == "" || job.Kind == kind {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		left, right := jobs[i], jobs[j]
		if archiveJobNeedsAttention(left) != archiveJobNeedsAttention(right) {
			return archiveJobNeedsAttention(left)
		}
		return left.CreatedAt.After(right.CreatedAt) || left.CreatedAt.Equal(right.CreatedAt) && left.ID > right.ID
	})
	first := min(offset, len(jobs))
	last := first + min(limit, len(jobs)-first)
	return ArchiveHistoryPage{Jobs: jobs[first:last], Total: len(jobs)}, nil
}

type ArchiveRunHistoryRow struct {
	ID             string                      `json:"id"`
	Kind           observabilityvo.ArchiveKind `json:"kind"`
	StartedAt      time.Time                   `json:"started_at"`
	Cutoff         time.Time                   `json:"cutoff_at"`
	Status         RunStatus                   `json:"status"`
	BatchCount     int                         `json:"batch_count"`
	CleanedCount   int                         `json:"cleaned_count"`
	PendingCleanup bool                        `json:"pending_cleanup"`
}

type ArchiveRunHistoryPage struct {
	Items []ArchiveRunHistoryRow `json:"items"`
	Total int                    `json:"total"`
}

type archiveRunHistoryStore interface {
	ArchiveRunHistory(context.Context, observabilityvo.ArchiveKind, int, int) (ArchiveRunHistoryPage, error)
	ArchiveRunBatches(context.Context, observabilityvo.ArchiveKind, string, int, int) (ArchiveHistoryPage, error)
}

func (service *Service) ArchiveRunHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (ArchiveRunHistoryPage, error) {
	if !validArchiveHistoryPage(kind, offset, limit) {
		return ArchiveRunHistoryPage{}, errors.New("invalid archive history page")
	}
	store, ok := service.store.(archiveRunHistoryStore)
	if !ok {
		return ArchiveRunHistoryPage{}, errors.New("archive run history is unavailable")
	}
	return store.ArchiveRunHistory(ctx, kind, offset, limit)
}

func (service *Service) ArchiveRunBatches(ctx context.Context, kind observabilityvo.ArchiveKind, runID string, offset, limit int) (ArchiveHistoryPage, error) {
	if !kind.Valid() || runID == "" || len(runID) > 96 || !validArchiveHistoryPage(kind, offset, limit) {
		return ArchiveHistoryPage{}, errors.New("invalid archive history page")
	}
	store, ok := service.store.(archiveRunHistoryStore)
	if !ok {
		return ArchiveHistoryPage{}, errors.New("archive run batches are unavailable")
	}
	return store.ArchiveRunBatches(ctx, kind, runID, offset, limit)
}

type archiveRunGroup struct {
	kind observabilityvo.ArchiveKind
	id   string
}

func archiveJobGroup(job Job) archiveRunGroup {
	if job.BatchProgress != nil && job.BatchProgress.RunID != "" {
		return archiveRunGroup{job.Kind, job.BatchProgress.RunID}
	}
	return archiveRunGroup{job.Kind, job.ID}
}

func (store *memoryStore) ArchiveRunHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (ArchiveRunHistoryPage, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveRunHistoryPage{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	groups := map[archiveRunGroup]ArchiveRunHistoryRow{}
	for _, job := range store.jobs {
		if kind != "" && kind != job.Kind {
			continue
		}
		group := archiveJobGroup(job)
		row, exists := groups[group]
		if !exists {
			row = ArchiveRunHistoryRow{ID: group.id, Kind: group.kind, Status: "incomplete", StartedAt: job.CreatedAt, Cutoff: job.Range.To}
		}
		if job.CreatedAt.Before(row.StartedAt) {
			row.StartedAt = job.CreatedAt
		}
		if job.Range.To.Before(row.Cutoff) {
			row.Cutoff = job.Range.To
		}
		row.BatchCount++
		if job.Status == observabilityvo.ArchiveStatusCompleted {
			row.CleanedCount += job.CandidateCount
			if job.BatchProgress == nil || job.BatchProgress.RunID == "" || job.BatchProgress.RunComplete {
				row.Status = RunCompleted
			}
		}
		row.PendingCleanup = row.PendingCleanup || job.Status == observabilityvo.ArchiveStatusCleanupIncomplete
		groups[group] = row
	}
	latest := map[archiveRunGroup]Run{}
	for _, run := range store.runs {
		groupID := run.BatchRunID
		if groupID == "" {
			groupID = run.SourceJobID
		}
		if groupID == "" || kind != "" && kind != run.Kind {
			continue
		}
		group := archiveRunGroup{run.Kind, groupID}
		row := groups[group]
		row.ID, row.Kind = group.id, group.kind
		started := run.StartedAt
		if started.IsZero() {
			started = run.CreatedAt
		}
		if row.StartedAt.IsZero() || started.Before(row.StartedAt) {
			row.StartedAt = started
		}
		if previous, ok := latest[group]; !ok || run.UpdatedAt.After(previous.UpdatedAt) || (run.UpdatedAt.Equal(previous.UpdatedAt) && run.ID > previous.ID) {
			latest[group] = run
			row.Status, row.Cutoff = run.Status, run.RangeTo
		}
		groups[group] = row
	}
	items := make([]ArchiveRunHistoryRow, 0, len(groups))
	for _, row := range groups {
		items = append(items, row)
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if left.PendingCleanup != right.PendingCleanup {
			return left.PendingCleanup
		}
		if !left.StartedAt.Equal(right.StartedAt) {
			return left.StartedAt.After(right.StartedAt)
		}
		if left.ID != right.ID {
			return left.ID > right.ID
		}
		return left.Kind > right.Kind
	})
	first := min(offset, len(items))
	return ArchiveRunHistoryPage{Items: items[first : first+min(limit, len(items)-first)], Total: len(items)}, nil
}

func (store *memoryStore) ArchiveRunBatches(ctx context.Context, kind observabilityvo.ArchiveKind, runID string, offset, limit int) (ArchiveHistoryPage, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveHistoryPage{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	items := []Job{}
	group := archiveRunGroup{kind, runID}
	for _, job := range store.jobs {
		if archiveJobGroup(job) == group {
			items = append(items, job)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if archiveJobNeedsAttention(left) != archiveJobNeedsAttention(right) {
			return archiveJobNeedsAttention(left)
		}
		return left.CreatedAt.After(right.CreatedAt) || left.CreatedAt.Equal(right.CreatedAt) && left.ID > right.ID
	})
	first := min(offset, len(items))
	return ArchiveHistoryPage{Jobs: items[first : first+min(limit, len(items)-first)], Total: len(items)}, nil
}
