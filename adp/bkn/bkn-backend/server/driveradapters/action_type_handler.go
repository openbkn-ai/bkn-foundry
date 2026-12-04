// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

// actionTypesForInternalCaller preserves concept search when the action model is absent.
func (r *restHandler) actionTypesForInternalCaller(c *gin.Context) {
	if r.ats != nil && r.dynamicModelAvailable() {
		r.HandleActionTypeGetOverrideByIn(c)
		return
	}
	if c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE) == http.MethodGet {
		rest.ReplyOK(c, http.StatusOK, interfaces.ActionTypes{Entries: []*interfaces.ActionType{}})
		return
	}
	c.Writer.Header().Del("Cache-Control")
	c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
}

func (r *restHandler) HandleActionTypeGetOverrideByIn(c *gin.Context) {
	switch c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE) {
	case "", http.MethodPost:
		r.CreateActionTypesByIn(c)
	case http.MethodGet:
		r.SearchActionTypesByIn(c)
	default:
		httpErr := httperrors.NewHTTPError(i18n.GetLanguageCtx(c), http.StatusBadRequest,
			berrors.BknBackend_InvalidParameter_OverrideMethod)
		rest.ReplyError(c, httpErr)
	}
}

func (r *restHandler) HandleActionTypeGetOverrideByEx(c *gin.Context) {
	switch c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE) {
	case "", http.MethodPost:
		r.CreateActionTypesByEx(c)
	case http.MethodGet:
		r.SearchActionTypesByEx(c)
	default:
		httpErr := httperrors.NewHTTPError(i18n.GetLanguageCtx(c), http.StatusBadRequest,
			berrors.BknBackend_InvalidParameter_OverrideMethod)
		rest.ReplyError(c, httpErr)
	}
}

// Create action types (internal).
func (r *restHandler) CreateActionTypesByIn(c *gin.Context) {
	logger.Debug("Handler CreateActionTypesByIn Start")
	// Internal endpoints read account_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.CreateActionTypes(c, visitor)
}

// Create action types (external).
func (r *restHandler) CreateActionTypesByEx(c *gin.Context) {
	logger.Debug("Handler CreateActionTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.CreateActionTypes(c, visitor)
}

// Create action types.
func (r *restHandler) CreateActionTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler CreateActionTypes Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Read query parameters.
	mode := c.DefaultQuery(interfaces.QueryParam_ImportMode, interfaces.ImportMode_Normal)
	httpErr := validateImportMode(ctx, mode)
	if httpErr != nil {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Whether to validate dependencies, default true. Parse priority: strict_mode > validate_dependency (legacy) > true
	strictModeStr := c.DefaultQuery(interfaces.QueryParam_StrictMode, "true")
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.writeBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Verify that the knowledge network exists.
	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Bind request parameters.
	var requestData struct {
		Entries []*interfaces.ActionType `json:"entries"`
	}
	err = c.ShouldBindJSON(&requestData)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	actionTypes := requestData.Entries

	// Reject an empty entries array.
	if len(actionTypes) == 0 {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.EntriesRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_InvalidParameter_RequestBody).
			WithErrorDetails(localizedText)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("创建行动类请求参数: [%s,%v]", c.Request.RequestURI, actionTypes))

	// Apply the branch from the URL to all requested action types.
	for i := range actionTypes {
		actionTypes[i].KNID = knID
		actionTypes[i].Branch = branch
	}

	// Validate model names in the request body.
	err = ValidateActionTypes(ctx, knID, actionTypes, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Create the resources. A record-event action type runs once first, and the reply shows what
	// it found.
	atIDs, err := r.createActionTypes(logics.WithActionTrial(ctx), knID, branch, actionTypes, mode, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	trials := map[string]*interfaces.ActionEventTrial{}
	for _, actionType := range actionTypes {
		if actionType.Trial != nil {
			trials[actionType.ATID] = actionType.Trial
		}
	}
	result := []any{}
	for _, atID := range atIDs {
		entry := map[string]any{"id": atID}
		if trial := trials[atID]; trial != nil {
			entry["trial"] = trial
		}
		result = append(result, entry)
	}

	logger.Debug("Handler CreateActionTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusCreated, result)
}

// ValidateActionTypesByIn validates action type dependencies without persistence (internal).
func (r *restHandler) ValidateActionTypesByIn(c *gin.Context) {
	logger.Debug("Handler ValidateActionTypesByIn Start")
	v := visitor.GenerateVisitor(c)
	r.ValidateActionTypesForKN(c, v)
}

// ValidateActionTypesByEx validates action type dependencies without persistence (external).
func (r *restHandler) ValidateActionTypesByEx(c *gin.Context) {
	logger.Debug("Handler ValidateActionTypesByEx Start")
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ValidateActionTypesForKN(c, visitor)
}

// ValidateActionTypesForKN validates action type dependencies without persistence.
func (r *restHandler) ValidateActionTypesForKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler ValidateActionTypesForKN Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	accountInfo := interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	strictModeStr := c.DefaultQuery(interfaces.QueryParam_StrictMode, "true")
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	mode := c.DefaultQuery(interfaces.QueryParam_ImportMode, interfaces.ImportMode_Normal)
	if httpErr := validateImportMode(ctx, mode); httpErr != nil {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	knID := c.Param("kn_id")
	branch, branchOK := r.readBranch(&ctx, c, knID)
	if !branchOK {
		return
	}

	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	var requestData struct {
		Entries []*interfaces.ActionType `json:"entries"`
	}
	if err = c.ShouldBindJSON(&requestData); err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	actionTypes := requestData.Entries
	if len(actionTypes) == 0 {
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]bool{"valid": true})
		return
	}

	// Apply the branch from the URL to all requested action types.
	for i := range actionTypes {
		actionTypes[i].KNID = knID
		actionTypes[i].Branch = branch
	}

	if err = ValidateActionTypes(ctx, knID, actionTypes, strictMode); err != nil {
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	if err = r.ats.ValidateActionTypes(ctx, knID, branch, actionTypes, strictMode, nil, mode); err != nil {
		if replyDependencyValidationError(c, span, err) {
			return
		}
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": true})
}

// Update action types (internal).
func (r *restHandler) UpdateActionTypeByIn(c *gin.Context) {
	logger.Debug("Handler UpdateActionTypeByIn Start")
	// Internal endpoints read account_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.UpdateActionType(c, visitor)
}

// Update action types (external).
func (r *restHandler) UpdateActionTypeByEx(c *gin.Context) {
	logger.Debug("Handler UpdateActionTypeByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.UpdateActionType(c, visitor)
}

// Update action types.
func (r *restHandler) UpdateActionType(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler UpdateActionType Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.writeBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Whether to validate dependencies, default true. Parse priority: strict_mode > validate_dependency (legacy) > true
	strictModeStr := c.DefaultQuery(interfaces.QueryParam_StrictMode, "true")
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Verify that the knowledge network exists.
	var exist bool
	_, exist, err = r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read the at_id path parameter.
	atID := c.Param("at_id")
	span.SetAttributes(attr.Key("at_id").String(atID))

	// Bind request parameters.
	actionType := interfaces.ActionType{}
	err = c.ShouldBindJSON(&actionType)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	actionType.ATID = atID
	actionType.KNID = knID
	actionType.Branch = branch

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("修改行动类请求参数: [%s, %v]", c.Request.RequestURI, actionType))

	// Load the existing resource by ID.
	oldATName, exist, err := r.ats.CheckActionTypeExistByID(ctx, knID, branch, atID)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ActionType_ActionTypeNotFound)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate required action type fields, lengths, and enum values.
	err = ValidateActionType(ctx, &actionType, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("Validate action type[%s] failed: %s. %v", actionType.ATName,
			httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		span.SetAttributes(attr.Key("at_name").String(actionType.ATName))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// When the name or group changes, ensure the new name is available.
	ifNameModify := false
	if oldATName != actionType.ATName {
		ifNameModify = true
		_, exist, err = r.ats.CheckActionTypeExistByName(ctx, knID, branch, actionType.ATName)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		if exist {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusForbidden,
				berrors.BknBackend_ActionType_ActionTypeNameExisted)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	actionType.IfNameModify = ifNameModify

	// Update the resource by ID. A record-event action type runs once first.
	err = r.updateActionType(logics.WithActionTrial(ctx), &actionType, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler UpdateActionType Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	if actionType.Trial != nil {
		// What the record-event action type found when it ran once before the save.
		rest.ReplyOK(c, http.StatusOK, map[string]any{"trial": actionType.Trial})
		return
	}
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// Delete action types in batch.
func (r *restHandler) DeleteActionTypes(c *gin.Context) {
	logger.Debug("Handler DeleteActionTypes Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("删除行动类请求参数: [%s]", c.Request.RequestURI))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.writeBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Verify that the knowledge network exists.
	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read the comma-separated ID list.
	atIDsStr := c.Param("at_ids")
	span.SetAttributes(attr.Key("at_ids").String(atIDsStr))

	// Parse the string into []string.
	atIDs := common.StringToStringSlice(atIDsStr)

	// Check that all action type IDs exist.
	auditNames := []string{}
	for _, atID := range atIDs {
		name, exist, err := r.ats.CheckActionTypeExistByID(ctx, knID, branch, atID)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)

			rest.ReplyError(c, httpErr)
			return
		}
		if !exist {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ActionType_ActionTypeNotFound)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}

		auditNames = append(auditNames, name)
	}

	// Delete action types in batch.
	err = r.deleteActionTypes(ctx, knID, branch, atIDs)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	c.Set("operation_audit_target_names", auditNames)
	logger.Debug("Handler DeleteActionTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// List action types with pagination (internal).
func (r *restHandler) ListActionTypesByIn(c *gin.Context) {
	logger.Debug("Handler ListActionTypesByIn Start")
	// Internal endpoints read account_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.ListActionTypes(c, visitor)
}

// List action types with pagination (external).
func (r *restHandler) ListActionTypesByEx(c *gin.Context) {
	logger.Debug("Handler ListActionTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ListActionTypes(c, visitor)
}

// List action types with pagination.
func (r *restHandler) ListActionTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("ListActionTypes Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("分页获取行动类列表请求参数: [%s]", c.Request.RequestURI))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.readBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Verify that the knowledge network exists.
	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read pagination parameters.
	namePattern := c.Query("name_pattern")
	tag := c.Query("tag")
	objectTypeID := c.Query("object_type_id")
	actionType := c.Query("action_type")
	offset := c.DefaultQuery("offset", interfaces.DEFAULT_OFFEST)
	limit := c.DefaultQuery("limit", interfaces.DEFAULT_LIMIT)
	sort := c.DefaultQuery("sort", "update_time")
	direction := c.DefaultQuery("direction", interfaces.DESC_DIRECTION)

	// Trim whitespace around tags before searching.
	tag = strings.Trim(tag, " ")

	// Validate pagination query parameters.
	pageParam, err := validatePaginationQueryParameters(ctx,
		offset, limit, sort, direction, interfaces.ACTION_TYPE_SORT)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Build the tag-list query parameters.
	parameter := interfaces.ActionTypesQueryParams{
		NamePattern:          namePattern,
		Tag:                  tag,
		Branch:               branch,
		KNID:                 knID,
		ActionType:           actionType,
		OperationKind:        c.Query("operation_kind"),
		ExcludeOperationKind: c.Query("exclude_operation_kind"),
		RelationOperation:    c.Query("relation_operation"),
		EventClass:           c.Query("event_class"),
	}
	if objectTypeID != "" {
		parameter.ObjectTypeIDs = []string{objectTypeID}
	}
	for _, filter := range [][2]string{{"operation_kind", parameter.OperationKind}, {"exclude_operation_kind", parameter.ExcludeOperationKind}} {
		name, kind := filter[0], filter[1]
		switch kind {
		case "", interfaces.ActionOperationObject, interfaces.ActionOperationRelation, interfaces.ActionOperationTool, interfaces.ActionOperationEvent:
		default:
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).WithErrorDetails(name+" must be object, relation, tool or event"))
			return
		}
	}
	if parameter.RelationOperation != "" && parameter.RelationOperation != "create" && parameter.RelationOperation != "delete" {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).WithErrorDetails("relation_operation must be create or delete"))
		return
	}

	parameter.Sort = pageParam.Sort
	parameter.Direction = pageParam.Direction
	parameter.Limit = pageParam.Limit
	parameter.Offset = pageParam.Offset

	// var result map[string]any
	// if simpleInfo {
	// Get authorization-filtered action type summaries from a storage page.
	otList, total, err := r.ats.ListActionTypeSummaries(ctx, parameter)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if !fillListRevisions(ctx, c, interfaces.RevisionKindActionType, knID, branch, otList) {
		return
	}

	logger.Debug("Handler ListActionTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	emitActionTypeSchemaRead(ctx, c, visitor, "bkn.schema.action_type.list", knID, branch, nil, otList, int64(total))
	rest.ReplyOK(c, http.StatusOK, map[string]any{"entries": actionTypesForResponse(otList), "total_count": total})
}

// Get action type by ID (internal).
func (r *restHandler) GetActionTypesByIn(c *gin.Context) {
	logger.Debug("Handler GetActionTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.GetActionTypes(c, visitor)
}

// Get action type by ID (external).
func (r *restHandler) GetActionTypesByEx(c *gin.Context) {
	logger.Debug("Handler ListActionTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.GetActionTypes(c, visitor)
}

// Get action type by ID.
func (r *restHandler) GetActionTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetActionTypes Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.readBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Verify that the knowledge network exists.
	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read the ID list.
	atIDsStr := c.Param("at_ids")
	span.SetAttributes(attr.Key("at_ids").String(atIDsStr))

	// Parse the string into []string.
	atIDs := common.StringToStringSlice(atIDsStr)

	// Get action type details; include data-view filters only when include_view is set.
	actionTypes, err := r.ats.GetActionTypesByIDs(ctx, knID, branch, atIDs)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if !replyWithRevisions(ctx, c, interfaces.RevisionKindActionType, knID, branch, actionTypes) {
		return
	}
	httpResult := map[string]any{"entries": actionTypesForResponse(actionTypes)}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler GetActionTypes Success")
	emitActionTypeSchemaRead(ctx, c, visitor, "bkn.schema.action_type.get", knID, branch, atIDs, actionTypes, int64(len(actionTypes)))
	rest.ReplyOK(c, http.StatusOK, httpResult)
}

// Search relation types (external).
func (r *restHandler) SearchActionTypesByIn(c *gin.Context) {
	logger.Debug("Handler SearchActionTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.SearchActionTypes(c, visitor)
}

// Search relation types (external).
func (r *restHandler) SearchActionTypesByEx(c *gin.Context) {
	logger.Debug("Handler SearchActionTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.SearchActionTypes(c, visitor)
}

// Search action types.
func (r *restHandler) SearchActionTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("SearchActionTypes Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("检索行动类请求参数: [%s]", c.Request.RequestURI))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch, branchOK := r.searchBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	// Verify that the knowledge network exists.
	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Bind request parameters.
	query := interfaces.ConceptsQuery{}
	err = c.ShouldBindJSON(&query)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ActionType_InvalidParameter).
			WithErrorDetails(localizedText)

		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	query.KNID = knID
	query.Branch = branch
	query.ModuleType = interfaces.MODULE_TYPE_ACTION_TYPE

	// TODO: validate concept type values and restrict filter fields to the supported allowlist.
	if query.Limit == 0 {
		query.Limit = interfaces.DEFAULT_CONCEPT_SEARCH_LIMIT
	}

	if query.Sort == nil {
		query.Sort = []*interfaces.SortParams{
			{
				Field:     interfaces.OPENSEARCH_SCORE_FIELD,
				Direction: interfaces.DESC_DIRECTION,
			},
			{
				Field:     interfaces.CONCEPT_ID_FIELD,
				Direction: interfaces.ASC_DIRECTION,
			},
		}
	}

	err = validateConceptsQuery(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Search concepts.
	result, err := r.ats.SearchActionTypes(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler SearchActionTypes Success")
	result.Entries = actionTypesForResponse(result.Entries)
	rest.ReplyOK(c, http.StatusOK, result)
}

// actionTypesForResponse makes nullable constants explicit in HTTP responses.
// A raw JSON null survives Parameter.Value's omitzero tag. Use response copies
// so the model passed to persistence, revision calculation, and BKN export keeps its nil values.
func actionTypesForResponse(entries []*interfaces.ActionType) []*interfaces.ActionType {
	response := slices.Clone(entries)
	for i, action := range entries {
		if action == nil {
			continue
		}
		var parameters []interfaces.Parameter
		for j, parameter := range action.Parameters {
			if parameter.ValueFrom != interfaces.VALUE_FROM_CONST || parameter.Value != nil ||
				bknsdk.ValidateActionConstantType(parameter.Type, nil) != nil {
				continue
			}
			if parameters == nil {
				parameters = slices.Clone(action.Parameters)
			}
			parameters[j].Value = jsontext.Value("null")
		}
		if parameters != nil {
			item := *action
			item.Parameters = parameters
			response[i] = &item
		}
	}
	return response
}
