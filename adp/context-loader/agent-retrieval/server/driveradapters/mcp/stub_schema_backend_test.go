// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// stubMetricBknBackend serves one knowledge-network detail the way bkn-backend does.
type stubMetricBknBackend struct {
	interfaces.BknBackendAccess
	detail *interfaces.KnowledgeNetworkDetail
}

// GetKnowledgeNetworkDetail answers as bkn-backend does: its object type listing is summaries,
// without properties or primary keys, and the definitions come from GetObjectTypeDetail (#3412).
func (s *stubMetricBknBackend) GetKnowledgeNetworkDetail(_ context.Context, _ string) (*interfaces.KnowledgeNetworkDetail, error) {
	return listedAsSummaries(s.detail), nil
}

// listedAsSummaries copies detail with each object type cut to what the network listing carries.
func listedAsSummaries(detail *interfaces.KnowledgeNetworkDetail) *interfaces.KnowledgeNetworkDetail {
	if detail == nil {
		return nil
	}
	listed := *detail
	listed.ObjectTypes = make([]*interfaces.ObjectType, 0, len(detail.ObjectTypes))
	for _, objectType := range detail.ObjectTypes {
		if objectType == nil {
			listed.ObjectTypes = append(listed.ObjectTypes, nil)
			continue
		}
		summary := *objectType
		summary.DataProperties, summary.LogicProperties, summary.PrimaryKeys = nil, nil, nil
		listed.ObjectTypes = append(listed.ObjectTypes, &summary)
	}
	return &listed
}

// GetObjectTypeDetail returns details by id, simulating the enriched endpoint of BKN.
func (s *stubMetricBknBackend) GetObjectTypeDetail(_ context.Context, _ string, ids []string, _ bool) ([]*interfaces.ObjectType, error) {
	if s.detail == nil {
		return nil, nil
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}

	var matched []*interfaces.ObjectType
	for _, ot := range s.detail.ObjectTypes {
		if ot == nil {
			continue
		}
		if _, ok := wanted[ot.ID]; ok {
			matched = append(matched, ot)
		}
	}
	return matched, nil
}

func TestSchemaSnapshotDefinitionIDsUseReturnedCanonicalIDs(t *testing.T) {
	objects := []*interfaces.ObjectType{{ID: "product", Name: "产品:主数据"}, {ID: "inventory", Name: "库存"}, nil}
	if got := schemaObjectTypeIDs(objects); len(got) != 2 || got[0] != "product" || got[1] != "inventory" {
		t.Fatalf("object schema refs must use returned IDs, got %#v", got)
	}
	relations := []*interfaces.RelationType{{ID: "uses_material", Name: "使用:物料"}, nil}
	if got := schemaRelationTypeIDs(relations); len(got) != 1 || got[0] != "uses_material" {
		t.Fatalf("relation schema refs must use returned IDs, got %#v", got)
	}
}
