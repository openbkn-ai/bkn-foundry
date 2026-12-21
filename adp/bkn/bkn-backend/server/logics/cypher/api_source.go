// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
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

// Vega's refusals of a page size, as an HTTP API resource's paging rule makes
// them. Vega gives them no code of their own, so they are told by their text,
// as the object read path tells them (isAPISamplePagingRejection).
const (
	pagingLimitExceeded = "API paging limit exceeds the Resource maximum"
	pagingUnsupported   = "this API Resource does not support paging"
)

// pagingRejected reports vega-backend refusing a read for the page size it
// asked for, not for anything the statement wrote (openbkn-ee#1840).
func pagingRejected(err error) bool {
	var parameterErr *interfaces.VegaResourceQueryParameterError
	if !errors.As(err, &parameterErr) {
		return false
	}
	return parameterErr.PublicDetails == pagingLimitExceeded || parameterErr.PublicDetails == pagingUnsupported
}

// mayReadAgain reports whether a read refused for its page size can be read
// again with the page size left to the resource's own paging rule. Only a
// first page asks for a size. A read that follows its cursor gets the same
// rows in other pages; so does a window without ORDER BY, which takes any
// rows. A window that carried ORDER BY would come back in the API's own order
// instead, so it is not read again: an API ignores the sort it is asked for.
// The executor sends such a size only when it does not know the resource is
// an API, or its paging rule has changed since it read it.
func (e *bindJoinExecutor) mayReadAgain(params *interfaces.ResourceDataQueryParams) bool {
	if params.Paging.Cursor != "" || params.Paging.Limit <= 0 {
		return false
	}
	return params.Paging.Mode != interfaces.VEGA_PAGING_MODE_SINGLE || len(e.plan.OrderBy) == 0
}

// pageSizeLeftToTheSource is a first page that follows a cursor with no page
// size, so vega-backend reads the API by its paging rule's default, or whole
// when it has none. Only an API refuses a page size this way, and an API
// ignores a sort, so it is sent none, as when its paging rule is known.
func pageSizeLeftToTheSource(params *interfaces.ResourceDataQueryParams) *interfaces.ResourceDataQueryParams {
	again := *params
	again.Sort = nil
	again.Paging = interfaces.ResourceDataPagingRequest{
		Mode: "cursor", KeepAliveSec: cursorKeepAliveSec,
	}
	return &again
}

// logPagingRejected records what a refused page size needs to be traced: the
// resource, the page asked for, the maximum the executor knew of, and Vega's
// code and reason, which are fixed texts. Neither the condition nor any row is
// logged.
func (e *bindJoinExecutor) logPagingRejected(table int, paging interfaces.ResourceDataPagingRequest,
	err error, readingAgain bool) {
	maximum := "unknown, its definition was not read"
	if source, ok := e.apiSource(table); ok {
		maximum = "none"
		if source.pageLimit > 0 {
			maximum = strconv.Itoa(source.pageLimit)
		}
	}
	var parameterErr *interfaces.VegaResourceQueryParameterError
	_ = errors.As(err, &parameterErr)
	code := parameterErr.ErrorCode
	if code == "" {
		code = "unknown"
	}
	outcome := "the query fails"
	if readingAgain {
		outcome = "reading it again with the page size left to its paging rule"
	}
	logger.Warnf("Cypher: resource %s of object type %q refused %s (%s: %s); "+
		"the paging maximum Cypher knew of is %s; %s",
		e.plan.Tables[table].ResourceID, e.objectTypeName(table), describePage(paging),
		code, parameterErr.PublicDetails, maximum, outcome)
}

// describePage says which page a refused read asked for. A read made again asks
// for no page size, which is not a request for no rows.
func describePage(paging interfaces.ResourceDataPagingRequest) string {
	switch {
	case paging.Cursor != "":
		return "a continuation page"
	case paging.Limit <= 0:
		return fmt.Sprintf("a %s page with no page size, left to its own paging rule", paging.Mode)
	default:
		return fmt.Sprintf("a %s page of %d rows", paging.Mode, paging.Limit)
	}
}

// objectTypeName is the name of the object type table reads, or empty for the
// backing resource of an indirect relation.
func (e *bindJoinExecutor) objectTypeName(table int) string {
	if e.schema == nil || table < 0 || table >= len(e.plan.Tables) {
		return ""
	}
	if objectType := e.schema.objectTypesByID[e.plan.Tables[table].ObjectTypeID]; objectType != nil {
		return objectType.OTName
	}
	return ""
}
