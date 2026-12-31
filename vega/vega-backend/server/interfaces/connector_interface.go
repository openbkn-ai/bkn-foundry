// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

var ErrRowCountUnavailable = errors.New("row statistics unavailable")

//go:generate mockgen -source ../interfaces/connector_interface.go -destination ../interfaces/mock/mock_connector_interface.go

// The Connector defines the basic connector interface
type Connector interface {
	// GetType returns the connector type identifier, such as mysql or opensearch.
	GetType() string
	// GetName returns the connector name.
	GetName() string
	// GetMode returns the connector execution mode, such as local or remote.
	GetMode() string
	// GetCategory returns the supported resource category, such as table or index.
	GetCategory() string
	// SupportDiscover reports static discovery support without source I/O.
	SupportDiscover() bool

	// GetEnabled returns whether the connector is enabled.
	GetEnabled() bool
	// SetEnabled sets whether the connector is enabled.
	SetEnabled(bool)

	// GetSensitiveFields returns sensitive field names for cfg.
	// Names have no path prefix, such as password or app_secret; consumers check the top level before options.
	// Errors from connector methods must never contain sensitive configuration values.
	GetSensitiveFields(cfg ConnectorConfig) ([]string, error)
	// GetFieldConfig returns configuration field definitions for form generation and validation.
	GetFieldConfig() map[string]ConnectorFieldConfig

	// New creates and initializes a connector from cfg, returning an error for invalid configuration.
	New(cfg ConnectorConfig) (Connector, error)

	// Connect establishes or reuses a source connection, returning an error on failure.
	Connect(ctx context.Context) error
	// Ping checks whether the source connection is available, returning an error if it is not.
	Ping(ctx context.Context) error
	// Close closes the source connection and releases resources held by the connector.
	Close(ctx context.Context) error
	// TestConnection validates the source connection and configured access scope, returning an error on failure.
	TestConnection(ctx context.Context) error

	// GetMetadata retrieves source metadata, such as version and server information.
	GetMetadata(ctx context.Context) (map[string]any, error)

	// ValidateBuildSchema checks source-specific local-index and build-key restrictions on a valid resource schema without connecting to the source or modifying the resource. It must work on the registered builder and return caller-safe ordinary errors.
	ValidateBuildSchema(res *Resource) error
}

// TableConnector defines the interface for relational database connectors.
type TableConnector interface {
	Connector

	// MapType maps a native source type to a VEGA unified type.
	MapType(nativeType string) string
	// DecimalSize returns the declared precision and scale for a SQL result column.
	// It returns ok=false when the driver cannot report a declared size.
	DecimalSize(column *sql.ColumnType) (precision, scale int64, ok bool)
	// IsWallClockType 判断查询结果中的 time.Time 是否应保留驱动返回的日期和时分秒。
	IsWallClockType(nativeType string) bool
	// IsFilterable 判断列过滤能力，忽略已有 Filterable，不连接数据源或修改入参。
	IsFilterable(column *TableColumnMeta) bool

	// BuildSourceIdentifier builds a SQL table reference with dialect-specific quoting from valid raw name components without connecting to the source.
	BuildSourceIdentifier(table *TableMeta) string
	// BuildOriginalName builds an unquoted qualified name from valid raw name components for CDC and similar uses without connecting to the source.
	BuildOriginalName(table *TableMeta) string
	// DecodeTableMeta decodes source metadata, restoring missing legacy fields from original_name, original_description, and connector configuration without connecting to the source.
	DecodeTableMeta(metadata map[string]any) (*TableMeta, error)

	// ListTables lists tables and views within the configured discovery scope, returning basic metadata with raw name components.
	ListTables(ctx context.Context) ([]*TableMeta, error)
	// GetTableMeta retrieves detailed metadata and updates table in place.
	// Callers pass false after ListTables, or true for an independent table refresh.
	// Implementations may skip status only when ListTables provides equivalent status metadata;
	// otherwise they must read status regardless of refreshStatus.
	GetTableMeta(ctx context.Context, table *TableMeta, refreshStatus bool) error
	// CountRows counts table or view rows using the generated sourceIdentifier directly, without rebuilding or quoting the table name.
	CountRows(ctx context.Context, sourceIdentifier string) (int64, error)

	// ExecuteQuery executes a single-table query using resource and params, taking the table reference directly from resource.SourceIdentifier.
	// 所有表连接器的明细投影均尝试读取 other，直接返回源值，不按类型排除或包装；真实 NULL 保留。
	// 内部调用的 BinaryMode=nil 表示不读取 Binary，返回 not_requested；HTTP 入口默认使用 metadata。
	// other 类型本身不代表不可读取。
	ExecuteQuery(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)

	// ExecuteSQLBuilder generates SQL and bound parameters, executes the query,
	// and reads the complete result before closing its Rows. TotalCount is the
	// number of returned rows; independent COUNT queries are owned by the service.
	ExecuteSQLBuilder(context.Context, *sqlbuilder.SelectBuilder) (*ResourceDataQueryResult, error)

	// SQLFunctionReturnType 返回方言可确认的函数返回类型，空值交给通用绑定或源端判断。
	// 此方法只读表达式，无需访问源端。
	SQLFunctionReturnType(function *sqlbuilder.Function) sqlbuilder.CastType

	// OpenSQLBuilder generates SQL and bound parameters, executes the query once,
	// and returns its column metadata without advancing Rows. On success, the
	// caller must close Rows and keep the connector open until reading finishes.
	OpenSQLBuilder(context.Context, *sqlbuilder.SelectBuilder) (*sql.Rows, []ColumnInfo, error)

	// ConvertFilterCondition 使用统一字段定义和源列元数据转换完整条件树，不连接源端。
	ConvertFilterCondition(filter FilterCondition, properties []*Property, columns map[string]TableColumnMeta) (sqlbuilder.SqlNode, error)
}

// QueryRowOptions describes the result projection and how its driver values are decoded.
// Raw SQL uses driver metadata and preserves binary bytes independently of BinaryMode.
type QueryRowOptions struct {
	RawSQL     bool
	Fields     map[string]*Property
	BinaryMode *string
	*QueryRowColumnIndexes
}

// QueryRowColumnIndexes partitions result columns into binary, temporal, and other columns.
// Each group is in scan order.
type QueryRowColumnIndexes struct {
	// NormalColumns holds the columns decoded through the regular scan path.
	NormalColumns []int
	// BinaryColumns describes the output projection. Scan destinations use SourceColumnTypes.
	BinaryColumns         []int
	TemporalColumns       []int
	SourceColumnTypes     []string
	PreserveBinaryContent bool
}

// TableReadSessionConnector opens a source read session, using a read transaction when supported.
// Query options (including filtering and offset) are fixed when the session
// opens. Callers must close the session and its connector.
type TableReadSessionConnector interface {
	// SupportsReadTransaction reports whether the connector can open an explicit read transaction.
	SupportsReadTransaction() bool
	// BeginReadTx 为支持显式读事务的来源开启事务，由调用方回滚。
	BeginReadTx(ctx context.Context) (*sql.Tx, error)

	OpenTableRead(context.Context, *Resource, *ResourceDataQueryParams) (QueryPageSession, error)
	// OpenSQLRead applies timeout independently to the optional count and each page read.
	// A zero timeout leaves the read duration to the caller's context and connector settings.
	OpenSQLRead(ctx context.Context, query, countQuery *sqlbuilder.SelectBuilder, timeout time.Duration) (QueryPageSession, error)
	// QueryContext uses tx when provided, or connects if necessary and uses the connector's pool.
	QueryContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Rows, error)
	// QueryRowContext follows the same routing and returns connection failures before scanning.
	QueryRowContext(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Row, error)
	// ScanQueryRow scans and decodes the current row. The caller prepares the
	// column indexes once per result set, advances Rows.Next, checks Rows.Err
	// and classifies source errors.
	ScanQueryRow(rows *sql.Rows, columns []ColumnInfo, options QueryRowOptions) (map[string]any, error)
	// ClassifyQueryError 将可识别的驱动错误转换为查询错误，并保留原始错误链。
	ClassifyQueryError(err error) error
}

// IndexReadSessionConnector opens snapshot read sessions for structured and raw index queries.
type IndexReadSessionConnector interface {
	OpenIndexRead(context.Context, string, *Resource, *ResourceDataQueryParams, time.Duration) (QueryPageSession, error)
	OpenRawIndexRead(context.Context, *Resource, map[string]any, time.Duration) (QueryPageSession, error)
}

// FileConnector defines the interface for file/document storage connectors.
// Implementations: s3, hdfs, minio, feishu, notion, etc.
type FileConnector interface {
	Connector
}

// FilesetConnector defines the interface for file/document storage connectors.
// Implementations: anyshare, s3, hdfs, minio, feishu, notion, etc.
type FilesetConnector interface {
	Connector

	// ValidateFilterability 根据可信来源元数据校验显式开启的字段，不连接源端或修改资源。
	ValidateFilterability(res *Resource) error

	// IsFilterable 判断文件集字段能力，忽略已有 Filterable，不访问源端。
	IsFilterable(column *FilesetColumnMeta) bool

	// ListFilesets lists files and directories within the discovery scope, returning fileset metadata.
	ListFilesets(ctx context.Context) ([]*FilesetMeta, error)
	// ExecuteQuery queries a fileset using the resource and query parameters and returns the query result.
	ExecuteQuery(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
}

// TopicConnector defines the interface for message queue connectors.
// Implementations: kafka, pulsar, etc.
type TopicConnector interface {
	Connector
}

// MetricConnector defines the interface for time-series database connectors.
// Implementations: prometheus, influxdb, etc.
type MetricConnector interface {
	Connector
}

// IndexConnector defines the interface for search engine connectors.
// Implementations: opensearch, elasticsearch, etc.
type IndexConnector interface {
	Connector

	// ValidateFilterability 根据可信来源 mapping 校验显式开启的字段，不连接源端或修改资源。
	ValidateFilterability(res *Resource) error

	// MapType maps a native source type to a VEGA unified type.
	MapType(nativeType string) string
	// IsFilterable 仅判断当前物理字段自身的过滤能力，不遍历 SubFields，不连接索引或修改入参。
	IsFilterable(field *IndexFieldMeta) bool

	// ListIndexes lists indexes within the discovery scope, returning basic index metadata.
	ListIndexes(ctx context.Context) ([]*IndexMeta, error)
	// GetIndexMeta retrieves detailed metadata using the identifier in index and updates index in place.
	GetIndexMeta(ctx context.Context, index *IndexMeta) error
	// CountRows returns the exact document count for index, or ErrRowCountUnavailable if unsupported.
	CountRows(ctx context.Context, index *IndexMeta) (int64, error)

	// ExecuteQuery queries indexName using the resource field definitions and query parameters.
	ExecuteQuery(ctx context.Context, indexName string, res *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// ExecuteRawQuery runs a native query using the Resource's index and schema.
	// Nil aggregationOutputKeys uses the native aggregation result keys.
	ExecuteRawQuery(ctx context.Context, res *Resource, query map[string]any, aggregationOutputKeys []string) (*ResourceDataQueryResult, error)

	// ConvertFilterCondition 使用索引字段定义和已扫描的源字段元数据转换完整条件树，不连接源端。
	// 托管索引和没有源字段元数据的历史资源传入 nil fields。
	ConvertFilterCondition(filter FilterCondition, properties []*Property, fields map[string]IndexFieldMeta) (map[string]any, error)

	// CreateIndex creates indexName with field mappings from properties and mapping metadata from mappingMeta.
	CreateIndex(ctx context.Context, indexName string, properties map[string]any, mappingMeta map[string]string, strictMapping bool) error
	// UpdateIndex updates field mappings for the specified index.
	UpdateIndex(ctx context.Context, indexName string, properties map[string]any) error
	// DeleteIndex deletes the specified index.
	DeleteIndex(ctx context.Context, indexName string) error
	// CheckIndexExist reports whether the specified index exists, returning an error if the check fails.
	CheckIndexExist(ctx context.Context, indexName string) (bool, error)
	// ValidateAnalyzer reports whether the source supports analyzer, returning an error if validation fails.
	ValidateAnalyzer(ctx context.Context, analyzer string) (bool, error)

	// CreateDocuments writes documents in bulk and returns successfully written IDs; each document may specify its target ID using _id.
	CreateDocuments(ctx context.Context, indexName string, documents []map[string]any) ([]string, error)
	// IndexDocuments 完整替换文档，按输入顺序逐条返回结果。
	IndexDocuments(ctx context.Context, indexName string, documents []DocumentWrite) ([]DocumentWriteResult, error)
	// GetDocument retrieves the document identified by docID from the specified index.
	GetDocument(ctx context.Context, indexName string, docID string) (map[string]any, error)
	// GetDocuments retrieves documents identified by docIDs from the specified index.
	GetDocuments(ctx context.Context, indexName string, docIDs []string) ([]map[string]any, error)
	// DeleteDocument deletes the document identified by docID from the specified index.
	DeleteDocument(ctx context.Context, indexName string, docID string) error
	// UpsertDocuments updates documents using the id and document in each request, creating missing documents and returning successfully processed IDs.
	UpsertDocuments(ctx context.Context, indexName string, updateRequests []map[string]any) ([]string, error)
	// DeleteDocuments deletes documents identified by docIDs from the specified index.
	DeleteDocuments(ctx context.Context, indexName string, docIDs []string) error
	// DeleteDocumentsByQuery 返回实际进度，包括部分完成结果。
	DeleteDocumentsByQuery(ctx context.Context, indexName string, params *ResourceDataQueryParams, schemaDefinition []*Property) (*DeleteByQueryResult, error)
}

// APIConnector defines the interface for REST/GraphQL API connectors.
// Implementations: rest, graphql, etc.
type APIConnector interface {
	Connector
	// Preview executes a bounded read using a draft request and infers a candidate response and mapping.
	Preview(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*ResourcePreview, error)
	// ValidateDefinition 仅在持久化前校验 API 操作和输出字段映射，不访问上游。
	ValidateDefinition(ctx context.Context, definition *APIDefinition, schemaDefinition []*Property) error
	// ValidateFullScan 校验已配置的 API 能否用于全量扫描，不访问上游。
	ValidateFullScan(ctx context.Context, res *Resource) error
	// ExecuteQuery 使用已校验的 Resource 定义执行一次查询，负责在访问上游前建立连接。
	ExecuteQuery(ctx context.Context, res *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// ExecuteQueryVerifyingOriginalNames 执行保存前查询，并验证指定的原始属性名出现在上游响应中。
	ExecuteQueryVerifyingOriginalNames(ctx context.Context, res *Resource, params *ResourceDataQueryParams,
		originalNames []string) (*ResourceDataQueryResult, error)
}
