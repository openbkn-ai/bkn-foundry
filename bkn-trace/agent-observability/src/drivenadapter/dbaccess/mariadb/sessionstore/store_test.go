// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package sessionstore

import (
	"strings"
	"testing"
	"time"

	v034 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v034"
)

func TestTransactionRetryDelayUsesBoundedExponentialJitter(t *testing.T) {
	t.Parallel()

	for attempt := 0; attempt < transactionRetries; attempt++ {
		maximum := 5 * time.Millisecond * time.Duration(1<<attempt)
		for sample := 0; sample < 100; sample++ {
			delay := transactionRetryDelay(attempt)
			if delay < 0 || delay > maximum {
				t.Fatalf("attempt %d delay %s exceeds [0,%s]", attempt, delay, maximum)
			}
		}
	}
}

func TestMigrationPlanRejectsDatabaseAheadOfBinary(t *testing.T) {
	_, err := migrationPlan(Migrations(), map[string]string{"999": "unknown"})
	if err == nil || !strings.Contains(err.Error(), "newer than this BKN Trace image") {
		t.Fatalf("expected database-ahead error, got %v", err)
	}
}

func TestMigrationPlanRejectsChecksumDrift(t *testing.T) {
	migration := Migrations()[0]
	_, err := migrationPlan(Migrations(), map[string]string{migration.Version: "changed"})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("expected checksum error, got %v", err)
	}
}

func TestMigrationPlanReturnsOnlyUnappliedVersions(t *testing.T) {
	migrations := Migrations()
	applied := map[string]string{migrations[0].Version: migrations[0].Checksum}
	plan, err := migrationPlan(migrations, applied)
	if err != nil {
		t.Fatalf("plan migrations: %v", err)
	}
	if len(plan) != len(migrations)-1 || plan[0].Version != migrations[1].Version {
		t.Fatalf("unexpected migration plan: %#v", plan)
	}
}

func TestMigrationPlanUpgradesExistingCoreSchemaThroughTenantRemoval(t *testing.T) {
	migrations := Migrations()
	applied := make(map[string]string, 4)
	for _, migration := range migrations[:4] {
		applied[migration.Version] = migration.Checksum
	}
	plan, err := migrationPlan(migrations, applied)
	if err != nil {
		t.Fatalf("plan latest schema migration: %v", err)
	}
	if len(plan) != 21 || plan[20].Version != "042" || plan[0].Version != "017" || !strings.Contains(plan[0].SQL, "bkn_trace_ee_provenance_analyses") ||
		plan[2].Version != "019" || !strings.Contains(plan[2].SQL, "bkn_trace_ee_historical_provenance_projections") ||
		plan[3].Version != "020" || !strings.Contains(plan[3].SQL, "DROP COLUMN IF EXISTS business_domain_id") ||
		plan[4].Version != "021" || !strings.Contains(plan[4].SQL, "bkn_trace_ee_historical_provenance_projections") ||
		plan[5].Version != tenantRemovalMigrationVersion || !strings.Contains(plan[5].SQL, "bkn_trace_conversations") ||
		plan[6].Version != "023" || !strings.Contains(plan[6].SQL, "bkn_trace_ee_current_explanations") ||
		plan[7].Version != "024" || !strings.Contains(plan[7].SQL, "access_profile_fingerprint") ||
		plan[8].Version != "025" || !strings.Contains(plan[8].SQL, "capability_profile") ||
		plan[9].Version != "031" || !strings.Contains(plan[9].SQL, "bkn_audit.audit_event_dedup") ||
		plan[10].Version != "032" || !strings.Contains(plan[10].SQL, "bkn_trace_evidence_ingest_rejections") ||
		plan[11].Version != "033" || !strings.Contains(plan[11].SQL, "bkn_trace_capture_control_state") ||
		plan[12].Version != "034" || !strings.Contains(plan[12].SQL, "bkn_trace_evidence_migration_manifests") ||
		plan[13].Version != "035" || !strings.Contains(plan[13].SQL, "record_integrity_version") ||
		plan[14].Version != "036" || !strings.Contains(plan[14].SQL, "idx_bkn_trace_receipt_conversation_summary") ||
		plan[15].Version != "037" || !strings.Contains(plan[15].SQL, "idx_bkn_trace_receipt_trace_root") || plan[16].Version != "038" || !strings.Contains(plan[16].SQL, "batch_progress LONGTEXT NULL") || plan[17].Version != "039" || plan[18].Version != "040" || plan[19].Version != "041" || !strings.Contains(plan[19].SQL, "bkn_trace_archive_runs") {
		t.Fatalf("unexpected tenant-only schema plan: %#v", plan)
	}
}

func TestMigrationPlanRemovesTenantScopeFromHistoricalProvenanceProjection(t *testing.T) {
	migrations := Migrations()
	if len(migrations) == 0 {
		t.Fatal("migration manifest is empty")
	}
	var projectionMigration Migration
	for _, m := range migrations {
		if m.Version == "021" {
			projectionMigration = m
		}
	}
	if projectionMigration.Version != "021" ||
		!strings.Contains(projectionMigration.SQL, "bkn_trace_ee_historical_provenance_projections") ||
		!strings.Contains(projectionMigration.SQL, "DROP COLUMN IF EXISTS tenant_id") {
		t.Fatalf("expected v021 to remove projection tenant scope, got %#v", projectionMigration)
	}
}

func TestMigrationPlanRemovesTenantScopeFromEveryCoreTable(t *testing.T) {
	migrations := Migrations()
	var tenantMigration Migration
	for _, m := range migrations {
		if m.Version == tenantRemovalMigrationVersion {
			tenantMigration = m
		}
	}
	if tenantMigration.Version != tenantRemovalMigrationVersion {
		t.Fatalf("tenant removal migration must be present: %#v", tenantMigration)
	}
	for _, table := range []string{
		"bkn_trace_conversations",
		"bkn_trace_idempotency_records",
		"bkn_trace_receipts",
		"bkn_trace_evidence_event_ledger",
		"bkn_trace_event_conflicts",
		"bkn_trace_archive_jobs",
	} {
		if !strings.Contains(tenantMigration.SQL, "ALTER TABLE "+table+" DROP COLUMN IF EXISTS tenant_id") {
			t.Errorf("tenant removal migration does not drop %s.tenant_id", table)
		}
	}
}

func TestMigrationPlanAddsLocaleToExistingProvenanceHistory(t *testing.T) {
	migrations := Migrations()
	applied := make(map[string]string, 5)
	for _, migration := range migrations[:5] {
		applied[migration.Version] = migration.Checksum
	}
	plan, err := migrationPlan(migrations, applied)
	if err != nil {
		t.Fatalf("plan provenance locale migration: %v", err)
	}
	if len(plan) != 20 || plan[19].Version != "042" || plan[0].Version != "018" ||
		!strings.Contains(plan[0].SQL, "ADD COLUMN IF NOT EXISTS locale") ||
		!strings.Contains(plan[0].SQL, "DEFAULT 'zh-CN'") ||
		plan[1].Version != "019" || !strings.Contains(plan[1].SQL, "bkn_trace_ee_historical_provenance_tombstones") ||
		plan[2].Version != "020" || !strings.Contains(plan[2].SQL, "DROP COLUMN IF EXISTS business_domain_id") ||
		plan[3].Version != "021" || !strings.Contains(plan[3].SQL, "bkn_trace_ee_historical_provenance_projections") ||
		plan[4].Version != tenantRemovalMigrationVersion || !strings.Contains(plan[4].SQL, "bkn_trace_conversations") ||
		plan[6].Version != "024" || !strings.Contains(plan[6].SQL, "access_profile_fingerprint") ||
		plan[7].Version != "025" || !strings.Contains(plan[7].SQL, "capability_profile") ||
		plan[8].Version != "031" || !strings.Contains(plan[8].SQL, "bkn_audit.audit_event_dedup") ||
		plan[9].Version != "032" || !strings.Contains(plan[9].SQL, "bkn_trace_evidence_ingest_rejections") ||
		plan[10].Version != "033" || !strings.Contains(plan[10].SQL, "bkn_trace_capture_control_state") ||
		plan[11].Version != "034" || !strings.Contains(plan[11].SQL, "bkn_trace_evidence_migration_manifests") ||
		plan[12].Version != "035" || !strings.Contains(plan[12].SQL, "record_integrity_version") ||
		plan[13].Version != "036" || !strings.Contains(plan[13].SQL, "idx_bkn_trace_call_fact_conversation_summary") || plan[14].Version != "037" || plan[15].Version != "038" || plan[16].Version != "039" || plan[17].Version != "040" || plan[18].Version != "041" {
		t.Fatalf("unexpected provenance locale migration plan: %#v", plan)
	}
}

func TestMigrationPlanRejectsAppliedVersionGap(t *testing.T) {
	migrations := Migrations()
	applied := map[string]string{
		migrations[0].Version: migrations[0].Checksum,
		migrations[2].Version: migrations[2].Checksum,
	}
	if _, err := migrationPlan(migrations, applied); err == nil || !strings.Contains(err.Error(), "not a contiguous prefix") {
		t.Fatalf("expected version-gap error, got %v", err)
	}
}

func TestSplitSQLStatementsKeepsSemicolonsInQuotedValues(t *testing.T) {
	statements, err := splitSQLStatements("INSERT INTO example VALUES ('a;b'); CREATE TABLE test (id INT);")
	if err != nil {
		t.Fatalf("split statements: %v", err)
	}
	if len(statements) != 2 || !strings.Contains(statements[0], "'a;b'") {
		t.Fatalf("unexpected statements: %#v", statements)
	}
}

func TestSplitSQLStatementsIgnoresSemicolonsInComments(t *testing.T) {
	statements, err := splitSQLStatements("-- ignored;\nCREATE TABLE first_table (id INT); # ignored;\n/* ignored; */ CREATE TABLE second_table (id INT);")
	if err != nil {
		t.Fatalf("split statements: %v", err)
	}
	if len(statements) != 2 {
		t.Fatalf("expected two statements, got %#v", statements)
	}
}

func TestSplitSQLStatementsKeepsDelimitedTriggerBodyAsOneStatement(t *testing.T) {
	statements, err := splitSQLStatements(v034.SchemaSQL())
	if err != nil {
		t.Fatalf("split v034 statements: %v", err)
	}
	triggerCount := 0
	for _, statement := range statements {
		if strings.HasPrefix(statement, "CREATE TRIGGER IF NOT EXISTS ") {
			triggerCount++
			if !strings.Contains(statement, "BEGIN") || !strings.Contains(statement, "END") {
				t.Fatalf("trigger was split: %q", statement)
			}
		}
	}
	if triggerCount != 8 {
		t.Fatalf("v034 trigger count = %d, want 8", triggerCount)
	}
}

func TestMigrationPlanAppendsEvidenceMigrationAfterExistingLedger(t *testing.T) {
	applied := make(map[string]string)
	for _, migration := range Migrations() {
		if migration.Version == "034" {
			break
		}
		applied[migration.Version] = migration.Checksum
	}
	plan, err := migrationPlan(Migrations(), applied)
	if err != nil {
		t.Fatalf("plan evidence migration after v033: %v", err)
	}
	if len(plan) != 9 || plan[8].Version != "042" || plan[0].Version != "034" || plan[1].Version != "035" || plan[2].Version != "036" || plan[3].Version != "037" || plan[4].Version != "038" || plan[5].Version != "039" || plan[6].Version != "040" || plan[7].Version != "041" {
		t.Fatalf("plan after v033 = %#v; want v034 through v042", plan)
	}
}

func TestSchemaMigrationLockNameIsScopedAndBounded(t *testing.T) {
	first := schemaMigrationLockName("first_database")
	second := schemaMigrationLockName("second_database")
	if first == second || len(first) > 64 {
		t.Fatalf("unexpected scoped lock names: %q and %q", first, second)
	}
}
