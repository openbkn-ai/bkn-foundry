// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseRoles(t *testing.T) {
	for _, test := range []struct {
		value string
		want  roles
		valid bool
	}{
		{value: "", want: roles{bkn: true, query: true}, valid: true},
		{value: "  ", want: roles{bkn: true, query: true}, valid: true},
		{value: "bkn", want: roles{bkn: true}, valid: true},
		{value: "query", want: roles{query: true}, valid: true},
		{value: " Query , bkn ", want: roles{bkn: true, query: true}, valid: true},
		{value: "query,", want: roles{query: true}, valid: true},
		{value: "workers"},
		{value: "bkn,ontology-query"},
		{value: ","},
	} {
		got, err := parseRoles(test.value)
		if (err == nil) != test.valid || got != test.want {
			t.Errorf("parseRoles(%q) = %+v, %v; want %+v, valid=%v", test.value, got, err, test.want, test.valid)
		}
	}
}

func TestRouteByRoleServesOnlyTheRolesOfTheProcess(t *testing.T) {
	named := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(name)) })
	}
	paths := []string{"/api/ontology-query/v1/health", "/api/bkn-backend/v1/health", "/metrics", "/api/ontology-query"}
	for _, test := range []struct {
		roles roles
		want  []string // per path: the handler that serves it, or "" for 404
	}{
		{roles: roles{bkn: true, query: true}, want: []string{"query", "bkn", "bkn", "bkn"}},
		{roles: roles{bkn: true}, want: []string{"", "bkn", "bkn", "bkn"}},
		{roles: roles{query: true}, want: []string{"query", "", "bkn", ""}},
	} {
		handler := routeByRole(test.roles, named("bkn"), named("query"))
		for i, path := range paths {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
			got := recorder.Body.String()
			if recorder.Code == http.StatusNotFound {
				got = ""
			}
			if got != test.want[i] {
				t.Errorf("roles %s, %s served by %q, want %q", test.roles, path, got, test.want[i])
			}
		}
	}
}
