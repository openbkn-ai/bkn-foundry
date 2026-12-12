// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package sessionstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/sessionvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/port/driven/isessionstore"
)

// TraceArchiveSource packages terminal Interaction facts from the Trace Core
// authority. It intentionally keeps a Conversation row as a light index after
// its completed Interaction package is removed from hot storage.
type archiveInteraction struct {
	sessionvo.Interaction
	IntegritySourceVersion uint64          `json:"record_integrity_version"`
	StoredRecordIntegrity  json.RawMessage `json:"stored_record_integrity,omitempty"`
}

type TraceArchiveSource struct {
	store          *Store
	revisionInputs bool
}

func NewTraceArchiveSource(store *Store) *TraceArchiveSource {
	return &TraceArchiveSource{store: store}
}

// NewTraceArchiveSourceWithRevisionInputs requires the revision-input schema.
// It is opt-in until migration and producer/consumer boot assembly are approved.
func NewTraceArchiveSourceWithRevisionInputs(store *Store) *TraceArchiveSource {
	return &TraceArchiveSource{store: store, revisionInputs: true}
}

func (source *TraceArchiveSource) Freeze(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) ([]archivesvc.Candidate, error) {
	batch, err := source.FreezeBatch(ctx, kind, archiveRange)
	if err != nil {
		return nil, err
	}
	if len(batch.Candidates) != batch.EligibleCount {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	return batch.Candidates, nil
}

// FreezeBatch bounds both selected identities and the JSONL bytes handed to storage.
func (source *TraceArchiveSource) FreezeBatch(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) (archivesvc.Batch, error) {
	batch := archivesvc.Batch{Batched: true}
	if kind != observabilityvo.ArchiveKindTrace {
		return batch, nil
	}
	count, err := source.Count(ctx, kind, archiveRange)
	if err != nil {
		return batch, err
	}
	batch.EligibleCount = count
	if count == 0 {
		return batch, nil
	}
	excluded, excludedArgs := excludedInteractions(ctx)
	args := append([]any{sessionvo.InteractionActive, archiveRange.To.UTC()}, excludedArgs...)
	rows, err := source.store.db.QueryContext(ctx, `SELECT interaction_id FROM bkn_trace_interactions WHERE execution_status<>? AND terminal_at<?`+excluded+` ORDER BY terminal_at ASC, interaction_id ASC LIMIT ?`, append(args, archivesvc.MaxTraceArchiveCandidates)...)
	if err != nil {
		return batch, err
	}
	ids := make([]string, 0, archivesvc.MaxTraceArchiveCandidates)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return archivesvc.Batch{}, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return archivesvc.Batch{}, err
	}
	if closeErr != nil {
		return archivesvc.Batch{}, closeErr
	}
	// Release the identity result before opening a package transaction, including
	// with a one-connection pool.
	bytes := 0
	for _, id := range ids {
		payload, occurredAt, err := source.packageInteraction(ctx, id)
		if err != nil {
			if errors.Is(err, archivesvc.ErrArchivePayloadTooLarge) && len(batch.Candidates) > 0 {
				return batch, nil
			}
			return batch, err
		}
		if len(payload) > archivesvc.MaxTraceArchiveCandidateBytes {
			if len(batch.Candidates) > 0 {
				return batch, nil
			}
			return batch, &archivesvc.PayloadBudgetError{InteractionID: id, Stage: "core_json", Actual: int64(len(payload)), Limit: archivesvc.MaxTraceArchiveCandidateBytes, Unit: "bytes"}
		}
		if bytes+len(payload)+1 > archivesvc.MaxTraceArchiveBatchBytes {
			break
		}
		bytes += len(payload) + 1
		batch.Candidates = append(batch.Candidates, archivesvc.Candidate{ID: id, OccurredAt: occurredAt, Payload: payload})
	}
	return batch, nil
}

// Count uses exactly the Freeze eligibility predicate without fetching or
// serializing Interaction packages for a read-only archive overview.
func (source *TraceArchiveSource) Count(ctx context.Context, kind observabilityvo.ArchiveKind, archiveRange observabilityvo.ArchiveRange) (int, error) {
	if kind != observabilityvo.ArchiveKindTrace {
		return 0, nil
	}
	var count int
	excluded, excludedArgs := excludedInteractions(ctx)
	args := append([]any{sessionvo.InteractionActive, archiveRange.To.UTC()}, excludedArgs...)
	err := source.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bkn_trace_interactions WHERE execution_status<>? AND terminal_at<?`+excluded, args...).Scan(&count)
	return count, err
}

// excludedInteractions keeps retained oversized interactions out of both the
// selection and the count, so the eligible-count check stays consistent.
func excludedInteractions(ctx context.Context) (string, []any) {
	ids := archivesvc.ExcludedCandidates(ctx)
	if len(ids) == 0 {
		return "", nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return " AND interaction_id NOT IN (?" + strings.Repeat(",?", len(ids)-1) + ")", args
}

func (source *TraceArchiveSource) packageInteraction(ctx context.Context, interactionID string) ([]byte, time.Time, error) {
	var interaction sessionvo.Interaction
	var conversation sessionvo.Conversation
	var operations []sessionvo.Operation
	var receipts []sessionvo.Receipt
	var facts []sessionvo.OperationCallFact
	var sealed revisionArchiveContents
	var rawIntegrity json.RawMessage
	read := func(tx isessionstore.Transaction) error {
		var ok bool
		query := interactionSelect + ` WHERE interaction_id=?`
		if source.revisionInputs {
			query += " FOR UPDATE"
		}
		var err error
		interaction, err = scanInteractionRowsWithRawIntegrity(tx.(*transaction).tx.QueryRowContext(ctx, query, interactionID), &rawIntegrity)
		if err != nil {
			return fmt.Errorf("read archive interaction: %w", err)
		}
		if err := verifyAnswerArtifactArchive(tx.(*transaction).tx, ctx, interaction.ClosureManifest, false); err != nil {
			return err
		}
		conversation, ok = tx.PeekConversation(interaction.ConversationID)
		if !ok {
			return fmt.Errorf("conversation %s not found", interaction.ConversationID)
		}
		operations, receipts, facts = tx.ListOperations(interactionID), tx.ListReceipts(interactionID), tx.ListOperationCallFacts(interactionID)
		if source.revisionInputs {
			var err error
			sealed, err = readRevisionArchive(ctx, tx.(*transaction).tx, interactionID)
			if err != nil {
				return err
			}
		}
		return nil
	}
	err := source.readBoundedPackage(ctx, interactionID, read)
	if err != nil {
		return nil, time.Time{}, err
	}
	// Lifecycle JSON omits these internal CAS fields. Archive them explicitly
	// with the interaction so the package does not lose derived source metadata.
	archivedInteraction := archiveInteraction{Interaction: interaction, IntegritySourceVersion: interaction.IntegritySourceVersion, StoredRecordIntegrity: rawIntegrity}
	value := map[string]any{"conversation": conversation, "interaction": archivedInteraction, "operations": operations, "receipts": receipts, "call_facts": facts}
	if source.revisionInputs {
		value["revision_evidence"] = sealed
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(payload) > archivesvc.MaxTraceArchiveCandidateBytes {
		return nil, time.Time{}, &archivesvc.PayloadBudgetError{InteractionID: interactionID, Stage: "core_json", Actual: int64(len(payload)), Limit: archivesvc.MaxTraceArchiveCandidateBytes, Unit: "bytes"}
	}
	if interaction.TerminalAt == nil {
		return nil, time.Time{}, fmt.Errorf("terminal interaction %s has no terminal time", interactionID)
	}
	return payload, *interaction.TerminalAt, nil
}

// readBoundedPackage checks large SQL collections before decoding any payload.
// Repeatable read keeps the aggregate preflight and all subsequent lists on the
// same snapshot; the ordinary service transaction uses read committed instead.
func (source *TraceArchiveSource) readBoundedPackage(ctx context.Context, id string, read func(isessionstore.Transaction) error) error {
	tx, err := source.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if source.revisionInputs {
		// Preserve the opt-in revision reader's existing parent lock before opening
		// the budget snapshot, so its later FindInteraction cannot see a larger row.
		var found string
		if err = tx.QueryRowContext(ctx, `SELECT interaction_id FROM bkn_trace_interactions WHERE interaction_id=? FOR UPDATE`, id).Scan(&found); err != nil {
			return err
		}
	}
	// Variable-length schema fields are capped independently of collection row
	// overhead. Only scalar counts/lengths cross the SQL boundary at this stage.
	query := `SELECT SUM(row_count),SUM(payload_bytes) FROM (
 SELECT COUNT(*) row_count,COALESCE(SUM(COALESCE(OCTET_LENGTH(closure_manifest),0)+COALESCE(OCTET_LENGTH(record_integrity_json),0)),0) payload_bytes FROM bkn_trace_interactions WHERE interaction_id=?
 UNION ALL SELECT COUNT(*),COALESCE(SUM(COALESCE(OCTET_LENGTH(causation_event_ids),0)),0) FROM bkn_trace_operations WHERE interaction_id=?
 UNION ALL SELECT COUNT(*),COALESCE(SUM(COALESCE(OCTET_LENGTH(causation_event_ids),0)+COALESCE(OCTET_LENGTH(observed_evidence_refs),0)+COALESCE(OCTET_LENGTH(business_refs),0)+COALESCE(OCTET_LENGTH(artifact_refs),0)+COALESCE(OCTET_LENGTH(partial_reasons),0)),0) FROM bkn_trace_receipts WHERE interaction_id=?
 UNION ALL SELECT COUNT(*),COALESCE(SUM(COALESCE(OCTET_LENGTH(capability_profile),0)+OCTET_LENGTH(input_payload)+COALESCE(OCTET_LENGTH(output_payload),0)+COALESCE(OCTET_LENGTH(error_payload),0)),0) FROM bkn_trace_operation_call_facts WHERE interaction_id=?`
	args := []any{id, id, id, id}
	if source.revisionInputs {
		query += ` UNION ALL SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(included_receipt_ids)+OCTET_LENGTH(included_event_ids)+COALESCE(OCTET_LENGTH(partial_reasons),0)),0) FROM bkn_trace_assembly_revisions WHERE interaction_id=?
 UNION ALL SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(input_package)),0) FROM bkn_trace_revision_inputs WHERE interaction_id=?`
		args = append(args, id, id)
	}
	query += `) archive_budget`
	var rows, bytes int64
	if err = tx.QueryRowContext(ctx, query, args...).Scan(&rows, &bytes); err != nil {
		return err
	}
	// Even empty-payload rows occupy structs, IDs and JSON metadata. The row cap
	// prevents a tiny-byte aggregate from materializing an unbounded collection.
	if rows > int64(archivesvc.MaxTraceArchiveCandidateBytes/256) {
		return &archivesvc.PayloadBudgetError{InteractionID: id, Stage: "sql_rows", Actual: rows, Limit: archivesvc.MaxTraceArchiveCandidateBytes / 256, Unit: "rows"}
	}
	if bytes > int64(archivesvc.MaxTraceArchiveCandidateBytes) {
		return &archivesvc.PayloadBudgetError{InteractionID: id, Stage: "sql_payload", Actual: bytes, Limit: archivesvc.MaxTraceArchiveCandidateBytes, Unit: "bytes"}
	}
	adapter := &transaction{ctx: ctx, tx: tx}
	if err = read(adapter); err != nil {
		return err
	}
	if adapter.err != nil {
		return adapter.err
	}
	return tx.Commit()
}

func (source *TraceArchiveSource) Purge(ctx context.Context, kind observabilityvo.ArchiveKind, candidates []archivesvc.Candidate) error {
	if kind != observabilityvo.ArchiveKindTrace {
		return nil
	}
	return source.purge(ctx, candidates, nil)
}

// PurgeStreamedArchiveCore uses the existing Interaction source fence before
// allowing any technical delete. If another Interaction already owns a Trace,
// leave that Trace's documents available until its own archive runs.
func (source *TraceArchiveSource) PurgeStreamedArchiveCore(ctx context.Context, candidate archivesvc.Candidate, traceIDs []string, purgeTechnical func(context.Context, []string) error) error {
	if source.revisionInputs || purgeTechnical == nil || len(traceIDs) > archivesvc.MaxTraceArchiveTechnicalDocuments {
		return archivesvc.ErrIncompleteCandidates
	}
	return source.PurgeTraceArchiveCore(ctx, []archivesvc.Candidate{candidate}, func(ctx context.Context, _ []archivesvc.Candidate, sharedTraceIDs func([]string) ([]string, error)) error {
		shared, err := sharedTraceIDs(traceIDs)
		if err != nil {
			return err
		}
		return purgeTechnical(ctx, shared)
	})
}

// PurgeTraceArchiveCore verifies and locks the whole frozen SQL selection before
// releasing any Span. Only those verified interactions can be excluded from the
// lookup of live references, so technical cleanup can stay batched.
func (source *TraceArchiveSource) PurgeTraceArchiveCore(ctx context.Context, candidates []archivesvc.Candidate, purgeTechnical func(context.Context, []archivesvc.Candidate, func([]string) ([]string, error)) error) error {
	return source.purge(ctx, candidates, func(tx *sql.Tx, verified []archivesvc.Candidate) error {
		interactionIDs := make([]any, 0, len(verified))
		for _, candidate := range verified {
			interactionIDs = append(interactionIDs, candidate.ID)
		}
		return purgeTechnical(ctx, verified, func(traceIDs []string) ([]string, error) {
			return findSharedArchiveTraceIDs(ctx, tx, interactionIDs, traceIDs)
		})
	})
}

func findSharedArchiveTraceIDs(ctx context.Context, tx *sql.Tx, interactionIDs []any, traceIDs []string) ([]string, error) {
	if len(traceIDs) == 0 {
		return nil, nil
	}
	if len(interactionIDs) == 0 || len(interactionIDs) > archivesvc.MaxTraceArchiveCandidates {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	var shared []string
	for batch := range slices.Chunk(traceIDs, 500) {
		args := make([]any, 0, len(batch)+len(interactionIDs))
		for _, id := range batch {
			args = append(args, id)
		}
		args = append(args, interactionIDs...)
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT trace_id FROM bkn_trace_operation_call_facts
			WHERE trace_id IN (?`+strings.Repeat(",?", len(batch)-1)+`) AND interaction_id NOT IN (?`+strings.Repeat(",?", len(interactionIDs)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			shared = append(shared, id)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return shared, nil
}

func (source *TraceArchiveSource) purge(ctx context.Context, candidates []archivesvc.Candidate, beforeDelete func(*sql.Tx, []archivesvc.Candidate) error) error {
	var options *sql.TxOptions
	if source.revisionInputs || beforeDelete != nil {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := source.store.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	verified := make([]archivesvc.Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		var id string
		var version uint64
		var integritySize sql.NullInt64
		var integrity sql.NullString
		var manifestSize sql.NullInt64
		var liveManifest sql.NullString
		// A locking read sees the current version even after earlier candidates
		// opened a transaction snapshot. Bound metadata before it crosses SQL.
		query := fmt.Sprintf(`SELECT interaction_id,record_integrity_version,OCTET_LENGTH(record_integrity_json),CASE WHEN OCTET_LENGTH(record_integrity_json)<=%d THEN record_integrity_json ELSE NULL END,OCTET_LENGTH(closure_manifest),CASE WHEN OCTET_LENGTH(closure_manifest)<=%d THEN closure_manifest ELSE NULL END FROM bkn_trace_interactions WHERE interaction_id=? AND execution_status<>? FOR UPDATE`, isessionstore.MaxStoredRecordIntegrityBytes, archivesvc.MaxTraceArchiveCandidateBytes)
		err := tx.QueryRowContext(ctx, query, candidate.ID, sessionvo.InteractionActive).Scan(&id, &version, &integritySize, &integrity, &manifestSize, &liveManifest)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if integritySize.Valid && (integritySize.Int64 <= 0 || integritySize.Int64 > isessionstore.MaxStoredRecordIntegrityBytes || !integrity.Valid) {
			return errArchiveSQLUnverifiable
		}
		if manifestSize.Valid && (manifestSize.Int64 > archivesvc.MaxTraceArchiveCandidateBytes || !liveManifest.Valid) {
			return errArchiveSQLUnverifiable
		}
		if liveManifest.Valid {
			var currentManifest sessionvo.ClosureManifest
			if json.Unmarshal([]byte(liveManifest.String), &currentManifest) != nil {
				return errArchiveSQLUnverifiable
			}
			if err := verifyAnswerArtifactArchive(tx, ctx, &currentManifest, true); err != nil {
				return err
			}
		}
		var currentIntegrity []byte
		if integrity.Valid {
			currentIntegrity = []byte(integrity.String)
		}
		var frozen struct {
			Interaction struct {
				Manifest *sessionvo.ClosureManifest `json:"closure_manifest"`
			} `json:"interaction"`
		}
		if json.Unmarshal(candidate.Payload, &frozen) != nil {
			return errArchiveSQLUnverifiable
		}
		if err := verifyAnswerArtifactArchive(tx, ctx, frozen.Interaction.Manifest, true); err != nil {
			return err
		}
		if err := verifyFrozenSQLSource(candidate, version, currentIntegrity); err != nil {
			return err
		}
		if source.revisionInputs {
			if err := verifyRevisionArchiveForPurge(ctx, tx, id, candidate.Payload); err != nil {
				return err
			}
		}
		verified = append(verified, candidate)
	}
	if beforeDelete != nil && len(verified) != 0 {
		if err := beforeDelete(tx, verified); err != nil {
			return err
		}
	}
	for _, candidate := range verified {
		id := candidate.ID
		if source.revisionInputs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM bkn_trace_revision_inputs WHERE interaction_id=?`, id); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			`DELETE FROM bkn_trace_operation_call_facts WHERE interaction_id=?`,
			`DELETE FROM bkn_trace_receipts WHERE interaction_id=?`,
			`DELETE FROM bkn_trace_operations WHERE interaction_id=?`,
			`DELETE FROM bkn_trace_assembly_revisions WHERE interaction_id=?`,
			// Claim and Finish lock this same interaction first, so no retry
			// can be inserted after this history deletion and before commit.
			`DELETE FROM bkn_trace_record_integrity_retries WHERE interaction_id=?`,
			`DELETE FROM bkn_trace_interactions WHERE interaction_id=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func verifyAnswerArtifactArchive(tx *sql.Tx, ctx context.Context, manifest *sessionvo.ClosureManifest, locking bool) error {
	if manifest == nil || manifest.AnswerArtifactPersistence == nil {
		return nil
	}
	persistence := manifest.AnswerArtifactPersistence
	blocked := fmt.Errorf("%w: answer artifact persistence is not settled", archivesvc.ErrIncompleteCandidates)
	if persistence.State != sessionvo.AnswerArtifactSettled {
		return blocked
	}
	query := `SELECT status FROM bkn_trace_projection_outbox WHERE event_id=? AND event_type='artifact.persist_requested'`
	if locking {
		query += " FOR UPDATE"
	}
	var status string
	if err := tx.QueryRowContext(ctx, query, persistence.EventID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return blocked
		}
		return err
	}
	if status != "delivered" {
		return blocked
	}
	return nil
}

func (store *Store) LookupLinkedTraceIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	found := make(map[string]bool)
	if len(ids) == 0 {
		return found, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := store.db.QueryContext(ctx, `SELECT DISTINCT trace_id FROM bkn_trace_operation_call_facts WHERE trace_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = true
	}
	return found, rows.Err()
}
