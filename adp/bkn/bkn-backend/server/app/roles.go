// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package app

import (
	"fmt"
	"net/http"
	"strings"

	queryapp "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/app"
)

// rolesEnv names the parts of bkn-backend a process serves, comma separated: bkn (modeling,
// versions and the rest of /api/bkn-backend) and query (/api/ontology-query). Unset, a process
// serves both. Each role brings its routes and the background tasks behind them, so a
// deployment can run the two on separate workloads from one image.
const rolesEnv = "BKN_BACKEND_ROLES"

// metricsPath serves the process metrics, whatever the roles.
const metricsPath = "/metrics"

const (
	roleBKN   = "bkn"
	roleQuery = "query"
)

type roles struct {
	bkn   bool
	query bool
}

// parseRoles reads the value of BKN_BACKEND_ROLES. An unknown role is an error, so a typo
// does not leave a workload serving nothing.
func parseRoles(value string) (roles, error) {
	if strings.TrimSpace(value) == "" {
		return roles{bkn: true, query: true}, nil
	}
	var parsed roles
	for _, role := range strings.Split(value, ",") {
		switch strings.ToLower(strings.TrimSpace(role)) {
		case roleBKN:
			parsed.bkn = true
		case roleQuery:
			parsed.query = true
		case "":
		default:
			return roles{}, fmt.Errorf("%s: unknown role %q, want %s or %s", rolesEnv, strings.TrimSpace(role), roleBKN, roleQuery)
		}
	}
	if !parsed.bkn && !parsed.query {
		return roles{}, fmt.Errorf("%s: no role in %q", rolesEnv, value)
	}
	return parsed, nil
}

func (r roles) String() string {
	var names []string
	if r.bkn {
		names = append(names, roleBKN)
	}
	if r.query {
		names = append(names, roleQuery)
	}
	return strings.Join(names, ",")
}

// routeByRole sends the query routes to the query handler and every other request to
// bkn-backend's own. A role the process does not serve answers 404, as a path that was never
// mounted. The two handlers keep their own middleware, so each family of routes behaves as
// it did in its own service.
func routeByRole(r roles, bkn, query http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, queryapp.RoutePrefix) {
			if r.query {
				query.ServeHTTP(w, req)
				return
			}
		} else if r.bkn || req.URL.Path == metricsPath {
			bkn.ServeHTTP(w, req)
			return
		}
		http.NotFound(w, req)
	})
}
