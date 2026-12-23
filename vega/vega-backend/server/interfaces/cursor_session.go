// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"sync"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const (
	CursorEntryPointRawQuery     CursorEntryPoint = "raw_query"
	CursorEntryPointResourceData CursorEntryPoint = "resource_data"
)

type CursorEntryPoint string

// CursorSession is the server-owned state shared by Raw Query and Resource
// Data cursor pagination. It is intentionally not part of an HTTP payload.
type CursorSession struct {
	mu sync.Mutex

	ID    string
	Owner AccountInfo

	EntryPoint  CursorEntryPoint
	QueryFormat QueryFormat
	QueryParams *ResourceDataQueryParams

	CatalogID         string
	CatalogUpdateTime int64
	ConnectorType     string

	// RequestedResourceIDs 保存直接引用的资源 ID，去重后保留其顺序。
	RequestedResourceIDs []string
	ResourceStates       map[string]CursorResourceState

	// SQLQuery 保存已绑定物理表的查询，续页时复核来源类型和版本。
	SQLQuery *sqlbuilder.SelectBuilder

	// ViewCursorBinding 保存逻辑视图服务为 SQL 查询创建的只读续页绑定。
	ViewCursorBinding any

	// 阅读会话保存源快照，游标只保存对会话的引用。
	ReadSession     QueryPageSession
	ReadConnector   Connector
	ReadIndexName   string
	ReadIndexStatus string

	// 无原生读会话的 OpenSearch 连接器使用相同查询和 search_after 续页。
	OpenSearchQuery map[string]any
	SearchAfter     []any

	// PaginationCategory 决定分页策略，可与直接请求的视图类型不同。
	PaginationCategory string

	// API 页码按固定页长推进，但到达总数由实际已返回行数决定。
	ResourceDataAPIPageMode bool
	ResourceDataAPIRowsRead int64

	PageOffset int
	PageLimit  int

	TotalCount *int64
	NeedTotal  bool

	KeepAliveSec    int
	QueryTimeoutSec int

	ExpiresAtSec int64
}

// CursorResourceState 保存首屏绑定的资源版本和类别。
type CursorResourceState struct {
	UpdateTime int64
	Category   string
}

func (s *CursorSession) Lock()         { s.mu.Lock() }
func (s *CursorSession) Unlock()       { s.mu.Unlock() }
func (s *CursorSession) TryLock() bool { return s.mu.TryLock() }
