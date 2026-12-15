// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knquerytools

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// schemaDanglingFor grants every property, except that one object type's resource reads back as
// missing, or refused when refuse is set.
type schemaDanglingFor struct {
	grantAll
	dangling string
	status   int
}

func (s schemaDanglingFor) GetObjectTypeSchema(ctx context.Context, knID, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	if otID != s.dangling {
		return s.grantAll.GetObjectTypeSchema(ctx, knID, otID)
	}
	err := infraErr.DefaultHTTPError(ctx, s.status, "OntologyQuery.ObjectType.DataSourceNotFound: gone")
	if s.status == http.StatusNotFound {
		return nil, &interfaces.ObjectTypeSchemaGoneError{Err: err, DataSourceGone: true}
	}
	return nil, err
}

// An object type bound to a missing resource no longer fails get_kn_detail (#3436): it is listed
// with no properties, marked dangling with the resource id, and named at the top level.
func TestGetKnDetailRESTMarksAnObjectTypeWhoseResourceIsGone(t *testing.T) {
	status, m := serveKnDetail(t, &knQueryToolsHandler{
		logger:       logger.DefaultLogger(),
		bknBackend:   &detailRESTBackend{detail: restNetwork(60, 3)},
		schemaAccess: schemaDanglingFor{grantAll{properties: 3}, "ot-0007", http.StatusNotFound},
	}, `{"kn_id":"kn-1","detail_level":"full"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, m)
	}
	objectTypes, _ := m["object_types"].([]any)
	if len(objectTypes) != 60 {
		t.Fatalf("detail carries %d object types, want 60", len(objectTypes))
	}
	for _, item := range objectTypes {
		objectType, _ := item.(map[string]any)
		properties, _ := objectType["data_properties"].([]any)
		if objectType["id"] != "ot-0007" {
			if len(properties) != 3 || objectType["status"] != nil || objectType["dangling_reason"] != nil {
				t.Fatalf("healthy %v = %v", objectType["id"], objectType)
			}
			continue
		}
		if len(properties) != 0 || objectType["status"] != "dangling" {
			t.Fatalf("dangling object type = %v", objectType)
		}
		want := map[string]any{"kind": "resource_not_found", "resource_id": "res"}
		if !reflect.DeepEqual(objectType["dangling_reason"], want) {
			t.Fatalf("dangling_reason = %v, want %v", objectType["dangling_reason"], want)
		}
	}
	if !reflect.DeepEqual(m["dangling_object_type_ids"], []any{"ot-0007"}) {
		t.Fatalf("dangling_object_type_ids = %v", m["dangling_object_type_ids"])
	}
}

// A healthy network answers as before, with neither a mark nor the list.
func TestGetKnDetailRESTOmitsDanglingFieldsWhenEveryResourceIsThere(t *testing.T) {
	status, m := serveKnDetail(t, &knQueryToolsHandler{
		logger:       logger.DefaultLogger(),
		bknBackend:   &detailRESTBackend{detail: restNetwork(5, 3)},
		schemaAccess: grantAll{properties: 3},
	}, `{"kn_id":"kn-1","detail_level":"full"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, m)
	}
	if _, present := m["dangling_object_type_ids"]; present {
		t.Fatalf("a healthy network lists dangling object types: %v", m["dangling_object_type_ids"])
	}
}

// A refused resource is not a missing one: the detail still fails with the refusal.
func TestGetKnDetailRESTStillFailsWhenAResourceIsRefused(t *testing.T) {
	for _, refused := range []int{http.StatusForbidden, http.StatusUnauthorized, http.StatusBadRequest} {
		status, m := serveKnDetail(t, &knQueryToolsHandler{
			logger:       logger.DefaultLogger(),
			bknBackend:   &detailRESTBackend{detail: restNetwork(60, 3)},
			schemaAccess: schemaDanglingFor{grantAll{properties: 3}, "ot-0007", refused},
		}, `{"kn_id":"kn-1","detail_level":"full"}`)
		if status != refused {
			t.Fatalf("a %d on one resource answered %d, body = %v", refused, status, m)
		}
	}
}
