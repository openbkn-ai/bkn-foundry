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
// Sources 中的 ID 唯一，直接引用的表由查询引擎提供。SQL 查询要求 CursorValidator 非空。
type PreparedQuerySources struct {
	Sources         []*Resource
	CursorValidator SQLQueryCursorValidator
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
