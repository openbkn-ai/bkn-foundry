// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/mocks"
)

func newPropertySearchClient(t *testing.T) (*bknBackendAccess, *mocks.MockHTTPClient) {
	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().WithContext(gomock.Any()).Return(logger).AnyTimes()
	logger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()
	httpClient := mocks.NewMockHTTPClient(ctrl)
	return &bknBackendAccess{logger: logger, baseURL: "http://bkn-backend/api/bkn-backend", httpClient: httpClient}, httpClient
}

func TestSearchObjectTypePropertiesPostsToTheNetwork(t *testing.T) {
	client, httpClient := newPropertySearchClient(t)
	req := &interfaces.PropertySearchReq{Query: "amount due", ObjectTypeIDs: []string{"ot_order"}, LimitPerObject: 8}
	httpClient.EXPECT().PostNoUnmarshal(gomock.Any(),
		"http://bkn-backend/api/bkn-backend/in/v1/knowledge-networks/kn%2F1/object-types/properties/search",
		gomock.Any(), req).
		Return(200, []byte(`{"entries":[{"object_type_id":"ot_order","properties":[{"name":"amount","score":0.9}]}],"semantic":true}`), nil)

	resp, err := client.SearchObjectTypeProperties(context.Background(), "kn/1", req)
	if err != nil {
		t.Fatalf("SearchObjectTypeProperties: %v", err)
	}
	if len(resp.Entries) != 1 || resp.Entries[0].ObjectTypeID != "ot_order" ||
		len(resp.Entries[0].Properties) != 1 || resp.Entries[0].Properties[0].Name != "amount" || !resp.Semantic {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestSearchObjectTypePropertiesReportsFailures(t *testing.T) {
	for name, answer := range map[string]struct {
		code int
		body string
	}{
		"error body":  {code: 500, body: `{"error_code":"BknBackend_ObjectType_InternalError","description":"boom"}`},
		"opaque body": {code: 404, body: `not json`},
	} {
		t.Run(name, func(t *testing.T) {
			client, httpClient := newPropertySearchClient(t)
			httpClient.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(answer.code, []byte(answer.body), nil)
			if _, err := client.SearchObjectTypeProperties(context.Background(), "kn", &interfaces.PropertySearchReq{}); err == nil {
				t.Fatalf("status %d was not reported", answer.code)
			}
		})
	}
}
