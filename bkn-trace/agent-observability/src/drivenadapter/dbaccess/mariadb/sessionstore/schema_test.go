// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package sessionstore_test

import (
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/dbaccess/mariadb/sessionstore"
)

func TestSchemaFreezesLifecycleAndDurableEvidenceConstraints(t *testing.T) {
	t.Parallel()

	schema := sessionstore.SchemaSQL()
	required := []string{
		"ADD COLUMN IF NOT EXISTS batch_progress LONGTEXT NULL",
		"bkn_trace_conversations",
		"idx_bkn_trace_receipt_conversation_summary",
		"idx_bkn_trace_call_fact_conversation_summary",
		"agent_name VARCHAR(128)",
		"actor_name_snapshot VARCHAR(255)",
		"creation_auth_method VARCHAR(32)",
		"uq_bkn_trace_conversation_generation",
		"uq_bkn_trace_conversation_current",
		"bkn_trace_interactions",
		"uq_bkn_trace_interaction_active",
		"bkn_trace_operations",
		"uq_bkn_trace_operation_key",
		"bkn_trace_receipts",
		"uq_bkn_trace_receipt_attempt",
		"bkn_trace_evidence_event_ledger",
		"uq_bkn_trace_event_stream_sequence",
		"started_at DATETIME(6) NOT NULL",
		"bkn_trace_projection_outbox",
		"bkn_trace_assembly_revisions",
		"bkn_trace_event_conflicts",
		"bkn_trace_projection_checkpoints",
		"bkn_trace_dlq",
		"bkn_trace_dlq_replay_audit",
		"bkn_trace_log_source_coverage",
		"bkn_trace_capture_policy_revisions",
		"bkn_trace_producer_instance_registrations",
		"bkn_trace_producer_closure_watermarks",
		"bkn_trace_evidence_ingest_rejections",
		"uq_bkn_trace_event_conflict_kafka_coordinate",
		"incoming_immutable_hash CHAR(64)",
		"bkn_trace_capture_control_state",
		"bkn_trace_capture_operations",
		"bkn_trace_capture_endpoint_leases",
		"bkn_trace_capture_operation_acknowledgements",
		"bkn_trace_capture_operation_events",
		"coverage_gap_reason VARCHAR(64)",
		"endpoint_kind VARCHAR(32)",
		"last_accepted_sequence BIGINT UNSIGNED NULL",
		"queue_empty BOOLEAN NULL",
		"PRIMARY KEY (operation_id, policy_revision, endpoint_kind, instance_id, process_boot_id)",
		"PRIMARY KEY (source_id, deployment_id)",
		"dropped_records BIGINT UNSIGNED NOT NULL DEFAULT 0",
		"bkn_trace_ee_provenance_analyses",
		"bkn_trace_ee_historical_provenance_projections",
		"bkn_trace_ee_historical_provenance_tombstones",
		"uq_provenance_projection_interaction_facts",
		"uq_provenance_projection_interaction (interaction_id)",
		"idx_provenance_analysis_interaction",
		"ADD COLUMN IF NOT EXISTS locale VARCHAR(16) NOT NULL DEFAULT 'zh-CN'",
	}
	for _, fragment := range required {
		if !strings.Contains(schema, fragment) {
			t.Errorf("schema is missing %q", fragment)
		}
	}
}

func TestMigrationsAreOrderedAndChecksumProtected(t *testing.T) {
	expectedChecksums := map[string]string{
		"042": "8909b1bbc3674edd122b62d3f12096af79843efe80b538b11d80652b60a94eaf",
		"040": "bb8855dc478738ba2340558c177eb894d0ba8d5c52b3ca853c885ffe14e7212f",
		"041": "dbf53ecba2cfd0c5dd40fe0a9d68f3e9f0bb12fdb48f5abc863cc46b6c3d1a8b",
		"038": "f3ce92e0c685cd3a44b6c1fd215cf8f2d946f57f3ec3193030d354f38fcb99e1",
		"039": "b47bf2a1600931898cccef96ba50915077a67c6f7738622d1a610231ab041873",
		"037": "4f0239ed18ef4e3c80c28eed4965768a6a484b387604adc0552f3b633031435b",
		"013": "b50a727e71cd7d6e61ad2795a965553359309d4cfbc58279ed08364eb2cf19c6",
		"014": "12ada5e84e6c1154dcb7e522804480d6a2c5d4cb2313c2a0883179d076e765e6",
		"015": "408e6cb3445f6116995da9852116f1795563f5ea17a65da667b6ec42a33dec2e",
		"016": "869da02928bed7950e7d0b2b3e609c806334a3839342e57631548f57b3ac1be4",
		"017": "f47e2ee9f70f0089c2cd225f5d28cc612b2f0c105d5ba001d55771636c02e349",
		"018": "9fd4c45b568a2a5c395ee09a4214a240d9e865239e1024f443559f45a97b89b8",
		"019": "4bdaffbf5877ae560a8aaf13dbcb69b88c7dfe6fd642e06be1da54827f9134a8",
		"020": "4e8e5084b1e913ede10b98f90718cd52f53931d65b11e2cff3b8e84719633d9f",
		"021": "64c0d52ae3905b89091b57f3a38eccdfcb5d97929c6a5f7faab192af5a67de12",
		"022": "5adcc651031c6fae874fd6f0b3f9b6a0c9fbe93df67091260dc75ebd5443b8f1",
		"023": "88dea8a624e36e27e0f066132ea85e0b2123ae7b04a1e6cc324ed91857d34fc5",
		"024": "b039105383abac38586dbff67c5d63a9c67a605c6c3c0493c00f4bad9057f1e6",
		"025": "8016090e353f20486f13dc92888ed7ec9b300126dc526dfa5db159148521ccbf",
		"031": "3fd14448f426aa6405c58cb816bfaf053e0fe05b40dfc4c97bf7cb9b61570a85",
		"032": "217207e904a420922327aa24be43b2aa6ea34979347be8d2af154ccea047cb13",
		"033": "61724a6fc17222f903dd3c51974cd3ecd21ed6b5364d11a3885d23b4fc3cbf6f",
		"034": "1b14bac1b8b381371e1d1a11c202f5ff2237986e327445a2feeb2541795515dd",
		"035": "23762452351bdc3dc29a7d08596753252856a27b4b3a40b461ac07907acf2f40",
		"036": "b394167924a39fec1ea535939b1592fff70fe1d22e6cc4ca7b98330e68c3495f",
	}
	migrations := sessionstore.Migrations()
	if len(migrations) != len(expectedChecksums) {
		t.Fatalf("expected %d embedded schema migrations, got %d", len(expectedChecksums), len(migrations))
	}
	for index, migration := range migrations {
		if migration.Version == "" || migration.Checksum == "" || migration.SQL == "" {
			t.Fatalf("migration %d is incomplete: %#v", index, migration)
		}
		if index > 0 && migrations[index-1].Version >= migration.Version {
			t.Fatalf("migrations are not strictly ordered: %q before %q", migrations[index-1].Version, migration.Version)
		}
		if expectedChecksum, found := expectedChecksums[migration.Version]; !found || migration.Checksum != expectedChecksum {
			t.Fatalf("migration %s checksum drifted: got %q want %q", migration.Version, migration.Checksum, expectedChecksum)
		}
	}
}

func TestSchemaEnforcesOneOperationCallFactPerAttempt(t *testing.T) {
	t.Parallel()

	tableDefinition := operationCallFactTableDefinition(t, sessionstore.SchemaSQL())
	required := []string{
		"operation_id VARCHAR(64)",
		"attempt_no INT UNSIGNED NOT NULL",
		"PRIMARY KEY (operation_id, attempt_no)",
		"INDEX idx_bkn_trace_operation_call_fact_interaction (interaction_id, started_at, operation_id, attempt_no)",
		"INDEX idx_bkn_trace_operation_call_fact_trace (trace_id, started_at, operation_id, attempt_no)",
	}
	for _, fragment := range required {
		if !strings.Contains(tableDefinition, fragment) {
			t.Errorf("operation call fact schema is missing %q", fragment)
		}
	}
}

func TestOperationCallFactSchemaStoresInputAndTerminalPayload(t *testing.T) {
	t.Parallel()

	tableDefinition := operationCallFactTableDefinition(t, sessionstore.SchemaSQL())
	required := []string{
		"conversation_id VARCHAR(64)",
		"interaction_id VARCHAR(64)",
		"receipt_id VARCHAR(64)",
		"tool_name VARCHAR(255) NOT NULL",
		"protocol VARCHAR(16)",
		"source_module VARCHAR(128)",
		"parent_operation_id VARCHAR(64)",
		"input_payload LONGTEXT NOT NULL",
		"output_payload LONGTEXT NULL",
		"error_payload LONGTEXT NULL",
		"request_id VARCHAR(128)",
		"trace_id VARCHAR(64)",
		"span_id VARCHAR(32)",
		"started_at DATETIME(6) NOT NULL",
		"finished_at DATETIME(6) NULL",
		"status VARCHAR(16)",
		"retryable BOOLEAN NOT NULL DEFAULT FALSE",
	}
	for _, fragment := range required {
		if !strings.Contains(tableDefinition, fragment) {
			t.Errorf("operation call fact schema is missing %q", fragment)
		}
	}
	if !strings.Contains(sessionstore.SchemaSQL(), "ADD COLUMN IF NOT EXISTS capability_profile LONGTEXT NULL") {
		t.Error("operation call fact migrations do not add capability_profile")
	}
}

func TestLifecycleSchemasDoNotStoreOperationPayloadHashes(t *testing.T) {
	t.Parallel()

	schema := sessionstore.SchemaSQL()
	for _, tableName := range []string{"bkn_trace_operations", "bkn_trace_receipts"} {
		tableDefinition := lifecycleTableDefinition(t, schema, tableName)
		for _, columnName := range []string{"normalized_input_hash", "payload_hash"} {
			if strings.Contains(tableDefinition, columnName) {
				t.Errorf("%s must not store %s", tableName, columnName)
			}
		}
	}
}

func TestLifecycleSchemaDropsLegacyOperationPayloadHashColumns(t *testing.T) {
	t.Parallel()

	schema := strings.Join(strings.Fields(sessionstore.SchemaSQL()), " ")
	required := []string{
		"ALTER TABLE bkn_trace_operations DROP COLUMN IF EXISTS normalized_input_hash",
		"ALTER TABLE bkn_trace_receipts DROP COLUMN IF EXISTS normalized_input_hash",
		"ALTER TABLE bkn_trace_receipts DROP COLUMN IF EXISTS payload_hash",
	}
	for _, statement := range required {
		if !strings.Contains(schema, statement) {
			t.Errorf("schema is missing one-time legacy column removal %q", statement)
		}
	}
}

func operationCallFactTableDefinition(t *testing.T, schema string) string {
	t.Helper()
	return lifecycleTableDefinition(t, schema, "bkn_trace_operation_call_facts")
}

func lifecycleTableDefinition(t *testing.T, schema, tableName string) string {
	t.Helper()
	tableStart := strings.Index(schema, "CREATE TABLE IF NOT EXISTS "+tableName)
	if tableStart < 0 {
		t.Fatalf("schema is missing %s", tableName)
	}
	tableEnd := strings.Index(schema[tableStart:], ";")
	if tableEnd < 0 {
		t.Fatalf("%s table definition is not terminated", tableName)
	}
	return schema[tableStart : tableStart+tableEnd]
}
