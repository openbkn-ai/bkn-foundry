// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	aerrors "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func newMCPOnlyEngine(t *testing.T) (*gin.Engine, *[]string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var hits []string
	probe := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits = append(hits, name)
			w.WriteHeader(http.StatusOK)
		})
	}
	handler := &restPublicHandler{
		Hydra:             emptyTokenRejectingHydra{},
		MCPHandler:        probe("mcp"),
		CompactMCPHandler: probe("mcp-compact"),
		LifecycleClient:   inProcessLifecycleClient(t),
		Logger:            logger.DefaultLogger(),
	}
	return handler.mcpOnlyEngine(), &hits
}

// The isolated listener serves the MCP endpoints and nothing else: the trusted
// /in router, the /kn REST routes and every other path are 404 there.
func TestMCPOnlyEngineServesOnlyTheMCPEndpoints(t *testing.T) {
	engine, hits := newMCPOnlyEngine(t)

	for path, want := range map[string]string{
		"/api/agent-retrieval/v1/mcp":          "mcp",
		"/api/agent-retrieval/v1/mcp/":         "mcp",
		"/api/agent-retrieval/v1/mcp-compact":  "mcp-compact",
		"/api/agent-retrieval/v1/mcp-compact/": "mcp-compact",
	} {
		*hits = nil
		if w := serveRoute(engine, http.MethodPost, path); w.Code != http.StatusOK || len(*hits) != 1 || (*hits)[0] != want {
			t.Fatalf("POST %s: status %d reached %v, want %q", path, w.Code, *hits, want)
		}
	}

	*hits = nil
	for _, path := range []string{
		"/api/agent-retrieval/in/v1/kn/search_schema",
		"/api/agent-retrieval/in/v1/mcp",
		"/api/agent-retrieval/in/v1/anything",
		"/api/agent-retrieval/v1/kn/search_schema",
		"/api/agent-retrieval/v1/kn/run_cypher",
		"/api/agent-retrieval/v1/kn/get_kn_detail",
		"/api/agent-retrieval/v1/",
		"/",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if w := serveRoute(engine, method, path); w.Code != http.StatusNotFound {
				t.Fatalf("%s %s: status %d, want 404", method, path, w.Code)
			}
		}
	}
	if len(*hits) != 0 {
		t.Fatalf("a path that is not an MCP endpoint reached a handler: %v", *hits)
	}
}

// Callers of the isolated listener are authenticated like those of the main
// port: no credential, no MCP.
func TestMCPOnlyEngineAuthenticates(t *testing.T) {
	engine, hits := newMCPOnlyEngine(t)
	req, _ := http.NewRequest(http.MethodPost, "/api/agent-retrieval/v1/mcp/", http.NoBody)
	w := &recorder{header: http.Header{}}
	engine.ServeHTTP(w, req)
	if w.code != http.StatusUnauthorized || len(*hits) != 0 {
		t.Fatalf("unauthenticated request: status %d, hits %v", w.code, *hits)
	}
}

// An X-Account-Id header grants nothing: the identity comes from the token.
func TestMCPOnlyEngineIgnoresAccountHeaders(t *testing.T) {
	engine, hits := newMCPOnlyEngine(t)
	req, _ := http.NewRequest(http.MethodPost, "/api/agent-retrieval/v1/mcp/", http.NoBody)
	req.Header.Set("X-Account-Id", "someone")
	req.Header.Set("X-Account-Type", "user")
	w := &recorder{header: http.Header{}}
	engine.ServeHTTP(w, req)
	if w.code != http.StatusUnauthorized || len(*hits) != 0 {
		t.Fatalf("identity headers must not authenticate: status %d, hits %v", w.code, *hits)
	}
}

type recorder struct {
	header http.Header
	code   int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }

// emptyTokenRejectingHydra accepts any bearer token and refuses a request
// that carries none, as token introspection does for a missing credential.
type emptyTokenRejectingHydra struct{}

func (emptyTokenRejectingHydra) Introspect(ctx context.Context, token string) (*interfaces.TokenInfo, error) {
	if token == "" {
		return nil, aerrors.DefaultHTTPError(ctx, http.StatusUnauthorized, "token is not active")
	}
	return stubPublicHydra{}.Introspect(ctx, token)
}

// The exported chain is what RegisterRouter installs: a route an edition adds
// behind it is authenticated and gets the lifecycle context stripped before its
// strict binding, so a route that rejects unknown fields still accepts bkn_context.
func TestPublicRouteMiddlewareGuardsAnExtensionRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	group := engine.Group("/api/agent-retrieval/v1")
	group.Use(PublicRouteMiddleware(logger.DefaultLogger(), emptyTokenRejectingHydra{}, nil, inProcessLifecycleClient(t), group.BasePath())...)
	reached := 0
	group.POST("/kn/probe_strict", func(c *gin.Context) {
		reached++
		decoder := json.NewDecoder(c.Request.Body)
		decoder.DisallowUnknownFields()
		var in struct {
			Query string `json:"query"`
		}
		if err := decoder.Decode(&in); err != nil || in.Query != "q" {
			c.String(http.StatusBadRequest, "%v", err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	body := `{"query":"q","bkn_context":{"conversation_id":"conv-route","interaction_id":"int-route"}}`

	req := httptest.NewRequest(http.MethodPost, "/api/agent-retrieval/v1/kn/probe_strict", strings.NewReader(body))
	engine.ServeHTTP(httptest.NewRecorder(), req)
	if reached != 0 {
		t.Fatal("an unauthenticated request reached the extension route")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/agent-retrieval/v1/kn/probe_strict", strings.NewReader(body))
	setRouteLifecycleHeaders(req)
	req.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || reached != 1 {
		t.Fatalf("strict binding failed after lifecycle stripping: status=%d reached=%d body=%s", w.Code, reached, w.Body.String())
	}
}
