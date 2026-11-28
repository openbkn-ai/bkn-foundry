// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knsearch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/conceptkind"
	infraLogger "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// fakePool stands for a concept kind whose candidates each point at one object type.
type fakePool struct{ targets []string }

func (p fakePool) ObjectTypeRefs() []string { return p.targets }

func (p fakePool) Restrict(reachable func(string) bool) conceptkind.Pool {
	kept := []string{}
	for _, id := range p.targets {
		if reachable(id) {
			kept = append(kept, id)
		}
	}
	return fakePool{targets: kept}
}

func (p fakePool) Present(knID string, objects []*interfaces.ObjectType) []any {
	names := map[string]string{}
	for _, o := range objects {
		names[o.ID] = o.Name
	}
	out := []any{}
	for _, id := range p.targets {
		out = append(out, map[string]any{"object_type_id": id, "object_type_name": names[id], "kn_id": knID})
	}
	return out
}

type fakeKind struct{ targets []string }

func (k fakeKind) Recall(context.Context, conceptkind.PoolRequest) (conceptkind.Pool, error) {
	return fakePool{targets: k.targets}, nil
}

type fakeResolver struct{ seen *conceptkind.SchemaRequest }

func (r fakeResolver) Resolve(_ context.Context, in conceptkind.SchemaRequest) ([]any, error) {
	*r.seen = in
	return []any{map[string]any{"id": "m1"}}, nil
}

func registerFakeKinds(t *testing.T, targets []string, seen *conceptkind.SchemaRequest) {
	t.Helper()
	conceptkind.ResetForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(func() { conceptkind.ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	conceptkind.Register(conceptkind.Kind{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Key: "probe_types", ScopeFlag: "include_probe_types", Pool: fakeKind{targets: targets}})
	conceptkind.Register(conceptkind.Kind{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Key: "probe_metrics", ScopeFlag: "include_probe_metrics", Schema: fakeResolver{seen: seen}})
	entitlement.Freeze()
}

// A kind's candidates complete the object type pool like relation endpoints do, and are
// presented under their own key.
func TestConceptRetrievalByGroups_ExtraKindCompletesThePool(t *testing.T) {
	var seen conceptkind.SchemaRequest
	registerFakeKinds(t, []string{"obj_2"}, &seen)
	detail := createMockNetworkDetail(3, 0, 0)
	backend := &mockBknBackend{
		networkDetail:     detail,
		objectTypesResp:   &interfaces.ObjectTypeConcepts{Entries: []*interfaces.ObjectType{detail.ObjectTypes[0]}},
		relationTypesResp: &interfaces.RelationTypeConcepts{},
	}
	cfg := DefaultConceptRetrievalConfig()
	cfg.ConceptGroups = []string{"g"}
	svc := &localSearchImpl{logger: &mockLogger{}, bknBackend: backend}
	res, err := svc.conceptRetrieval(context.Background(), &interfaces.KnSearchLocalRequest{KnID: "129", Query: "q"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(conceptIDs(res.ObjectTypes), []string{"obj_0", "obj_2"}) {
		t.Fatalf("the kind's object type did not complete the pool: %v", conceptIDs(res.ObjectTypes))
	}
	items := res.Extra["probe_types"]
	if len(items) != 1 || items[0].(map[string]any)["object_type_name"] != "对象类型_2" {
		t.Fatalf("kind items = %#v", items)
	}
}

// The retrieval_config object-type scope restricts a kind's candidates too, and does not let
// them pull an excluded object type back in.
func TestConceptRetrievalByGroups_ExtraKindFollowsTheObjectTypeScope(t *testing.T) {
	var seen conceptkind.SchemaRequest
	registerFakeKinds(t, []string{"obj_1", "obj_2"}, &seen)
	detail := createMockNetworkDetail(3, 0, 0)
	backend := &mockBknBackend{
		networkDetail:     detail,
		objectTypesResp:   &interfaces.ObjectTypeConcepts{Entries: []*interfaces.ObjectType{detail.ObjectTypes[0]}},
		relationTypesResp: &interfaces.RelationTypeConcepts{},
	}
	cfg := DefaultConceptRetrievalConfig()
	cfg.ConceptGroups = []string{"g"}
	cfg.ExcludeObjectTypes = []string{"obj_1"}
	svc := &localSearchImpl{logger: &mockLogger{}, bknBackend: backend}
	res, err := svc.conceptRetrieval(context.Background(), &interfaces.KnSearchLocalRequest{KnID: "129", Query: "q"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if containsConcept(res.ObjectTypes, "obj_1") {
		t.Fatalf("an excluded object type came back through the kind: %v", conceptIDs(res.ObjectTypes))
	}
	items := res.Extra["probe_types"]
	if len(items) != 1 || items[0].(map[string]any)["object_type_id"] != "obj_2" {
		t.Fatalf("scope did not restrict the kind: %#v", items)
	}
}

// Without a registered kind nothing changes: no Extra, no keys in the answer.
func TestConceptRetrievalByGroups_NoKindLeavesTheAnswerAlone(t *testing.T) {
	conceptkind.ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	detail := createMockNetworkDetail(2, 0, 0)
	backend := &mockBknBackend{networkDetail: detail, relationTypesResp: &interfaces.RelationTypeConcepts{}}
	cfg := DefaultConceptRetrievalConfig()
	cfg.ConceptGroups = []string{"g"}
	svc := &localSearchImpl{logger: &mockLogger{}, bknBackend: backend}
	res, err := svc.conceptRetrieval(context.Background(), &interfaces.KnSearchLocalRequest{KnID: "129", Query: "q"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Extra != nil {
		t.Fatalf("Extra = %#v", res.Extra)
	}
}

func TestSearchSchema_ExtraKindsScopeAndAnswer(t *testing.T) {
	var seen conceptkind.SchemaRequest
	registerFakeKinds(t, nil, &seen)
	maxConcepts := 5
	service := &knSearchService{
		Logger: infraLogger.DefaultLogger(),
		LocalSearch: &stubSearchSchemaLocalService{resp: &interfaces.KnSearchLocalResponse{
			ObjectTypes: []*interfaces.KnSearchObjectType{{ConceptID: "ot_1", ConceptName: "Object 1"}},
			Extra:       interfaces.ExtraConcepts{"probe_types": {map[string]any{"id": "a1"}}},
		}},
	}
	enabled, disabled := true, false

	// Only extension kinds on: accepted.
	scope := &interfaces.SearchSchemaScope{IncludeObjectTypes: &disabled, IncludeRelationTypes: &disabled,
		ExtraFlags: map[string]bool{"include_probe_metrics": true, "include_probe_types": false}}
	resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{Query: "q", KnID: "kn-1", MaxConcepts: &maxConcepts, SearchScope: scope})
	if err != nil {
		t.Fatalf("a scope with only an extension kind was refused: %v", err)
	}
	if seen.KnID != "kn-1" || len(seen.ObjectTypes) != 1 || seen.MaxConcepts != 5 {
		t.Fatalf("resolver request = %+v", seen)
	}
	raw, _ := json.Marshal(resp)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if items, _ := body["probe_metrics"].([]any); len(items) != 1 {
		t.Fatalf("resolved kind missing: %s", raw)
	}
	if items, present := body["probe_types"].([]any); !present || len(items) != 0 {
		t.Fatalf("a switched-off kind must answer an empty list: %s", raw)
	}

	// Everything off, extension kinds included: refused.
	scope = &interfaces.SearchSchemaScope{IncludeObjectTypes: &disabled, IncludeRelationTypes: &disabled,
		ExtraFlags: map[string]bool{"include_probe_metrics": false, "include_probe_types": false}}
	if _, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{Query: "q", KnID: "kn-1", MaxConcepts: &maxConcepts, SearchScope: scope}); err == nil ||
		!strings.Contains(err.Error(), "at least one concept type") {
		t.Fatalf("an empty scope was accepted: %v", err)
	}

	// Defaults: every kind on.
	_ = enabled
	resp, err = service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{Query: "q", KnID: "kn-1", MaxConcepts: &maxConcepts})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Extra["probe_types"]) != 1 || len(resp.Extra["probe_metrics"]) != 1 {
		t.Fatalf("defaults: %#v", resp.Extra)
	}
}

// With no kind registered the scope still needs one of the core's two kinds.
func TestSearchSchema_WithoutKindsOnlyCoreKindsCount(t *testing.T) {
	conceptkind.ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	maxConcepts := 5
	disabled := false
	_, _, err := NormalizeSearchSchemaReq(&interfaces.SearchSchemaReq{Query: "q", KnID: "kn-1", MaxConcepts: &maxConcepts,
		SearchScope: &interfaces.SearchSchemaScope{IncludeObjectTypes: &disabled, IncludeRelationTypes: &disabled,
			ExtraFlags: map[string]bool{"include_action_types": true}}})
	if err == nil {
		t.Fatal("an unknown switch counted as a concept kind")
	}
	if resp := FilterSearchSchemaResp(nil, SearchSchemaScope{IncludeObjectTypes: true}, 5); resp.Extra != nil {
		t.Fatalf("Extra without kinds = %#v", resp.Extra)
	}
}

func TestSearchSchemaScopeKeepsUnknownIncludeSwitches(t *testing.T) {
	var scope interfaces.SearchSchemaScope
	if err := json.Unmarshal([]byte(`{"include_object_types":false,"include_action_types":false,"include_metric_types":true,"concept_groups":["g"],"x":1}`), &scope); err != nil {
		t.Fatal(err)
	}
	if scope.ExtraFlags["include_action_types"] || !scope.ExtraFlags["include_metric_types"] || len(scope.ExtraFlags) != 2 {
		t.Fatalf("ExtraFlags = %#v", scope.ExtraFlags)
	}
	if scope.IncludeObjectTypes == nil || *scope.IncludeObjectTypes || len(scope.ConceptGroups) != 1 {
		t.Fatalf("core fields = %+v", scope)
	}
}
