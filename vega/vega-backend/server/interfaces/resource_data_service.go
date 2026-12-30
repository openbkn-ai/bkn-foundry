// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

// ResourceDataService defines resource data query behavior.
//
//go:generate mockgen -source ../interfaces/resource_data_service.go -destination ../interfaces/mock/mock_resource_data_service.go
type ResourceDataService interface {
	// QueryByID authorizes, loads and validates a resource-data request before executing it.
	QueryByID(ctx context.Context, resourceID string, params *ResourceDataQueryParams) (result *ResourceDataQueryResult, category string, err error)
	// QueryWithPaging queries resource data and returns cursor paging state when supported.
	QueryWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// QueryLocalIndexWithPaging reads the published index after the logical-view service authorizes the query.
	QueryLocalIndexWithPaging(ctx context.Context, resource *Resource, params *ResourceDataQueryParams) (*ResourceDataQueryResult, error)
	// QuerySourcePage 为已授权的视图执行一页物理资源查询。session 为 nil 时读取单页。
	// 调用方负责授权、游标生命周期管理及执行错误的 HTTP 映射。
	// 已保留源端读会话时传入未解密的 Catalog，供续页校验绑定和凭据。
	QuerySourcePage(ctx context.Context, resource *Resource, params *ResourceDataQueryParams, session *CursorSession, catalog *Catalog) (*ResourceDataQueryResult, error)
	// ResolveNativeIndexVectorConditions 将已授权原生索引的文本向量条件原地转换为数值向量。
	ResolveNativeIndexVectorConditions(ctx context.Context, source *Resource, cfg *FilterCondCfg) error
}
