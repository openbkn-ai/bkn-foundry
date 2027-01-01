// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mariadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/agiledragon/gomonkey/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestMariaDBConnectorMetadataAndConfig(t *testing.T) {
	t.Run("maria dbconnector metadata and config", func(t *testing.T) {
		connector := &MariaDBConnector{}

		assert.Equal(t, "mariadb", connector.GetType())
		assert.Equal(t, "mariadb", connector.GetName())
		assert.Equal(t, interfaces.ConnectorModeLocal, connector.GetMode())
		assert.Equal(t, interfaces.ConnectorCategoryTable, connector.GetCategory())
		protectedFields, metadataErr := connector.GetSensitiveFields(nil)
		require.NoError(t, metadataErr)
		assert.Equal(t, []string{"password"}, protectedFields)
		assert.False(t, connector.GetEnabled())
		connector.SetEnabled(true)
		assert.True(t, connector.GetEnabled())

		fields := connector.GetFieldConfig()
		assert.Equal(t, map[string]interfaces.ConnectorFieldConfig{
			"host":      {Name: "Host", Type: "string", Description: "Database server host", Required: true, Encrypted: false},
			"port":      {Name: "Port", Type: "integer", Description: "Database server port", Required: true, Encrypted: false},
			"username":  {Name: "Username", Type: "string", Description: "Database username", Required: true, Encrypted: false},
			"password":  {Name: "Password", Type: "string", Description: "Database password", Required: true, Encrypted: true},
			"databases": {Name: "Databases", Type: "array", Description: "Optional database names; leave empty to connect at instance scope", Required: false, Encrypted: false},
			"options":   {Name: "Connection options", Type: "object", Description: "Optional connection options such as charset and timeout. time_zone accepts a named zone or a fixed offset in ±HH:MM format. Omit time_zone to use the service time zone. Named zones require time zone data on the source. DATETIME is interpreted in the session time zone. DATETIME and TIMESTAMP results are displayed in the service time zone.", Required: false, Encrypted: false},
		}, fields)
		require.Contains(t, fields, "password")
		assert.True(t, fields["password"].Encrypted)
		assert.True(t, fields["password"].Required)
		require.Contains(t, fields, "databases")
		assert.False(t, fields["databases"].Required)
	})
}

func TestMySQLConnectorMetadataAndConfig(t *testing.T) {
	connector := NewMySQLConnector()

	assert.Equal(t, "mysql", connector.GetType())
	assert.Equal(t, "mysql", connector.GetName())

	instance, err := connector.New(validMariaDBConfig(3306))

	require.NoError(t, err)
	assert.Equal(t, "mysql", instance.GetType())
}

func TestMariaDBConnectorNew(t *testing.T) {
	t.Run("fixed config fields require exact case", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["Password"] = cfg["password"]
		delete(cfg, "password")
		instance, err := (&MariaDBConnector{}).New(cfg)
		require.Error(t, err)
		assert.Nil(t, instance)
		cfg["password"] = "canonical-fixture"
		cfg["Password"] = map[string]any{"ignored": true}
		instance, err = (&MariaDBConnector{}).New(cfg)
		require.NoError(t, err)
		assert.Equal(t, "canonical-fixture", instance.(*MariaDBConnector).config.Password)
	})
	t.Run("decode errors exclude submitted credential values", func(t *testing.T) {
		cfg := interfaces.ConnectorConfig{"password": map[string]any{"value": "private-fixture"}}
		_, err := (&MariaDBConnector{}).New(cfg)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private-fixture")
	})

	builder := &MariaDBConnector{}

	t.Run("success", func(t *testing.T) {
		connector, err := builder.New(interfaces.ConnectorConfig{
			"host":      "127.0.0.1",
			"port":      3306,
			"username":  "root",
			"password":  "secret",
			"databases": []string{"app"},
			"options":   map[string]any{"timeout": "5s"},
		})

		require.NoError(t, err)
		require.IsType(t, &MariaDBConnector{}, connector)
		got := connector.(*MariaDBConnector)
		assert.Equal(t, "127.0.0.1", got.config.Host)
		assert.Equal(t, []string{"app"}, got.config.Databases)
		assert.Equal(t, map[string]any{"timeout": "5s"}, got.config.Options)
	})

	t.Run("rejects incomplete config", func(t *testing.T) {
		connector, err := builder.New(interfaces.ConnectorConfig{"host": "127.0.0.1"})

		require.Error(t, err)
		assert.Nil(t, connector)
		assert.ErrorContains(t, err, "config is incomplete")
	})

	t.Run("rejects invalid port", func(t *testing.T) {
		connector, err := builder.New(validMariaDBConfig(PORT_MAX + 1))

		require.Error(t, err)
		assert.Nil(t, connector)
		assert.ErrorContains(t, err, "out of valid range")
	})

	t.Run("rejects long database name", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["databases"] = []string{strings.Repeat("a", DATABASE_NAME_MAX_LENGTH+1)}

		connector, err := builder.New(cfg)

		require.Error(t, err)
		assert.Nil(t, connector)
		assert.ErrorContains(t, err, "exceeds maximum length")
	})

	t.Run("rejects duplicate databases", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["databases"] = []string{"app", "app"}

		connector, err := builder.New(cfg)

		require.Error(t, err)
		assert.Nil(t, connector)
		assert.ErrorContains(t, err, "duplicate element")
	})

	t.Run("accepts supported connection options", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["options"] = map[string]any{
			"charset": "utf8mb4", "collation": "utf8mb4_general_ci",
			"timeout": "5s", "readTimeout": "10s", "writeTimeout": "10s", "tls": "true",
		}

		connector, err := builder.New(cfg)

		require.NoError(t, err)
		maria := connector.(*MariaDBConnector)
		assert.Equal(t, cfg["options"], maria.config.Options)
		dsn := maria.connectionString("+00:00")
		assert.Contains(t, dsn, "timeout=5s")
		assert.Contains(t, dsn, "readTimeout=10s")
		assert.Contains(t, dsn, "writeTimeout=10s")
	})

	t.Run("normalizes boolean tls for driver", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["options"] = map[string]any{"tls": true}

		connector, err := builder.New(cfg)

		require.NoError(t, err)
		maria := connector.(*MariaDBConnector)
		assert.Equal(t, "true", maria.config.Options["tls"])
		dsn := maria.connectionString("+00:00")
		assert.Contains(t, dsn, "tls=true")
	})

	t.Run("rejects unsupported connection option", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["options"] = map[string]any{"unknown_option": "value"}

		connector, err := builder.New(cfg)

		require.Error(t, err)
		assert.Nil(t, connector)
		assert.ErrorContains(t, err, "unsupported mariadb option")
		assert.ErrorContains(t, err, "unknown_option")
	})

	t.Run("rejects invalid connection option value", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["options"] = map[string]any{"readTimeout": "-1s"}

		connector, err := builder.New(cfg)

		require.ErrorContains(t, err, "readTimeout")
		assert.Nil(t, connector)
	})

	t.Run("rejects numeric timeout without duration unit", func(t *testing.T) {
		cfg := validMariaDBConfig(3306)
		cfg["options"] = map[string]any{"timeout": float64(5)}

		connector, err := builder.New(cfg)

		require.ErrorContains(t, err, "timeout")
		assert.Nil(t, connector)
	})
}

func TestMariaDBConnectorNormalizeOptions(t *testing.T) {
	connector := &MariaDBConnector{}
	t.Run("trims duration before validation", func(t *testing.T) {
		got, err := connector.normalizeOptions(map[string]any{"timeout": " 5s ", "readTimeout": " 1.5s ", "writeTimeout": " 0s "})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"timeout": "5s", "readTimeout": "1.5s", "writeTimeout": "0s"}, got)
	})

	t.Run("normalizes named zones and fixed offsets", func(t *testing.T) {
		for _, zone := range []string{" Asia/Shanghai ", "+08:00", "-05:30", "+05:45", "-00:00", "+00:00", "UTC", " America/New_York "} {
			t.Run(zone, func(t *testing.T) {
				input := map[string]any{"time_zone": zone}
				got, err := connector.normalizeOptions(input)
				require.NoError(t, err)
				assert.Equal(t, strings.TrimSpace(zone), got["time_zone"])
				assert.Equal(t, zone, input["time_zone"])
			})
		}
	})

	tests := []struct {
		name    string
		options map[string]any
		wantErr string
	}{
		{"empty", nil, ""},
		{"null timezone", map[string]any{"time_zone": nil}, "time_zone"},
		{"numeric timezone", map[string]any{"time_zone": 8}, "time_zone"},
		{"boolean timezone", map[string]any{"time_zone": false}, "time_zone"},
		{"invalid timezone name", map[string]any{"time_zone": "Unknown/Zone"}, "time_zone"},
		{"invalid timezone offset", map[string]any{"time_zone": "+08:60"}, "time_zone"},
		{"short timezone offset", map[string]any{"time_zone": "+8:00"}, "time_zone"},
		{"system timezone", map[string]any{"time_zone": "SYSTEM"}, "time_zone"},
		{"local timezone", map[string]any{"time_zone": "Local"}, "time_zone"},
		{"empty timezone", map[string]any{"time_zone": ""}, "time_zone"},
		{"blank timezone", map[string]any{"time_zone": "  "}, "time_zone"},
		{"charset fallback", map[string]any{"charset": "utf8mb4,utf8"}, ""},
		{"collation", map[string]any{"collation": "utf8mb4_general_ci"}, ""},
		{"timeout", map[string]any{"timeout": "500ms"}, ""},
		{"read timeout", map[string]any{"readTimeout": "1.5s"}, ""},
		{"write timeout", map[string]any{"writeTimeout": "0s"}, ""},
		{"tls string", map[string]any{"tls": "true"}, ""},
		{"tls mode", map[string]any{"tls": "preferred"}, ""},
		{"empty charset", map[string]any{"charset": ""}, "charset"},
		{"non-string charset", map[string]any{"charset": 123}, "charset"},
		{"charset content passed through", map[string]any{"charset": "utf8mb4,"}, ""},
		{"empty collation", map[string]any{"collation": ""}, "collation"},
		{"collation content passed through", map[string]any{"collation": "custom-collation"}, ""},
		{"non-string collation", map[string]any{"collation": 123}, "collation"},
		{"invalid timeout", map[string]any{"timeout": "five seconds"}, "timeout"},
		{"unitless timeout", map[string]any{"timeout": "5"}, "timeout"},
		{"numeric timeout", map[string]any{"timeout": 5}, "timeout"},
		{"fractional timeout", map[string]any{"timeout": 1.5}, "timeout"},
		{"negative timeout", map[string]any{"timeout": "-1s"}, "timeout"},
		{"negative read timeout", map[string]any{"readTimeout": "-1s"}, "readTimeout"},
		{"unitless read timeout", map[string]any{"readTimeout": "5"}, "readTimeout"},
		{"non-string write timeout", map[string]any{"writeTimeout": 5}, "writeTimeout"},
		{"unitless write timeout", map[string]any{"writeTimeout": "5"}, "writeTimeout"},
		{"invalid tls mode", map[string]any{"tls": "unknown"}, "tls"},
		{"non-boolean tls", map[string]any{"tls": 1}, "tls"},
		{"unknown option", map[string]any{"unknown_option": "value"}, "unknown_option"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := connector.normalizeOptions(tt.options)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			if tt.options == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tt.options, got)
			}
		})
	}

	for _, tt := range []struct {
		name  string
		input bool
		want  string
	}{
		{"true", true, "true"},
		{"false", false, "false"},
	} {
		t.Run("boolean "+tt.name, func(t *testing.T) {
			got, err := connector.normalizeOptions(map[string]any{"tls": tt.input})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got["tls"])
		})
	}
}

func TestMariaDBConnectorConnectionString(t *testing.T) {
	connector := &MariaDBConnector{config: &mariadbConfig{
		Host: "2001:db8::1", Port: 3306,
	}}
	dsn := connector.connectionString("+08:00")
	assert.Contains(t, dsn, "@tcp([2001:db8::1]:3306)/")
	assert.Contains(t, dsn, "time_zone=%27%2B08%3A00%27")
	assert.NotContains(t, dsn, "&loc=")

	parsed, err := mysql.ParseDSN(connector.connectionString(`Zone\'Alias`))
	require.NoError(t, err)
	assert.Equal(t, `'Zone\\''Alias'`, parsed.Params["time_zone"])
}

func TestMariaDBConnectorConnectTimeZone(t *testing.T) {
	t.Run("service UTC uses a fixed offset without an override", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		instance, err := NewMySQLConnector().New(validMariaDBConfig(3306))
		require.NoError(t, err)
		config := captureMariaDBDriverConfig(t, instance)
		assert.Equal(t, "'+00:00'", config.Params["time_zone"])
		assert.Same(t, time.Local, config.Loc)
	})

	t.Run("time_zone overrides the service time zone", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		cases := []struct {
			name           string
			options        map[string]any
			sessionZone    string
			driverLocation string
		}{
			{"absent", nil, "'Asia/Shanghai'", "Asia/Shanghai"},
			{"offset", map[string]any{"time_zone": "+08:00"}, "'+08:00'", "+08:00"},
			{"name", map[string]any{"time_zone": "Asia/Shanghai"}, "'Asia/Shanghai'", "Asia/Shanghai"},
			{"UTC offset", map[string]any{"time_zone": "+00:00"}, "'+00:00'", "UTC"},
			{"negative UTC offset", map[string]any{"time_zone": "-00:00"}, "'-00:00'", "UTC"},
			{"other hourly offset", map[string]any{"time_zone": "-05:00"}, "'-05:00'", "-05:00"},
			{"fractional offset", map[string]any{"time_zone": "+05:45"}, "'+05:45'", "+05:45"},
			{"other name", map[string]any{"time_zone": "America/New_York"}, "'America/New_York'", "America/New_York"},
			{"trimmed UTC name", map[string]any{"time_zone": " UTC "}, "'UTC'", "UTC"},
			{"fractional offset with whitespace", map[string]any{"time_zone": " -05:30 "}, "'-05:30'", "-05:30"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, builder := range []interfaces.TableConnector{NewMySQLConnector(), NewMariaDBConnector()} {
					cfg := validMariaDBConfig(3306)
					cfg["options"] = tc.options
					originalOptions := maps.Clone(tc.options)
					instance, err := builder.New(cfg)
					require.NoError(t, err)
					config := captureMariaDBDriverConfig(t, instance)
					assert.Equal(t, tc.sessionZone, config.Params["time_zone"])
					require.NotNil(t, config.Loc)
					assert.Equal(t, tc.driverLocation, config.Loc.String())
					if tc.options == nil {
						assert.Same(t, time.Local, config.Loc)
					}
					assert.True(t, config.ParseTime)
					assert.Equal(t, originalOptions, cfg["options"])
				}
			})
		}
	})
}

func captureMariaDBDriverConfig(t *testing.T, connector interfaces.Connector) *mysql.Config {
	t.Helper()
	var config *mysql.Config
	patch := gomonkey.ApplyFunc(mysql.NewConnector, func(got *mysql.Config) (driver.Connector, error) {
		config = got
		return nil, context.Canceled
	})
	defer patch.Reset()
	require.ErrorIs(t, connector.Connect(t.Context()), context.Canceled)
	require.NotNil(t, config)
	return config
}

func TestMariaDBConnectorValidateDatabases(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, []string{"app", "audit"})
		defer cleanupMariaDBConnectorMock(t, connector, mock)
		mock.ExpectQuery("SELECT SCHEMA_NAME FROM information_schema\\.SCHEMATA WHERE SCHEMA_NAME IN").
			WithArgs("app", "audit").
			WillReturnRows(sqlmock.NewRows([]string{"Database"}).AddRow("audit").AddRow("app"))

		require.NoError(t, connector.validateDatabases(context.Background()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("canceled parent skips database scope I/O", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, []string{"app"})
		defer cleanupMariaDBConnectorMock(t, connector, mock)
		parent, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, connector.validateDatabases(parent), context.Canceled)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("query error", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, []string{"app"})
		defer cleanupMariaDBConnectorMock(t, connector, mock)

		mock.ExpectQuery("SELECT SCHEMA_NAME FROM information_schema\\.SCHEMATA WHERE SCHEMA_NAME IN").
			WithArgs("app").
			WillReturnError(errors.New("db down"))

		err := connector.validateDatabases(context.Background())

		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to list databases")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("missing configured database", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, []string{"missing"})
		defer cleanupMariaDBConnectorMock(t, connector, mock)

		mock.ExpectQuery("SELECT SCHEMA_NAME FROM information_schema\\.SCHEMATA WHERE SCHEMA_NAME IN").
			WithArgs("missing").
			WillReturnRows(sqlmock.NewRows([]string{"Database"}))

		err := connector.validateDatabases(context.Background())

		require.Error(t, err)
		assert.ErrorContains(t, err, "database not found: missing")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("reports first missing database", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, []string{"app", "first_missing", "second_missing"})
		defer cleanupMariaDBConnectorMock(t, connector, mock)

		mock.ExpectQuery("SELECT SCHEMA_NAME FROM information_schema\\.SCHEMATA WHERE SCHEMA_NAME IN").
			WithArgs("app", "first_missing", "second_missing").
			WillReturnRows(sqlmock.NewRows([]string{"Database"}).AddRow("app"))

		err := connector.validateDatabases(context.Background())

		require.EqualError(t, err, "database not found: first_missing")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("empty database scope skips query", func(t *testing.T) {
		connector, mock := newMariaDBConnectorMock(t, nil)
		defer cleanupMariaDBConnectorMock(t, connector, mock)
		require.NoError(t, connector.validateDatabases(context.Background()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestMariaDBConnectorClose(t *testing.T) {
	t.Run("maria dbconnector close", func(t *testing.T) {
		connector := &MariaDBConnector{}
		require.NoError(t, connector.Close(context.Background()))

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		connector.db = db
		connector.connected = true

		mock.ExpectClose()
		require.NoError(t, connector.Close(context.Background()))
		assert.False(t, connector.connected)
		assert.Nil(t, connector.db)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestMariaDBConnectorPing(t *testing.T) {
	t.Run("honors context deadline", func(t *testing.T) {
		db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })

		connector := &MariaDBConnector{db: db, connected: true}
		mock.ExpectPing().WillDelayFor(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		startedAt := time.Now()
		err = connector.Ping(ctx)

		require.Error(t, err)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		assert.Less(t, time.Since(startedAt), 500*time.Millisecond)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestMariaDBConnectorGetTableMetaRejectsMissingTable(t *testing.T) {
	connector, mock := newMariaDBConnectorMock(t, nil)
	defer cleanupMariaDBConnectorMock(t, connector, mock)
	connector.connected = true

	mock.ExpectQuery("SELECT TABLE_TYPE").
		WithArgs("app", "deleted_orders").
		WillReturnError(sql.ErrNoRows)

	err := connector.GetTableMeta(context.Background(), &interfaces.TableMeta{Database: "app", Name: "deleted_orders"}, true)

	require.Error(t, err)
	assert.ErrorContains(t, err, "table metadata not found or inaccessible: app.deleted_orders")
	require.NoError(t, mock.ExpectationsWereMet())
}

// validMariaDBConfig returns minimal connection settings with the supplied test port.
func validMariaDBConfig(port int) interfaces.ConnectorConfig {
	return interfaces.ConnectorConfig{
		"host":     "127.0.0.1",
		"port":     port,
		"username": "root",
		"password": "secret",
	}
}

// newMariaDBConnectorMock returns a scoped connector with a mock pool.
func newMariaDBConnectorMock(t *testing.T, databases []string) (*MariaDBConnector, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	return &MariaDBConnector{
		config: &mariadbConfig{Databases: databases},
		db:     db,
	}, mock
}

func cleanupMariaDBConnectorMock(t *testing.T, connector *MariaDBConnector, mock sqlmock.Sqlmock) {
	t.Helper()

	mock.ExpectClose()
	require.NoError(t, connector.db.Close())
}

func TestMariaDBConnectorFilterabilityValidation(t *testing.T) {
	connector := &MariaDBConnector{}
	for _, tc := range []struct {
		native string
		want   bool
	}{{"int", true}, {"blob", false}, {"json", false}, {"unknown", false}, {"", false}} {
		t.Run(tc.native, func(t *testing.T) {
			enabled := true
			resource := &interfaces.Resource{SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "field", Type: tc.native}}}, SchemaDefinition: []*interfaces.Property{{Name: "field", Type: interfaces.DataType_Integer, OriginalType: tc.native, Filterable: &enabled}}}
			before, err := json.Marshal(resource)
			require.NoError(t, err)
			columns, err := table.ColumnMetadata(resource)
			require.NoError(t, err)
			err = table.ValidateFilterability(resource, connector, columns)
			if tc.want {
				require.NoError(t, err)
			} else {
				var invalid *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &invalid)
				assert.Contains(t, invalid.Reason, "field")
			}
			assert.True(t, *resource.SchemaDefinition[0].Filterable)
			after, err := json.Marshal(resource)
			require.NoError(t, err)
			assert.JSONEq(t, string(before), string(after))
		})
	}
	t.Run("missing source columns cannot be fabricated from schema", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			metadata map[string]any
		}{
			{"no metadata", nil},
			{"no columns", map[string]any{}},
			{"empty columns", map[string]any{"columns": []interfaces.TableColumnMeta{}}},
			{"only another column", map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "other", Type: "int"}}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				enabled := true
				resource := &interfaces.Resource{SourceMetadata: tc.metadata, SchemaDefinition: []*interfaces.Property{{Name: "published", OriginalName: "native_field", Type: interfaces.DataType_Integer, OriginalType: "int", Attributes: map[string]any{"type": "int"}, Filterable: &enabled}}}
				before, err := json.Marshal(resource)
				require.NoError(t, err)
				columns, err := table.ColumnMetadata(resource)
				require.NoError(t, err)
				err = table.ValidateFilterability(resource, connector, columns)
				var invalid *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &invalid)
				assert.Contains(t, invalid.Reason, "published")
				after, err := json.Marshal(resource)
				require.NoError(t, err)
				assert.JSONEq(t, string(before), string(after))
				assert.Same(t, &enabled, resource.SchemaDefinition[0].Filterable)
			})
		}
	})
	t.Run("closed or omitted flags need no source columns", func(t *testing.T) {
		closed := false
		for _, flag := range []*bool{&closed, nil} {
			resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "published", OriginalName: "native_field", OriginalType: "int", Filterable: flag}}}
			columns, err := table.ColumnMetadata(resource)
			require.NoError(t, err)
			require.NoError(t, table.ValidateFilterability(resource, connector, columns))
			assert.True(t, flag == resource.SchemaDefinition[0].Filterable)
		}
	})
}

func TestMariaDBConnectorConnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		call     func(*MariaDBConnector, context.Context) error
		pings    int
		checking bool
	}{
		{name: "Connect uses the caller context", call: (*MariaDBConnector).Connect, pings: 1},
		{name: "Ping limits each driver ping", call: (*MariaDBConnector).Ping, pings: 2, checking: true},
		{name: "TestConnection limits the initial driver ping", call: (*MariaDBConnector).TestConnection, pings: 1, checking: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			parent := t.Context()
			var requests []<-chan struct{}
			patches := gomonkey.ApplyFunc(sql.OpenDB, func(driver.Connector) *sql.DB { return db })
			defer patches.Reset()
			patches.ApplyMethod(db, "PingContext", func(_ *sql.DB, ctx context.Context) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if tc.checking {
					if len(requests) > 0 {
						select {
						case <-requests[len(requests)-1]:
						default:
							t.Fatal("the previous Ping must release its context")
						}
					}
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					assert.Positive(t, time.Until(deadline))
					assert.LessOrEqual(t, time.Until(deadline), common.CatalogHealthCheckTimeout())
				} else {
					assert.Same(t, parent, ctx)
				}
				requests = append(requests, ctx.Done())
				return nil
			})
			connector := &MariaDBConnector{config: &mariadbConfig{}}
			require.NoError(t, tc.call(connector, parent))
			assert.Len(t, requests, tc.pings)
			if tc.checking {
				for _, done := range requests {
					select {
					case <-done:
					default:
						t.Fatal("completed Ping must release its local context")
					}
				}
			}
			assert.NoError(t, parent.Err())
			cancelled, cancel := context.WithCancel(parent)
			cancel()
			require.ErrorIs(t, connector.Ping(cancelled), context.Canceled)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	for _, cause := range []error{
		errors.New("private-driver-fixture"),
		&mysql.MySQLError{Number: 1045, Message: "private-driver-fixture"},
		&mysql.MySQLError{Number: 1298, Message: "private-driver-fixture"},
		context.Canceled,
		context.DeadlineExceeded,
	} {
		t.Run("driver errors exclude source contents "+cause.Error(), func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			require.NoError(t, err)
			mock.ExpectPing().WillReturnError(cause)
			mock.ExpectClose()
			patches := gomonkey.ApplyFunc(sql.OpenDB, func(driver.Connector) *sql.DB { return db })
			defer patches.Reset()
			connector := &MariaDBConnector{config: &mariadbConfig{}}
			err = connector.Connect(context.Background())
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "private-driver-fixture")
			require.NoError(t, mock.ExpectationsWereMet())
			var originalErr *mysql.MySQLError
			if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
				assert.ErrorIs(t, err, cause)
			} else if errors.As(cause, &originalErr) {
				var sourceErr *mysql.MySQLError
				require.ErrorAs(t, err, &sourceErr)
				assert.Equal(t, originalErr.Number, sourceErr.Number)
				if originalErr.Number == 1298 {
					assert.Contains(t, sourceErr.Message, "time zone tables")
					assert.Contains(t, sourceErr.Message, "fixed offset")
				}
			}
		})
	}

}
