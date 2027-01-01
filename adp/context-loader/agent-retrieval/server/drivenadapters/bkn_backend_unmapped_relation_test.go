// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// A relation can be modelled before it is mapped to data. Every read marks it, so that an agent
// can name the relation and knows that no query can follow it. Each list answer below is one
// bkn-backend gives: it leaves mapping_rules out of a direct relation that has none.
func TestEveryRelationTypeReadMarksTheUnmappedOnes(t *testing.T) {
	const relations = `{"entries":[
		{"id":"direct_mapped","type":"direct","mapping_rules":[{"source_property":{"name":"a"},"target_property":{"name":"b"}}]},
		{"id":"direct_absent","type":"direct"},
		{"id":"direct_empty","type":"direct","mapping_rules":[]},
		{"id":"indirect_mapped","type":"indirect","mapping_rules":{"backing_data_source":{"type":"resource","id":"r1"},
			"source_mapping_rules":[{"source_property":{"name":"a"}}],"target_mapping_rules":[{"target_property":{"name":"b"}}]}},
		{"id":"indirect_absent","type":"indirect"},
		{"id":"indirect_no_resource","type":"indirect","mapping_rules":{"backing_data_source":null,"source_mapping_rules":[],"target_mapping_rules":[]}},
		{"id":"indirect_no_rules","type":"indirect","mapping_rules":{"backing_data_source":{"type":"resource","id":"r1"},"source_mapping_rules":[],"target_mapping_rules":[]}},
		{"id":"indirect_one_side","type":"indirect","mapping_rules":{"backing_data_source":{"type":"resource","id":"r1"},
			"source_mapping_rules":[{"source_property":{"name":"a"}}],"target_mapping_rules":[]}},
		{"id":"cross_join","type":"filtered_cross_join"},
		{"id":"unknown_type"}],"total_count":10}`
	want := []string{"direct_absent", "direct_empty", "indirect_absent", "indirect_no_resource", "indirect_no_rules", "indirect_one_side"}

	client, mockHTTP, ctrl := newKNDetailTestClient(t)
	defer ctrl.Finish()
	mockHTTP.EXPECT().GetNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, target string, _ url.Values, _ map[string]string) (int, []byte, error) {
			if strings.Contains(target, "/relation-types") {
				return 200, []byte(relations), nil
			}
			return 200, []byte(`{"id":"kn1","entries":[]}`), nil
		}).AnyTimes()
	mockHTTP.EXPECT().PostNoUnmarshal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(200, []byte(relations), nil)

	ctx := context.Background()
	for name, read := range map[string]func() ([]*interfaces.RelationType, error){
		"search": func() ([]*interfaces.RelationType, error) {
			found, err := client.SearchRelationTypes(ctx, &interfaces.QueryConceptsReq{KnID: "kn1"})
			return found.Entries, err
		},
		"network": func() ([]*interfaces.RelationType, error) {
			network, err := client.GetKnowledgeNetworkDetail(ctx, "kn1")
			return network.RelationTypes, err
		},
		"list": func() ([]*interfaces.RelationType, error) {
			page, err := client.ListRelationTypesBranch(ctx, "kn1", "main", nil, 0, 50)
			return page.Entries, err
		},
		"ids": func() ([]*interfaces.RelationType, error) {
			return client.GetRelationTypeDetail(ctx, "kn1", []string{"direct_absent"}, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			entries, err := read()
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 10 {
				t.Fatalf("read %d relation types, want 10", len(entries))
			}
			var marked []string
			for _, r := range entries {
				if r.Status == interfaces.RelationTypeStatusNoMapping {
					marked = append(marked, r.ID)
				} else if r.Status != "" {
					t.Errorf("%s: status = %q", r.ID, r.Status)
				}
			}
			if !reflect.DeepEqual(marked, want) {
				t.Errorf("marked = %v, want %v", marked, want)
			}
		})
	}
}
