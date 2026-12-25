// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knquerytools

import (
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// The REST route narrows to a scope as the MCP tool does.
func TestGetKnDetailRESTNarrowsToAScope(t *testing.T) {
	network := restNetwork(interfaces.MaxSummaryObjectTypes+10, 3)
	network.ConceptGroups[0].ObjectTypeIDs = []string{"ot-0001"}
	_, m := getKnDetailREST(t, network, 3,
		`{"kn_id":"kn-1","detail_level":"compact","concept_groups":["采购"],"object_types":["对象类-0004","没有"]}`)
	if got, _ := m["object_types"].([]any); len(got) != 2 || m["schema_complete"] != true {
		t.Fatalf("got %d object types, complete = %v", len(got), m["schema_complete"])
	}
	if missing, _ := m["not_found"].([]any); len(missing) != 1 || missing[0] != "没有" {
		t.Fatalf("not_found = %v", m["not_found"])
	}
}

func TestGetKnDetailRESTRefusesAScopeThatMatchesNothing(t *testing.T) {
	handler := &knQueryToolsHandler{bknBackend: &detailRESTBackend{detail: restNetwork(3, 1)}, schemaAccess: grantAll{properties: 1}}
	raw, status, _ := serveKnDetailRaw(t, handler, `{"kn_id":"kn-1","concept_groups":["没有"]}`)
	if status != http.StatusBadRequest || !strings.Contains(raw, "没有") {
		t.Fatalf("status = %d, body = %s, want a 400 that names the scope", status, raw)
	}
}
