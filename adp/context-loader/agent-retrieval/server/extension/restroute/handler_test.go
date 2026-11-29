// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package restroute

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

// buildRouter builds a router the way the core's REST handlers do: a core route
// of its own, the gate, then the installed routes.
func buildRouter() http.Handler {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	group := engine.Group("/api/v1")
	group.Use(Gate(Public, group.BasePath()))
	group.POST("/kn/core_tool", func(c *gin.Context) { c.String(http.StatusOK, "core") })
	Install(group, Public)
	return engine
}

type wireReply struct {
	status int
	header http.Header
	body   string
}

// fetch posts over a real connection and does not follow redirects, so a
// redirect is observed as such.
func fetch(t *testing.T, srv *httptest.Server, path string) wireReply {
	t.Helper()
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Post(srv.URL+path, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	header := resp.Header.Clone()
	header.Del("Date")
	return wireReply{status: resp.StatusCode, header: header, body: string(body)}
}

func registerRoute(path string, edition licverify.Edition) {
	Register(Route{
		Surface: Public, Method: http.MethodPost, Path: path,
		Capability: "example-" + string(edition), MinEdition: edition,
		Handler: func(c *gin.Context) { c.String(http.StatusOK, "served "+path) },
	})
}

// With nothing registered, Handler is the router itself: a community binary
// routes exactly as before.
func TestHandlerWithNothingRegisteredIsTheRouter(t *testing.T) {
	ResetForTest()
	router := buildRouter()
	if got := Handler(func() http.Handler { return router }); got != router {
		t.Fatalf("Handler wrapped a router that has no edition route")
	}
}

// An unlicensed route answers, over the wire, exactly what a router without it
// answers, on the exact path and on the trailing-slash variant gin would
// otherwise redirect; core routes keep their own behaviour.
func TestHandlerServesUnlicensedRequestsLikeAnUnmountedRouter(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(ResetForTest)
	ResetForTest()
	reference := httptest.NewServer(buildRouter())
	t.Cleanup(reference.Close)

	registerRoute("/kn/example_tool", licverify.EditionProfessional)
	gated := httptest.NewServer(Handler(buildRouter))
	t.Cleanup(gated.Close)

	for _, path := range []string{
		"/api/v1/kn/example_tool", "/api/v1/kn/example_tool/",
		"/api/v1/kn/core_tool", "/api/v1/kn/core_tool/",
	} {
		want, got := fetch(t, reference, path), fetch(t, gated, path)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s differs from a router without the route:\n got  %+v\n want %+v", path, got, want)
		}
	}
	if want := fetch(t, reference, "/api/v1/kn/example_tool/"); want.status != http.StatusNotFound {
		t.Fatalf("reference trailing slash: %d, want 404", want.status)
	}
	if core := fetch(t, gated, "/api/v1/kn/core_tool/"); core.status != http.StatusTemporaryRedirect {
		t.Fatalf("core route trailing slash: %d, want gin's 307", core.status)
	}
}

// Without Handler the gate alone leaks the route through gin's trailing-slash
// redirect; this is the behaviour Handler exists to remove.
func TestGateAloneRedirectsTheTrailingSlashOfAnUnlicensedRoute(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(ResetForTest)
	ResetForTest()
	registerRoute("/kn/example_tool", licverify.EditionProfessional)
	srv := httptest.NewServer(buildRouter())
	t.Cleanup(srv.Close)
	if got := fetch(t, srv, "/api/v1/kn/example_tool/"); got.status != http.StatusTemporaryRedirect {
		t.Fatalf("gate-only router: %d, want 307 (the leak Handler hides)", got.status)
	}
}

// A licensed route is served, and its trailing-slash variant keeps gin's 307.
func TestHandlerKeepsTheLicensedRouter(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(ResetForTest)
	ResetForTest()
	registerRoute("/kn/example_tool", licverify.EditionProfessional)
	srv := httptest.NewServer(Handler(buildRouter))
	t.Cleanup(srv.Close)

	if got := fetch(t, srv, "/api/v1/kn/example_tool"); got.status != http.StatusOK || got.body != "served /kn/example_tool" {
		t.Fatalf("licensed route: %+v", got)
	}
	got := fetch(t, srv, "/api/v1/kn/example_tool/")
	if got.status != http.StatusTemporaryRedirect || got.header.Get("Location") != "/api/v1/kn/example_tool" {
		t.Fatalf("licensed trailing slash: %+v, want 307 to the route", got)
	}
}

// The licence is read per request, and each level gets the routes it covers.
func TestHandlerFollowsTheLicencePerRequestAndLevel(t *testing.T) {
	t.Cleanup(ResetForTest)
	ResetForTest()
	registerRoute("/kn/pro_tool", licverify.EditionProfessional)
	registerRoute("/kn/ent_tool", licverify.EditionEnterprise)
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	srv := httptest.NewServer(Handler(buildRouter))
	t.Cleanup(srv.Close)

	cases := []struct {
		edition       licverify.Edition
		pro, proSlash int
		ent, entSlash int
	}{
		{licverify.EditionCommunity, 404, 404, 404, 404},
		{licverify.EditionProfessional, 200, 307, 404, 404},
		{licverify.EditionEnterprise, 200, 307, 200, 307},
		{licverify.EditionCommunity, 404, 404, 404, 404},
	}
	for _, tc := range cases {
		entitlement.SetGateForTest(entitlement.FixedGate(tc.edition))
		got := []int{
			fetch(t, srv, "/api/v1/kn/pro_tool").status, fetch(t, srv, "/api/v1/kn/pro_tool/").status,
			fetch(t, srv, "/api/v1/kn/ent_tool").status, fetch(t, srv, "/api/v1/kn/ent_tool/").status,
		}
		if want := []int{tc.pro, tc.proSlash, tc.ent, tc.entSlash}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", tc.edition, got, want)
		}
	}
}
