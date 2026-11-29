package knsearch

import (
	"context"
	"testing"

	infraLogger "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type stubSearchSchemaLocalService struct {
	resp *interfaces.KnSearchLocalResponse
	err  error
	req  *interfaces.KnSearchLocalRequest
}

func (s *stubSearchSchemaLocalService) Search(_ context.Context, req *interfaces.KnSearchLocalRequest) (*interfaces.KnSearchLocalResponse, error) {
	s.req = req
	return s.resp, s.err
}

type stubSearchSchemaBknBackend struct {
}

// Present so the stub still satisfies the interface; search_schema never lists.
func (s *stubSearchSchemaBknBackend) ListObjectTypes(context.Context, string, int, int) (*interfaces.ObjectTypePage, error) {
	return &interfaces.ObjectTypePage{}, nil
}

func (s *stubSearchSchemaBknBackend) GetKnowledgeNetworkDetail(_ context.Context, _ string) (*interfaces.KnowledgeNetworkDetail, error) {
	return nil, nil
}

func (s *stubSearchSchemaBknBackend) ListKnowledgeNetworks(_ context.Context, _ *interfaces.ListKnReq) (*interfaces.ListKnResp, error) {
	return &interfaces.ListKnResp{}, nil
}

func (s *stubSearchSchemaBknBackend) RunCypherQuery(context.Context, *interfaces.CypherQueryReq) (*interfaces.CypherQueryResp, error) {
	return &interfaces.CypherQueryResp{}, nil
}

func (s *stubSearchSchemaBknBackend) SearchObjectTypes(_ context.Context, _ *interfaces.QueryConceptsReq) (*interfaces.ObjectTypeConcepts, error) {
	return nil, nil
}

func (s *stubSearchSchemaBknBackend) GetObjectTypeDetail(_ context.Context, _ string, _ []string, _ bool) ([]*interfaces.ObjectType, error) {
	return nil, nil
}

func (s *stubSearchSchemaBknBackend) SearchRelationTypes(_ context.Context, _ *interfaces.QueryConceptsReq) (*interfaces.RelationTypeConcepts, error) {
	return nil, nil
}

func (s *stubSearchSchemaBknBackend) GetRelationTypeDetail(_ context.Context, _ string, _ []string, _ bool) ([]*interfaces.RelationType, error) {
	return nil, nil
}

func withStubSearchSchemaBknBackend(stub interfaces.BknBackendAccess, fn func()) {
	old := newBknBackendAccess
	newBknBackendAccess = func() interfaces.BknBackendAccess {
		return stub
	}
	defer func() {
		newBknBackendAccess = old
	}()
	fn()
}

func stringSlicesEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestNormalizeSearchSchemaReq_NormalizesConceptGroups(t *testing.T) {
	maxConcepts := 10
	knReq, scope, err := NormalizeSearchSchemaReq(&interfaces.SearchSchemaReq{
		Query:       "find schema",
		KnID:        "kn-001",
		MaxConcepts: &maxConcepts,
		SearchScope: &interfaces.SearchSchemaScope{
			ConceptGroups: []string{" supply_chain ", "supply_chain", "", "finance"},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeSearchSchemaReq returned error: %v", err)
	}

	want := []string{"supply_chain", "finance"}
	if !stringSlicesEqual(scope.ConceptGroups, want) {
		t.Fatalf("scope.ConceptGroups=%v, want %v", scope.ConceptGroups, want)
	}

	cfg, ok := knReq.RetrievalConfig.(*interfaces.RetrievalConfig)
	if !ok || cfg == nil || cfg.ConceptRetrieval == nil {
		t.Fatalf("expected typed retrieval config, got %#v", knReq.RetrievalConfig)
	}
	if !stringSlicesEqual(cfg.ConceptRetrieval.ConceptGroups, want) {
		t.Fatalf("ConceptRetrieval.ConceptGroups=%v, want %v", cfg.ConceptRetrieval.ConceptGroups, want)
	}
}

func TestSearchSchema_AppliesMaxConceptsPerResourceType(t *testing.T) {
	maxConcepts := 1
	service := &knSearchService{
		Logger: infraLogger.DefaultLogger(),
		LocalSearch: &stubSearchSchemaLocalService{
			resp: &interfaces.KnSearchLocalResponse{
				ObjectTypes: []*interfaces.KnSearchObjectType{
					{ConceptID: "ot_1", ConceptName: "Object 1"},
					{ConceptID: "ot_2", ConceptName: "Object 2"},
					{ConceptID: "ot_3", ConceptName: "Object 3"},
				},
				RelationTypes: []*interfaces.KnSearchRelationType{
					{ConceptID: "rt_1", ConceptName: "Relation 1", SourceObjectTypeID: "ot_1", TargetObjectTypeID: "ot_2"},
					{ConceptID: "rt_2", ConceptName: "Relation 2", SourceObjectTypeID: "ot_2", TargetObjectTypeID: "ot_3"},
					{ConceptID: "rt_3", ConceptName: "Relation 3", SourceObjectTypeID: "ot_3", TargetObjectTypeID: "ot_1"},
				},
			},
		},
	}

	withStubSearchSchemaBknBackend(&stubSearchSchemaBknBackend{}, func() {
		resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{
			Query:       "find schema",
			KnID:        "kn-001",
			MaxConcepts: &maxConcepts,
		})
		if err != nil {
			t.Fatalf("SearchSchema returned error: %v", err)
		}

		if got := len(resp.RelationTypes); got != 1 {
			t.Fatalf("RelationTypes len=%d, want 1", got)
		}
		if got := len(resp.ObjectTypes); got != 2 {
			t.Fatalf("ObjectTypes len=%d, want 2 relation endpoint objects", got)
		}

		if got := resp.ObjectTypes[0].(map[string]any)["concept_id"]; got != "ot_1" {
			t.Fatalf("ObjectTypes[0] concept_id=%v, want ot_1", got)
		}
		if got := resp.ObjectTypes[1].(map[string]any)["concept_id"]; got != "ot_2" {
			t.Fatalf("ObjectTypes[1] concept_id=%v, want ot_2", got)
		}
		if got := resp.RelationTypes[0].(map[string]any)["concept_id"]; got != "rt_1" {
			t.Fatalf("RelationTypes[0] concept_id=%v, want rt_1", got)
		}
	})
}

func TestSearchSchema_LimitsObjectTypesWhenRelationTypesExcluded(t *testing.T) {
	maxConcepts := 1
	includeRelationTypes := false
	service := &knSearchService{
		Logger: infraLogger.DefaultLogger(),
		LocalSearch: &stubSearchSchemaLocalService{
			resp: &interfaces.KnSearchLocalResponse{
				ObjectTypes: []*interfaces.KnSearchObjectType{
					{ConceptID: "ot_1", ConceptName: "Object 1"},
					{ConceptID: "ot_2", ConceptName: "Object 2"},
				},
				RelationTypes: []*interfaces.KnSearchRelationType{
					{ConceptID: "rt_1", ConceptName: "Relation 1", SourceObjectTypeID: "ot_1", TargetObjectTypeID: "ot_2"},
				},
			},
		},
	}

	withStubSearchSchemaBknBackend(&stubSearchSchemaBknBackend{}, func() {
		resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{
			Query:       "find schema",
			KnID:        "kn-001",
			MaxConcepts: &maxConcepts,
			SearchScope: &interfaces.SearchSchemaScope{
				IncludeRelationTypes: &includeRelationTypes,
			},
		})
		if err != nil {
			t.Fatalf("SearchSchema returned error: %v", err)
		}

		if got := len(resp.RelationTypes); got != 0 {
			t.Fatalf("RelationTypes len=%d, want 0", got)
		}
		if got := len(resp.ObjectTypes); got != 1 {
			t.Fatalf("ObjectTypes len=%d, want 1", got)
		}
		if got := resp.ObjectTypes[0].(map[string]any)["concept_id"]; got != "ot_1" {
			t.Fatalf("ObjectTypes[0] concept_id=%v, want ot_1", got)
		}
	})
}

// The correlation order of object types (determined by the retrieval layer) is no longer rearranged by relationship endpoints.
// Before the fix, the use case asserted endpoint priority, causing the object type that best matched the query to be pushed to the back or even squeezed out of the response (issue #778).
func TestSearchSchema_ObjectRelevanceOrderIsPreserved(t *testing.T) {
	maxConcepts := 10
	service := &knSearchService{
		Logger: infraLogger.DefaultLogger(),
		LocalSearch: &stubSearchSchemaLocalService{
			resp: &interfaces.KnSearchLocalResponse{
				ObjectTypes: []*interfaces.KnSearchObjectType{
					{ConceptID: "ot_resource_project", ConceptName: "项目base_resource"},
					{ConceptID: "ot_project", ConceptName: "项目"},
					{ConceptID: "ot_requirement", ConceptName: "需求"},
				},
				RelationTypes: []*interfaces.KnSearchRelationType{
					{ConceptID: "rt_requirement_project", ConceptName: "需求所属项目", SourceObjectTypeID: "ot_requirement", TargetObjectTypeID: "ot_project"},
				},
			},
		},
	}

	withStubSearchSchemaBknBackend(&stubSearchSchemaBknBackend{}, func() {
		resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{
			Query:       "项目",
			KnID:        "kn-001",
			MaxConcepts: &maxConcepts,
		})
		if err != nil {
			t.Fatalf("SearchSchema returned error: %v", err)
		}

		if got := len(resp.ObjectTypes); got != 3 {
			t.Fatalf("ObjectTypes len=%d, want all 3 objects within budget", got)
		}
		// When the budget is sufficient, all are returned, and the order maintains the relevance order given by the retrieval layer.
		wantIDs := []string{"ot_resource_project", "ot_project", "ot_requirement"}
		for i, want := range wantIDs {
			if got := resp.ObjectTypes[i].(map[string]any)["concept_id"]; got != want {
				t.Fatalf("ObjectTypes[%d] concept_id=%v, want %s", i, got, want)
			}
		}
	})
}

func TestSearchSchema_RelationEndpointsMayExceedMaxConceptsForCompleteness(t *testing.T) {
	maxConcepts := 1
	service := &knSearchService{
		Logger: infraLogger.DefaultLogger(),
		LocalSearch: &stubSearchSchemaLocalService{
			resp: &interfaces.KnSearchLocalResponse{
				ObjectTypes: []*interfaces.KnSearchObjectType{
					{ConceptID: "ot_resource_project", ConceptName: "项目base_resource"},
					{ConceptID: "ot_project", ConceptName: "项目"},
					{ConceptID: "ot_requirement", ConceptName: "需求"},
				},
				RelationTypes: []*interfaces.KnSearchRelationType{
					{ConceptID: "rt_requirement_project", ConceptName: "需求所属项目", SourceObjectTypeID: "ot_requirement", TargetObjectTypeID: "ot_project"},
				},
			},
		},
	}

	withStubSearchSchemaBknBackend(&stubSearchSchemaBknBackend{}, func() {
		resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{
			Query:       "项目",
			KnID:        "kn-001",
			MaxConcepts: &maxConcepts,
		})
		if err != nil {
			t.Fatalf("SearchSchema returned error: %v", err)
		}

		if got := len(resp.RelationTypes); got != 1 {
			t.Fatalf("RelationTypes len=%d, want 1", got)
		}
		// Within the budget, give the most relevant object type first, and then complete the relationship endpoints to ensure that the schema is self-consistent——.
		// Endpoint completion is allowed beyond max_concepts, which is an established contract.
		if got := len(resp.ObjectTypes); got != 3 {
			t.Fatalf("ObjectTypes len=%d, want top-relevance object plus both relation endpoints", got)
		}
		wantIDs := []string{"ot_resource_project", "ot_requirement", "ot_project"}
		for i, want := range wantIDs {
			if got := resp.ObjectTypes[i].(map[string]any)["concept_id"]; got != want {
				t.Fatalf("ObjectTypes[%d] concept_id=%v, want %s", i, got, want)
			}
		}
	})
}

// See TestNormalizeSearchInstanceReqPrefersTheArgumentOverTheHeader: both
// search paths read the header first, and nothing else on the service did.
func TestNormalizeSearchSchemaReqPrefersTheArgumentOverTheHeader(t *testing.T) {
	knReq, _, err := NormalizeSearchSchemaReq(&interfaces.SearchSchemaReq{
		Query: "q", KnID: "kn-argument", XKnID: "kn-header",
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if knReq.KnID != "kn-argument" {
		t.Errorf("kn id = %q, want the argument", knReq.KnID)
	}
}
