// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knsearch

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraLogger "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type stubPropertySearchBknBackend struct {
	stubSearchSchemaBknBackend
	resp  *interfaces.PropertySearchResp
	err   error
	knID  string
	reqs  []*interfaces.PropertySearchReq
	calls int
}

func (s *stubPropertySearchBknBackend) SearchObjectTypeProperties(_ context.Context, knID string,
	req *interfaces.PropertySearchReq) (*interfaces.PropertySearchResp, error) {
	s.calls++
	s.knID = knID
	s.reqs = append(s.reqs, req)
	return s.resp, s.err
}

// wideObjectType builds an object type with n data properties p01..pNN, each with a sample value
// and a permission, and p01 as its primary key.
func wideObjectType(id string, n int) *interfaces.KnSearchObjectType {
	objectType := &interfaces.KnSearchObjectType{
		ConceptID:            id,
		KeyProperties:        []string{"p01"},
		SampleData:           map[string]any{},
		EffectivePermissions: map[string]interfaces.PropertyAccessLevel{},
	}
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("p%02d", i)
		objectType.DataProperties = append(objectType.DataProperties, &interfaces.KnSearchDataProperty{Name: name})
		objectType.SampleData[name] = i
		objectType.EffectivePermissions[name] = interfaces.PropertyAccessFull
	}
	return objectType
}

func propertyNames(objectType *interfaces.KnSearchObjectType) []string {
	names := make([]string, 0, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		names = append(names, property.Name)
	}
	return names
}

func hits(objectTypeID string, names ...string) *interfaces.ObjectTypePropertyHits {
	entry := &interfaces.ObjectTypePropertyHits{ObjectTypeID: objectTypeID}
	for _, name := range names {
		entry.Properties = append(entry.Properties, &interfaces.PropertyHit{Name: name, Score: 1})
	}
	return entry
}

func TestNarrowWideObjectTypes_KeepsHitsAndPrimaryKeys(t *testing.T) {
	wide := wideObjectType("ot_wide", 25)
	narrow := wideObjectType("ot_narrow", 20)
	stub := &stubPropertySearchBknBackend{resp: &interfaces.PropertySearchResp{Semantic: true,
		Entries: []*interfaces.ObjectTypePropertyHits{hits("ot_wide", "p12", "p03")},
	}}
	service := &knSearchService{Logger: infraLogger.DefaultLogger()}

	withStubSearchSchemaBknBackend(stub, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "amount due",
			[]*interfaces.KnSearchObjectType{wide, narrow})
	})

	if stub.calls != 1 || stub.knID != "kn-001" {
		t.Fatalf("calls=%d knID=%q, want one call on kn-001", stub.calls, stub.knID)
	}
	req := stub.reqs[0]
	if req.Query != "amount due" || !stringSlicesEqual(req.ObjectTypeIDs, []string{"ot_wide"}) ||
		req.LimitPerObject != defaultRelevantPropertiesPerObjectType {
		t.Fatalf("request=%+v, want only the wide object type with limit %d", req, defaultRelevantPropertiesPerObjectType)
	}

	// Definition order, not hit order; the primary key stays.
	if got, want := propertyNames(wide), []string{"p01", "p03", "p12"}; !stringSlicesEqual(got, want) {
		t.Fatalf("data properties=%v, want %v", got, want)
	}
	if wide.DataPropertiesTotal != 25 || len(wide.OmittedDataProperties) != 22 ||
		wide.OmittedDataProperties[0] != "p02" || wide.OmittedDataProperties[21] != "p25" {
		t.Fatalf("total=%d omitted=%v, want 25 and p02..p25 without p03/p12",
			wide.DataPropertiesTotal, wide.OmittedDataProperties)
	}
	if len(wide.SampleData) != 3 || wide.SampleData["p12"] != 12 || wide.SampleData["p02"] != nil {
		t.Fatalf("sample data=%v, want only the kept properties", wide.SampleData)
	}
	if len(wide.EffectivePermissions) != 3 || wide.EffectivePermissions["p03"] != interfaces.PropertyAccessFull {
		t.Fatalf("effective permissions=%v, want only the kept properties", wide.EffectivePermissions)
	}

	if len(narrow.DataProperties) != 20 || narrow.OmittedDataProperties != nil || narrow.DataPropertiesTotal != 0 {
		t.Fatalf("object type with 20 properties was narrowed: %v / %v", propertyNames(narrow), narrow.OmittedDataProperties)
	}
}

func TestNarrowWideObjectTypes_LeavesEveryPropertyWhenSearchGivesNothing(t *testing.T) {
	cases := map[string]*stubPropertySearchBknBackend{
		"no hits":       {resp: &interfaces.PropertySearchResp{Semantic: true}},
		"other entries": {resp: &interfaces.PropertySearchResp{Semantic: true, Entries: []*interfaces.ObjectTypePropertyHits{hits("ot_other", "p02")}}},
		"search fails":  {err: errors.New("bkn-backend down")},
	}
	for name, stub := range cases {
		t.Run(name, func(t *testing.T) {
			wide := wideObjectType("ot_wide", 30)
			service := &knSearchService{Logger: infraLogger.DefaultLogger()}
			withStubSearchSchemaBknBackend(stub, func() {
				service.narrowWideObjectTypes(context.Background(), "kn-001", "q",
					[]*interfaces.KnSearchObjectType{wide})
			})
			if stub.calls != 1 {
				t.Fatalf("calls=%d, want 1", stub.calls)
			}
			if len(wide.DataProperties) != 30 || wide.OmittedDataProperties != nil ||
				len(wide.SampleData) != 30 || len(wide.EffectivePermissions) != 30 {
				t.Fatalf("object type was narrowed: %d properties, omitted %v", len(wide.DataProperties), wide.OmittedDataProperties)
			}
		})
	}
}

func TestNarrowWideObjectTypes_HitsCoveringEveryPropertyOmitNothing(t *testing.T) {
	wide := wideObjectType("ot_wide", 21)
	names := propertyNames(wide)
	stub := &stubPropertySearchBknBackend{resp: &interfaces.PropertySearchResp{Semantic: true,
		Entries: []*interfaces.ObjectTypePropertyHits{hits("ot_wide", names...)},
	}}
	service := &knSearchService{Logger: infraLogger.DefaultLogger()}
	withStubSearchSchemaBknBackend(stub, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "q", []*interfaces.KnSearchObjectType{wide})
	})
	if len(wide.DataProperties) != 21 || wide.OmittedDataProperties != nil || wide.DataPropertiesTotal != 0 {
		t.Fatalf("omitted=%v total=%d, want nothing omitted", wide.OmittedDataProperties, wide.DataPropertiesTotal)
	}
}

func TestNarrowWideObjectTypes_SkipsClientWithoutPropertySearch(t *testing.T) {
	wide := wideObjectType("ot_wide", 30)
	service := &knSearchService{Logger: infraLogger.DefaultLogger()}
	withStubSearchSchemaBknBackend(&stubSearchSchemaBknBackend{}, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "q", []*interfaces.KnSearchObjectType{wide})
	})
	if len(wide.DataProperties) != 30 || wide.OmittedDataProperties != nil {
		t.Fatalf("object type was narrowed without property search")
	}
}

func TestNarrowWideObjectTypes_NoWideObjectTypeMakesNoCall(t *testing.T) {
	stub := &stubPropertySearchBknBackend{}
	service := &knSearchService{Logger: infraLogger.DefaultLogger()}
	withStubSearchSchemaBknBackend(stub, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "q",
			[]*interfaces.KnSearchObjectType{wideObjectType("ot_a", 20), nil})
	})
	if stub.calls != 0 {
		t.Fatalf("calls=%d, want 0", stub.calls)
	}
}

// The deployment sets which object types are wide and how many relevant properties one keeps.
func TestNarrowWideObjectTypes_UsesDeploymentLimits(t *testing.T) {
	small := wideObjectType("ot_small", 6)
	stub := &stubPropertySearchBknBackend{resp: &interfaces.PropertySearchResp{Semantic: true,
		Entries: []*interfaces.ObjectTypePropertyHits{hits("ot_small", "p04")},
	}}
	service := &knSearchService{Logger: infraLogger.DefaultLogger(), FieldScope: config.KnConceptSearchConfig{
		WideObjectTypeProperties: 5, RelevantPropertiesPerObjectType: 3,
	}}
	withStubSearchSchemaBknBackend(stub, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "q", []*interfaces.KnSearchObjectType{small})
	})
	if stub.calls != 1 || stub.reqs[0].LimitPerObject != 3 {
		t.Fatalf("calls=%d request=%+v, want one call with limit 3", stub.calls, stub.reqs)
	}
	if got, want := propertyNames(small), []string{"p01", "p04"}; !stringSlicesEqual(got, want) {
		t.Fatalf("data properties=%v, want %v", got, want)
	}
}

func TestNormalizeSearchSchemaReq_FieldScope(t *testing.T) {
	for scope, want := range map[string]string{
		"":                            interfaces.FieldScopeAll,
		interfaces.FieldScopeAll:      interfaces.FieldScopeAll,
		interfaces.FieldScopeRelevant: interfaces.FieldScopeRelevant,
	} {
		req := &interfaces.SearchSchemaReq{Query: "q", KnID: "kn-001", FieldScope: scope}
		if _, _, err := NormalizeSearchSchemaReq(req); err != nil {
			t.Fatalf("field_scope=%q: %v", scope, err)
		}
		if req.FieldScope != want {
			t.Fatalf("field_scope=%q normalized to %q, want %q", scope, req.FieldScope, want)
		}
	}
	if _, _, err := NormalizeSearchSchemaReq(&interfaces.SearchSchemaReq{Query: "q", KnID: "kn-001", FieldScope: "some"}); err == nil {
		t.Fatalf("field_scope=some was accepted")
	}
}

func TestSearchSchema_FieldScope(t *testing.T) {
	for _, tc := range []struct {
		scope     string
		wantCalls int
		wantProps int
	}{
		{scope: "", wantCalls: 0, wantProps: 25},
		{scope: interfaces.FieldScopeAll, wantCalls: 0, wantProps: 25},
		{scope: interfaces.FieldScopeRelevant, wantCalls: 1, wantProps: 2},
	} {
		t.Run("scope="+tc.scope, func(t *testing.T) {
			stub := &stubPropertySearchBknBackend{resp: &interfaces.PropertySearchResp{Semantic: true,
				Entries: []*interfaces.ObjectTypePropertyHits{hits("ot_wide", "p07")},
			}}
			service := &knSearchService{
				Logger: infraLogger.DefaultLogger(),
				LocalSearch: &stubSearchSchemaLocalService{resp: &interfaces.KnSearchLocalResponse{
					ObjectTypes: []*interfaces.KnSearchObjectType{wideObjectType("ot_wide", 25)},
				}},
			}
			withStubSearchSchemaBknBackend(stub, func() {
				resp, err := service.SearchSchema(context.Background(), &interfaces.SearchSchemaReq{
					Query: "q", KnID: "kn-001", FieldScope: tc.scope,
				})
				if err != nil {
					t.Fatalf("SearchSchema returned error: %v", err)
				}
				if stub.calls != tc.wantCalls {
					t.Fatalf("property search calls=%d, want %d", stub.calls, tc.wantCalls)
				}
				objectType := resp.ObjectTypes[0].(map[string]any)
				if got := len(objectType["data_properties"].([]any)); got != tc.wantProps {
					t.Fatalf("data_properties=%d, want %d", got, tc.wantProps)
				}
				omitted, hasOmitted := objectType["omitted_data_properties"]
				if (tc.wantCalls == 1) != hasOmitted {
					t.Fatalf("omitted_data_properties present=%v, want %v", hasOmitted, tc.wantCalls == 1)
				}
				if hasOmitted && (len(omitted.([]any)) != 23 || fmt.Sprint(objectType["data_properties_total"]) != "25") {
					t.Fatalf("omitted=%v total=%v, want 23 and 25", omitted, objectType["data_properties_total"])
				}
			})
		})
	}
}

// Without the default small model the search matches words only, which misses most properties a
// question means but does not name: only an object type past the wider threshold is narrowed.
func TestNarrowWideObjectTypes_WordMatchesNarrowOnlyVeryWideObjectTypes(t *testing.T) {
	wide := wideObjectType("ot_wide", 30)
	veryWide := wideObjectType("ot_very_wide", 101)
	stub := &stubPropertySearchBknBackend{resp: &interfaces.PropertySearchResp{Entries: []*interfaces.ObjectTypePropertyHits{
		hits("ot_wide", "p02"), hits("ot_very_wide", "p02"),
	}}}
	service := &knSearchService{Logger: infraLogger.DefaultLogger()}
	withStubSearchSchemaBknBackend(stub, func() {
		service.narrowWideObjectTypes(context.Background(), "kn-001", "q",
			[]*interfaces.KnSearchObjectType{wide, veryWide})
	})

	if len(wide.DataProperties) != 30 || wide.OmittedDataProperties != nil {
		t.Fatalf("30 properties were narrowed on word matches: %v", propertyNames(wide))
	}
	if got := propertyNames(veryWide); !stringSlicesEqual(got, []string{"p01", "p02"}) ||
		veryWide.DataPropertiesTotal != 101 || len(veryWide.OmittedDataProperties) != 99 {
		t.Fatalf("101 properties: kept %v, total %d, omitted %d", got, veryWide.DataPropertiesTotal,
			len(veryWide.OmittedDataProperties))
	}
}

func TestWideObjectTypePropertiesWithoutVectors_DeploymentValue(t *testing.T) {
	cases := []struct {
		name string
		conf config.KnConceptSearchConfig
		want int
	}{
		{"default", config.KnConceptSearchConfig{}, 100},
		{"set", config.KnConceptSearchConfig{WideObjectTypePropertiesWithoutVectors: 60}, 60},
		// Matching words only never narrows more eagerly than matching meanings.
		{"below the semantic threshold", config.KnConceptSearchConfig{
			WideObjectTypeProperties: 40, WideObjectTypePropertiesWithoutVectors: 30}, 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := &knSearchService{FieldScope: tc.conf}
			if got := service.wideObjectTypePropertiesWithoutVectors(); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}
