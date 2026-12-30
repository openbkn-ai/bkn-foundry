// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/audit"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

type contextKey string // Private context key type.

const (
	CONTENT_TYPE_NAME = "Content-Type"
	CONTENT_TYPE_JSON = "application/json"

	HTTP_HEADER_METHOD_OVERRIDE    = "x-http-method-override"
	HTTP_HEADER_ACCOUNT_ID         = "x-account-id"
	HTTP_HEADER_ACCOUNT_TYPE       = "x-account-type"
	HTTP_HEADER_PROXY_ACCOUNT_ID   = "x-proxy-account-id"
	HTTP_HEADER_PROXY_ACCOUNT_TYPE = "x-proxy-account-type"
	// HTTP_HEADER_EXECUTION_ID is the action execution a cluster caller works for.
	HTTP_HEADER_EXECUTION_ID = "x-bkn-execution-id"

	ACCOUNT_INFO_KEY contextKey = "x-account-info" // Avoid using a raw string directly.

	// CONFIRM_CLEAR_DECLARATIONS_KEY marks a request that confirmed, with the query parameter
	// QueryParam_ConfirmClearDeclarations, that an overwrite may clear stored property
	// declarations.
	CONFIRM_CLEAR_DECLARATIONS_KEY contextKey = "x-confirm-clear-declarations"

	// CLEARED_DECLARATIONS_COLLECTOR_KEY carries a ClearedDeclarationCollector.
	CLEARED_DECLARATIONS_COLLECTOR_KEY contextKey = "x-cleared-declarations-collector"

	// RESOURCE_NAME_MAX_LENGTH is the maximum number of Unicode characters in a BKN resource name.
	RESOURCE_NAME_MAX_LENGTH = 128
	// PROPERTY_DISPLAY_NAME_MAX_LENGTH is the maximum number of Unicode characters in a property display name.
	PROPERTY_DISPLAY_NAME_MAX_LENGTH = 128
	// OBJECT_NAME_MAX_LENGTH remains the limit for tags.
	OBJECT_NAME_MAX_LENGTH = 40
	DEFAULT_NAME_PATTERN   = ""
	DEFAULT_OFFEST         = "0"
	DEFAULT_LIMIT          = "10" // LIMIT=-1 disables pagination.
	DEFAULT_SORT           = "update_time"
	DEFAULT_DIRECTION      = "desc"
	DESC_DIRECTION         = "desc"
	ASC_DIRECTION          = "asc"
	MIN_OFFSET             = 0
	MIN_LIMIT              = 1
	MAX_LIMIT              = 1000
	NO_LIMIT               = "-1"
	DEFAULT_SIMPLE_INFO    = "false"
	COMMENT_MAX_LENGTH     = 1000
	NAME_INVALID_CHARACTER = "/:?\\\"<>|：？‘’“”！《》,#[]{}%&*$^!=.'"

	TAGS_MAX_NUMBER = 5

	DEFAULT_FORCE    = "false"
	DEFAULT_GROUP_ID = ""

	DEFAULT_INCLUDE_DETAIL = "false"
	DEFAULT_FORCE_DELETE   = "false"

	QueryParam_ImportMode  = "import_mode"
	QueryParam_Mode        = "mode"
	QueryParam_StrictMode  = "strict_mode"
	QueryParam_DetailLevel = "detail_level"

	// detail_level values: summary returns only the skeleton and property names, omitting field
	// mappings, query operators, logical-property data sources and parameters, relation mappings,
	// and de-duplicated concept_groups nesting. full, the default, returns all fields.
	// Retrieve complete field mappings from the object-types/:ids and relation-types/:ids endpoints.
	DetailLevel_Summary = "summary"
	DetailLevel_Full    = "full"

	// Object import modes.
	ImportMode_Normal    = "normal"
	ImportMode_Ignore    = "ignore"
	ImportMode_Overwrite = "overwrite"
	// ImportMode_Replace is overwrite that also deletes what the package leaves out, capability
	// bindings included. Only BKN package uploads accept it.
	ImportMode_Replace = "replace"

	Mode_Export = "export"

	// Data source types.
	DATA_SOURCE_TYPE_RESOURCE = "resource"

	// Object ID validation.
	RESOURCE_ID_MAX_LENGTH     = 128
	RegexPattern_Builtin_ID    = "^[a-z0-9_][a-z0-9_-]{0,127}$"
	RegexPattern_NonBuiltin_ID = "^[a-z0-9][a-z0-9_-]{0,127}$"

	// Property name constraints.
	RegexPattern_Property_Name = "^[a-zA-Z0-9][a-zA-Z0-9_-]{0,39}$"

	// Ungrouped labels.
	UNGROUPED_ZH_CN = "未分组"
	UNGROUPED_EN_US = "Ungrouped"

	// Parameter sources.
	VALUE_FROM_INPUT    = "input"
	VALUE_FROM_PROPERTY = "property"
	VALUE_FROM_CONST    = "const"
	VALUE_FROM_PARAM    = "param" // RiskFunction parameter value comes from a RiskType parameter named by ParamDef.name.

	// Maximum page size when concept search does not specify limit.
	ConceptQueryLimit = 10000

	// Sort by _score.
	OPENSEARCH_SCORE_FIELD = "_score"

	// Object ID stored while building the object index.
	OBJECT_ID = "__id"

	// Whether to include statistics.
	DEFAULT_INCLUDE_STATISTICS = "false"

	// Number of object type IDs sent per batch when retrieving a total count.
	GET_TOTAL_CONCEPTID_BATCH_SIZE = 900

	// Default number of results for concept search.
	DEFAULT_CONCEPT_SEARCH_LIMIT = 10

	// Concept ID field name.
	CONCEPT_ID_FIELD = "id"
)

const (
	MAIN_BRANCH = "main"

	// Module types.
	MODULE_TYPE_KN          = "knowledge_network"
	MODULE_TYPE_OBJECT_TYPE = "object_type"
	// MODULE_TYPE_DATA_PROPERTY marks the concept index document of one data property of an
	// object type; see object_type.WritePropertyIndex.
	MODULE_TYPE_DATA_PROPERTY          = "data_property"
	MODULE_TYPE_RELATION_TYPE          = "relation_type"
	MODULE_TYPE_ACTION_TYPE            = "action_type"
	MODULE_TYPE_CONCEPT_GROUP          = "concept_group"
	MODULE_TYPE_CONCEPT_GROUP_RELATION = "concept_group_relation"
	MODULE_TYPE_ACTION_SCHEDULE        = "action_schedule"
	MODULE_TYPE_RISK_TYPE              = "risk_type"
	MODULE_TYPE_VALUE_TYPE             = "value_type"
	MODULE_TYPE_METRIC                 = "metric"
)

const (
	// Concept index name.
	KN_CONCEPT_INDEX_NAME = "adp-kn_concept"

	// moduleType + id + branch
	KN_CONCEPT_DOCID_TEMPLATE = "%s-%s-%s-%s"
)

// Pagination query parameters.
type PaginationQueryParameters struct {
	Offset    int
	Limit     int
	Sort      string
	Direction string
}

func GenerateKNAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_KN,
		ID:   id,
		Name: name,
	}
}

func GenerateObjectTypeAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_OBJECT_TYPE,
		ID:   id,
		Name: name,
	}
}

func GenerateRelationTypeAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_RELATION_TYPE,
		ID:   id,
		Name: name,
	}
}

func GenerateActionTypeAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_ACTION_TYPE,
		ID:   id,
		Name: name,
	}
}

func GenerateConceptGroupAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_CONCEPT_GROUP,
		ID:   id,
		Name: name,
	}
}

func GenerateConceptGroupRelationAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_CONCEPT_GROUP_RELATION,
		ID:   id,
		Name: name,
	}
}

func GenerateRiskTypeAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_RISK_TYPE,
		ID:   id,
		Name: name,
	}
}

func GenerateMetricAuditObject(id string, name string) audit.AuditObject {
	return audit.AuditObject{
		Type: MODULE_TYPE_METRIC,
		ID:   id,
		Name: name,
	}
}

type ResourceInfo struct {
	Type       string `json:"type" mapstructure:"type"`
	ID         string `json:"id" mapstructure:"id"`
	Name       string `json:"name" mapstructure:"name"`
	BoxID      string `json:"box_id,omitempty" mapstructure:"box_id"`
	ToolID     string `json:"tool_id,omitempty" mapstructure:"tool_id"`
	ResultPath string `json:"result_path,omitempty" mapstructure:"result_path"`
	// Statement is the read-only Cypher statement of a logic property whose type is cypher.
	Statement string `json:"statement,omitempty" mapstructure:"statement"`
	// CatalogID asks the save of an object type to make a Dataset named Name in this catalog and to
	// bind the object type to it. It is read from requests only and never stored.
	CatalogID string `json:"catalog_id,omitempty" mapstructure:"-"`
	// NewDataset says that ID is a Dataset made for this save. It is neither read nor stored.
	NewDataset bool `json:"-" mapstructure:"-"`
}

// Concept index ID format: kn_id + module_type + id + branch.
func GenerateConceptDocuemtnID(knID string, moduleType string, id string, branch string) string {
	return fmt.Sprintf(KN_CONCEPT_DOCID_TEMPLATE, knID, moduleType, id, branch)
}

type CommonInfo struct {
	Tags    []string `json:"tags" mapstructure:"tags"`
	Comment string   `json:"comment" mapstructure:"comment"`
	Icon    string   `json:"icon" mapstructure:"icon"`
	Color   string   `json:"color" mapstructure:"color"`

	BKNRawContent string `json:"-" mapstructure:"-"`
}

type AccountInfo struct {
	ID   string `json:"id" mapstructure:"id"`
	Type string `json:"type" mapstructure:"type"`
	Name string `json:"name" mapstructure:"name"`
}

type proxyAccountKey struct{}

// WithProxyAccount attaches an account resolved for the current delegated operation.
// The original caller remains in ACCOUNT_INFO_KEY.
func WithProxyAccount(ctx context.Context, proxy AccountInfo) context.Context {
	return context.WithValue(ctx, proxyAccountKey{}, proxy)
}

// ProxyAccountFromContext returns the proxy account attached to this operation.
func ProxyAccountFromContext(ctx context.Context) (AccountInfo, bool) {
	proxy, ok := ctx.Value(proxyAccountKey{}).(AccountInfo)
	return proxy, ok
}

// WithConceptDatasetProxy attaches the system proxy for BKN concept index operations.
func WithConceptDatasetProxy(ctx context.Context) context.Context {
	return WithProxyAccount(ctx, AccountInfo{ID: ADMIN_ACCOUNT_ID, Type: ADMIN_ACCOUNT_TYPE})
}

type ID struct {
	ID string `json:"id" mapstructure:"id"`
}

const (
	BKN_CATALOG_ID   = "adp_bkn_catalog"
	BKN_CATALOG_NAME = "adp_bkn_catalog"
	BKN_DATASET_ID   = "adp_bkn_concept_dataset"
	BKN_DATASET_NAME = "adp_bkn_concept_dataset"

	FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE           = "ignore_above"
	FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE     = 1024
	FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_MAX_VALUE = 8191
)

var (
	BKN_CONCEPT_DATASET = &VegaResource{
		ID:          BKN_DATASET_ID,
		CatalogID:   BKN_CATALOG_ID,
		Name:        BKN_DATASET_NAME,
		Category:    "dataset",
		Builtin:     true,
		Description: "BKN的概念存储数据集",
		Tags:        []string{"BKN", "概念索引", "concept"},
		// Vega requires this non-null resource-level configuration. Keep an
		// explicit empty object so the internal create request includes it.
		IndexConfig: &VegaResourceIndexConfig{},
		// Status:           "active",
		// SchemaDefinition: GetBKNConceptSchemaDefinition(vectorDim),
	}
)

// GetBKNConceptSchemaDefinition returns the schema definition for BKN concept dataset
// vectorDim: the dimension of vector field, typically from small model embedding dimension
func GetBKNConceptSchemaDefinition(vectorDim int, defaultSmallModelEnabled bool) []*Property {
	if vectorDim <= 0 {
		vectorDim = 768 // default dimension
	}

	datasetProp := []*Property{
		// Common fields
		{
			Name:         "module_type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "module_type",
			OriginalName: "module_type",
			Description:  "bkn中的概念模块类型：knowledge_network、object_type、relation_type、action_type、concept_group、risk_type",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_module_type",
					DisplayName: "keyword_module_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN概念模块类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "id",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "id",
			OriginalName: "id",
			Description:  "BKN中概念的唯一标识符",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_id",
					DisplayName: "keyword_id",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN概念ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "name",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "name",
			OriginalName: "name",
			Description:  "BKN中概念的名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_name",
					DisplayName: "keyword_name",
					FeatureType: "keyword",
					Description: "BKN中概念名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_name",
					DisplayName: "fulltext_name",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN中概念名称的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "tags",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "tags",
			OriginalName: "tags",
			Description:  "BKN中概念的标签列表",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_tags",
					DisplayName: "keyword_tags",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN概念标签的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "comment",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "comment",
			OriginalName: "comment",
			Description:  "BKN中概念的注释说明",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_comment",
					DisplayName: "keyword_comment",
					FeatureType: "keyword",
					Description: "BKN中概念注释的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_comment",
					DisplayName: "fulltext_comment",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN概念注释的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "detail",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "detail",
			OriginalName: "detail",
			Description:  "BKN中概念的详细信息描述",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_detail",
					DisplayName: "keyword_detail",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN概念详情的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_detail",
					DisplayName: "fulltext_detail",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN概念详情的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "kn_id",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "kn_id",
			OriginalName: "kn_id",
			Description:  "BKN中概念所属的知识网络ID",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_kn_id",
					DisplayName: "keyword_kn_id",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN知识网络ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "branch",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "branch",
			OriginalName: "branch",
			Description:  "BKN中概念所属的分支名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_branch",
					DisplayName: "keyword_branch",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN分支名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         CONCEPT_FIELD_LIFECYCLE_STATUS,
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  CONCEPT_FIELD_LIFECYCLE_STATUS,
			OriginalName: CONCEPT_FIELD_LIFECYCLE_STATUS,
			Description:  "Lifecycle status of an object type, relation type or action type; set only for deprecated concepts",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_lifecycle_status",
					DisplayName: "keyword_lifecycle_status",
					FeatureType: FieldFeatureType_Keyword,
					Description: "Keyword feature of the lifecycle status",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "creator",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "creator",
			OriginalName: "creator",
			Description:  "BKN中概念的创建者信息",
		},
		{
			Name:         "create_time",
			Type:         data_type.DATATYPE_DATETIME,
			DisplayName:  "create_time",
			OriginalName: "create_time",
			Description:  "BKN中概念的创建时间（毫秒时间戳）",
		},
		{
			Name:         "updater",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "updater",
			OriginalName: "updater",
			Description:  "BKN中概念的更新者信息",
		},
		{
			Name:         "update_time",
			Type:         data_type.DATATYPE_DATETIME,
			DisplayName:  "update_time",
			OriginalName: "update_time",
			Description:  "BKN中概念的更新时间（毫秒时间戳）",
		},
		// Object type specific fields
		{
			Name:         "data_source",
			Type:         data_type.DATATYPE_JSON, // Materialized as an object type in OpenSearch.
			DisplayName:  "data_source",
			OriginalName: "data_source",
			Description:  "BKN对象类概念的数据源配置信息",
		},
		{
			Name:         "data_properties.name",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "data_properties.name",
			OriginalName: "data_properties.name",
			Description:  "BKN对象类概念的数据属性名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_data_properties_name",
					DisplayName: "keyword_data_properties_name",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的数据属性名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_data_properties_name",
					DisplayName: "fulltext_data_properties_name",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的数据属性名称的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "data_properties.display_name",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "data_properties.display_name",
			OriginalName: "data_properties.display_name",
			Description:  "BKN对象类概念的数据属性显示名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_data_properties_display_name",
					DisplayName: "keyword_data_properties_display_name",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的数据属性显示名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_data_properties_display_name",
					DisplayName: "fulltext_data_properties_display_name",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的数据属性显示名称的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "data_properties.type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "data_properties.type",
			OriginalName: "data_properties.type",
			Description:  "BKN对象类概念的数据属性类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_data_properties_type",
					DisplayName: "keyword_data_properties_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的数据属性类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "data_properties.comment",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "data_properties.comment",
			OriginalName: "data_properties.comment",
			Description:  "BKN对象类概念的数据属性注释",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_data_properties_comment",
					DisplayName: "keyword_data_properties_comment",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的数据属性注释的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_data_properties_comment",
					DisplayName: "fulltext_data_properties_comment",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的数据属性注释的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "data_properties.mapped_field",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "data_properties.mapped_field",
			OriginalName: "data_properties.mapped_field",
			Description:  "BKN对象类概念的数据属性映射字段",
		},
		{
			Name:         "logic_properties.name",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "logic_properties.name",
			OriginalName: "logic_properties.name",
			Description:  "BKN对象类概念的逻辑属性名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_logic_properties_name",
					DisplayName: "keyword_logic_properties_name",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的逻辑属性名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_logic_properties_name",
					DisplayName: "fulltext_logic_properties_name",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的逻辑属性名称的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "logic_properties.display_name",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "logic_properties.display_name",
			OriginalName: "logic_properties.display_name",
			Description:  "BKN对象类概念的逻辑属性显示名称",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_logic_properties_display_name",
					DisplayName: "keyword_logic_properties_display_name",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的逻辑属性显示名称的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_logic_properties_display_name",
					DisplayName: "fulltext_logic_properties_display_name",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的逻辑属性显示名称的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "logic_properties.type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "logic_properties.type",
			OriginalName: "logic_properties.type",
			Description:  "BKN对象类概念的逻辑属性类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_logic_properties_type",
					DisplayName: "keyword_logic_properties_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的逻辑属性类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "logic_properties.comment",
			Type:         data_type.DATATYPE_TEXT,
			DisplayName:  "logic_properties.comment",
			OriginalName: "logic_properties.comment",
			Description:  "BKN对象类概念的逻辑属性注释",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_logic_properties_comment",
					DisplayName: "keyword_logic_properties_comment",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的逻辑属性注释的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
				{
					FeatureName: "fulltext_logic_properties_comment",
					DisplayName: "fulltext_logic_properties_comment",
					FeatureType: FieldFeatureType_Fulltext,
					Description: "BKN对象类概念的逻辑属性注释的全文检索特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{"analyzer": "standard"},
				},
			},
		},
		{
			Name:         "logic_properties.data_source",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "logic_properties.data_source",
			OriginalName: "logic_properties.data_source",
			Description:  "BKN对象类概念的逻辑属性数据源",
		},
		{
			Name:         "logic_properties.parameters", // Serialize logical-property parameters as a JSON string instead of expanding the struct.
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "logic_properties.parameters",
			OriginalName: "logic_properties.parameters",
			Description:  "BKN对象类概念的逻辑属性参数",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_logic_properties_parameters",
					DisplayName: "keyword_logic_properties_parameters",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类概念的逻辑属性参数的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_MAX_VALUE},
				},
			},
		},
		{
			Name:         "primary_keys",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "primary_keys",
			OriginalName: "primary_keys",
			Description:  "BKN对象类概念的主键字段列表",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_primary_keys",
					DisplayName: "keyword_primary_keys",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN主键字段的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "display_key",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "display_key",
			OriginalName: "display_key",
			Description:  "BKN对象类概念的显示键字段",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_display_key",
					DisplayName: "keyword_display_key",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN显示键字段的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		// Relation type specific fields
		{
			Name:         "source_object_type_id",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "source_object_type_id",
			OriginalName: "source_object_type_id",
			Description:  "BKN关系类概念的源对象类型ID",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_source_object_type_id",
					DisplayName: "keyword_source_object_type_id",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN源对象类型ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "target_object_type_id",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "target_object_type_id",
			OriginalName: "target_object_type_id",
			Description:  "BKN关系类概念的目标对象类型ID",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_target_object_type_id",
					DisplayName: "keyword_target_object_type_id",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN目标对象类型ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "type",
			OriginalName: "type",
			Description:  "BKN关系类概念的关系类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_type",
					DisplayName: "keyword_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN关系类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "mapping_rules",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "mapping_rules",
			OriginalName: "mapping_rules",
			Description:  "BKN关系类概念的映射规则配置",
			Features:     []PropertyFeature{},
		},
		// Action type specific fields
		{
			Name:         "action_type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "action_type",
			OriginalName: "action_type",
			Description:  "BKN行动类概念的行动类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_action_type",
					DisplayName: "keyword_action_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN行动类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "action_intent",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "action_intent",
			OriginalName: "action_intent",
			Description:  "BKN行动类概念的行动意图",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_action_intent",
					DisplayName: "keyword_action_intent",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN行动意图的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "object_type_id",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "object_type_id",
			OriginalName: "object_type_id",
			Description:  "BKN行动类概念关联的对象类型ID",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_object_type_id",
					DisplayName: "keyword_object_type_id",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN对象类型ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "condition",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "condition",
			OriginalName: "condition",
			Description:  "BKN行动类概念的触发条件配置",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_condition",
					DisplayName: "keyword_condition",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN行动类概念触发条件配置的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_MAX_VALUE},
				},
			},
		},
		{
			Name:         "affect",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "affect",
			OriginalName: "affect",
			Description:  "BKN行动类概念的影响范围配置",
			Features:     []PropertyFeature{},
		},
		{
			Name:         "impact_contracts",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "impact_contracts",
			OriginalName: "impact_contracts",
			Description:  "BKN行动类概念的影响契约配置",
			Features:     []PropertyFeature{},
		},
		{
			Name:         "action_source",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "action_source",
			OriginalName: "action_source",
			Description:  "BKN行动类概念的行动来源配置",
			Features:     []PropertyFeature{},
		},
		{
			Name:         "parameters", // Serialize action-type parameters as a JSON string instead of expanding the struct.
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "parameters",
			OriginalName: "parameters",
			Description:  "BKN行动类概念的参数",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_parameters",
					DisplayName: "keyword_parameters",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN行动类概念的参数的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_MAX_VALUE},
				},
			},
		},
		{
			Name:         "schedule",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "schedule",
			OriginalName: "schedule",
			Description:  "BKN行动类概念的调度配置",
			Features:     []PropertyFeature{},
		},
		// Metric specific fields
		{
			Name:         "unit_type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "unit_type",
			OriginalName: "unit_type",
			Description:  "BKN指标的单位类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_unit_type",
					DisplayName: "keyword_unit_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN指标的单位类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "unit",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "unit",
			OriginalName: "unit",
			Description:  "BKN指标的单位",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_unit",
					DisplayName: "keyword_unit",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN指标的单位的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "metric_type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "metric_type",
			OriginalName: "metric_type",
			Description:  "BKN指标的类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_metric_type",
					DisplayName: "keyword_metric_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN指标的类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "scope_type",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "scope_type",
			OriginalName: "scope_type",
			Description:  "BKN指标的统计主体类型",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_scope_type",
					DisplayName: "keyword_scope_type",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN指标的统计主体类型的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "scope_ref",
			Type:         data_type.DATATYPE_STRING,
			DisplayName:  "scope_ref",
			OriginalName: "scope_ref",
			Description:  "BKN指标的统计主体ID",
			Features: []PropertyFeature{
				{
					FeatureName: "keyword_scope_ref",
					DisplayName: "keyword_scope_ref",
					FeatureType: FieldFeatureType_Keyword,
					Description: "BKN指标的统计主体ID的关键词特征",
					IsDefault:   true,
					IsNative:    false,
					Config:      map[string]any{FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE: FIELD_KEYWORD_PROPERTY_IGNORE_ABOVE_VALUE},
				},
			},
		},
		{
			Name:         "time_dimension",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "time_dimension",
			OriginalName: "time_dimension",
			Description:  "BKN指标的时间维度",
			Features:     []PropertyFeature{},
		},
		{
			Name:         "calculation_formula",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "calculation_formula",
			OriginalName: "calculation_formula",
			Description:  "BKN指标的计算公式",
			Features:     []PropertyFeature{},
		},
		{
			Name:         "analysis_dimensions",
			Type:         data_type.DATATYPE_JSON,
			DisplayName:  "analysis_dimensions",
			OriginalName: "analysis_dimensions",
			Description:  "BKN指标的分析维度",
			Features:     []PropertyFeature{},
		},
	}

	// If default small model is enabled, add vector field
	if defaultSmallModelEnabled {
		datasetProp = append(datasetProp, &Property{
			Name:         "_vector",
			Type:         data_type.DATATYPE_VECTOR,
			DisplayName:  "_vector",
			OriginalName: "_vector",
			Description:  "基于BKN概念的名称、标签、描述、详情信息生成的向量",
			Features: []PropertyFeature{
				{
					FeatureName: "vector_module_type",
					DisplayName: "vector_module_type",
					FeatureType: FieldFeatureType_Vector,
					Description: "向量特征",
					IsDefault:   true,
					IsNative:    false,
					Config: map[string]any{
						"dimension": vectorDim,
					},
				},
			},
		})
	}

	return datasetProp
}

// QueryParam_ConfirmClearDeclarations=true lets an overwrite clear stored property declarations.
const QueryParam_ConfirmClearDeclarations = "confirm_clear_declarations"

// WithClearDeclarationsConfirmed marks ctx as confirming that an overwrite may clear stored property
// declarations.
func WithClearDeclarationsConfirmed(ctx context.Context) context.Context {
	return context.WithValue(ctx, CONFIRM_CLEAR_DECLARATIONS_KEY, true)
}

// ClearDeclarationsConfirmed reports whether ctx confirms that an overwrite may clear stored
// property declarations.
func ClearDeclarationsConfirmed(ctx context.Context) bool {
	confirmed, _ := ctx.Value(CONFIRM_CLEAR_DECLARATIONS_KEY).(bool)
	return confirmed
}

// ClearedDeclarationCollector gathers the declarations an overwrite of several kinds of definition
// would clear, so that the refusal lists them all at once instead of the first kind's alone.
type ClearedDeclarationCollector struct {
	mu      sync.Mutex
	cleared []ClearedDeclaration
}

// WithClearedDeclarationCollector makes the overwrite checks under ctx record what they would clear
// in the returned collector instead of refusing at the first definition kind that has any. Its
// owner refuses once every kind is checked.
func WithClearedDeclarationCollector(ctx context.Context) (context.Context, *ClearedDeclarationCollector) {
	collector := &ClearedDeclarationCollector{}
	return context.WithValue(ctx, CLEARED_DECLARATIONS_COLLECTOR_KEY, collector), collector
}

// CollectClearedDeclarations records cleared in the collector of ctx and reports whether there is
// one; without it the caller refuses on its own.
func CollectClearedDeclarations(ctx context.Context, cleared []ClearedDeclaration) bool {
	collector, ok := ctx.Value(CLEARED_DECLARATIONS_COLLECTOR_KEY).(*ClearedDeclarationCollector)
	if !ok {
		return false
	}
	collector.mu.Lock()
	defer collector.mu.Unlock()
	collector.cleared = append(collector.cleared, cleared...)
	return true
}

// Cleared lists what was collected: object types first, then relation types, then action types.
func (c *ClearedDeclarationCollector) Cleared() []ClearedDeclaration {
	c.mu.Lock()
	defer c.mu.Unlock()
	cleared := slices.Clone(c.cleared)
	rank := func(d ClearedDeclaration) int {
		switch {
		case d.ObjectTypeID != "":
			return 0
		case d.RelationTypeID != "":
			return 1
		}
		return 2
	}
	slices.SortStableFunc(cleared, func(a, b ClearedDeclaration) int { return rank(a) - rank(b) })
	return cleared
}
