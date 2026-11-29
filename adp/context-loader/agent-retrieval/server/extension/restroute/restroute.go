// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package restroute is the socket the enterprise code line plugs REST routes
// into. A community binary has an empty registry, so the routes are absent from
// the router. Under an enterprise binary whose licence does not cover a route,
// the request is served by a router the route was never mounted on (Handler),
// so it answers exactly what a community binary answers, whatever the path;
// the gate answers the same for a router built without Handler, before any
// authentication runs.
package restroute

import (
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// Surface names the router a route belongs to.
type Surface string

const (
	// Public is the authenticated public router.
	Public Surface = "public"
	// Private is the trusted in-cluster router.
	Private Surface = "private"
)

// Route is one REST route contributed by the enterprise code line. Path is
// relative to the router group, for example "/kn/example_tool".
type Route struct {
	Surface    Surface
	Method     string
	Path       string
	Capability string
	MinEdition licverify.Edition
	Handler    gin.HandlerFunc
}

// Allowed reports whether the licence in force covers the route.
func (r Route) Allowed() bool { return entitlement.AtLeast(r.MinEdition) }

var routes = socket.New[Route]("restroute")

// Register adds a route during assembly.
func Register(r Route) {
	if (r.Surface != Public && r.Surface != Private) || r.Method == "" || r.Path == "" || r.Handler == nil || r.Capability == "" {
		panic("restroute: Register with an incomplete Route (needs Surface, Method, Path, Capability, Handler)")
	}
	routes.Add(fmt.Sprintf("%s %s %s", r.Surface, r.Method, r.Path), r.Capability, r.MinEdition, r)
}

// For returns the registered routes of one surface.
func For(s Surface) []Route {
	var out []Route
	for _, r := range routes.All() {
		if r.Surface == s {
			out = append(out, r)
		}
	}
	return out
}

// Install registers the surface's routes on group, in registration order.
// While Handler builds a router, it registers only the routes that router's
// licence level covers. Assembly time only.
func Install(group *gin.RouterGroup, s Surface) {
	for _, r := range For(s) {
		if mounting != nil && !mounting(r) {
			continue
		}
		group.Handle(r.Method, r.Path, r.Handler)
	}
}

var (
	buildMu sync.Mutex
	// mounting selects the routes Install registers while Handler builds a
	// router; nil outside Handler, where Install registers every route.
	mounting func(Route) bool
)

// Handler serves each request with the router built for the licence in force.
//
// Gate, being middleware, cannot hide a route from gin's own path handling:
// gin answers the trailing-slash variant of a mounted route with a redirect
// before any middleware runs, which tells an unlicensed caller the route
// exists. Handler therefore calls build once per licence level the registered
// routes need, with Install registering only the routes that level covers, and
// once with none of them; each request goes to the router of the highest level
// the licence in force reaches, or to the one without the routes. The licence
// is read on every request, as Gate reads it, so a certificate imported later
// takes effect without a restart.
//
// With nothing registered (a community binary) build runs once and its router
// is returned as it is.
func Handler(build func() http.Handler) http.Handler {
	levels := routeLevels()
	if len(levels) == 0 {
		return build()
	}
	bare := buildMounting(build, func(Route) bool { return false })
	routers := make([]http.Handler, len(levels))
	for i, level := range levels {
		routers[i] = buildMounting(build, func(r Route) bool { return level.AtLeast(r.MinEdition) })
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for i := len(levels) - 1; i >= 0; i-- {
			if entitlement.AtLeast(levels[i]) {
				routers[i].ServeHTTP(w, req)
				return
			}
		}
		bare.ServeHTTP(w, req)
	})
}

func buildMounting(build func() http.Handler, mount func(Route) bool) http.Handler {
	buildMu.Lock()
	defer buildMu.Unlock()
	mounting = mount
	defer func() { mounting = nil }()
	return build()
}

// routeLevels returns the distinct MinEditions of the registered routes, lowest
// first.
func routeLevels() []licverify.Edition {
	seen := map[licverify.Edition]bool{}
	var levels []licverify.Edition
	for _, r := range routes.All() {
		if !seen[r.MinEdition] {
			seen[r.MinEdition] = true
			levels = append(levels, r.MinEdition)
		}
	}
	sort.SliceStable(levels, func(i, j int) bool { return !levels[i].AtLeast(levels[j]) })
	return levels
}

// Gate is a middleware to place before authentication: a request for a route
// the licence does not cover is answered like an unregistered path. It covers
// the exact path only; serve the router through Handler so that the other
// variants gin handles itself (a trailing slash) answer like an unregistered
// path too.
func Gate(s Surface, basePath string) gin.HandlerFunc {
	gated := map[string]Route{}
	for _, r := range For(s) {
		gated[r.Method+" "+basePath+r.Path] = r
	}
	return func(c *gin.Context) {
		if len(gated) == 0 {
			c.Next()
			return
		}
		if r, ok := gated[c.Request.Method+" "+c.FullPath()]; ok && !r.Allowed() {
			c.Abort()
			c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
			return
		}
		c.Next()
	}
}

// ResetForTest empties the registry. Test binaries only.
func ResetForTest() {
	routes.ResetForTest()
	resetRewrites()
}
