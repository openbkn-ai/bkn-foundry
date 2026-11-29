// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package listener is the socket extension code plugs an additional, isolated
// listener into the server. An edition that has callers which must not reach
// the main port (for example workloads it starts and does not trust) registers
// a listener with the handler that port serves; the deployment turns it on by
// giving it a port.
//
// A listener exists only when it is registered and a port is configured under
// extra_listeners.<name>.port. A Community binary registers nothing, so it
// opens no second port whatever the configuration says. The listener has its
// own handler and shares nothing with the main router: what it does not
// register is a 404 there, however it is routed on the main port.
//
// Like the other sockets, a listener names a capability and a minimum
// edition. A listener the licence in force does not cover answers 404 on
// every path, as a binary without it would.
package listener

import (
	"net/http"
	"regexp"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// Spec is one extra listener.
type Spec struct {
	Capability string
	MinEdition licverify.Edition

	// Name identifies the listener and is the key of its port in the
	// configuration: extra_listeners.<Name>.port. Lower-case letters, digits
	// and hyphens, at most 11 characters.
	Name string

	// Handler builds what the listener serves. It runs once, when the server
	// starts, and only if the listener has a port. It must not serve the
	// trusted /in router or anything else that trusts caller-supplied identity
	// headers: the point of a separate listener is that its callers are not
	// trusted like the main port's.
	Handler func(logger interfaces.Logger) http.Handler
}

var nameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,10}$`)

var specs = socket.New[Spec]("listener")

// Register adds an extra listener. Assembly time only.
func Register(s Spec) {
	if !nameRule.MatchString(s.Name) || s.Handler == nil {
		panic("listener: Register needs a Name (lower-case letters, digits, hyphens, at most 11) and a Handler")
	}
	specs.Add(s.Name, s.Capability, s.MinEdition, s)
}

// Registered lists the registered listeners ordered by name.
func Registered() []Spec { return specs.All() }

// Allowed reports whether the licence in force covers the listener.
func (s Spec) Allowed() bool { return entitlement.AtLeast(s.MinEdition) }

// Serve wraps the listener's handler with the licence check.
func (s Spec) Serve(logger interfaces.Logger) http.Handler {
	inner := s.Handler(logger)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Allowed() {
			notFound(w)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// notFound writes what the core's gin routers answer for a path they do not
// serve, byte for byte (http.NotFound would add a newline and nosniff), so a
// listener the licence does not cover is indistinguishable from one that never
// had the route.
func notFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("404 page not found"))
}
