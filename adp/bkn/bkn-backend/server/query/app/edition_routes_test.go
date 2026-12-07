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
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/driveradapters"
	mock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

const metricTrial = "/api/ontology-query/v1/knowledge-networks/kn/object-metrics/trial"

// paidRoutes installs a route the way the paid extensions do: no-cache, then a
// licence gate that answers like an unmounted route.
func paidRoutes(engine *gin.Engine) {
	api := engine.Group("/api/ontology-query/v1")
	api.Use(rest.PrivateNoCacheMiddleware(), func(c *gin.Context) {
		if !entitlement.AtLeast(licverify.EditionProfessional) {
			c.Writer.Header().Del("Cache-Control")
			c.Abort()
			c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
			return
		}
		c.Next()
	})
	api.POST("/knowledge-networks/:kn_id/object-metrics/trial", func(c *gin.Context) { c.String(http.StatusOK, "paid") })
}

func serve(t *testing.T, application *Application) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(application.newHandler(application.freezeRouteExtensions()))
	t.Cleanup(srv.Close)
	return srv
}

// communityServer serves what the community binary serves: the core handler
// without action services and no extensions.
func communityServer(t *testing.T) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	return serve(t, &Application{
		restHandler:     driveradapters.NewRestHandler(&common.AppSetting{}),
		routeExtensions: make(map[string]routeExtension),
	})
}

// paidServer serves what the paid binary serves: the action services the paid
// image supplies, and a licensed extension.
func paidServer(t *testing.T) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	application := &Application{
		restHandler: driveradapters.NewRestHandlerWithActionModeling(&common.AppSetting{},
			mock.NewMockActionTypeService(ctrl), mock.NewMockActionSchedulerService(ctrl), mock.NewMockActionLogsService(ctrl)),
		routeExtensions: make(map[string]routeExtension),
	}
	if err := application.RegisterLicensedRoutes("object_metrics", licverify.EditionProfessional, paidRoutes); err != nil {
		t.Fatal(err)
	}
	return serve(t, application)
}

type wireReply struct {
	status int
	header http.Header
	body   string
}

// fetch sends over a real connection and does not follow redirects, so a
// redirect is observed as such.
func fetch(t *testing.T, srv *httptest.Server, method, path string) wireReply {
	t.Helper()
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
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

// Without a licence, every variant of the action routes and of a licensed
// extension answers byte for byte what the community binary answers, including
// the trailing-slash variant gin would otherwise redirect; core routes keep
// their own behaviour.
func TestUnlicensedRoutesAnswerLikeACommunityBinary(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	community, paid := communityServer(t), paidServer(t)

	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/action-types/at/execute"},
		{http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/action-types/at/execute/"},
		{http.MethodGet, "/api/ontology-query/in/v1/knowledge-networks/kn/action-logs/log"},
		{http.MethodGet, "/api/ontology-query/in/v1/knowledge-networks/kn/action-logs/log/"},
		{http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/action-trial/"},
		{http.MethodPost, metricTrial},
		{http.MethodPost, metricTrial + "/"},
		{http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/subgraph/"},
	} {
		want, got := fetch(t, community, route.method, route.path), fetch(t, paid, route.method, route.path)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s differs from the community binary:\n got  %+v\n want %+v", route.method, route.path, got, want)
		}
	}
	if got := fetch(t, community, http.MethodPost, metricTrial+"/"); got.status != http.StatusNotFound {
		t.Fatalf("community trailing slash: %d, want 404", got.status)
	}
	if got := fetch(t, paid, http.MethodPost, "/api/ontology-query/v1/knowledge-networks/kn/subgraph/"); got.status != http.StatusTemporaryRedirect {
		t.Fatalf("core trailing slash: %d, want gin's 307", got.status)
	}
}

// With the licence, the routes are mounted and their trailing-slash variants
// keep gin's redirect; the licence is read per request.
func TestLicensedRoutesFollowTheLicencePerRequest(t *testing.T) {
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(entitlement.ResetForTest)
	srv := paidServer(t)
	execute := "/api/ontology-query/v1/knowledge-networks/kn/action-types/at/execute"

	for _, edition := range []licverify.Edition{
		licverify.EditionCommunity, licverify.EditionProfessional, licverify.EditionEnterprise, licverify.EditionCommunity,
	} {
		entitlement.SetGateForTest(entitlement.FixedGate(edition))
		executeSlash := fetch(t, srv, http.MethodPost, execute+"/")
		trial := fetch(t, srv, http.MethodPost, metricTrial)
		trialSlash := fetch(t, srv, http.MethodPost, metricTrial+"/")
		if !edition.AtLeast(licverify.EditionProfessional) {
			if executeSlash.status != http.StatusNotFound || trial.status != http.StatusNotFound || trialSlash.status != http.StatusNotFound {
				t.Errorf("%s: execute/ %d, trial %d, trial/ %d, want 404s", edition, executeSlash.status, trial.status, trialSlash.status)
			}
			continue
		}
		if executeSlash.status != http.StatusTemporaryRedirect || executeSlash.header.Get("Location") != execute {
			t.Errorf("%s: execute/ %+v, want gin's 307 to the route", edition, executeSlash)
		}
		if trial.status != http.StatusOK || trial.body != "paid" {
			t.Errorf("%s: trial %+v, want the route served", edition, trial)
		}
		if trialSlash.status != http.StatusTemporaryRedirect || trialSlash.header.Get("Location") != metricTrial {
			t.Errorf("%s: trial/ %+v, want gin's 307 to the route", edition, trialSlash)
		}
	}
}

// The community binary keeps the single engine it always had.
func TestCommunityHandlerIsTheEngine(t *testing.T) {
	application := &Application{
		restHandler:     driveradapters.NewRestHandler(&common.AppSetting{}),
		routeExtensions: make(map[string]routeExtension),
	}
	if err := application.RegisterRoutes("open", func(*gin.Engine) {}); err != nil {
		t.Fatal(err)
	}
	if _, ok := application.newHandler(application.freezeRouteExtensions()).(*gin.Engine); !ok {
		t.Fatal("the community binary no longer serves its engine directly")
	}
}

func TestRegisterLicensedRoutesNeedsALicensedTier(t *testing.T) {
	application := &Application{routeExtensions: make(map[string]routeExtension)}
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
