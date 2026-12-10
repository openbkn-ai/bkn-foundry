// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

const (
	LogicalType_Derived   = "derived"
	LogicalType_Composite = "composite"
	LogicalType_Query     = "query"

	//Configuration items of features
	PropertyFeatureType_Keyword  = "keyword"
	PropertyFeatureType_Fulltext = "fulltext"
	PropertyFeatureType_Vector   = "vector"

	LogicalViewDefinitionNodeType_Resource = "resource"
	LogicalViewDefinitionNodeType_Join     = "join"
	LogicalViewDefinitionNodeType_Union    = "union"
	LogicalViewDefinitionNodeType_Sql      = "sql"
	LogicalViewDefinitionNodeType_Output   = "output"

	// The type of join
	JoinType_Inner = "inner"
	JoinType_Left  = "left"
	JoinType_Right = "right"
	// JoinType_FullOuter = "full outer"

	// The type of union
	UnionType_All      = "all"
	UnionType_Distinct = "distinct"

	// MaxRecursionDepth is the maximum nested depth of the logical view to prevent stack overflow caused by circular references
	MaxRecursionDepth = 10
)

var (
	LogicalViewDefinitionNodeTypeMap = map[string]struct{}{
		LogicalViewDefinitionNodeType_Resource: {},
		LogicalViewDefinitionNodeType_Join:     {},
		LogicalViewDefinitionNodeType_Union:    {},
		LogicalViewDefinitionNodeType_Sql:      {},
		LogicalViewDefinitionNodeType_Output:   {},
	}

	JoinTypeMap = map[string]struct{}{
		JoinType_Inner: {},
		JoinType_Left:  {},
		JoinType_Right: {},
	}

	UnionTypeMap = map[string]struct{}{
		UnionType_All:      {},
		UnionType_Distinct: {},
	}

	PropertyFeatureTypeMap = map[string]struct{}{
		PropertyFeatureType_Keyword:  {},
		PropertyFeatureType_Fulltext: {},
		PropertyFeatureType_Vector:   {},
	}
)

type LogicalView struct {
	Resource
	IsSingleSource bool                 `json:"is_single_source,omitempty" mapstructure:"-"`
	RefResources   map[string]*Resource `json:"ref_resources,omitempty" mapstructure:"-"`
}

// DerivedLogicalViewDefinition binds a view to one source and an optional fixed filter.
type DerivedLogicalViewDefinition struct {
	SourceResourceID string `json:"source_resource_id"`
	FilterCondition  any    `json:"filter_condition,omitempty"`
}

func (d *DerivedLogicalViewDefinition) UnmarshalJSON(data []byte) error {
	type definition DerivedLogicalViewDefinition
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	var parsed definition
	if err := jsoncodec.UnmarshalDecode(decoder, &parsed); err != nil {
		return err
	}
	*d = DerivedLogicalViewDefinition(parsed)
	return nil
}

// DecodeDerivedLogicalViewDefinition validates and decodes the derived shape carried by Resource.
func DecodeDerivedLogicalViewDefinition(raw any) (*DerivedLogicalViewDefinition, error) {
	if raw == nil {
		return nil, fmt.Errorf("logical_view_definition is required")
	}
	encoded, err := jsoncodec.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var definition DerivedLogicalViewDefinition
	if err := jsoncodec.Unmarshal(encoded, &definition); err != nil {
		return nil, err
	}
	if strings.TrimSpace(definition.SourceResourceID) == "" {
		return nil, fmt.Errorf("source_resource_id is required")
	}
	return &definition, nil
}

// QueryLogicalViewDefinition stores the author's query in its original format.
type QueryLogicalViewDefinition struct {
	QueryFormat       QueryFormat `json:"query_format"`
	Query             any         `json:"query"`
	SourceResourceIDs []string    `json:"source_resource_ids,omitempty"`
}

// DecodeQueryLogicalViewDefinition 解码已保存的定义及其直接依赖。查询内容由对应格式的实现校验。
func DecodeQueryLogicalViewDefinition(raw any) (*QueryLogicalViewDefinition, error) {
	if definition, ok := raw.(*QueryLogicalViewDefinition); ok && definition != nil {
		return validateQueryLogicalViewDefinition(definition)
	}
	encoded, err := jsoncodec.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var definition QueryLogicalViewDefinition
	if err := jsoncodec.Unmarshal(encoded, &definition); err != nil {
		return nil, err
	}
	return validateQueryLogicalViewDefinition(&definition)
}

// DecodeQueryLogicalViewDraft 只解码作者可编辑的字段，直接依赖由服务端生成。
func DecodeQueryLogicalViewDraft(raw any) (*QueryLogicalViewDefinition, error) {
	encoded, err := jsoncodec.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var draft struct {
		QueryFormat QueryFormat `json:"query_format"`
		Query       any         `json:"query"`
	}
	if err := jsoncodec.Unmarshal(encoded, &draft); err != nil {
		return nil, err
	}
	return validateQueryLogicalViewDefinition(&QueryLogicalViewDefinition{
		QueryFormat: draft.QueryFormat,
		Query:       draft.Query,
	})
}

func validateQueryLogicalViewDefinition(definition *QueryLogicalViewDefinition) (*QueryLogicalViewDefinition, error) {
	if strings.TrimSpace(string(definition.QueryFormat)) == "" {
		return nil, fmt.Errorf("query_format is required")
	}
	if definition.Query == nil {
		return nil, fmt.Errorf("query is required")
	}
	return definition, nil
}

// LegacyLogicalViewDefinitionNodes isolates the inactive node model from the Resource JSON field.
func LegacyLogicalViewDefinitionNodes(raw any) []*LogicalViewDefinitionNode {
	if nodes, ok := raw.([]*LogicalViewDefinitionNode); ok {
		return nodes
	}
	return nil
}

// LogicalViewDefinitionNode represents the nodes in the graph
type LogicalViewDefinitionNode struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Type         string          `json:"type"`
	Inputs       []string        `json:"inputs"`
	Config       map[string]any  `json:"config"`
	OutputFields []*ViewProperty `json:"output_fields"`
}

// Node configuration with the node type of resource
type ResourceNodeCfg struct {
	ResourceID string         `json:"resource_id" mapstructure:"resource_id"`
	Filters    *FilterCondCfg `json:"filters,omitempty" mapstructure:"filters"`
	Distinct   bool           `json:"distinct" mapstructure:"distinct"`
	Resource   *Resource      `json:"resource,omitempty" mapstructure:"resource"`
}

// Node configuration with the node type "join"
type JoinNodeCfg struct {
	JoinType string         `json:"join_type" mapstructure:"join_type"`
	JoinOn   []*JoinOn      `json:"join_on" mapstructure:"join_on"`
	Filters  *FilterCondCfg `json:"filters,omitempty" mapstructure:"filters"`
}

// JoinOn configures a join predicate.
type JoinOn struct {
	LeftField  string `json:"left_field" mapstructure:"left_field"`   // Pass the field name.
	RightField string `json:"right_field" mapstructure:"right_field"` // Pass the field name.
	Operator   string `json:"operator" mapstructure:"operator"`
}

// Node configuration with the node type of union
type UnionNodeCfg struct {
	UnionType string         `json:"union_type" mapstructure:"union_type"`
	Filters   *FilterCondCfg `json:"filters,omitempty" mapstructure:"filters"`
}

type SQLNodeCfg struct {
	SQL string `json:"sql" mapstructure:"sql"`
}

// OutputFieldRef represents the elements of the from array in the Union alignment mode
type OutputFieldRef struct {
	From     string `json:"from"`
	FromNode string `json:"from_node"`
}

// Logical view field
type ViewProperty struct {
	Property
	From     string            `json:"from,omitempty"`      // Join mapping mode: Source field name (when from is string)
	FromNode string            `json:"from_node,omitempty"` // Join mapping mode: Source node ID
	FromList []*OutputFieldRef `json:"-"`                   // Union alignment mode: Multi-source aligned array (when from is array)
}

// UnmarshalJSON custom deserialization handles five forms of output_fields
func (v *ViewProperty) UnmarshalJSON(data []byte) error {
	// 1. Detect whether it is a pure string (wildcard mode "*" or projection mode "field_a")
	var s string
	if err := jsoncodec.Unmarshal(data, &s); err == nil {
		v.Name = s
		return nil
	}

	// 2. Detect whether it is an object
	var raw map[string]json.RawMessage
	if err := jsoncodec.Unmarshal(data, &raw); err != nil {
		return err
	}

	// Decode the fields of the base class Property (Name, Type, DisplayName, OriginalName, Description, Features)
	type PropertyAlias Property
	var propAlias PropertyAlias
	if err := jsoncodec.Unmarshal(data, &propAlias); err != nil {
		return err
	}
	v.Property = Property(propAlias)

	// Decode from_node
	if rawFromNode, ok := raw["from_node"]; ok {
		_ = jsoncodec.Unmarshal(rawFromNode, &v.FromNode)
	}

	// Decoding from: It could be string (mapping mode) or array (alignment mode)
	if rawFrom, ok := raw["from"]; ok {
		// Try string
		var fromStr string
		if err := jsoncodec.Unmarshal(rawFrom, &fromStr); err == nil {
			v.From = fromStr
		} else {
			// Try array
			var fromList []*OutputFieldRef
			if err := jsoncodec.Unmarshal(rawFrom, &fromList); err == nil {
				v.FromList = fromList
			}
		}
	}

	return nil
}

// MarshalJSON custom serialization, to simplify output and conform to five forms
func (v *ViewProperty) MarshalJSON() ([]byte, error) {
	// If there is only the Name and no other metadata or mapping information, serialize it as a pure string (form 1 & 2)
	// Judgment condition: The Name is non-empty, and other key fields such as Type, From, FromNode, FromList, and DisplayName are all empty
	if v.Name != "" && v.Type == "" && v.From == "" && v.FromNode == "" &&
		len(v.FromList) == 0 && v.DisplayName == "" && v.OriginalName == "" &&
		v.Description == "" && len(v.Features) == 0 {
		return jsoncodec.Marshal(v.Name)
	}

	// Otherwise, serialize it as an object (form 3, 4, 5)
	type Alias ViewProperty
	// Use an auxiliary structure to handle the polymorphic output of the from field
	tmp := struct {
		*Alias
		From any `json:"from,omitempty"`
	}{
		Alias: (*Alias)(v),
	}

	if len(v.FromList) > 0 {
		tmp.From = v.FromList
	} else if v.From != "" {
		tmp.From = v.From
	}

	return jsoncodec.Marshal(tmp)
}

func (v *ViewProperty) String() string {
	return fmt.Sprintf("ViewProperty{name: %s, type: %s, from: %s, from_node: %s, from_list_len: %d}",
		v.Name, v.Type, v.From, v.FromNode, len(v.FromList))
}

type DSLCfg struct {
	From           int              `json:"from"`
	Size           int              `json:"size"`
	Sort           []map[string]any `json:"sort,omitempty"`
	TrackScores    bool             `json:"track_scores,omitzero"`
	TrackTotalHits bool             `json:"track_total_hits,omitzero"`
	SearchAfter    []any            `json:"search_after,omitempty"`
	Query          struct {
		Bool struct {
			Should         []any `json:"should,omitempty"`
			Filter         []any `json:"filter,omitempty"`
			Must           []any `json:"must,omitempty"`
			MinShouldMatch int   `json:"minimum_should_match,omitzero"`
		} `json:"bool"`
	} `json:"query"`
	Pit *struct {
		ID        string `json:"id,omitempty"`
		KeepAlive string `json:"keep_alive,omitempty"`
	} `json:"pit,omitempty"`
}

func (dsl DSLCfg) String() string {
	bytes, _ := jsoncodec.Marshal(dsl, jsontext.WithIndent("  "))
	return string(bytes)
}

type SearchAfterParams struct {
	SearchAfter  []any  `json:"search_after"`
	PitID        string `json:"pit_id"`
	PitKeepAlive string `json:"pit_keep_alive"`
}

// PreparedQuerySources 保存视图展开后的额外物理来源和游标复核状态。
// Sources 中的 ID 唯一，直接引用的表由查询引擎提供。SQL 查询要求 CursorValidator 非空。
type PreparedQuerySources struct {
	Sources         []*Resource
	CursorValidator SQLQueryCursorValidator
}

// SQLQueryCursorValidator retains one query's extension-owned dependency state.
// ValidateSQLCursor rechecks capability and dependencies using freshly authorized
// direct resources. The query engine owns cursor invalidation and row cleanup.
type SQLQueryCursorValidator interface {
	ValidateSQLCursor(context.Context, []*Resource) error
}

// PreparedLogicalView contains the validated definition and its generated metadata for persistence.
type PreparedLogicalView struct {
	LogicalType      string
	Definition       any
	SchemaDefinition []*Property
	SourceMetadata   map[string]any
}

//go:generate mockgen -source ../interfaces/logical_view_service.go -destination ../interfaces/mock/mock_logical_view_service.go
type LogicalViewService interface {
	// ValidateRequest checks the logic-view definition before persistence.
	ValidateRequest(ctx context.Context, req *ResourceRequest) error

	// PreviewQueryView 校验自定义查询视图草稿并返回字段和样例行。
	PreviewQueryView(ctx context.Context, req *ResourceRequest) (*ResourcePreview, error)

	// Prepare resolves the sources and returns the validated view without modifying req.
	// For SQL query views, it compares req.SchemaDefinition with the inferred output by
	// count, name, type, and order, and returns SchemaMismatch on a difference.
	// The returned schema includes the validated display names, descriptions, and
	// filterability supplied in the request.
	Prepare(ctx context.Context, req *ResourceRequest) (*PreparedLogicalView, error)

	// QueryWithPaging queries logic-view data and returns cursor paging state when supported.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)

	// PrepareQuerySources 根据查询格式展开视图并检查视图策略和字段可见性。
	// resources 是已授权的直接引用资源。SQL 查询传入已绑定直引表元数据的
	// *sqlbuilder.SelectBuilder，并在原查询中为每处视图引用构造独立子查询。
	PrepareQuerySources(ctx context.Context, format QueryFormat, query any, resources []*Resource) (*PreparedQuerySources, error)
}
