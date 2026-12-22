// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package testutil

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// ResourceDataPageRunnerFunc 允许测试用函数执行一页资源查询。
type ResourceDataPageRunnerFunc func(context.Context, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error)

func (fn ResourceDataPageRunnerFunc) ExecutePage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	return fn(ctx, params, session)
}
