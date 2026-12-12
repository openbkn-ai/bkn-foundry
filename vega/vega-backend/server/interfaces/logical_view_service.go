// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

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

// LogicalViewDetail contains the view fields safe to expose in Resource responses.
// SourceResourceIDs identifies direct dependencies whose names Core resolves under the caller's permissions.
type LogicalViewDetail struct {
	Definition        any
	SourceResourceIDs []string
	SourceMetadata    map[string]any
}

//go:generate mockgen -source ../interfaces/logical_view_service.go -destination ../interfaces/mock/mock_logical_view_service.go
type LogicalViewService interface {
	// ValidateRequest checks the logic-view definition before persistence.
	ValidateRequest(ctx context.Context, req *ResourceRequest) error

	// PreviewLogicalView 校验可预览的逻辑视图草稿并返回字段和样例行。
	PreviewLogicalView(ctx context.Context, req *ResourceRequest) (*ResourcePreview, error)

	// Prepare resolves the sources and returns the validated view without modifying req.
	// A successful call returns a non-nil result with a valid definition and a
	// non-empty schema containing only non-nil properties.
	// For views with inferred output, it compares req.SchemaDefinition by count, name, type,
	// and order, and returns SchemaMismatch on a difference.
	// The returned schema includes the validated display names, descriptions, and
	// filterability supplied in the request.
	Prepare(ctx context.Context, req *ResourceRequest) (*PreparedLogicalView, error)

	// DescribeLogicalView projects an already-authorized Resource for presentation.
	// It performs no I/O or entitlement checks and does not mutate the Resource.
	DescribeLogicalView(view *Resource) LogicalViewDetail

	// LogicalViewChangedForBuild reports whether the prepared view changes the materialized output.
	LogicalViewChangedForBuild(current *Resource, prepared *PreparedLogicalView) bool

	// QueryWithPaging queries logic-view data and returns cursor paging state when supported.
	// For SQL results, the implementation must normalize top-level JSON null literals
	// in JSON columns to nil on every page, including cursor continuations. Other JSON
	// text is preserved.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)

	// PrepareQuerySources 根据查询格式展开视图并检查视图策略和字段可见性。
	// resources 是已授权的直接引用资源。SQL 查询传入已绑定直引表元数据的
	// *sqlbuilder.SelectBuilder，并在原查询中为每处视图引用构造独立子查询。
	PrepareQuerySources(ctx context.Context, format QueryFormat, query any, resources []*Resource) (*PreparedQuerySources, error)
}
