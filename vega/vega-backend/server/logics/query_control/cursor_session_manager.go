// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package query_control

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

type CursorSessionManager struct {
	mu                    sync.Mutex
	sessions              map[string]*interfaces.CursorSession
	pendingInvalidations  map[string]struct{}
	accountSessionCounts  map[interfaces.AccountInfo]int
	reclaimRequested      chan struct{}
	maxSessions           int
	maxSessionsPerAccount int
}

const defaultCursorMaxSessions = 1000
const defaultCursorMaxSessionsPerAccount = 100
const reclaimThreshold = 0.8

var sharedCursorSessions = NewCursorSessionManager(defaultCursorMaxSessions, defaultCursorMaxSessionsPerAccount)

// SharedCursorSessions returns the manager used by Raw Query and Resource Data.
func SharedCursorSessions() *CursorSessionManager {
	return sharedCursorSessions
}

// ConfigureCursorSessions applies the shared Raw Query and resource-data limits.
func ConfigureCursorSessions(maxSessions, maxSessionsPerAccount int) {
	sharedCursorSessions.configure(maxSessions, maxSessionsPerAccount)
}

func init() {
	go sharedCursorSessions.reclaimExpired(context.Background())
}

// NewCursorSessionManager creates a manager with independent cursor quotas.
func NewCursorSessionManager(maxSessions, maxSessionsPerAccount int) *CursorSessionManager {
	m := &CursorSessionManager{
		sessions:             make(map[string]*interfaces.CursorSession),
		pendingInvalidations: make(map[string]struct{}),
		accountSessionCounts: make(map[interfaces.AccountInfo]int),
		reclaimRequested:     make(chan struct{}, 1),
	}
	m.configure(maxSessions, maxSessionsPerAccount)
	return m
}

func (m *CursorSessionManager) configure(maxSessions, perAccount int) {
	if maxSessions <= 0 {
		maxSessions = defaultCursorMaxSessions
	}
	accountLimit := defaultCursorMaxSessionsPerAccount
	if perAccount > 0 {
		accountLimit = perAccount
	}
	if maxSessions > 1 && accountLimit >= maxSessions {
		accountLimit = maxSessions - 1
	}
	m.mu.Lock()
	m.maxSessions = maxSessions
	m.maxSessionsPerAccount = accountLimit
	m.mu.Unlock()
}

func (m *CursorSessionManager) register(session *interfaces.CursorSession) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if session.ID != "" {
		return 0, errCursorSessionAlreadyRegistered
	}
	if session.Owner.ID == "" {
		return 0, errCursorSessionForbidden
	}
	if len(m.sessions) >= m.maxSessions {
		m.requestReclaim()
		return 0, errCursorSessionLimitReached
	}
	owner := interfaces.AccountInfo{ID: session.Owner.ID, Type: session.Owner.Type}
	accountCount := m.accountSessionCounts[owner]
	if accountCount >= m.maxSessionsPerAccount {
		m.requestReclaim()
		return 0, errCursorAccountLimitReached
	}

	session.ID = uuid.NewV7().String()
	session.Owner = owner
	m.markPageSuccess(session)
	m.sessions[session.ID] = session
	m.accountSessionCounts[owner] = accountCount + 1
	globalThreshold := int(math.Ceil(float64(m.maxSessions) * reclaimThreshold))
	accountThreshold := int(math.Ceil(float64(m.maxSessionsPerAccount) * reclaimThreshold))
	if len(m.sessions) >= globalThreshold || accountCount+1 >= accountThreshold {
		m.requestReclaim()
	}
	return len(m.sessions), nil
}

// Create registers a SQL or DSL cursor for the current account.
func (m *CursorSessionManager) Create(ctx context.Context, catalogID string, resourceIDs []string,
	limit, keepAliveSec, queryTimeoutSec int) (*interfaces.CursorSession, error) {
	session, err := m.create(cursorOwner(ctx), catalogID, resourceIDs, limit, keepAliveSec, queryTimeoutSec)
	if err != nil {
		return nil, cursorSessionCreateError(ctx, err)
	}
	return session, nil
}

func (m *CursorSessionManager) create(owner interfaces.AccountInfo, catalogID string, resourceIDs []string, limit, keepAliveSec, queryTimeoutSec int) (*interfaces.CursorSession, error) {
	session := newQueryCursor(owner, catalogID, limit, keepAliveSec, queryTimeoutSec)
	for _, id := range resourceIDs {
		if _, exists := session.ResourceStates[id]; !exists {
			session.RequestedResourceIDs = append(session.RequestedResourceIDs, id)
			session.ResourceStates[id] = interfaces.CursorResourceState{}
		}
	}
	if err := m.registerQueryCursor(session); err != nil {
		return nil, err
	}
	return session, nil
}

// NewQueryCursor 创建首屏执行状态，登记前不会分配游标或占用配额。
func NewQueryCursor(ctx context.Context, catalogID string, paging interfaces.PagingRequest, timeoutSec int) (*interfaces.CursorSession, error) {
	owner := cursorOwner(ctx)
	if owner.ID == "" {
		return nil, cursorSessionCreateError(ctx, errCursorSessionForbidden)
	}
	return newQueryCursor(owner, catalogID, paging.Limit, paging.KeepAliveSec, timeoutSec), nil
}

func newQueryCursor(owner interfaces.AccountInfo, catalogID string, limit, keepAliveSec, queryTimeoutSec int) *interfaces.CursorSession {
	if keepAliveSec == 0 {
		keepAliveSec = interfaces.DefaultCursorKeepAliveSec
	}
	return &interfaces.CursorSession{
		Owner:           owner,
		CatalogID:       catalogID,
		ResourceStates:  make(map[string]interfaces.CursorResourceState),
		EntryPoint:      interfaces.CursorEntryPointRawQuery,
		QueryFormat:     interfaces.QueryFormatSQL,
		PageLimit:       limit,
		KeepAliveSec:    keepAliveSec,
		QueryTimeoutSec: queryTimeoutSec,
	}
}

// RegisterQueryCursor 申请游标配额并发布已准备好的查询会话。
func (m *CursorSessionManager) RegisterQueryCursor(ctx context.Context, session *interfaces.CursorSession) error {
	if err := m.registerQueryCursor(session); err != nil {
		return cursorSessionCreateError(ctx, err)
	}
	return nil
}

func (m *CursorSessionManager) registerQueryCursor(session *interfaces.CursorSession) error {
	activeSessionsLen, err := m.register(session)
	if err != nil {
		return err
	}
	logger.Debugf("Cursor session created: catalog_id=%s, query_format=%s, active_sessions_len=%d", session.CatalogID, session.QueryFormat, activeSessionsLen)
	return nil
}

func (m *CursorSessionManager) createResourceData(owner interfaces.AccountInfo, resource, source *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (*interfaces.CursorSession, error) {
	keepAliveSec := params.Paging.KeepAliveSec
	if keepAliveSec == 0 {
		keepAliveSec = interfaces.DefaultCursorKeepAliveSec
	}
	states := map[string]interfaces.CursorResourceState{
		resource.ID: {UpdateTime: resource.UpdateTime, Category: resource.Category},
	}
	if source != nil && source.ID != resource.ID {
		states[source.ID] = interfaces.CursorResourceState{
			UpdateTime: source.UpdateTime,
			Category:   source.Category,
		}
	}
	session := &interfaces.CursorSession{
		Owner:                owner,
		EntryPoint:           interfaces.CursorEntryPointResourceData,
		CatalogID:            resource.CatalogID,
		RequestedResourceIDs: []string{resource.ID},
		ResourceStates:       states,
		QueryParams:          cloneResourceDataQueryParams(params),
		PaginationCategory:   resource.Category,
		PageLimit:            params.Paging.Limit,
		KeepAliveSec:         keepAliveSec,
	}
	activeSessionsLen, err := m.register(session)
	if err != nil {
		return nil, err
	}
	logger.Debugf("Cursor session created: catalog_id=%s, query_format=resource_data, active_sessions_len=%d", session.CatalogID, activeSessionsLen)
	return session, nil
}

func cloneResourceDataQueryParams(params *interfaces.ResourceDataQueryParams) *interfaces.ResourceDataQueryParams {
	copy := *params
	copy.Sort = append([]*interfaces.SortField(nil), params.Sort...)
	copy.OutputFields = append([]string(nil), params.OutputFields...)
	copy.GroupBy = append([]*interfaces.GroupByItem(nil), params.GroupBy...)
	return &copy
}

// reclaimExpired runs a single sweep after a wake-up or periodic tick.
func (m *CursorSessionManager) reclaimExpired(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.reclaimRequested:
		}
		m.closeExpiredSessions(time.Now().Unix())
	}
}

func (m *CursorSessionManager) requestReclaim() {
	select {
	case m.reclaimRequested <- struct{}{}:
	default:
	}
}

// Acquire locks a cursor owned by the current account. On a busy error the
// returned session may be used to inspect its immutable binding.
func (m *CursorSessionManager) Acquire(ctx context.Context, cursor string) (*interfaces.CursorSession, error) {
	session, err := m.acquireForOwner(cursor, cursorOwner(ctx))
	return queryCursorAcquisitionResult(ctx, session, err)
}

// acquireForOwner locks the owner's cursor. When it returns a busy error with a
// session, the caller may inspect only fields that are immutable after registration.
func (m *CursorSessionManager) acquireForOwner(cursor string, owner interfaces.AccountInfo) (*interfaces.CursorSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acquireForOwnerLocked(cursor, owner)
}

func (m *CursorSessionManager) acquireResourceDataForOwner(cursor string, owner interfaces.AccountInfo,
	resource, source *interfaces.Resource) (*interfaces.CursorSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, err := m.acquireForOwnerLocked(cursor, owner)
	// 忙状态下使用已固定的绑定，在同一把锁内登记失效，避免读取者先换发游标。
	if errors.Is(err, errCursorSessionBusy) && matchesResourceDataResource(session, resource.ID) &&
		hasBoundResourceDataSource(session) &&
		(resourceDataCursorBindingChanged(session, resource, source) || resourceDataReadIndexChanged(session, resource, source)) {
		m.pendingInvalidations[cursor] = struct{}{}
		return nil, errCursorSessionNotFound
	}
	return session, err
}

func (m *CursorSessionManager) acquireForOwnerLocked(cursor string, owner interfaces.AccountInfo) (*interfaces.CursorSession, error) {
	if owner.ID == "" {
		return nil, errCursorSessionForbidden
	}
	session := m.sessions[cursor]
	if session == nil {
		return nil, errCursorSessionNotFound
	}
	if err := m.checkCursorOwner(session, owner); err != nil {
		return nil, err
	}
	if err := m.lockActiveSession(session); err != nil {
		if errors.Is(err, errCursorSessionBusy) {
			return session, err
		}
		return nil, err
	}
	return session, nil
}

func (m *CursorSessionManager) checkCursorOwner(session *interfaces.CursorSession, owner interfaces.AccountInfo) error {
	if session.Owner == owner {
		return nil
	}
	if time.Now().Unix() >= atomic.LoadInt64(&session.ExpiresAtSec) {
		m.requestReclaim()
		return errCursorSessionNotFound
	}
	return errCursorSessionForbidden
}

// 调用方持有管理器锁。成功时由调用方释放会话锁。
func (m *CursorSessionManager) lockActiveSession(session *interfaces.CursorSession) error {
	if session == nil {
		return errCursorSessionNotFound
	}
	locked := session.TryLock()
	if time.Now().Unix() >= atomic.LoadInt64(&session.ExpiresAtSec) {
		m.requestReclaim()
		if locked {
			session.Unlock()
		}
		return errCursorSessionNotFound
	}
	if !locked {
		return errCursorSessionBusy
	}
	return nil
}

// Release unlocks a cursor after the current request finishes.
func (m *CursorSessionManager) Release(session *interfaces.CursorSession) {
	if !canInvalidateResourceDataSnapshot(session) {
		session.Unlock()
		return
	}
	m.mu.Lock()
	invalidated := m.removeInvalidatedResourceDataCursorLocked(session)
	// 在释放管理器锁前结束占用，避免此处与新的失效通知之间遗漏清理。
	session.Unlock()
	m.mu.Unlock()
	if invalidated {
		closeCursorResources(session)
	}
}

func (m *CursorSessionManager) invalidateBoundResourceDataCursor(owner interfaces.AccountInfo, resourceID, cursor string,
	captured *interfaces.CursorSession) {
	if owner.ID == "" {
		return
	}
	m.mu.Lock()
	if captured != nil {
		cursor = captured.ID
	}
	session := m.sessions[cursor]
	if session == nil || session.Owner != owner ||
		!matchesResourceDataResource(session, resourceID) || !canInvalidateResourceDataSnapshot(session) {
		m.mu.Unlock()
		return
	}
	if captured != nil && session != captured {
		m.mu.Unlock()
		return
	}
	if !session.TryLock() {
		// 当前读取者持有会话锁，由它在取页结束后释放快照。
		m.pendingInvalidations[cursor] = struct{}{}
		m.mu.Unlock()
		return
	}
	hasSnapshot := session.ReadSession != nil
	if hasSnapshot {
		m.removeLocked(cursor)
	}
	session.Unlock()
	m.mu.Unlock()
	if hasSnapshot {
		closeCursorResources(session)
	}
}

// 调用方同时持有管理器锁和会话锁，检查读取者是否创建了需要释放的快照。
func (m *CursorSessionManager) removeInvalidatedResourceDataCursorLocked(session *interfaces.CursorSession) bool {
	if _, pending := m.pendingInvalidations[session.ID]; !pending {
		return false
	}
	if session.ReadSession == nil {
		delete(m.pendingInvalidations, session.ID)
		return false
	}
	_, removed := m.removeLocked(session.ID)
	return removed
}

// Remove discards a cursor and closes its source session.
func (m *CursorSessionManager) Remove(cursor string) {
	m.mu.Lock()
	session, ok := m.removeLocked(cursor)
	m.mu.Unlock()
	if ok {
		closeCursorResources(session)
	}
}

// Finish closes the cursor after the last page.
func (m *CursorSessionManager) Finish(cursor string) {
	m.mu.Lock()
	session, ok := m.removeLocked(cursor)
	activeSessions := len(m.sessions)
	m.mu.Unlock()
	if ok {
		closeCursorResources(session)
		logger.Debugf("Cursor session closed at final page: catalog_id=%s, active_sessions=%d", session.CatalogID, activeSessions)
	}
}

func (m *CursorSessionManager) closeForAccount(owner interfaces.AccountInfo, cursor string) error {
	m.mu.Lock()
	session, ok := m.sessions[cursor]
	if !ok {
		m.mu.Unlock()
		return errCursorSessionNotFound
	}
	if err := m.checkCursorOwner(session, owner); err != nil {
		m.mu.Unlock()
		return err
	}
	if err := m.lockActiveSession(session); err != nil {
		m.mu.Unlock()
		return err
	}
	defer session.Unlock()
	m.removeLocked(cursor)
	m.mu.Unlock()
	closeCursorResources(session)
	return nil
}

// closeCursorResources 在移除会话后调用；网络资源清理不持有会话管理器的全局锁。
func closeCursorResources(session *interfaces.CursorSession) {
	if session.ReadSession != nil {
		if err := session.ReadSession.Close(); err != nil {
			logger.Warnf("Failed to close source query page session")
		}
	}
	if session.ReadConnector != nil {
		_ = session.ReadConnector.Close(context.Background())
	}
}

func cursorOwner(ctx context.Context) interfaces.AccountInfo {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	return interfaces.AccountInfo{ID: account.ID, Type: account.Type}
}

// CloseCursorSession releases a cursor owned by the calling account.
func CloseCursorSession(ctx context.Context, cursor string) error {
	return sharedCursorSessions.CloseCursorSession(ctx, cursor)
}

// CloseCursorSession releases a cursor owned by the calling account.
func (m *CursorSessionManager) CloseCursorSession(ctx context.Context, cursor string) error {
	owner := cursorOwner(ctx)
	if owner.ID == "" {
		return cursorOwnerMismatch(ctx)
	}
	err := m.closeForAccount(owner, cursor)
	switch {
	case errors.Is(err, errCursorSessionNotFound):
		return CursorNotFoundError(ctx)
	case errors.Is(err, errCursorSessionForbidden):
		return cursorOwnerMismatch(ctx)
	case errors.Is(err, errCursorSessionBusy):
		return cursorInUseError(ctx)
	default:
		return err
	}
}

// ExtendCursor renews the lease for a successful page that keeps the same token.
func (m *CursorSessionManager) ExtendCursor(session *interfaces.CursorSession) *interfaces.PagingResponse {
	m.markPageSuccess(session)
	return cursorPagingResponse(session)
}

// ActiveCount reports the number of sessions occupying cursor quotas.
func (m *CursorSessionManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// CloseIdleSessions releases every idle session. Requests currently reading a
// page remain responsible for their own session.
func (m *CursorSessionManager) CloseIdleSessions() {
	m.closeExpiredSessions(math.MaxInt64)
}

func (m *CursorSessionManager) markPageSuccess(session *interfaces.CursorSession) {
	atomic.StoreInt64(&session.ExpiresAtSec, time.Now().Unix()+int64(session.KeepAliveSec))
}

// 调用方持有会话锁。在同一把管理器锁内检查失效，再结束会话或换发游标。
func (m *CursorSessionManager) completeResourceDataPage(session *interfaces.CursorSession, hasNext bool) bool {
	m.mu.Lock()
	if m.removeInvalidatedResourceDataCursorLocked(session) {
		m.mu.Unlock()
		closeCursorResources(session)
		return false
	}
	if !hasNext {
		closedSession, removed := m.removeLocked(session.ID)
		activeSessions := len(m.sessions)
		m.mu.Unlock()
		if removed {
			closeCursorResources(closedSession)
			logger.Debugf("Cursor session closed at final page: catalog_id=%s, active_sessions=%d", closedSession.CatalogID, activeSessions)
		}
		return true
	}
	nextCursor := uuid.NewV7().String()
	delete(m.sessions, session.ID)
	session.ID = nextCursor
	m.sessions[nextCursor] = session
	m.mu.Unlock()
	m.markPageSuccess(session)
	return true
}

func (m *CursorSessionManager) removeLocked(cursor string) (*interfaces.CursorSession, bool) {
	session, ok := m.sessions[cursor]
	if !ok {
		return nil, false
	}
	delete(m.sessions, cursor)
	delete(m.pendingInvalidations, cursor)
	owner := session.Owner
	if count := m.accountSessionCounts[owner]; count > 1 {
		m.accountSessionCounts[owner] = count - 1
	} else {
		delete(m.accountSessionCounts, owner)
	}
	return session, true
}

func (m *CursorSessionManager) closeExpiredSessions(nowSec int64) {
	var expired []*interfaces.CursorSession
	m.mu.Lock()
	for id, session := range m.sessions {
		// A page execution holds the session lock. Do not remove a session until that
		// execution finishes, otherwise it can return an unresolvable cursor.
		if !session.TryLock() {
			continue
		}
		if nowSec >= atomic.LoadInt64(&session.ExpiresAtSec) {
			m.removeLocked(id)
			expired = append(expired, session)
			logger.Debugf("Cursor session expired: catalog_id=%s, active_sessions=%d", session.CatalogID, len(m.sessions))
		}
		session.Unlock()
	}
	m.mu.Unlock()

	for _, session := range expired {
		closeCursorResources(session)
	}
}

func cursorPagingResponse(session *interfaces.CursorSession) *interfaces.PagingResponse {
	nextCursor := session.ID
	expiresAt := atomic.LoadInt64(&session.ExpiresAtSec)
	return &interfaces.PagingResponse{NextCursor: &nextCursor, ExpiresAtSec: &expiresAt}
}
