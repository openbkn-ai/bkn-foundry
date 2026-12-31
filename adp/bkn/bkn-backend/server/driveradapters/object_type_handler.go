// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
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

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

func (r *restHandler) HandleObjectTypeGetOverrideByIn(c *gin.Context) {
	switch c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE) {
	case "", http.MethodPost:
		r.CreateObjectTypesByIn(c)
	case http.MethodGet:
		r.SearchObjectTypesByIn(c)
	default:
		httpErr := httperrors.NewHTTPError(i18n.GetLanguageCtx(c), http.StatusBadRequest,
			berrors.BknBackend_InvalidParameter_OverrideMethod)
		rest.ReplyError(c, httpErr)
	}
}

func (r *restHandler) HandleObjectTypeGetOverrideByEx(c *gin.Context) {
	switch c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE) {
	case "", http.MethodPost:
		r.CreateObjectTypesByEx(c)
	case http.MethodGet:
		r.SearchObjectTypesByEx(c)
	default:
		httpErr := httperrors.NewHTTPError(i18n.GetLanguageCtx(c), http.StatusBadRequest,
			berrors.BknBackend_InvalidParameter_OverrideMethod)
		rest.ReplyError(c, httpErr)
	}
}

// Create object types (internal).
func (r *restHandler) CreateObjectTypesByIn(c *gin.Context) {
	logger.Debug("Handler CreateObjectTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.CreateObjectTypes(c, visitor)
}

// Create object types (external).
func (r *restHandler) CreateObjectTypesByEx(c *gin.Context) {
	logger.Debug("Handler CreateObjectTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.CreateObjectTypes(c, visitor)
}

// Create object types.
func (r *restHandler) CreateObjectTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler CreateObjectTypes Start")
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

	strictModeStr := c.DefaultQuery(interfaces.QueryParam_StrictMode, "true")
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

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
		Entries []*interfaces.ObjectType `json:"entries"`
	}
	err = c.ShouldBindJSON(&requestData)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	objectTypes := requestData.Entries

	// Reject an empty entries array.
	if len(objectTypes) == 0 {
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
	otellog.LogInfo(ctx, fmt.Sprintf("创建对象类请求参数: [%s,%v]", c.Request.RequestURI, objectTypes))

	// Apply the branch from the URL to all requested object types.
	for i := range objectTypes {
		objectTypes[i].KNID = knID
		objectTypes[i].Branch = branch
	}

	// Validate model names in the request body.
	err = ValidateObjectTypes(ctx, knID, objectTypes, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Create the resources.
	otIDs, err := r.createObjectTypes(ctx, knID, branch, objectTypes, mode, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	result := []any{}
	for _, otID := range otIDs {
		result = append(result, map[string]any{"id": otID})
	}

	logger.Debug("Handler CreateObjectTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusCreated, result)
}

// ValidateObjectTypesByIn validates object type dependencies without persistence (internal).
func (r *restHandler) ValidateObjectTypesByIn(c *gin.Context) {
	logger.Debug("Handler ValidateObjectTypesByIn Start")
	v := visitor.GenerateVisitor(c)
	r.ValidateObjectTypesForKN(c, v)
}

// ValidateObjectTypesByEx validates object type dependencies without persistence (external).
func (r *restHandler) ValidateObjectTypesByEx(c *gin.Context) {
	logger.Debug("Handler ValidateObjectTypesByEx Start")
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ValidateObjectTypesForKN(c, visitor)
}

// ValidateObjectTypesForKN validates object type dependencies without persistence.
func (r *restHandler) ValidateObjectTypesForKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler ValidateObjectTypesForKN Start")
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
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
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
		Entries []*interfaces.ObjectType `json:"entries"`
	}
	if err = c.ShouldBindJSON(&requestData); err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	objectTypes := requestData.Entries
	if len(objectTypes) == 0 {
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

	// Apply the branch from the URL to all requested action types.
	for i := range objectTypes {
		objectTypes[i].KNID = knID
		objectTypes[i].Branch = branch
	}
	if err = ValidateObjectTypes(ctx, knID, objectTypes, strictMode); err != nil {
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	if err = r.ots.ValidateObjectTypes(ctx, knID, branch, objectTypes, strictMode, nil, mode); err != nil {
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

// Update object types (internal).
func (r *restHandler) UpdateObjectTypeByIn(c *gin.Context) {
	logger.Debug("Handler UpdateObjectTypeByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.UpdateObjectType(c, visitor)
}

// Update object types (external).
func (r *restHandler) UpdateObjectTypeByEx(c *gin.Context) {
	logger.Debug("Handler UpdateObjectTypeByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.UpdateObjectType(c, visitor)
}

// Update object types.
func (r *restHandler) UpdateObjectType(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler UpdateObjectType Start")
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
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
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

	// Read the ot_id path parameter.
	otID := c.Param("ot_id")
	span.SetAttributes(attr.Key("ot_id").String(otID))

	// Bind request parameters.
	objectType := interfaces.ObjectType{}
	err = c.ShouldBindJSON(&objectType)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	objectType.OTID = otID
	objectType.KNID = knID
	objectType.Branch = branch

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("修改对象类请求参数: [%s, %v]", c.Request.RequestURI, objectType))

	// Load the existing resource by ID.
	oldObjectTypeName, exist, err := r.ots.CheckObjectTypeExistByID(ctx, knID, branch, otID)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if !exist {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate required object type fields, lengths, and enum values.
	err = ValidateObjectType(ctx, &objectType, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("Validate object type[%s] failed: %s. %v", objectType.OTName,
			httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		span.SetAttributes(attr.Key("ot_name").String(objectType.OTName))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// When the name or group changes, ensure the new name is available.
	ifNameModify := false
	if oldObjectTypeName != objectType.OTName {
		ifNameModify = true
		_, exist, err = r.ots.CheckObjectTypeExistByName(ctx, knID, branch, objectType.OTName)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		if exist {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusForbidden,
				berrors.BknBackend_ObjectType_ObjectTypeNameExisted)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	objectType.IfNameModify = ifNameModify

	// Update the resource by ID.
	err = r.updateObjectType(ctx, &objectType, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler UpdateObjectType Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// DataPropertyMaskRule exposes only the rule to object editors. The read projection
// may omit the field and must never be used as a replacement definition.
func (r *restHandler) DataPropertyMaskRule(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)})
	knID, otID, name := c.Param("kn_id"), c.Param("ot_id"), c.Param("property_names")
	var branch string
	var ok bool
	if c.Request.Method == http.MethodGet {
		otID = c.Param("ot_ids")
		branch, ok = r.readBranch(&ctx, c, knID)
	} else {
		branch, ok = r.writeBranch(&ctx, c, knID)
	}
	if !ok {
		return
	}
	objects, err := r.ots.GetObjectTypesByIDs(ctx, nil, knID, branch, []string{otID})
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	if len(objects) != 1 || !slices.Contains(objects[0].Operations, interfaces.OPERATION_TYPE_MODIFY) {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
		return
	}
	if c.Request.Method == http.MethodGet {
		property := findMaskProperty(objects[0], name)
		if property == nil {
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound))
			return
		}
		if !replyWithRevisions(ctx, c, interfaces.RevisionKindObjectType, knID, branch, objects) {
			return
		}
		rest.ReplyOK(c, http.StatusOK, gin.H{"type": property.Type, "mask_rule": property.MaskRule, "revision": objects[0].Revision})
		return
	}

	// The editor read includes derived metadata. Only the stored definition is writable.
	object, err := r.ots.GetObjectTypeByID(ctx, nil, knID, branch, otID)
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	property := findMaskProperty(object, name)
	if property == nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound))
		return
	}
	var body struct {
		Type     string          `json:"type"`
		MaskRule json.RawMessage `json:"mask_rule"`
	}
	var rule *maskrule.Rule
	if c.ShouldBindJSON(&body) != nil || body.Type != property.Type || json.Unmarshal(body.MaskRule, &rule) != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter))
		return
	}
	if err := maskrule.Validate(property.Type, rule); err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(err.Error()))
		return
	}
	updated := *property
	updated.MaskRule = rule
	if err := r.ots.UpdateDataProperties(ctx, object, []*interfaces.DataProperty{&updated}, true); err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

func findMaskProperty(object *interfaces.ObjectType, name string) *interfaces.DataProperty {
	for _, property := range object.DataProperties {
		if property.Name == name {
			return property
		}
	}
	return nil
}

// Update object type data properties.
func (r *restHandler) UpdateDataProperties(c *gin.Context) {
	logger.Debug("Handler UpdateDataProperties Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	// Verify the access token.
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account information in the context.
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

	// Whether to validate vector index embedding model deps, default true (same as UpdateObjectType).
	strictModeStr := c.DefaultQuery(interfaces.QueryParam_StrictMode, "true")
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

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

	// Read the ot_id path parameter.
	otID := c.Param("ot_id")
	span.SetAttributes(attr.Key("ot_id").String(otID))

	// Load the existing resource by ID.
	objectType, err := r.ots.GetObjectTypeByID(ctx, nil, knID, branch, otID)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if objectType == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	propertyNamesStr := c.Param("property_names")
	span.SetAttributes(attr.Key("property_names").String(propertyNamesStr))

	propertyNames := common.StringToStringSlice(propertyNamesStr)

	// Bind request parameters.
	var requestData struct {
		Entries []*interfaces.DataProperty `json:"entries"`
	}
	err = c.ShouldBindJSON(&requestData)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate data properties.
	err = ValidateDataProperties(ctx, propertyNames, requestData.Entries, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Update the resource by ID.
	err = r.ots.UpdateDataProperties(ctx, objectType, requestData.Entries, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler UpdateObjectType Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// Delete object types in batch.
func (r *restHandler) DeleteObjectTypes(c *gin.Context) {
	logger.Debug("Handler DeleteObjectTypes Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("删除对象类请求参数: [%s]", c.Request.RequestURI))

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
	otIDsStr := c.Param("ot_ids")
	span.SetAttributes(attr.Key("ot_ids").String(otIDsStr))

	// Parse the string into []string.
	otIDs := common.StringToStringSlice(otIDsStr)

	// Read force_delete; it defaults to false.
	forceDeleteStr := c.DefaultQuery("force_delete", interfaces.DEFAULT_FORCE_DELETE)
	forceDelete, err := strconv.ParseBool(forceDeleteStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ForceDeleteInvalid", map[string]any{"value": forceDeleteStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	span.SetAttributes(attr.Key("force_delete").Bool(forceDelete))

	// Check that all object type IDs exist.
	auditNames := []string{}
	for _, otID := range otIDs {
		// Validate the object type ID in the specified knowledge network.
		name, exist, err := r.ots.CheckObjectTypeExistByID(ctx, knID, branch, otID)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)

			rest.ReplyError(c, httpErr)
			return
		}
		if !exist {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}

		auditNames = append(auditNames, name)
	}

	// When force_delete is false, verify that no relation type references the object type.
	if !forceDelete {
		// Query relation types to check whether the object type is referenced.
		// Query relation types that use the object type as their source.
		relationTypes, _, err := r.rts.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{
			KNID:               knID,
			Branch:             branch,
			BoundObjectTypeIDs: otIDs,
			PaginationQueryParameters: interfaces.PaginationQueryParameters{
				Limit: -1,
			},
		})
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}

		// A relation type a kind keeps for an object type being deleted goes with it.
		relationTypes, err = r.withoutKindRelations(ctx, knID, branch, otIDs, relationTypes)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}

		// Return an error when a relation type references the object type.
		if len(relationTypes) > 0 {
			// Collect names of referencing relation types.
			relationTypeNames := make([]string, 0, len(relationTypes))
			for _, rt := range relationTypes {
				relationTypeNames = append(relationTypeNames, rt.RTName)
			}
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx),
				"BknBackend.ObjectType.InvalidParameter.Detail.BoundByRelationTypes",
				map[string]any{"relationTypeNames": strings.Join(relationTypeNames, ", ")})
			if renderErr != nil {
				logger.Errorf("localized service message failed: %v", renderErr)
			}
			errorDetails := localizedText
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_ObjectTypeBoundByRelationType).
				WithErrorDetails(errorDetails)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}

	if !forceDelete && r.ats != nil && r.dynamicModelAvailable() {
		// Verify that no action type references the object type.
		actionTypes, _, err := r.ats.ListActionTypes(ctx, interfaces.ActionTypesQueryParams{
			KNID:          knID,
			Branch:        branch,
			ObjectTypeIDs: otIDs,
			PaginationQueryParameters: interfaces.PaginationQueryParameters{
				Limit: -1,
			},
		})
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		if len(actionTypes) > 0 {
			actionTypeNames := make([]string, 0, len(actionTypes))
			for _, at := range actionTypes {
				actionTypeNames = append(actionTypeNames, at.ATName)
			}
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx),
				"BknBackend.ObjectType.InvalidParameter.Detail.BoundByActionTypes",
				map[string]any{"actionTypeNames": strings.Join(actionTypeNames, ", ")})
			if renderErr != nil {
				logger.Errorf("localized service message failed: %v", renderErr)
			}
			errorDetails := localizedText
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_ObjectTypeBoundByActionType).
				WithErrorDetails(errorDetails)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}

	// Delete object types in batch.
	err = r.deleteObjectTypes(ctx, knID, branch, otIDs)
	if err != nil {
		// Guard against a plain downstream error: normalize it to 500 instead of panicking into a 502.
		httpErr, ok := err.(*httperrors.HTTPError)
		if !ok {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.InternalRequestFailed", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(localizedText)
		}
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	c.Set("operation_audit_target_names", auditNames)
	logger.Debug("Handler DeleteObjectTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// List object types with pagination (internal).
func (r *restHandler) ListObjectTypesByIn(c *gin.Context) {
	logger.Debug("Handler ListObjectTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.ListObjectTypes(c, visitor)
}

// List object types with pagination (external).
func (r *restHandler) ListObjectTypesByEx(c *gin.Context) {
	logger.Debug("Handler ListObjectTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ListObjectTypes(c, visitor)
}

// List object types with pagination.
func (r *restHandler) ListObjectTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("ListObjectTypes Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("分页获取对象类列表请求参数: [%s]", c.Request.RequestURI))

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
	offset := c.DefaultQuery("offset", interfaces.DEFAULT_OFFEST)
	limit := c.DefaultQuery("limit", interfaces.DEFAULT_LIMIT)
	sort := c.DefaultQuery("sort", "update_time")
	direction := c.DefaultQuery("direction", interfaces.DESC_DIRECTION)

	// Trim whitespace around tags before searching.
	tag = strings.Trim(tag, " ")

	// Validate pagination query parameters.
	pageParam, err := validatePaginationQueryParameters(ctx,
		offset, limit, sort, direction, interfaces.OBJECT_TYPE_SORT)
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
	parameter := interfaces.ObjectTypesQueryParams{
		NamePattern: namePattern,
		Tag:         tag,
		Branch:      branch,
		KNID:        knID,
		Kind:        c.Query("kind"),
		ExcludeKind: c.Query("exclude_kind"),
	}
	// An object type list is filtered by a kind a module provides: event classes, or the others.
	for _, filter := range [][2]string{{"kind", parameter.Kind}, {"exclude_kind", parameter.ExcludeKind}} {
		if filter[1] != "" && filter[1] != interfaces.ObjectTypeKindEvent {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(filter[0] + " must be event")
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	parameter.Sort = pageParam.Sort
	parameter.Direction = pageParam.Direction
	parameter.Limit = pageParam.Limit
	parameter.Offset = pageParam.Offset

	// var result map[string]any
	// if simpleInfo {
	// Get object type summaries.
	otList, total, err := r.ots.ListObjectTypeSummaries(ctx, nil, parameter)
	result := map[string]any{"entries": otList, "total_count": total}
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
	if !fillListRevisions(ctx, c, interfaces.RevisionKindObjectType, knID, branch, otList) {
		return
	}

	logger.Debug("Handler ListObjectTypes Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	emitObjectTypeSchemaRead(ctx, c, visitor, "bkn.schema.object_type.list", knID, branch, nil, otList, int64(total))
	rest.ReplyOK(c, http.StatusOK, result)
}

// Get object type by ID (internal).
func (r *restHandler) GetObjectTypesByIn(c *gin.Context) {
	logger.Debug("Handler GetObjectTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	setMetricExecutionModelRead(c)
	r.GetObjectTypes(c, visitor, false)
}

// Only internal object and relation detail handlers accept this request purpose.
func setMetricExecutionModelRead(c *gin.Context) {
	if c.GetHeader("X-Bkn-Model-Purpose") == "metric-execution" &&
		c.DefaultQuery("branch", interfaces.MAIN_BRANCH) == interfaces.MAIN_BRANCH &&
		c.Query("kn_version") != interfaces.DRAFT_BRANCH {
		c.Request = c.Request.WithContext(permission.WithMetricExecutionModelRead(c.Request.Context()))
	}
}

// Get object type by ID (external).
func (r *restHandler) GetObjectTypesByEx(c *gin.Context) {
	logger.Debug("Handler GetObjectTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.GetObjectTypes(c, visitor, true)
}

// Get object type by ID.
func (r *restHandler) GetObjectTypes(c *gin.Context, visitor hydra.Visitor, filterProperties bool) {
	logger.Debug("Handler GetObjectTypes Start")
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
	otIDsStr := c.Param("ot_ids")
	span.SetAttributes(attr.Key("ot_ids").String(otIDsStr))

	// Parse the string into []string.
	otIDs := common.StringToStringSlice(otIDsStr)

	// Get object type details; include data-view filters only when include_view is set.
	result, err := r.ots.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if filterProperties {
		result, err = r.ots.FilterObjectTypesForRead(ctx, knID, result)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}

	if !replyWithRevisions(ctx, c, interfaces.RevisionKindObjectType, knID, branch, result) {
		return
	}
	httpResult := map[string]any{"entries": result}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler GetObjectTypes Success")
	emitObjectTypeSchemaRead(ctx, c, visitor, "bkn.schema.object_type.get", knID, branch, otIDs, result, int64(len(result)))
	rest.ReplyOK(c, http.StatusOK, httpResult)
}

func (r *restHandler) GetObjectTypeMappingSchema(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: visitor.ID, Type: string(visitor.Type)})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))
	knID := c.Param("kn_id")
	branch, ok := r.readBranch(&ctx, c, knID)
	if !ok {
		return
	}
	schema, err := r.ots.GetObjectTypeMappingSchema(ctx, knID, branch, c.Param("ot_ids"))
	if err != nil {
		replyKNVersionError(c, err)
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, schema)
}

func (r *restHandler) GetObjectTypeSampleDataByIn(c *gin.Context) {
	logger.Debug("Handler GetObjectTypeSampleDataByIn Start")
	visitor := visitor.GenerateVisitor(c)
	r.GetObjectTypeSampleData(c, visitor)
}

func (r *restHandler) GetObjectTypeSampleDataByEx(c *gin.Context) {
	logger.Debug("Handler GetObjectTypeSampleDataByEx Start")
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.GetObjectTypeSampleData(c, visitor)
}

func (r *restHandler) GetObjectTypeSampleData(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetObjectTypeSampleData Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	knID := c.Param("kn_id")
	branch, branchOK := r.readBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	otID := c.Param("ot_ids")
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.LimitIntegerRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	offset, err := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.OffsetIntegerRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	needTotal := c.DefaultQuery("need_total", "true") != "false"
	var searchAfter []any
	if rawSearchAfter := strings.TrimSpace(c.Query("search_after")); rawSearchAfter != "" {
		if err := json.Unmarshal([]byte(rawSearchAfter), &searchAfter); err != nil {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.SearchAfterArrayRequired", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}

	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
		attr.Key("ot_id").String(otID),
	)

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

	result, err := r.ots.GetObjectTypeSampleData(ctx, knID, branch, otID, interfaces.ObjectTypeSampleDataQueryParams{
		Limit:       limit,
		NeedTotal:   needTotal,
		Offset:      offset,
		SearchAfter: searchAfter,
	})
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler GetObjectTypeSampleData Success")
	rest.ReplyOK(c, http.StatusOK, result)
}

// Search object types (external).
func (r *restHandler) SearchObjectTypesByIn(c *gin.Context) {
	logger.Debug("Handler SearchObjectTypesByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.SearchObjectTypes(c, visitor)
}

// Search object types (external).
func (r *restHandler) SearchObjectTypesByEx(c *gin.Context) {
	logger.Debug("Handler SearchObjectTypesByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.SearchObjectTypes(c, visitor)
}

// Search object types.
func (r *restHandler) SearchObjectTypes(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("SearchObjectTypes Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("检索对象类请求参数: [%s]", c.Request.RequestURI))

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
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)

		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	query.KNID = knID
	query.Branch = branch
	query.ModuleType = interfaces.MODULE_TYPE_OBJECT_TYPE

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
	result, err := r.ots.SearchObjectTypes(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler SearchObjectTypes Success")
	rest.ReplyOK(c, http.StatusOK, result)
}

// SearchObjectTypePropertiesByIn finds the data properties of some object types a query is about
// (internal). Context Loader uses it to give a wide object type's relevant properties in full.
func (r *restHandler) SearchObjectTypePropertiesByIn(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	v := visitor.GenerateVisitor(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: v.ID, Type: string(v.Type)})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	knID := c.Param("kn_id")
	branch, branchOK := r.searchBranch(&ctx, c, knID)
	if !branchOK {
		return
	}
	span.SetAttributes(attr.Key("kn_id").String(knID), attr.Key("branch").String(branch))

	reply := func(httpErr *httperrors.HTTPError) {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
	}
	invalid := func(details string) {
		reply(httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(details))
	}

	query := interfaces.PropertySearchQuery{}
	if err := c.ShouldBindJSON(&query); err != nil {
		invalid(err.Error())
		return
	}
	query.KNID, query.Branch = knID, branch
	query.Query = strings.TrimSpace(query.Query)
	switch {
	case query.Query == "":
		invalid("query is required")
		return
	case len(query.ObjectTypeIDs) == 0:
		invalid("object_type_ids is required")
		return
	case len(query.ObjectTypeIDs) > interfaces.PropertySearchMaxObjectTypes:
		invalid(fmt.Sprintf("object_type_ids takes at most %d ids", interfaces.PropertySearchMaxObjectTypes))
		return
	case query.LimitPerObject < 0 || query.LimitPerObject > interfaces.PropertySearchMaxLimitPerObject:
		invalid(fmt.Sprintf("limit_per_object must be between 1 and %d", interfaces.PropertySearchMaxLimitPerObject))
		return
	}
	if query.LimitPerObject == 0 {
		query.LimitPerObject = interfaces.PropertySearchDefaultLimitPerObject
	}

	_, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		reply(err.(*httperrors.HTTPError))
		return
	}
	if !exist {
		reply(httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound))
		return
	}

	result, err := r.ots.SearchObjectTypeProperties(ctx, &query)
	if err != nil {
		reply(err.(*httperrors.HTTPError))
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}
