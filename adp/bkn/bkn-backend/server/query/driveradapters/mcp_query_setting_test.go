// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"go.uber.org/mock/gomock"

	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// mcpQueryEndpoint is one of the instance queries the context loader marks channel=mcp.
type mcpQueryEndpoint struct {
	name  string
	route string
	// body builds the request body, with a filter on name using operation.
	body func(operation string) string
	// expect makes the query service record the IgnoreLocalIndex it receives.
	expect func(ots *omock.MockObjectTypeService, kns *omock.MockKnowledgeNetworkService, got *bool)
	// byIdentity marks an endpoint that looks objects up by identity and takes no filter.
	byIdentity bool
}

func mcpQueryEndpoints() []mcpQueryEndpoint {
	condition := func(operation string) string {
		return `{"field":"name","operation":"` + operation + `","value_from":"const","value":"a"}`
	}
	return []mcpQueryEndpoint{
		{
			name:  "object instances",
			route: "/knowledge-networks/kn-1/object-types/ot-1",
			body:  func(operation string) string { return `{"limit":10,"condition":` + condition(operation) + `}` },
			expect: func(ots *omock.MockObjectTypeService, _ *omock.MockKnowledgeNetworkService, got *bool) {
				ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
						*got = query.IgnoreLocalIndex
						return interfaces.Objects{}, nil
					})
			},
		},
		{
			name:  "explore subgraph",
			route: "/knowledge-networks/kn-1/subgraph",
			body: func(operation string) string {
				return `{"source_object_type_id":"ot-1","direction":"forward","path_length":2,"limit":10,"condition":` + condition(operation) + `}`
			},
			expect: func(_ *omock.MockObjectTypeService, kns *omock.MockKnowledgeNetworkService, got *bool) {
				kns.EXPECT().SearchSubgraph(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, query *interfaces.SubGraphQueryBaseOnSource) (interfaces.ObjectSubGraph, error) {
						*got = query.IgnoreLocalIndex
						return interfaces.ObjectSubGraph{}, nil
					})
			},
		},
		{
			name:  "relation path subgraph",
			route: "/knowledge-networks/kn-1/subgraph?query_type=" + interfaces.QUERY_TYPE_RELATION_TYPE_PATH,
			// The filter sits on the path's second object type: every object type is checked.
			body: func(operation string) string {
				return `{"relation_type_paths":[{"object_types":[{"id":"ot-1"},{"id":"ot-2","condition":` + condition(operation) + `}],` +
					`"relation_types":[{"relation_type_id":"rt-1","source_object_type_id":"ot-1","target_object_type_id":"ot-2"}]}]}`
			},
			expect: func(_ *omock.MockObjectTypeService, kns *omock.MockKnowledgeNetworkService, got *bool) {
				kns.EXPECT().SearchSubgraphByTypePath(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, query *interfaces.SubGraphQueryBaseOnTypePath) (interfaces.PathsEntries, error) {
						*got = query.IgnoreLocalIndex
						return interfaces.PathsEntries{}, nil
					})
			},
		},
		{
			name:       "logic properties",
			route:      "/knowledge-networks/kn-1/object-types/ot-1/properties",
			body:       func(string) string { return `{"_instance_identities":[{"id":"o-1"}],"properties":["score"]}` },
			byIdentity: true,
			expect: func(ots *omock.MockObjectTypeService, _ *omock.MockKnowledgeNetworkService, got *bool) {
				ots.EXPECT().GetObjectPropertyValue(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, query *interfaces.ObjectPropertyValueQuery) (interfaces.Objects, error) {
						*got = query.IgnoreLocalIndex
						return interfaces.Objects{}, nil
					})
			},
		},
	}
}

func serveMCPQuery(t *testing.T, handler *restHandler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	engine := gin.New()
	engine.POST("/knowledge-networks/:kn_id/object-types/:ot_id", handler.GetObjectsInObjectTypeByIn)
	engine.POST("/knowledge-networks/:kn_id/subgraph", handler.GetObjectsSubgraphByIn)
	engine.POST("/knowledge-networks/:kn_id/object-types/:ot_id/properties", handler.GetObjectsPropertiesByIn)
	request := httptest.NewRequest(http.MethodPost, target, bytes.NewBufferString(body))
	request.Header.Set(interfaces.CONTENT_TYPE_NAME, interfaces.CONTENT_TYPE_JSON)
	request.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_ID, "user-1")
	request.Header.Set(interfaces.HTTP_HEADER_ACCOUNT_TYPE, "user")
	request.Header.Set(interfaces.HTTP_HEADER_METHOD_OVERRIDE, "GET")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	return response
}

// withQuery appends query parameters to a route that may already have some.
func withQuery(route, params string) string {
	if params == "" {
		return route
	}
	if strings.Contains(route, "?") {
		return route + "&" + params
	}
	return route + "?" + params
}

func TestMCPQueriesFollowTheNetworkIndexSetting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("I18N_MODE_UT", "true")
	readFailure := errors.New("db down")
	cases := []struct {
		name      string
		params    string
		operation string
		// read is the setting the network holds; nil means the query must not read it.
		read       *bool
		readErr    error
		wantIgnore bool
	}{
		{name: "MCP query on a network that skips the index", params: "channel=mcp", operation: "==", read: new(true), wantIgnore: true},
		{name: "MCP query on a network that keeps the index", params: "channel=mcp", operation: "==", read: new(false)},
		{name: "a query that is not from MCP reads no setting", operation: "=="},
		{name: "an explicit ignore_local_index=false wins", params: "channel=mcp&ignore_local_index=false", operation: "=="},
		{name: "an explicit ignore_local_index=true wins", params: "channel=mcp&ignore_local_index=true", operation: "==", wantIgnore: true},
		{name: "full-text search keeps the index", params: "channel=mcp", operation: "match"},
		{name: "vector search keeps the index", params: "channel=mcp", operation: "knn"},
		{name: "a setting that cannot be read keeps the index", params: "channel=mcp", operation: "==", read: new(false), readErr: readFailure},
	}
	for _, endpoint := range mcpQueryEndpoints() {
		for _, tc := range cases {
			if endpoint.byIdentity && tc.operation != "==" {
				continue // No filter, so no full-text or vector search.
			}
			t.Run(endpoint.name+"/"+tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				ots := omock.NewMockObjectTypeService(ctrl)
				kns := omock.NewMockKnowledgeNetworkService(ctrl)
				oma := omock.NewMockOntologyManagerAccess(ctrl)
				handler := &restHandler{ots: ots, kns: kns, oma: oma, qas: allowQueryAuthorizationService{}}
				if tc.read != nil {
					oma.EXPECT().MCPIgnoresLocalIndex(gomock.Any(), "kn-1").Return(*tc.read, tc.readErr)
				}
				var got bool
				endpoint.expect(ots, kns, &got)

				response := serveMCPQuery(t, handler, withQuery(endpoint.route, tc.params), endpoint.body(tc.operation))
				if response.Code != http.StatusOK {
					t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
				}
				if got != tc.wantIgnore {
					t.Fatalf("IgnoreLocalIndex = %v, want %v", got, tc.wantIgnore)
				}
			})
		}
	}
}

func TestMCPChannelIsValidated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("I18N_MODE_UT", "true")
	for _, endpoint := range mcpQueryEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// No query service or setting read is expected: the request stops at validation.
			handler := &restHandler{
				ots: omock.NewMockObjectTypeService(ctrl), kns: omock.NewMockKnowledgeNetworkService(ctrl),
				oma: omock.NewMockOntologyManagerAccess(ctrl), qas: allowQueryAuthorizationService{},
			}
			response := serveMCPQuery(t, handler, withQuery(endpoint.route, "channel=agent"), endpoint.body("=="))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "channel") {
				t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestMCPIndexSettingIsReadOnlyForAnAuthorizedQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("I18N_MODE_UT", "true")
	ctrl := gomock.NewController(t)
	authorization := omock.NewMockQueryAuthorizationService(ctrl)
	authorization.EXPECT().AuthorizeObjectTypeQuery(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").
		Return(httperrors.NewHTTPError(context.Background(), http.StatusForbidden, oerrors.OntologyQuery_ObjectType_InvalidParameter))
	// No setting read and no query are expected.
	handler := &restHandler{
		ots: omock.NewMockObjectTypeService(ctrl), oma: omock.NewMockOntologyManagerAccess(ctrl), qas: authorization,
	}
	endpoint := mcpQueryEndpoints()[0]
	response := serveMCPQuery(t, handler, withQuery(endpoint.route, "channel=mcp"), endpoint.body("=="))
	if response.Code != http.StatusForbidden {
		t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
	}
}
