// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0. See the LICENSE file in the
// project root for details.

package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

type probeRouter struct{}

func (probeRouter) RegisterRouter(group *gin.RouterGroup) {
	group.GET("/probe", func(c *gin.Context) { c.Status(http.StatusNoContent) })
}

func TestPlatformEngineRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{
		httpHealthHandler:  probeRouter{},
		restPublicHandler:  probeRouter{},
		restPrivateHandler: probeRouter{},
	}
	for path, want := range map[string]int{
		"/api/agent-retrieval/in/v1/probe": http.StatusNoContent,
		"/api/agent-retrieval/v1/probe":    http.StatusNoContent,
	} {
		response := httptest.NewRecorder()
		server.platformEngine().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Fatalf("%s: status = %d, want %d", path, response.Code, want)
		}
	}
}

func TestSchemaRoutesBelongToPlatformGateway(t *testing.T) {
	server := &Server{
		httpHealthHandler: probeRouter{}, restPublicHandler: probeRouter{},
		restPrivateHandler: probeRouter{},
	}
	for _, tc := range []struct {
		router *gin.Engine
		path   string
		status int
	}{
		{server.platformEngine(), "/api/bkn-backend/in/v1/probe", 404},
		{server.platformEngine(), "/api/bkn-backend/v1/probe", 404},
	} {
		out := httptest.NewRecorder()
		tc.router.ServeHTTP(out, httptest.NewRequest("GET", tc.path, nil))
		if out.Code != tc.status {
			t.Fatalf("%s: got %d, want %d", tc.path, out.Code, tc.status)
		}
	}
}
