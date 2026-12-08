// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package sessionstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/sessionvo"
)

const maxStreamingTraceRowBytes = 4 << 20

// StreamArchiveCore copies one terminal interaction from a single SQL snapshot.
// It writes the original archive fields, leaving the object open for technical
// Trace fields. Child collections are encoded one row at a time.
func (source *TraceArchiveSource) StreamArchiveCore(ctx context.Context, id string, cutoff time.Time, output io.Writer) (archivesvc.StreamedTraceCore, error) {
	var result archivesvc.StreamedTraceCore
	if source.revisionInputs {
		return result, fmt.Errorf("%w: sealed revision inputs are unavailable in streamed archive", archivesvc.ErrIncompleteCandidates)
	}
	tx, err := source.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkStreamingTraceRowSizes(ctx, tx, id); err != nil {
		return result, err
	}
	adapter := &transaction{ctx: ctx, tx: tx}
	var rawIntegrity json.RawMessage
	interaction, err := scanInteractionRowsWithRawIntegrity(tx.QueryRowContext(ctx, interactionSelect+
		" WHERE interaction_id=? AND execution_status<>? AND terminal_at<?", id, sessionvo.InteractionActive, cutoff.UTC()), &rawIntegrity)
	if err != nil {
		return result, err
	}
	if interaction.TerminalAt == nil {
		return result, archivesvc.ErrIncompleteCandidates
	}
	if err := verifyAnswerArtifactArchive(tx, ctx, interaction.ClosureManifest, false); err != nil {
		return result, err
	}
	conversation, exists := adapter.PeekConversation(interaction.ConversationID)
	if !exists {
		if adapter.err != nil {
			return result, adapter.err
		}
		return result, archivesvc.ErrIncompleteCandidates
	}
	frozen := archiveInteraction{
		Interaction: interaction, IntegritySourceVersion: interaction.IntegritySourceVersion, StoredRecordIntegrity: rawIntegrity,
	}
	state := struct {
		Manifest  *sessionvo.ClosureManifest `json:"closure_manifest"`
		ID        string                     `json:"interaction_id"`
		Version   uint64                     `json:"record_integrity_version"`
		Integrity json.RawMessage            `json:"stored_record_integrity,omitempty"`
	}{interaction.ClosureManifest, id, interaction.IntegritySourceVersion, rawIntegrity}
	cleanup, err := json.Marshal(map[string]any{"interaction": state})
	if err != nil {
		return result, err
	}
	writer := &streamedTraceJSON{writer: output}
	writer.text(`{"conversation":`)
	writer.value(conversation)
	writer.text(`,"interaction":`)
	writer.value(frozen)
	writer.text(`,"operations":`)
	if err := writeTraceRows(writer, adapter, id, operationSelect+" WHERE interaction_id=? ORDER BY operation_id", true, func(row rowScanner) (sessionvo.Operation, error) {
		return scanOperationRowsWithDecoder(row, adapter.decodeEvidenceJSON)
	}); err != nil {
		return result, err
	}
	writer.text(`,"receipts":`)
	if err := writeTraceRows(writer, adapter, id, receiptSelect+" WHERE interaction_id=? ORDER BY receipt_id", true, func(row rowScanner) (sessionvo.Receipt, error) {
		return scanReceiptRowsWithDecoder(row, adapter.decodeEvidenceJSON)
	}); err != nil {
		return result, err
	}
	writer.text(`,"call_facts":`)
	traceIDs := make(map[string]struct{})
	if err := writeTraceRows(writer, adapter, id, operationCallFactSelect+" WHERE interaction_id=? ORDER BY started_at, operation_id, attempt_no", false, func(row rowScanner) (sessionvo.OperationCallFact, error) {
		fact, found := adapter.scanOperationCallFact(row)
		if !found {
			if adapter.err != nil {
				return fact, adapter.err
			}
			return fact, archivesvc.ErrIncompleteCandidates
		}
		if fact.TraceID != "" {
			traceIDs[fact.TraceID] = struct{}{}
		}
		if len(traceIDs) > archivesvc.MaxTraceArchiveTechnicalDocuments {
			return fact, &archivesvc.PayloadBudgetError{InteractionID: id, Stage: "technical_trace_ids", Actual: int64(len(traceIDs)), Limit: archivesvc.MaxTraceArchiveTechnicalDocuments, Unit: "rows"}
		}
		return fact, nil
	}); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	result = archivesvc.StreamedTraceCore{OccurredAt: *interaction.TerminalAt, CleanupPayload: cleanup, TraceIDs: make([]string, 0, len(traceIDs))}
	for id := range traceIDs {
		result.TraceIDs = append(result.TraceIDs, id)
	}
	sort.Strings(result.TraceIDs)
	return result, nil
}

func checkStreamingTraceRowSizes(ctx context.Context, tx *sql.Tx, id string) error {
	// Bound each MariaDB result row, regardless of the sum across the
	// interaction. Only lengths cross the network in this preflight.
	const query = `SELECT MAX(row_bytes) FROM (
 SELECT COALESCE(MAX(COALESCE(OCTET_LENGTH(closure_manifest),0)+COALESCE(OCTET_LENGTH(record_integrity_json),0)),0) row_bytes FROM bkn_trace_interactions WHERE interaction_id=?
 UNION ALL SELECT COALESCE(MAX(COALESCE(OCTET_LENGTH(causation_event_ids),0)),0) FROM bkn_trace_operations WHERE interaction_id=?
 UNION ALL SELECT COALESCE(MAX(COALESCE(OCTET_LENGTH(causation_event_ids),0)+COALESCE(OCTET_LENGTH(observed_evidence_refs),0)+COALESCE(OCTET_LENGTH(business_refs),0)+COALESCE(OCTET_LENGTH(artifact_refs),0)+COALESCE(OCTET_LENGTH(partial_reasons),0)),0) FROM bkn_trace_receipts WHERE interaction_id=?
 UNION ALL SELECT COALESCE(MAX(COALESCE(OCTET_LENGTH(capability_profile),0)+OCTET_LENGTH(input_payload)+COALESCE(OCTET_LENGTH(output_payload),0)+COALESCE(OCTET_LENGTH(error_payload),0)),0) FROM bkn_trace_operation_call_facts WHERE interaction_id=?
 ) archive_rows`
	var size int64
	if err := tx.QueryRowContext(ctx, query, id, id, id, id).Scan(&size); err != nil {
		return err
	}
	if size > maxStreamingTraceRowBytes {
		return &archivesvc.PayloadBudgetError{InteractionID: id, Stage: "sql_row_payload", Actual: size, Limit: maxStreamingTraceRowBytes, Unit: "bytes"}
	}
	return nil
}

type streamedTraceJSON struct {
	writer io.Writer
	err    error
}

func (output *streamedTraceJSON) text(value string) {
	if output.err == nil {
		_, output.err = io.WriteString(output.writer, value)
	}
}

func (output *streamedTraceJSON) value(value any) {
	if output.err != nil {
		return
	}
	var body []byte
	body, output.err = json.Marshal(value)
	if output.err == nil {
		_, output.err = output.writer.Write(body)
	}
}

func writeTraceRows[T any](output *streamedTraceJSON, adapter *transaction, id string, query string, nullable bool, scan func(rowScanner) (T, error)) error {
	if output.err != nil {
		return output.err
	}
	rows, err := adapter.tx.QueryContext(adapter.ctx, query, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	empty := true
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return err
		}
		if empty {
			output.text("[")
			empty = false
		} else {
			output.text(",")
		}
		output.value(row)
		if output.err != nil {
			return output.err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if empty && nullable {
		output.text("null")
	} else if empty {
		output.text("[]")
	} else {
		output.text("]")
	}
	return output.err
}
