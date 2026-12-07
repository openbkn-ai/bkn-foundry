// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package app

import (
	"net/http"
	"sort"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

// routeExtension is one named set of routes an extension installs. minEdition
// is the lowest licence tier that serves them; community means every tier.
type routeExtension struct {
	name       string
	minEdition licverify.Edition
	install    func(*gin.Engine)
}

// editionHandler serves each request with the router built for the highest
// tier in levels that the licence in force covers, and every other request
// with the router built for community.
//
// A gate in front of a route cannot hide the route: gin answers a variant of a
// mounted path, such as one with a trailing slash, with a redirect before any
// handler runs. Choosing the router first leaves a caller without the licence
// nothing to tell the routes apart from routes that were never mounted. The
// licence is read on every request, so a certificate imported later takes
// effect without a restart. With no levels the community router is returned
// as is, so a binary without licensed routes routes exactly as before.
func editionHandler(levels []licverify.Edition, build func(licverify.Edition) http.Handler) http.Handler {
	community := build(licverify.EditionCommunity)
	if len(levels) == 0 {
		return community
	}
	routers := make([]http.Handler, len(levels))
	for i, level := range levels {
		routers[i] = build(level)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for i := len(levels) - 1; i >= 0; i-- {
			if entitlement.AtLeast(levels[i]) {
				routers[i].ServeHTTP(w, req)
				return
			}
		}
		community.ServeHTTP(w, req)
	})
}

// licensedLevels returns the distinct tiers above community that the
// extensions require, lowest first. professional adds Professional, the tier
// of the core routes whose services the paid image supplies.
func licensedLevels(extensions []routeExtension, professional bool) []licverify.Edition {
	seen := map[licverify.Edition]bool{}
	var levels []licverify.Edition
	add := func(level licverify.Edition) {
		if level.AtLeast(licverify.EditionProfessional) && !seen[level] {
			seen[level] = true
			levels = append(levels, level)
		}
	}
	if professional {
		add(licverify.EditionProfessional)
	}
	for _, extension := range extensions {
		add(extension.minEdition)
	}
	sort.SliceStable(levels, func(i, j int) bool { return !levels[i].AtLeast(levels[j]) })
	return levels
}

// newHandler builds the HTTP handler: the core routes, with the action-type,
// capability and version routes from Professional up, then each extension's
// routes on the routers of the tiers that serve them.
func (server *Application) newHandler(extensions []routeExtension) http.Handler {
	professional := server.restHandler.HasProfessionalRoutes()
	return editionHandler(licensedLevels(extensions, professional), func(level licverify.Edition) http.Handler {
		engine := gin.New()
		engine.GET(metricsPath, gin.WrapH(server.auditTelemetry))
		if level.AtLeast(licverify.EditionProfessional) {
			server.restHandler.RegisterPublic(engine)
		} else {
			server.restHandler.RegisterCommunity(engine)
		}
		for _, extension := range extensions {
			if level.AtLeast(extension.minEdition) {
				extension.install(engine)
			}
		}
		return engine
	})
}
