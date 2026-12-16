// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// danglingSchemaAccess grants every property, except that one object type's resource reads back
// as ontology-query answers once it is deleted, or refused when status is not 404.
type danglingSchemaAccess struct {
	grantingSchemaAccess
	dangling string
	status   int
}

func (d *danglingSchemaAccess) GetObjectTypeSchema(ctx context.Context, knID, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	if otID != d.dangling {
		return d.grantingSchemaAccess.GetObjectTypeSchema(ctx, knID, otID)
	}
	err := infraErr.DefaultHTTPError(ctx, d.status, "OntologyQuery.ObjectType.DataSourceNotFound: gone")
	if d.status == http.StatusNotFound {
		return nil, &interfaces.ObjectTypeSchemaGoneError{Err: err, DataSourceGone: true}
	}
	return nil, err
}

// get_kn_detail keeps an object type bound to a missing resource as a marked summary (#3436),
// and a refusal of that resource still fails the call.
func TestKnDetailToolMarksAnObjectTypeWhoseResourceIsGone(t *testing.T) {
	setAsideKnDetailBudget(t)
	access := &danglingSchemaAccess{dangling: "ot-0007", status: http.StatusNotFound}
	call := handleGetKnDetail(&stubMetricBknBackend{detail: propertyHeavyNetwork()}, access)
	result, err := call(context.Background(), mcpReq(map[string]any{"kn_id": "kn-001", "detail_level": "full"}))
	if err != nil || result.IsError {
		t.Fatalf("get_kn_detail failed: %v %s", err, resultText(result))
	}
	m := resultToMap(t, result)
	objectTypes, _ := m["object_types"].([]any)
	if len(objectTypes) != 60 {
		t.Fatalf("detail carries %d object types, want 60", len(objectTypes))
	}
	for _, item := range objectTypes {
		objectType, _ := item.(map[string]any)
		properties, _ := objectType["data_properties"].([]any)
		if objectType["id"] != "ot-0007" {
			if len(properties) != 40 || objectType["status"] != nil {
				t.Fatalf("healthy %v = %.200v", objectType["id"], objectType)
			}
			continue
		}
		want := map[string]any{"kind": "resource_not_found", "resource_id": "res"}
		if len(properties) != 0 || objectType["status"] != "dangling" || !reflect.DeepEqual(objectType["dangling_reason"], want) {
			t.Fatalf("dangling object type = %v", objectType)
		}
	}
	if !reflect.DeepEqual(m["dangling_object_type_ids"], []any{"ot-0007"}) {
		t.Fatalf("dangling_object_type_ids = %v", m["dangling_object_type_ids"])
	}
	if err := compileOutputSchema(t, "en-US", "get_kn_detail").Validate(m); err != nil {
		t.Fatalf("response does not match schema: %v", err)
	}

	for _, refused := range []int{http.StatusForbidden, http.StatusUnauthorized} {
		access.status = refused
		result, err = call(context.Background(), mcpReq(map[string]any{"kn_id": "kn-001", "detail_level": "full"}))
		if err != nil || !result.IsError {
			t.Fatalf("a %d on one resource answered: %v %.200s", refused, err, resultText(result))
		}
	}
}
