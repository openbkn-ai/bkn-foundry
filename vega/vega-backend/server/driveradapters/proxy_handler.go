// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"go.opentelemetry.io/otel/trace"
)

var trustedProxyContextHeaders = []string{
	interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID,
	interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE,
}

type proxyReadAuditEvent struct {
	CallerID         string   `json:"caller_id"`
	CallerType       string   `json:"caller_type"`
	ProxyAccountID   string   `json:"proxy_account_id"`
	ProxyAccountType string   `json:"proxy_account_type,omitempty"`
	ResourceType     string   `json:"target_resource_type"`
	ResourceID       string   `json:"target_resource_id"`
	ResourceIDs      []string `json:"target_resource_ids,omitempty"`
	Operation        string   `json:"operation"`
	RequestID        string   `json:"request_id,omitempty"`
	TraceID          string   `json:"trace_id,omitempty"`
	Decision         string   `json:"decision"`
	Reason           string   `json:"reason,omitempty"`
}

type proxyReadAuditRecorder interface {
	RecordProxyRead(context.Context, proxyReadAuditEvent)
}

type proxyReadAuditLogger struct{}

// GetResourcesByProxy 使用代理账号读取资源详情。
func (r *restHandler) GetResourcesByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	if err != nil {
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, interfaces.OPERATION_TYPE_VIEW_DETAIL, parseRawIDs(c.Param("id"))...)
		return
	}
	c.Request = c.Request.WithContext(ctx)
	resourceIDs, err := r.getResources(c, caller)
	r.auditProxyResourceResult(c.Request.Context(), interfaces.OPERATION_TYPE_VIEW_DETAIL, resourceIDs, err)
}

// GetResourceSchemaByProxy 使用代理账号读取资源 Schema。
func (r *restHandler) GetResourceSchemaByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	if err != nil {
		operation := strings.TrimSpace(c.DefaultQuery("operation", interfaces.OPERATION_TYPE_VIEW_DETAIL))
		if operation != interfaces.OPERATION_TYPE_VIEW_DETAIL && operation != interfaces.OPERATION_TYPE_QUERY_DATA {
			operation = ""
		}
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, operation, c.Param("id"))
		return
	}
	c.Request = c.Request.WithContext(ctx)
	r.getResourceSchema(c, caller)
}

// PostResourceDataByProxy 使用代理账号处理资源数据。
func (r *restHandler) PostResourceDataByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	override := strings.ToUpper(c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE))
	if err != nil {
		var operation string
		switch override {
		case http.MethodGet:
			operation = interfaces.OPERATION_TYPE_QUERY_DATA
		case http.MethodPost, http.MethodDelete:
			operation = interfaces.OPERATION_TYPE_DATA_WRITE
		}
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, operation, c.Param("id"))
		return
	}
	c.Request = c.Request.WithContext(ctx)
	err = r.postResourceData(c, caller)
	if override == http.MethodGet {
		r.auditProxyResourceResult(c.Request.Context(), interfaces.OPERATION_TYPE_QUERY_DATA, []string{c.Param("id")}, err)
	}
}

// PutResourceDataDocByProxy 使用代理账号写入数据集文档。
func (r *restHandler) PutResourceDataDocByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	if err != nil {
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, interfaces.OPERATION_TYPE_DATA_WRITE, c.Param("id"))
		return
	}
	c.Request = c.Request.WithContext(ctx)
	r.putResourceDataDoc(c, caller)
}

// DeleteResourceDataByProxy 使用代理账号按 ID 删除数据集文档。
func (r *restHandler) DeleteResourceDataByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	if err != nil {
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, interfaces.OPERATION_TYPE_DATA_WRITE, c.Param("id"))
		return
	}
	c.Request = c.Request.WithContext(ctx)
	r.deleteResourceData(c, caller)
}

// CloseCursorByProxy 以原调用者身份关闭游标。
func (r *restHandler) CloseCursorByProxy(c *gin.Context) {
	r.closeCursor(c, visitor.GenerateVisitor(c))
}

// RawQueryByProxy 使用代理账号执行资源查询。
func (r *restHandler) RawQueryByProxy(c *gin.Context) {
	caller, callerAccount, proxyAccount := proxyRequestAccounts(c)
	ctx, err := r.authorizeProxyAccount(c.Request.Context(), callerAccount, proxyAccount)
	if err != nil {
		r.replyProxyAuthorizationError(c, callerAccount, proxyAccount, err, interfaces.OPERATION_TYPE_QUERY_DATA)
		return
	}
	c.Request = c.Request.WithContext(ctx)
	resourceIDs, err := r.rawQuery(c, caller)
	r.auditProxyResourceResult(c.Request.Context(), interfaces.OPERATION_TYPE_QUERY_DATA, resourceIDs, err)
}

func proxyRequestAccounts(c *gin.Context) (caller hydra.Visitor, callerAccount, proxyAccount interfaces.AccountInfo) {
	caller = visitor.GenerateVisitor(c)
	callerAccount = interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	proxyAccount = interfaces.AccountInfo{
		ID:   strings.TrimSpace(c.GetHeader(interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID)),
		Type: strings.TrimSpace(c.GetHeader(interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE)),
	}
	return caller, callerAccount, proxyAccount
}

// authorizeProxyAccount 校验代理账号，并在成功时将调用方和代理账号写入上下文。
func (r *restHandler) authorizeProxyAccount(ctx context.Context, callerAccount, proxyAccount interfaces.AccountInfo) (context.Context, error) {
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, callerAccount)
	if err := r.validateProxyAccount(ctx, callerAccount, proxyAccount); err != nil {
		return nil, err
	}
	return interfaces.WithProxyAccount(ctx, proxyAccount), nil
}

func (r *restHandler) replyProxyAuthorizationError(c *gin.Context, callerAccount, proxyAccount interfaces.AccountInfo, err error, operation string, resourceIDs ...string) {
	ctx := context.WithValue(c.Request.Context(), interfaces.ACCOUNT_INFO_KEY, callerAccount)
	r.recordProxyResourceDecision(ctx, proxyAccount, operation, resourceIDs, proxyReadFailureReason(err))
	code, status := httperrors.PublicError_Forbidden, http.StatusForbidden
	if isProxyAuthorizationUnavailable(err) {
		code, status = httperrors.PublicError_ServiceUnavailable, http.StatusServiceUnavailable
	}
	rest.ReplyError(c, httperrors.NewHTTPError(ctx, status, code))
	c.Abort()
}

func (r *restHandler) validateProxyAccount(ctx context.Context, caller, proxy interfaces.AccountInfo) error {
	if caller.ID == "" || caller.Type == "" || proxy.ID == "" || proxy.Type == "" {
		return interfaces.ErrProxyAuthorizationDenied
	}

	if proxy.Type == interfaces.ACCESSOR_TYPE_USER {
		return nil
	}
	if proxy.Type != interfaces.ProxyAccountTypeApp || proxy.ID == interfaces.ADMIN_ACCOUNT_ID {
		return interfaces.ErrProxyAuthorizationDenied
	}
	_, err := r.pas.GetManagedProxy(ctx, proxy.ID)
	return err
}

func (r *restHandler) rejectProxyHeaders(c *gin.Context) {
	if hasProxyReadHeaders(c.Request.Header) {
		ctx := c.Request.Context()
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
		c.Abort()
		return
	}
	c.Next()
}

func (proxyReadAuditLogger) RecordProxyRead(_ context.Context, event proxyReadAuditEvent) {
	encoded, err := jsoncodec.MarshalString(event)
	if err != nil {
		logger.Errorf("marshal proxy read audit failed: %v", err)
		return
	}
	logger.Infof("proxy read authorization audit: %s", encoded)
}

func hasProxyReadHeaders(headers http.Header) bool {
	for _, name := range trustedProxyContextHeaders {
		if len(headers.Values(name)) > 0 {
			return true
		}
	}
	return false
}

// stripProxyInternalHeaders 从公开路由移除内部代理账号。
func (r *restHandler) stripProxyInternalHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, header := range trustedProxyContextHeaders {
			c.Request.Header.Del(header)
		}
		c.Next()
	}
}

// checkResourcePermission 共享资源权限检查，并记录代理授权结果。
func (r *restHandler) checkResourcePermission(ctx context.Context, resourceID, operation string) error {
	err := r.rs.CheckResourcePermission(ctx, resourceID, operation)
	proxy, ok := interfaces.ProxyAccountFromContext(ctx)
	if !ok {
		return err
	}
	reason := proxyReadFailureReason(err)
	r.recordProxyResourceDecision(ctx, proxy, operation, []string{resourceID}, reason)
	return err
}

func proxyResourceHTTPError(ctx context.Context, err error, internalErrorCode string) *httperrors.HTTPError {
	if isProxyAuthorizationUnavailable(err) {
		if _, proxied := interfaces.ProxyAccountFromContext(ctx); proxied {
			return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, httperrors.PublicError_ServiceUnavailable)
		}
	}
	return httpErrorOrInternal(ctx, err, internalErrorCode)
}

func isProxyAuthorizationUnavailable(err error) bool {
	if errors.Is(err, interfaces.ErrProxyAuthorizationUnavailable) {
		return true
	}
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr == nil {
		return false
	}
	switch httpErr.ErrorCode {
	case verrors.VegaBackend_InternalError_CheckPermissionFailed, verrors.VegaBackend_InternalError_FilterResourcesFailed:
		return true
	default:
		return false
	}
}

func proxyReadFailureReason(err error) string {
	if err == nil {
		return ""
	}
	if isProxyAuthorizationUnavailable(err) {
		return "authorization_unavailable"
	}
	if errors.Is(err, interfaces.ErrProxyAuthorizationDenied) {
		return "proxy_or_policy_denied"
	}
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		switch httpErr.ErrorCode {
		case verrors.VegaBackend_Resource_SourceReadForbidden:
			return "source_read_forbidden"
		case httperrors.PublicError_Forbidden:
			return "proxy_or_policy_denied"
		}
	}
	return "request_failed"
}

func (r *restHandler) auditProxyResourceResult(ctx context.Context, operation string, resourceIDs []string, err error) {
	if proxy, ok := interfaces.ProxyAccountFromContext(ctx); ok {
		r.recordProxyResourceDecision(ctx, proxy, operation, resourceIDs, proxyReadFailureReason(err))
	}
}

func (r *restHandler) recordProxyResourceDecision(ctx context.Context, proxy interfaces.AccountInfo, operation string, resourceIDs []string, reason string) {
	caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	event := proxyReadAuditEvent{
		CallerID:         caller.ID,
		CallerType:       caller.Type,
		ProxyAccountID:   proxy.ID,
		ProxyAccountType: proxy.Type,
		ResourceType:     interfaces.AUTH_RESOURCE_TYPE_RESOURCE,
		Operation:        operation,
		Decision:         "allow",
		Reason:           reason,
	}
	if reason != "" {
		event.Decision = "deny"
	}
	if len(resourceIDs) == 1 {
		event.ResourceID = resourceIDs[0]
	} else {
		event.ResourceIDs = resourceIDs
	}
	r.recordProxyReadAudit(ctx, event)
}

func (r *restHandler) recordProxyReadAudit(ctx context.Context, event proxyReadAuditEvent) {
	recorder := r.proxyAuditRecorder
	if recorder == nil {
		recorder = proxyReadAuditLogger{}
	}
	traceContext, _ := common.GetTraceContextFromCtx(ctx)
	spanContext := trace.SpanContextFromContext(ctx)
	traceID := ""
	if spanContext.IsValid() {
		traceID = spanContext.TraceID().String()
	}
	event.RequestID = traceContext.RequestID
	event.TraceID = traceID
	recorder.RecordProxyRead(ctx, event)
}
