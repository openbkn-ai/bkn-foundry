// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.

package driveradapters

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// GetResourceSchemaForDependency returns only the schema needed for strict
// model validation, with the category that says whether the schema's field
// names are the ones a SQL statement binds to. It checks the exact operation declared by the binding
// source and never exposes the unrestricted internal resource read.
func (r *restHandler) GetResourceSchemaForDependency(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	operation := strings.TrimSpace(c.Query("operation"))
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

	caller := visitor.GenerateVisitor(c)
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: caller.ID, Type: string(caller.Type),
	})
	if err := r.rs.CheckResourcePermission(ctx, resourceID, operation); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_InternalError_CheckPermissionFailed)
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
