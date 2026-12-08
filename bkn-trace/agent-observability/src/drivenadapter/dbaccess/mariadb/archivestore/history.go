// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivestore

import (
	"context"
	"database/sql"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

func (store *Store) ArchiveHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (archivesvc.ArchiveHistoryPage, error) {
	filter := ""
	var args []any
	if kind != "" {
		filter = " WHERE archive_kind=?"
		args = append(args, kind)
	}
	return store.archiveBatchPage(ctx, filter, args, offset, limit)
}

// Older jobs without a recorded run identity remain separately reachable.
const archiveBatchRunKey = `COALESCE(CASE WHEN JSON_VALID(batch_progress) THEN
	NULLIF(JSON_VALUE(batch_progress, '$.run_id'), '') END, archive_job_id)`

func (store *Store) ArchiveRunBatches(ctx context.Context, kind observabilityvo.ArchiveKind, runID string, offset, limit int) (archivesvc.ArchiveHistoryPage, error) {
	return store.archiveBatchPage(ctx, " WHERE archive_kind=? AND "+archiveBatchRunKey+"=?", []any{kind, runID}, offset, limit)
}

func (store *Store) archiveBatchPage(ctx context.Context, filter string, args []any, offset, limit int) (archivesvc.ArchiveHistoryPage, error) {
	page := archivesvc.ArchiveHistoryPage{Jobs: make([]archivesvc.Job, 0, limit)}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM bkn_trace_archive_jobs"+filter, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	if offset >= page.Total {
		return page, tx.Commit()
	}
	// History needs only display metadata; frozen payloads are loaded on download or retry.
	args = append(args, observabilityvo.ArchiveStatusCleanupIncomplete, limit, offset)
	rows, err := tx.QueryContext(ctx, `SELECT archive_job_id, archive_kind, range_from, range_to, archive_status,
		candidate_count, COALESCE(manifest_ref,''), COALESCE(error_message,''), created_at, updated_at, batch_progress
		FROM bkn_trace_archive_jobs`+filter+`
		ORDER BY (archive_status=? OR CASE WHEN JSON_VALID(batch_progress) THEN
			COALESCE(JSON_TYPE(JSON_EXTRACT(batch_progress, '$.blocked')) = 'OBJECT', FALSE)
			ELSE FALSE END) DESC, created_at DESC, archive_job_id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var job archivesvc.Job
		var from sql.NullTime
		var to time.Time
		var progress []byte
		if err := rows.Scan(&job.ID, &job.Kind, &from, &to, &job.Status, &job.CandidateCount,
			&job.ManifestRef, &job.ErrorMessage, &job.CreatedAt, &job.UpdatedAt, &progress); err != nil {
			return page, err
		}
		job.Range.To = to.UTC()
		if from.Valid {
			job.Range.From = from.Time.UTC()
		}
		job.BatchProgress, err = decodeProgress(progress)
		if err != nil {
			return page, err
		}
		page.Jobs = append(page.Jobs, job)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	return page, tx.Commit()
}

// Group the complete history before LIMIT so large runs occupy only one row.
// Retries use the same batch run ID and contribute status, not extra rounds.
const archiveRunHistoryCTE = `WITH batch_groups AS (
	SELECT archive_kind, ` + archiveBatchRunKey + ` AS group_id,
		MIN(created_at) AS first_batch_at, MIN(range_to) AS cutoff_at, COUNT(*) AS batch_count,
		SUM(CASE WHEN archive_status='completed' THEN candidate_count ELSE 0 END) AS cleaned_count,
		MAX(archive_status='cleanup_incomplete') AS pending_cleanup,
		MAX(archive_status='completed' AND CASE WHEN JSON_VALID(batch_progress) THEN
			NULLIF(JSON_VALUE(batch_progress, '$.run_id'), '') IS NULL
				OR COALESCE(JSON_VALUE(batch_progress, '$.run_complete') = 'true', 0)
			ELSE 1 END) AS inferred_complete
	FROM bkn_trace_archive_jobs GROUP BY archive_kind, group_id
), run_groups AS (
	SELECT archive_kind, COALESCE(NULLIF(batch_run_id, ''), NULLIF(source_job_id, '')) AS group_id,
		range_to, created_at, started_at, updated_at, run_status, run_id
	FROM bkn_trace_archive_runs
), ranked_runs AS (
	SELECT archive_kind, group_id, range_to, run_status,
		MIN(COALESCE(started_at, created_at)) OVER (PARTITION BY archive_kind, group_id) AS first_run_at,
		ROW_NUMBER() OVER (PARTITION BY archive_kind, group_id ORDER BY updated_at DESC, run_id DESC) AS rank_in_group
	FROM run_groups WHERE group_id IS NOT NULL
), history AS (
	SELECT b.archive_kind, b.group_id,
		LEAST(b.first_batch_at, COALESCE(r.first_run_at,b.first_batch_at)) AS started_at,
		COALESCE(r.range_to,b.cutoff_at) AS cutoff_at,
		COALESCE(r.run_status, CASE WHEN b.inferred_complete THEN 'completed' ELSE 'incomplete' END) AS status,
		b.batch_count, b.cleaned_count, b.pending_cleanup
	FROM batch_groups b LEFT JOIN ranked_runs r
	ON b.archive_kind=r.archive_kind AND b.group_id=r.group_id AND r.rank_in_group=1
	UNION ALL
	SELECT r.archive_kind,r.group_id,r.first_run_at,r.range_to,r.run_status,0,0,0
	FROM ranked_runs r WHERE r.rank_in_group=1 AND NOT EXISTS (
		SELECT 1 FROM batch_groups b WHERE b.archive_kind=r.archive_kind AND b.group_id=r.group_id
	)
)`

func (store *Store) ArchiveRunHistory(ctx context.Context, kind observabilityvo.ArchiveKind, offset, limit int) (archivesvc.ArchiveRunHistoryPage, error) {
	page := archivesvc.ArchiveRunHistoryPage{Items: make([]archivesvc.ArchiveRunHistoryRow, 0, limit)}
	filter := ""
	var args []any
	if kind != "" {
		filter = " WHERE archive_kind=?"
		args = append(args, kind)
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, archiveRunHistoryCTE+" SELECT COUNT(*) FROM history"+filter, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	if offset >= page.Total {
		return page, tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, archiveRunHistoryCTE+
		" SELECT group_id, archive_kind, started_at, cutoff_at, status, batch_count, cleaned_count, pending_cleanup FROM history"+filter+
		" ORDER BY pending_cleanup DESC, started_at DESC, group_id DESC, archive_kind DESC LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row archivesvc.ArchiveRunHistoryRow
		if err := rows.Scan(&row.ID, &row.Kind, &row.StartedAt, &row.Cutoff, &row.Status, &row.BatchCount, &row.CleanedCount, &row.PendingCleanup); err != nil {
			return page, err
		}
		row.StartedAt, row.Cutoff = row.StartedAt.UTC(), row.Cutoff.UTC()
		page.Items = append(page.Items, row)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	return page, tx.Commit()
}
