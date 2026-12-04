// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package restroute

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

func newRouter(surface Surface) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(Gate(surface, "/api/v1"))
	Install(engine.Group("/api/v1"), surface)
	return engine
}

func serve(engine *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(method, path, http.NoBody))
	return w
}

func register(edition licverify.Edition) {
	Register(Route{
		Surface: Public, Method: http.MethodPost, Path: "/kn/example_tool",
		Capability: "example", MinEdition: edition,
		Handler: func(c *gin.Context) { c.String(http.StatusOK, "served") },
	})
}

// A community binary registers nothing, so the path is plain not-found.
func TestNoRoutesRegisteredLooksLikeAMissingPath(t *testing.T) {
	ResetForTest()
	w := serve(newRouter(Public), http.MethodPost, "/api/v1/kn/example_tool")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

// An unlicensed registered route answers byte for byte what an unregistered path does.
func TestUnlicensedRouteAnswersLikeAnUnregisteredPath(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(ResetForTest)
	ResetForTest()
	register(licverify.EditionProfessional)

	missing := serve(newRouter(Public), http.MethodPost, "/api/v1/kn/never_registered")
	gated := serve(newRouter(Public), http.MethodPost, "/api/v1/kn/example_tool")
	if gated.Code != missing.Code || gated.Body.String() != missing.Body.String() {
		t.Fatalf("gated = %d %q, missing = %d %q", gated.Code, gated.Body, missing.Code, missing.Body)
	}
}

func TestLicensedRouteIsServed(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(ResetForTest)
	ResetForTest()
	register(licverify.EditionProfessional)

	w := serve(newRouter(Public), http.MethodPost, "/api/v1/kn/example_tool")
	if w.Code != http.StatusOK || w.Body.String() != "served" {
		t.Fatalf("status = %d body = %q", w.Code, w.Body)
	}
	if got := For(Private); len(got) != 0 {
		t.Fatalf("private surface holds %d routes, want 0", len(got))
	}
}
