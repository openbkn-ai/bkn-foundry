// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func (r *restHandler) GetCatalogHealthCheckScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.getCatalogHealthCheckSchedule(c, caller)
	}
}

func (r *restHandler) GetCatalogHealthCheckScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.getCatalogHealthCheckSchedule(c, caller)
}

func (r *restHandler) getCatalogHealthCheckSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	catalogID := c.Param("id")
	span.SetAttributes(attr.Key("catalog_id").String(catalogID))

	catalog, err := r.cs.GetByID(ctx, catalogID, false)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err,
			verrors.VegaBackend_CatalogHealthCheckSchedule_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if catalog.Type != interfaces.CatalogTypePhysical {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			verrors.VegaBackend_CatalogHealthCheckSchedule_InvalidParameter).
			WithErrorDetails("health check schedules are only supported for physical catalogs")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	schedule, err := r.hcss.GetByCatalogID(ctx, catalogID)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err,
			verrors.VegaBackend_CatalogHealthCheckSchedule_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, schedule)
}

func (r *restHandler) UpdateCatalogHealthCheckScheduleByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.updateCatalogHealthCheckSchedule(c, caller)
	}
}

func (r *restHandler) UpdateCatalogHealthCheckScheduleByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.updateCatalogHealthCheckSchedule(c, caller)
}

func (r *restHandler) updateCatalogHealthCheckSchedule(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	catalogID := c.Param("id")
	span.SetAttributes(attr.Key("catalog_id").String(catalogID))

	var req interfaces.CatalogHealthCheckScheduleRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails("invalid request body")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if err := validateExpectedUpdateTime(ctx, req.ExpectedUpdateTime); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_CatalogHealthCheckSchedule_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	schedule, err := r.hcss.Update(ctx, catalogID, &req)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err,
			verrors.VegaBackend_CatalogHealthCheckSchedule_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if r.auditRecorder != nil && r.cs != nil {
		if catalog, getErr := r.cs.GetByID(ctx, catalogID, false); getErr == nil && catalog != nil && catalog.Name != "" {
			c.Set("operation_audit_target_names", []string{catalog.Name})
		}
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, schedule)
}
