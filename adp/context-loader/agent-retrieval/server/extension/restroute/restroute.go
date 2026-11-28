// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package restroute is the socket the enterprise code line plugs REST routes
// into. A community binary has an empty registry, so the routes are absent from
// the router. Under an enterprise binary whose licence does not cover a route,
// the gate answers exactly what the router answers for a path it never
// registered, before any authentication runs.
package restroute

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// Surface names the router a route belongs to.
type Surface string

const (
	// Public is the authenticated public router; it is also served on the
	// restricted sandbox listener.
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
func Install(group *gin.RouterGroup, s Surface) {
	for _, r := range For(s) {
		group.Handle(r.Method, r.Path, r.Handler)
	}
}

// Gate is a middleware to place before authentication: a request for a route
// the licence does not cover is answered like an unregistered path.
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
