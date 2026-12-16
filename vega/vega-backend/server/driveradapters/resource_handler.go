// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package driveradapters provides HTTP handlers (primary adapters).
package driveradapters

import (
	"context"
	"fmt"
	"net/http"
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

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// ========== ListResources ==========

// ListResourcesByEx handles GET /api/vega-backend/v1/resources (External)
func (r *restHandler) ListResourcesByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.listResources(c, caller)
	}
}

// ListResourcesByIn handles GET /api/vega-backend/in/v1/resources (Internal)
func (r *restHandler) ListResourcesByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	r.listResources(c, caller)
}

// listResources is the shared implementation
func (r *restHandler) listResources(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	name := strings.TrimSpace(c.Query("name"))
	catalogID := c.Query("catalog_id")
	category := c.Query("category")
	status := c.Query("status")
	schema := c.Query("schema")
	lastDiscoverStatus := c.Query("last_discover_status")
	var enabled *bool
	if enabledStr := strings.TrimSpace(c.Query("enabled")); enabledStr != "" {
		value, err := strconv.ParseBool(enabledStr)
		if err != nil {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("invalid enabled: %s", enabledStr))
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		enabled = &value
	}
	offset := common.GetQueryOrDefault(c, "offset", interfaces.DEFAULT_OFFSET)
	limit := common.GetQueryOrDefault(c, "limit", interfaces.DEFAULT_LIMIT)
	sort := common.GetQueryOrDefault(c, "sort", interfaces.ResourceSortUpdateTime)
	direction := common.GetQueryOrDefault(c, "direction", interfaces.DESC_DIRECTION)

	// Verify the pagination query parameters
	pageParam, err := validatePaginationQueryParams(ctx,
		offset, limit, sort, direction, interfaces.RESOURCE_SORT)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	params := interfaces.ResourcesQueryParams{
		PaginationQueryParams: pageParam,
		Name:                  name,
		CatalogID:             catalogID,
		Category:              category,
		Status:                status,
		Schema:                schema,
		Enabled:               enabled,
		LastDiscoverStatus:    lastDiscoverStatus,
	}

	if err := ValidateResourceListQueryParams(ctx, params); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	entries, total, err := r.rs.List(ctx, params)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	result := map[string]any{
		"entries":     entries,
		"total_count": total,
	}

	logger.Debug("Handler ListResources Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}

// ========== CreateResource ==========

// CreateResourceByEx handles POST /api/vega-backend/v1/resources (External)
func (r *restHandler) CreateResourceByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.createResource(c, caller)
	}
}

// CreateResourceByIn handles POST /api/vega-backend/in/v1/resources (Internal)
func (r *restHandler) CreateResourceByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	r.createResource(c, caller)
}

// createResource is the shared implementation
func (r *restHandler) createResource(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	var req interfaces.CreateResourceRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("invalid resource request body")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := ValidateCreateResourceRequest(ctx, &req); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	resource, err := r.rs.Create(ctx, &req)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, resourceErrorForTelemetry(req.Category, httpErr))
		rest.ReplyError(c, httpErr)
		return
	}

	result := map[string]any{"id": resource.ID}
	c.Set(operationAuditTargetIDKey, resource.ID)

	logger.Debug("Handler CreateResource Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusCreated, result)
}

// ========== GetResources ==========

// GetResourcesByEx handles GET /api/vega-backend/v1/resources/:ids (External)
func (r *restHandler) GetResourcesByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		_, _ = r.getResources(c, caller)
	}
}

// GetResourcesByIn handles GET /api/vega-backend/in/v1/resources/:ids (Internal)
func (r *restHandler) GetResourcesByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	_, _ = r.getResources(c, caller)
}

// getResources writes the response and returns the requested resource IDs.
func (r *restHandler) getResources(c *gin.Context, caller hydra.Visitor) ([]string, error) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	c.Request = c.Request.WithContext(ctx)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	ids := parseRawIDs(c.Param("id"))
	if len(ids) == 0 {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("at least one resource id is required")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, httpErr
	}

	// By default any missing id 404s the whole request (all-or-nothing), for both
	// single- and multi-id GETs — matching the strict default of the sibling
	// batch DELETE. ?ignore_missing=true opts into tolerance: skip the missing
	// ids and return the found ones (the caller detects drops from fewer entries
	// than ids requested). That opt-in is the display-resolution escape hatch for
	// a stale object-grant pointing at a removed resource.
	ignoreMissing := strings.EqualFold(strings.TrimSpace(c.Query("ignore_missing")), "true")

	resources, err := r.rs.GetByIDs(ctx, ids, true)
	if err != nil {
		httpErr := proxyResourceHTTPError(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return ids, err
	}

	if !ignoreMissing && len(resources) != len(ids) {
		for _, id := range ids {
			found := false
			for _, resource := range resources {
				if resource.ID == id {
					found = true
					break
				}
			}
			if !found {
				httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound,
					verrors.VegaBackend_Resource_NotFound).WithErrorDetails(fmt.Sprintf("id %s not found", id))
				oteltrace.AddHttpAttrs4HttpError(span, httpErr)
				rest.ReplyError(c, httpErr)
				return ids, httpErr
			}
		}
	}
	result := map[string]any{"entries": resources}

	logger.Debug("Handler GetResource Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
	return ids, nil
}

// ========== GetResourceSchema ==========

// GetResourceSchemaByIn 校验指定操作的资源权限并返回 Schema。
func (r *restHandler) GetResourceSchemaByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.getResourceSchema(c, caller)
}

func (r *restHandler) getResourceSchema(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	operation := strings.TrimSpace(c.DefaultQuery("operation", interfaces.OPERATION_TYPE_VIEW_DETAIL))
	if operation != interfaces.OPERATION_TYPE_VIEW_DETAIL && operation != interfaces.OPERATION_TYPE_QUERY_DATA {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	resourceID := strings.TrimSpace(c.Param("id"))
	resource, err := r.rs.InternalGetByID(ctx, nil, resourceID)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if resource == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := r.checkResourcePermission(ctx, resourceID, operation); err != nil {
		httpErr := proxyResourceHTTPError(ctx, err, verrors.VegaBackend_InternalError_CheckPermissionFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	schema := resource.SchemaDefinition
	if schema == nil {
		schema = []*interfaces.Property{}
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{
		"id": resource.ID, "name": resource.Name, "category": resource.Category, "schema_definition": schema,
	})
}

// ========== UpdateResource ==========

// UpdateResourceByEx handles PUT /api/vega-backend/v1/resources/:id (External)
func (r *restHandler) UpdateResourceByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.updateResource(c, caller)
	}
}

// UpdateResourceByIn handles PUT /api/vega-backend/in/v1/resources/:id (Internal)
func (r *restHandler) UpdateResourceByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	r.updateResource(c, caller)
}

// updateResource is the shared implementation
func (r *restHandler) updateResource(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")

	var req interfaces.UpdateResourceRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("invalid resource request body")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := ValidateUpdateResourceRequest(ctx, &req, id); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := r.rs.Update(ctx, &req); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, redactResourceErrorForTelemetry(httpErr, "Resource operation failed"))
		rest.ReplyError(c, httpErr)
		return
	}

	if r.auditRecorder != nil {
		// The validated name is the value persisted by a successful Update.
		c.Set("operation_audit_target_names", []string{req.Name})
	}

	logger.Debug("Handler UpdateResource Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// resourceErrorForTelemetry 为 API Resource 保留安全的诊断信息，正文只随原错误响应返回。
func resourceErrorForTelemetry(category string, httpErr *httperrors.HTTPError) *httperrors.HTTPError {
	if category != interfaces.ResourceCategoryAPI {
		return httpErr
	}
	return redactResourceErrorForTelemetry(httpErr, "API resource operation failed")
}

func redactResourceErrorForTelemetry(httpErr *httperrors.HTTPError, details string) *httperrors.HTTPError {
	safeErr := *httpErr
	safeErr.ErrorDetails = details
	safeErr.Metadata = make(map[string]any, 2)
	for _, field := range []string{"stage", "upstream_status"} {
		if value, ok := httpErr.Metadata[field]; ok {
			safeErr.Metadata[field] = value
		}
	}
	return &safeErr
}

// EnableResourceByEx handles POST /api/vega-backend/v1/resources/:id/enable.
func (r *restHandler) EnableResourceByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.setResourceEnabled(c, caller, true)
	}
}

// EnableResourceByIn handles POST /api/vega-backend/in/v1/resources/:id/enable.
func (r *restHandler) EnableResourceByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.setResourceEnabled(c, caller, true)
}

// DisableResourceByEx handles POST /api/vega-backend/v1/resources/:id/disable.
func (r *restHandler) DisableResourceByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.setResourceEnabled(c, caller, false)
	}
}

// DisableResourceByIn handles POST /api/vega-backend/in/v1/resources/:id/disable.
func (r *restHandler) DisableResourceByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.setResourceEnabled(c, caller, false)
}

func (r *restHandler) setResourceEnabled(c *gin.Context, caller hydra.Visitor, enabled bool) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")
	object, err := r.rs.SetEnabled(ctx, id, enabled)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if object != nil {
		c.Set("operation_audit_target_names", []string{object.Name})
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// ========== DeleteResources ==========

// DeleteResourcesByEx handles DELETE /api/vega-backend/v1/resources/:ids (External)
func (r *restHandler) DeleteResourcesByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.deleteResources(c, caller)
	}
}

// DeleteResourcesByIn handles DELETE /api/vega-backend/in/v1/resources/:ids (Internal)
func (r *restHandler) DeleteResourcesByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	r.deleteResources(c, caller)
}

// deleteResources is the shared implementation
func (r *restHandler) deleteResources(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	ids := parseRawIDs(c.Param("id"))
	if len(ids) == 0 {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("at least one resource id is required")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	ignoreMissing := strings.EqualFold(c.Query("ignore_missing"), "true")
	onlyIfStale := strings.EqualFold(c.Query("only_if_stale"), "true")
	if onlyIfStale && ignoreMissing {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("only_if_stale cannot be combined with ignore_missing")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if r.auditRecorder != nil {
		if resources, err := r.rs.GetByIDs(ctx, ids, false); err == nil {
			names := []string{}
			for _, resource := range resources {
				names = append(names, resource.Name)
			}
			if len(names) == len(ids) {
				c.Set("operation_audit_target_names", names)
			}
		}
	}
	if err := r.rs.DeleteByIDs(ctx, ids, ignoreMissing, onlyIfStale); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler DeleteResource Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// DiscoverResourceByEx handles POST /api/vega-backend/v1/resources/:id/discover.
func (r *restHandler) DiscoverResourceByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.discoverResource(c, caller)
	}
}

// DiscoverResourceByIn handles POST /api/vega-backend/in/v1/resources/:id/discover.
func (r *restHandler) DiscoverResourceByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.discoverResource(c, caller)
}

func (r *restHandler) discoverResource(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	resource, err := r.rs.InternalGetByID(ctx, nil, c.Param("id"))
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if resource == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	strategy, err := readResourceDiscoverStrategy(c)
	if err != nil {
		rest.ReplyError(c, httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails(err.Error()))
		return
	}
	taskID, err := r.dts.Create(ctx, &interfaces.CreateDiscoverTaskRequest{
		Strategy:    strategy,
		CatalogID:   resource.CatalogID,
		ResourceID:  resource.ID,
		TriggerType: interfaces.DiscoverTaskTriggerManual,
	})
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"id": taskID})
}

func readResourceDiscoverStrategy(c *gin.Context) (string, error) {
	request := struct {
		Strategy string `json:"strategy"`
	}{Strategy: interfaces.DiscoverStrategyFullSync}
	if c.Request.ContentLength != 0 {
		if err := common.BindJSON(c.Request.Body, &request); err != nil {
			return "", err
		}
	}
	if request.Strategy == "" {
		request.Strategy = interfaces.DiscoverStrategyFullSync
	}
	if request.Strategy != interfaces.DiscoverStrategyFullSync && request.Strategy != interfaces.DiscoverStrategyCountOnly {
		return "", fmt.Errorf("unsupported single-resource discover strategy %q", request.Strategy)
	}
	return request.Strategy, nil
}

// PreviewResourceByEx 对外部草稿预览请求验证调用者身份。
func (r *restHandler) PreviewResourceByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.previewResource(c, caller)
	}
}

func (r *restHandler) PreviewResourceByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.previewResource(c, caller)
}

func (r *restHandler) previewResource(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	var req interfaces.CreateResourceRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		failure := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody)
		oteltrace.AddHttpAttrs4HttpError(span, failure)
		rest.ReplyError(c, failure)
		return
	}
	result, err := r.rs.Preview(ctx, &req)
	if err != nil {
		failure := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, failure)
		rest.ReplyError(c, failure)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, result)
}
