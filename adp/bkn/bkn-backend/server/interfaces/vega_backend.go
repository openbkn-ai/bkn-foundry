// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

const (
	// CatalogTypeLogical is a catalog that is no data source of its own; Datasets are kept in one.
	CatalogTypeLogical = "logical"

	// CatalogOperationResourceManage lets the caller create and delete resources in a catalog.
	CatalogOperationResourceManage = "resource_manage"

	// ResourceCategoryDataset is a resource whose data lives in its managed local index.
	ResourceCategoryDataset = "dataset"
	// ResourceCategoryAPI is a resource read through an HTTP API, paged by its paging rule.
	ResourceCategoryAPI = "api"

	ResourceLocalIndexStatusAvailable = "available"
	// ResourceLocalIndexStatusReadOnly means the published index can serve queries while a full rebuild is pending.
	ResourceLocalIndexStatusReadOnly = "readonly"
	// ResourceLocalIndexStatusStale means the published index is incompatible with the current resource configuration.
	ResourceLocalIndexStatusStale = "stale"
	// ResourceLocalIndexStatusUnavailable means the resource has no available managed index.
	ResourceLocalIndexStatusUnavailable = "unavailable"

	FieldFeatureType_Keyword  = "keyword"
	FieldFeatureType_Fulltext = "fulltext"
	FieldFeatureType_Vector   = "vector"
)

// VegaResourceQueryParameterError carries a public Vega validation detail and an
// optional machine-readable kind separately from the error string.
type VegaResourceQueryParameterError struct {
	PublicDetails string
	Kind          DependencyErrorKind
	// ErrorCode is vega-backend's own error code, for logs.
	ErrorCode string
}

func (*VegaResourceQueryParameterError) Error() string {
	return "QueryDatasetData returned HTTP 400"
}

// Property represents a field definition in vega-backend schema.
type Property struct {
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	DisplayName  string            `json:"display_name"`
	OriginalName string            `json:"original_name"`
	Description  string            `json:"description"`
	Features     []PropertyFeature `json:"features,omitempty"`
	// Attributes are the settings of the field's type, such as the precision and scale of a decimal.
	Attributes map[string]any `json:"attributes,omitempty"`
	// Filterable is whether the resource data API accepts a condition on the field itself.
	// vega-backend resolves a missing switch from the field type before returning a resource,
	// so nil only means an older vega-backend that does not send it.
	Filterable *bool `json:"filterable,omitempty"`
}

// PropertyFeature represents a field feature (keyword, fulltext, vector).
type PropertyFeature struct {
	FeatureName string         `json:"name"`
	DisplayName string         `json:"display_name"`
	FeatureType string         `json:"feature_type"`
	Description string         `json:"description"`
	RefProperty string         `json:"ref_property"`
	IsDefault   bool           `json:"is_default"`
	IsNative    bool           `json:"is_native"`
	Config      map[string]any `json:"config"`
}

// CatalogRequest represents create catalog request.
type CatalogRequest struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Tags        []string `json:"tags"`
	Description string   `json:"description"`
	Enabled     bool     `json:"enabled"`
	// Built-in catalogs are visible and operable only by the built-in administrator.
	Builtin bool `json:"built_in"`
}

// Catalog represents a Catalog entity.
type Catalog struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Tags          []string `json:"tags"`
	Description   string   `json:"description"`
	Type          string   `json:"type"`
	Enabled       bool     `json:"enabled"`
	Builtin       bool     `json:"built_in"`
	ConnectorType string   `json:"connector_type"`
	// Operations are what the caller may do with the catalog.
	Operations []string `json:"operations"`
}

// VegaResource represents a Resource entity in vega-backend.
type VegaResource struct {
	ID               string                   `json:"id"`
	CatalogID        string                   `json:"catalog_id"`
	Name             string                   `json:"name"`
	Tags             []string                 `json:"tags"`
	Description      string                   `json:"description"`
	Category         string                   `json:"category"`
	Builtin          bool                     `json:"built_in"`
	SchemaDefinition []*Property              `json:"schema_definition,omitempty"`
	IndexConfig      *VegaResourceIndexConfig `json:"index_config,omitzero"`
	// LocalIndexName names the managed index behind the resource. An empty value means there is
	// none: the dataset row exists but accepts no writes.
	LocalIndexName string `json:"index_name,omitempty"`
	// LocalIndexStatus is the source of truth for whether the managed local index can serve index capabilities.
	LocalIndexStatus string `json:"local_status"`
	// RowCount is the most recently collected exact count, or a live dataset count.
	// A missing timestamp must not be treated as a fresh measurement.
	RowCount     *int64 `json:"row_count,omitempty"`
	RowCountTime *int64 `json:"row_count_time,omitempty"`
	// APIDefinition is how an API resource is called; only its paging rule is read here.
	APIDefinition *VegaAPIDefinition `json:"api_definition,omitempty"`
	// Operations are what the account that read the resource may do with it.
	Operations []string `json:"operations,omitempty"`
}

// VegaAPIDefinition is the part of an API resource's definition a reader needs.
type VegaAPIDefinition struct {
	// PagingRule is nil for an API that takes no page size and answers everything at once.
	PagingRule *VegaAPIPagingRule `json:"paging_rule,omitempty"`
}

// VegaAPIPagingRule is how an API resource pages: vega-backend refuses a page larger
// than MaxLimit, and a cursor read with no limit pages by DefaultLimit.
type VegaAPIPagingRule struct {
	Mode         string `json:"mode"`
	DefaultLimit int64  `json:"default_limit"`
	MaxLimit     int64  `json:"max_limit"`
}

// VegaResourceIndexConfig mirrors vega-backend's resource-level index configuration.
type VegaResourceIndexConfig struct {
	BuildKeyFields          []string `json:"build_key_fields,omitempty"`
	DefaultFulltextAnalyzer string   `json:"default_fulltext_analyzer,omitempty"`
	DefaultEmbeddingModel   string   `json:"default_embedding_model,omitempty"`
}

// CatalogsListResponse represents catalogs list response.
type CatalogsListResponse struct {
	Data   []*Catalog `json:"data"`
	Total  int        `json:"total"`
	Offset int        `json:"offset"`
	Limit  int        `json:"limit"`
}

// ResourcesListResponse represents resources list response.
type ResourcesListResponse struct {
	Data   []*VegaResource `json:"data"`
	Total  int             `json:"total"`
	Offset int             `json:"offset"`
	Limit  int             `json:"limit"`
}

// Where Vega read the page of a resource data query from.
const (
	VEGA_QUERY_SOURCE_SOURCE      = "source"
	VEGA_QUERY_SOURCE_LOCAL_INDEX = "local_index"
)

// DatasetQueryResponse is a page of a Vega resource data query.
type DatasetQueryResponse struct {
	IsApproximate *bool                     `json:"is_approximate"`
	QuerySource   string                    `json:"query_source"`
	Entries       []map[string]any          `json:"entries"`
	TotalCount    *int64                    `json:"total_count,omitempty"`
	SearchAfter   []any                     `json:"search_after"`
	Paging        *ResourceDataPagingResult `json:"paging,omitzero"`
	IsSorted      bool                      `json:"is_sorted"`
	Warnings      []string                  `json:"warnings,omitempty"`
}

// ResourceDataPagingMode is Vega's paging mode of a resource data query.
type ResourceDataPagingMode string

const (
	ResourceDataPagingModeSingle ResourceDataPagingMode = "single"
	ResourceDataPagingModeCursor ResourceDataPagingMode = "cursor"
)

type ResourceDataPagingRequest struct {
	Mode         ResourceDataPagingMode `json:"mode,omitempty"`
	Offset       int                    `json:"offset,omitzero"`
	Limit        int                    `json:"limit,omitzero"`
	KeepAliveSec int                    `json:"keep_alive_sec,omitzero"`
	Cursor       string                 `json:"cursor,omitempty"`
}

type ResourceDataPagingResult struct {
	NextCursor   *string `json:"next_cursor"`
	ExpiresAtSec *int64  `json:"expires_at_sec"`
}

// ResourceDataQueryParams is the body of a Vega resource data query. The
// aggregate fields follow Vega's resource data analytics contract.
type ResourceDataQueryParams struct {
	FilterCondition map[string]any            `json:"filter_condition,omitempty"`
	SearchAfter     []any                     `json:"search_after,omitempty"`
	Paging          ResourceDataPagingRequest `json:"paging"`
	NeedTotal       bool                      `json:"need_total,omitzero"`
	Sort            []*SortParams             `json:"sort,omitempty"`
	OutputFields    []string                  `json:"output_fields,omitempty"`
	// IgnoreLocalIndex reads a table resource from its data source even when
	// vega-backend holds a local index of it.
	IgnoreLocalIndex *bool `json:"ignore_local_index,omitempty"`

	Aggregation map[string]any   `json:"aggregation,omitempty"`
	GroupBy     []map[string]any `json:"group_by,omitempty"`
	Having      map[string]any   `json:"having,omitempty"`
}
