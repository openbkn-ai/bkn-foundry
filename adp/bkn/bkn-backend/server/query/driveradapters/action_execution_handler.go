// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/visitor"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// CheckActionFactsByIn accepts only the configured governance application.
// The request is read-only and returns no target data.
func (r *restHandler) CheckActionFactsByIn(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	caller, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	trustedClient := os.Getenv("GOVERNANCE_FACTS_CLIENT_ID")
	if trustedClient == "" || caller.Type != hydra.VisitorType_App || caller.ClientID != trustedClient {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
		return
	}
	check := interfaces.ActionFactCheck{}
	if err := common.BindJSON(c.Request.Body, &check); err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter))
		return
	}
	if check.Initiator == "" || strings.TrimSpace(check.Initiator) != check.Initiator || len(check.Initiator) > 128 {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter))
		return
	}
	// Only the authenticated governance application may assert the saved plan
	// initiator. Model/data permissions and row filters run as that user.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: check.Initiator, Type: string(hydra.VisitorType_User)})
	check.KNID = c.Param("kn_id")
	check.ActionTypeID = c.Param("at_id")
	if err := r.ass.CheckActionFacts(ctx, &check); err != nil {
		if httpErr, ok := err.(*httperrors.HTTPError); ok {
			rest.ReplyError(c, httpErr)
		} else {
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, oerrors.OntologyQuery_ActionExecution_GovernanceUnavailable))
		}
		return
	}
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// GetActionGovernanceDigestByEx returns the published-definition digest a
// caller needs to bind an action governance plan before execution.
func (r *restHandler) GetActionGovernanceDigestByEx(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}

	accountInfo := interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	knID, atID := c.Param("kn_id"), c.Param("at_id")
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("at_id").String(atID),
	)

	digest, err := r.ass.ActionGovernanceDigest(ctx, knID, atID)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError).
				WithErrorDetails(err.Error())
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]string{"definition_digest": digest})
}

// CheckActionExecutionByIn verifies the current internal caller against the
// trusted action execution dependencies without reading or executing data.
func (r *restHandler) CheckActionExecutionByIn(c *gin.Context) {
	requestVisitor := visitor.GenerateVisitor(c)
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: requestVisitor.ID, Type: string(requestVisitor.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	req := interfaces.ActionExecutionRequest{}
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error()))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	req.KNID = c.Param("kn_id")
	req.ActionTypeID = c.Param("at_id")
	req.Branch = c.DefaultQuery("branch", interfaces.MAIN_BRANCH)

	if err := r.ass.CheckActionExecution(ctx, &req); err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError).
				WithErrorDetails(err.Error())
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// ExecuteActionByIn handles action execution request (internal)
func (r *restHandler) ExecuteActionByIn(c *gin.Context) {
	logger.Debug("Handler ExecuteActionByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.executeAction(c, visitor, true)
}

// ExecuteActionByEx handles action execution request (external)
func (r *restHandler) ExecuteActionByEx(c *gin.Context) {
	logger.Debug("Handler ExecuteActionByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.executeAction(c, visitor, false)
}

// executeAction handles the action execution request. internal marks the internal route, the
// only one a record-event action's schedule runs it on.
func (r *restHandler) executeAction(c *gin.Context, visitor hydra.Visitor, internal bool) {
	logger.Debug("Handler ExecuteAction Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	// A Function-backed action reads BKN as this caller.
	ctx = interfaces.WithCallerRuntimeCredential(ctx, actionCallerRuntimeCredential(c, visitor))

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))
	otellog.LogInfo(ctx, fmt.Sprintf("Action execution request: [%s]", observabilityRoute(c)))

	// Get path parameters
	knID := c.Param("kn_id")
	atID := c.Param("at_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("at_id").String(atID),
		attr.Key("branch").String(branch),
	)

	// Bind request body
	req := interfaces.ActionExecutionRequest{}
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error()))

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	req.KNID = knID
	req.Branch = branch
	req.ActionTypeID = atID
	req.Internal = internal
	result, err := r.runAction(ctx, &req)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError).
				WithErrorDetails(err.Error())
		}

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusAccepted)
	logger.Debugf("ExecuteAction completed in %dms", time.Since(startTime).Milliseconds())
	rest.ReplyOK(c, http.StatusAccepted, result)
}

// runAction starts the execution of an addressed and bound request. Only the internal route may
// claim the platform's handling of an event.
func (r *restHandler) runAction(ctx context.Context, req *interfaces.ActionExecutionRequest) (*interfaces.ActionExecutionResponse, error) {
	if (req.TriggerType == interfaces.TriggerTypeEvent && !req.Internal) ||
		(len(req.InputBindings) > 0 && req.TriggerType != interfaces.TriggerTypeEvent) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails("trigger_type event and input_bindings are the platform's handling of an event; a caller cannot claim them")
	}
	if err := resolveActionBKNContext(ctx, req); err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(err.Error())
	}
	// Target requirements depend on operation_config; missing object or relation
	// targets are rejected by the scheduler before external invocation.
	return r.ass.ExecuteAction(ctx, req)
}

// GetActionExecutionByIn handles get execution status request (internal)
func (r *restHandler) GetActionExecutionByIn(c *gin.Context) {
	logger.Debug("Handler GetActionExecutionByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.GetActionExecution(c, visitor, true)
}

// GetActionExecutionByEx handles get execution status request (external)
func (r *restHandler) GetActionExecutionByEx(c *gin.Context) {
	logger.Debug("Handler GetActionExecutionByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.GetActionExecution(c, visitor, false)
}

// GetActionExecution handles the get execution status request
func (r *restHandler) GetActionExecution(c *gin.Context, visitor hydra.Visitor, includeProxyContext bool) {
	logger.Debug("Handler GetActionExecution Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Get path parameters
	knID := c.Param("kn_id")
	executionID := c.Param("execution_id")
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("execution_id").String(executionID),
	)
	if !includeProxyContext && !r.authorizeActionLogRead(ctx, c, span, knID) {
		return
	}

	// Get execution
	result, err := r.ass.GetExecution(ctx, knID, executionID)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError).
				WithErrorDetails(err.Error())
		}

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debugf("GetActionExecution completed in %dms", time.Since(startTime).Milliseconds())
	if !includeProxyContext {
		result = redactActionExecutionProxyContext(result)
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) authorizeActionLogRead(ctx context.Context, c *gin.Context, span trace.Span, knID string) bool {
	var err error
	if r.actionReadPermissions == nil {
		err = fmt.Errorf("action log permission service is not configured")
	} else {
		err = r.actionReadPermissions.RequirePermissions(ctx, []interfaces.PermissionRequirement{{
			ResourceType: interfaces.PermissionResourceTypeKnowledgeNetwork,
			ResourceID:   knID,
			Operation:    interfaces.PermissionOperationViewDetail,
		}})
	}
	if err == nil {
		return true
	}
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		httpErr = httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable,
			oerrors.OntologyQuery_InternalError_CheckPermissionFailed).WithErrorDetails(err.Error())
	}
	oteltrace.AddHttpAttrs4HttpError(span, httpErr)
	rest.ReplyError(c, httpErr)
	return false
}

// QueryActionLogsByIn handles query action logs request (internal)
func (r *restHandler) QueryActionLogsByIn(c *gin.Context) {
	logger.Debug("Handler QueryActionLogsByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.QueryActionLogs(c, visitor, true)
}

// QueryActionLogsByEx handles query action logs request (external)
func (r *restHandler) QueryActionLogsByEx(c *gin.Context) {
	logger.Debug("Handler QueryActionLogsByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.QueryActionLogs(c, visitor, false)
}

// QueryActionLogs handles the query action logs request (GET with query parameters)
func (r *restHandler) QueryActionLogs(c *gin.Context, visitor hydra.Visitor, includeProxyContext bool) {
	logger.Debug("Handler QueryActionLogs Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))
	otellog.LogInfo(ctx, fmt.Sprintf("Action log query parameters: [%s]", observabilityRoute(c)))

	// Get path parameters
	knID := c.Param("kn_id")
	span.SetAttributes(attr.Key("kn_id").String(knID))
	if !includeProxyContext && !r.authorizeActionLogRead(ctx, c, span, knID) {
		return
	}

	// Bind query parameters
	query := interfaces.ActionLogQuery{}
	if err := c.ShouldBindQuery(&query); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error()))

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	query.KNID = knID
	query.ObjectTypeID = strings.TrimSpace(query.ObjectTypeID)
	query.TargetKey = strings.TrimSpace(query.TargetKey)
	if query.TargetKey != "" && query.ObjectTypeID == "" {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails("target_key needs object_type_id: a key names an object only within its object type")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if utf8.RuneCountInString(query.TargetKey) > maxActionLogTargetKeyLength {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("target_key exceeds %d characters", maxActionLogTargetKeyLength))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	keyword, err := normalizeActionLogKeyword(query.Keyword)
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(err.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	query.Keyword = keyword

	// Convert GET query params to internal format
	if query.StartTimeFrom > 0 || query.StartTimeTo > 0 {
		query.StartTimeRange = []int64{query.StartTimeFrom, query.StartTimeTo}
	}

	searchAfter, err := parseSearchAfterQuery(query.SearchAfterStr)
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails("invalid search_after cursor")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	query.SearchAfter = searchAfter

	// The two pagination strategies are mutually exclusive: OpenSearch rejects a non-zero from
	// together with search_after, so reject the combination here instead of letting it come back
	// as an opaque search_phase_execution_exception behind a 500.
	if len(query.SearchAfter) > 0 && query.Offset > 0 {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails("offset and search_after cannot be used together; drop offset when paging with a cursor")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Set default limit
	if query.Limit <= 0 {
		query.Limit = 20
	}
	if query.Limit > 1000 {
		query.Limit = 1000
	}

	// Query executions
	result, err := r.als.QueryExecutions(ctx, &query)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_ActionExecution_QueryExecutionsFailed).
				WithErrorDetails(err.Error())
		}

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	if !includeProxyContext {
		result = redactActionExecutionListProxyContext(result)
	}
	if result != nil {
		executions := make([]*interfaces.ActionExecution, len(result.Entries))
		for i := range result.Entries {
			executions[i] = &result.Entries[i]
		}
		r.nameExecutors(ctx, executions...)
	}
	logger.Debugf("QueryActionLogs completed in %dms", time.Since(startTime).Milliseconds())
	rest.ReplyOK(c, http.StatusOK, result)
}

// GetActionLogByIn handles get single action log request (internal)
func (r *restHandler) GetActionLogByIn(c *gin.Context) {
	logger.Debug("Handler GetActionLogByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.GetActionLog(c, visitor, true)
}

// GetActionLogByEx handles get single action log request (external)
func (r *restHandler) GetActionLogByEx(c *gin.Context) {
	logger.Debug("Handler GetActionLogByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.GetActionLog(c, visitor, false)
}

// GetActionLog handles the get single action log request
func (r *restHandler) GetActionLog(c *gin.Context, visitor hydra.Visitor, includeProxyContext bool) {
	logger.Debug("Handler GetActionLog Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Get path parameters
	knID := c.Param("kn_id")
	logID := c.Param("log_id")
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("log_id").String(logID),
	)
	if !includeProxyContext && !r.authorizeActionLogRead(ctx, c, span, knID) {
		return
	}

	// Bind query parameters for results pagination
	query := interfaces.ActionLogDetailQuery{}
	if err := c.ShouldBindQuery(&query); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Parameter Failed: %s", err.Error()))

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	query.KNID = knID
	query.LogID = logID

	// Set default values for results pagination
	if query.ResultsLimit <= 0 {
		query.ResultsLimit = 100
	}
	if query.ResultsLimit > 1000 {
		query.ResultsLimit = 1000
	}
	if query.ResultsOffset < 0 {
		query.ResultsOffset = 0
	}
	if query.ResultsOffset+query.ResultsLimit > interfaces.MaxActionResultsWindow {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
			WithErrorDetails(interfaces.ErrActionResultsWindowExceeded.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Get execution log with pagination
	result, err := r.als.GetExecution(ctx, &query)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_ActionExecution_ExecutionNotFound).
				WithErrorDetails(err.Error())
			if errors.Is(err, interfaces.ErrActionResultsWindowExceeded) {
				httpErr = httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
					WithErrorDetails(err.Error())
			}
		}

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	if !includeProxyContext {
		result = redactActionExecutionProxyContext(result)
	}
	if result != nil {
		r.nameExecutors(ctx, result)
	}
	logger.Debugf("GetActionLog completed in %dms", time.Since(startTime).Milliseconds())
	rest.ReplyOK(c, http.StatusOK, result)
}

// maxActionLogKeywordLength bounds the execution-id search term; ids are at most 36 characters.
const maxActionLogKeywordLength = 128

// maxActionLogTargetKeyLength bounds the target_key filter: a key value, or the JSON of an
// identity of several keys.
const maxActionLogTargetKeyLength = 1024

// normalizeActionLogKeyword trims the execution-id search term and rejects oversized input.
func normalizeActionLogKeyword(keyword string) (string, error) {
	keyword = strings.TrimSpace(keyword)
	if utf8.RuneCountInString(keyword) > maxActionLogKeywordLength {
		return "", fmt.Errorf("keyword must not exceed %d characters", maxActionLogKeywordLength)
	}
	return keyword, nil
}

// QueryActionLogResultsByIn handles the results page request of one execution (internal)
func (r *restHandler) QueryActionLogResultsByIn(c *gin.Context) {
	logger.Debug("Handler QueryActionLogResultsByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.QueryActionLogResults(c, visitor, true)
}

// QueryActionLogResultsByEx handles the results page request of one execution (external)
func (r *restHandler) QueryActionLogResultsByEx(c *gin.Context) {
	logger.Debug("Handler QueryActionLogResultsByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.QueryActionLogResults(c, visitor, false)
}

// QueryActionLogResults returns one page of an execution's per-instance results, filtered and
// paginated by the storage layer rather than in memory.
func (r *restHandler) QueryActionLogResults(c *gin.Context, visitor hydra.Visitor, internal bool) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	query := interfaces.ActionResultsQuery{}
	if err := c.ShouldBindQuery(&query); err != nil {
		replyActionResultsError(ctx, c, span, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter,
			fmt.Sprintf("Binding Parameter Failed: %s", err.Error()))
		return
	}
	query.KNID = c.Param("kn_id")
	query.LogID = c.Param("log_id")
	span.SetAttributes(
		attr.Key("kn_id").String(query.KNID),
		attr.Key("log_id").String(query.LogID),
	)
	if !internal && !r.authorizeActionLogRead(ctx, c, span, query.KNID) {
		return
	}

	if err := normalizeActionResultsQuery(&query); err != nil {
		replyActionResultsError(ctx, c, span, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter, err.Error())
		return
	}

	result, err := r.als.QueryResults(ctx, &query)
	if err != nil {
		switch {
		case errors.Is(err, interfaces.ErrActionResultsWindowExceeded):
			replyActionResultsError(ctx, c, span, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter, err.Error())
		case strings.Contains(err.Error(), "not found"):
			replyActionResultsError(ctx, c, span, http.StatusNotFound, oerrors.OntologyQuery_ActionExecution_ExecutionNotFound, err.Error())
		default:
			replyActionResultsError(ctx, c, span, http.StatusInternalServerError, oerrors.OntologyQuery_ActionExecution_QueryExecutionsFailed, err.Error())
		}
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}

// actionResultStatuses are the per-instance result statuses a results page can filter by.
var actionResultStatuses = map[string]bool{
	interfaces.ObjectStatusSuccess:   true,
	interfaces.ObjectStatusFailed:    true,
	interfaces.ObjectStatusCancelled: true,
}

// normalizeActionResultsQuery applies the results page defaults and bounds: limit defaults to
// 100 and is capped at 1000, and the page must end within MaxActionResultsWindow.
func normalizeActionResultsQuery(query *interfaces.ActionResultsQuery) error {
	if query.Limit <= 0 {
		query.Limit = 100
	}
	if query.Limit > 1000 {
		query.Limit = 1000
	}
	if query.Offset < 0 {
		return fmt.Errorf("offset must not be negative")
	}
	if query.Offset+query.Limit > interfaces.MaxActionResultsWindow {
		return interfaces.ErrActionResultsWindowExceeded
	}
	query.Status = strings.TrimSpace(query.Status)
	if query.Status != "" && !actionResultStatuses[query.Status] {
		return fmt.Errorf("status must be one of success, failed, cancelled")
	}
	return nil
}

func replyActionResultsError(ctx context.Context, c *gin.Context, span trace.Span, status int, code string, details string) {
	httpErr := httperrors.NewHTTPError(ctx, status, code).WithErrorDetails(details)
	oteltrace.AddHttpAttrs4HttpError(span, httpErr)
	otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
	rest.ReplyError(c, httpErr)
}

// nameExecutors fills in who ran each execution. A record holds the executor's account ID and
// type only. The name is for display: when the account directory cannot be read, the log is
// still returned and the ID says who ran it.
func (r *restHandler) nameExecutors(ctx context.Context, executions ...*interfaces.ActionExecution) {
	accounts := make([]*interfaces.AccountInfo, 0, len(executions))
	for _, execution := range executions {
		if execution.Executor.ID != "" && execution.Executor.Name == "" {
			accounts = append(accounts, &execution.Executor)
		}
	}
	if len(accounts) == 0 {
		return
	}
	if err := r.oma.GetAccountNames(ctx, accounts); err != nil {
		// The directory access has logged the failure; its text may quote the response.
		logger.Warn("Action logs are returned without executor names: the account directory cannot be read")
	}
}

func redactActionExecutionProxyContext(execution *interfaces.ActionExecution) *interfaces.ActionExecution {
	if execution == nil {
		return nil
	}
	redacted := *execution
	redacted.Proxy = nil
	redacted.ProxyVersion = 0
	redacted.ProxyModelVersion = ""
	redacted.ProxyPermissionSnapshot = nil
	return &redacted
}

func redactActionExecutionListProxyContext(
	list *interfaces.ActionExecutionList,
) *interfaces.ActionExecutionList {
	if list == nil {
		return nil
	}
	redacted := *list
	redacted.Entries = append([]interfaces.ActionExecution(nil), list.Entries...)
	for index := range redacted.Entries {
		entry := redactActionExecutionProxyContext(&redacted.Entries[index])
		redacted.Entries[index] = *entry
	}
	return &redacted
}

// CancelActionLogByIn handles cancel action execution request (internal)
func (r *restHandler) CancelActionLogByIn(c *gin.Context) {
	logger.Debug("Handler CancelActionLogByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.CancelActionLog(c, visitor)
}

// CancelActionLogByEx handles cancel action execution request (external)
func (r *restHandler) CancelActionLogByEx(c *gin.Context) {
	logger.Debug("Handler CancelActionLogByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.CancelActionLog(c, visitor)
}

// CancelActionLog handles the cancel action execution request
func (r *restHandler) CancelActionLog(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler CancelActionLog Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Get path parameters
	knID := c.Param("kn_id")
	logID := c.Param("log_id")
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("log_id").String(logID),
	)

	// Bind request body (optional)
	req := interfaces.CancelExecutionRequest{}
	// Ignore binding errors since request body is optional
	_ = c.ShouldBindJSON(&req)

	// Cancel execution
	result, err := r.als.CancelExecution(ctx, knID, logID, req.Reason)
	if err != nil {
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			// Check if it's a "not found" error
			if strings.Contains(err.Error(), "not found") {
				httpErr = httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_ActionExecution_ExecutionNotFound).
					WithErrorDetails(err.Error())
			} else if strings.Contains(err.Error(), "cannot be cancelled") {
				httpErr = httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ActionExecution_InvalidParameter).
					WithErrorDetails(err.Error())
			} else {
				httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_ActionExecution_CancelExecutionFailed).
					WithErrorDetails(err.Error())
			}
		}

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debugf("CancelActionLog completed in %dms", time.Since(startTime).Milliseconds())
	rest.ReplyOK(c, http.StatusOK, result)
}
