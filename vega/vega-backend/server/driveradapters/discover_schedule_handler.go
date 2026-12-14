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

// =========================== POST /discover-schedules ===========================

// CreateDiscoverScheduleByEx handles POST /api/vega-backend/v1/discover-schedules (External).
func (r *restHandler) CreateDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.createDiscoverSchedule(c, caller)
	}
}

// CreateDiscoverScheduleByIn handles POST /api/vega-backend/in/v1/discover-schedules (Internal).
func (r *restHandler) CreateDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.createDiscoverSchedule(c, caller)
}

func (r *restHandler) createDiscoverSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	var req interfaces.DiscoverScheduleRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("invalid request body")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := ValidateDiscoverScheduleRequest(ctx, &req); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	catalog, err := r.cs.GetByID(ctx, req.CatalogID, false)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if catalog == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if catalog.Type != interfaces.CatalogTypePhysical {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_Type).
			WithErrorDetails("discover schedules are only supported for physical catalogs")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	scheduleID, err := r.dss.Create(ctx, &req)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_CreateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler CreateDiscoverSchedule Success")
	c.Set(operationAuditTargetIDKey, scheduleID)
	oteltrace.AddHttpAttrs4Ok(span, http.StatusCreated)
	rest.ReplyOK(c, http.StatusCreated, gin.H{"id": scheduleID})
}

// =========================== GET /discover-schedules ===========================

// ListDiscoverSchedulesByEx handles GET /api/vega-backend/v1/discover-schedules (External).
func (r *restHandler) ListDiscoverSchedulesByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.listDiscoverSchedules(c, caller)
	}
}

// ListDiscoverSchedulesByIn handles GET /api/vega-backend/in/v1/discover-schedules (Internal).
func (r *restHandler) ListDiscoverSchedulesByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.listDiscoverSchedules(c, caller)
}

func (r *restHandler) listDiscoverSchedules(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	offset := common.GetQueryOrDefault(c, "offset", interfaces.DEFAULT_OFFSET)
	limit := common.GetQueryOrDefault(c, "limit", interfaces.DEFAULT_LIMIT)
	sort := common.GetQueryOrDefault(c, "sort", interfaces.DiscoverScheduleSortUpdateTime)
	direction := common.GetQueryOrDefault(c, "direction", interfaces.DESC_DIRECTION)

	pageParam, err := validatePaginationQueryParams(ctx,
		offset, limit, sort, direction, interfaces.DISCOVER_SCHEDULE_SORT)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode,
			httpErr.ErrorDetails), nil)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	params := interfaces.DiscoverScheduleQueryParams{
		PaginationQueryParams: pageParam,
		Name:                  strings.TrimSpace(c.Query("name")),
		CatalogID:             c.Query("catalog_id"),
		Strategy:              c.Query("strategy"),
	}
	if enabledStr := c.Query("enabled"); enabledStr != "" {
		v, err := strconv.ParseBool(enabledStr)
		if err != nil {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
				WithErrorDetails(fmt.Sprintf("invalid enabled value: %s", enabledStr))
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		params.Enabled = &v
	}
	if params.Strategy != "" && !interfaces.IsValidDiscoverStrategy(params.Strategy) {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_DiscoverSchedule_InvalidStrategies).
			WithErrorDetails(fmt.Sprintf("invalid strategy: %s", params.Strategy))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	entries, total, err := r.dss.List(ctx, params)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, gin.H{"entries": entries, "total_count": total})
}

// =========================== GET /discover-schedules/:id ===========================

// GetDiscoverScheduleByEx handles GET /api/vega-backend/v1/discover-schedules/:id (External).
func (r *restHandler) GetDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.getDiscoverSchedule(c, caller)
	}
}

// GetDiscoverScheduleByIn handles GET /api/vega-backend/in/v1/discover-schedules/:id (Internal).
func (r *restHandler) GetDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.getDiscoverSchedule(c, caller)
}

func (r *restHandler) getDiscoverSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")
	schedule, err := r.dss.GetByID(ctx, id)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if schedule == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverSchedule_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, schedule)
}

// =========================== PUT /discover-schedules/:id ===========================

// UpdateDiscoverScheduleByEx handles PUT /api/vega-backend/v1/discover-schedules/:id (External).
func (r *restHandler) UpdateDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.updateDiscoverSchedule(c, caller)
}

// UpdateDiscoverScheduleByIn handles PUT /api/vega-backend/in/v1/discover-schedules/:id (Internal).
func (r *restHandler) UpdateDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.updateDiscoverSchedule(c, caller)
}

func (r *restHandler) updateDiscoverSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")

	current, err := r.dss.GetByID(ctx, id)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if current == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverSchedule_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	var req interfaces.DiscoverScheduleRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("invalid request body")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := ValidateDiscoverScheduleRequest(ctx, &req); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if err := validateExpectedUpdateTime(ctx, req.ExpectedUpdateTime); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Strict checks: catalog_id / enabled are read-only here.
	if req.CatalogID != current.CatalogID {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_DiscoverSchedule_CatalogMismatch).
			WithErrorDetails(fmt.Sprintf("catalog_id is read-only; current=%s, body=%s", current.CatalogID, req.CatalogID))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if req.Enabled != current.Enabled {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_DiscoverSchedule_EnabledFieldNotAllowed).
			WithErrorDetails("use POST /discover-schedules/{id}/enable or /disable to change enabled state")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := r.dss.Update(ctx, current, &req); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_UpdateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler UpdateDiscoverSchedule Success")
	c.Set("operation_audit_target_names", []string{current.Name})

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// =========================== DELETE /discover-schedules/:id ===========================

// DeleteDiscoverScheduleByEx handles DELETE /api/vega-backend/v1/discover-schedules/:id (External).
func (r *restHandler) DeleteDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.deleteDiscoverSchedule(c, caller)
	}
}

// DeleteDiscoverScheduleByIn handles DELETE /api/vega-backend/in/v1/discover-schedules/:id (Internal).
func (r *restHandler) DeleteDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.deleteDiscoverSchedule(c, caller)
}

func (r *restHandler) deleteDiscoverSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")

	current, err := r.dss.GetByID(ctx, id)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if current == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverSchedule_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := r.dss.Delete(ctx, current); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_DeleteFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	c.Set("operation_audit_target_names", []string{current.Name})

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// =========================== POST /discover-schedules/:id/enable ===========================

// EnableDiscoverScheduleByEx handles POST /api/vega-backend/v1/discover-schedules/:id/enable (External).
func (r *restHandler) EnableDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.setDiscoverScheduleEnabled(c, caller, true)
	}
}

// EnableDiscoverScheduleByIn handles POST /api/vega-backend/in/v1/discover-schedules/:id/enable (Internal).
func (r *restHandler) EnableDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.setDiscoverScheduleEnabled(c, caller, true)
}

// DisableDiscoverScheduleByEx handles POST /api/vega-backend/v1/discover-schedules/:id/disable (External).
func (r *restHandler) DisableDiscoverScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.setDiscoverScheduleEnabled(c, caller, false)
	}
}

// DisableDiscoverScheduleByIn handles POST /api/vega-backend/in/v1/discover-schedules/:id/disable (Internal).
func (r *restHandler) DisableDiscoverScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.setDiscoverScheduleEnabled(c, caller, false)
}

// setDiscoverScheduleEnabled 封装启用和禁用调度的公共逻辑。
// 重复设置相同状态时仍通过 update_time 校验读取后的并发更新。
func (r *restHandler) setDiscoverScheduleEnabled(c *gin.Context, caller hydra.Visitor, enabled bool) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	id := c.Param("id")

	current, err := r.dss.GetByID(ctx, id)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_GetFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if current == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_DiscoverSchedule_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if err := r.dss.UpdateEnabled(ctx, current, enabled); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_DiscoverSchedule_InternalError_UpdateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	c.Set("operation_audit_target_names", []string{current.Name})

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}
