// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func setGinMode() func() {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	return func() {
		gin.SetMode(oldMode)
	}
}

func MockNewRestHandler(
	appSetting *common.AppSetting,
	as interfaces.AuthService,
	cs interfaces.CatalogService,
	rs interfaces.ResourceService,
	bts interfaces.BuildTaskService,
	ds interfaces.DatasetService,
	cts interfaces.ConnectorTypeService,
	dts interfaces.DiscoverTaskService,
	dss interfaces.DiscoverScheduleService,
	rds interfaces.ResourceDataService,
) *restHandler {
	return &restHandler{
		appSetting: appSetting,
		as:         as,
		cs:         cs,
		rs:         rs,
		bts:        bts,
		ds:         ds,
		cts:        cts,
		dts:        dts,
		dss:        dss,
		rds:        rds,
	}
}

func Test_RestHandler_HealthCheck(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	t.Run("returns server metadata", func(t *testing.T) {
		engine := gin.New()
		handler := &restHandler{}
		for _, path := range []string{"/api/vega-backend/v1/health"} {
			t.Run(path, func(t *testing.T) {
				engine.GET(path, handler.HealthCheck)
				req := httptest.NewRequest(http.MethodGet, path, nil)
				w := httptest.NewRecorder()

				engine.ServeHTTP(w, req)

				require.Equal(t, http.StatusOK, w.Result().StatusCode)
				assert.Contains(t, w.Body.String(), "ServerName")
				assert.Contains(t, w.Body.String(), "ServerVersion")
			})
		}
	})
}

func Test_RestHandler_RegisterPublicHealthRoutes(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	engine := gin.New()
	(&restHandler{}).RegisterPublic(engine)

	routes := make(map[string]bool)
	for _, route := range engine.Routes() {
		if route.Method == http.MethodGet {
			routes[route.Path] = true
		}
	}
	assert.True(t, routes["/metrics"], "Audit producer counters must be scrapeable")
	assert.False(t, routes["/api/vega-backend/v1/operation-audits"], "legacy local Audit query must retire with Kafka producer")
	assert.False(t, routes["/api/vega-backend/v1/operation-audits/:event_id"], "legacy local Audit detail must retire with Kafka producer")

	assert.True(t, routes["/api/vega-backend/v1/health"])
	assert.True(t, routes["/api/vega-backend/v1/readyz"])
	assert.False(t, routes["/health"])
	assert.False(t, routes["/readyz"])
}

func Test_RestHandler_ReadinessCheck(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	engine := gin.New()
	handler := &restHandler{}
	engine.GET("/api/vega-backend/v1/readyz", handler.ReadinessCheck)

	handler.SetReady(true)
	request := httptest.NewRequest(http.MethodGet, "/api/vega-backend/v1/readyz", nil)
	readyResponse := httptest.NewRecorder()
	engine.ServeHTTP(readyResponse, request)
	require.Equal(t, http.StatusOK, readyResponse.Code)

	handler.SetReady(false)
	drainingResponse := httptest.NewRecorder()
	engine.ServeHTTP(drainingResponse, request)
	require.Equal(t, http.StatusServiceUnavailable, drainingResponse.Code)
}

func Test_RestHandler_VerifyJsonContentType(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	t.Run("allows json content type", func(t *testing.T) {
		engine := gin.New()
		handler := &restHandler{}
		engine.POST("/json", handler.verifyJsonContentType(), func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		})

		req := httptest.NewRequest(http.MethodPost, "/json", nil)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
	})

	t.Run("rejects non json content type", func(t *testing.T) {
		engine := gin.New()
		handler := &restHandler{}
		engine.POST("/json", handler.verifyJsonContentType(), func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		})

		req := httptest.NewRequest(http.MethodPost, "/json", nil)
		req.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, req)

		require.Equal(t, http.StatusNotAcceptable, w.Result().StatusCode)
		assert.Contains(t, w.Body.String(), "VegaBackend.InvalidRequestHeader.ContentType")
	})
}

func Test_RestHandler_TraceContextMiddleware(t *testing.T) {
	restoreGinMode := setGinMode()
	defer restoreGinMode()

	engine := gin.New()
	handler := &restHandler{}
	engine.Use(handler.TraceContextMiddleware())
	engine.GET("/trace", func(c *gin.Context) {
		traceCtx, ok := common.GetTraceContextFromCtx(c.Request.Context())
		require.True(t, ok)
		assert.Equal(t, "req_01JZVALIDREQUESTID000000024", traceCtx.RequestID)
		assert.Equal(t, map[string]string{
			"bkn.account.type": "service",
			"bkn.runtime.env":  "test",
		}, traceCtx.Baggage)
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/trace", nil)
	req.Header.Set(common.HeaderBKNRequestID, "req_01JZVALIDREQUESTID000000024")
	req.Header.Set(common.HeaderBaggage, "bkn.account.type=service,bkn.account.id=user-1,bkn.runtime.env=test,prompt=raw")
	w := httptest.NewRecorder()

	engine.ServeHTTP(w, req)

	require.Equal(t, http.StatusNoContent, w.Result().StatusCode)
}

func TestHTTPErrorOrInternal(t *testing.T) {
	ctx := t.Context()
	public := httperrors.NewHTTPError(ctx, http.StatusBadRequest, httperrors.PublicError_BadRequest).WithErrorDetails("approved validation detail")
	if got := httpErrorOrInternal(ctx, fmt.Errorf("wrapped: %w", public), verrors.VegaBackend_Resource_InternalError); got != public {
		t.Fatal("wrapped public error was replaced")
	}
	internal := httpErrorOrInternal(ctx, errors.New("private connection details"), verrors.VegaBackend_Resource_InternalError)
	if internal.HTTPCode != 500 || internal.ErrorCode != verrors.VegaBackend_Resource_InternalError || internal.ErrorDetails != "" {
		t.Fatalf("unsafe internal response: %#v", internal.BaseError)
	}

	proxyCtx := interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{ID: "proxy", Type: interfaces.ProxyAccountTypeApp})
	permissionErr := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, verrors.VegaBackend_InternalError_FilterResourcesFailed)
	assert.Same(t, permissionErr, httpErrorOrInternal(proxyCtx, permissionErr, verrors.VegaBackend_Resource_InternalError))
}
