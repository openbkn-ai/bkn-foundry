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
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

const projectionGrantHeader = "X-BKN-Projection-Grant"

func knowledgeNetworkMutationSummary(kn *interfaces.KN, mode, bindingPolicy string, requestBytes int64) string {
	operationKind := "knowledge_network_create"
	if len(kn.ConceptGroups)+len(kn.ObjectTypes)+len(kn.RelationTypes)+len(kn.ActionTypes)+
		len(kn.RiskTypes)+len(kn.ObjectMetrics) > 0 {
		operationKind = "knowledge_network_import"
	}
	branch := kn.Branch
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	memberReferences := 0
	for _, group := range kn.ConceptGroups {
		if group != nil {
			memberReferences += len(group.ObjectTypeIDs) + len(group.ObjectTypes)
		}
	}
	return fmt.Sprintf("Knowledge network mutation: operation_kind=%s kn_id=%s branch=%s request_bytes=%d "+
		"import_mode=%s binding_policy=%s concept_groups=%d object_types=%d relation_types=%d "+
		"action_types=%d risk_types=%d metrics=%d member_references=%d",
		operationKind, kn.KNID, branch, requestBytes, mode, bindingPolicy, len(kn.ConceptGroups),
		len(kn.ObjectTypes), len(kn.RelationTypes), len(kn.ActionTypes), len(kn.RiskTypes),
		len(kn.ObjectMetrics), memberReferences)
}

func exportContentDisposition(name, fallback string) string {
	preferredBase := strings.TrimSpace(name)
	if preferredBase == "" {
		preferredBase = strings.TrimSpace(fallback)
	}
	if preferredBase == "" {
		preferredBase = "knowledge-network"
	}

	asciiBase := preferredBase
	if !isASCII(asciiBase) {
		asciiBase = strings.TrimSpace(fallback)
	}
	asciiBase = sanitizeASCIIFilename(asciiBase)
	if asciiBase == "" {
		asciiBase = "knowledge-network"
	}

	preferredFilename := preferredBase + ".json"
	return `attachment; filename="` + asciiBase + `.json"; filename*=utf-8''` +
		encodeRFC5987Value(preferredFilename)
}

func isASCII(value string) bool {
	for _, char := range value {
		if char > 0x7f {
			return false
		}
	}
	return true
}

func sanitizeASCIIFilename(value string) string {
	var result strings.Builder
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9',
			char == '-', char == '_', char == '.':
			result.WriteRune(char)
		default:
			result.WriteByte('_')
		}
	}
	return strings.Trim(result.String(), ".")
}

func encodeRFC5987Value(value string) string {
	const hex = "0123456789ABCDEF"
	var result strings.Builder
	for _, currentByte := range []byte(value) {
		if isRFC5987AttrChar(currentByte) {
			result.WriteByte(currentByte)
			continue
		}
		result.WriteByte('%')
		result.WriteByte(hex[currentByte>>4])
		result.WriteByte(hex[currentByte&0x0f])
	}
	return result.String()
}

func isRFC5987AttrChar(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' || strings.ContainsRune("!#$&+-.^_`|~", rune(value))
}

const (
	defaultOverviewGraphNodeLimit = 60
	maxOverviewGraphNodeLimit     = 500
	defaultOverviewGraphEdgeLimit = 120
	maxOverviewGraphEdgeLimit     = 1000
)

func parseOverviewGraphLimit(ctx context.Context, value string, defaultValue, maxValue int) (int, error) {
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 || parsed > maxValue {
		return 0, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("limit must be between 1 and %d", maxValue))
	}
	return parsed, nil
}

// ListOverviewGraphByEx returns the bounded ontology graph for an OAuth caller.
func (r *restHandler) ListOverviewGraphByEx(c *gin.Context) {
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ListOverviewGraph(c, visitor)
}

// ListOverviewGraphByIn returns the bounded ontology graph for an internal caller.
func (r *restHandler) ListOverviewGraphByIn(c *gin.Context) {
	r.ListOverviewGraph(c, visitor.GenerateVisitor(c))
}

// ListOverviewGraph parses the bounded graph request and delegates all
// authorization-sensitive counting and projection to the service.
func (r *restHandler) ListOverviewGraph(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: caller.ID, Type: string(caller.Type),
	})
	nodeLimit, err := parseOverviewGraphLimit(ctx, c.Query("node_limit"),
		defaultOverviewGraphNodeLimit, maxOverviewGraphNodeLimit)
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	edgeLimit, err := parseOverviewGraphLimit(ctx, c.Query("edge_limit"),
		defaultOverviewGraphEdgeLimit, maxOverviewGraphEdgeLimit)
	if err != nil {
		rest.ReplyError(c, err.(*httperrors.HTTPError))
		return
	}
	depth := 1
	if rawDepth := c.Query("expand_depth"); rawDepth != "" {
		depth, err = strconv.Atoi(rawDepth)
		if err != nil || depth < 1 || depth > 2 {
			rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails("expand_depth must be 1 or 2"))
			return
		}
	}
	focusID := c.Query("focus_object_type_id")
	conceptGroupID := c.Query("concept_group_id")
	if focusID != "" && conceptGroupID != "" {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("focus_object_type_id and concept_group_id are mutually exclusive"))
		return
	}
	if c.Query("cursor") != "" && focusID != "" {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("cursor cannot be combined with focus_object_type_id"))
		return
	}
	// The version kn_version selects, as every definition read: the draft on screen shows its own
	// object and relation types, not the running version's.
	knID := c.Param("kn_id")
	branch, ok := r.readBranch(&ctx, c, knID)
	if !ok {
		return
	}
	result, err := r.kns.ListOverviewGraph(ctx, knID, interfaces.OverviewGraphQuery{
		Branch:            branch,
		NodeLimit:         nodeLimit,
		EdgeLimit:         edgeLimit,
		Cursor:            c.Query("cursor"),
		FocusObjectTypeID: focusID,
		ExpandDepth:       depth,
		ConceptGroupID:    conceptGroupID,
	})
	if err != nil {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr == nil {
			common.LogSafeError(ctx, "List overview graph failed", err)
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError)
		}
		rest.ReplyError(c, httpErr)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

// GetKNByProjectionGrant exports one current network for a sealed historical
// projection build. It has no caller, tenant, or business-domain fallback.
func (r *restHandler) GetKNByProjectionGrant(c *gin.Context) {
	if r.projectionGrantVerifier == nil {
		c.Status(http.StatusNotFound)
		return
	}
	knID := c.Param("kn_id")
	if _, err := r.projectionGrantVerifier.Authorize(c.GetHeader(projectionGrantHeader), knID); err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	kn, err := r.kns.ExportKNForProjection(c.Request.Context(), knID)
	if err != nil || kn == nil {
		c.Status(http.StatusNotFound)
		return
	}
	// Signed projection reads may include V1 definitions, but ordinary knowledge
	// network JSON must never become an implicit bulk metric export.
	queryable := make([]*interfaces.ObjectMetricRecordV1, 0, len(kn.ObjectMetrics))
	for _, record := range kn.ObjectMetrics {
		if record != nil && (record.Definition.Lifecycle.Status == "published" || record.Definition.Lifecycle.Status == "deprecated") {
			queryable = append(queryable, record)
		}
	}
	rest.ReplyOK(c, http.StatusOK, struct {
		*interfaces.KN
		ObjectMetrics []*interfaces.ObjectMetricRecordV1 `json:"object_metrics"`
	}{KN: kn, ObjectMetrics: queryable})
}

// Create knowledge networks (internal).
func (r *restHandler) CreateKNByIn(c *gin.Context) {
	logger.Debug("Handler CreateKNByIn Start")
	// Internal endpoints read user_id from the header.
	visitor := visitor.GenerateVisitor(c)
	r.CreateKN(c, visitor)
}

// Create knowledge networks (external).
func (r *restHandler) CreateKNByEx(c *gin.Context) {
	logger.Debug("Handler CreateKNByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.CreateKN(c, visitor)
}

// parseKnowledgeNetworkImportOptions parses the import behavior shared by JSON and archive imports.
// strict_mode takes precedence over the deprecated validate_dependency parameter.
// With allowReplace, replace is accepted and parsed as overwrite; the caller prunes what is left out.
func parseKnowledgeNetworkImportOptions(ctx context.Context, c *gin.Context,
	defaultMode string, defaultStrictMode bool, allowReplace bool) (string, bool, *httperrors.HTTPError) {
	mode := c.DefaultQuery(interfaces.QueryParam_ImportMode, defaultMode)
	if allowReplace && mode == interfaces.ImportMode_Replace {
		mode = interfaces.ImportMode_Overwrite
	}
	if httpErr := validateImportMode(ctx, mode); httpErr != nil {
		return "", false, httpErr
	}

	strictModeStr := c.Query(interfaces.QueryParam_StrictMode)
	if strictModeStr == "" {
		strictModeStr = c.Query("validate_dependency")
	}
	if strictModeStr == "" {
		strictModeStr = strconv.FormatBool(defaultStrictMode)
	}
	strictMode, err := strconv.ParseBool(strictModeStr)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.StrictModeInvalid", map[string]any{"value": strictModeStr})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return "", false, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
	}

	return mode, strictMode, nil
}

// Create a knowledge network.
func (r *restHandler) CreateKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler CreateKN Start")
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

	mode, strictMode, httpErr := parseKnowledgeNetworkImportOptions(ctx, c,
		interfaces.ImportMode_Normal, true, false)
	if httpErr != nil {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	bindingPolicy := strings.TrimSpace(c.DefaultQuery("binding_policy", bknBindingPolicyPreserve))
	if bindingPolicy != bknBindingPolicyPreserve && bindingPolicy != bknBindingPolicyDetach {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.BindingPolicyInvalid", map[string]any{"value": bindingPolicy})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Bind one knowledge network request object.
	kn := interfaces.KN{}
	_, parseSpan := oteltrace.StartNamedInternalSpan(ctx, "Parse knowledge network request")
	parseStartedAt := time.Now()
	err := c.ShouldBindJSON(&kn)
	parseSpan.SetAttributes(attr.Int64("json_parse_duration_ms", time.Since(parseStartedAt).Milliseconds()))
	parseSpan.End()
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Record bounded metadata only. The full model can be very large and may
	// contain business definitions that must not be copied into logs.
	requestBytes := c.Request.ContentLength
	if requestBytes < 0 {
		requestBytes = 0
	}
	operationKind := "knowledge_network_create"
	if len(kn.ConceptGroups)+len(kn.ObjectTypes)+len(kn.RelationTypes)+len(kn.ActionTypes)+
		len(kn.RiskTypes)+len(kn.ObjectMetrics) > 0 {
		operationKind = "knowledge_network_import"
	}
	otellog.LogInfo(ctx, knowledgeNetworkMutationSummary(&kn, mode, bindingPolicy, requestBytes))
	span.SetAttributes(
		attr.String("operation_kind", operationKind),
		attr.String("kn_id", kn.KNID),
		attr.String("branch", kn.Branch),
		attr.Int64("request_bytes", requestBytes),
		attr.String("import_mode", mode),
		attr.String("binding_policy", bindingPolicy),
		attr.Int("concept_group_count", len(kn.ConceptGroups)),
		attr.Int("object_type_count", len(kn.ObjectTypes)),
		attr.Int("relation_type_count", len(kn.RelationTypes)),
		attr.Int("action_type_count", len(kn.ActionTypes)),
		attr.Int("risk_type_count", len(kn.RiskTypes)),
		attr.Int("object_metric_version_count", len(kn.ObjectMetrics)),
	)

	// Validate that the imported model is a knowledge network.
	if kn.ModuleType != "" && kn.ModuleType != interfaces.MODULE_TYPE_KN {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.KnowledgeNetworkModuleTypeInvalid", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusForbidden, berrors.BknBackend_InvalidParameter_ModuleType).
			WithErrorDetails(localizedText)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate required knowledge network creation fields, lengths, and enum values.
	err = ValidateKN(ctx, &kn)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("Validate knowledge network[%s] failed: %s. %v", kn.KNName,
			httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		span.SetAttributes(attr.Key("kn_name").String(kn.KNName))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate each populated object type, relation type, action type, and concept group in the knowledge network.
	if len(kn.ObjectTypes) > 0 {
		err = ValidateObjectTypes(ctx, kn.KNID, kn.ObjectTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.RelationTypes) > 0 {
		err = ValidateRelationTypes(ctx, kn.KNID, kn.RelationTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.ActionTypes) > 0 {
		err = ValidateActionTypes(ctx, kn.KNID, kn.ActionTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.ConceptGroups) > 0 {
		for _, conceptGroup := range kn.ConceptGroups {
			err = ValidateConceptGroup(ctx, conceptGroup)
			if err != nil {
				httpErr := err.(*httperrors.HTTPError)
				oteltrace.AddHttpAttrs4HttpError(span, httpErr)
				rest.ReplyError(c, httpErr)
				return
			}
		}
	}
	if err = ValidateValueTypes(ctx, kn.ValueTypes); err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if bindingPolicy == bknBindingPolicyDetach {
		detachBKNExternalBindings(&kn)
	}

	// Detached imports have already been structurally validated above. Persist
	// them without resolving the environment-local dependencies just removed.
	persistenceStrictMode := strictMode && bindingPolicy != bknBindingPolicyDetach

	// Create the knowledge network.
	knID, err := r.kns.CreateKN(ctx, &kn, mode, persistenceStrictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if r.auditRecorder != nil {
		c.Set("operation_audit_skip", kn.ImportSkipped)
	}

	logger.Debug("Handler CreateKN Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusCreated, map[string]any{"id": knID})
}

// ValidateKNByIn validates knowledge network dependencies without persistence (internal).
func (r *restHandler) ValidateKNByIn(c *gin.Context) {
	logger.Debug("Handler ValidateKNByIn Start")
	v := visitor.GenerateVisitor(c)
	r.ValidateKN(c, v)
}

// ValidateKNByEx validates knowledge network dependencies without persistence (external).
func (r *restHandler) ValidateKNByEx(c *gin.Context) {
	logger.Debug("Handler ValidateKNByEx Start")
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ValidateKN(c, visitor)
}

// ValidateKN validates knowledge network dependencies without persistence.
func (r *restHandler) ValidateKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler ValidateKN Start")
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
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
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

	kn := interfaces.KN{}
	if err = c.ShouldBindJSON(&kn); err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	kn.KNID = knID
	kn.Branch = branch

	if err = ValidateKN(ctx, &kn); err != nil {
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	if len(kn.ObjectTypes) > 0 {
		if err = ValidateObjectTypes(ctx, kn.KNID, kn.ObjectTypes, strictMode); err != nil {
			oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
			rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
			return
		}
	}
	if len(kn.RelationTypes) > 0 {
		if err = ValidateRelationTypes(ctx, kn.KNID, kn.RelationTypes, strictMode); err != nil {
			oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
			rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
			return
		}
	}
	if len(kn.ActionTypes) > 0 {
		if err = ValidateActionTypes(ctx, kn.KNID, kn.ActionTypes, strictMode); err != nil {
			oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
			rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
			return
		}
	}
	if len(kn.ConceptGroups) > 0 {
		for _, cg := range kn.ConceptGroups {
			if err = ValidateConceptGroup(ctx, cg); err != nil {
				oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
				rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
				return
			}
		}
	}
	if err = ValidateValueTypes(ctx, kn.ValueTypes); err != nil {
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	if err = r.kns.ValidateKN(ctx, &kn, strictMode, mode); err != nil {
		if replyDependencyValidationError(c, span, err) {
			return
		}
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"valid": false, "detail": err.Error()})
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]bool{"valid": true})
}

// Update knowledge networks (internal).
func (r *restHandler) UpdateKNByIn(c *gin.Context) {
	logger.Debug("Handler UpdateKNByIn Start")
	// Internal endpoints read user_id from the header.
	visitor := visitor.GenerateVisitor(c)
	r.UpdateKN(c, visitor)
}

// Update knowledge networks (external).
func (r *restHandler) UpdateKNByEx(c *gin.Context) {
	logger.Debug("Handler UpdateKNByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.UpdateKN(c, visitor)
}

// Update a knowledge network.
func (r *restHandler) UpdateKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler UpdateKN Start")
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
	// Changing skill_content changes the draft as a whole; changing only the basic information
	// needs no precondition. A body that fails to bind is reported below.
	fields := struct {
		SkillContent *string `json:"skill_content"`
	}{}
	need := preconditionNone
	if c.ShouldBindBodyWith(&fields, binding.JSON) == nil && fields.SkillContent != nil {
		need = preconditionDraftRevision
	}
	branch, branchOK := r.writeBranchNeeding(&ctx, c, knID, need)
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
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Bind request parameters. A request that leaves skill_content out keeps the stored value.
	kn := interfaces.KN{}
	err = c.ShouldBindBodyWith(&kn, binding.JSON)
	if err == nil {
		err = c.ShouldBindBodyWith(&fields, binding.JSON)
	}
	kn.KeepSkillContent = fields.SkillContent == nil
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	kn.KNID = knID
	kn.Branch = branch

	// Record API request parameters: c.Request.RequestURI and body.
	otellog.LogInfo(ctx, fmt.Sprintf("修改业务知识网络请求参数: [%s, %v]", c.Request.RequestURI, kn))

	// Load the existing resource by ID.
	oldKNName, exist, err := r.kns.CheckKNExistByID(ctx, knID, branch)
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

	// Validate required knowledge network fields, lengths, and enum values.
	err = ValidateKN(ctx, &kn)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("Validate knowledge network[%s] failed: %s. %v", kn.KNName,
			httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		span.SetAttributes(attr.Key("kn_name").String(kn.KNName))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// When the name or group changes, ensure the new name is available.
	ifNameModify := false
	if oldKNName != kn.KNName {
		ifNameModify = true
		_, exist, err = r.kns.CheckKNExistByName(ctx, kn.KNName, branch)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		if exist {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusForbidden,
				berrors.BknBackend_KnowledgeNetwork_KNNameExisted)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	kn.IfNameModify = ifNameModify

	// Update the resource by ID.
	err = r.kns.UpdateKN(ctx, nil, &kn, strictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler UpdateKN Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// Delete knowledge networks in batch.
func (r *restHandler) DeleteKN(c *gin.Context) {
	logger.Debug("Handler DeleteKN Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("删除业务知识网络请求参数: [%s]", c.Request.RequestURI))

	// Read the kn_id path parameter.
	knID := c.Param("kn_id")
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	span.SetAttributes(
		attr.Key("kn_id").String(knID),
		attr.Key("branch").String(branch),
	)

	kn, err := r.kns.GetKNByID(ctx, knID, branch, "")
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if kn == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Delete knowledge networks in batch.
	err = r.kns.DeleteKN(ctx, kn)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	c.Set("operation_audit_target_names", []string{kn.KNName})
	logger.Debug("Handler DeleteKN Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// List knowledge networks with pagination (internal).
func (r *restHandler) ListKNsByIn(c *gin.Context) {
	logger.Debug("Handler ListKNsByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.ListKNs(c, visitor)
}

// ListAuthorizationResources returns the main-branch knowledge-network catalog
// for internal authorization configuration. It does not authenticate or apply
// user-resource filtering; callers must be constrained by deployment topology.
func (r *restHandler) ListAuthorizationResources(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	offset := c.DefaultQuery("offset", interfaces.DEFAULT_OFFEST)
	limit := c.DefaultQuery("limit", interfaces.DEFAULT_LIMIT)
	sort := c.DefaultQuery("sort", "name")
	direction := c.DefaultQuery("direction", interfaces.ASC_DIRECTION)
	page, err := validatePaginationQueryParameters(ctx, offset, limit, sort, direction, interfaces.AUTHORIZATION_RESOURCE_SORT)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	resourceType := strings.TrimSpace(c.Query("resource_type"))
	if resourceType == "" || resourceType == "knowledge_network" {
		resources, total, err := r.kns.ListAuthorizationResources(ctx, interfaces.AuthorizationResourcesQuery{
			PaginationQueryParameters: page,
			Name:                      strings.TrimSpace(c.Query("name")),
			Branch:                    interfaces.MAIN_BRANCH,
		})
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
		rest.ReplyOK(c, http.StatusOK, map[string]any{"entries": resources, "total": total})
		return
	}

	parentType := strings.TrimSpace(c.Query("parent_type"))
	parentID := strings.TrimSpace(c.Query("parent_id"))
	if parentType != "knowledge_network" || parentID == "" {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("parent_type=knowledge_network and parent_id are required for child authorization resources")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	name := strings.TrimSpace(c.Query("name"))
	ctx = interfaces.WithAuthorizationResourceCatalog(ctx)
	entries := make([]*interfaces.AuthorizationResource, 0)
	var total int
	switch resourceType {
	case "object_type":
		items, count, listErr := r.ots.ListObjectTypes(ctx, nil, interfaces.ObjectTypesQueryParams{PaginationQueryParameters: page, NamePattern: name, Branch: interfaces.MAIN_BRANCH, KNID: parentID})
		for _, item := range items {
			entries = append(entries, &interfaces.AuthorizationResource{ID: parentID + "/" + item.OTID, Name: item.OTName})
		}
		total, err = count, listErr
	case "relation_type":
		items, count, listErr := r.rts.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{PaginationQueryParameters: page, NamePattern: name, Branch: interfaces.MAIN_BRANCH, KNID: parentID})
		for _, item := range items {
			entries = append(entries, &interfaces.AuthorizationResource{ID: parentID + "/" + item.RTID, Name: item.RTName})
		}
		total, err = count, listErr
	case "action_type":
		if r.ats == nil || !r.dynamicModelAvailable() {
			break
		}
		items, count, listErr := r.ats.ListActionTypeSummaries(ctx, interfaces.ActionTypesQueryParams{PaginationQueryParameters: page, NamePattern: name, Branch: interfaces.MAIN_BRANCH, KNID: parentID})
		for _, item := range items {
			entries = append(entries, &interfaces.AuthorizationResource{ID: parentID + "/" + item.ATID, Name: item.ATName})
		}
		total, err = count, listErr
	case "concept_group":
		items, count, listErr := r.cgs.ListConceptGroups(ctx, interfaces.ConceptGroupsQueryParams{PaginationQueryParameters: page, NamePattern: name, Branch: interfaces.MAIN_BRANCH, KNID: parentID})
		for _, item := range items {
			entries = append(entries, &interfaces.AuthorizationResource{ID: parentID + "/" + item.CGID, Name: item.CGName})
		}
		total, err = count, listErr
	case "metric":
		if logics.OMA != nil {
			items, count, listErr := logics.OMA.ListObjectMetrics(ctx, interfaces.ObjectMetricListQueryV1{
				KNID: parentID, Branch: interfaces.MAIN_BRANCH, Keyword: name,
				Offset: page.Offset, Limit: page.Limit,
			})
			total = count
			var hidden *httperrors.HTTPError
			if !errors.As(listErr, &hidden) || hidden.HTTPCode != http.StatusNotFound {
				err = listErr
			}
			for _, item := range items {
				entries = append(entries, &interfaces.AuthorizationResource{
					ID: parentID + "/" + item.Definition.ID, Name: item.Definition.Name,
				})
			}
		}
	default:
		err = httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("resource_type is invalid")
	}
	if err != nil {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_GetMetricsTotalFailed).WithErrorDetails(err.Error())
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"entries": entries, "total": total})
}

// List knowledge networks with pagination (external).
func (r *restHandler) ListKNsByEx(c *gin.Context) {
	logger.Debug("Handler ListKNsByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.ListKNs(c, visitor)
}

// List knowledge networks with pagination.
func (r *restHandler) ListKNs(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("ListKNs Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("分页获取业务知识网络列表请求参数: [%s]", c.Request.RequestURI))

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
		offset, limit, sort, direction, interfaces.KN_SORT)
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
	parameter := interfaces.KNsQueryParams{
		NamePattern: namePattern,
		Tag:         tag,
		Branch:      interfaces.MAIN_BRANCH,
	}
	parameter.Sort = pageParam.Sort
	parameter.Direction = pageParam.Direction
	parameter.Limit = pageParam.Limit
	parameter.Offset = pageParam.Offset

	// Get knowledge network summaries.
	knList, total, err := r.kns.ListKNs(ctx, parameter)
	result := map[string]any{"entries": knList, "total_count": total}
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

	logger.Debug("Handler ListKNs Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}

// Get knowledge network by ID (internal).
func (r *restHandler) GetKNByIn(c *gin.Context) {
	logger.Debug("Handler GetKNByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.GetKN(c, visitor)
}

// Get knowledge network by ID (external).
func (r *restHandler) GetKNByEx(c *gin.Context) {
	logger.Debug("Handler GetKNByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.GetKN(c, visitor)
}

// Get knowledge network by ID.
func (r *restHandler) GetKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetKN Start")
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

	mode := c.DefaultQuery(interfaces.QueryParam_Mode, "")
	if mode != "" && mode != interfaces.Mode_Export {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ModeInvalid", map[string]any{"value": mode})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_InvalidParameter_Mode).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	span.SetAttributes(attr.Key(interfaces.QueryParam_Mode).String(mode))

	// Statistics are optional and disabled by default.
	includeStatistics := c.DefaultQuery("include_statistics", interfaces.DEFAULT_INCLUDE_STATISTICS)
	includeStat, err := strconv.ParseBool(includeStatistics)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.IncludeStatisticsInvalid", map[string]any{"value": includeStatistics})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter_IncludeStatistics).
			WithErrorDetails(localizedText)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Get knowledge network details.
	kn, err := r.kns.GetKNByID(ctx, knID, branch, mode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if r.kvs != nil && mode != interfaces.Mode_Export && (r.versioningEntitled == nil || r.versioningEntitled()) {
		view, err := r.kvs.GetState(ctx, knID)
		if err != nil {
			replyKNVersionError(c, err)
			return
		}
		if view.Enabled {
			kn.Versioning = &interfaces.KNVersioningField{View: view}
		}
	}

	// Get concept statistics.
	if includeStat {
		statistics, err := r.kns.GetStatByKN(ctx, kn)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)

			// Set trace attributes for the error.
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		kn.Statistics = statistics
	}

	// Trim heavy fields at the source when detail_level=summary; full remains the backward-compatible default.
	// Fetch complete field mappings on demand from the object-types/:ot_ids and relation-types/:rt_ids endpoints.
	if c.DefaultQuery(interfaces.QueryParam_DetailLevel, interfaces.DetailLevel_Full) == interfaces.DetailLevel_Summary {
		kn.SlimForSummary()
	}

	logger.Debug("Handler GetKN Success")
	if mode == interfaces.Mode_Export {
		c.Header("Content-Disposition", exportContentDisposition(kn.KNName, kn.KNID))
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, kn)
}

func (r *restHandler) GetRelationTypePathsByIn(c *gin.Context) {
	logger.Debug("Handler GetRelationTypePathsByIn Start")
	// Internal endpoints read user_id from the header and defer authorization to the permission check.
	// Construct a visitor for the internal request.
	visitor := visitor.GenerateVisitor(c)
	r.GetRelationTypePaths(c, visitor)
}

// Find a concept subgraph in a knowledge network (external).
func (r *restHandler) GetRelationTypePathsByEx(c *gin.Context) {
	logger.Debug("Handler GetRelationTypePathsByEx Start")
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.GetRelationTypePaths(c, visitor)
}

// Find a concept subgraph in a knowledge network.
func (r *restHandler) GetRelationTypePaths(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler GetRelationTypePaths Start")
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

	// Bind request parameters.
	query := interfaces.RelationTypePathsBaseOnSource{}
	err := c.ShouldBindJSON(&query)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)

		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)

		rest.ReplyError(c, httpErr)
		return
	}

	query.KNID = knID
	query.Branch = branch

	// Validate x-http-method-override.
	err = ValidateHeaderMethodOverride(ctx, c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE))
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// The path length defaults to one hop and supports up to three hops.
	err = logics.ValidateRelationTypePathsQuery(ctx, &query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Verify that the knowledge network exists.
	kn, err := r.kns.GetKNByID(ctx, knID, branch, "")
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if kn == nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.KnowledgeNetworkNotFound", map[string]any{"knowledgeNetworkID": knID})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Get knowledge network details.
	result, err := r.kns.GetRelationTypePaths(ctx, query)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	httpResult := map[string]any{"entries": result}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	logger.Debug("Handler GetKN Success")
	rest.ReplyOK(c, http.StatusOK, httpResult)
}

// QueryKNNamesByIDs resolves knowledge network names by ID in batch for object-level authorization views.
// Requests use {"ids":[...]}; responses use {"entries":[{"id","name"}]}. Missing IDs are skipped and empty input returns empty entries.
// Authorization views must show referenced knowledge network names even without access, so this endpoint skips network filtering but still requires OAuth authentication.
func (r *restHandler) QueryKNNamesByIDs(c *gin.Context) {
	logger.Debug("Handler QueryKNNamesByIDs Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	if _, err := r.verifyOAuth(ctx, c); err != nil {
		return
	}

	req := interfaces.KNBatchNamesReq{}
	if err := c.ShouldBindJSON(&req); err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.RequestBindingFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if len(req.IDs) > interfaces.KN_BATCH_NAMES_MAX_IDS {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.IDsCountExceeded", map[string]any{"limit": interfaces.KN_BATCH_NAMES_MAX_IDS})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	resp, err := r.kns.GetKNNamesByIDs(ctx, req.IDs)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler QueryKNNamesByIDs Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, resp)
}

// List knowledge network resources with pagination.
func (r *restHandler) ListKnSrcs(c *gin.Context) {
	logger.Debug("tHandler ListKnSrcs Start")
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
	otellog.LogInfo(ctx, fmt.Sprintf("分页获取业务知识网络资源实例列表请求参数: [%s]", c.Request.RequestURI))

	// Read pagination parameters.
	namePattern := c.Query(RESOURCES_KEYWOED) // The unified resource platform uses keyword for resource-list searches.
	offset := c.DefaultQuery("offset", interfaces.DEFAULT_OFFEST)
	limit := c.DefaultQuery("limit", interfaces.DEFAULT_LIMIT)
	sort := c.DefaultQuery("sort", "name")
	direction := c.DefaultQuery("direction", interfaces.DESC_DIRECTION)

	// Validate pagination query parameters.
	pageParam, err := validatePaginationQueryParameters(ctx,
		offset, limit, sort, direction, interfaces.KN_SORT)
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
	parameter := interfaces.KNsQueryParams{
		NamePattern: namePattern,
	}
	parameter.Sort = pageParam.Sort
	parameter.Direction = pageParam.Direction
	parameter.Limit = pageParam.Limit
	parameter.Offset = pageParam.Offset

	// Get knowledge network summaries.
	resources, total, err := r.kns.ListKnSrcs(ctx, parameter)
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

	result := map[string]interface{}{"entries": resources, "total_count": total}

	logger.Debug("Handler ListKnSrcs Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}
