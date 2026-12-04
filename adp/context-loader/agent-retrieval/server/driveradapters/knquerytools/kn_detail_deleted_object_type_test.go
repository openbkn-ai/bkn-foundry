// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knquerytools

import (
	"context"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// deletingBackend lists every object type, then answers a by-id read naming a deleted one as
// bkn-backend does: a 404 for the whole batch.
type deletingBackend struct {
	detailRESTBackend
	deleted string
}

func (b *deletingBackend) GetObjectTypeDetail(ctx context.Context, knID string, ids []string, includeDetail bool) ([]*interfaces.ObjectType, error) {
	for _, id := range ids {
		if id == b.deleted {
			return nil, infraErr.NewHTTPError(ctx, http.StatusNotFound, infraErr.ErrExtCommonExternalServerError,
				httperrors.BaseError{ErrorCode: "BknBackend.ObjectType.ObjectTypeNotFound"})
		}
	}
	return b.detailRESTBackend.GetObjectTypeDetail(ctx, knID, ids, includeDetail)
}

// schemaGoneFor grants every property, except that the schema of one object type reads back as
// ontology-query answers once it is deleted.
type schemaGoneFor struct {
	grantAll
	deleted string
}

func (s schemaGoneFor) GetObjectTypeSchema(ctx context.Context, knID, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	if otID == s.deleted {
		return nil, &interfaces.ObjectTypeSchemaGoneError{Err: infraErr.DefaultHTTPError(ctx, http.StatusNotFound,
			"OntologyQuery.ObjectType.ObjectTypeNotFound: gone")}
	}
	return s.grantAll.GetObjectTypeSchema(ctx, knID, otID)
}

// The report: an object type deleted while get_kn_detail read its network failed the whole
// detail with ontology-query's 404, the other 59 object types with it (#3496). Whether the
// deletion lands before the definitions are read or between that and the permission read, the
// detail now carries all 60, the deleted one as its summary with no properties.
func TestGetKnDetailRESTSurvivesAnObjectTypeDeletedMidRead(t *testing.T) {
	for name, backend := range map[string]interfaces.BknBackendAccess{
		"deleted before the definitions are read": &deletingBackend{detailRESTBackend{detail: restNetwork(60, 3)}, "ot-0007"},
		"deleted after the definitions are read":  &detailRESTBackend{detail: restNetwork(60, 3)},
	} {
		t.Run(name, func(t *testing.T) {
			status, m := serveKnDetail(t, &knQueryToolsHandler{
				logger:       logger.DefaultLogger(),
				bknBackend:   backend,
				schemaAccess: schemaGoneFor{grantAll{properties: 3}, "ot-0007"},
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
				want := 3
				if objectType["id"] == "ot-0007" {
					want = 0
				}
				if len(properties) != want {
					t.Fatalf("%v carries %d properties, want %d", objectType["id"], len(properties), want)
				}
			}
		})
	}
}

// A network whose every schema read finds its object type gone is a network deleted meanwhile:
// the detail fails with the 404, as it did before.
func TestGetKnDetailRESTStillFailsWhenEveryObjectTypeIsGone(t *testing.T) {
	status, m := serveKnDetail(t, &knQueryToolsHandler{
		logger:       logger.DefaultLogger(),
		bknBackend:   &detailRESTBackend{detail: restNetwork(1, 3)},
		schemaAccess: schemaGoneFor{grantAll{properties: 3}, "ot-0000"},
	}, `{"kn_id":"kn-1","detail_level":"full"}`)
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, body = %v, want 404", status, m)
	}
}
