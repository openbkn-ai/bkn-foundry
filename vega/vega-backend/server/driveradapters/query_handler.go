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

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/raw_query"
)

// RawQueryByEx handles POST /api/vega-backend/v1/resources/query (External)
func (r *restHandler) RawQueryByEx(c *gin.Context) {
	// External network interface: Verify token
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		_, _ = r.rawQuery(c, caller)
	}
}

// RawQueryByIn handles POST /api/vega-backend/in/v1/resources/query (Internal)
func (r *restHandler) RawQueryByIn(c *gin.Context) {
	// Internal network interface: user_id is taken from the header
	caller := visitor.GenerateVisitor(c)
	_, _ = r.rawQuery(c, caller)
}

// CloseCursorByEx releases a cursor created by either query API.
func (r *restHandler) CloseCursorByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.closeCursor(c, caller)
	}
}

// CloseCursorByIn releases a cursor on the internal API.
func (r *restHandler) CloseCursorByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.closeCursor(c, caller)
}

func (r *restHandler) closeCursor(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	err := query_control.CloseCursorSession(ctx, c.Param("cursor"))
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, errors.VegaBackend_Query_ExecuteFailed)
		otellog.LogError(ctx, "Close cursor failed", httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	c.Status(http.StatusNoContent)
}

// rawQuery executes the query, writes the response, and returns the resolved resource IDs.
func (r *restHandler) rawQuery(c *gin.Context, caller hydra.Visitor) ([]string, error) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	c.Request = c.Request.WithContext(ctx)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	var req interfaces.RawQueryRequest
	if err := common.BindJSON(c.Request.Body, &req); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, errors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(err.Error())
		otellog.LogError(ctx, "Bind raw query request failed", httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, httpErr
	}

	// query_timeout_sec takes effect only on the first request; When a new page is created using the cursor session
	// The fixed value cannot be rewritten by the client.
	if req.QueryTimeoutSec != 0 && (req.QueryTimeoutSec < 1 || req.QueryTimeoutSec > 3600) {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, errors.VegaBackend_Query_InvalidParameter_QueryTimeout).
			WithErrorDetails(fmt.Sprintf("query_timeout_sec must be between 1 and 3600, got: %d", req.QueryTimeoutSec))
		otellog.LogError(ctx, "Query timeout is invalid", httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, httpErr
	}
	if !req.IsContinuation() && req.QueryTimeoutSec == 0 {
		req.QueryTimeoutSec = 60
	}

	qs := raw_query.NewRawQueryService(r.appSetting)
	resp, err := qs.Execute(ctx, &req)
	var resourceIDs []string
	if resp != nil {
		resourceIDs = resp.ResourceIDs
	}
	if err != nil {
		if len(resourceIDs) == 0 {
			resourceIDs = raw_query.RawQueryErrorResourceIDs(err)
		}
		httpErr := proxyResourceHTTPError(ctx, err, errors.VegaBackend_Query_ExecuteFailed)
		otellog.LogError(ctx, "Execute raw query failed", httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return resourceIDs, err
	}

	body := gin.H{"columns": resp.Columns, "entries": resp.Entries}
	if resp.TotalCount != nil {
		body["total_count"] = *resp.TotalCount
	}
	if resp.Paging != nil {
		body["paging"] = resp.Paging
	}
	if len(resp.Warnings) > 0 {
		body["warnings"] = resp.Warnings
	}
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, body)
	return resourceIDs, nil
}
