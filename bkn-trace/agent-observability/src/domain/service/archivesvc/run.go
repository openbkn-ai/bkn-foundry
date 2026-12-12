// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

// A Run is one administrator request to archive a kind, executed in the
// background. Its batches stay ordinary jobs linked by BatchRunID, so the
// existing verification and cleanup safeguards apply unchanged.
type RunStatus string

const (
	RunQueued    RunStatus = "queued"
	RunRunning   RunStatus = "running"
	RunRetryWait RunStatus = "retry_wait"
	RunCompleted RunStatus = "completed"
	RunFailed    RunStatus = "failed"
)

type RunTrigger string

const (
	RunTriggerArchive      RunTrigger = "archive"
	RunTriggerRetryCleanup RunTrigger = "retry_cleanup"
)

// Failure codes are business outcomes shown to administrators, never raw errors.
const (
	RunFailureTemporary            = "temporarily_unavailable"
	RunFailureRecordsNotReady      = "records_not_ready"
	RunFailureCleanupPending       = "cleanup_pending"
	RunFailureCleanupRequired      = "cleanup_required"
	RunFailureCleanupVerification  = "cleanup_verification_failed"
	RunFailureCapacityExceeded     = "capacity_exceeded"
	RunFailureConfigurationInvalid = "configuration_invalid"
	RunFailureOversizedInteraction = "oversized_interaction"
	RunFailureUnexpected           = "unexpected_error"
	// A batch moves at most a few tens of MiB; a call hung beyond this frees
	// the kind lock through an ordinary retry instead of blocking every run.
	runBatchTimeout = 15 * time.Minute
	// After a stop request the current batch gets this long before it is
	// cancelled, inside the process's 30 s shutdown budget. A cancelled batch
	// stays recoverable and the run resumes on the next start.
	runStopGrace             = 20 * time.Second
	MaxRunRetries            = 3
	defaultRunWorkerInterval = 5 * time.Second
	// Retained pages default to 20 rows and never exceed 100.
	DefaultRetainedPageSize         = 20
	MaxRetainedPageSize             = 100
	traceArchivePolicyVersionFormat = "trace-v1-%d-%d-%d-%d"
)

var (
	ErrRunNotFound               = errors.New("archive run was not found")
	ErrCleanupVerificationFailed = errors.New("archive cleanup verification failed")
	errRunStopped                = errors.New("archive run stopped for shutdown")
	runRetryDelays               = [MaxRunRetries]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
)

// TraceArchivePolicyVersion changes whenever a Trace budget changes, so
// interactions retained under an older budget are evaluated again.
func TraceArchivePolicyVersion() string {
	return fmt.Sprintf(traceArchivePolicyVersionFormat, MaxTraceArchiveCandidateBytes, MaxTraceArchiveBatchBytes, MaxTraceArchiveResponseBytes, MaxTraceArchiveTechnicalDocuments)
}

func (service *Service) traceArchivePolicyVersion() string {
	version := TraceArchivePolicyVersion()
	if service.chunkedTraceWrites {
		version += "-chunked1"
	}
	return version
}

type Run struct {
	ID              string
	Kind            observabilityvo.ArchiveKind
	Trigger         RunTrigger
	SourceJobID     string
	BatchRunID      string
	Status          RunStatus
	RangeTo         time.Time
	EligibleAtStart int
	RetryCount      int
	NextAttemptAt   time.Time
	LastFailureCode string
	CreatedAt       time.Time
	StartedAt       time.Time
	UpdatedAt       time.Time
	FinishedAt      time.Time
}

func (run Run) Active() bool {
	return run.Status == RunQueued || run.Status == RunRunning || run.Status == RunRetryWait
}

// RetainedInteraction is a Trace interaction over the per-interaction budget.
// It stays in hot storage and is excluded from selection under its policy.
type RetainedInteraction struct {
	InteractionID string
	RunID         string
	PolicyVersion string
	Stage         string
	Measured      int64
	AtLeast       bool
	Budget        int64
	Unit          string
	RetainedAt    time.Time
}

type RunStore interface {
	CreateRun(context.Context, Run) error
	UpdateRun(context.Context, Run) error
	GetRun(context.Context, string) (Run, bool, error)
	// ActiveRun returns the oldest queued, running or waiting run of a kind.
	ActiveRun(context.Context, observabilityvo.ArchiveKind) (Run, bool, error)
	LatestRun(context.Context, observabilityvo.ArchiveKind) (Run, bool, error)
	// LatestBatch returns the newest job of a batch run, with frozen candidates.
	LatestBatch(context.Context, string) (Job, bool, error)
	// LatestBatchProgress reads only that job's progress, for frequent polling.
	LatestBatchProgress(context.Context, string) (*BatchProgress, error)
	RetainInteraction(context.Context, RetainedInteraction) error
	RetainedIDs(context.Context, string) ([]string, error)
	// ListRetained returns one page and the total matching the query; a
	// non-positive Limit returns only the total.
	ListRetained(context.Context, RetainedQuery) (RetainedPage, error)
}

// RunView is a run with progress derived from its latest batch.
type RunView struct {
	Run
	ProcessedCount      int
	PendingCleanupCount int
	RetainedCount       int
	BatchCount          int
}

// RetainedQuery filters by run and/or policy; empty filters match all.
type RetainedQuery struct {
	RunID         string
	PolicyVersion string
	Offset        int
	Limit         int
}

type RetainedPage struct {
	Items []RetainedInteraction
	Total int
}

type excludedCandidatesKey struct{}
type batchTimeoutKey struct{}
type runRowKey struct{}
type stopSignalKey struct{}

// WithExcludedCandidates asks batch sources to leave these IDs out of both
// selection and counting, so the eligible count stays consistent.
func WithExcludedCandidates(ctx context.Context, ids []string) context.Context {
	return context.WithValue(ctx, excludedCandidatesKey{}, slices.Clone(ids))
}

func ExcludedCandidates(ctx context.Context) []string {
	ids, _ := ctx.Value(excludedCandidatesKey{}).([]string)
	return ids
}

func withBatchDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if timeout, ok := ctx.Value(batchTimeoutKey{}).(time.Duration); ok && timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

func stopRequested(ctx context.Context) bool {
	stop, ok := ctx.Value(stopSignalKey{}).(<-chan struct{})
	if !ok {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func (service *Service) runStore() (RunStore, bool) {
	runs, ok := service.store.(RunStore)
	return runs, ok
}

func (service *Service) withRetainedExcluded(ctx context.Context, kind observabilityvo.ArchiveKind) (context.Context, int, error) {
	runs, ok := service.runStore()
	if !ok || kind != observabilityvo.ArchiveKindTrace {
		return ctx, 0, nil
	}
	ids, err := runs.RetainedIDs(ctx, service.traceArchivePolicyVersion())
	if err != nil {
		return ctx, 0, err
	}
	return WithExcludedCandidates(ctx, ids), len(ids), nil
}

func (service *Service) count(ctx context.Context, kind observabilityvo.ArchiveKind, window observabilityvo.ArchiveRange) (int, error) {
	if counter, ok := service.source.(CandidateCounter); ok {
		return counter.Count(ctx, kind, window)
	}
	candidates, err := service.source.Freeze(ctx, kind, window)
	return len(candidates), err
}

// Submit records an archive run and returns at once; the worker executes it.
func (service *Service) Submit(ctx context.Context, kind observabilityvo.ArchiveKind) (RunView, error) {
	return service.submitArchive(ctx, kind, time.Time{})
}

func (service *Service) submitArchive(ctx context.Context, kind observabilityvo.ArchiveKind, scheduleDay time.Time) (RunView, error) {
	if !kind.Valid() {
		return RunView{}, fmt.Errorf("invalid archive request")
	}
	return service.submit(ctx, kind, func(run *Run) error {
		if !scheduleDay.IsZero() {
			runs, _ := service.runStore()
			last, found, err := runs.LatestRun(ctx, kind)
			if err != nil {
				return err
			}
			if found && !last.CreatedAt.Before(scheduleDay) {
				return errArchiveAlreadyScheduled
			}
		}
		if pending, err := service.hasIncompleteCleanup(ctx, kind); err != nil {
			return err
		} else if pending {
			return ErrCleanupRequired
		}
		window := observabilityvo.NewArchiveRange(kind, service.now().UTC(), service.location)
		countCtx, _, err := service.withRetainedExcluded(ctx, kind)
		if err != nil {
			return err
		}
		eligible, err := service.count(countCtx, kind, window)
		if err != nil {
			return err
		}
		if eligible == 0 {
			return ErrNothingToArchive
		}
		run.Trigger, run.RangeTo, run.EligibleAtStart, run.BatchRunID = RunTriggerArchive, window.To, eligible, run.ID
		return nil
	})
}

// SubmitRetryCleanup queues verified cleanup of one job, then the rest of its run.
func (service *Service) SubmitRetryCleanup(ctx context.Context, jobID string) (RunView, error) {
	original, ok := service.store.Get(jobID)
	if !ok {
		return RunView{}, ErrRunNotFound
	}
	return service.submit(ctx, original.Kind, func(run *Run) error {
		current, ok := service.store.Get(jobID)
		if !ok || current.Status != observabilityvo.ArchiveStatusCleanupIncomplete {
			return fmt.Errorf("archive cleanup cannot be retried")
		}
		run.Trigger, run.SourceJobID, run.RangeTo, run.EligibleAtStart = RunTriggerRetryCleanup, jobID, current.Range.To, current.CandidateCount
		if p := current.BatchProgress; p != nil {
			run.BatchRunID = p.RunID
			run.EligibleAtStart = p.CleanedInRun + current.CandidateCount + p.RemainingAtSelection
		}
		return nil
	})
}

func (service *Service) submit(ctx context.Context, kind observabilityvo.ArchiveKind, prepare func(*Run) error) (RunView, error) {
	runs, ok := service.runStore()
	if !ok {
		return RunView{}, fmt.Errorf("background archive is not configured")
	}
	var run Run
	err := service.withKindLock(ctx, kind, func() error {
		if _, found, err := runs.ActiveRun(ctx, kind); err != nil {
			return err
		} else if found {
			return ErrArchiveBusy
		}
		now := service.now().UTC()
		run = Run{ID: fmt.Sprintf("arc_%s_%d_%s", kind, now.UnixNano(), rand.Text()), Kind: kind, Status: RunQueued, CreatedAt: now, UpdatedAt: now}
		if err := prepare(&run); err != nil {
			return err
		}
		return runs.CreateRun(ctx, run)
	})
	if err != nil {
		return RunView{}, err
	}
	service.wakeWorker(kind)
	return RunView{Run: run}, nil
}

func (service *Service) hasIncompleteCleanup(ctx context.Context, kind observabilityvo.ArchiveKind) (bool, error) {
	if locks, ok := service.store.(KindLockStore); ok {
		return locks.HasIncompleteCleanup(ctx, kind)
	}
	previous, ok := service.store.Latest(kind)
	return ok && previous.Status == observabilityvo.ArchiveStatusCleanupIncomplete, nil
}

func (service *Service) wakeWorker(kind observabilityvo.ArchiveKind) {
	if wake, ok := service.wake[kind]; ok {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// RunWorker executes due runs until ctx ends. Each kind has its own loop, so
// a long log run never delays Trace. Stopping lets the current batch finish;
// the run stays running and any instance resumes it after the lock is free.
func (service *Service) RunWorker(ctx context.Context, interval time.Duration) {
	if _, ok := service.runStore(); !ok {
		return
	}
	if interval <= 0 {
		interval = defaultRunWorkerInterval
	}
	done := make(chan struct{})
	kinds := []observabilityvo.ArchiveKind{observabilityvo.ArchiveKindLog, observabilityvo.ArchiveKindTrace}
	for _, kind := range kinds {
		go func() {
			defer func() { done <- struct{}{} }()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				service.processDue(ctx, kind)
				select {
				case <-ctx.Done():
					return
				case <-service.wake[kind]:
				case <-ticker.C:
				}
			}
		}()
	}
	for range kinds {
		<-done
	}
}

func (service *Service) processDue(ctx context.Context, kind observabilityvo.ArchiveKind) {
	if ctx.Err() != nil {
		return
	}
	runs, _ := service.runStore()
	run, found, err := runs.ActiveRun(ctx, kind)
	if err != nil || !found || run.Status == RunRetryWait && run.NextAttemptAt.After(service.now()) {
		return
	}
	// Work continues past a stop request until the current batch ends or the
	// stop grace elapses, whichever comes first.
	base, cancelWork := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWork()
	stopGrace := context.AfterFunc(ctx, func() {
		timer := time.AfterFunc(service.stopGrace, cancelWork)
		context.AfterFunc(base, func() { timer.Stop() })
	})
	defer stopGrace()
	work := context.WithValue(base, stopSignalKey{}, ctx.Done())
	work = context.WithValue(work, batchTimeoutKey{}, service.batchTimeout)
	err = service.withKindLock(work, kind, func() error { return service.executeGuarded(work, runs, run.ID) })
	if err != nil && !errors.Is(err, ErrArchiveBusy) {
		slog.WarnContext(ctx, "archive run could not start", "archive_kind", kind, "error_type", fmt.Sprintf("%T", err))
	}
}

// executeGuarded keeps a defect in one run from crashing the service: the run
// is failed instead of being resumed into the same panic after every restart.
func (service *Service) executeGuarded(ctx context.Context, runs RunStore, runID string) (err error) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		slog.ErrorContext(ctx, "archive run stopped by an internal error", "run_id", runID, "panic_type", fmt.Sprintf("%T", recovered))
		run, found, getErr := runs.GetRun(ctx, runID)
		if getErr != nil || !found {
			err = errors.Join(errors.New("archive run panicked"), getErr)
			return
		}
		now := service.now().UTC()
		run.Status, run.LastFailureCode, run.FinishedAt, run.UpdatedAt, run.NextAttemptAt = RunFailed, RunFailureUnexpected, now, now, time.Time{}
		err = runs.UpdateRun(ctx, run)
	}()
	return service.execute(ctx, runs, runID)
}

func (service *Service) execute(ctx context.Context, runs RunStore, runID string) error {
	run, found, err := runs.GetRun(ctx, runID)
	if err != nil || !found || !run.Active() || run.Status == RunRetryWait && run.NextAttemptAt.After(service.now()) {
		return err
	}
	now := service.now().UTC()
	run.Status, run.UpdatedAt = RunRunning, now
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	}
	if err := runs.UpdateRun(ctx, run); err != nil {
		return err
	}
	last, err := service.continueRun(context.WithValue(ctx, runRowKey{}, run.ID), runs, run)
	// Any failure after a stop request (typically the grace cancellation) leaves
	// the run running for the next start instead of counting as an attempt.
	if errors.Is(err, errRunStopped) || err != nil && stopRequested(ctx) {
		return nil
	}
	code, retry := classifyRunOutcome(last, err)
	now = service.now().UTC()
	run.UpdatedAt = now
	switch {
	case code == "":
		run.Status, run.FinishedAt, run.NextAttemptAt = RunCompleted, now, time.Time{}
	case retry && run.RetryCount < MaxRunRetries:
		run.Status, run.LastFailureCode = RunRetryWait, code
		run.NextAttemptAt = now.Add(runRetryDelays[run.RetryCount])
		run.RetryCount++
	default:
		run.Status, run.LastFailureCode, run.FinishedAt, run.NextAttemptAt = RunFailed, code, now, time.Time{}
	}
	if err != nil {
		slog.WarnContext(ctx, "archive run attempt ended", "archive_kind", run.Kind, "run_status", run.Status, "failure_code", code, "error_type", fmt.Sprintf("%T", err))
	}
	return runs.UpdateRun(ctx, run)
}

// classifyRunOutcome maps a run attempt to a business failure code ("" means
// done) and whether waiting can fix it.
func classifyRunOutcome(last Job, err error) (string, bool) {
	var capacity *Failure
	var blocked *PayloadBudgetError
	switch {
	case err == nil && last.Status == observabilityvo.ArchiveStatusCleanupIncomplete:
		return RunFailureCleanupPending, true
	case err == nil, errors.Is(err, ErrNothingToArchive):
		return "", false
	case errors.Is(err, ErrInvalidLogLimits):
		return RunFailureConfigurationInvalid, false
	case errors.As(err, &capacity):
		return RunFailureCapacityExceeded, false
	case errors.As(err, &blocked):
		return RunFailureOversizedInteraction, false
	case errors.Is(err, ErrCleanupVerificationFailed):
		return RunFailureCleanupVerification, false
	case errors.Is(err, ErrCleanupRequired):
		return RunFailureCleanupRequired, false
	case errors.Is(err, ErrIncompleteCandidates):
		return RunFailureRecordsNotReady, true
	default:
		return RunFailureTemporary, true
	}
}

func (service *Service) continueRun(ctx context.Context, runs RunStore, run Run) (Job, error) {
	if run.Trigger == RunTriggerRetryCleanup && run.SourceJobID != "" {
		if job, ok := service.store.Get(run.SourceJobID); ok && job.Status == observabilityvo.ArchiveStatusCleanupIncomplete {
			if cleaned, err := service.boundedReverifyAndClean(ctx, job); err != nil || cleaned.Status != observabilityvo.ArchiveStatusCompleted {
				return cleaned, err
			}
		}
	}
	if run.BatchRunID == "" {
		return Job{}, nil
	}
	last, found, err := runs.LatestBatch(ctx, run.BatchRunID)
	if err != nil {
		return Job{}, err
	}
	number, cleaned := 0, 0
	if found {
		if last.Status == observabilityvo.ArchiveStatusFailed && last.BatchProgress != nil && last.BatchProgress.Stage == traceChunkStage {
			resumeContext, cancel := withBatchDeadline(ctx)
			last, err = service.stageChunkedTrace(resumeContext, last, false)
			cancel()
			if err != nil {
				var blocked *PayloadBudgetError
				if !errors.As(err, &blocked) {
					return last, err
				}
				if last, err = service.finishChunkedRetention(ctx, last, blocked); err != nil {
					return last, err
				}
			} else if last.Status != observabilityvo.ArchiveStatusCompleted {
				return last, nil
			}
		}
		if last.Status == observabilityvo.ArchiveStatusCleanupIncomplete {
			if last, err = service.boundedReverifyAndClean(ctx, last); err != nil || last.Status != observabilityvo.ArchiveStatusCompleted {
				return last, err
			}
		}
		if p := last.BatchProgress; p != nil {
			if last.Status == observabilityvo.ArchiveStatusCompleted && p.RunComplete {
				return last, nil
			}
			number, cleaned = p.BatchNumber, p.CleanedInRun
		}
	}
	if pending, err := service.hasIncompleteCleanup(ctx, run.Kind); err != nil {
		return last, err
	} else if pending {
		// Like a synchronous retry, the requested cleanup is done; another
		// unfinished cleanup must be resumed on its own before continuing.
		if run.Trigger == RunTriggerRetryCleanup {
			return last, nil
		}
		return last, ErrCleanupRequired
	}
	ctx, _, err = service.withRetainedExcluded(ctx, run.Kind)
	if err != nil {
		return last, err
	}
	next, err := service.createBatches(ctx, run.Kind, observabilityvo.ArchiveRange{To: run.RangeTo}, run.BatchRunID, number, cleaned)
	if errors.Is(err, ErrNothingToArchive) && found && last.BatchProgress != nil && !last.BatchProgress.RunComplete && last.Status == observabilityvo.ArchiveStatusCompleted {
		last.BatchProgress.RunComplete = true
		return last, service.store.Update(last)
	}
	if next.ID != "" {
		last = next
	}
	return last, err
}

// retainOversized records a Trace interaction over its budget so the run can
// continue past it. It reports false when the caller must keep the old
// blocking behavior (no run store, no identity, or already excluded).
func (service *Service) retainOversized(ctx context.Context, blocked *PayloadBudgetError) (bool, error) {
	runs, ok := service.runStore()
	runID, _ := ctx.Value(runRowKey{}).(string)
	if !ok || runID == "" || blocked.InteractionID == "" || slices.Contains(ExcludedCandidates(ctx), blocked.InteractionID) {
		return false, nil
	}
	err := runs.RetainInteraction(ctx, RetainedInteraction{
		InteractionID: blocked.InteractionID, RunID: runID, PolicyVersion: service.traceArchivePolicyVersion(), Stage: blocked.Stage,
		Measured: blocked.Actual, AtLeast: blocked.AtLeast, Budget: blocked.Limit, Unit: blocked.Unit, RetainedAt: service.now().UTC(),
	})
	if err == nil {
		slog.WarnContext(ctx, "archive interaction retained", "run_id", runID, "interaction_id", blocked.InteractionID,
			"stage", blocked.Stage, "cause_code", RunFailureOversizedInteraction, "actual", blocked.Actual,
			"limit", blocked.Limit, "unit", blocked.Unit, "at_least", blocked.AtLeast)
	}
	return err == nil, err
}

func (service *Service) boundedReverifyAndClean(ctx context.Context, current Job) (Job, error) {
	batchCtx, cancel := withBatchDeadline(ctx)
	defer cancel()
	return service.reverifyAndClean(batchCtx, current)
}

func (service *Service) reverifyAndClean(ctx context.Context, current Job) (Job, error) {
	reader, _ := service.objectStore.(ReadStore)
	verify := verifyCleanupArchive
	if current.BatchProgress != nil && current.BatchProgress.ChunkedSHA256 != "" {
		verify = verifyChunkedTraceCleanup
	}
	if err := verify(ctx, reader, current); err != nil {
		// Read errors can contain signed object URLs; expose only a safe hint.
		current.ErrorMessage = cleanupVerificationHint(err)
		current.UpdatedAt = service.now().UTC()
		return current, errors.Join(fmt.Errorf("%w: %w", ErrCleanupVerificationFailed, err), service.store.Update(current))
	}
	return service.cleanBatch(ctx, current)
}

func (service *Service) view(ctx context.Context, runs RunStore, run Run) (RunView, error) {
	view := RunView{Run: run}
	if run.BatchRunID != "" {
		progress, err := runs.LatestBatchProgress(ctx, run.BatchRunID)
		if err != nil {
			return view, err
		}
		if progress != nil {
			view.ProcessedCount, view.BatchCount = progress.CleanedInRun, progress.BatchNumber
			view.PendingCleanupCount = max(0, progress.VerifiedCount-progress.CleanedCount)
		}
	}
	if run.Kind == observabilityvo.ArchiveKindTrace {
		retained, err := runs.ListRetained(ctx, RetainedQuery{RunID: run.ID})
		if err != nil {
			return view, err
		}
		view.RetainedCount = retained.Total
	}
	return view, nil
}

// RunResult returns one run's summary; its retained interactions are paged
// through RetainedInteractions.
func (service *Service) RunResult(ctx context.Context, runID string) (RunView, error) {
	runs, ok := service.runStore()
	if !ok {
		return RunView{}, ErrRunNotFound
	}
	run, found, err := runs.GetRun(ctx, runID)
	if err != nil {
		return RunView{}, err
	}
	if !found {
		return RunView{}, ErrRunNotFound
	}
	return service.view(ctx, runs, run)
}

// RetainedInteractions returns one page of retained interactions: those a run
// met when runID is set, otherwise every one excluded under the current policy.
func (service *Service) RetainedInteractions(ctx context.Context, runID string, offset, limit int) (RetainedPage, error) {
	if limit <= 0 {
		limit = DefaultRetainedPageSize
	}
	limit, offset = min(limit, MaxRetainedPageSize), max(offset, 0)
	runs, ok := service.runStore()
	if !ok {
		return RetainedPage{Items: []RetainedInteraction{}}, nil
	}
	query := RetainedQuery{RunID: runID, Offset: offset, Limit: limit}
	if runID == "" {
		query.PolicyVersion = service.traceArchivePolicyVersion()
	} else if _, found, err := runs.GetRun(ctx, runID); err != nil {
		return RetainedPage{}, err
	} else if !found {
		return RetainedPage{}, ErrRunNotFound
	}
	return runs.ListRetained(ctx, query)
}
