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
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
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
	session.PaginationCategory = paginationCategory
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
	return LookupStructuredResourceCursor(ctx, resourceID, cursor) != nil
}

// LookupStructuredResourceCursor 查找用于选择续页通道和撤销的会话。
// 调用方不持有读页锁，不应访问可变状态。
func LookupStructuredResourceCursor(ctx context.Context, resourceID, cursor string) *interfaces.CursorSession {
	if cursor == "" {
		return nil
	}
	m := sharedCursorSessions
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[cursor]
	if session == nil || session.Owner != cursorOwner(ctx) || session.QueryParams == nil || !matchesResourceDataResource(session, resourceID) {
		return nil
	}
	return session
}

// InvalidateBoundResourceDataCursor 在续页执行前发生不可恢复的依赖错误时释放已绑定的来源快照。
// 已在读取的快照由当前读页结束时关闭，调用方仍返回原始错误。
func InvalidateBoundResourceDataCursor(ctx context.Context, resourceID, cursor string, cause error) {
	if cursor == "" || !sourceCursorInvalidationError(cause) {
		return
	}
	sharedCursorSessions.invalidateBoundResourceDataCursor(cursorOwner(ctx), resourceID, cursor, nil)
}

// InvalidateBoundResourceDataSession 在依赖复核失败时撤销已捕获的会话，
// 即使复核期间并发续页已经换发了游标。
func InvalidateBoundResourceDataSession(ctx context.Context, resourceID string, session *interfaces.CursorSession, cause error) {
	if session == nil || !sourceCursorInvalidationError(cause) {
		return
	}
	sharedCursorSessions.invalidateBoundResourceDataCursor(cursorOwner(ctx), resourceID, "", session)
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
	if !matchesResourceDataResource(session, resource.ID) {
		return nil, CursorNotFoundError(ctx)
	}
	if session.QueryParams == nil {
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
	if resourceDataReadIndexChanged(session, resource, source) {
		sharedCursorSessions.Finish(session.ID)
		if source != nil {
			return nil, CursorNotFoundError(ctx)
		}
		return nil, cursorResourceChangedError(ctx, "cursor read index changed or is no longer readable")
	}
	return executeResourceDataCursorPage(ctx, session, runner)
}

// ValidateCursorResourceBinding 校验续页入口以及 Resource Data 的资源绑定。
func (m *CursorSessionManager) ValidateCursorResourceBinding(ctx context.Context, session *interfaces.CursorSession,
	resourceID string, updateTime int64) error {
	if session.EntryPoint == interfaces.CursorEntryPointRawQuery {
		if resourceID != "" {
			return cursorResourceChangedError(ctx, "raw query cursor cannot be used for resource data paging")
		}
		return nil
	}
	if !matchesResourceDataResource(session, resourceID) {
		return cursorResourceChangedError(ctx, "cursor does not belong to the current resource")
	}
	if updateTime != session.ResourceStates[resourceID].UpdateTime {
		m.Finish(session.ID)
		return cursorResourceChangedError(ctx, "resource changed after cursor creation")
	}
	return nil
}

func matchesResourceDataResource(session *interfaces.CursorSession, resourceID string) bool {
	_, exists := session.ResourceStates[resourceID]
	return session.EntryPoint == interfaces.CursorEntryPointResourceData && resourceID != "" &&
		len(session.RequestedResourceIDs) == 1 && session.RequestedResourceIDs[0] == resourceID && exists
}

// 结构化 Resource Data 只记录一个请求资源和一个可选的独立来源。
func hasBoundResourceDataSource(session *interfaces.CursorSession) bool {
	return session.EntryPoint == interfaces.CursorEntryPointResourceData && session.QueryParams != nil &&
		len(session.RequestedResourceIDs) == 1 && len(session.ResourceStates) > 1
}

// 自有索引的逻辑视图不单独记录物理来源，但定义失效时仍需关闭已绑定的索引快照。
func canInvalidateResourceDataSnapshot(session *interfaces.CursorSession) bool {
	if hasBoundResourceDataSource(session) {
		return true
	}
	if session.EntryPoint != interfaces.CursorEntryPointResourceData || session.QueryParams == nil ||
		len(session.RequestedResourceIDs) != 1 || session.ReadIndexName == "" {
		return false
	}
	return session.ResourceStates[session.RequestedResourceIDs[0]].Category == interfaces.ResourceCategoryLogicalView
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
	state := session.ResourceStates[resource.ID]
	if state.UpdateTime != resource.UpdateTime || state.Category != resource.Category {
		return true
	}
	if source == nil {
		return hasBoundResourceDataSource(session)
	}
	state, exists := session.ResourceStates[source.ID]
	return !exists || source.ID == resource.ID || state.UpdateTime != source.UpdateTime || state.Category != source.Category
}

func resourceDataReadIndexChanged(session *interfaces.CursorSession, resource, source *interfaces.Resource) bool {
	if session.ReadIndexName == "" {
		return false
	}
	if source == nil {
		source = resource
	}
	switch source.Category {
	case interfaces.ResourceCategoryIndex:
		return source.SourceIdentifier != session.ReadIndexName
	case interfaces.ResourceCategoryDataset:
		// Dataset 始终读自身索引，可读状态之间的切换不影响已打开的快照。
		return source.LocalIndexName != session.ReadIndexName ||
			(source.LocalIndexStatus != session.ReadIndexStatus && !resourcelogic.IsReadableLocalIndexStatus(source.LocalIndexStatus))
	default:
		return source.LocalIndexName != session.ReadIndexName || !resourcelogic.HasAvailableLocalIndex(source)
	}
}

// ValidateStructuredCursorBinding uses the immutable binding of structured cursors
// so that a request for another resource receives the same response even while the cursor is busy.
func ValidateStructuredCursorBinding(ctx context.Context, session *interfaces.CursorSession, resourceID string, acquireErr error) error {
	if session != nil && session.QueryParams != nil && !matchesResourceDataResource(session, resourceID) {
		return CursorNotFoundError(ctx)
	}
	return acquireErr
}

func executeResourceDataCursorPage(ctx context.Context, session *interfaces.CursorSession,
	runner ResourceDataPageRunner) (*interfaces.ResourceDataQueryResult, error) {
	offset := session.PageOffset
	params := cloneResourceDataQueryParams(session.QueryParams)
	params.NeedTotal = session.QueryParams.NeedTotal && session.TotalCount == nil
	params.Paging = interfaces.PagingRequest{
		Mode:   interfaces.PagingModeSingle,
		Offset: offset,
		Limit:  session.PageLimit,
	}
	// 索引按 search_after 翻页，API 的 page 规则按 limit 换算页码。
	isAPI := session.PaginationCategory == interfaces.ResourceCategoryAPI
	usesLookahead := session.PaginationCategory != interfaces.ResourceCategoryIndex && !isAPI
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
	if session.TotalCount == nil && (isAPI || session.QueryParams.NeedTotal) {
		session.TotalCount = page.TotalCount
	}
	page.TotalCount = nil
	if session.QueryParams.NeedTotal {
		page.TotalCount = session.TotalCount
	}
	pageAdvance := len(entries)
	hasNext := len(entries) > session.PageLimit
	if session.ReadSession != nil {
		hasNext = page.HasMore
	} else if session.PaginationCategory == interfaces.ResourceCategoryIndex {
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
	if hasNext {
		if session.ReadSession == nil && usesLookahead {
			page.Entries = entries[:session.PageLimit]
			pageAdvance = len(page.Entries)
		}
		if session.ReadSession == nil {
			session.PageOffset += pageAdvance
		}
		if len(page.SearchAfter) > 0 {
			session.SearchAfter = append([]any(nil), page.SearchAfter...)
		}
	}
	if !sharedCursorSessions.completeResourceDataPage(session, hasNext) {
		return nil, CursorNotFoundError(ctx)
	}
	if hasNext {
		page.Paging = cursorPagingResponse(session)
	} else {
		page.Paging = &interfaces.PagingResponse{}
	}
	return page, nil
}

func nextAPIResourceCursorPage(ctx context.Context, session *interfaces.CursorSession, rows int) (int, bool, error) {
	advance := rows
	if session.ResourceDataAPIPageMode {
		advance = session.PageLimit
	}
	if session.QueryParams.FullIndexBuild {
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
		startOffset := int64(session.QueryParams.Paging.Offset)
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
		HasMore:    page.HasMore,
	}, nil
}

// BindResourceDataIndexRead 记录首屏打开的索引。调用方持有会话锁，管理器锁保护并发续页中的索引绑定校验。
func BindResourceDataIndexRead(session *interfaces.CursorSession, stream interfaces.QueryPageSession, connector interfaces.Connector,
	catalog *interfaces.Catalog, indexName, indexStatus string) {
	sharedCursorSessions.mu.Lock()
	defer sharedCursorSessions.mu.Unlock()
	session.ReadSession = stream
	session.ReadConnector = connector
	session.ReadIndexName = indexName
	session.ReadIndexStatus = indexStatus
	session.CatalogUpdateTime = catalog.UpdateTime
	session.ConnectorType = catalog.ConnectorType
}
