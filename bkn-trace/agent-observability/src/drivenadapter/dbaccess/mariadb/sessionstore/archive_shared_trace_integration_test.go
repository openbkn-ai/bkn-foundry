// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

//go:build integration

package sessionstore

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/internal/testopensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/sessionvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/opensearchtraceaccess"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/port/driven/isessionstore"
)

func TestTraceArchivePreservesSharedSpansMariaDBOpenSearch(t *testing.T) {
	endpoint := os.Getenv("BKN_FROZEN_ARCHIVE_TEST_URL")
	if endpoint == "" {
		t.Skip("isolated OpenSearch required")
	}
	if endpoint != "http://127.0.0.1:39258" {
		t.Fatal("dedicated local OpenSearch endpoint required")
	}
	db := archiveConcurrencyDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	index := fmt.Sprintf("archive-shared-trace-test-%d", time.Now().UnixNano())
	client := &http.Client{Timeout: 5 * time.Second}
	call := func(ctx context.Context, method, path, body string, expected ...int) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, endpoint+"/"+index+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		for _, status := range expected {
			if response.StatusCode == status {
				return
			}
		}
		t.Fatalf("%s %s: got HTTP %d, expected %v", method, path, response.StatusCode, expected)
	}
	call(ctx, http.MethodPut, "", `{"mappings":{"properties":{"traceId":{"type":"text","fields":{"keyword":{"type":"keyword"}}}}}}`, http.StatusOK)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		call(cleanup, http.MethodDelete, "", "", http.StatusOK)
	})
	putSpan := func(name, traceID string) {
		call(ctx, http.MethodPut, "/_doc/"+name+"?refresh=true", fmt.Sprintf(`{"traceId":%q,"spanId":%q}`, traceID, name), http.StatusOK, http.StatusCreated)
	}
	checkSpan := func(name string, status int) {
		t.Helper()
		call(ctx, http.MethodGet, "/_doc/"+name, "", status)
	}
	const sharedTrace = "14a37da59be74fd39d93eaebb6686c91"
	const exclusiveTrace = "e4a37da59be74fd39d93eaebb6686c92"
	store := New(db)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, 0, -31)
	owner := sessionvo.Owner{ApplicationPrincipalID: "app", EffectiveSubjectType: sessionvo.SubjectUser, EffectiveSubjectID: "owner"}
	saveFact := func(tx isessionstore.Transaction, interaction, op, traceID string, at time.Time) {
		tx.SaveOperation(sessionvo.Operation{ID: op, ConversationID: "shared-conversation", InteractionID: interaction, OperationKey: op, ToolName: "query", AttemptStatus: sessionvo.AttemptCompleted, RowVersion: 1, CreatedAt: at, UpdatedAt: at})
		tx.SaveOperationCallFact(sessionvo.OperationCallFact{OperationID: op, Attempt: 1, ConversationID: "shared-conversation", InteractionID: interaction, ToolName: "query", Protocol: sessionvo.ProtocolMCP, TraceID: traceID, StartedAt: at, Status: sessionvo.AttemptCompleted})
	}
	if err := store.WithinTransaction(ctx, func(tx isessionstore.Transaction) error {
		tx.SaveConversation(sessionvo.Conversation{ID: "shared-conversation", Owner: owner, ExternalConversationKey: "shared-conversation", Generation: 1, Status: sessionvo.ConversationClosed, RowVersion: 1, CreatedAt: old, UpdatedAt: now})
		for i, item := range []struct {
			id string
			at time.Time
		}{{"older", old}, {"newer", now}} {
			tx.SaveInteraction(sessionvo.Interaction{ID: item.id, ConversationID: "shared-conversation", Ordinal: uint64(i + 1), ExecutionStatus: sessionvo.InteractionCompleted, EvidenceStatus: sessionvo.EvidenceComplete, StartIdempotencyKey: item.id, LeaseToken: item.id, LeaseExpiresAt: item.at.Add(time.Hour), RowVersion: 1, CreatedAt: item.at, UpdatedAt: item.at, TerminalAt: &item.at})
		}
		saveFact(tx, "older", "op-shared", sharedTrace, old)
		saveFact(tx, "older", "op-exclusive", exclusiveTrace, old)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	putSpan("shared", sharedTrace)
	putSpan("exclusive", exclusiveTrace)
	source := archivesvc.TraceBundleSource{Core: NewTraceArchiveSource(store), Technical: opensearchtraceaccess.NewArchiveStore(testopensearch.New(t, endpoint, opensearch.AuthConfig{}, 5*time.Second), index)}
	kind := observabilityvo.ArchiveKindTrace
	freeze := func(id string, cutoff time.Time) []archivesvc.Candidate {
		t.Helper()
		batch, err := source.FreezeBatch(ctx, kind, observabilityvo.ArchiveRange{To: cutoff})
		if err != nil || len(batch.Candidates) != 1 || batch.Candidates[0].ID != id {
			t.Fatalf("freeze %s: count=%d err=%v", id, len(batch.Candidates), err)
		}
		return batch.Candidates
	}
	candidates := freeze("older", now.Add(-time.Hour))
	if err := store.WithinTransaction(ctx, func(tx isessionstore.Transaction) error {
		saveFact(tx, "newer", "op-shared-late", sharedTrace, now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	putSpan("arrived-after-freeze", exclusiveTrace)
	if err := source.Purge(ctx, kind, candidates); err != nil {
		t.Fatal(err)
	}
	checkSpan("shared", http.StatusOK)
	checkSpan("exclusive", http.StatusNotFound)
	checkSpan("arrived-after-freeze", http.StatusOK)
	last := freeze("newer", now.Add(time.Hour))
	if _, err := db.ExecContext(ctx, `UPDATE bkn_trace_interactions SET record_integrity_version=record_integrity_version+1 WHERE interaction_id='newer'`); err != nil {
		t.Fatal(err)
	}
	if err := source.Purge(ctx, kind, last); err == nil {
		t.Fatal("stale SQL selection allowed technical cleanup")
	}
	checkSpan("shared", http.StatusOK)
	if err := source.Purge(ctx, kind, freeze("newer", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	checkSpan("shared", http.StatusNotFound)
}
