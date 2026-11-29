// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0. See the LICENSE file in the
// project root for details.

package app

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/listener"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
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

// editionRouter mounts the surface's edition routes behind the gate, as the
// core's REST handlers do.
type editionRouter struct{ surface restroute.Surface }

func (r editionRouter) RegisterRouter(group *gin.RouterGroup) {
	group.Use(restroute.Gate(r.surface, group.BasePath()))
	restroute.Install(group, r.surface)
}

// The main listener serves an unlicensed edition route, trailing slash
// included, like a path that was never mounted, and keeps gin's redirect for
// the licensed one.
func TestPlatformHandlerHidesUnlicensedEditionRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(restroute.ResetForTest)
	restroute.ResetForTest()
	restroute.Register(restroute.Route{
		Surface: restroute.Public, Method: http.MethodPost, Path: "/kn/paid_tool",
		Capability: "paid", MinEdition: licverify.EditionProfessional,
		Handler: func(c *gin.Context) { c.Status(http.StatusNoContent) },
	})
	server := &Server{
		httpHealthHandler:  probeRouter{},
		restPublicHandler:  editionRouter{restroute.Public},
		restPrivateHandler: editionRouter{restroute.Private},
	}
	handler := server.platformHandler()
	post := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		return w
	}
	for _, tc := range []struct {
		edition licverify.Edition
		path    string
		status  int
	}{
		{licverify.EditionCommunity, "/api/agent-retrieval/v1/kn/paid_tool", http.StatusNotFound},
		{licverify.EditionCommunity, "/api/agent-retrieval/v1/kn/paid_tool/", http.StatusNotFound},
		{licverify.EditionProfessional, "/api/agent-retrieval/v1/kn/paid_tool", http.StatusNoContent},
		{licverify.EditionProfessional, "/api/agent-retrieval/v1/kn/paid_tool/", http.StatusTemporaryRedirect},
	} {
		entitlement.SetGateForTest(entitlement.FixedGate(tc.edition))
		w := post(tc.path)
		if w.Code != tc.status {
			t.Errorf("%s %s: status = %d, want %d", tc.edition, tc.path, w.Code, tc.status)
		}
		if tc.status == http.StatusNotFound && w.Body.String() != "404 page not found" {
			t.Errorf("%s %s: body = %q, want gin's 404", tc.edition, tc.path, w.Body)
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

func fakeListener(name string) listener.Spec {
	return listener.Spec{
		Capability: "probe", MinEdition: licverify.EditionCommunity, Name: name,
		Handler: func(interfaces.Logger) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("/only", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			return mux
		},
	}
}

func TestNoExtraListenerWithoutRegistration(t *testing.T) {
	plan, err := planExtraListeners(nil, map[string]config.ExtraListenerConfig{"sandbox": {Port: 30780}}, 30779)
	if err != nil || len(plan) != 0 {
		t.Fatalf("a Community binary registers nothing and opens nothing: %v %v", plan, err)
	}
}

func TestExtraListenerNeedsAPort(t *testing.T) {
	spec := fakeListener("sandbox")
	for name, cfg := range map[string]map[string]config.ExtraListenerConfig{
		"unset":      nil,
		"zero":       {"sandbox": {Port: 0}},
		"other name": {"other": {Port: 30780}},
	} {
		plan, err := planExtraListeners([]listener.Spec{spec}, cfg, 30779)
		if err != nil || len(plan) != 0 {
			t.Fatalf("%s: listener without a port was planned: %v %v", name, plan, err)
		}
	}
	plan, err := planExtraListeners([]listener.Spec{spec}, map[string]config.ExtraListenerConfig{"sandbox": {Port: 30780}}, 30779)
	if err != nil || len(plan) != 1 || plan[0].port != 30780 {
		t.Fatalf("registered listener with a port: %v %v", plan, err)
	}
}

func TestExtraListenerPortMisconfiguration(t *testing.T) {
	specs := []listener.Spec{fakeListener("a"), fakeListener("b")}
	for name, cfg := range map[string]map[string]config.ExtraListenerConfig{
		"main port":    {"a": {Port: 30779}},
		"out of range": {"a": {Port: 70000}},
		"negative":     {"a": {Port: -1}},
		"duplicate":    {"a": {Port: 4000}, "b": {Port: 4000}},
	} {
		if _, err := planExtraListeners(specs, cfg, 30779); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func get(t *testing.T, url string) int {
	t.Helper()
	var last error
	for i := 0; i < 50; i++ {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			return resp.StatusCode
		}
		last = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("GET %s: %v", url, last)
	return 0
}

// The extra listener serves only what its own handler registered, on its own
// port; the main router's routes (including /in) are 404 there, and it stops
// with the server.
func TestExtraListenerIsIsolatedFromThePlatformRouter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	mainPort, extraPort := freePort(t), freePort(t)
	cfg := &config.Config{Logger: logger.DefaultLogger()}
	cfg.Project.Host, cfg.Project.Port = "127.0.0.1", mainPort
	plan, err := planExtraListeners([]listener.Spec{fakeListener("x")},
		map[string]config.ExtraListenerConfig{"x": {Port: extraPort}}, mainPort)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		config: cfg, httpHealthHandler: probeRouter{}, restPublicHandler: probeRouter{},
		restPrivateHandler: probeRouter{}, extras: plan,
	}
	s.Start()
	defer s.shutdown(time.Second)

	base := fmt.Sprintf("http://127.0.0.1:%d", mainPort)
	extra := fmt.Sprintf("http://127.0.0.1:%d", extraPort)
	if got := get(t, base+"/api/agent-retrieval/in/v1/probe"); got != http.StatusNoContent {
		t.Fatalf("main port /in: %d", got)
	}
	if got := get(t, extra+"/only"); got != http.StatusNoContent {
		t.Fatalf("extra port registered route: %d", got)
	}
	for _, path := range []string{"/api/agent-retrieval/in/v1/probe", "/api/agent-retrieval/v1/probe", "/health/ready"} {
		if got := get(t, extra+path); got != http.StatusNotFound {
			t.Fatalf("extra port %s: %d, want 404", path, got)
		}
	}
	s.shutdown(time.Second)
	if _, err := http.Get(extra + "/only"); err == nil {
		t.Fatal("extra listener still serving after shutdown")
	}
}

// A listener the licence does not cover answers 404 on every path.
func TestExtraListenerFollowsTheLicence(t *testing.T) {
	spec := fakeListener("x")
	spec.MinEdition = licverify.EditionProfessional
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	h := spec.Serve(logger.DefaultLogger())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/only", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unlicensed: %d", rec.Code)
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/only", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("licensed: %d", rec.Code)
	}
}
