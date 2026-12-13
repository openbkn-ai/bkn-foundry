// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"net/http"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/notification"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/logics/permissionguide"
)

// notifyingTestGuide is guidanceTestGuide with a recorder for what it publishes.
func notifyingTestGuide() (*permissionguide.Guide, *notify.Recorder) {
	recorder := notify.NewRecorder(notification.Source)
	guide := permissionguide.New(config.PermissionRequestConfig{
		PathTemplate: "/studio/knowledge-network/workspace/{kn_id}/object-types/{ot_id}/detail?requestPermission={scope_code}",
	}, viewableSchemaStub{}, nil, permissionguide.WithPublisher(recorder))
	return guide, recorder
}

func objectTypeRefusal() error {
	return &httperrors.HTTPError{HTTPCode: http.StatusForbidden, BaseError: httperrors.BaseError{ErrorCode: "Public.Forbidden",
		ErrorDetails: "Public.Forbidden: query_data was not granted for object_type:kn-1/ot-1"}}
}

// assertNotified checks the recorder holds one access-denied notification per
// object type in otIDs, in order, each for the caller and the given scope.
func assertNotified(t *testing.T, recorder *notify.Recorder, scope string, otIDs ...string) {
	t.Helper()
	published := recorder.Published()
	if len(published) != len(otIDs) {
		t.Fatalf("published %d notifications, want %d: %+v", len(published), len(otIDs), published)
	}
	for i, n := range published {
		if n.Kind != "agent-retrieval.object_type.access_denied" || len(n.Recipients) != 1 || n.Recipients[0] != "u-1" ||
			n.Params["ot_id"] != otIDs[i] || n.Params["scope"] != scope || n.Link == "" {
			t.Fatalf("notification %d = %+v, want %s for %s to u-1", i, n, scope, otIDs[i])
		}
	}
}

func TestQueryObjectInstanceRefusalNotifiesTheCaller(t *testing.T) {
	guide, recorder := notifyingTestGuide()

	result, _ := handleQueryObjectInstance(&stubOntologyQuery{err: objectTypeRefusal()}, guide)(
		guidanceTestCtx(), mcpReq(map[string]any{"kn_id": "kn-1", "ot_id": "ot-1"}))

	if result == nil || !result.IsError {
		t.Fatalf("result = %+v, want a tool error", result)
	}
	assertNotified(t, recorder, "grant", "ot-1")
}

func TestQueryObjectInstanceNarrowedResultDoesNotNotify(t *testing.T) {
	guide, recorder := notifyingTestGuide()
	stub := &stubOntologyQuery{resp: &interfaces.QueryObjectInstancesResp{
		Data: []any{map[string]any{"phone": "138****0000"}},
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{
			"phone": interfaces.PropertyAccessMasked,
		},
		RowFilterApplied: true,
	}}

	result, _ := handleQueryObjectInstance(stub, guide)(guidanceTestCtx(), mcpReq(map[string]any{
		"kn_id": "kn-1", "ot_id": "ot-1", "response_format": "json",
	}))

	if result == nil || result.IsError {
		t.Fatalf("result = %+v, want a successful call", result)
	}
	assertNotified(t, recorder, "")
}

func TestGetLogicPropertiesRefusalNotifiesOnlyForTheObjectType(t *testing.T) {
	args := map[string]any{
		"kn_id": "kn-1", "ot_id": "ot-1", "properties": []any{"score"},
		"_instance_identities": []any{map[string]any{"id": "1"}}, "response_format": "json",
	}

	guide, recorder := notifyingTestGuide()
	_, _ = handleGetLogicPropertiesValues(&stubLogicPropertyResolverService{err: objectTypeRefusal()}, guide)(
		guidanceTestCtx(), mcpReq(args))
	assertNotified(t, recorder, "grant", "ot-1")

	// A metric's 403 has no object-type link, so it notifies nobody.
	guide, recorder = notifyingTestGuide()
	metricRefusal := &httperrors.HTTPError{HTTPCode: http.StatusForbidden, BaseError: httperrors.BaseError{ErrorCode: "Public.Forbidden",
		ErrorDetails: "Public.Forbidden: execute was not granted for metric:m-1"}}
	_, _ = handleGetLogicPropertiesValues(&stubLogicPropertyResolverService{err: metricRefusal}, guide)(
		guidanceTestCtx(), mcpReq(args))
	assertNotified(t, recorder, "")

	guide, recorder = notifyingTestGuide()
	_, _ = handleGetLogicPropertiesValues(&stubLogicPropertyResolverService{resp: &interfaces.ResolveLogicPropertiesResponse{
		Datas: []map[string]any{{"score": "***"}},
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{
			"score": interfaces.PropertyAccessMasked,
		},
	}}, guide)(guidanceTestCtx(), mcpReq(args))
	assertNotified(t, recorder, "")
}

func TestRunCypherRefusalNotifiesEachObjectTypeOnce(t *testing.T) {
	guide, recorder := notifyingTestGuide()
	refusal := infraErr.NewHTTPError(context.Background(), http.StatusForbidden, infraErr.ErrExtCommonExternalServerError,
		httperrors.BaseError{ErrorCode: "BknBackend.Cypher.PropertyForbidden",
			Description: "refused", ErrorDetails: "ot_order.amount, ot_customer.name",
			Metadata: map[string]any{"permission_impacts": []any{
				map[string]any{"object_type_id": "ot_order", "properties": []any{"amount"}},
				map[string]any{"object_type_id": "ot_order", "row_filter_applied": true},
				map[string]any{"object_type_id": "ot_customer", "properties": []any{"name"}},
			}}})

	result, _ := handleRunCypher(refusingCypher{err: refusal}, guide)(guidanceTestCtx(), newCallToolRequest(map[string]any{
		"kn_id": "kn-1", "query": "MATCH (o:Order), (c:Customer) RETURN o.amount, c.name",
	}))

	if result == nil || !result.IsError {
		t.Fatalf("result = %+v, want a tool error", result)
	}
	// The order's row filter is guidance in the conversation, not a
	// notification: only the property shortfalls go out.
	assertNotified(t, recorder, "property_grants", "ot_order", "ot_customer")
}

func TestRunCypherWithoutImpactsOrRefusalDoesNotNotify(t *testing.T) {
	cases := map[string]func(*permissionguide.Guide) (*mcp.CallToolResult, error){
		// A missing query_data grant on a statement carries no per-object
		// impact, so there is no guidance and no link.
		"object-type refusal": func(guide *permissionguide.Guide) (*mcp.CallToolResult, error) {
			return handleRunCypher(refusingCypher{err: infraErr.NewHTTPError(context.Background(), http.StatusForbidden,
				infraErr.ErrExtCommonExternalServerError, httperrors.BaseError{ErrorCode: "BknBackend.Cypher.Forbidden"})}, guide)(
				guidanceTestCtx(), newCallToolRequest(map[string]any{"kn_id": "kn-1", "query": "MATCH (o:Order) RETURN o"}))
		},
		"row-filtered result": func(guide *permissionguide.Guide) (*mcp.CallToolResult, error) {
			return handleRunCypher(returningCypher{resp: &interfaces.CypherQueryResp{
				Columns:           []interfaces.CypherQueryColumn{{Name: "total", Type: "integer"}},
				Entries:           []map[string]any{{"total": 3}},
				PermissionImpacts: []interfaces.ObjectPermissionImpact{{ObjectTypeID: "ot_order", RowFilterApplied: true}},
			}}, guide)(guidanceTestCtx(), newCallToolRequest(map[string]any{
				"kn_id": "kn-1", "query": "MATCH (o:Order) RETURN count(*) AS total",
			}))
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			guide, recorder := notifyingTestGuide()
			if _, err := call(guide); err != nil {
				t.Fatal(err)
			}
			assertNotified(t, recorder, "")
		})
	}
}
