// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/visitor"
	metricauth "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/auth"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	queryauthorization "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/query_authorization"
)

// RegisterObjectMetricRoutes mounts the public and internal object-metric
// query contracts around an implementation supplied by the paid image.
func RegisterObjectMetricRoutes(
	engine *gin.Engine,
	appSetting *common.AppSetting,
	service interfaces.ObjectMetricQueryServiceV1,
	entitlementMiddleware gin.HandlerFunc,
) {
	handler := &restHandler{
		appSetting: appSetting,
		as:         metricauth.NewObjectMetricHydraAuth(appSetting.HydraAdminSetting),
		oms:        service,
		qas:        queryauthorization.NewQueryAuthorizationService(appSetting),
	}
	public := engine.Group("/api/ontology-query/v1")
	internal := engine.Group("/api/ontology-query/in/v1")
	public.Use(rest.PrivateNoCacheMiddleware())
	internal.Use(rest.PrivateNoCacheMiddleware())
	if entitlementMiddleware != nil {
		public.Use(entitlementMiddleware)
		internal.Use(entitlementMiddleware)
	}
	public.POST("/knowledge-networks/:kn_id/object-metrics/trial", handler.verifyJsonContentType(), handler.PostObjectMetricTrialV1ByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/data", handler.verifyJsonContentType(), handler.PostObjectMetricDataV1ByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/trial/drill-through", handler.verifyJsonContentType(), handler.PostObjectMetricTrialDrillThroughV1ByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/data/drill-through", handler.verifyJsonContentType(), handler.PostObjectMetricDrillThroughV1ByEx)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/trial", handler.verifyJsonContentType(), handler.PostObjectMetricTrialV1ByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/data", handler.verifyJsonContentType(), handler.PostObjectMetricDataV1ByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/trial/drill-through", handler.verifyJsonContentType(), handler.PostObjectMetricTrialDrillThroughV1ByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/data/drill-through", handler.verifyJsonContentType(), handler.PostObjectMetricDrillThroughV1ByIn)
}

const maxObjectMetricRequestBytes = 4 << 20

func bindObjectMetricRequestV1(c *gin.Context, target any) error {
	if c.Request.ContentLength > maxObjectMetricRequestBytes {
		return &http.MaxBytesError{Limit: maxObjectMetricRequestBytes}
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxObjectMetricRequestBytes)
	return common.BindStrictJSON(body, target)
}

func replyObjectMetricBindingError(c *gin.Context, ctx context.Context, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusRequestEntityTooLarge, httperrors.PublicError_RequestEntityTooLarge))
		return
	}
	rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_Metric_InvalidParameter).
		WithErrorDetails(objectMetricBindingDetail(err)))
}

func objectMetricBindingDetail(err error) string {
	var syntax *jsontext.SyntacticError
	if errors.As(err, &syntax) {
		if errors.Is(syntax, jsontext.ErrDuplicateName) {
			return fmt.Sprintf("duplicate JSON field %q", syntax.JSONPointer)
		}
		return fmt.Sprintf("invalid JSON at byte %d", syntax.ByteOffset)
	}
	var semantic *jsonv2.SemanticError
	if errors.As(err, &semantic) && semantic.JSONPointer != "" {
		if errors.Is(semantic, jsonv2.ErrUnknownName) {
			return fmt.Sprintf("unknown JSON field %q", semantic.JSONPointer)
		}
		return fmt.Sprintf("invalid type or value for JSON field %q", semantic.JSONPointer)
	}
	return "request body must contain a single valid JSON object"
}

func (r *restHandler) PostObjectMetricDrillThroughV1ByEx(c *gin.Context) {
	visitorInfo, err := r.verifyObjectMetricOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.postObjectMetricDrillThroughV1(c, visitorInfo)
	}
}

func (r *restHandler) PostObjectMetricDrillThroughV1ByIn(c *gin.Context) {
	r.postObjectMetricDrillThroughV1(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) PostObjectMetricTrialDrillThroughV1ByEx(c *gin.Context) {
	visitorInfo, err := r.verifyObjectMetricOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.postObjectMetricTrialDrillThroughV1(c, visitorInfo)
	}
}

func (r *restHandler) PostObjectMetricTrialDrillThroughV1ByIn(c *gin.Context) {
	r.postObjectMetricTrialDrillThroughV1(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) postObjectMetricDrillThroughV1(c *gin.Context, visitorInfo hydra.Visitor) {
	ctx := i18n.GetLanguageCtx(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitorInfo.ID, Type: string(visitorInfo.Type)})
	knID, metricID := c.Param("kn_id"), c.Param("metric_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	version, err := strconv.Atoi(c.Query("version"))
	if err != nil || version < 1 {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_Metric_InvalidParameter).
			WithErrorDetails("version must identify an immutable published metric version"))
		return
	}
	var body interfaces.ObjectMetricDrillThroughRequestV1
	if err := bindObjectMetricRequestV1(c, &body); err != nil {
		replyObjectMetricBindingError(c, ctx, err)
		return
	}
	if !r.authorizeObjectMetricQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectMetricQuery(ctx, knID, branch, metricID)
	}) {
		return
	}
	service, ok := r.oms.(interfaces.ObjectMetricDrillThroughServiceV1)
	if !ok {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, oerrors.OntologyQuery_Metric_InvalidParameter).
			WithErrorDetails("object metric drill-through is unavailable"))
		return
	}
	result, err := service.QueryObjectMetricDrillThroughV1(ctx, knID, branch, metricID, version, &body)
	if err != nil {
		replyObjectMetricErrorV1(c, ctx, err, http.StatusInternalServerError, oerrors.OntologyQuery_Metric_InternalError_QueryFailed)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) postObjectMetricTrialDrillThroughV1(c *gin.Context, visitorInfo hydra.Visitor) {
	ctx := i18n.GetLanguageCtx(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitorInfo.ID, Type: string(visitorInfo.Type)})
	knID, branch := c.Param("kn_id"), c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	var body interfaces.ObjectMetricTrialDrillThroughRequestV1
	if err := bindObjectMetricRequestV1(c, &body); err != nil {
		replyObjectMetricBindingError(c, ctx, err)
		return
	}
	if !r.authorizeObjectMetricQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectMetricTrial(ctx, knID, branch, &body.Definition, &body.Query)
	}) {
		return
	}
	service, ok := r.oms.(interfaces.ObjectMetricDrillThroughServiceV1)
	if !ok {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusNotImplemented, oerrors.OntologyQuery_Metric_InvalidParameter).
			WithErrorDetails("object metric drill-through is unavailable"))
		return
	}
	result, err := service.TrialObjectMetricDrillThroughV1(ctx, knID, branch, &body)
	if err != nil {
		replyObjectMetricErrorV1(c, ctx, err, http.StatusInternalServerError, oerrors.OntologyQuery_Metric_InternalError_QueryFailed)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) verifyObjectMetricOAuth(ctx context.Context, c *gin.Context) (hydra.Visitor, error) {
	visitorInfo, err := r.as.VerifyToken(ctx, c)
	if errors.Is(err, metricauth.ErrInactiveMetricToken) {
		replyObjectMetricFailureV1(c, ctx, httperrors.NewHTTPError(ctx, http.StatusUnauthorized, httperrors.PublicError_Unauthorized))
	} else if err != nil {
		replyObjectMetricFailureV1(c, ctx, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, httperrors.PublicError_ServiceUnavailable))
		var failure *metricauth.MetricOAuthFailure
		if errors.As(err, &failure) {
			logger.Warnf("object metric OAuth introspection failed: route=%s request_id=%s reason=%s upstream_status=%d",
				c.FullPath(), c.Writer.Header().Get(common.HeaderBKNRequestID), failure.Reason, failure.UpstreamStatus)
		}
	}
	return visitorInfo, err
}

func (r *restHandler) authorizeObjectMetricQuery(c *gin.Context, ctx context.Context, check func() error) bool {
	const code = oerrors.OntologyQuery_InternalError_CheckPermissionFailed
	if r.qas == nil {
		replyObjectMetricFailureV1(c, ctx, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, code))
		return false
	}
	if err := check(); err != nil {
		replyObjectMetricErrorV1(c, ctx, err, http.StatusServiceUnavailable, code)
		return false
	}
	return true
}

func replyObjectMetricErrorV1(c *gin.Context, ctx context.Context, err error, fallbackStatus int, fallbackCode string) {
	var source *httperrors.HTTPError
	if !errors.As(err, &source) || source == nil {
		replyObjectMetricFailureV1(c, ctx, httperrors.NewHTTPError(ctx, fallbackStatus, fallbackCode))
		return
	}
	// Keep the public error identity and language. Copy only contract fields so
	// dependency details and rendering parameters never get serialized by default.
	result := &httperrors.HTTPError{HTTPCode: source.HTTPCode, Lang: source.Lang, BaseError: httperrors.BaseError{
		ErrorCode: source.ErrorCode, ErrorDetails: "",
	}}
	switch detail := source.ErrorDetails.(type) {
	case interfaces.ObjectMetricPublicErrorDetail:
		result.ErrorDetails = string(detail)
	case string:
		// The EE runtime owns this metric code. Downstream adapters map dependency
		// failures to their own codes before they reach the metric HTTP boundary.
		switch source.HTTPCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
			if source.ErrorCode == oerrors.OntologyQuery_Metric_InvalidParameter {
				result.ErrorDetails = detail
			}
		case http.StatusServiceUnavailable:
			if source.ErrorCode == oerrors.OntologyQuery_Metric_InternalError_QueryFailed &&
				detail == "participant count is unavailable; retry from the first page" {
				result.ErrorDetails = detail
			}
		case http.StatusGatewayTimeout:
			if source.ErrorCode == oerrors.OntologyQuery_Metric_InvalidParameter &&
				detail == "participant query timed out before the result page was complete" {
				result.ErrorDetails = detail
			}
		}
	}
	if reason, ok := source.Metadata["reason"].(string); ok && reason == "property_unavailable" &&
		(source.ErrorCode == oerrors.OntologyQuery_ObjectType_InvalidParameter || source.ErrorCode == httperrors.PublicError_Forbidden) &&
		(source.HTTPCode == http.StatusBadRequest || source.HTTPCode == http.StatusForbidden) {
		result.WithMetadata(map[string]any{"reason": reason})
		switch source.ErrorDetails {
		case "the request contains an unavailable property", "the request contains a property unavailable for this operation",
			"the request has no returnable properties":
			result.ErrorDetails = source.ErrorDetails
		}
	}
	if result.ErrorDetails == "" && (source.HTTPCode >= http.StatusInternalServerError || source.ErrorDetails != "") {
		replyObjectMetricFailureV1(c, ctx, result)
		return
	}
	rest.ReplyError(c, result)
}

func replyObjectMetricFailureV1(c *gin.Context, ctx context.Context, err *httperrors.HTTPError) {
	request, ok := common.GetTraceContextFromCtx(ctx)
	if !ok {
		request.RequestID = common.NewBKNRequestID()
	}
	c.Header(common.HeaderBKNRequestID, request.RequestID)
	logger.Warnf("object metric request failed: route=%s status=%d error_code=%s request_id=%s",
		c.FullPath(), err.HTTPCode, err.ErrorCode, request.RequestID)
	rest.ReplyError(c, err)
}

func (r *restHandler) PostObjectMetricDataV1ByEx(c *gin.Context) {
	ctx := i18n.GetLanguageCtx(c)
	visitorInfo, err := r.verifyObjectMetricOAuth(ctx, c)
	if err != nil {
		return
	}
	r.postObjectMetricDataV1(c, visitorInfo)
}

func (r *restHandler) PostObjectMetricDataV1ByIn(c *gin.Context) {
	r.postObjectMetricDataV1(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) PostObjectMetricTrialV1ByEx(c *gin.Context) {
	ctx := i18n.GetLanguageCtx(c)
	visitorInfo, err := r.verifyObjectMetricOAuth(ctx, c)
	if err != nil {
		return
	}
	r.postObjectMetricTrialV1(c, visitorInfo)
}

func (r *restHandler) PostObjectMetricTrialV1ByIn(c *gin.Context) {
	r.postObjectMetricTrialV1(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) postObjectMetricTrialV1(c *gin.Context, visitorInfo hydra.Visitor) {
	ctx := i18n.GetLanguageCtx(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitorInfo.ID, Type: string(visitorInfo.Type)})
	knID := c.Param("kn_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	var body interfaces.ObjectMetricTrialRequestV1
	if err := bindObjectMetricRequestV1(c, &body); err != nil {
		replyObjectMetricBindingError(c, ctx, err)
		return
	}
	if !r.authorizeObjectMetricQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectMetricTrial(ctx, knID, branch, &body.Definition, &body.Query)
	}) {
		return
	}
	result, err := r.oms.TrialObjectMetricDataV1(ctx, knID, branch, &body)
	if err != nil {
		replyObjectMetricErrorV1(c, ctx, err, http.StatusInternalServerError, oerrors.OntologyQuery_Metric_InternalError_QueryFailed)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) postObjectMetricDataV1(c *gin.Context, visitorInfo hydra.Visitor) {
	ctx := i18n.GetLanguageCtx(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitorInfo.ID, Type: string(visitorInfo.Type)})
	knID := c.Param("kn_id")
	metricID := c.Param("metric_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	version, err := strconv.Atoi(c.Query("version"))
	if err != nil || version < 1 {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_Metric_InvalidParameter).
			WithErrorDetails("version must identify an immutable published metric version"))
		return
	}
	var body interfaces.ObjectMetricQueryRequestV1
	if err := bindObjectMetricRequestV1(c, &body); err != nil {
		replyObjectMetricBindingError(c, ctx, err)
		return
	}
	if !r.authorizeObjectMetricQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectMetricQuery(ctx, knID, branch, metricID)
	}) {
		return
	}
	result, err := r.oms.QueryObjectMetricDataV1(ctx, knID, branch, metricID, version, &body)
	if err != nil {
		replyObjectMetricErrorV1(c, ctx, err, http.StatusInternalServerError, oerrors.OntologyQuery_Metric_InternalError_QueryFailed)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}
