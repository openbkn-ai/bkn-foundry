// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"net/http"
	"testing"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// goneSchemaAccess grants every property, except that the listed object types read back as
// ontology-query answers once they are deleted.
type goneSchemaAccess struct {
	grantingSchemaAccess
	deleted map[string]bool
}

func (g *goneSchemaAccess) GetObjectTypeSchema(ctx context.Context, knID, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	if g.deleted[otID] {
		return nil, &interfaces.ObjectTypeSchemaGoneError{Err: infraErr.DefaultHTTPError(ctx, http.StatusNotFound,
			"OntologyQuery.ObjectType.ObjectTypeNotFound: gone")}
	}
	return g.grantingSchemaAccess.GetObjectTypeSchema(ctx, knID, otID)
}

// The MCP tool reads a network the way the REST route does, so an object type deleted between
// its definition and its permission read no longer fails the detail either (#3496).
func TestKnDetailToolSurvivesAnObjectTypeDeletedMidRead(t *testing.T) {
	setAsideKnDetailBudget(t)
	access := &goneSchemaAccess{deleted: map[string]bool{"ot-0007": true}}
	handler := handleGetKnDetail(&stubMetricBknBackend{detail: propertyHeavyNetwork()}, access)
	result, err := handler(context.Background(), mcpReq(map[string]any{"kn_id": "kn-001", "detail_level": "full"}))
	if err != nil || result.IsError {
		t.Fatalf("get_kn_detail failed: %v %s", err, resultText(result))
	}
	objectTypes, _ := resultToMap(t, result)["object_types"].([]any)
	if len(objectTypes) != 60 {
		t.Fatalf("detail carries %d object types, want 60", len(objectTypes))
	}
	for _, item := range objectTypes {
		objectType, _ := item.(map[string]any)
		properties, _ := objectType["data_properties"].([]any)
		want := 40
		if objectType["id"] == "ot-0007" {
			want = 0
		}
		if len(properties) != want {
			t.Fatalf("%v carries %d properties, want %d", objectType["id"], len(properties), want)
		}
	}

	// Every object type gone is a network deleted meanwhile, and still an error.
	access.deleted = map[string]bool{}
	for _, objectType := range propertyHeavyNetwork().ObjectTypes {
		access.deleted[objectType.ID] = true
	}
	result, err = handler(context.Background(), mcpReq(map[string]any{"kn_id": "kn-001", "detail_level": "full"}))
	if err != nil || !result.IsError {
		t.Fatalf("a network with every object type gone answered: %v %.200s", err, resultText(result))
	}
}
