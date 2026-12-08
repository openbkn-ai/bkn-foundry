// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package sessionstore

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	v013 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v013"
	v014 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v014"
	v015 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v015"
	v016 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v016"
	v017 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v017"
	v018 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v018"
	v019 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v019"
	v020 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v020"
	v021 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v021"
	v022 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v022"
	v023 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v023"
	v024 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v024"
	v025 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v025"
	v031 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v031"
	v032 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v032"
	v033 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v033"
	v034 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v034"
	v035 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v035"
	v036 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v036"
	v037 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v037"
	v038 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v038"
	v039 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v039"
	v040 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v040"
	v041 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v041"
	v042 "github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/migrations/mariadb/v042"
)

// Migration is immutable once released. Every statement in SQL must be safe to
// re-run because MariaDB DDL commits before its ledger row can be recorded.
// Add schema changes as a new version; never edit an existing migration file.
type Migration struct {
	Version  string
	Checksum string
	SQL      string
}

func Migrations() []Migration {
	return newMigrationManifest([]struct {
		version string
		sql     string
	}{
		{version: "013", sql: v013.SchemaSQL()},
		{version: "014", sql: v014.SchemaSQL()},
		{version: "015", sql: v015.SchemaSQL()},
		{version: "016", sql: v016.SchemaSQL()},
		{version: "017", sql: v017.SchemaSQL()},
		{version: "018", sql: v018.SchemaSQL()},
		{version: "019", sql: v019.SchemaSQL()},
		{version: "020", sql: v020.SchemaSQL()},
		{version: "021", sql: v021.SchemaSQL()},
		{version: "022", sql: v022.SchemaSQL()},
		{version: "023", sql: v023.SchemaSQL()},
		{version: "024", sql: v024.SchemaSQL()},
		{version: "025", sql: v025.SchemaSQL()},
		{version: "031", sql: v031.SchemaSQL()},
		{version: "032", sql: v032.SchemaSQL()},
		{version: "033", sql: v033.SchemaSQL()},
		{version: "034", sql: v034.SchemaSQL()},
		{version: "035", sql: v035.SchemaSQL()},
		{version: "036", sql: v036.SchemaSQL()},
		{version: "037", sql: v037.SchemaSQL()},
		{version: "038", sql: v038.SchemaSQL()},
		{version: "039", sql: v039.SchemaSQL()},
		{version: "040", sql: v040.SchemaSQL()},
		{version: "041", sql: v041.SchemaSQL()},
		{version: "042", sql: v042.SchemaSQL()},
	})
}

func newMigrationManifest(entries []struct{ version, sql string }) []Migration {
	migrations := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		sum := sha256.Sum256([]byte(entry.sql))
		migrations = append(migrations, Migration{
			Version: entry.version, Checksum: hex.EncodeToString(sum[:]), SQL: entry.sql,
		})
	}
	return migrations
}

func SchemaSQL() string {
	migrations := Migrations()
	schema := make([]string, 0, len(migrations))
	for _, migration := range migrations {
		schema = append(schema, migration.SQL)
	}
	return strings.Join(schema, "\n")
}
