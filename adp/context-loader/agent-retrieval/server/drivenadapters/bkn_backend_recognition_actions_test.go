// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"net/http"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func actionTypeIDs(entries []*interfaces.ActionType) []string {
	ids := []string{}
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

// The recognition action of an event class is run only by the platform, on its schedule: an agent
// can neither use nor execute it, so the network detail leaves it out.
func TestGetKnowledgeNetworkDetailLeavesOutRecognitionActions(t *testing.T) {
	client, mockHTTP, ctrl := newKNDetailTestClient(t)
	defer ctrl.Finish()
	server := newKNDetailServer()
	server.responses["/action-types"] = knDetailResponse{code: http.StatusOK, body: `{"entries":[
		{"id":"restock","name":"Restock","object_type_id":"sku","operation_config":{"type":"object"}},
		{"id":"low_stock_recognition","name":"Recognize low stock","object_type_id":"sku",
			"operation_config":{"type":"event","event_class":"low_stock"}},
		{"id":"legacy","name":"Legacy","object_type_id":"sku"}],"total_count":3}`}
	mockHTTP.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(server.serve).Times(5)

	detail, err := client.GetKnowledgeNetworkDetail(context.Background(), "kn1")
	if err != nil {
		t.Fatal(err)
	}
	if got := actionTypeIDs(detail.ActionTypes); len(got) != 2 || got[0] != "restock" || got[1] != "legacy" {
		t.Fatalf("action types %v, want restock and legacy", got)
	}
	if detail.ActionTypes[0].Name != "Restock" || detail.ActionTypes[0].ObjectTypeID != "sku" {
		t.Fatalf("lost the fields of an action type: %+v", detail.ActionTypes[0])
	}
}

// Concept search leaves the recognition actions out as well. A search hit may carry the operation
// configuration as an object or, from the concept dataset, as its JSON text.
func TestSearchActionTypesLeavesOutRecognitionActions(t *testing.T) {
	client, mockHTTP, ctrl := newKNDetailTestClient(t)
	defer ctrl.Finish()
	mockHTTP.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(http.StatusOK, []byte(`{"entries":[
			{"id":"restock","name":"Restock","_score":2.5,"operation_config":{"type":"object"}},
			{"id":"low_stock_recognition","name":"Recognize low stock","_score":2,"operation_config":{"type":"event"}},
			{"id":"late_order_recognition","name":"Recognize late orders","_score":1.5,
				"operation_config":"{\"type\":\"event\",\"event_class\":\"late_order\"}"},
			{"id":"notify","name":"Notify","_score":1}],"total_count":4}`), nil)

	found, err := client.SearchActionTypes(context.Background(), &interfaces.QueryConceptsReq{KnID: "kn1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := actionTypeIDs(found.Entries); len(got) != 2 || got[0] != "restock" || got[1] != "notify" {
		t.Fatalf("action types %v, want restock and notify", got)
	}
	if found.Entries[0].Score != 2.5 {
		t.Fatalf("lost the score of a hit: %+v", found.Entries[0])
	}
}
