// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"

	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

//go:generate mockgen -source ../interfaces/logical_view_service.go -destination ../interfaces/mock/mock_logical_view_service.go
type LogicalViewService interface {
	// ValidateRequest checks the logic-view definition before persistence.
	ValidateRequest(ctx context.Context, req *CreateResourceRequest) error

	// PreviewLogicalView 校验可预览的逻辑视图草稿并返回字段和样例行。
	PreviewLogicalView(ctx context.Context, req *CreateResourceRequest) (*ResourcePreview, error)

	// Prepare resolves the sources and returns the validated view without modifying req.
	// The caller supplies the loaded catalog with its sensitive fields still encrypted.
	// A successful call returns a non-nil result with a valid definition and a
	// non-empty schema containing only non-nil properties.
	// For views with inferred output, it compares req.SchemaDefinition by count, name, type,
	// and order, and returns SchemaMismatch on a difference.
	// The returned schema includes the validated display names, descriptions, and
	// filterability supplied in the request.
	Prepare(ctx context.Context, req *CreateResourceRequest, catalog *Catalog) (*PreparedLogicalView, error)

	// DescribeLogicalView projects an already-authorized Resource for presentation.
	// It performs no I/O or entitlement checks and does not mutate the Resource.
	DescribeLogicalView(view *Resource) LogicalViewDetail

	// LogicalViewChangedForBuild reports whether the prepared view changes the materialized output.
	LogicalViewChangedForBuild(current *Resource, prepared *PreparedLogicalView) bool

	// ValidateIndexSource 校验已保存视图的定义和来源是否可用于索引构建，不执行视图查询。
	ValidateIndexSource(ctx context.Context, view *Resource) error

	// QueryWithPaging queries logic-view data and returns cursor paging state when supported.
	// session is the structured continuation looked up by the caller before authorization.
	// Page reads still validate the token in params. Other queries pass nil for session.
	// For SQL results, the implementation must normalize top-level JSON null literals
	// in JSON columns to nil on every page, including cursor continuations. Other JSON
	// text is preserved.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams, session *CursorSession) (*ResourceDataQueryResult, error)

	// PrepareSQLQuery expands views using authorized resources. The caller takes ownership of the prepared connector.
	PrepareSQLQuery(ctx context.Context, query *sb.SelectBuilder, resources []*Resource) (*PreparedSQLQuery, error)

	// PrepareDSLQuery binds the published fields and sets FixedFilter for the caller to merge using its IndexConnector.
	PrepareDSLQuery(ctx context.Context, query map[string]any, resource *Resource, pagingMode PagingMode) (*PreparedDSLQuery, error)

	// ValidateSQLCursor 根据首屏绑定复核已授权的视图及其许可，不读取 Catalog 或物理来源。
	ValidateSQLCursor(ctx context.Context, resources []*Resource, binding any) error

	// ValidateSQLCursorSources 使用已校验的 Catalog 快照和游标持有的连接器复核视图依赖。
	ValidateSQLCursorSources(ctx context.Context, resources []*Resource, binding any, catalog *Catalog, conn TableConnector) error

	// NormalizeSQLViewData converts a saved view's result in place before the cursor advances.
	NormalizeSQLViewData(ctx context.Context, view *Resource, result *ResourceDataQueryResult) error

	// ApplySQLViewProbe checks the probe result and prepares an optional follow-up.
	// Returning a nil statement with no error completes the draft.
	ApplySQLViewProbe(ctx context.Context, draft *SQLViewDraft, result *ResourceDataQueryResult, queryErr error) (*PreparedSQLQuery, error)

	// FinishSQLViewDraft checks the follow-up result and fills the preview when requested.
	FinishSQLViewDraft(ctx context.Context, draft *SQLViewDraft, result *ResourceDataQueryResult, queryErr error) error

	// ValidateRawDSLCursor rechecks the authorized view using the first-page binding.
	ValidateRawDSLCursor(ctx context.Context, view *Resource, binding any) error
	// ValidateRawDSLCursorSource rechecks the bound index after the catalog and connector checks.
	ValidateRawDSLCursorSource(ctx context.Context, view *Resource, binding any) error

	// ProjectRawDSLResult returns the published rows and columns without changing the source result.
	ProjectRawDSLResult(ctx context.Context, binding any, result *ResourceDataQueryResult) (*ResourceDataQueryResult, error)
}
