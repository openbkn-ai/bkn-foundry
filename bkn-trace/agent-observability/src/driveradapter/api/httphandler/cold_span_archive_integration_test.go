// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

//go:build integration

package httphandler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/sessionsvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/tracesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/evidencevo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/sessionvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/dbaccess/mariadb/archivestore"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/dbaccess/mariadb/sessionstore"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/opensearchtraceaccess"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/ossgatewayarchive"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/port/driven/isessionstore"
)

func TestColdSpanLateLinkRealStores(t *testing.T) {
	if os.Getenv("BKN_COLD_SPAN_ISOLATED_TEST") != "true" {
		t.Skip("isolated MariaDB, OpenSearch and object-store prefix required")
	}
	endpoint := os.Getenv("TEST_OPENSEARCH")
	dsn, err := mysql.ParseDSN(os.Getenv("TEST_DSN"))
	if err != nil || dsn.Net != "tcp" || dsn.Addr != "mariadb:3306" || endpoint != "http://opensearch:9200" || os.Getenv("POD_NAMESPACE") != "issue3459-8081-verify" {
		t.Fatal("refuse to use a non-isolated MariaDB or OpenSearch endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	prefix := fmt.Sprintf("cold3532-%d", time.Now().UnixNano())
	dbName := strings.ReplaceAll(prefix, "-", "_")
	dsn.DBName = ""
	admin, err := sql.Open("mysql", dsn.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if _, err = admin.ExecContext(ctx, "CREATE DATABASE `"+dbName+"`"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + dbName + "`"); err != nil {
			t.Error(err)
		}
	})
	dsn.DBName, dsn.ParseTime = dbName, true
	db, err := sql.Open("mysql", dsn.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	database := sessionstore.New(db)
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	search, err := opensearch.New(endpoint, opensearch.AuthConfig{}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(search.Close)
	if err := search.EnsureIndex(ctx, prefix, []byte(`{"mappings":{"properties":{"traceId":{"type":"text","fields":{"keyword":{"type":"keyword"}}},"spanId":{"type":"text","fields":{"keyword":{"type":"keyword"}}},"startTime":{"type":"date"}}}}`)); err != nil {
		t.Fatal(err)
	}
	objects := ossgatewayarchive.New(ossgatewayarchive.Config{BaseURL: "http://oss-gateway-backend.openbkn.svc.cluster.local:8080/api/v1", Prefix: "isolated-3532/" + prefix})
	if ready, err := objects.Availability(ctx); err != nil || !ready {
		t.Fatalf("test archive storage unavailable: %v", err)
	}
	cold := opensearchtraceaccess.NewColdSpanStore(search, prefix, objects)
	technical := opensearchtraceaccess.NewArchiveStore(search, prefix)
	technical.SetColdSpanReader(cold)
	query := tracesvc.New(opensearchtraceaccess.New(search, prefix))
	query.SetColdSpanReader(cold)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, 0, -31)
	const trace = "99999999999999999999999999999999"
	const linkedTrace = "88888888888888888888888888888888"
	put := func(id, traceID, parent string, at time.Time) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"traceId": traceID, "spanId": id, "parentSpanId": parent, "name": id, "startTime": at, "endTime": at.Add(time.Second), "resource": map[string]string{"service.name": "isolated-3532"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = search.IndexSearchableDocument(ctx, prefix, id, body); err != nil {
			t.Fatal(err)
		}
	}
	owner := sessionvo.Owner{ApplicationPrincipalID: "app", EffectiveSubjectType: sessionvo.SubjectUser, EffectiveSubjectID: "user-1"}
	seedFact := func(id, traceID, spanID string, at time.Time) {
		t.Helper()
		err := database.WithinTransaction(ctx, func(tx isessionstore.Transaction) error {
			op, receipt := id+"-op", id+"-receipt"
			tx.SaveConversation(sessionvo.Conversation{ID: id, Owner: owner, ExternalConversationKey: id, Generation: 1, Status: sessionvo.ConversationClosed, RowVersion: 1, CreatedAt: at, UpdatedAt: at})
			tx.SaveInteraction(sessionvo.Interaction{ID: id, ConversationID: id, Ordinal: 1, ExecutionStatus: sessionvo.InteractionCompleted, EvidenceStatus: sessionvo.EvidenceComplete, StartIdempotencyKey: id, LeaseToken: id, LeaseExpiresAt: at.Add(time.Hour), RowVersion: 1, CreatedAt: at, UpdatedAt: at, TerminalAt: &at})
			tx.SaveOperation(sessionvo.Operation{ID: op, ConversationID: id, InteractionID: id, OperationKey: op, ToolName: "query", AttemptStatus: sessionvo.AttemptCompleted, RowVersion: 1, CreatedAt: at, UpdatedAt: at})
			tx.SaveReceipt(sessionvo.Receipt{ID: receipt, SchemaVersion: "3.0.0", Owner: owner, ConversationID: id, InteractionID: id, OperationID: op, Attempt: 1, OperationKey: op, ToolName: "query", Status: sessionvo.ReceiptCompleted, EvidenceDurability: sessionvo.DurabilityDurable, RowVersion: 1, IssuedAt: at, TerminalAt: &at})
			tx.SaveOperationCallFact(sessionvo.OperationCallFact{OperationID: op, Attempt: 1, ConversationID: id, InteractionID: id, ReceiptID: receipt, ToolName: "query", Protocol: sessionvo.ProtocolMCP, TraceID: traceID, SpanID: spanID, StartedAt: at, Status: sessionvo.AttemptCompleted})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	put("cold-root", trace, "", old)
	put("cold-child", trace, "cold-root", old.Add(time.Second))
	put("linked-control", linkedTrace, "", old)
	seedFact("recent-control", linkedTrace, "linked-control", now)
	put("recent-control", "77777777777777777777777777777777", "", now)
	if _, err := search.IndexSearchableDocument(ctx, prefix, "missing-span-id", []byte(fmt.Sprintf(`{"traceId":%q,"startTime":%q}`, trace, old.Format(time.RFC3339Nano)))); err != nil {
		t.Fatal(err)
	}
	result, err := cold.Sweep(ctx, now.AddDate(0, 0, -30), database.LookupLinkedTraceIDs)
	if err != nil || result.Scanned != 4 || result.Linked != 1 || result.Archived != 2 || result.Invalid != 1 {
		t.Fatalf("cold sweep: %+v err=%v", result, err)
	}
	for _, id := range []string{"cold-root", "cold-child"} {
		if _, err := search.GetDocument(ctx, prefix, id); err != opensearch.ErrDocumentNotFound {
			t.Fatalf("cold Span is still in hot index: %s %v", id, err)
		}
	}
	for _, id := range []string{"linked-control", "recent-control", "missing-span-id"} {
		if _, err := search.GetDocument(ctx, prefix, id); err != nil {
			t.Fatalf("control Span removed: %s %v", id, err)
		}
	}
	matched, err := cold.ListColdSpanTraceIDs(ctx, []string{trace, linkedTrace})
	if err != nil || len(matched) != 1 || matched[0] != trace {
		t.Fatalf("catalog-only lookup did not isolate the affected trace: %+v err=%v", matched, err)
	}
	// Keep the corrupt control online through the sweep, then remove the isolated
	// fixture before exercising the ordinary Span browser's validation rules.
	if _, err := search.IndexSearchableDocument(ctx, prefix, "missing-span-id", []byte(`{"traceId":"nonfixture"}`)); err != nil {
		t.Fatal(err)
	}
	put("hot-child", trace, "cold-child", now)
	seedFact("late-association", trace, "hot-child", now.AddDate(0, 0, -9))
	service := sessionsvc.New(database, sessionsvc.Options{})
	handler := NewTraceHandlerWithTechnicalSources(query, fakeTechnicalTraceSummarySource{}, service)
	request := httptest.NewRequest(http.MethodGet, "/api/agent-observability/v1/traces/"+trace, nil)
	request = request.WithContext(context.WithValue(request.Context(), trustedQueryScopeContextKey{}, evidencevo.QueryScope{AccountID: "user-1", AccountType: "user", AccessProfile: &evidencevo.AccessProfile{ActorID: "user-1", EffectiveSubjectID: "user-1", AccountActive: true, Roles: []string{"admin"}}}))
	response := httptest.NewRecorder()
	handler.GetTechnicalTraceDetail(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("late-linked detail HTTP %d: %s", response.Code, response.Body.String())
	}
	assertColdSpanIDs(t, response.Body.String())
	page, err := query.ListTraceSpanPage(ctx, trace, "")
	if err != nil || len(page.Entries) != 3 {
		t.Fatalf("mixed Span page: count=%d err=%v", len(page.Entries), err)
	}
	stats, err := query.CountSpansByTraceIDs(ctx, []string{trace})
	if err != nil || stats[trace] != 3 {
		t.Fatalf("mixed Span count=%d err=%v", stats[trace], err)
	}
	core := sessionstore.NewTraceArchiveSource(database)
	bundle := archivesvc.TraceBundleSource{Core: core, Technical: technical}
	var streamed strings.Builder
	if _, err := bundle.StreamTraceArchive(ctx, "late-association", now.AddDate(0, 0, -7), &streamed); err != nil {
		t.Fatal(err)
	}
	assertColdSpanIDs(t, streamed.String())
	archive := archivesvc.New(archivestore.New(db), bundle, objects, archivesvc.Options{Now: func() time.Time { return now }, Location: time.UTC})
	job, err := archive.Create(ctx, observabilityvo.ArchiveKindTrace)
	if err != nil || job.Status != observabilityvo.ArchiveStatusCompleted {
		t.Fatalf("late-linked archive status=%s err=%v", job.Status, err)
	}
	download, err := archive.OpenDownload(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Content.Close()
	body, err := io.ReadAll(download.Content)
	if err != nil {
		t.Fatal(err)
	}
	assertColdSpanIDs(t, string(body))
	if _, err := search.GetDocument(ctx, prefix, "hot-child"); err != opensearch.ErrDocumentNotFound {
		t.Fatalf("verified archive did not purge hot child: %v", err)
	}
	coldRead, err := cold.ReadColdSpans(ctx, []string{trace})
	if err != nil || len(coldRead) != 2 {
		t.Fatalf("interaction cleanup removed cold copies: count=%d err=%v", len(coldRead), err)
	}
	t.Log("isolated cold cleanup preserved linked and recent controls; late-linked Trace detail, Span page and count, streamed archive, and downloaded interaction package all contain 3 spans")
}

func assertColdSpanIDs(t *testing.T, value string) {
	t.Helper()
	for _, id := range []string{"cold-root", "cold-child", "hot-child"} {
		if !strings.Contains(value, `"span_id":"`+id+`"`) && !strings.Contains(value, `"spanId":"`+id+`"`) {
			t.Errorf("missing Span %s", id)
		}
	}
}
