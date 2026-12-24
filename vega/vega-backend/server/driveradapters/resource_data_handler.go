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
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mitchellh/mapstructure"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"go.opentelemetry.io/otel/trace"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/visitor"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

// PostResourceDataByEx handles POST /api/vega-backend/v1/resources/:id/data (External).
// Dispatches based on X-HTTP-Method-Override header:
//
//	GET    → query (any category; returns entries + optional total_count)
//	POST   → batch create documents (dataset category only)
//	DELETE → delete documents by filter (dataset category only)
func (r *restHandler) PostResourceDataByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		_ = r.postResourceData(c, caller)
	}
}

// PostResourceDataByIn handles POST /api/vega-backend/in/v1/resources/:id/data (Internal).
func (r *restHandler) PostResourceDataByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	_ = r.postResourceData(c, caller)
}

// postResourceData 按方法覆盖头分发资源数据请求。
func (r *restHandler) postResourceData(c *gin.Context, caller hydra.Visitor) error {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	c.Request = c.Request.WithContext(ctx)
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	override := strings.ToUpper(c.GetHeader(interfaces.HTTP_HEADER_METHOD_OVERRIDE))
	switch override {
	case http.MethodGet:
		return r.queryResourceData(c, ctx, span)
	case http.MethodPost:
		r.createResourceData(c, ctx, span)
	case http.MethodDelete:
		r.deleteResourceDataByQuery(c, ctx, span)
	default:
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_OverrideMethod)
		otellog.LogError(ctx, fmt.Sprintf("%s. %v", httpErr.ErrorCode, httpErr.ErrorDetails), httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return httpErr
	}
	return nil
}

// queryResourceData handles POST /resources/:id/data + Override: GET.
// Generic resource-data query, supports any category.
func (r *restHandler) queryResourceData(c *gin.Context, ctx context.Context, span trace.Span) error {
	start := time.Now()
	resourceID := c.Param("id")
	var params interfaces.ResourceDataQueryParams
	if err := common.BindJSON(c.Request.Body, &params); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("invalid resource data query request body")
		otellog.LogError(ctx, "Bind resource data query request failed", httpErr)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return httpErr
	}
	result, category, err := r.rds.QueryByID(ctx, resourceID, &params)
	if err != nil {
		httpErr := proxyResourceHTTPError(ctx, err, verrors.VegaBackend_Resource_InternalError)
		telemetryErr := resourceErrorForTelemetry(category, httpErr)
		otellog.LogError(ctx, "Query resource data failed", telemetryErr)
		oteltrace.AddHttpAttrs4HttpError(span, telemetryErr)
		rest.ReplyError(c, httpErr)
		return err
	}

	resultData := map[string]any{
		"query_source":   result.QuerySource,
		"entries":        result.Entries,
		"is_approximate": result.IsApproximate,
		"is_sorted":      result.IsSorted,
	}
	if result.TotalCount != nil {
		resultData["total_count"] = *result.TotalCount
	}
	if result.Paging != nil {
		resultData["paging"] = result.Paging
	}
	if len(result.Warnings) > 0 {
		resultData["warnings"] = result.Warnings
	}

	logger.Debug("Handler queryResourceData Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOkWithHeaders(c, http.StatusOK, resultData, map[string]string{
		interfaces.X_REQUEST_TOOK: time.Since(start).String(),
	})
	return nil
}

// createResourceData handles POST /resources/:id/data + Override: POST.
// Create one document; dataset category only.
func (r *restHandler) createResourceData(c *gin.Context, ctx context.Context, span trace.Span) {
	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_DATA_WRITE)
	if !ok {
		return
	}

	var document map[string]any
	if err := common.BindJSON(c.Request.Body, &document); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(err.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	docID, err := r.ds.CreateDocument(ctx, resource, document)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError_CreateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler createResourceData Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusCreated)
	rest.ReplyOK(c, http.StatusCreated, map[string]any{"id": docID})
}

// deleteResourceDataByQuery handles POST /resources/:id/data + Override: DELETE.
// Delete documents by filter; dataset category only. Body must carry a non-empty filter.
func (r *restHandler) deleteResourceDataByQuery(c *gin.Context, ctx context.Context, span trace.Span) {
	start := time.Now()

	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_DATA_WRITE)
	if !ok {
		return
	}

	var params interfaces.ResourceDataQueryParams
	if err := common.BindJSON(c.Request.Body, &params); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(err.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if params.FilterCondition == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("filter is required for delete-by-query (empty filter would delete all documents)")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	var actualCond *interfaces.FilterCondCfg
	if err := mapstructure.Decode(params.FilterCondition, &actualCond); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterCondition).
			WithErrorDetails(fmt.Sprintf("mapstructure decode filters failed: %s", err.Error()))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if actualCond == nil || actualCond.Operation == "" {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterCondition).
			WithErrorDetails("delete-by-query requires a filter condition with an operation")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	params.FilterCondCfg = actualCond

	result, err := r.ds.DeleteDocumentsByQuery(ctx, resource, &params)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler deleteResourceDataByQuery Success")
	status := http.StatusNoContent
	var body any
	if strings.EqualFold(strings.TrimSpace(c.Query("return_result")), "true") {
		status = http.StatusOK
		body = result
	}
	oteltrace.AddHttpAttrs4Ok(span, status)
	rest.ReplyOkWithHeaders(c, status, body, map[string]string{
		interfaces.X_REQUEST_TOOK: time.Since(start).String(),
	})
}

// =========================== PUT /resources/:id/data ===========================

// PutResourceDataByEx 批量完整替换 Dataset 文档。
func (r *restHandler) PutResourceDataByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.putResourceData(c, caller)
	}
}

func (r *restHandler) PutResourceDataByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.putResourceData(c, caller)
}

func (r *restHandler) putResourceData(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_DATA_WRITE)
	if !ok {
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, interfaces.MaxDatasetBulkBodyBytes)
	var request struct {
		Entries []map[string]any `json:"entries"`
	}
	data, err := io.ReadAll(c.Request.Body)
	if err == nil {
		err = jsoncodec.Unmarshal(data, &request)
	}
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(err.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	if len(request.Entries) == 0 || len(request.Entries) > interfaces.MaxDatasetBulkDocuments {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails("bulk request must contain 1 to 1000 documents")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	results, err := r.ds.BulkReplaceDocuments(ctx, resource, request.Entries)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError_UpdateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"entries": results})
}

// =========================== GET /resources/:id/data/:docid ===========================

// GetResourceDataDocByEx handles GET /api/vega-backend/v1/resources/:id/data/:docid (External).
func (r *restHandler) GetResourceDataDocByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.getResourceDataDoc(c, caller)
	}
}

// GetResourceDataDocByIn handles GET /api/vega-backend/in/v1/resources/:id/data/:docid (Internal).
func (r *restHandler) GetResourceDataDocByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.getResourceDataDoc(c, caller)
}

// getResourceDataDoc reads one or more documents.
func (r *restHandler) getResourceDataDoc(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_QUERY_DATA)
	if !ok {
		return
	}

	warning, err := resourcelogic.EnsureResourceQueryable(ctx, resource)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if warning != "" {
		otellog.LogWarn(ctx, "Query hit deprecated resource: "+warning)
	}

	docIDs := parseRawIDs(c.Param("docid"))
	if len(docIDs) == 0 {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("at least one document id is required")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	ignoreMissing := strings.EqualFold(strings.TrimSpace(c.Query("ignore_missing")), "true")

	documents, err := r.ds.GetDocuments(ctx, resource, docIDs, ignoreMissing)
	if err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	fieldTypes := index.TemporalResultFieldTypes(resource.SchemaDefinition)
	dateFormats := index.TemporalResultFormats(resource.SchemaDefinition, nil)
	dateLocation, _ := common.ServerLocation()
	entries := make([]map[string]any, 0, len(documents))
	for _, document := range documents {
		if document == nil {
			continue
		}
		if err := index.FormatTemporalResultFields(document, fieldTypes, dateFormats, dateLocation); err != nil {
			httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
		entries = append(entries, document)
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"entries": entries})
}

// =========================== PUT /resources/:id/data/:docid ===========================

// PutResourceDataDocByEx handles PUT /api/vega-backend/v1/resources/:id/data/:docid (External).
// Single-document update; docid from path takes precedence over any `_id` field in body.
func (r *restHandler) PutResourceDataDocByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.putResourceDataDoc(c, caller)
	}
}

// PutResourceDataDocByIn handles PUT /api/vega-backend/in/v1/resources/:id/data/:docid (Internal).
func (r *restHandler) PutResourceDataDocByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.putResourceDataDoc(c, caller)
}

// putResourceDataDoc updates a single document.
func (r *restHandler) putResourceDataDoc(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_DATA_WRITE)
	if !ok {
		return
	}

	docID := strings.TrimSpace(c.Param("docid"))
	if docID == "" {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("exactly one document id is required")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	var doc map[string]any
	if err := common.BindJSON(c.Request.Body, &doc); err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
			WithErrorDetails(err.Error())
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if doc == nil {
		doc = map[string]any{}
	}
	if bodyID, exists := doc[interfaces.FieldID]; exists {
		if s, ok := bodyID.(string); !ok || s != docID {
			logger.Warnf("PutResourceDataDoc: body._id (%v) overridden by path docid (%s)", bodyID, docID)
		}
	}
	doc[interfaces.FieldID] = docID

	if err := r.ds.ReplaceDocument(ctx, resource, docID, doc); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError_UpdateFailed)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler putResourceDataDoc Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	rest.ReplyOK(c, http.StatusOK, map[string]any{"id": docID})
}

// =========================== DELETE /resources/:id/data/:docid ===========================

// DeleteResourceDataByEx handles DELETE /api/vega-backend/v1/resources/:id/data/:docid (External).
// Deletes one or more documents by IDs. Missing IDs reject the whole request by default;
// callers can opt into skipping them with ?ignore_missing=true.
func (r *restHandler) DeleteResourceDataByEx(c *gin.Context) {
	caller, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err == nil {
		r.deleteResourceData(c, caller)
	}
}

// DeleteResourceDataByIn handles DELETE /api/vega-backend/in/v1/resources/:id/data/:docid (Internal).
func (r *restHandler) DeleteResourceDataByIn(c *gin.Context) {
	caller := visitor.GenerateVisitor(c)
	r.deleteResourceData(c, caller)
}

// deleteResourceData deletes documents in batches by ID.
func (r *restHandler) deleteResourceData(c *gin.Context, caller hydra.Visitor) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{ID: caller.ID, Type: string(caller.Type)}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	resource, ok := r.requireDatasetResource(c, ctx, span, c.Param("id"), interfaces.OPERATION_TYPE_DATA_WRITE)
	if !ok {
		return
	}

	docIDs := parseRawIDs(c.Param("docid"))
	if len(docIDs) == 0 {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("at least one document id is required")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	ignoreMissing := strings.EqualFold(strings.TrimSpace(c.Query("ignore_missing")), "true")

	if err := r.ds.DeleteDocuments(ctx, resource, docIDs, ignoreMissing); err != nil {
		httpErr := httpErrorOrInternal(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debug("Handler deleteResourceData Success")
	oteltrace.AddHttpAttrs4Ok(span, http.StatusNoContent)
	rest.ReplyOK(c, http.StatusNoContent, nil)
}

// =========================== helpers ===========================

// requireDatasetResource loads resource by id and verifies it exists with category=dataset.
// On failure replies with the appropriate HTTP error and returns ok=false.
func (r *restHandler) requireDatasetResource(c *gin.Context, ctx context.Context, span trace.Span,
	id, operation string) (*interfaces.Resource, bool) {
	resource, err := r.resourceForDataOperation(ctx, id, operation)
	if err != nil {
		httpErr := proxyResourceHTTPError(ctx, err, verrors.VegaBackend_Resource_InternalError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, false
	}
	if resource == nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Resource_NotFound)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, false
	}
	if resource.Category != interfaces.ResourceCategoryDataset {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory).
			WithErrorDetails(fmt.Sprintf("operation requires resource category=dataset, got: %s", resource.Category))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return nil, false
	}
	return resource, true
}

// resourceForDataOperation authorizes the data operation independently from
// resource:view_detail, then loads the resource needed to execute it.
func (r *restHandler) resourceForDataOperation(ctx context.Context, id, operation string) (*interfaces.Resource, error) {
	if err := r.checkResourcePermission(ctx, id, operation); err != nil {
		return nil, err
	}
	return r.rs.InternalGetByID(ctx, nil, id)
}
