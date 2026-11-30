// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"github.com/openbkn-ai/licverify"
)

// coreRoutes stands in for the core REST handler: engine middleware, then one
// core route behind the same no-cache group middleware the core uses.
type coreRoutes struct{}

func (coreRoutes) RegisterPublic(engine *gin.Engine) {
	engine.Use(func(c *gin.Context) { c.Header("X-Core", "1"); c.Next() })
	api := engine.Group("/api/bkn-backend/v1")
	api.Use(rest.PrivateNoCacheMiddleware())
	api.POST("/knowledge-networks/:kn_id/core", func(c *gin.Context) { c.String(http.StatusOK, "core") })
}

// paidRoutes installs a route the way the paid extensions do: no-cache, then a
// licence gate that answers like an unmounted route.
func paidRoutes(engine *gin.Engine) {
	api := engine.Group("/api/bkn-backend/v1")
	api.Use(rest.PrivateNoCacheMiddleware(), func(c *gin.Context) {
		if !entitlement.AtLeast(licverify.EditionProfessional) {
			c.Writer.Header().Del("Cache-Control")
			c.Abort()
			c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
			return
		}
		c.Next()
	})
	api.POST("/knowledge-networks/:kn_id/paid", func(c *gin.Context) { c.String(http.StatusOK, "paid") })
}

func routeTestApplication() *Application {
	gin.SetMode(gin.TestMode)
	return &Application{restHandler: coreRoutes{}, routeExtensions: make(map[string]routeExtension)}
}

// communityServer serves what a binary without the paid extension serves.
func communityServer(t *testing.T) *httptest.Server {
	t.Helper()
	application := routeTestApplication()
	srv := httptest.NewServer(application.newHandler(application.freezeRouteExtensions()))
	t.Cleanup(srv.Close)
	return srv
}

func licensedServer(t *testing.T) *httptest.Server {
	t.Helper()
	application := routeTestApplication()
	if err := application.RegisterLicensedRoutes("paid", licverify.EditionProfessional, paidRoutes); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(application.newHandler(application.freezeRouteExtensions()))
	t.Cleanup(srv.Close)
	return srv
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

// Without a licence, every variant of a licensed route answers byte for byte
// what a binary without the route answers, including the trailing-slash
// variant gin would otherwise redirect; core routes keep their own behaviour.
func TestUnlicensedRoutesAnswerLikeACommunityBinary(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	community, gated := communityServer(t), licensedServer(t)

	for _, path := range []string{
		"/api/bkn-backend/v1/knowledge-networks/kn/paid",
		"/api/bkn-backend/v1/knowledge-networks/kn/paid/",
		"/api/bkn-backend/v1/knowledge-networks/kn/core",
		"/api/bkn-backend/v1/knowledge-networks/kn/core/",
	} {
		want, got := fetch(t, community, path), fetch(t, gated, path)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s differs from a community binary:\n got  %+v\n want %+v", path, got, want)
		}
	}
	if got := fetch(t, community, "/api/bkn-backend/v1/knowledge-networks/kn/paid/"); got.status != http.StatusNotFound {
		t.Fatalf("community trailing slash: %d, want 404", got.status)
	}
	if got := fetch(t, gated, "/api/bkn-backend/v1/knowledge-networks/kn/core/"); got.status != http.StatusTemporaryRedirect {
		t.Fatalf("core trailing slash: %d, want gin's 307", got.status)
	}
}

// With the licence, the route is served and its trailing-slash variant keeps
// gin's redirect; the licence is read per request.
func TestLicensedRoutesFollowTheLicencePerRequest(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	srv := licensedServer(t)

	for _, edition := range []licverify.Edition{
		licverify.EditionCommunity, licverify.EditionProfessional, licverify.EditionEnterprise, licverify.EditionCommunity,
	} {
		entitlement.SetGateForTest(entitlement.FixedGate(edition))
		exact := fetch(t, srv, "/api/bkn-backend/v1/knowledge-networks/kn/paid")
		slash := fetch(t, srv, "/api/bkn-backend/v1/knowledge-networks/kn/paid/")
		if !edition.AtLeast(licverify.EditionProfessional) {
			if exact.status != http.StatusNotFound || slash.status != http.StatusNotFound {
				t.Errorf("%s: exact %d, slash %d, want 404 and 404", edition, exact.status, slash.status)
			}
			continue
		}
		if exact.status != http.StatusOK || exact.body != "paid" {
			t.Errorf("%s: exact %+v, want the route served", edition, exact)
		}
		if slash.status != http.StatusTemporaryRedirect || slash.header.Get("Location") != "/api/bkn-backend/v1/knowledge-networks/kn/paid" {
			t.Errorf("%s: slash %+v, want gin's 307 to the route", edition, slash)
		}
	}
}

// A binary without licensed routes keeps the single engine it always had.
func TestHandlerWithoutLicensedRoutesIsTheEngine(t *testing.T) {
	application := routeTestApplication()
	if err := application.RegisterRoutes("open", func(*gin.Engine) {}); err != nil {
		t.Fatal(err)
	}
	if _, ok := application.newHandler(application.freezeRouteExtensions()).(*gin.Engine); !ok {
		t.Fatal("a binary without licensed routes no longer serves its engine directly")
	}
}

func TestRegisterLicensedRoutesNeedsALicensedTier(t *testing.T) {
	application := routeTestApplication()
	for _, edition := range []licverify.Edition{"", licverify.EditionCommunity, "unknown"} {
		if err := application.RegisterLicensedRoutes("paid", edition, paidRoutes); err == nil {
			t.Errorf("RegisterLicensedRoutes accepted tier %q", edition)
		}
	}
	if err := application.RegisterLicensedRoutes("paid", licverify.EditionProfessional, paidRoutes); err != nil {
		t.Fatal(err)
	}
	if err := application.RegisterRoutes("paid", func(*gin.Engine) {}); err == nil {
		t.Fatal("a licensed and an open extension share a name")
	}
}
