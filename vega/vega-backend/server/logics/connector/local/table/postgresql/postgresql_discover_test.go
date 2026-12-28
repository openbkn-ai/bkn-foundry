// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package postgresql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestPostgresqlConnectorTableTypeFromRelKind(t *testing.T) {
	connector := &PostgresqlConnector{}
	tests := []struct {
		name    string
		relKind string
		want    string
	}{
		{name: "regular table", relKind: "r", want: "table"},
		{name: "partitioned table", relKind: "p", want: "table"},
		{name: "foreign table", relKind: "f", want: "table"},
		{name: "view", relKind: "v", want: "view"},
		{name: "materialized view", relKind: "m", want: "materialized_view"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := connector.mapTableType(tt.relKind); got != tt.want {
				t.Fatalf("expected %s, got %s", tt.want, got)
			}
		})
	}
}

func TestPostgresqlConnectorListTables(t *testing.T) {
	t.Run("rejects scope before connecting", func(t *testing.T) {
		connector := &PostgresqlConnector{config: &postgresqlConfig{Schemas: []string{"app"}}}
		connected := false
		patches := gomonkey.ApplyMethod(connector, "Connect", func(_ *PostgresqlConnector, _ context.Context) error {
			connected = true
			return errors.New("unexpected connection attempt")
		})
		defer patches.Reset()

		tables, err := connector.listTables(context.Background(), "outside", "")
		require.ErrorContains(t, err, "scope")
		assert.Nil(t, tables)
		assert.False(t, connected)
	})
	t.Run("excludes partition children and accepts null optional description", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
		if err != nil {
			t.Fatalf("sqlmock.New returned error: %v", err)
		}
		defer func() { _ = db.Close() }()

		connector := &PostgresqlConnector{
			config: &postgresqlConfig{
				Database: "appdb",
				Schemas:  []string{"public", "analytics"},
			},
			connected: true,
			db:        db,
		}

		rows := sqlmock.NewRows([]string{"table_schema", "table_name", "relkind", "description"}).
			AddRow("public", "orders", "r", "ordinary table").
			AddRow("public", "orders_partitioned", "p", "partitioned parent table").
			AddRow("analytics", "orders_view", "v", "view").
			AddRow("public", "undocumented", "r", nil)

		mock.ExpectQuery("(?s).*has_table_privilege.*has_schema_privilege.*pg_catalog\\.pg_inherits.*i\\.inhrelid = c\\.oid.*n\\.nspname IN.*").
			WithArgs("r", "v", "f", "m", "p", "t", "SELECT", "USAGE", "information_schema", "pg_catalog", "pg_toast", "public", "analytics").
			WillReturnRows(rows)

		tables, err := connector.ListTables(context.Background())
		if err != nil {
			t.Fatalf("ListTables returned error: %v", err)
		}

		if len(tables) != 4 {
			t.Fatalf("expected 4 tables, got %d", len(tables))
		}
		if tables[0].Name != "orders" || tables[0].TableType != "table" || tables[0].Database != "appdb" || tables[0].Schema != "public" {
			t.Fatalf("unexpected ordinary table metadata: %+v", tables[0])
		}
		if tables[1].Name != "orders_partitioned" || tables[1].TableType != "table" {
			t.Fatalf("unexpected partitioned parent metadata: %+v", tables[1])
		}
		if tables[2].Name != "orders_view" || tables[2].TableType != "view" {
			t.Fatalf("unexpected view metadata: %+v", tables[2])
		}
		if tables[3].Name != "undocumented" || tables[3].Description != "" {
			t.Fatalf("unexpected undocumented table metadata: %+v", tables[3])
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations were not met: %v", err)
		}
	})
}

func TestPostgresqlConnectorGetMetadata(t *testing.T) {
	for _, tt := range []struct {
		name        string
		versionErr  error
		versionNull bool
		want        map[string]any
	}{
		{
			name: "includes version when available",
			want: map[string]any{
				"version":        "PostgreSQL 16",
				"server_version": "16",
				"TimeZone":       "UTC",
				"schemas":        []string{"public"},
				"cluster_mode":   "standalone",
			},
		},
		{
			name:       "returns version query error",
			versionErr: errors.New("permission denied"),
		},
		{
			name:        "rejects null version",
			versionNull: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				require.NoError(t, db.Close())
				require.NoError(t, mock.ExpectationsWereMet())
			})

			connector := &PostgresqlConnector{config: &postgresqlConfig{}, connected: true, db: db}
			versionQuery := mock.ExpectQuery(`SELECT version\(\)`)
			if tt.versionErr != nil {
				versionQuery.WillReturnError(tt.versionErr)
			} else if tt.versionNull {
				versionQuery.WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(nil))
			} else {
				versionQuery.WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("PostgreSQL 16"))
			}
			if tt.versionErr == nil && !tt.versionNull {
				mock.ExpectQuery(`SELECT name, setting\s+FROM pg_settings`).
					WillReturnRows(sqlmock.NewRows([]string{"name", "setting"}).
						AddRow("server_version", "16").
						AddRow("TimeZone", "UTC"))
				mock.ExpectQuery(`FROM pg_catalog\.pg_class c JOIN pg_catalog\.pg_namespace n`).
					WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("public"))
			}

			metadata, err := connector.GetMetadata(context.Background())
			if tt.versionErr != nil {
				require.ErrorIs(t, err, tt.versionErr)
				assert.Nil(t, metadata)
				return
			}
			if tt.versionNull {
				require.ErrorContains(t, err, "required database metadata contains NULL")
				assert.Nil(t, metadata)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, metadata)
		})
	}
}

func TestPostgresqlConnectorListSchemas(t *testing.T) {
	t.Run("default scope includes only schemas with discoverable tables", func(t *testing.T) {
		connector, mock := newPostgresqlConnectorMock(t, nil)
		defer cleanupPostgresqlConnectorMock(t, connector, mock)
		connector.connected = true
		mock.ExpectQuery(`(?s)SELECT DISTINCT n\.nspname FROM pg_catalog\.pg_class c JOIN pg_catalog\.pg_namespace n.*c\.relkind IN.*has_table_privilege.*has_schema_privilege.*NOT pg_is_other_temp_schema.*NOT EXISTS.*pg_catalog\.pg_inherits.*ORDER BY n\.nspname`).
			WithArgs("r", "v", "f", "m", "p", "t", "SELECT", "USAGE", "information_schema", "pg_catalog", "pg_toast").
			WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("analytics").AddRow("public"))

		schemas, err := connector.listSchemas(context.Background())

		require.NoError(t, err)
		assert.Equal(t, []string{"analytics", "public"}, schemas)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("configured scope retains existing empty schemas", func(t *testing.T) {
		connector, mock := newPostgresqlConnectorMock(t, []string{"public", "empty"})
		defer cleanupPostgresqlConnectorMock(t, connector, mock)
		connector.connected = true
		mock.ExpectQuery(`SELECT n\.nspname FROM pg_catalog\.pg_namespace n.*n\.nspname IN.*ORDER BY n\.nspname`).
			WithArgs("information_schema", "pg_catalog", "pg_toast", "public", "empty").
			WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("empty").AddRow("public"))

		schemas, err := connector.listSchemas(context.Background())

		require.NoError(t, err)
		assert.Equal(t, []string{"empty", "public"}, schemas)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("configured scope omits missing schemas", func(t *testing.T) {
		connector, mock := newPostgresqlConnectorMock(t, []string{"public", "missing"})
		defer cleanupPostgresqlConnectorMock(t, connector, mock)
		connector.connected = true
		mock.ExpectQuery(`SELECT n\.nspname FROM pg_catalog\.pg_namespace n.*n\.nspname IN.*ORDER BY n\.nspname`).
			WithArgs("information_schema", "pg_catalog", "pg_toast", "public", "missing").
			WillReturnRows(sqlmock.NewRows([]string{"nspname"}).AddRow("public"))

		schemas, err := connector.listSchemas(context.Background())

		require.NoError(t, err)
		assert.Equal(t, []string{"public"}, schemas)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestPostgresqlConnectorFetchColumns(t *testing.T) {
	t.Run("money definition is reused across tables including zero scale", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, compatibility: postgresqlCompatibility{}}
		mock.ExpectQuery(regexp.QuoteMeta(postgresqlLateralProbe)).WillReturnRows(sqlmock.NewRows([]string{"result"}).AddRow(1))
		mock.ExpectQuery(regexp.QuoteMeta(postgresqlWithOrdinalityProbe)).WillReturnRows(sqlmock.NewRows([]string{"result"}).AddRow(1))
		mock.ExpectQuery(regexp.QuoteMeta(postgresqlMoneyScaleProbe)).WillReturnRows(sqlmock.NewRows([]string{"scale"}).AddRow(0))
		connector.compatibility, err = detectPostgresqlCompatibility(t.Context(), db)
		require.NoError(t, err)
		for _, name := range []string{"payments", "refunds"} {
			mock.ExpectQuery("FROM pg_catalog.pg_class").WithArgs("public", name).WillReturnRows(sqlmock.NewRows([]string{
				"name", "oid", "kind", "type", "typmod", "not_null", "default", "collation", "position", "description",
			}).AddRow("amount", 790, "b", "money", -1, false, nil, "", 1, "")).RowsWillBeClosed()
			mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", name).WillReturnRows(sqlmock.NewRows([]string{"readable"}).AddRow(true))
			mock.ExpectQuery("FROM pg_catalog.pg_constraint con").WithArgs("public", name).WillReturnRows(sqlmock.NewRows([]string{"column_name"})).RowsWillBeClosed()
			table := &interfaces.TableMeta{Schema: "public", Name: name}
			require.NoError(t, connector.fetchColumns(t.Context(), table))
			require.Len(t, table.Columns, 1)
			assert.Equal(t, 19, table.Columns[0].NumPrecision)
			assert.Zero(t, table.Columns[0].NumScale)
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})

	for _, tc := range []struct {
		name  string
		scale driver.Value
	}{
		{name: "money with zero fractional digits", scale: int64(0)},
		{name: "money with two fractional digits", scale: int64(2)},
		{name: "money with three fractional digits", scale: int64(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(1)
			connector := &PostgresqlConnector{db: db, compatibility: postgresqlCompatibility{}}
			mock.ExpectQuery(regexp.QuoteMeta(postgresqlLateralProbe)).WillReturnRows(sqlmock.NewRows([]string{"result"}).AddRow(1))
			mock.ExpectQuery(regexp.QuoteMeta(postgresqlWithOrdinalityProbe)).WillReturnRows(sqlmock.NewRows([]string{"result"}).AddRow(1))
			mock.ExpectQuery(regexp.QuoteMeta(postgresqlMoneyScaleProbe)).WillReturnRows(sqlmock.NewRows([]string{"scale"}).AddRow(tc.scale))
			connector.compatibility, err = detectPostgresqlCompatibility(t.Context(), db)
			require.NoError(t, err)
			mock.ExpectQuery("FROM pg_catalog.pg_class").WithArgs("public", "payments").WillReturnRows(sqlmock.NewRows([]string{
				"name", "oid", "kind", "type", "typmod", "not_null", "default", "collation", "position", "description",
			}).AddRow("amount", 790, "b", "money", -1, false, nil, "", 1, "").
				AddRow("credit", 9100, "d", "money_domain", -1, false, nil, "", 2, "")).RowsWillBeClosed()
			mock.ExpectQuery("WITH RECURSIVE domain_chain").WithArgs(int64(9100)).WillReturnRows(sqlmock.NewRows([]string{
				"domain_oid", "base_type", "base_type_kind", "base_typmod", "domain_not_null", "domain_default", "check_constraint",
			}).AddRow(9100, "money", "b", -1, true, nil, ""))
			mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", "payments").WillReturnRows(sqlmock.NewRows([]string{"readable"}).AddRow(true))
			mock.ExpectQuery("FROM pg_catalog.pg_constraint con").WithArgs("public", "payments").WillReturnRows(sqlmock.NewRows([]string{"column_name"}))

			table := &interfaces.TableMeta{Schema: "public", Name: "payments", Columns: []interfaces.TableColumnMeta{{Name: "previous"}}, PKs: []string{"previous"}}
			err = connector.fetchColumns(t.Context(), table)
			require.NoError(t, err)
			require.Len(t, table.Columns, 2)
			for _, column := range table.Columns {
				require.NotNil(t, column.Filterable)
				assert.True(t, *column.Filterable)
				assert.Equal(t, "money", column.Type)
				assert.Equal(t, 19, column.NumPrecision)
				assert.Equal(t, int(tc.scale.(int64)), column.NumScale)
				assert.Equal(t, interfaces.DataType_Decimal, connector.MapType(column.Type))
			}
			assert.Equal(t, "money_domain", table.Columns[1].AliasType)
			assert.False(t, table.Columns[1].Nullable)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("zero-column tables are supported", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{config: &postgresqlConfig{Database: "appdb"}, connected: true, db: db, compatibility: postgresqlCompatibility{lateral: true, withOrdinality: true}}
		mock.ExpectQuery("FROM pg_catalog.pg_class").WithArgs("public", "empty_table").WillReturnRows(sqlmock.NewRows([]string{"column"})).RowsWillBeClosed()
		mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", "empty_table").WillReturnRows(sqlmock.NewRows([]string{"readable"}).AddRow(true))
		mock.ExpectQuery("FROM pg_catalog.pg_constraint con").WithArgs("public", "empty_table").WillReturnRows(sqlmock.NewRows([]string{"column_name"})).RowsWillBeClosed()
		table := &interfaces.TableMeta{Schema: "public", Name: "empty_table", Columns: []interfaces.TableColumnMeta{{Name: "old"}}, PKs: []string{"old"}}
		require.NoError(t, connector.fetchColumns(context.Background(), table))
		assert.Empty(t, table.Columns)
		assert.Empty(t, table.PKs)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New returned error: %v", err)
	}
	defer func() { _ = db.Close() }()

	connector := &PostgresqlConnector{
		config:        &postgresqlConfig{Database: "appdb"},
		connected:     true,
		db:            db,
		compatibility: postgresqlCompatibility{lateral: true, withOrdinality: true},
	}
	mock.ExpectQuery("(?s)SELECT a.attname AS column_name.*a.atttypid AS type_oid.*FROM pg_catalog.pg_class.*c\\.relkind IN \\('r', 'v', 'f', 'm', 'p'\\)").
		WithArgs("public", "orders").
		WillReturnRows(sqlmock.NewRows([]string{
			"column_name", "type_oid", "type_kind", "type_name", "type_modifier",
			"column_not_null", "column_default", "collation_name", "ordinal_position", "description",
		}).
			AddRow("id", 23, "b", "int4", -1, true, nil, "", 1, "").
			AddRow("customer_id", 9100, "d", "customer_id_domain", -1, false, nil, "", 2, "").
			AddRow("code", 1043, "b", "varchar", 68, false, nil, "C", 3, "").
			AddRow("amount", 1700, "b", "numeric", int64((10<<16)|2)+4, false, nil, "", 4, "").
			AddRow("occurred_at", 1114, "b", "timestamp", 3, false, nil, "", 5, "").
			AddRow("legacy_code", 9200, "d", "legacy_code_domain", -1, false, nil, "", 6, "").
			AddRow("status", 9300, "e", "order_status", -1, false, nil, "", 7, "order state").
			AddRow("state", 9400, "d", "order_state_domain", -1, false, nil, "", 8, "state domain").
			AddRow("rounded", 1700, "b", "numeric", int64((2<<16)|2045)+4, false, nil, "", 9, "").
			AddRow("received_at", 1184, "b", "timestamptz", -1, false, nil, "", 10, "").
			AddRow("whole_seconds_at", 1114, "b", "timestamp", 0, false, nil, "", 11, ""))
	mock.ExpectQuery(`(?s)WITH RECURSIVE domain_chain.*root\.oid IN \(\$1, \$2, \$3\).*pg_catalog\.pg_constraint`).
		WithArgs(int64(9100), int64(9200), int64(9400)).
		WillReturnRows(sqlmock.NewRows([]string{
			"domain_oid", "base_type", "base_type_kind", "base_typmod", "domain_not_null", "domain_default", "check_constraint",
		}).
			AddRow(9100, " INT4 ", "b", -1, true, "42", "CHECK ((VALUE > 0)); CHECK ((VALUE < 1000))").
			AddRow(9400, "order_status", "e", -1, false, nil, ""))
	mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", "orders").WillReturnRows(sqlmock.NewRows([]string{"readable"}).AddRow(true))
	mock.ExpectQuery("SELECT a.attname").
		WithArgs("public", "orders").
		WillReturnRows(sqlmock.NewRows([]string{"column_name"}).AddRow("customer_id").AddRow("id"))

	table := &interfaces.TableMeta{Schema: "public", Name: "orders"}
	if err := connector.fetchColumns(context.Background(), table); err != nil {
		t.Fatalf("fetchColumns returned error: %v", err)
	}
	if len(table.Columns) != 11 {
		t.Fatalf("expected 11 columns, got %d", len(table.Columns))
	}
	column := table.Columns[0]
	if column.Name != "id" || column.DefaultValue != "" || column.Description != "" || column.Collation != "" {
		t.Fatalf("unexpected column metadata: %+v", column)
	}
	assert.Equal(t, []string{"customer_id", "id"}, table.PKs)
	assert.Equal(t, "PRI", table.Columns[0].ColumnKey)
	assert.Equal(t, "PRI", table.Columns[1].ColumnKey)
	assert.Empty(t, table.Columns[2].ColumnKey)
	assert.Empty(t, column.AliasType)
	assert.Empty(t, column.CheckConstraint)

	domainColumn := table.Columns[1]
	assert.Equal(t, "customer_id", domainColumn.Name)
	assert.Equal(t, "int4", domainColumn.Type)
	assert.Equal(t, "customer_id_domain", domainColumn.AliasType)
	assert.Equal(t, "CHECK ((VALUE > 0)); CHECK ((VALUE < 1000))", domainColumn.CheckConstraint)
	assert.Equal(t, "42", domainColumn.DefaultValue)
	assert.False(t, domainColumn.Nullable)
	assert.Equal(t, interfaces.DataType_Integer, connector.MapType(domainColumn.Type))
	assert.Equal(t, 64, table.Columns[2].CharMaxLen)
	assert.Equal(t, "C", table.Columns[2].Collation)
	assert.Equal(t, 10, table.Columns[3].NumPrecision)
	assert.Equal(t, 2, table.Columns[3].NumScale)
	assert.Equal(t, "rounded", table.Columns[8].Name)
	assert.Equal(t, -3, table.Columns[8].NumScale)
	assert.Equal(t, 3, table.Columns[4].DatetimePrecision)
	assert.Equal(t, 6, table.Columns[9].DatetimePrecision)
	assert.Zero(t, table.Columns[10].DatetimePrecision)
	assert.Equal(t, "legacy_code_domain", table.Columns[5].Type)
	assert.Empty(t, table.Columns[5].AliasType)
	assert.True(t, table.Columns[5].Nullable)
	enumColumn := table.Columns[6]
	assert.Equal(t, "status", enumColumn.Name)
	assert.Equal(t, "enum", enumColumn.Type)
	assert.Equal(t, "order_status", enumColumn.AliasType)
	assert.Equal(t, "order state", enumColumn.Description)
	assert.Equal(t, interfaces.DataType_String, connector.MapType(enumColumn.Type))
	domainEnumColumn := table.Columns[7]
	assert.Equal(t, "enum", domainEnumColumn.Type)
	assert.Equal(t, "order_state_domain", domainEnumColumn.AliasType)
	assert.Equal(t, interfaces.DataType_String, connector.MapType(domainEnumColumn.Type))
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations were not met: %v", err)
	}
}

func TestPostgresqlConnectorFetchDomainMetadata(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	rows := sqlmock.NewRows([]string{
		"domain_oid", "base_type", "base_type_kind", "base_typmod", "domain_not_null", "domain_default", "check_constraint",
	}).
		AddRow(9100, "int4", "b", -1, true, "42",
			"CHECK ((VALUE > 0)); CHECK (((VALUE)::integer < 1000))")

	mock.ExpectQuery(`(?s)WITH RECURSIVE domain_chain.*root\.oid IN \(\$1\).*pg_catalog\.pg_constraint`).
		WithArgs(int64(9100)).
		WillReturnRows(rows)

	connector := &PostgresqlConnector{db: db}
	metadata, err := connector.fetchDomainMetadata(context.Background(), []int64{9100})
	require.NoError(t, err)
	require.Contains(t, metadata, int64(9100))

	domain := metadata[9100]
	assert.Equal(t, "int4", domain.BaseType)
	assert.Equal(t, "b", domain.BaseTypeKind)
	assert.Equal(t, int64(-1), domain.BaseTypmod)
	assert.True(t, domain.NotNull)
	require.True(t, domain.DefaultValue.Valid)
	assert.Equal(t, "42", domain.DefaultValue.String)
	assert.Equal(t,
		"CHECK ((VALUE > 0)); CHECK (((VALUE)::integer < 1000))",
		domain.CheckConstraint,
	)
}

func TestPostgresqlConnectorFetchDomainMetadataSkipsQueryWithoutDomains(t *testing.T) {
	connector := &PostgresqlConnector{}
	metadata, err := connector.fetchDomainMetadata(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, metadata)
}

func TestPostgresqlConnectorFetchIndexes(t *testing.T) {
	t.Run("source error retains cause and operation", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		table := &interfaces.TableMeta{Schema: "sales", Name: "orders"}
		cause := errors.New("source unavailable")
		mock.ExpectQuery("SELECT").WithArgs("sales", "orders").WillReturnError(cause)

		err = connector.fetchIndexes(context.Background(), table)

		require.ErrorIs(t, err, cause)
		assert.ErrorContains(t, err, "failed to execute index metadata query")
		require.NoError(t, mock.ExpectationsWereMet())
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	connector := &PostgresqlConnector{db: db}
	mock.ExpectQuery(`(?s)generate_subscripts.*q\.indkey\[q\.ord\].*ORDER BY q\.index_name, q\.ord`).
		WithArgs("public", "orders").
		WillReturnRows(sqlmock.NewRows([]string{
			"index_name", "column_name", "indisunique", "indisprimary", "ord",
		}).
			AddRow("orders_line_warehouse_idx", "line_id", false, false, 1).
			AddRow("orders_line_warehouse_idx", "warehouse_id", false, false, 2))

	table := &interfaces.TableMeta{Schema: "public", Name: "orders"}
	require.NoError(t, connector.fetchIndexes(context.Background(), table))
	require.Len(t, table.Indices, 1)
	assert.Equal(t, []string{"line_id", "warehouse_id"}, table.Indices[0].Columns)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorFetchForeignKeys(t *testing.T) {
	t.Run("source error retains cause and operation", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		table := &interfaces.TableMeta{Schema: "sales", Name: "orders"}
		cause := errors.New("source unavailable")
		mock.ExpectQuery("SELECT").WithArgs("sales", "orders").WillReturnError(cause)

		err = connector.fetchForeignKeys(context.Background(), table)

		require.ErrorIs(t, err, cause)
		assert.ErrorContains(t, err, "failed to execute foreign key metadata query")
		require.NoError(t, mock.ExpectationsWereMet())
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	connector := &PostgresqlConnector{db: db}
	mock.ExpectQuery(`(?s)generate_subscripts.*q\.conkey\[q\.ord\].*q\.confkey\[q\.ord\].*ORDER BY q\.conname, q\.ord`).
		WithArgs("public", "orders").
		WillReturnRows(sqlmock.NewRows([]string{
			"conname", "col", "ref_col", "ref_schema", "ref_table",
		}).
			AddRow("orders_location_fk", "warehouse_id", "warehouse_id", "inventory", "locations").
			AddRow("orders_location_fk", "bin_id", "bin_id", "inventory", "locations"))

	table := &interfaces.TableMeta{Schema: "public", Name: "orders"}
	require.NoError(t, connector.fetchForeignKeys(context.Background(), table))
	require.Len(t, table.ForeignKeys, 1)
	assert.Equal(t, []string{"warehouse_id", "bin_id"}, table.ForeignKeys[0].Columns)
	assert.Equal(t, []string{"warehouse_id", "bin_id"}, table.ForeignKeys[0].RefColumns)
	assert.Equal(t, "inventory.locations", table.ForeignKeys[0].RefTable)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorMetadataQueryCompatibility(t *testing.T) {
	t.Run("uses legacy queries when capabilities are unavailable", func(t *testing.T) {
		connector := &PostgresqlConnector{}

		assert.NotContains(t, connector.indexMetadataQuery(), "LATERAL")
		assert.Contains(t, connector.indexMetadataQuery(), "generate_subscripts")
		assert.NotContains(t, connector.foreignKeyMetadataQuery(), "WITH ORDINALITY")
		assert.Contains(t, connector.foreignKeyMetadataQuery(), "generate_subscripts")
	})

	t.Run("uses independently detected modern capabilities", func(t *testing.T) {
		connector := &PostgresqlConnector{
			compatibility: postgresqlCompatibility{lateral: true},
		}

		assert.Contains(t, connector.indexMetadataQuery(), "LATERAL")
		assert.NotContains(t, connector.foreignKeyMetadataQuery(), "WITH ORDINALITY")

		connector.compatibility.withOrdinality = true
		assert.Contains(t, connector.foreignKeyMetadataQuery(), "WITH ORDINALITY")
	})
}

func TestPostgresqlConnectorCountRows(t *testing.T) {
	for _, tc := range []struct {
		name, identifier string
		count            int64
		sourceErr        error
		wantErr          string
	}{
		{name: "quoted reference preserves component dots", identifier: "\"sales\".\"orders.part\"", count: 42},
		{name: "escaped quote", identifier: "\"sales\".\"ord\"\"ers\"", count: 3},
		{name: "empty result", identifier: "\"sales\".\"orders.part\""},
		{name: "empty identifier", wantErr: "empty source identifier"},
		{name: "source error", identifier: "\"sales\".\"orders.part\"", sourceErr: errors.New("source failed"), wantErr: "source failed"},
		{name: "cancelled query", identifier: "\"sales\".\"orders.part\"", sourceErr: context.Canceled, wantErr: "context canceled"},
		{name: "negative count", identifier: "\"sales\".\"orders.part\"", count: -1, wantErr: "invalid negative row count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			connector := &PostgresqlConnector{db: db, connected: true}
			if tc.identifier != "" {
				expect := mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT COUNT(*) FROM "+tc.identifier) + "$")
				if tc.sourceErr != nil {
					expect.WillReturnError(tc.sourceErr)
				} else {
					expect.WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.count))
				}
			}
			count, err := connector.CountRows(context.Background(), tc.identifier)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Zero(t, count)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.count, count)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlConnectorDecodeTableMeta(t *testing.T) {
	for _, tc := range []struct {
		name, original       string
		meta                 *interfaces.TableMeta
		wantName, wantSchema string
		invalid              bool
	}{
		{"qualified legacy name", "sales.orders", &interfaces.TableMeta{}, "orders", "sales", false},
		{"resource schema already known", "orders", &interfaces.TableMeta{Schema: "sales"}, "orders", "sales", false},
		{"current names preserved", "wrong.legacy.extra", &interfaces.TableMeta{Name: "order.items", Schema: "sales.eu", Database: "existing"}, "order.items", "sales.eu", false},
		{"missing name", "", &interfaces.TableMeta{Schema: "sales"}, "", "", true},
		{"invalid legacy name", "sales.orders.extra", &interfaces.TableMeta{}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := &PostgresqlConnector{config: &postgresqlConfig{Database: "app"}}
			metadata := map[string]any{"name": tc.meta.Name, "schema": tc.meta.Schema, "database": tc.meta.Database, "original_name": tc.original}
			meta, err := connector.DecodeTableMeta(metadata)
			if tc.invalid {
				require.Error(t, err)
				assert.Nil(t, meta)
				assert.False(t, connector.connected)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantName, meta.Name)
			assert.Equal(t, tc.wantSchema, meta.Schema)
			if tc.name == "current names preserved" {
				assert.Equal(t, "existing", meta.Database)
			} else {
				assert.Equal(t, "app", meta.Database)
			}
			assert.False(t, connector.connected)
		})
	}
	for _, tc := range []struct {
		name        string
		metadata    map[string]any
		description string
		invalid     bool
	}{
		{"legacy description", map[string]any{"name": "orders", "schema": "sales", "original_description": "source comment", "properties": map[string]any{"row_count": int64(9007199254740993)}}, "source comment", false},
		{"empty current description takes precedence", map[string]any{"name": "orders", "schema": "sales", "description": "", "original_description": "old"}, "", false},
		{"invalid name type", map[string]any{"name": 7, "schema": "sales"}, "", true},
		{"missing metadata", nil, "", true},
		{"unserializable metadata", map[string]any{"name": "orders", "schema": "sales", "properties": map[string]any{"invalid": make(chan int)}}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := &PostgresqlConnector{config: &postgresqlConfig{Database: "app"}}
			meta, err := connector.DecodeTableMeta(tc.metadata)
			assert.False(t, connector.connected)
			if tc.invalid {
				require.Error(t, err)
				assert.Nil(t, meta)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.description, meta.Description)
			assert.NotContains(t, tc.metadata, "database")
			if tc.name == "legacy description" {
				assert.Equal(t, json.Number("9007199254740993"), meta.Properties["row_count"])
			}
		})
	}

}

func TestPostgresqlConnectorFetchTableStatus(t *testing.T) {
	t.Run("missing table retains source error and metadata", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		connector := &PostgresqlConnector{db: db, connected: true}
		table := &interfaces.TableMeta{Schema: "sales", Name: "orders", Description: "previous", Properties: map[string]any{"legacy": true}}
		mock.ExpectQuery("SELECT c.relkind::text").WithArgs("sales", "orders").WillReturnError(sql.ErrNoRows)

		err = connector.fetchTableStatus(context.Background(), table)

		require.ErrorIs(t, err, sql.ErrNoRows)
		assert.ErrorContains(t, err, "table metadata not found or inaccessible")
		assert.Equal(t, "previous", table.Description)
		assert.Equal(t, map[string]any{"legacy": true}, table.Properties)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	for _, tc := range []struct {
		name  string
		value driver.Value
	}{{"NULL", nil}, {"negative", int64(-1)}, {"zero retained", int64(0)}} {
		t.Run("valid properties "+tc.name, func(t *testing.T) {
			c, mock := newPostgresqlConnectorMock(t, nil)
			defer cleanupPostgresqlConnectorMock(t, c, mock)
			mock.ExpectQuery("SELECT c.relkind::text").WithArgs("app", "orders").WillReturnRows(sqlmock.NewRows([]string{"relkind", "description", "est_rows", "total_bytes", "index_bytes"}).AddRow("r", nil, tc.value, tc.value, tc.value))
			previous := map[string]any{"legacy": true}
			table := &interfaces.TableMeta{Name: "orders", Schema: "app", Properties: previous}
			require.NoError(t, c.fetchTableStatus(context.Background(), table))
			want := map[string]any{}
			if tc.name == "zero retained" {
				want = map[string]any{"estimated_row_count": int64(0), "data_length": int64(0), "index_length": int64(0)}
			}
			assert.Equal(t, want, table.Properties)
			assert.Equal(t, map[string]any{"legacy": true}, previous)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, tc := range []struct {
		name         string
		description  any
		want         string
		queryFailure bool
	}{
		{"removed source comment", nil, "", false},
		{"empty source comment", "", "", false},
		{"changed source comment", "new comment", "new comment", false},
		{"query failure preserves metadata", nil, "old comment", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				require.NoError(t, db.Close())
				require.NoError(t, mock.ExpectationsWereMet())
			})
			connector := &PostgresqlConnector{db: db, connected: true, config: &postgresqlConfig{Database: "app"}}
			table, err := connector.DecodeTableMeta(map[string]any{"name": "orders", "schema": "sales", "description": "old comment", "properties": map[string]any{"legacy": "obsolete"}})
			require.NoError(t, err)
			query := mock.ExpectQuery("SELECT c.relkind::text").WithArgs("sales", "orders")
			if tc.queryFailure {
				query.WillReturnError(errors.New("query failed"))
			} else {
				query.WillReturnRows(sqlmock.NewRows([]string{"relkind", "description", "est_rows", "total_bytes", "index_bytes"}).AddRow("r", tc.description, 1, 2, 3))
			}
			previous := table.Properties
			err = connector.fetchTableStatus(context.Background(), table)
			if tc.queryFailure {
				require.ErrorContains(t, err, "query failed")
				assert.Equal(t, "old comment", table.Description)
				assert.Equal(t, map[string]any{"legacy": "obsolete"}, table.Properties)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, table.Description)
			assert.Equal(t, map[string]any{"estimated_row_count": int64(1), "data_length": int64(2), "index_length": int64(3)}, table.Properties)
			assert.Equal(t, map[string]any{"legacy": "obsolete"}, previous)
			assert.Equal(t, interfaces.TableTypeTable, table.TableType)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPostgresqlConnectorGetTableMetaRejectsOutsideScope(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	connector := &PostgresqlConnector{config: &postgresqlConfig{Schemas: []string{"app"}}, connected: true, db: db}
	connector.connected = false
	connected := false
	patches := gomonkey.ApplyMethod(connector, "Connect", func(_ *PostgresqlConnector, _ context.Context) error {
		connected = true
		return errors.New("unexpected connection attempt")
	})
	defer patches.Reset()
	table := &interfaces.TableMeta{Database: "other", Schema: "other", Name: "orders"}
	err = connector.GetTableMeta(context.Background(), table, true)
	require.ErrorContains(t, err, "outside")
	assert.False(t, connected)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorGetTableMetaRequiresStatusAfterList(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	connector := &PostgresqlConnector{config: &postgresqlConfig{}, connected: true, db: db}
	table := &interfaces.TableMeta{Database: "app", Schema: "app", Name: "orders", TableType: interfaces.TableTypeTable, Description: "listed comment"}
	mock.ExpectQuery("SELECT").WithArgs("app", "orders").WillReturnError(sql.ErrNoRows)
	err = connector.GetTableMeta(context.Background(), table, false)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.ErrorContains(t, err, "failed to fetch table status")
	assert.Equal(t, "listed comment", table.Description)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPostgresqlConnectorFetchPrimaryKeyColumns(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		err  error
	}{
		{name: "inaccessible table", rows: sqlmock.NewRows([]string{"readable"}).AddRow(false)},
		{name: "missing table", rows: sqlmock.NewRows([]string{"readable"})},
		{name: "access query failure", err: errors.New("catalog unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			query := mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", "orders")
			if tc.err != nil {
				query.WillReturnError(tc.err)
			} else {
				query.WillReturnRows(tc.rows).RowsWillBeClosed()
			}
			connector := &PostgresqlConnector{db: db}
			got, err := connector.fetchPrimaryKeyColumns(context.Background(), "public", "orders")
			require.Error(t, err)
			assert.Nil(t, got)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
			} else if tc.name == "missing table" {
				assert.ErrorIs(t, err, sql.ErrNoRows)
			} else {
				assert.ErrorContains(t, err, "privileges")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	for _, tc := range []struct {
		name     string
		rows     *sqlmock.Rows
		queryErr error
		want     []string
		wantErr  string
	}{
		{name: "constraint order", rows: sqlmock.NewRows([]string{"column_name"}).AddRow("b").AddRow("a"), want: []string{"b", "a"}},
		{name: "no primary key", rows: sqlmock.NewRows([]string{"column_name"})},
		{name: "query failure", queryErr: errors.New("permission denied"), wantErr: "execute primary key"},
		{name: "null column", rows: sqlmock.NewRows([]string{"column_name"}).AddRow(nil), wantErr: "contains NULL"},
		{name: "scan failure", rows: sqlmock.NewRows([]string{"column_name", "unexpected"}).AddRow("a", "b"), wantErr: "scan primary key"},
		{name: "iteration failure", rows: sqlmock.NewRows([]string{"column_name"}).AddRow("a").RowError(0, errors.New("read failed")), wantErr: "iterate primary key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			connector := &PostgresqlConnector{db: db, config: &postgresqlConfig{Database: "appdb"}}
			mock.ExpectQuery("SELECT pg_catalog.has_schema_privilege").WithArgs("public", "orders").WillReturnRows(sqlmock.NewRows([]string{"readable"}).AddRow(true))
			query := mock.ExpectQuery(`(?s)generate_subscripts.*FROM pg_catalog.pg_constraint`).WithArgs("public", "orders")
			if tc.queryErr != nil {
				query.WillReturnError(tc.queryErr)
			} else {
				query.WillReturnRows(tc.rows).RowsWillBeClosed()
			}
			got, err := connector.fetchPrimaryKeyColumns(context.Background(), "public", "orders")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				if tc.queryErr != nil {
					assert.ErrorIs(t, err, tc.queryErr)
				}
				assert.Nil(t, got)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
