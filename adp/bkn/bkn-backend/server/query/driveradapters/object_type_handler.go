// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/visitor"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// GetObjectTypeSchemaByIn returns the bound Vega schema for a trusted internal caller.
func (r *restHandler) GetObjectTypeSchemaByIn(c *gin.Context) {
	r.getObjectTypeSchema(c, visitor.GenerateVisitor(c))
}

// GetObjectTypeSchemaByEx returns the bound Vega schema for an authenticated caller.
func (r *restHandler) GetObjectTypeSchemaByEx(c *gin.Context) {
	ctx := i18n.GetLanguageCtx(c)
	requestVisitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.getObjectTypeSchema(c, requestVisitor)
}

func (r *restHandler) getObjectTypeSchema(c *gin.Context, requestVisitor hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: requestVisitor.ID, Type: string(requestVisitor.Type),
	})
	knID := c.Param("kn_id")
	objectTypeID := c.Param("ot_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	if !r.authorizeQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectTypeSchema(ctx, knID, branch, objectTypeID)
	}) {
		return
	}
	schema, err := r.ots.GetObjectTypeSchema(ctx, knID, branch, objectTypeID)
	if err != nil {
		if httpErr, ok := err.(*httperrors.HTTPError); ok {
			rest.ReplyError(c, httpErr)
		} else {
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable,
				oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		}
		return
	}
	rest.ReplyOK(c, http.StatusOK, schema)
}

// GetObjectTypeSampleDataByIn returns a small data sample for a trusted internal caller.
func (r *restHandler) GetObjectTypeSampleDataByIn(c *gin.Context) {
	r.getObjectTypeSampleData(c, visitor.GenerateVisitor(c))
}

// GetObjectTypeSampleDataByEx returns a small data sample for an authenticated caller.
func (r *restHandler) GetObjectTypeSampleDataByEx(c *gin.Context) {
	ctx := i18n.GetLanguageCtx(c)
	requestVisitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.getObjectTypeSampleData(c, requestVisitor)
}

func (r *restHandler) getObjectTypeSampleData(c *gin.Context, requestVisitor hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: requestVisitor.ID, Type: string(requestVisitor.Type),
	})
	knID := c.Param("kn_id")
	objectTypeID := c.Param("ot_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "20"))
	offset, offsetErr := strconv.Atoi(c.DefaultQuery("offset", "0"))
	needTotal, totalErr := strconv.ParseBool(c.DefaultQuery("need_total", "true"))
	if limitErr != nil || offsetErr != nil || totalErr != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			oerrors.OntologyQuery_ObjectType_InvalidParameter).WithErrorDetails("invalid sample pagination"))
		return
	}
	if c.Query("cursor") != "" {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			oerrors.OntologyQuery_ObjectType_InvalidParameter).WithErrorDetails("sample data does not support cursor"))
		return
	}
	if !r.authorizeQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectTypeQuery(ctx, knID, branch, objectTypeID)
	}) {
		return
	}
	result, err := r.ots.GetObjectTypeSampleData(ctx, &interfaces.ObjectQueryBaseOnObjectType{
		KNID:         knID,
		Branch:       branch,
		ObjectTypeID: objectTypeID,
		PagingMode:   new(interfaces.ResourceDataPagingModeSingle),
		PageQuery: interfaces.PageQuery{
			Limit:     limit,
			Offset:    offset,
			NeedTotal: needTotal,
		},
	})
	if err != nil {
		if httpErr, ok := err.(*httperrors.HTTPError); ok {
			rest.ReplyError(c, httpErr)
		} else {
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable,
				oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed))
		}
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

// Object data query by object type (internal).
func (r *restHandler) GetObjectsInObjectTypeByIn(c *gin.Context) {
	logger.Debug("Handler GetObjectsInObjectTypeByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.GetObjectsInObjectType(c, visitor)
}

// Object data query by object type (external).
func (r *restHandler) GetObjectsInObjectTypeByEx(c *gin.Context) {
	logger.Debug("Handler GetObjectsInObjectTypeByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)

	defer span.End()

	// Verify the access token.
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.GetObjectsInObjectType(c, visitor)
}

// Object data query by object type.
func (r *restHandler) GetObjectsInObjectType(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetObjectsInObjectType Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set related API attributes on the trace.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Record only the route; the body may contain full object-property values.
	otellog.LogInfo(ctx, fmt.Sprintf("Object data query request: [%s]", observabilityRoute(c)))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	span.SetAttributes(attr.Key("kn_id").String(knID))

	// Read the ID list.
	otID := c.Param("ot_id")
	span.SetAttributes(attr.Key("ot_id").String(otID))

	// Accept the branch parameter.
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	span.SetAttributes(attr.Key("branch").String(branch))

	// todo: paginated query.

	// Whether to include object type information.
	includeTypeInfo := c.DefaultQuery("include_type_info", interfaces.DEFAULT_INCLUDE_TYPE_INFO)
	// Whether to include logical-property calculation parameters.
	IncludeLogicParams := c.DefaultQuery("include_logic_params", interfaces.DEFAULT_INCLUDE_LOGIC_PARAMS)
	// Whether to bypass the table resource local index; default is false.
	ignoreLocalIndex := c.DefaultQuery("ignore_local_index", interfaces.DEFAULT_IGNORE_LOCAL_INDEX)
	// List of system fields to exclude.
	excludeSystemProperties := c.QueryArray("exclude_system_properties")

	// Validate query parameters.
	objectsQueryParas, err := validateObjectsQueryParameters(ctx, includeTypeInfo, ignoreLocalIndex, IncludeLogicParams, excludeSystemProperties)
	var mcpIndexSetting bool
	if err == nil {
		mcpIndexSetting, err = mcpIndexSettingApplies(ctx, c, oerrors.OntologyQuery_ObjectType_InvalidParameter)
	}
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	err = ValidateHeaderMethodOverride(ctx, c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE))
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}
	// Instant-query parameters: time (start and end), isInstantQuery, and interval = 1.
	// Bind request parameters.
	query := interfaces.ObjectQueryBaseOnObjectType{}
	err = common.BindJSON(c.Request.Body, &query)
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Paramter Failed:%s", err.Error()))

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}
	query.KNID = knID
	query.Branch = branch
	query.ObjectTypeID = otID
	query.CommonQueryParameters = objectsQueryParas

	err = validateObjectSearchRequest(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	if !r.authorizeQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectTypeQuery(ctx, knID, branch, otID)
	}) {
		return
	}
	if mcpIndexSetting {
		r.applyMCPIndexSetting(ctx, knID, &query.CommonQueryParameters, query.ActualCondition)
	}

	// Execute the query.
	result, err := r.ots.GetObjectsByObjectTypeID(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	// Set success attributes on the trace.
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)

	result.OverallMs = time.Now().UnixMilli() - startTime.UnixMilli()
	emitObjectQueryEvidence(c, ctx, visitor, &query, &result)
	rest.ReplyOK(c, http.StatusOK, result)

}

// Object data query by object type (internal).
func (r *restHandler) GetObjectsPropertiesByIn(c *gin.Context) {
	logger.Debug("Handler GetObjectsPropertiesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.GetObjectsProperties(c, visitor)
}

// Object data query by object type (external).
func (r *restHandler) GetObjectsPropertiesByEx(c *gin.Context) {
	logger.Debug("Handler GetObjectsPropertiesByEx Start")
	ctx, span := oteltrace.StartServerSpan(c)

	defer span.End()

	// Verify the access token.
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	r.GetObjectsProperties(c, visitor)
}

// Object data query by object type.
// callerRuntimeCredentialFromRequest captures the caller's own credential for a
// Function-backed logic property. The public route has already introspected it;
// on the internal route it is whatever the trusted internal caller (Context
// Loader) forwarded from its own authenticated request, and it only ever decides
// what the Function can read, never whether it may run.
func callerRuntimeCredentialFromRequest(c *gin.Context) interfaces.CallerRuntimeCredential {
	return interfaces.CallerRuntimeCredential{
		Authorization:     strings.TrimSpace(c.GetHeader("Authorization")),
		ConversationID:    common.SanitizeBusinessTraceID(c.GetHeader(common.HeaderBKNConversationID)),
		InteractionID:     common.SanitizeBusinessTraceID(c.GetHeader(common.HeaderBKNInteractionID)),
		ParentOperationID: common.SanitizeBusinessTraceID(c.GetHeader(common.HeaderBKNParentOperationID)),
	}
}

func actionCallerRuntimeCredential(c *gin.Context, visitor hydra.Visitor) interfaces.CallerRuntimeCredential {
	credential := callerRuntimeCredentialFromRequest(c)
	credential.ApplicationPrincipalID = strings.TrimSpace(visitor.ClientID)
	if credential.ApplicationPrincipalID == "" {
		// Match Context Loader's authenticated-owner fallback for tokens
		// without a client ID. Never derive ownership from request headers.
		credential.ApplicationPrincipalID = visitor.ID
	}
	return credential
}

func (r *restHandler) GetObjectsProperties(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetObjectsProperties Start")
	startTime := time.Now()

	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	// A Function-backed logic property reads BKN as this caller.
	ctx = interfaces.WithCallerRuntimeCredential(ctx, callerRuntimeCredentialFromRequest(c))

	// Set related API attributes on the trace.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Record only the route; the body may contain full object-property values.
	otellog.LogInfo(ctx, fmt.Sprintf("Object property query request: [%s]", observabilityRoute(c)))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	span.SetAttributes(attr.Key("kn_id").String(knID))

	// Read the ID list.
	otID := c.Param("ot_id")
	span.SetAttributes(attr.Key("ot_id").String(otID))

	// Accept the branch parameter.
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	span.SetAttributes(attr.Key("branch").String(branch))

	// Whether to include object type information.
	includeTypeInfo := c.DefaultQuery("include_type_info", interfaces.DEFAULT_INCLUDE_TYPE_INFO)
	// Whether to bypass the table resource local index when reading the objects; default is false.
	ignoreLocalIndex := c.DefaultQuery("ignore_local_index", interfaces.DEFAULT_IGNORE_LOCAL_INDEX)
	// List of system fields to exclude.
	excludeSystemProperties := c.QueryArray("exclude_system_properties")

	// Validate query parameters.
	objectsQueryParas, err := validateObjectsQueryParameters(ctx, includeTypeInfo,
		ignoreLocalIndex,
		interfaces.DEFAULT_INCLUDE_LOGIC_PARAMS,
		excludeSystemProperties)
	var mcpIndexSetting bool
	if err == nil {
		mcpIndexSetting, err = mcpIndexSettingApplies(ctx, c, oerrors.OntologyQuery_ObjectType_InvalidParameter)
	}
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	err = ValidateHeaderMethodOverride(ctx, c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE))
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}
	// Bind request parameters.
	query := interfaces.ObjectPropertyValueQuery{}
	err = common.BindJSON(c.Request.Body, &query)
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Binding Paramter Failed:%s", err.Error()))

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	query.KNID = knID
	query.Branch = branch
	query.ObjectTypeID = otID
	query.CommonQueryParameters = objectsQueryParas

	err = validateObjectPropertyValueQuery(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	if !r.authorizeQuery(c, ctx, func() error {
		return r.qas.AuthorizeObjectTypeQuery(ctx, knID, branch, otID)
	}) {
		return
	}
	// The objects are looked up by their identities only, so no condition needs the index.
	if mcpIndexSetting {
		r.applyMCPIndexSetting(ctx, knID, &query.CommonQueryParameters)
	}

	// Execute the query.
	result, err := r.ots.GetObjectPropertyValue(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set error attributes on the trace.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), httpErr)

		rest.ReplyError(c, httpErr)

		return
	}

	// Set success attributes on the trace.
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)

	result.OverallMs = time.Now().UnixMilli() - startTime.UnixMilli()
	rest.ReplyOK(c, http.StatusOK, result)

}
