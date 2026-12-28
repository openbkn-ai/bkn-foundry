// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

const (
	//Configuration items of features
	PropertyFeatureType_Keyword  = "keyword"
	PropertyFeatureType_Fulltext = "fulltext"
	PropertyFeatureType_Vector   = "vector"
)

var (
	PropertyFeatureTypeMap = map[string]struct{}{
		PropertyFeatureType_Keyword:  {},
		PropertyFeatureType_Fulltext: {},
		PropertyFeatureType_Vector:   {},
	}
)

// PreparedQuerySources 保存视图展开后的额外物理来源和游标复核状态。
// Sources 中的 ID 唯一，直接引用的表由查询引擎提供。SQLBinding 保存 SQL 视图的只读续页绑定，DSL 查询使用 DSL。
type PreparedQuerySources struct {
	Sources    []*Resource
	SQLBinding any
	DSL        *PreparedRawDSLView
}

// PreparedRawDSLView binds a view query to its authorized physical source.
// Query contains only connector DSL, before execution adds paging and the fixed filter.
// Binding is immutable state owned by the logical view service and carried by Raw Query.
type PreparedRawDSLView struct {
	Source *Resource
	Query  map[string]any
	// AggregationOutputKeys 按聚合树从根到叶的顺序保存结果键。无显式指标的叶子分桶最后追加计数键。
	AggregationOutputKeys []string
	FixedFilter           FilterCondition
	Binding               any
}

// PreparedLogicalView contains the validated definition and its generated metadata for persistence.
type PreparedLogicalView struct {
	LogicalType      string
	Definition       any
	SchemaDefinition []*Property
	SourceMetadata   map[string]any
}

// LogicalViewDetail contains the view fields safe to expose in Resource responses.
// SourceResourceIDs identifies direct dependencies whose names Core resolves under the caller's permissions.
type LogicalViewDetail struct {
	Definition        any
	SourceResourceIDs []string
	SourceMetadata    map[string]any
}
