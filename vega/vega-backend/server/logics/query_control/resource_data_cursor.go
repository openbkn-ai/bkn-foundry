// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package query_control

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

// ResourceDataPageRunner 执行一页资源查询。单页查询的会话为 nil。
type ResourceDataPageRunner interface {
	ExecutePage(context.Context, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error)
}

// ExecuteInitialResourceDataCursor 使用实际数据来源的分页策略执行游标首屏。
func ExecuteInitialResourceDataCursor(ctx context.Context, resource *interfaces.Resource,
	source *interfaces.Resource, paginationCategory string, params *interfaces.ResourceDataQueryParams,
	runner ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	session, err := sharedCursorSessions.createResourceData(cursorOwner(ctx), resource, source, params)
	if err != nil {
		return nil, cursorSessionCreateError(ctx, err)
	}
	session.ResourceDataCategory = paginationCategory
	session.PageOffset = params.Paging.Offset
	if paginationCategory == interfaces.ResourceCategoryAPI && resource.APIDefinition != nil && resource.APIDefinition.PagingRule != nil {
		session.ResourceDataAPIPageMode = resource.APIDefinition.PagingRule.Mode == "page"
	}
	session.Lock()
	defer sharedCursorSessions.Release(session)
	result, err := executeResourceDataCursorPage(ctx, session, runner)
	if err != nil {
		sharedCursorSessions.Remove(session.ID)
	}
	return result, err
}

// IsStructuredResourceCursor 只检查注册时已固定的游标类型。视图 SQL 和索引
// 使用不同的执行器，具体续页仍由对应执行器检查归属、租期和资源版本。
func IsStructuredResourceCursor(ctx context.Context, resourceID, cursor string) bool {
	m := sharedCursorSessions
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[cursor]
	return session != nil && session.Owner == cursorOwner(ctx) && session.ResourceDataParams != nil && session.ResourceDataResourceID == resourceID
}

// InvalidateBoundResourceDataCursor 在续页执行前发生不可恢复的依赖错误时释放已绑定的来源快照。
// 已在读取的快照由当前读页结束时关闭，调用方仍返回原始错误。
func InvalidateBoundResourceDataCursor(ctx context.Context, resourceID, cursor string, cause error) {
	if cursor == "" || !sourceCursorInvalidationError(cause) {
		return
	}
	sharedCursorSessions.invalidateBoundResourceDataCursor(cursorOwner(ctx), resourceID, cursor)
}

// ExecuteResourceDataCursorContinuation 校验资源和来源绑定后读取下一页。
func ExecuteResourceDataCursorContinuation(ctx context.Context, resource, source *interfaces.Resource,
	cursor string, runner ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	if resource == nil {
		return nil, CursorNotFoundError(ctx)
	}
	session, acquireErr := sharedCursorSessions.acquireResourceDataForOwner(cursor, cursorOwner(ctx), resource, source)
	session, err := queryCursorAcquisitionResult(ctx, session, acquireErr)
	if err == nil {
		defer sharedCursorSessions.Release(session)
	}
	if err := ValidateStructuredCursorBinding(ctx, session, resource.ID, err); err != nil {
		return nil, err
	}
	if session.ResourceDataResourceID != resource.ID {
		return nil, CursorNotFoundError(ctx)
	}
	if session.ResourceDataParams == nil {
		// A SQL cursor can reach this path after its view switches to field configuration.
		if err := sharedCursorSessions.ValidateCursorResourceBinding(ctx, session, resource.ID, resource.UpdateTime); err != nil {
			return nil, err
		}
		return nil, CursorNotFoundError(ctx)
	}
	if resourceDataCursorBindingChanged(session, resource, source) {
		sharedCursorSessions.Finish(session.ID)
		return nil, CursorNotFoundError(ctx)
	}
	return executeResourceDataCursorPage(ctx, session, runner)
}

// ValidateCursorResourceBinding checks the view binding of a cursor.
func (m *CursorSessionManager) ValidateCursorResourceBinding(ctx context.Context, session *interfaces.CursorSession,
	resourceID string, updateTime int64) error {
	if session.ResourceDataResourceID == "" {
		if resourceID != "" {
			return cursorResourceChangedError(ctx, "raw query cursor cannot be used for resource data paging")
		}
		return nil
	}
	if resourceID != session.ResourceDataResourceID {
		return cursorResourceChangedError(ctx, "cursor does not belong to the current resource")
	}
	if updateTime != session.ResourceDataUpdateTime {
		m.Finish(session.ID)
		return cursorResourceChangedError(ctx, "resource changed after cursor creation")
	}
	return nil
}

// InvalidateSourceCursor 权限或来源变化终止结果集，读取前的临时服务错误允许重试。
func (m *CursorSessionManager) InvalidateSourceCursor(session *interfaces.CursorSession, err error) {
	if session.QueryFormat != interfaces.QueryFormatSQL && session.ReadSession == nil {
		return
	}
	if sourceCursorInvalidationError(err) {
		m.Remove(session.ID)
	}
}

func resourceDataCursorBindingChanged(session *interfaces.CursorSession, resource, source *interfaces.Resource) bool {
	return session.ResourceDataUpdateTime != resource.UpdateTime || !sameCursorSource(session.ResourceDataSource, source)
}

// ValidateStructuredCursorBinding uses the immutable binding of structured cursors
// so that a request for another resource receives the same response even while the cursor is busy.
func ValidateStructuredCursorBinding(ctx context.Context, session *interfaces.CursorSession, resourceID string, acquireErr error) error {
	if session != nil && session.ResourceDataParams != nil && session.ResourceDataResourceID != resourceID {
		return CursorNotFoundError(ctx)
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
	runner ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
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
	page, err := runner.ExecutePage(ctx, params, session)
	if err != nil {
		if session.PageOffset != offset {
			// The source page was consumed before a later step failed.
			sharedCursorSessions.Remove(session.ID)
		} else {
			sharedCursorSessions.InvalidateSourceCursor(session, err)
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
			sharedCursorSessions.Finish(session.ID)
			return nil, err
		}
	}
	if !hasNext {
		sharedCursorSessions.Finish(session.ID)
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
	if !sharedCursorSessions.renewResourceDataCursor(session) {
		return nil, CursorNotFoundError(ctx)
	}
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

// ReadSourcePage consumes a page and removes the cursor on a source read failure.
func (m *CursorSessionManager) ReadSourcePage(ctx context.Context, session *interfaces.CursorSession) (*interfaces.QueryPage, error) {
	page, err := session.ReadSession.ReadPage(ctx, session.PageLimit)
	if err != nil {
		m.Remove(session.ID)
		return nil, err
	}
	session.ReadHasMore = page.HasMore
	return page, nil
}

// ReadResourceCursorPage consumes one page from a retained source snapshot.
func ReadResourceCursorPage(ctx context.Context, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	page, err := sharedCursorSessions.ReadSourcePage(ctx, session)
	if errors.Is(err, interfaces.ErrQueryPageSessionExpired) {
		return nil, CursorNotFoundError(ctx)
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
