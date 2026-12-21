// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"math"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// An HTTP API resource is read through vega-backend like any other, but it is
// an API, not a database, and two things the executor otherwise relies on do
// not hold for it:
//
//   - It refuses a page larger than its paging rule's maximum, and an API with
//     no paging rule refuses any page size at all. The executor's own page size
//     and a window's SKIP+LIMIT both went past that, so a plain MATCH with no
//     LIMIT, or with one above the maximum, failed (openbkn-ee#1837).
//   - It returns rows in its own order and ignores the sort it is asked for, so
//     a window that left ORDER BY to the data source came back unsorted
//     (openbkn-ee#1838).
//
// So an API resource is read in pages it accepts, ORDER BY is applied here over
// every row read, and a LIMIT without ORDER BY reads pages only until it has
// enough rows, then releases the cursor.

// apiSource is how an HTTP API resource pages.
type apiSource struct {
	// pageLimit is the most rows one page may ask for. Zero sends no page
	// size: an API with no paging rule answers every row at once, and one
	// whose rule names no maximum pages by its default.
	pageLimit int
}

func apiSourceOf(resource *interfaces.VegaResource) apiSource {
	if resource.APIDefinition == nil || resource.APIDefinition.PagingRule == nil {
		return apiSource{}
	}
	limit := resource.APIDefinition.PagingRule.MaxLimit
	if limit <= 0 {
		return apiSource{}
	}
	return apiSource{pageLimit: int(min(limit, math.MaxInt32))}
}

// cursorCloser releases a cursor the executor stops following before its end.
type cursorCloser func(ctx context.Context, cursor string)

// apiSource reports whether table is read through an HTTP API, and how.
func (e *bindJoinExecutor) apiSource(table int) (apiSource, bool) {
	if e.schema == nil || len(e.schema.apiSources) == 0 || table < 0 || table >= len(e.plan.Tables) {
		return apiSource{}, false
	}
	source, ok := e.schema.apiSources[e.plan.Tables[table].ResourceID]
	return source, ok
}

// sourceUnknown reports whether table's resource could not be looked up, so
// whether it is an HTTP API resource is not known.
func (e *bindJoinExecutor) sourceUnknown(table int) bool {
	if e.schema == nil || table < 0 || table >= len(e.plan.Tables) {
		return false
	}
	return e.schema.unknownSources[e.plan.Tables[table].ResourceID]
}

// pageLimit is how many rows one cursor page of table asks for: the executor's
// page size, within an HTTP API's paging rule.
func (e *bindJoinExecutor) pageLimit(table int) int {
	if source, ok := e.apiSource(table); ok {
		if source.pageLimit == 0 {
			return 0
		}
		return min(e.limits.pageSize, source.pageLimit)
	}
	return e.limits.pageSize
}

// apiWindow is the window of a single-table plan over an HTTP API resource.
// ORDER BY needs every row, sorted here, so it has none. Without ORDER BY any
// rows will do: one page when the API serves that many at once, otherwise
// pages followed until there are enough.
func (e *bindJoinExecutor) apiWindow(limit int) *readWindow {
	if len(e.plan.OrderBy) > 0 {
		return nil
	}
	pageLimit := e.pageLimit(0)
	return &readWindow{limit: limit, follow: pageLimit == 0 || limit > pageLimit}
}

// cursorReleaseTimeout bounds releasing a cursor, which can happen after the
// query's own context has ended.
const cursorReleaseTimeout = 2 * time.Second

// releaseCursor lets go of a cursor before its last page, so its session does
// not stay open in vega-backend until it expires. A read that stops because
// its context ended still releases it, so the release keeps the context's
// identity but not its end. It is best effort: the cursor expires on its own
// anyway.
func (e *bindJoinExecutor) releaseCursor(ctx context.Context, cursor string) {
	if e.closeCursor == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cursorReleaseTimeout)
	defer cancel()
	e.closeCursor(ctx, cursor)
}

// cursorReleaser releases a cursor through vega-backend as the identity that
// opened it.
func (s *cypherQueryService) cursorReleaser(isProxyReq bool) cursorCloser {
	return func(ctx context.Context, cursor string) {
		if err := s.vba.CloseResourceDataCursor(ctx, cursor, isProxyReq); err != nil {
			logger.Debugf("Cypher could not release a resource data cursor; it expires on its own: %s",
				common.SafeErrorSummary(err))
		}
	}
}
