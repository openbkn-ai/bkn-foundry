// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package mariadb provides table connectors for MariaDB and MySQL.
package mariadb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/go-sql-driver/mysql"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

const (
	// PORT_MIN is the lowest valid TCP port.
	PORT_MIN = 1
	// PORT_MAX is the highest valid TCP port.
	PORT_MAX = 65535
	// DATABASE_NAME_MAX_LENGTH is the maximum byte length accepted for a configured database name.
	DATABASE_NAME_MAX_LENGTH = 64
)

var (
	_ interfaces.TableConnector            = (*MariaDBConnector)(nil)
	_ interfaces.TableReadSessionConnector = (*MariaDBConnector)(nil)

	// SYSTEM_DBS are excluded from discovery when no databases are configured.
	SYSTEM_DBS = []string{
		"information_schema",
		"mariadb",
		"mysql",
		"performance_schema",
		"sys",
	}
	// allowedOptions lists the driver settings accepted by the connector.
	allowedOptions = map[string]struct{}{
		"time_zone":    {},
		"charset":      {},
		"collation":    {},
		"timeout":      {},
		"readTimeout":  {},
		"writeTimeout": {},
		"tls":          {},
	}
)

// mariadbConfig holds the connection settings and optional database scope.
type mariadbConfig struct {
	Host      string         `mapstructure:"host"`
	Port      int            `mapstructure:"port"`
	Username  string         `mapstructure:"username"`
	Password  string         `mapstructure:"password"`
	Databases []string       `mapstructure:"databases"`
	Options   map[string]any `mapstructure:"options"`
}

// MariaDBConnector implements TableConnector for MariaDB and MySQL.
type MariaDBConnector struct {
	connectorType string
	enabled       bool
	config        *mariadbConfig
	connected     bool
	db            *sql.DB
}

// NewMariaDBConnector creates the MariaDB connector builder.
func NewMariaDBConnector() interfaces.TableConnector {
	return &MariaDBConnector{}
}

// NewMySQLConnector creates an independent MySQL connector builder backed by
// the MariaDB-compatible implementation.
func NewMySQLConnector() interfaces.TableConnector {
	return &MariaDBConnector{connectorType: "mysql"}
}

// ValidateBuildSchema adds no source-specific restrictions to the common build rules.
// The service validates build keys; this method performs no source I/O.
func (c *MariaDBConnector) ValidateBuildSchema(_ *interfaces.Resource) error {
	return nil
}

// GetType returns the MariaDB or MySQL connector type.
func (c *MariaDBConnector) GetType() string {
	if c.connectorType != "" {
		return c.connectorType
	}
	return "mariadb"
}

// GetName returns the connector name.
func (c *MariaDBConnector) GetName() string {
	return c.GetType()
}

// GetMode returns the local connector mode.
func (c *MariaDBConnector) GetMode() string {
	return interfaces.ConnectorModeLocal
}

// GetCategory returns the table connector category.
func (c *MariaDBConnector) GetCategory() string {
	return interfaces.ConnectorCategoryTable
}

// SupportDiscover reports the connector's existing discovery capability.
func (c *MariaDBConnector) SupportDiscover() bool {
	return true
}

func (*MariaDBConnector) SupportsReadTransaction() bool {
	return true
}

// GetEnabled reports whether the connector builder is enabled.
func (c *MariaDBConnector) GetEnabled() bool {
	return c.enabled
}

// SetEnabled updates the connector builder's enabled state.
func (c *MariaDBConnector) SetEnabled(enabled bool) {
	c.enabled = enabled
}

// GetSensitiveFields identifies the credential fields that must be protected.
func (c *MariaDBConnector) GetSensitiveFields(_ interfaces.ConnectorConfig) ([]string, error) {
	return []string{"password"}, nil
}

// GetFieldConfig describes the fields shared by the MariaDB and MySQL connectors.
func (c *MariaDBConnector) GetFieldConfig() map[string]interfaces.ConnectorFieldConfig {
	return map[string]interfaces.ConnectorFieldConfig{
		"host":      {Name: "Host", Type: "string", Description: "Database server host", Required: true, Encrypted: false},
		"port":      {Name: "Port", Type: "integer", Description: "Database server port", Required: true, Encrypted: false},
		"username":  {Name: "Username", Type: "string", Description: "Database username", Required: true, Encrypted: false},
		"password":  {Name: "Password", Type: "string", Description: "Database password", Required: true, Encrypted: true},
		"databases": {Name: "Databases", Type: "array", Description: "Optional database names; leave empty to connect at instance scope", Required: false, Encrypted: false},
		"options":   {Name: "Connection options", Type: "object", Description: "Optional connection options such as charset and timeout. time_zone accepts a named zone or a fixed offset in ±HH:MM format. Omit time_zone to use the service time zone. Named zones require time zone data on the source. DATETIME is interpreted in the session time zone. DATETIME and TIMESTAMP results are displayed in the service time zone.", Required: false, Encrypted: false},
	}
}

// New validates configuration and creates an unconnected MariaDB or MySQL instance.
// Database scope limits discovery and validation; the DSN does not select a database.
func (c *MariaDBConnector) New(cfg interfaces.ConnectorConfig) (interfaces.Connector, error) {
	var mCfg mariadbConfig
	if err := common.DecodeMapToStruct(cfg, &mCfg); err != nil {
		return nil, errors.New("failed to decode mariadb config")
	}

	mCfg.Host = strings.TrimSpace(mCfg.Host)
	mCfg.Username = strings.TrimSpace(mCfg.Username)
	if mCfg.Host == "" || mCfg.Username == "" || mCfg.Password == "" {
		return nil, fmt.Errorf("mariadb connector config is incomplete")
	}

	if mCfg.Port < PORT_MIN || mCfg.Port > PORT_MAX {
		return nil, fmt.Errorf("port %d is out of valid range (%d-%d)", mCfg.Port, PORT_MIN, PORT_MAX)
	}

	seen := make(map[string]struct{})
	for idx, db := range mCfg.Databases {
		// Trim each database name before applying the connector's byte limit.
		db = strings.TrimSpace(db)
		if db == "" || len(db) > DATABASE_NAME_MAX_LENGTH {
			return nil, fmt.Errorf("database name '%s' exceeds maximum length of %d characters", db, DATABASE_NAME_MAX_LENGTH)
		}
		// Reject duplicate database names after trimming.
		if _, exists := seen[db]; exists {
			return nil, fmt.Errorf("duplicate element found in 'databases': %s", db)
		}
		seen[db] = struct{}{}
		mCfg.Databases[idx] = db
	}
	options, err := c.normalizeOptions(mCfg.Options)
	if err != nil {
		return nil, err
	}
	mCfg.Options = options

	return &MariaDBConnector{
		connectorType: c.GetType(),
		config:        &mCfg,
	}, nil
}

// normalizeOptions validates driver option names and values for DSN construction.
// Option names retain driver-required casing; timeout strings retain their units.
func (c *MariaDBConnector) normalizeOptions(options map[string]any) (map[string]any, error) {
	normalized := make(map[string]any, len(options))
	for key, value := range options {
		name := strings.TrimSpace(key)
		if _, allowed := allowedOptions[name]; !allowed {
			return nil, fmt.Errorf("unsupported mariadb option %q", name)
		}
		if _, duplicate := normalized[name]; duplicate {
			return nil, fmt.Errorf("duplicate mariadb option %q", name)
		}
		switch name {
		case "time_zone":
			zone, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("mariadb option %q must be a string", name)
			}
			zone = strings.TrimSpace(zone)
			if _, err := common.ParseTimeZone(zone); err != nil {
				return nil, fmt.Errorf("mariadb option %q must be a non-empty supported named time zone or fixed offset", name)
			}
			value = zone
		case "charset", "collation":
			text, ok := value.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("mariadb option %q must be a non-empty string", name)
			}
			value = strings.TrimSpace(text)
		case "timeout", "readTimeout", "writeTimeout":
			duration, ok := value.(string)
			if !ok || strings.TrimSpace(duration) == "" {
				return nil, fmt.Errorf("mariadb option %q must be a non-negative duration", name)
			}
			value = strings.TrimSpace(duration)
			parsed, err := time.ParseDuration(value.(string))
			if err != nil || parsed < 0 {
				return nil, fmt.Errorf("mariadb option %q must be a non-negative duration", name)
			}
		case "tls":
			switch tls := value.(type) {
			case bool:
				value = strconv.FormatBool(tls)
			case string:
				value = strings.TrimSpace(tls)
				if value != "true" && value != "false" && value != "skip-verify" && value != "preferred" {
					return nil, fmt.Errorf("mariadb option %q must be true, false, skip-verify, or preferred", name)
				}
			default:
				return nil, fmt.Errorf("mariadb option %q must be a boolean or supported TLS mode", name)
			}
		}
		normalized[name] = value
	}
	return normalized, nil
}

// connectionString 生成连接字符串并设置数据库会话时区。
func (c *MariaDBConnector) connectionString(zone string) string {
	values := url.Values{}
	values.Set("charset", "utf8mb4")
	values.Set("parseTime", "true")

	for k, v := range c.config.Options {
		if k != "time_zone" {
			values.Set(k, v.(string))
		}
	}
	// 驱动将系统变量值作为 SQL 表达式发送，URL 编码前先转义字符串字面量。
	escaped := strings.ReplaceAll(strings.ReplaceAll(zone, "\\", "\\\\"), "'", "''")
	values.Set("time_zone", "'"+escaped+"'")

	return fmt.Sprintf("%s:%s@tcp(%s)/?%s",
		c.config.Username,
		c.config.Password,
		net.JoinHostPort(c.config.Host, strconv.Itoa(c.config.Port)),
		values.Encode())
}

// Connect opens an instance-level pool and reuses it after a successful ping.
// A failed ping closes the candidate pool before returning the error.
func (c *MariaDBConnector) Connect(ctx context.Context) error {
	return c.connect(ctx, 0)
}

// BeginReadTx 为流式查询建立只读的可重复读事务。
func (c *MariaDBConnector) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	return c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func (c *MariaDBConnector) QueryContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	if tx != nil {
		return tx.QueryContext(ctx, query, args...)
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	return c.db.QueryContext(ctx, query, args...)
}

func (c *MariaDBConnector) QueryRowContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Row, error) {
	if tx != nil {
		return tx.QueryRowContext(ctx, query, args...), nil
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	return c.db.QueryRowContext(ctx, query, args...), nil
}

func (c *MariaDBConnector) connect(ctx context.Context, pingTimeout time.Duration) error {
	if c.connected {
		return nil
	}

	const operation = "mariadb connection failed"
	zone, configured := c.config.Options["time_zone"].(string)
	location := time.Local
	if configured {
		var err error
		location, err = common.ParseTimeZone(zone)
		if err != nil {
			return connectionError(ctx, operation, interfaces.NewServerTimeZoneError())
		}
	} else {
		zone = location.String()
		if zone == "UTC" {
			// 沿用零偏移默认值，兼容未安装命名时区表的数据库。
			zone = "+00:00"
		}
	}
	config, err := mysql.ParseDSN(c.connectionString(zone))
	if err != nil {
		return connectionError(ctx, operation, err)
	}
	config.Loc = location
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return connectionError(ctx, operation, err)
	}
	db := sql.OpenDB(connector)

	if err := pingMariaDBConnection(ctx, db, pingTimeout, operation); err != nil {
		_ = db.Close()
		return err
	}

	c.db = db
	c.connected = true
	return nil
}

// Close releases the connection pool and clears local state, even if closing fails.
func (c *MariaDBConnector) Close(ctx context.Context) error {
	if c.db != nil {
		err := c.db.Close()
		c.connected = false
		c.db = nil
		return err
	}
	return nil
}

// Ping establishes a connection if needed and checks it with the caller's context.
func (c *MariaDBConnector) Ping(ctx context.Context) error {
	pingTimeout := common.CatalogHealthCheckTimeout()
	if err := c.connect(ctx, pingTimeout); err != nil {
		return err
	}

	return pingMariaDBConnection(ctx, c.db, pingTimeout, "mariadb ping failed")
}

func pingMariaDBConnection(ctx context.Context, db *sql.DB, timeout time.Duration, operation string) error {
	pingCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		pingCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := db.PingContext(pingCtx); err != nil {
		return connectionError(pingCtx, operation, err)
	}
	return nil
}

// TestConnection checks connectivity and visibility of every configured database.
// Without a configured scope, only connectivity is checked.
func (c *MariaDBConnector) TestConnection(ctx context.Context) error {
	if err := c.connect(ctx, common.CatalogHealthCheckTimeout()); err != nil {
		return err
	}

	// Validate the configured database scope when present.
	if len(c.config.Databases) > 0 {
		if err := c.validateDatabases(ctx); err != nil {
			return err
		}
	}

	return nil
}

// validateDatabases checks all configured databases with one catalog query.
func (c *MariaDBConnector) validateDatabases(ctx context.Context) error {
	if len(c.config.Databases) == 0 {
		return nil
	}

	// In MariaDB, databases and schemas are equivalent.
	query, args, err := sq.Select("SCHEMA_NAME").
		From("information_schema.SCHEMATA").
		Where(sq.Eq{"SCHEMA_NAME": c.config.Databases}).
		ToSql()
	if err != nil {
		return fmt.Errorf("failed to build database validation query: %w", err)
	}

	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return connectionError(ctx, "failed to list databases", err)
	}
	defer func() { _ = rows.Close() }()

	found := make(map[string]struct{})
	for rows.Next() {
		var dbName sql.NullString
		if err := rows.Scan(&dbName); err != nil {
			return connectionError(ctx, "failed to scan database name", err)
		}
		if !dbName.Valid {
			return fmt.Errorf("required schema metadata contains NULL")
		}
		found[dbName.String] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return connectionError(ctx, "failed to iterate databases", err)
	}

	// Match exact source names rather than relying on case-insensitive SQL collation.
	// Report the first configured name that is missing or inaccessible.
	for _, db := range c.config.Databases {
		if _, exists := found[db]; !exists {
			return fmt.Errorf("database not found: %s", db)
		}
	}

	return nil
}

// connectionError preserves safe failure classifications without exposing driver messages or connection strings.
func connectionError(ctx context.Context, operation string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", operation, ctx.Err())
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%s: %w", operation, cause)
		}
	}
	var zoneError *interfaces.ServerTimeZoneError
	if errors.As(err, &zoneError) {
		return zoneError
	}
	var sourceError *mysql.MySQLError
	if errors.As(err, &sourceError) {
		message := "source rejected the connection request"
		if sourceError.Number == 1298 { // ER_UNKNOWN_TIME_ZONE
			message = "source rejected the session time zone. Check the source time zone tables for named zones or use a supported fixed offset"
		}
		return fmt.Errorf("%s: %w", operation, &mysql.MySQLError{Number: sourceError.Number, Message: message})
	}
	return errors.New(operation)
}
