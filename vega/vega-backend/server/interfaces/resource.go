// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "regexp"

const (
	ResourceCategoryTable       string = "table"
	ResourceCategoryFile        string = "file"
	ResourceCategoryFileset     string = "fileset"
	ResourceCategoryAPI         string = "api"
	ResourceCategoryMetric      string = "metric"
	ResourceCategoryTopic       string = "topic"
	ResourceCategoryIndex       string = "index"
	ResourceCategoryLogicalView string = "logical_view"
	ResourceCategoryDataset     string = "dataset"

	ResourceSortName       string = "name"
	ResourceSortCreateTime string = "create_time"
	ResourceSortUpdateTime string = "update_time"

	ResourceStatusActive     string = "active"
	ResourceStatusDeprecated string = "deprecated"
	ResourceStatusStale      string = "stale"

	ResourceLocalIndexStatusUnavailable string = "unavailable"
	ResourceLocalIndexStatusAvailable   string = "available"
	ResourceLocalIndexStatusReadOnly    string = "readonly"
	ResourceLocalIndexStatusStale       string = "stale"

	DiscoverStatusNew       string = "new"
	DiscoverStatusUnchanged string = "unchanged"
	DiscoverStatusUpdated   string = "updated"
	DiscoverStatusRestored  string = "restored"
	DiscoverStatusMissing   string = "missing"
	DiscoverStatusError     string = "error"

	// The maximum length of the Property field name, display name, remarks, feature name, and feature remarks
	MaxLength_PropertyName               = 255
	MaxLength_PropertyDisplayName        = 255
	MaxLength_PropertyFeatureName        = 255
	MaxLength_PropertyDescription        = 1000
	MaxLength_PropertyFeatureDescription = 1000

	// FieldID is the document identifier returned by index queries.
	FieldID = "_id"
	// FieldScore is the relevance score returned by index queries.
	FieldScore = "_score"
	// FieldVector is the vector field reserved for built-in datasets.
	FieldVector = "_vector"

	// CustomPublicFieldNamePattern defines the allowed syntax for a user-defined alias.
	CustomPublicFieldNamePattern = `^[A-Za-z][A-Za-z0-9_]{0,254}$`

	// LocalIndexKeywordSubfieldName is the default keyword multi-field name in managed indexes.
	LocalIndexKeywordSubfieldName = "keyword"
	// LocalIndexFulltextSubfieldName is the default full-text multi-field name in managed indexes.
	LocalIndexFulltextSubfieldName = "fulltext"
	// LocalIndexVectorFieldSuffix is the fixed suffix for generated vector fields in managed indexes.
	LocalIndexVectorFieldSuffix = "_vector"
	// DefaultTextKeywordIgnoreAbove 是 string/text 字段关键字精确匹配的默认最大长度。
	DefaultTextKeywordIgnoreAbove = 256
	// MaxKeywordIgnoreAbove 是本地索引接受的关键字精确匹配最大长度。
	MaxKeywordIgnoreAbove = 8191
)

// IsPhysicalResourceCategory 判断资源是否属于外部数据源的物理资源类别。
func IsPhysicalResourceCategory(category string) bool {
	switch category {
	case ResourceCategoryTable, ResourceCategoryFile,
		ResourceCategoryFileset, ResourceCategoryAPI,
		ResourceCategoryMetric, ResourceCategoryTopic,
		ResourceCategoryIndex:
		return true
	default:
		return false
	}
}

// RESOURCE_SORT is a whitelist of supported API sort fields. The data access
// layer maps these fields to database columns.
var RESOURCE_SORT = map[string]struct{}{
	ResourceSortName:       {},
	ResourceSortCreateTime: {},
	ResourceSortUpdateTime: {},
}

var (
	customPublicFieldNameRegexp      = regexp.MustCompile(CustomPublicFieldNamePattern)
	unsupportedPublicFieldNameRegexp = regexp.MustCompile(`[^A-Za-z0-9_]+`)
)

// Resource represents a Data Resource entity.
type Resource struct {
	EntityMetadata

	CatalogID string `json:"catalog_id"`
	Category  string `json:"category"` // Resource category: table/file/fileset/...
	Builtin   bool   `json:"built_in"`

	Enabled            bool   `json:"enabled"`
	Status             string `json:"status"`               // Status: active/stale/deprecated
	StatusMessage      string `json:"status_message"`       // Status message
	LastDiscoverStatus string `json:"last_discover_status"` // The latest scan observation status
	LastDiscoverTime   int64  `json:"last_discover_time"`

	// New field: Supports automatic discovery
	Schema           string         `json:"schema,omitempty"`            // The schema to which it belongs is written by the discovery process
	SourceIdentifier string         `json:"source_identifier"`           // Source identifier (original table name/path)
	SourceMetadata   map[string]any `json:"source_metadata,omitempty"`   // Source configuration (JSON
	SchemaDefinition []*Property    `json:"schema_definition,omitempty"` // Schema Definition

	// Index related
	IndexConfig      *ResourceIndexConfig `json:"index_config,omitempty"` // Local index configuration
	LocalIndexStatus string               `json:"local_status"`           // Availability of the managed local index
	LocalIndexName   string               `json:"index_name,omitempty"`   // Index name, filled by the build task
	SyncMark         string               `json:"-"`                      // Internal committed batch checkpoint

	// 规模信息：nil 表示当前资源无法提供该统计值，序列化时省略。
	ColumnCount       *int   `json:"column_count,omitempty"`        // Number of schema_definition fields
	RowCount          *int64 `json:"row_count,omitempty"`           // dataset 为当前本地索引文档数，其他资源使用独立列保存的精确值
	EstimatedRowCount *int64 `json:"estimated_row_count,omitempty"` // Source metadata estimate when an exact count is unavailable
	RowCountTime      *int64 `json:"row_count_time,omitempty"`      // 精确数量采集时间，独立列存储；未知时省略

	// Internal storage fields; the service maps them according to Category.
	LogicType          string `json:"-"`
	LogicDefinitionStr string `json:"-"`

	// Fields specific to the logical view
	LogicalType           string           `json:"logical_type,omitempty"`
	LogicalViewDefinition any              `json:"logical_view_definition,omitempty"` // Definition shape depends on logical_type
	SourceResources       []ResourceSource `json:"source_resources,omitempty"`

	APIEffectType string         `json:"api_effect_type,omitempty"`
	APIDefinition *APIDefinition `json:"api_definition,omitempty"`

	Creator    AccountInfo `json:"creator"`
	CreateTime int64       `json:"create_time"`
	Updater    AccountInfo `json:"updater"`
	UpdateTime int64       `json:"update_time"`

	Operations []string `json:"operations"`
}

// ResourceSource is a direct source displayed in a logical view's detail.
type ResourceSource struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// ResourceSummary contains the fields returned by resource list queries.
// Extended JSON fields are intentionally excluded.
type ResourceSummary struct {
	EntityMetadata

	CatalogID string `json:"catalog_id"`
	Category  string `json:"category"`
	Builtin   bool   `json:"built_in"`

	Enabled            bool   `json:"enabled"`
	Status             string `json:"status"`
	StatusMessage      string `json:"status_message"`
	LastDiscoverStatus string `json:"last_discover_status"`
	LastDiscoverTime   int64  `json:"last_discover_time"`

	Schema           string `json:"schema,omitempty"`
	SourceIdentifier string `json:"source_identifier"`

	LocalIndexStatus string `json:"local_status"`
	LocalIndexName   string `json:"index_name,omitempty"`
	SyncMark         string `json:"-"`

	LogicType     string `json:"-"` // Raw database value, mapped by the service.
	LogicalType   string `json:"logical_type,omitempty"`
	APIEffectType string `json:"api_effect_type,omitempty"`

	Creator    AccountInfo `json:"creator"`
	CreateTime int64       `json:"create_time"`
	Updater    AccountInfo `json:"updater"`
	UpdateTime int64       `json:"update_time"`

	Operations []string `json:"operations"`
}

type Property struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Description string `json:"description"`

	OriginalName        string `json:"original_name"`
	OriginalType        string `json:"original_type"`
	OriginalDescription string `json:"original_description"`

	Features   []PropertyFeature `json:"features"`
	Attributes map[string]any    `json:"attributes"`

	// Filterable is optional only for historical schemas and create requests.
	Filterable *bool `json:"filterable,omitempty"`
}

type PropertyFeature struct {
	FeatureName string         `json:"name"`
	DisplayName string         `json:"display_name"`
	FeatureType string         `json:"feature_type"` // Feature types: keyword, fulltext, vector
	Description string         `json:"description"`
	RefProperty string         `json:"ref_property"`
	IsDefault   bool           `json:"is_default"`
	IsNative    bool           `json:"is_native"`
	Config      map[string]any `json:"config"`
}

// ResourceIndexConfig carries resource-level defaults and cross-field build policy.
type ResourceIndexConfig struct {
	PrimaryKeyFields  []string `json:"primary_key_fields,omitempty"`
	IncrementalFields []string `json:"incremental_fields,omitempty"`

	DefaultKeywordIgnoreAbove *int   `json:"default_keyword_ignore_above,omitempty"`
	DefaultFulltextAnalyzer   string `json:"default_fulltext_analyzer,omitempty"`
	DefaultEmbeddingModel     string `json:"default_embedding_model,omitempty"`
}

// ResourcesQueryParams holds resource list query parameters.
type ResourcesQueryParams struct {
	PaginationQueryParams
	Name               string
	CatalogID          string
	Category           string
	Status             string
	Schema             string
	Enabled            *bool
	LastDiscoverStatus string
	// IncludeBuiltin is set only by the service after checking the caller's
	// account. It is not populated from an external list request.
	IncludeBuiltin bool
}

// CreateResourceRequest defines the resource configuration for creation and preview.
type CreateResourceRequest struct {
	EntityMetadata

	CatalogID string `json:"catalog_id"`
	Category  string `json:"category"`
	Builtin   *bool  `json:"built_in,omitempty"`

	Enabled bool `json:"enabled"`

	Schema           string         `json:"schema,omitempty"`            // The schema to which it belongs is written by the discovery process
	SourceIdentifier string         `json:"source_identifier,omitempty"` // Source identifier (original table name/path)
	SourceMetadata   map[string]any `json:"source_metadata,omitempty"`   // Source configuration (JSON)
	SchemaDefinition []*Property    `json:"schema_definition,omitempty"` // Schema Definition

	IndexConfig *ResourceIndexConfig `json:"index_config,omitempty"` // Local index configuration

	LogicalType           string `json:"logical_type,omitempty"`            // Required for logical views; selects the definition shape
	LogicalViewDefinition any    `json:"logical_view_definition,omitempty"` // Definition shape depends on logical_type

	APIEffectType string         `json:"api_effect_type,omitempty"`
	APIDefinition *APIDefinition `json:"api_definition,omitempty"`
	APIValidation *APIValidation `json:"api_validation,omitempty"`
}

// UpdateResourceRequest contains the fields accepted when updating a resource.
type UpdateResourceRequest struct {
	EntityMetadata

	SchemaDefinition []*Property `json:"schema_definition,omitempty"`

	IndexConfig *ResourceIndexConfig `json:"index_config,omitempty"`

	LogicalViewDefinition any `json:"logical_view_definition,omitempty"`

	APIDefinition *APIDefinition `json:"api_definition,omitempty"`
	APIValidation *APIValidation `json:"api_validation,omitempty"`

	ExpectedUpdateTime int64 `json:"expected_update_time"`
}

// ResourcePreview 返回草稿的字段和有界样例。API 样例不足时返回可供作者处理的状态。
type ResourcePreview struct {
	SchemaDefinition []*Property                   `json:"schema_definition"`
	Entries          []map[string]any              `json:"entries"`
	APIDefinition    *APIResourcePreviewDefinition `json:"api_definition,omitempty"`
	APIPreview       *APIResourcePreviewInfo       `json:"api_preview,omitempty"`
}

// APIResourcePreviewDefinition contains the candidate response contract without request or credential data.
type APIResourcePreviewDefinition struct {
	Response *HTTPResponsesDefinition `json:"response"`
}

// APIResourcePreviewInfo describes the observed response and any remaining authoring choice.
type APIResourcePreviewInfo struct {
	StatusCode           int      `json:"status_code"`
	ContentType          string   `json:"content_type"`
	State                string   `json:"state"`
	ResultRowsCandidates []string `json:"result_rows_candidates,omitempty"`
}

// APIValidation 是 API Resource 保存前验证和预览的调用参数，不随资源定义保存。
type APIValidation struct {
	FilterCondition any           `json:"filter_condition,omitempty"`
	Paging          PagingRequest `json:"paging,omitempty"`
}

// IsValidCustomPublicFieldName reports whether name is a valid user-defined alias.
func IsValidCustomPublicFieldName(name string) bool {
	return customPublicFieldNameRegexp.MatchString(name)
}

// IsReservedPublicFieldName reports whether name belongs to query metadata.
func IsReservedPublicFieldName(name string) bool {
	return name == FieldID || name == FieldScore
}

// ReplaceUnsupportedPublicFieldNameCharacters replaces each unsupported run with an underscore.
func ReplaceUnsupportedPublicFieldNameCharacters(name string) string {
	return unsupportedPublicFieldNameRegexp.ReplaceAllString(name, "_")
}
