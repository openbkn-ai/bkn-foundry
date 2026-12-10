// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package driveradapters provides HTTP handlers (primary adapters).
package driveradapters

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	libCommon "github.com/openbkn-ai/bkn-foundry/comm-go/common"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/middleware"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/operationaudit"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/auth"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/build_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/build_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog_health_check_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector_type"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/discover_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/discover_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/proxy_authorization"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource_data"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/semantic_understanding_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/version"
)

// RestHandler interface
type RestHandler interface {
	RegisterPublic(engine *gin.Engine)
	SetReady(ready bool)
}

type restHandler struct {
	appSetting         *common.AppSetting
	auditRecorder      operationAuditRecorder
	auditTelemetry     *operationaudit.PublishTelemetry
	proxyAuditRecorder proxyReadAuditRecorder
	as                 interfaces.AuthService
	bts                interfaces.BuildTaskService
	bss                interfaces.BuildScheduleService
	cs                 interfaces.CatalogService
	cts                interfaces.ConnectorTypeService
	ds                 interfaces.DatasetService
	dss                interfaces.DiscoverScheduleService
	dts                interfaces.DiscoverTaskService
	hcss               interfaces.CatalogHealthCheckScheduleService
	lim                interfaces.LocalIndexManager
	rds                interfaces.ResourceDataService
	rs                 interfaces.ResourceService
	pas                interfaces.ProxyAuthorizationService
	suts               interfaces.SemanticUnderstandingTaskService
	ums                interfaces.UserMgmtService
	ready              atomic.Bool
}

// NewRestHandler creates a new RestHandler.
func NewRestHandler(appSetting *common.AppSetting, auditRecorder operationAuditRecorder, auditTelemetry *operationaudit.PublishTelemetry) RestHandler {
	auditRecorder = normalizeOperationAuditRecorder(auditRecorder)
	as := auth.NewAuthService(appSetting)
	cs := catalog.NewCatalogService(appSetting)
	cts := connector_type.NewConnectorTypeService(appSetting)
	ds := dataset.NewDatasetService(appSetting)
	dts := discover_task.NewDiscoverTaskService(appSetting)
	dss := discover_schedule.NewDiscoverScheduleService(appSetting, dts)
	hcss := catalog_health_check_schedule.NewCatalogHealthCheckScheduleService(appSetting)
	lim := local_index.NewLocalIndexManager(appSetting)
	rds := resource_data.NewResourceDataService(appSetting)
	rs := resource.NewResourceService(appSetting, ds)
	pas := proxy_authorization.NewProxyAuthorizationService(appSetting, logics.PAA)
	bts := build_task.NewBuildTaskService(appSetting, rs)
	bss := build_schedule.NewBuildScheduleService(appSetting, bts, rs)
	suts := semantic_understanding_task.NewSemanticUnderstandingTaskService(appSetting)
	ums := user_mgmt.NewUserMgmtService(appSetting)

	handler := &restHandler{
		appSetting:     appSetting,
		auditRecorder:  auditRecorder,
		auditTelemetry: auditTelemetry,
		as:             as,
		bts:            bts,
		bss:            bss,
		cs:             cs,
		cts:            cts,
		ds:             ds,
		dss:            dss,
		dts:            dts,
		hcss:           hcss,
		lim:            lim,
		rds:            rds,
		rs:             rs,
		pas:            pas,
		suts:           suts,
		ums:            ums,
	}
	handler.SetReady(true)
	return handler
}

func normalizeOperationAuditRecorder(recorder operationAuditRecorder) operationAuditRecorder {
	if concrete, ok := recorder.(*operationaudit.KafkaRecorder); ok && concrete == nil {
		return nil
	}
	return recorder
}

// RegisterPublic registers public API routes.
func (r *restHandler) RegisterPublic(c *gin.Engine) {
	c.Use(r.AccessLog())
	c.Use(middleware.TracingMiddleware())
	c.Use(r.TraceContextMiddleware())
	c.Use(r.LanguageMiddleware())
	c.Use(r.OperationAudit())

	c.GET("/api/vega-backend/v1/health", r.HealthCheck)
	c.GET("/api/vega-backend/v1/readyz", r.ReadinessCheck)
	c.GET("/metrics", gin.WrapH(r.auditTelemetry))

	// External API (External
	apiV1 := c.Group("/api/vega-backend/v1")
	apiV1.Use(rest.PrivateNoCacheMiddleware(), r.stripProxyInternalHeaders())
	{
		// Catalog APIs - External
		catalogs := apiV1.Group("/catalogs")
		{
			catalogs.GET("", r.ListCatalogsByEx)
			catalogs.POST("", r.verifyJsonContentType(), r.CreateCatalogByEx)
			catalogs.PUT("/:id", r.verifyJsonContentType(), r.UpdateCatalogByEx)
			catalogs.GET("/:id", r.GetCatalogsByEx)
			catalogs.DELETE("/:id", r.DeleteCatalogByEx)
			catalogs.POST("/:id/enable", r.EnableCatalogByEx)
			catalogs.POST("/:id/disable", r.DisableCatalogByEx)

			catalogs.GET("/:id/health-status", r.GetCatalogHealthStatusByEx)
			catalogs.GET("/:id/health-check-schedule", r.GetCatalogHealthCheckScheduleByEx)
			catalogs.PUT("/:id/health-check-schedule", r.verifyJsonContentType(), r.UpdateCatalogHealthCheckScheduleByEx)
			catalogs.POST("/:id/test-connection", r.TestConnectionByEx)
			catalogs.POST("/:id/discover", r.DiscoverCatalogResourcesByEx)

			catalogs.GET("/stats/by-connector-type", r.ListCatalogConnectorTypeStatsByEx)
			catalogs.POST("/test-connection", r.verifyJsonContentType(), r.TestConnectionConfigByEx)
		}

		// Resource APIs - External
		resources := apiV1.Group("/resources")
		{
			resources.GET("", r.ListResourcesByEx)
			resources.POST("", r.verifyJsonContentType(), r.CreateResourceByEx)
			resources.GET("/:id", r.GetResourcesByEx) // The ID is the resource ID, and multiple resource ids are separated by commas
			resources.PUT("/:id", r.verifyJsonContentType(), r.UpdateResourceByEx)
			resources.DELETE("/:id", r.DeleteResourcesByEx) // The ID is the resource ID, and multiple resource ids are separated by commas
			resources.POST("/:id/enable", r.EnableResourceByEx)
			resources.POST("/:id/disable", r.DisableResourceByEx)
			resources.POST("/:id/discover", r.DiscoverResourceByEx)
			resources.POST("/query", r.verifyJsonContentType(), r.RawQueryByEx)
			resources.POST("/preview", r.verifyJsonContentType(), r.PreviewResourceByEx)

			resources.DELETE("/cursors/:cursor", r.CloseCursorByEx)

			resources.POST("/:id/data", r.verifyJsonContentType(), r.PostResourceDataByEx)
			resources.PUT("/:id/data/:docid", r.verifyJsonContentType(), r.PutResourceDataDocByEx)
			resources.PUT("/:id/data", r.verifyJsonContentType(), r.PutResourceDataByEx)
			resources.GET("/:id/data/:docid", r.GetResourceDataDocByEx)
			resources.DELETE("/:id/data/:docid", r.DeleteResourceDataByEx)
		}

		// DiscoverTask APIs - External
		discoverTasks := apiV1.Group("/discover-tasks")
		{
			discoverTasks.GET("", r.ListDiscoverTasksByEx)
			discoverTasks.GET("/:id", r.GetDiscoverTaskByEx)
			discoverTasks.DELETE("/:ids", r.DeleteDiscoverTasksByEx)
		}

		// DiscoverSchedule APIs - External
		discoverSchedules := apiV1.Group("/discover-schedules")
		{
			discoverSchedules.POST("", r.verifyJsonContentType(), r.CreateDiscoverScheduleByEx)
			discoverSchedules.GET("", r.ListDiscoverSchedulesByEx)
			discoverSchedules.GET("/:id", r.GetDiscoverScheduleByEx)
			discoverSchedules.PUT("/:id", r.verifyJsonContentType(), r.UpdateDiscoverScheduleByEx)
			discoverSchedules.DELETE("/:id", r.DeleteDiscoverScheduleByEx)
			discoverSchedules.POST("/:id/enable", r.EnableDiscoverScheduleByEx)
			discoverSchedules.POST("/:id/disable", r.DisableDiscoverScheduleByEx)
		}

		// 构建计划采用顶层资源，与探查计划保持一致。
		buildSchedules := apiV1.Group("/build-schedules")
		{
			buildSchedules.POST("", r.verifyJsonContentType(), r.CreateBuildScheduleByEx)
			buildSchedules.GET("", r.ListBuildSchedulesByEx)
			buildSchedules.GET("/:id", r.GetBuildScheduleByEx)
			buildSchedules.PUT("/:id", r.verifyJsonContentType(), r.UpdateBuildScheduleByEx)
			buildSchedules.DELETE("/:id", r.DeleteBuildScheduleByEx)
			buildSchedules.POST("/:id/enable", r.EnableBuildScheduleByEx)
			buildSchedules.POST("/:id/disable", r.DisableBuildScheduleByEx)
		}

		// BuildTask APIs - External
		buildTasks := apiV1.Group("/build-tasks")
		{
			buildTasks.POST("", r.verifyJsonContentType(), r.CreateBuildTaskByEx)
			buildTasks.GET("", r.ListBuildTasksByEx)
			buildTasks.GET("/:id", r.GetBuildTaskByEx)
			buildTasks.DELETE("/:ids", r.DeleteBuildTasksByEx)
			buildTasks.POST("/:id/start", r.StartBuildTaskByEx)
			buildTasks.POST("/:id/stop", r.StopBuildTaskByEx)
		}

		// SemanticUnderstandingTask APIs - External
		semanticUnderstandingTasks := apiV1.Group("/semantic-understanding-tasks")
		{
			semanticUnderstandingTasks.POST("", r.verifyJsonContentType(), r.CreateSemanticUnderstandingTaskByEx)
			semanticUnderstandingTasks.GET("", r.ListSemanticUnderstandingTasksByEx)
			semanticUnderstandingTasks.GET("/:id", r.GetSemanticUnderstandingTaskByEx)
			semanticUnderstandingTasks.POST("/:id/apply", r.verifyJsonContentType(), r.ApplySemanticUnderstandingTaskByEx)
			semanticUnderstandingTasks.DELETE("/:ids", r.DeleteSemanticUnderstandingTasksByEx)
		}

		// ConnectorType APIs - External
		connectorTypes := apiV1.Group("/connector-types")
		{
			connectorTypes.GET("", r.ListConnectorTypes)
			connectorTypes.POST("", r.verifyJsonContentType(), r.RegisterConnectorType)
			connectorTypes.GET("/:type", r.GetConnectorType)
			connectorTypes.PUT("/:type", r.verifyJsonContentType(), r.UpdateConnectorType)
			connectorTypes.DELETE("/:type", r.DeleteConnectorType)
			connectorTypes.POST("/:type/enable", r.EnableConnectorType)
			connectorTypes.POST("/:type/disable", r.DisableConnectorType)
		}

		apiV1.GET("/index-capabilities", r.GetIndexCapabilitiesByEx)
	}

	// Internal API
	apiInV1 := c.Group("/api/vega-backend/in/v1")
	apiInV1.Use(rest.PrivateNoCacheMiddleware())
	{
		proxyResources := apiInV1.Group("/proxy/resources")
		{
			proxyResources.GET("/:id", r.GetResourcesByProxy)
			proxyResources.GET("/:id/schema", r.GetResourceSchemaByProxy)
			proxyResources.POST("/:id/data", r.verifyJsonContentType(), r.PostResourceDataByProxy)
			proxyResources.PUT("/:id/data/:docid", r.verifyJsonContentType(), r.PutResourceDataDocByProxy)
			proxyResources.DELETE("/:id/data/:docid", r.DeleteResourceDataByProxy)
			proxyResources.DELETE("/cursors/:cursor", r.CloseCursorByProxy)
			proxyResources.POST("/query", r.verifyJsonContentType(), r.RawQueryByProxy)
		}

		// Catalog APIs - Internal
		catalogs := apiInV1.Group("/catalogs")
		catalogs.Use(r.rejectProxyHeaders)
		{
			catalogs.GET("", r.ListCatalogsByIn)
			catalogs.POST("", r.verifyJsonContentType(), r.CreateCatalogByIn)
			catalogs.PUT("/:id", r.verifyJsonContentType(), r.UpdateCatalogByIn)
			catalogs.GET("/:id", r.GetCatalogsByIn)
			catalogs.DELETE("/:id", r.DeleteCatalogByIn)
			catalogs.POST("/:id/enable", r.EnableCatalogByIn)
			catalogs.POST("/:id/disable", r.DisableCatalogByIn)

			catalogs.GET("/:id/health-status", r.GetCatalogHealthStatusByIn)
			catalogs.GET("/:id/health-check-schedule", r.GetCatalogHealthCheckScheduleByIn)
			catalogs.PUT("/:id/health-check-schedule", r.verifyJsonContentType(), r.UpdateCatalogHealthCheckScheduleByIn)
			catalogs.POST("/:id/test-connection", r.TestConnectionByIn)
			catalogs.POST("/:id/discover", r.DiscoverCatalogResourcesByIn)

			catalogs.GET("/stats/by-connector-type", r.ListCatalogConnectorTypeStatsByIn)
			catalogs.POST("/test-connection", r.verifyJsonContentType(), r.TestConnectionConfigByIn)
		}

		// Resource APIs - Internal
		resources := apiInV1.Group("/resources")
		resources.Use(r.rejectProxyHeaders)
		{
			resources.GET("", r.ListResourcesByIn)
			resources.POST("", r.verifyJsonContentType(), r.CreateResourceByIn)
			resources.GET("/:id/schema", r.GetResourceSchemaByIn)
			resources.GET("/:id", r.GetResourcesByIn) // The ID is the resource ID, and multiple resource ids are separated by commas
			resources.PUT("/:id", r.verifyJsonContentType(), r.UpdateResourceByIn)
			resources.DELETE("/:id", r.DeleteResourcesByIn) // The ID is the resource ID, and multiple resource ids are separated by commas
			resources.POST("/:id/enable", r.EnableResourceByIn)
			resources.POST("/:id/disable", r.DisableResourceByIn)
			resources.POST("/:id/discover", r.DiscoverResourceByIn)
			resources.POST("/query", r.verifyJsonContentType(), r.RawQueryByIn)
			resources.POST("/preview", r.verifyJsonContentType(), r.PreviewResourceByIn)

			resources.DELETE("/cursors/:cursor", r.CloseCursorByIn)

			resources.POST("/:id/data", r.verifyJsonContentType(), r.PostResourceDataByIn)
			resources.PUT("/:id/data/:docid", r.verifyJsonContentType(), r.PutResourceDataDocByIn)
			resources.PUT("/:id/data", r.verifyJsonContentType(), r.PutResourceDataByIn)
			resources.GET("/:id/data/:docid", r.GetResourceDataDocByIn)
			resources.DELETE("/:id/data/:docid", r.DeleteResourceDataByIn)
		}

		// DiscoverTask APIs - Internal
		discoverTasks := apiInV1.Group("/discover-tasks")
		{
			discoverTasks.GET("", r.ListDiscoverTasksByIn)
			discoverTasks.GET("/:id", r.GetDiscoverTaskByIn)
			discoverTasks.DELETE("/:ids", r.DeleteDiscoverTasksByIn)
		}

		// DiscoverSchedule APIs - Internal
		discoverSchedules := apiInV1.Group("/discover-schedules")
		{
			discoverSchedules.POST("", r.verifyJsonContentType(), r.CreateDiscoverScheduleByIn)
			discoverSchedules.GET("", r.ListDiscoverSchedulesByIn)
			discoverSchedules.GET("/:id", r.GetDiscoverScheduleByIn)
			discoverSchedules.PUT("/:id", r.verifyJsonContentType(), r.UpdateDiscoverScheduleByIn)
			discoverSchedules.DELETE("/:id", r.DeleteDiscoverScheduleByIn)
			discoverSchedules.POST("/:id/enable", r.EnableDiscoverScheduleByIn)
			discoverSchedules.POST("/:id/disable", r.DisableDiscoverScheduleByIn)
		}

		// 构建计划采用顶层资源，与探查计划保持一致。
		buildSchedules := apiInV1.Group("/build-schedules")
		{
			buildSchedules.POST("", r.verifyJsonContentType(), r.CreateBuildScheduleByIn)
			buildSchedules.GET("", r.ListBuildSchedulesByIn)
			buildSchedules.GET("/:id", r.GetBuildScheduleByIn)
			buildSchedules.PUT("/:id", r.verifyJsonContentType(), r.UpdateBuildScheduleByIn)
			buildSchedules.DELETE("/:id", r.DeleteBuildScheduleByIn)
			buildSchedules.POST("/:id/enable", r.EnableBuildScheduleByIn)
			buildSchedules.POST("/:id/disable", r.DisableBuildScheduleByIn)
		}

		// BuildTask APIs - Internal
		buildTasks := apiInV1.Group("/build-tasks")
		{
			buildTasks.POST("", r.verifyJsonContentType(), r.CreateBuildTaskByIn)
			buildTasks.GET("", r.ListBuildTasksByIn)
			buildTasks.GET("/:id", r.GetBuildTaskByIn)
			buildTasks.DELETE("/:ids", r.DeleteBuildTasksByIn)
			buildTasks.POST("/:id/start", r.StartBuildTaskByIn)
			buildTasks.POST("/:id/stop", r.StopBuildTaskByIn)
		}

		// SemanticUnderstandingTask APIs - Internal
		semanticUnderstandingTasks := apiInV1.Group("/semantic-understanding-tasks")
		{
			semanticUnderstandingTasks.POST("", r.verifyJsonContentType(), r.CreateSemanticUnderstandingTaskByIn)
			semanticUnderstandingTasks.GET("", r.ListSemanticUnderstandingTasksByIn)
			semanticUnderstandingTasks.GET("/:id", r.GetSemanticUnderstandingTaskByIn)
			semanticUnderstandingTasks.POST("/:id/apply", r.verifyJsonContentType(), r.ApplySemanticUnderstandingTaskByIn)
			semanticUnderstandingTasks.DELETE("/:ids", r.DeleteSemanticUnderstandingTasksByIn)
		}

		apiInV1.GET("/authorization-resources", r.ListAuthorizationResourcesByIn)
	}

	logger.Info("RestHandler RegisterPublic")
}

// SetReady changes readiness without affecting liveness. The main process sets
// it to false before it begins draining a terminating Pod.
func (r *restHandler) SetReady(ready bool) {
	r.ready.Store(ready)
}

// HealthCheck Health checkup
func (r *restHandler) HealthCheck(c *gin.Context) {
	// Return service information
	rest.ReplyOK(c, http.StatusOK, gin.H{
		"ServerName":    version.ServerName,
		"ServerVersion": version.ServerVersion,
		"Language":      version.LanguageGo,
		"GoVersion":     version.GoVersion,
		"GoArch":        version.GoArch,
	})
}

// ReadinessCheck prevents new traffic from reaching a draining process.
func (r *restHandler) ReadinessCheck(c *gin.Context) {
	if !r.ready.Load() {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	c.Status(http.StatusOK)
}

// verifyJsonContentType middleware
func (r *restHandler) verifyJsonContentType() gin.HandlerFunc {
	return func(c *gin.Context) {
		//Intercept the request and determine whether the ContentType is XXX
		if c.ContentType() != interfaces.CONTENT_TYPE_JSON {
			httpErr := httperrors.NewHTTPError(c, http.StatusNotAcceptable, verrors.VegaBackend_InvalidRequestHeader_ContentType).
				WithErrorDetails(fmt.Sprintf("Content-Type header [%s] is not supported, expected is [application/json].", c.ContentType()))
			rest.ReplyError(c, httpErr)

			c.Abort()
			return
		}

		//Perform subsequent operations
		c.Next()
	}
}

// LanguageMiddleware resolves Accept-Language once and stores it in request context.
// Register this after TracingMiddleware so that the language context wraps the trace context.
func (r *restHandler) LanguageMiddleware() gin.HandlerFunc {
	return rest.LanguageMiddleware()
}

// TraceContextMiddleware parses OpenBKN phase-one trace context into request context.
func (r *restHandler) TraceContextMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := common.SetTraceContextToCtx(c.Request.Context(), common.TraceContextFromHeaders(c.GetHeader))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// Gin middleware for access logging.
func (r *restHandler) AccessLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		beginTime := time.Now()
		c.Next()
		endTime := time.Now()
		durTime := endTime.Sub(beginTime).Seconds()

		logger.Debugf("access log: url: %s, method: %s, begin_time: %s, end_time: %s, subTime: %f",
			c.Request.URL.Path,
			c.Request.Method,
			beginTime.Format(libCommon.RFC3339Milli),
			endTime.Format(libCommon.RFC3339Milli),
			durTime,
		)
	}
}

// Verify oauth
func (r *restHandler) verifyOAuth(ctx context.Context, c *gin.Context) (hydra.Visitor, error) {
	visitor, err := r.as.VerifyToken(ctx, c)
	if err != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusUnauthorized, httperrors.PublicError_Unauthorized).
			WithErrorDetails(err.Error())
		rest.ReplyError(c, httpErr)
		return visitor, err
	}
	c.Set(operationAuditVisitorKey, visitor)

	return visitor, nil
}

// HTTPErrorOrInternal 保留 Service 返回的 HTTP 错误；其他错误转换为调用方指定的内部错误码。
func httpErrorOrInternal(ctx context.Context, err error, internalErrorCode string) *httperrors.HTTPError {
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		return httpErr
	}

	logger.Errorf("request failed with internal diagnostic: %v", err)
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, internalErrorCode)
}
