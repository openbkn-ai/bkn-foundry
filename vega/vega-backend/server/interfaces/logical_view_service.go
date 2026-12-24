// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

//go:generate mockgen -source ../interfaces/logical_view_service.go -destination ../interfaces/mock/mock_logical_view_service.go
type LogicalViewService interface {
	// ValidateRequest checks the logic-view definition before persistence.
	ValidateRequest(ctx context.Context, req *CreateResourceRequest) error

	// PreviewLogicalView 校验可预览的逻辑视图草稿并返回字段和样例行。
	PreviewLogicalView(ctx context.Context, req *CreateResourceRequest) (*ResourcePreview, error)

	// Prepare resolves the sources and returns the validated view without modifying req.
	// A successful call returns a non-nil result with a valid definition and a
	// non-empty schema containing only non-nil properties.
	// For views with inferred output, it compares req.SchemaDefinition by count, name, type,
	// and order, and returns SchemaMismatch on a difference.
	// The returned schema includes the validated display names, descriptions, and
	// filterability supplied in the request.
	Prepare(ctx context.Context, req *CreateResourceRequest) (*PreparedLogicalView, error)

	// DescribeLogicalView projects an already-authorized Resource for presentation.
	// It performs no I/O or entitlement checks and does not mutate the Resource.
	DescribeLogicalView(view *Resource) LogicalViewDetail

	// LogicalViewChangedForBuild reports whether the prepared view changes the materialized output.
	LogicalViewChangedForBuild(current *Resource, prepared *PreparedLogicalView) bool

	// ValidateIndexSource 校验已保存视图的定义和来源是否可用于索引构建，不执行视图查询。
	ValidateIndexSource(ctx context.Context, view *Resource) error

	// QueryWithPaging queries logic-view data and returns cursor paging state when supported.
	// For SQL results, the implementation must normalize top-level JSON null literals
	// in JSON columns to nil on every page, including cursor continuations. Other JSON
	// text is preserved.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)

	// PrepareQuerySources 根据查询格式展开视图并检查视图策略和字段可见性。
	// resources 是已授权的直接引用资源。SQL 查询传入已绑定直引表元数据的
	// *sqlbuilder.SelectBuilder，并在原查询中为每处视图引用构造独立子查询。
	// DSL 查询传入 map[string]any，pagingMode 用于绑定游标首屏的相对日期。
	PrepareQuerySources(ctx context.Context, format QueryFormat, query any, resources []*Resource, pagingMode PagingMode) (*PreparedQuerySources, error)

	// ValidateSQLCursor 用首屏绑定和已重新鉴权的资源复核视图许可和依赖。
	ValidateSQLCursor(ctx context.Context, resources []*Resource, binding any) error

	// ValidateRawDSLCursor rechecks an authorized view and its source using the first-page binding.
	ValidateRawDSLCursor(ctx context.Context, view *Resource, binding any) error

	// ProjectRawDSLResult returns the published rows and columns without changing the source result.
	ProjectRawDSLResult(ctx context.Context, binding any, result *ResourceDataQueryResult) (*ResourceDataQueryResult, error)
}
