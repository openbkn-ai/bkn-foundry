// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package query

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// ResourceDataPageExecutor executes one normalized structured resource query.
// It is supplied by resource_data to keep connector semantics out of this
// package while sharing CursorSession lifecycle management with Raw Query.
type ResourceDataPageExecutor func(context.Context, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error)

// ResourceDataPageRunner executes a page without requiring a function callback.
type ResourceDataPageRunner interface {
	ExecutePage(context.Context, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error)
}

type resourceDataCursorPageRunner interface {
	ExecuteCursorPage(context.Context, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error)
}

func (execute ResourceDataPageExecutor) ExecutePage(ctx context.Context,
	params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	return execute(ctx, params)
}

func ExecuteInitialResourceDataCursor(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams, execute ResourceDataPageExecutor) (*interfaces.ResourceDataQueryResult, error) {
	return ExecuteInitialResourceDataCursorWithCategory(ctx, resource, resource.Category, params, execute)
}

// ExecuteInitialResourceDataCursorWithCategory uses the physical data category
// when a virtual resource (such as a Derived Logic View) delegates to another
// connector. This keeps its first page and continuation on the same strategy.
func ExecuteInitialResourceDataCursorWithCategory(ctx context.Context, resource *interfaces.Resource,
	paginationCategory string, params *interfaces.ResourceDataQueryParams,
	execute ResourceDataPageExecutor) (*interfaces.ResourceDataQueryResult, error) {
	return ExecuteInitialResourceDataCursorWithCategoryRunner(ctx, resource, nil, paginationCategory, params, execute)
}

// ExecuteInitialResourceDataCursorWithCategoryRunner starts a cursor with a page runner.
func ExecuteInitialResourceDataCursorWithCategoryRunner(ctx context.Context, resource *interfaces.Resource,
	source *interfaces.Resource, paginationCategory string, params *interfaces.ResourceDataQueryParams,
	execute ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	session, err := rawQueryCursorSessions.createResourceData(cursorOwner(ctx), resource, params)
	if err != nil {
		return nil, cursorSessionCreateError(ctx, err)
	}
	session.ResourceDataCategory = paginationCategory
	session.ResourceDataSource = cursorSourceBinding(source)
	session.PageOffset = params.Paging.Offset
	if paginationCategory == interfaces.ResourceCategoryAPI && resource.APIDefinition != nil && resource.APIDefinition.PagingRule != nil {
		session.ResourceDataAPIPageMode = resource.APIDefinition.PagingRule.Mode == "page"
	}
	session.Lock()
	defer session.Unlock()
	result, err := executeResourceDataCursorPage(ctx, session, execute)
	if err != nil {
		rawQueryCursorSessions.remove(session.ID)
	}
	return result, err
}

// IsStructuredResourceCursor 只检查注册时已固定的游标类型。视图 SQL 和索引
// 使用不同的执行器，具体续页仍由对应执行器检查归属、租期和资源版本。
func IsStructuredResourceCursor(ctx context.Context, resourceID, cursor string) bool {
	m := rawQueryCursorSessions
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[cursor]
	return session != nil && session.Owner == cursorOwner(ctx) && session.ResourceDataParams != nil && session.ResourceDataResourceID == resourceID
}

func ExecuteResourceDataCursorContinuation(ctx context.Context, resource *interfaces.Resource, cursor string,
	execute ResourceDataPageExecutor) (*interfaces.ResourceDataQueryResult, error) {
	return ExecuteResourceDataCursorContinuationWithRunner(ctx, resource, nil, cursor, execute)
}

// ExecuteResourceDataCursorContinuationWithRunner continues a cursor with a page runner.
func ExecuteResourceDataCursorContinuationWithRunner(ctx context.Context, resource, source *interfaces.Resource,
	cursor string, execute ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	if resource == nil {
		return nil, cursorNotFoundError(ctx)
	}
	session, err := acquireQueryCursor(ctx, cursor)
	if err == nil {
		defer rawQueryCursorSessions.release(session)
	}
	if err := validateStructuredCursorBinding(ctx, session, resource.ID, err); err != nil {
		return nil, err
	}
	if session.ResourceDataResourceID != resource.ID {
		return nil, cursorNotFoundError(ctx)
	}
	if session.ResourceDataParams == nil {
		// A SQL cursor can reach this path after its view switches to field configuration.
		if err := validateCursorResourceBinding(ctx, session, resource.ID, resource.UpdateTime); err != nil {
			return nil, err
		}
		return nil, cursorNotFoundError(ctx)
	}
	if session.ResourceDataUpdateTime != resource.UpdateTime || !sameCursorSource(session.ResourceDataSource, source) {
		rawQueryCursorSessions.closeSession(session.ID)
		return nil, cursorNotFoundError(ctx)
	}
	return executeResourceDataCursorPage(ctx, session, execute)
}

// validateStructuredCursorBinding uses the immutable binding of structured cursors
// so that a request for another resource receives the same response even while the cursor is busy.
func validateStructuredCursorBinding(ctx context.Context, session *interfaces.CursorSession, resourceID string, acquireErr error) error {
	if session != nil && session.ResourceDataParams != nil && session.ResourceDataResourceID != resourceID {
		return cursorNotFoundError(ctx)
	}
	return acquireErr
}

func cursorSourceBinding(source *interfaces.Resource) *interfaces.ResourceDataCursorSource {
	if source == nil {
		return nil
	}
	return &interfaces.ResourceDataCursorSource{
		ID: source.ID, UpdateTime: source.UpdateTime, Category: source.Category,
		LocalIndexName: source.LocalIndexName, LocalIndexStatus: source.LocalIndexStatus,
	}
}

func sameCursorSource(saved *interfaces.ResourceDataCursorSource, source *interfaces.Resource) bool {
	current := cursorSourceBinding(source)
	if saved == nil || current == nil {
		return saved == nil && current == nil
	}
	return *saved == *current
}

func executeResourceDataCursorPage(ctx context.Context, session *interfaces.CursorSession,
	execute ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	offset := session.PageOffset
	params := cloneResourceDataQueryParams(session.ResourceDataParams)
	params.NeedTotal = session.ResourceDataParams.NeedTotal && session.TotalCount == nil
	params.Paging = interfaces.PagingRequest{
		Mode:   interfaces.PagingModeSingle,
		Offset: offset,
		Limit:  session.PageLimit,
	}
	// 索引按 search_after 翻页，API 的 page 规则按 limit 换算页码。
	isAPI := session.ResourceDataCategory == interfaces.ResourceCategoryAPI
	usesLookahead := session.ResourceDataCategory != interfaces.ResourceCategoryIndex && !isAPI
	if usesLookahead {
		params.Paging.Limit++
	}
	params.SearchAfter = append([]any(nil), session.SearchAfter...)
	var page *interfaces.ResourceDataQueryResult
	var err error
	if runner, ok := execute.(resourceDataCursorPageRunner); ok {
		page, err = runner.ExecuteCursorPage(ctx, params, session)
	} else {
		page, err = execute.ExecutePage(ctx, params)
	}
	if err != nil {
		if session.PageOffset != offset {
			// The source page was consumed before a later step failed.
			rawQueryCursorSessions.remove(session.ID)
		} else {
			invalidateSourceCursor(session, err)
		}
		return nil, err
	}
	entries := page.Entries
	if session.TotalCount == nil && (isAPI || session.ResourceDataParams.NeedTotal) {
		session.TotalCount = page.TotalCount
	}
	page.TotalCount = nil
	if session.ResourceDataParams.NeedTotal {
		page.TotalCount = session.TotalCount
	}
	// 旧式回调沿用原有约定，页执行器按实际生效的排序项设置 IsSorted。
	if _, callback := execute.(ResourceDataPageExecutor); callback {
		page.IsSorted = !isAPI && len(session.ResourceDataParams.Sort) > 0
	}
	pageAdvance := len(entries)
	hasNext := len(entries) > session.PageLimit
	if session.ReadSession != nil {
		hasNext = session.ReadHasMore
	} else if session.ResourceDataCategory == interfaces.ResourceCategoryIndex {
		if session.TotalCount != nil {
			hasNext = len(entries) == session.PageLimit &&
				int64(session.PageOffset+len(entries)) < *session.TotalCount && len(page.SearchAfter) > 0
		} else {
			hasNext = len(entries) == session.PageLimit && len(page.SearchAfter) > 0
		}
	} else if isAPI {
		pageAdvance, hasNext, err = nextAPIResourceCursorPage(ctx, session, len(entries))
		if err != nil {
			rawQueryCursorSessions.closeSession(session.ID)
			return nil, err
		}
	}
	if !hasNext {
		rawQueryCursorSessions.closeSession(session.ID)
		page.Paging = &interfaces.PagingResponse{}
		return page, nil
	}
	if session.ReadSession == nil && usesLookahead {
		entries = entries[:session.PageLimit]
		pageAdvance = len(entries)
	}
	page.Entries = entries
	if session.ReadSession == nil {
		session.PageOffset += pageAdvance
	}
	if len(page.SearchAfter) > 0 {
		session.SearchAfter = append([]any(nil), page.SearchAfter...)
	}
	rawQueryCursorSessions.renewResourceDataCursor(session)
	page.Paging = cursorPagingResponse(session)
	return page, nil
}

func nextAPIResourceCursorPage(ctx context.Context, session *interfaces.CursorSession, rows int) (int, bool, error) {
	advance := rows
	if session.ResourceDataAPIPageMode {
		advance = session.PageLimit
	}
	if session.ResourceDataParams.FullIndexBuild {
		// 短页也可能有后续数据。构建以源端返回的成功空页为读取终点。
		if rows > 0 && session.PageOffset > math.MaxInt-advance {
			return 0, false, httperrors.NewHTTPError(ctx, http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails("API full build next offset exceeds its supported range")
		}
		return advance, rows > 0, nil
	}
	if int64(rows) > math.MaxInt64-session.ResourceDataAPIRowsRead {
		return 0, false, httperrors.NewHTTPError(ctx, http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).
			WithErrorDetails("API cursor row count exceeds its supported range")
	}
	session.ResourceDataAPIRowsRead += int64(rows)
	hasNext := rows == session.PageLimit
	if session.TotalCount != nil {
		total := *session.TotalCount
		startOffset := int64(session.ResourceDataParams.Paging.Offset)
		hasNext = total > startOffset && session.ResourceDataAPIRowsRead < total-startOffset
		if hasNext && rows == 0 {
			return 0, false, httperrors.NewHTTPError(ctx, http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails("upstream API returned an empty page before the reported total was reached")
		}
		if session.ResourceDataAPIPageMode && startOffset > 0 && rows > 0 {
			// 前置页可能是短页，起始 offset 只是已跳过行数的上限。
			hasNext = session.ResourceDataAPIRowsRead < total
		}
	}
	if hasNext && session.PageOffset > math.MaxInt-advance {
		if session.TotalCount != nil {
			return 0, false, httperrors.NewHTTPError(ctx, http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).
				WithErrorDetails("API cursor cannot verify the reported total because the next offset exceeds its supported range")
		}
		hasNext = false
	}
	return advance, hasNext, nil
}

// OpenResourceTableCursor opens a source stream that survives the first request.
func OpenResourceTableCursor(ctx context.Context, session *interfaces.CursorSession,
	connector interfaces.TableConnector, reader interfaces.TableReadSessionConnector,
	resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) error {
	readParams := *params
	if readParams.Timeout <= 0 {
		readParams.Timeout = interfaces.DefaultResourceTableCursorTimeoutSec * time.Second
	}
	stream, err := reader.OpenTableRead(ctx, resource, &readParams)
	if err != nil {
		return err
	}
	if params.NeedTotal {
		if _, countErr := stream.ReadTotal(ctx); countErr != nil {
			// 计数失败可能使当前事务不可继续。重新打开结果集时只读数据。
			if closeErr := stream.Close(); closeErr != nil {
				return errors.Join(countErr, closeErr)
			}
			readParams.NeedTotal = false
			stream, err = reader.OpenTableRead(ctx, resource, &readParams)
			if err != nil {
				return err
			}
		}
	}
	session.ReadSession = stream
	session.ReadConnector = connector
	return nil
}

func readSourceCursorPage(ctx context.Context, session *interfaces.CursorSession) (*interfaces.QueryPage, error) {
	page, err := session.ReadSession.ReadPage(ctx, session.PageLimit)
	if err != nil {
		rawQueryCursorSessions.remove(session.ID)
		return nil, err
	}
	session.ReadHasMore = page.HasMore
	return page, nil
}

// ReadResourceCursorPage consumes one page from a retained source snapshot.
func ReadResourceCursorPage(ctx context.Context, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	page, err := readSourceCursorPage(ctx, session)
	if errors.Is(err, interfaces.ErrQueryPageSessionExpired) {
		return nil, cursorNotFoundError(ctx)
	}
	if err != nil {
		return nil, err
	}
	session.PageOffset += len(page.Entries)
	return &interfaces.ResourceDataQueryResult{
		Columns:    page.Columns,
		Entries:    page.Entries,
		TotalCount: page.TotalCount,
	}, nil
}

func cursorNotFoundError(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_InvalidParameter).
		WithErrorDetails("cursor not found or expired")
}
