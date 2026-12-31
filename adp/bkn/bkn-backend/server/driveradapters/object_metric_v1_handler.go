// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/auth"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
)

// RegisterObjectMetricRoutes mounts the public and internal object-metric API
// contracts around an implementation supplied during paid-image assembly.
// Community binaries never call this function, so they expose no object-metric
// routes even though the stable HTTP adapter and DTO contracts remain in core.
func RegisterObjectMetricRoutes(
	engine *gin.Engine,
	appSetting *common.AppSetting,
	service interfaces.ObjectMetricServiceV1,
	entitlementMiddleware gin.HandlerFunc,
) {
	handler := &restHandler{
		appSetting: appSetting,
		as:         auth.NewAuthService(appSetting),
		oms:        service,
		kvs:        logics.KNVS,
	}
	public := engine.Group("/api/bkn-backend/v1")
	internal := engine.Group("/api/bkn-backend/in/v1")
	public.Use(rest.PrivateNoCacheMiddleware(), handler.finishDirectWrites())
	internal.Use(rest.PrivateNoCacheMiddleware(), handler.finishDirectWrites())
	if entitlementMiddleware != nil {
		public.Use(entitlementMiddleware)
		internal.Use(entitlementMiddleware)
	}

	public.GET("/object-metrics/capabilities", handler.GetObjectMetricCapabilitiesByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics", handler.verifyJsonContentType(), handler.CreateObjectMetricDraftByEx)
	public.GET("/knowledge-networks/:kn_id/object-metrics", handler.ListObjectMetricsByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/validate", handler.verifyJsonContentType(), handler.ValidateObjectMetricByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/preview", handler.verifyJsonContentType(), handler.PreviewObjectMetricByEx)
	public.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id", handler.GetObjectMetricByEx)
	public.PUT("/knowledge-networks/:kn_id/object-metrics/:metric_id", handler.verifyJsonContentType(), handler.UpdateObjectMetricDraftByEx)
	public.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id/deletion-check", handler.CheckObjectMetricVersionDeletionByEx)
	public.DELETE("/knowledge-networks/:kn_id/object-metrics/:metric_id", handler.DeleteObjectMetricVersionByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/versions", handler.CreateObjectMetricVersionByEx)
	public.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id/versions", handler.ListObjectMetricVersionsByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/validate", handler.ValidateObjectMetricVersionByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/publish", handler.PublishObjectMetricByEx)
	public.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/deprecate", handler.DeprecateObjectMetricByEx)
	// The internal routes below are for an in-cluster caller building metrics for a user, named by
	// the account headers: the public handlers and permission checks.
	internal.GET("/object-metrics/capabilities", handler.GetObjectMetricCapabilitiesByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics", handler.verifyJsonContentType(), handler.CreateObjectMetricDraftByIn)
	internal.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id", handler.GetObjectMetricByIn)
	internal.PUT("/knowledge-networks/:kn_id/object-metrics/:metric_id", handler.verifyJsonContentType(), handler.UpdateObjectMetricDraftByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/validate", handler.ValidateObjectMetricVersionByIn)
	internal.POST("/knowledge-networks/:kn_id/object-metrics/:metric_id/publish", handler.PublishObjectMetricByIn)
	internal.GET("/knowledge-networks/:kn_id/object-metrics", handler.ListObjectMetricsByIn)
	internal.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id/provenance", handler.GetObjectMetricProvenanceByIn)
	internal.GET("/knowledge-networks/:kn_id/object-metrics/:metric_id/execution-context", handler.GetObjectMetricExecutionContextByIn)
}

func bindObjectMetricDefinitionV1(c *gin.Context, target any) error {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return binding.Validator.ValidateStruct(target)
}

func (r *restHandler) objectMetricExternal(c *gin.Context, next func(*gin.Context, hydra.Visitor)) {
	vis, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	next(c, vis)
}

func objectMetricContext(c *gin.Context, vis hydra.Visitor) context.Context {
	return context.WithValue(c.Request.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: vis.ID, Type: string(vis.Type)})
}

// objectMetricWrite resolves the branch of a metric write like any definition write: a versioned
// network writes its draft and needs the preconditions of the method (428 without them), and
// kn_version is refused. The returned context carries the preconditions for the write transaction.
func (r *restHandler) objectMetricWrite(c *gin.Context, vis hydra.Visitor) (context.Context, string, bool) {
	ctx := objectMetricContext(c, vis)
	branch, ok := r.writeBranch(&ctx, c, c.Param("kn_id"))
	return ctx, branch, ok
}

func replyObjectMetricError(c *gin.Context, err error) {
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) {
		rest.ReplyError(c, httpErr)
		return
	}
	rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusInternalServerError, berrors.BknBackend_ObjectMetric_InternalError).WithErrorDetails(err.Error()))
}

func parseObjectMetricVersion(c *gin.Context) (int, bool) {
	raw := c.Query("version")
	if raw == "" {
		return 0, true
	}
	version, err := strconv.Atoi(raw)
	if err != nil || version < 1 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("version must be a positive integer"))
		return 0, false
	}
	return version, true
}

// populateObjectMetricOwnerNames projects only the owner object-type name after
// metric authorization has succeeded. It deliberately bypasses object-type
// authorization and does not expose the object-type definition or properties.
func (r *restHandler) populateObjectMetricOwnerNames(
	ctx context.Context,
	knID string,
	branch string,
	records []*interfaces.ObjectMetricRecordV1,
) ([]*interfaces.ObjectMetricRecordV1, error) {
	ownerIDs := make([]string, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		if record == nil || record.Definition.OwnerObjectTypeID == "" {
			continue
		}
		ownerID := record.Definition.OwnerObjectTypeID
		if _, exists := seen[ownerID]; exists {
			continue
		}
		seen[ownerID] = struct{}{}
		ownerIDs = append(ownerIDs, ownerID)
	}
	if len(ownerIDs) == 0 {
		return records, nil
	}
	objectTypeService := r.ots
	if objectTypeService == nil {
		objectTypeService = object_type.NewObjectTypeService(r.appSetting)
	}
	owners, err := objectTypeService.GetObjectTypesMapByIDs(ctx, knID, branch, ownerIDs, false)
	if err != nil {
		return nil, err
	}
	projected := make([]*interfaces.ObjectMetricRecordV1, len(records))
	for index, record := range records {
		if record == nil {
			continue
		}
		copy := *record
		copy.OwnerObjectTypeName = ""
		if owner := owners[copy.Definition.OwnerObjectTypeID]; owner != nil {
			copy.OwnerObjectTypeName = owner.OTName
		}
		projected[index] = &copy
	}
	return projected, nil
}

func parseRequiredObjectMetricVersion(c *gin.Context) (int, bool) {
	if c.Query("version") == "" {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("version is required"))
		return 0, false
	}
	return parseObjectMetricVersion(c)
}

func (r *restHandler) CreateObjectMetricDraftByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.createObjectMetricDraft)
}

func (r *restHandler) createObjectMetricDraft(c *gin.Context, vis hydra.Visitor) {
	var definition interfaces.ObjectMetricDefinitionV1
	if err := bindObjectMetricDefinitionV1(c, &definition); err != nil {
		replyObjectMetricError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(err.Error()))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, err := r.oms.CreateDraft(ctx, c.Param("kn_id"), branch, &definition)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusCreated, record)
}

func (r *restHandler) UpdateObjectMetricDraftByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.updateObjectMetricDraft)
}

func (r *restHandler) updateObjectMetricDraft(c *gin.Context, vis hydra.Visitor) {
	var definition interfaces.ObjectMetricDefinitionV1
	if err := bindObjectMetricDefinitionV1(c, &definition); err != nil {
		replyObjectMetricError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(err.Error()))
		return
	}
	if c.Query("version") != "" {
		version, ok := parseObjectMetricVersion(c)
		if !ok {
			return
		}
		if definition.Version != version {
			replyObjectMetricError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("definition.version must match query version"))
			return
		}
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, err := r.oms.UpdateDraft(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), &definition)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, record)
}

func (r *restHandler) GetObjectMetricByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.getObjectMetric)
}

// GetObjectMetricProvenanceByIn resolves an exact immutable version under
// caller-scoped metric view authorization. Drafts are never returned.
func (r *restHandler) GetObjectMetricProvenanceByIn(c *gin.Context) {
	version, ok := parseObjectMetricVersion(c)
	if !ok || version == 0 {
		if ok {
			c.Status(http.StatusBadRequest)
		}
		return
	}
	vis := visitor.GenerateVisitor(c)
	metricID := c.Param("metric_id")
	versions, err := r.oms.ListVersions(objectMetricContext(c, vis), c.Param("kn_id"),
		c.DefaultQuery("branch", interfaces.MAIN_BRANCH), metricID)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	for _, record := range versions {
		if record != nil && record.Definition.ID == metricID && record.Definition.Version == version &&
			(record.Definition.Lifecycle.Status == "published" || record.Definition.Lifecycle.Status == "deprecated") {
			rest.ReplyOK(c, http.StatusOK, record)
			return
		}
	}
	c.Status(http.StatusNotFound)
}

func (r *restHandler) getObjectMetric(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseObjectMetricVersion(c)
	if !ok {
		return
	}
	ctx := objectMetricContext(c, vis)
	branch, ok := r.readBranch(&ctx, c, c.Param("kn_id"))
	if !ok {
		return
	}
	record, err := r.oms.Get(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	projected, err := r.populateObjectMetricOwnerNames(ctx, c.Param("kn_id"), branch, []*interfaces.ObjectMetricRecordV1{record})
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	// The ETag a later write to a versioned network sends back as If-Match.
	if record.Revision != "" {
		c.Header("ETag", `"`+record.Revision+`"`)
	}
	rest.ReplyOK(c, http.StatusOK, projected[0])
}

func (r *restHandler) ListObjectMetricsByEx(c *gin.Context) {
	r.objectMetricExternal(c, func(c *gin.Context, vis hydra.Visitor) {
		r.listObjectMetrics(c, vis, true)
	})
}

// ListObjectMetricsByIn preserves the caller identity from internal headers;
// the service applies the same metric view permissions as the public list.
func (r *restHandler) ListObjectMetricsByIn(c *gin.Context) {
	r.listObjectMetrics(c, visitor.GenerateVisitor(c), false)
}

func (r *restHandler) listObjectMetrics(c *gin.Context, vis hydra.Visitor, includeOwnerNames bool) {
	offset, err := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if err != nil || offset < 0 {
		offset = 0
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if err != nil || limit < 1 || limit > 500 {
		limit = 20
	}
	ctx := objectMetricContext(c, vis)
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	if includeOwnerNames { // the public list resolves kn_version; the internal one reads the branch it is given
		var ok bool
		if branch, ok = r.readBranch(&ctx, c, c.Param("kn_id")); !ok {
			return
		}
	}
	result, err := r.oms.List(ctx, interfaces.ObjectMetricListQueryV1{
		KNID: c.Param("kn_id"), Branch: branch,
		OwnerObjectTypeID: c.Query("owner_object_type_id"), MetricType: c.Query("metric_type"),
		Status: c.Query("status"), Keyword: c.Query("keyword"), Offset: offset, Limit: limit,
	})
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	if includeOwnerNames {
		projected, err := r.populateObjectMetricOwnerNames(ctx, c.Param("kn_id"), branch, result.Entries)
		if err != nil {
			replyObjectMetricError(c, err)
			return
		}
		response := *result
		response.Entries = projected
		rest.ReplyOK(c, http.StatusOK, &response)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) GetObjectMetricCapabilitiesByIn(c *gin.Context) {
	rest.ReplyOK(c, http.StatusOK, r.oms.Capabilities())
}

func (r *restHandler) CreateObjectMetricDraftByIn(c *gin.Context) {
	r.createObjectMetricDraft(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) GetObjectMetricByIn(c *gin.Context) {
	r.getObjectMetric(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) UpdateObjectMetricDraftByIn(c *gin.Context) {
	r.updateObjectMetricDraft(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) ValidateObjectMetricVersionByIn(c *gin.Context) {
	r.validateObjectMetricVersion(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) PublishObjectMetricByIn(c *gin.Context) {
	r.publishObjectMetric(c, visitor.GenerateVisitor(c))
}

func (r *restHandler) CheckObjectMetricVersionDeletionByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.checkObjectMetricVersionDeletion)
}

func (r *restHandler) checkObjectMetricVersionDeletion(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseRequiredObjectMetricVersion(c)
	if !ok {
		return
	}
	// A read like any other: kn_version selects the network version checked, while version is
	// the metric's own version.
	ctx := objectMetricContext(c, vis)
	branch, ok := r.readBranch(&ctx, c, c.Param("kn_id"))
	if !ok {
		return
	}
	check, err := r.oms.CheckVersionDeletion(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, check)
}

func (r *restHandler) DeleteObjectMetricVersionByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.deleteObjectMetricVersion)
}

func (r *restHandler) deleteObjectMetricVersion(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseRequiredObjectMetricVersion(c)
	if !ok {
		return
	}
	c.Set("operation_audit_target_ids", []string{fmt.Sprintf("%s@%d", c.Param("metric_id"), version)})
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, err := r.oms.DeleteVersion(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	c.Set("operation_audit_target_ids", []string{fmt.Sprintf("%s@%d", firstNonEmpty(record.Definition.ID, c.Param("metric_id")), version)})
	c.Set("operation_audit_target_names", []string{record.Definition.Name})
	c.Status(http.StatusNoContent)
}

func (r *restHandler) CreateObjectMetricVersionByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.createObjectMetricVersion)
}

func (r *restHandler) ListObjectMetricVersionsByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.listObjectMetricVersions)
}

func (r *restHandler) listObjectMetricVersions(c *gin.Context, vis hydra.Visitor) {
	ctx := objectMetricContext(c, vis)
	branch, ok := r.readBranch(&ctx, c, c.Param("kn_id"))
	if !ok {
		return
	}
	entries, err := r.oms.ListVersions(ctx, c.Param("kn_id"), branch, c.Param("metric_id"))
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	projected, err := r.populateObjectMetricOwnerNames(ctx, c.Param("kn_id"), branch, entries)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, projected)
}

func (r *restHandler) createObjectMetricVersion(c *gin.Context, vis hydra.Visitor) {
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, err := r.oms.CreateNextDraft(ctx, c.Param("kn_id"), branch, c.Param("metric_id"))
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusCreated, record)
}

func (r *restHandler) ValidateObjectMetricByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.validateObjectMetric)
}

func (r *restHandler) ValidateObjectMetricVersionByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.validateObjectMetricVersion)
}

func (r *restHandler) validateObjectMetricVersion(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseObjectMetricVersion(c)
	if !ok {
		return
	}
	if version == 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("version is required"))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, issues, err := r.oms.ValidateVersion(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	if len(issues) > 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusUnprocessableEntity, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(issues))
		return
	}
	rest.ReplyOK(c, http.StatusOK, record)
}

func (r *restHandler) validateObjectMetric(c *gin.Context, vis hydra.Visitor) {
	var definition interfaces.ObjectMetricDefinitionV1
	if err := bindObjectMetricDefinitionV1(c, &definition); err != nil {
		replyObjectMetricError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(err.Error()))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	result, err := r.oms.Validate(ctx, c.Param("kn_id"), branch, &definition)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) PreviewObjectMetricByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.previewObjectMetric)
}

// GetObjectMetricExecutionContextByIn returns the immutable metric dependency
// closure to a 0.2.x ontology-query. The query routes read it in process now; the
// route stays only for the upgrade window, while the old ontology-query release
// still serves until the installer retires it, and can go in the next release.
// The caller identity is propagated through the internal account headers and the
// service still performs KN authorization.
func (r *restHandler) GetObjectMetricExecutionContextByIn(c *gin.Context) {
	version, ok := parseObjectMetricVersion(c)
	if !ok {
		return
	}
	if version == 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("an immutable metric version is required for execution"))
		return
	}
	vis := visitor.GenerateVisitor(c)
	result, err := r.oms.GetExecutionContext(
		objectMetricContext(c, vis),
		c.Param("kn_id"),
		c.DefaultQuery("branch", interfaces.MAIN_BRANCH),
		c.Param("metric_id"),
		version,
	)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) previewObjectMetric(c *gin.Context, vis hydra.Visitor) {
	var definition interfaces.ObjectMetricDefinitionV1
	if err := bindObjectMetricDefinitionV1(c, &definition); err != nil {
		replyObjectMetricError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(err.Error()))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	result, err := r.oms.Preview(ctx, c.Param("kn_id"), branch, &definition)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

func (r *restHandler) PublishObjectMetricByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.publishObjectMetric)
}

func (r *restHandler) publishObjectMetric(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseObjectMetricVersion(c)
	if !ok {
		return
	}
	if version == 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("version is required"))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, issues, err := r.oms.Publish(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	if len(issues) > 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusUnprocessableEntity, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails(issues))
		return
	}
	rest.ReplyOK(c, http.StatusOK, record)
}

func (r *restHandler) GetObjectMetricCapabilitiesByEx(c *gin.Context) {
	r.objectMetricExternal(c, func(c *gin.Context, _ hydra.Visitor) {
		rest.ReplyOK(c, http.StatusOK, r.oms.Capabilities())
	})
}

func (r *restHandler) DeprecateObjectMetricByEx(c *gin.Context) {
	r.objectMetricExternal(c, r.deprecateObjectMetric)
}

func (r *restHandler) deprecateObjectMetric(c *gin.Context, vis hydra.Visitor) {
	version, ok := parseObjectMetricVersion(c)
	if !ok {
		return
	}
	if version == 0 {
		rest.ReplyError(c, httperrors.NewHTTPError(c.Request.Context(), http.StatusBadRequest, berrors.BknBackend_ObjectMetric_InvalidDefinition).WithErrorDetails("version is required"))
		return
	}
	ctx, branch, ok := r.objectMetricWrite(c, vis)
	if !ok {
		return
	}
	record, err := r.oms.Deprecate(ctx, c.Param("kn_id"), branch, c.Param("metric_id"), version)
	if err != nil {
		replyObjectMetricError(c, err)
		return
	}
	rest.ReplyOK(c, http.StatusOK, record)
}
