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

//go:generate mockgen -source ../interfaces/build_task_service.go -destination ../interfaces/mock/mock_build_task_service.go

// BuildTaskService defines build task business logic interface.
type BuildTaskService interface {
	// Create creates a new build task. resource_id and mode come from req.
	Create(ctx context.Context, req *CreateBuildTaskRequest) (string, error)
	// GetByID retrieves a build task by ID.
	GetByID(ctx context.Context, id string) (*BuildTask, error)
	// List retrieves build task summaries with filters and pagination.
	List(ctx context.Context, params BuildTasksQueryParams) ([]*BuildTaskSummary, int64, error)
	// Start transitions a stopped or failed task to pending; the worker later persists running.
	Start(ctx context.Context, taskID string, reset bool) error
	// Stop transitions pending to stopped, or running to stopping (then asynchronously stopped by the worker).
	Stop(ctx context.Context, taskID string) error
	// DeleteByIDs atomically deletes build tasks by IDs.
	// Callers must provide unique IDs. Pre-validates: any missing id returns 404 unless
	// ignoreMissing=true; any pending/running/stopping id returns 409 (cannot be skipped).
	DeleteByIDs(ctx context.Context, ids []string, ignoreMissing bool) error

	// InternalGetByID retrieves a build task by ID for internal workers.
	InternalGetByID(ctx context.Context, id string) (*BuildTask, error)
	// InternalGetByCatalogID retrieves build tasks by catalog ID for internal workers.
	InternalGetByCatalogID(ctx context.Context, catalogID string) ([]*BuildTask, error)
	// InternalList retrieves build task summaries for internal workers without a count query.
	InternalList(ctx context.Context, params BuildTasksQueryParams) ([]*BuildTaskSummary, error)
	// InternalGetStatusByID retrieves the status of a build task for internal workers.
	InternalGetStatusByID(ctx context.Context, id string) (string, error)

	// InternalSetProgress persists execution progress if the task status is in allowedStatuses.
	InternalSetProgress(ctx context.Context, tx *sql.Tx, id string, progress BuildTaskProgress, allowedStatuses []string) (bool, error)
	// InternalMarkRunning transitions a pending task and optionally binds its execution target.
	// A nil indexName preserves the already assigned target.
	InternalMarkRunning(ctx context.Context, tx *sql.Tx, id string, indexName *string) (bool, error)
	// InternalMarkFailed transitions a build task in an allowed status to failed. An empty slice uses all active statuses.
	InternalMarkFailed(ctx context.Context, tx *sql.Tx, id string, detail string, allowedStatuses []string) (bool, error)
	// InternalMarkCancelled cancels an active build task.
	InternalMarkCancelled(ctx context.Context, tx *sql.Tx, id string, detail string) (bool, error)
	// InternalMarkStopped transitions a build task in an allowed status to stopped. An empty slice uses stopping.
	InternalMarkStopped(ctx context.Context, tx *sql.Tx, id string, allowedStatuses []string) (bool, error)
	// InternalMarkCompleted completes a running build task.
	InternalMarkCompleted(ctx context.Context, tx *sql.Tx, id string) (bool, error)
	// InternalNotifyFinished tells the creator that the task completed or failed.
	// InternalMarkCompleted and InternalMarkFailed call it when they run without
	// a transaction; a caller that passes one calls it after the commit.
	InternalNotifyFinished(ctx context.Context, id string)

	// DispatchSignal exposes task creation and worker-capacity notifications to the local producer.
	DispatchSignal() <-chan struct{}
	// RequestDispatch asks the local producer to scan the database for pending tasks.
	RequestDispatch()
}
