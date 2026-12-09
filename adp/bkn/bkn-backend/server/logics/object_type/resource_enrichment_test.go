// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func resourceSearchEntry(otID, resourceID string) map[string]any {
	return map[string]any{
		"id":     otID,
		"name":   otID,
		"kn_id":  "kn1",
		"branch": interfaces.MAIN_BRANCH,
		"_score": 1.0,
		"data_source": map[string]any{
			"type": interfaces.DATA_SOURCE_TYPE_RESOURCE,
			"id":   resourceID,
		},
		"data_properties": []any{
			map[string]any{
				"name":         "code",
				"type":         "string",
				"mapped_field": map[string]any{"name": "code"},
			},
		},
	}
}

func vegaResource(id string) *interfaces.VegaResource {
	return &interfaces.VegaResource{
		ID:   id,
		Name: id + " name",
		SchemaDefinition: []*interfaces.Property{
			{Name: "code", DisplayName: id + " code", Type: "string"},
		},
	}
}

func newResourceSearchService(t *testing.T, visible []string, entries []map[string]any) (*objectTypeService, *bmock.MockVegaBackendService) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return(visible, nil).AnyTimes()
	ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(allowAllPermissionResources).AnyTimes()
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
		Return(&interfaces.DatasetQueryResponse{Entries: entries}, nil)
	return &objectTypeService{
		appSetting: &common.AppSetting{},
		vbs:        vbs,
		ps:         ps,
		ota:        ota,
	}, vbs
}

func searchQuery() *interfaces.ConceptsQuery {
	return &interfaces.ConceptsQuery{KNID: "kn1", Branch: interfaces.MAIN_BRANCH, Limit: 10}
}

func assertEnrichedFrom(t *testing.T, objectType *interfaces.ObjectType, resourceID string) {
	t.Helper()
	if objectType.DataSource.Name != resourceID+" name" {
		t.Fatalf("%s data source name = %q, want it from %s", objectType.OTID, objectType.DataSource.Name, resourceID)
	}
	if got := objectType.DataProperties[0].MappedField.DisplayName; got != resourceID+" code" {
		t.Fatalf("%s mapped field display name = %q", objectType.OTID, got)
	}
	if len(objectType.DataProperties[0].ConditionOperations) == 0 {
		t.Fatalf("%s condition operations were not derived", objectType.OTID)
	}
}

func assertNotEnriched(t *testing.T, objectType *interfaces.ObjectType) {
	t.Helper()
	if objectType.DataSource.Name != "" || objectType.DataProperties[0].ConditionOperations != nil {
		t.Fatalf("%s was enriched without a resource: %#v", objectType.OTID, objectType.DataSource)
	}
}

func TestSearchObjectTypesReadsResourcesInOneBatch(t *testing.T) {
	service, vbs := newResourceSearchService(t, []string{"ot1", "ot2", "ot3"}, []map[string]any{
		resourceSearchEntry("ot1", "r1"),
		resourceSearchEntry("ot2", "r2"),
		resourceSearchEntry("ot3", "r1"),
	})
	// One read for all hits, each resource asked for once; no single reads at all.
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1", "r2"}, false).
		Return([]*interfaces.VegaResource{vegaResource("r2"), vegaResource("r1")}, nil).Times(1)

	resp, err := service.SearchObjectTypes(context.Background(), searchQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(resp.Entries))
	}
	for i, want := range []struct{ otID, resourceID string }{{"ot1", "r1"}, {"ot2", "r2"}, {"ot3", "r1"}} {
		objectType := resp.Entries[i]
		if objectType.OTID != want.otID {
			t.Fatalf("entry %d = %s, want %s", i, objectType.OTID, want.otID)
		}
		assertEnrichedFrom(t, objectType, want.resourceID)
		if objectType.Score == nil || *objectType.Score != 1.0 {
			t.Fatalf("%s score = %v", objectType.OTID, objectType.Score)
		}
	}
}

func TestSearchObjectTypesFallsBackToSingleReadsWhenBatchIsRefused(t *testing.T) {
	service, vbs := newResourceSearchService(t, []string{"ot1", "ot2"}, []map[string]any{
		resourceSearchEntry("ot1", "r1"),
		resourceSearchEntry("ot2", "r2"),
	})
	// Vega refuses the whole batch when one resource is not viewable; the rest must still enrich.
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1", "r2"}, false).Return(nil, errors.New("GetResourcesByIDs returned HTTP 403"))
	vbs.EXPECT().GetResourceByID(gomock.Any(), "r1").Return(nil, errors.New("GetResourceByID returned HTTP 403"))
	vbs.EXPECT().GetResourceByID(gomock.Any(), "r2").Return(vegaResource("r2"), nil)

	resp, err := service.SearchObjectTypes(context.Background(), searchQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(resp.Entries))
	}
	assertNotEnriched(t, resp.Entries[0])
	assertEnrichedFrom(t, resp.Entries[1], "r2")
}

func TestSearchObjectTypesLeavesMissingResourceUnenriched(t *testing.T) {
	service, vbs := newResourceSearchService(t, []string{"ot1", "ot2"}, []map[string]any{
		resourceSearchEntry("ot1", "gone"),
		resourceSearchEntry("ot2", "r2"),
	})
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"gone", "r2"}, false).
		Return([]*interfaces.VegaResource{vegaResource("r2")}, nil)

	resp, err := service.SearchObjectTypes(context.Background(), searchQuery())
	if err != nil {
		t.Fatal(err)
	}
	assertNotEnriched(t, resp.Entries[0])
	assertEnrichedFrom(t, resp.Entries[1], "r2")
}

func TestFetchObjectTypeResourcesSplitsLargeBatches(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{vbs: vbs}

	total := vegaResourceBatchSize*2 + 7
	var batchSizes []int
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), gomock.Any(), false).DoAndReturn(
		func(_ context.Context, ids []string, _ bool) ([]*interfaces.VegaResource, error) {
			batchSizes = append(batchSizes, len(ids))
			out := make([]*interfaces.VegaResource, 0, len(ids))
			for _, id := range ids {
				out = append(out, vegaResource(id))
			}
			return out, nil
		}).Times(3)

	objectTypes := make([]*interfaces.ObjectType, 0, total)
	for i := 0; i < total; i++ {
		objectTypes = append(objectTypes, &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: fmt.Sprintf("r%d", i)},
		}})
	}
	resources := service.fetchObjectTypeResources(context.Background(), objectTypes)
	if len(resources) != total {
		t.Fatalf("resources = %d, want %d", len(resources), total)
	}
	if fmt.Sprint(batchSizes) != fmt.Sprint([]int{vegaResourceBatchSize, vegaResourceBatchSize, 7}) {
		t.Fatalf("batch sizes = %v", batchSizes)
	}
}

func TestFetchObjectTypeResourcesSkipsUnboundObjectTypes(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl) // any Vega call fails the test
	service := &objectTypeService{vbs: vbs}

	resources := service.fetchObjectTypeResources(context.Background(), []*interfaces.ObjectType{
		nil,
		{},
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE}}},
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{DataSource: &interfaces.ResourceInfo{Type: "data_view", ID: "dv1"}}},
	})
	if len(resources) != 0 {
		t.Fatalf("resources = %v, want none", resources)
	}
}

func TestEnrichObjectTypeIndexStatusesKeepsSummaryEnrichmentLightweight(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{vbs: vbs}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1",
		DataSource: &interfaces.ResourceInfo{
			ID: "r1", Name: "Stored resource name", Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
		},
	}}
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1"}, false).Return(nil, errors.New("batch failed"))
	vbs.EXPECT().GetResourceByID(gomock.Any(), "r1").Return(nil, errors.New("resource read failed"))

	service.enrichObjectTypeIndexStatuses(context.Background(), []*interfaces.ObjectType{objectType})

	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateUnknown {
		t.Fatalf("index status = %#v, want unknown", objectType.IndexStatus)
	}
	if objectType.DataSourceMetadataUnavailable {
		t.Fatal("summary status enrichment must not set the detail metadata marker")
	}
	if objectType.DataSource.Name != "Stored resource name" {
		t.Fatalf("resource name = %q, want the stored summary value", objectType.DataSource.Name)
	}
}

func TestEnrichObjectTypeIndexStatusesSkipsDetailEnrichmentAfterSuccessfulRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{vbs: vbs}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1",
		DataSource: &interfaces.ResourceInfo{
			ID: "r1", Name: "Stored resource name", Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
		},
		DataProperties: []*interfaces.DataProperty{{
			Name: "summary", MappedField: &interfaces.Field{Name: "summary"},
		}},
	}}
	resource := &interfaces.VegaResource{
		ID:               "r1",
		Name:             "Live resource name",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		SchemaDefinition: []*interfaces.Property{{
			Name: "summary", DisplayName: "Live summary", Type: "text",
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Keyword}},
		}},
	}
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1"}, false).
		Return([]*interfaces.VegaResource{resource}, nil)

	service.enrichObjectTypeIndexStatuses(context.Background(), []*interfaces.ObjectType{objectType})

	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateAvailable {
		t.Fatalf("index status = %#v, want available", objectType.IndexStatus)
	}
	if objectType.DataSource.Name != "Stored resource name" {
		t.Fatalf("resource name = %q, want the stored summary value", objectType.DataSource.Name)
	}
	if objectType.DataSourceMetadataUnavailable {
		t.Fatal("summary status enrichment must not set the detail metadata marker")
	}
	if objectType.DataProperties[0].ConditionOperations != nil {
		t.Fatalf("condition operations = %v, want no summary detail enrichment",
			objectType.DataProperties[0].ConditionOperations)
	}
	if objectType.DataProperties[0].IndexFeatures != nil {
		t.Fatalf("index features = %#v, want no summary detail enrichment",
			objectType.DataProperties[0].IndexFeatures)
	}
}

func TestProcessObjectTypeDetailsProjectsVegaIndexStatusAndConfiguredFeatures(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID:       "ot1",
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "r1"},
			DataProperties: []*interfaces.DataProperty{
				{Name: "summary", MappedField: &interfaces.Field{Name: "summary"}},
				{Name: "embedding", MappedField: &interfaces.Field{Name: "embedding"}},
			},
		},
	}
	resource := &interfaces.VegaResource{
		ID:               "r1",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusReadOnly,
		SchemaDefinition: []*interfaces.Property{
			{Name: "summary", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Keyword}}},
			{Name: "fulltext_summary", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Fulltext, RefProperty: "summary"}}},
			{Name: "embedding", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Vector}}},
		},
	}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"r1": {resource: resource},
	}); err != nil {
		t.Fatal(err)
	}
	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateAvailable ||
		objectType.IndexStatus.SourceStatus != interfaces.ResourceLocalIndexStatusReadOnly {
		t.Fatalf("index status = %#v, want available with readonly source status", objectType.IndexStatus)
	}
	encoded, err := json.Marshal(objectType)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "index_available") {
		t.Fatalf("legacy index_available must not be returned: %s", encoded)
	}
	summaryFeatures := objectType.DataProperties[0].IndexFeatures
	if len(summaryFeatures) != 2 || summaryFeatures[0].Type != interfaces.FieldFeatureType_Keyword ||
		summaryFeatures[1].Type != interfaces.FieldFeatureType_Fulltext || !*summaryFeatures[0].Available || !*summaryFeatures[1].Available {
		t.Fatalf("summary features = %#v", summaryFeatures)
	}
	embeddingFeatures := objectType.DataProperties[1].IndexFeatures
	if len(embeddingFeatures) != 1 || embeddingFeatures[0].Type != interfaces.FieldFeatureType_Vector || !*embeddingFeatures[0].Available {
		t.Fatalf("embedding features = %#v", embeddingFeatures)
	}
}

func TestProcessObjectTypeDetailsKeepsConfiguredFeaturesWhenIndexIsUnavailable(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "r1"},
		DataProperties: []*interfaces.DataProperty{{Name: "summary", MappedField: &interfaces.Field{Name: "summary"}}},
	}}
	resource := &interfaces.VegaResource{
		ID: "r1", LocalIndexStatus: interfaces.ResourceLocalIndexStatusStale,
		SchemaDefinition: []*interfaces.Property{{Name: "summary", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Fulltext}}}},
	}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"r1": {resource: resource},
	}); err != nil {
		t.Fatal(err)
	}
	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateUnavailable ||
		objectType.IndexStatus.SourceStatus != interfaces.ResourceLocalIndexStatusStale {
		t.Fatalf("index status = %#v, want unavailable with stale source status", objectType.IndexStatus)
	}
	features := objectType.DataProperties[0].IndexFeatures
	if len(features) != 1 || features[0].Available == nil || *features[0].Available {
		t.Fatalf("unavailable feature should remain configured and false, got %#v", features)
	}
}

func TestProcessObjectTypeDetailsDoesNotTurnVegaFailureIntoUnavailable(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "r1"},
	}}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"r1": {err: errors.New("vega timed out")},
	}); err != nil {
		t.Fatal(err)
	}
	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateUnknown {
		t.Fatalf("index status = %#v, want unknown", objectType.IndexStatus)
	}
}

func TestProcessObjectTypeDetailsMarksMissingResourceWithoutMetadataFailure(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "deleted-r1"},
	}}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{}); err != nil {
		t.Fatal(err)
	}
	if objectType.IndexStatus == nil || objectType.IndexStatus.State != interfaces.ObjectTypeIndexStateResourceMissing {
		t.Fatalf("index status = %#v, want resource_missing", objectType.IndexStatus)
	}
	if objectType.DataSourceMetadataUnavailable {
		t.Fatal("a missing resource is a known answer, not unavailable metadata")
	}
}

// Issue #1755: reuse Vega counts without exposing totals to restricted readers.
func TestObjectTypeRowCounts(t *testing.T) {
	for _, tc := range []struct {
		name, kind                               string
		count, stamp                             int64
		query, missing, policyError, proxyDenied bool
		want                                     bool
	}{
		{name: "exact", kind: "true", count: 9007199254740993, stamp: 100, query: true, want: true},
		{name: "zero", kind: "true", stamp: 100, query: true, want: true},
		{name: "missing", missing: true},
		{name: "untimestamped", count: 8},
		{name: "negative", count: -1, stamp: 100},
		{name: "view only", kind: "true", count: 8, stamp: 100},
		{name: "filtered", kind: "in", count: 8, stamp: 100, query: true},
		{name: "denied rows", kind: "false", count: 8, stamp: 100, query: true},
		{name: "missing policy", count: 8, stamp: 100, query: true},
		{name: "policy failure", count: 8, stamp: 100, query: true, policyError: true},
		{name: "proxy binding denied", count: 8, stamp: 100, query: true, proxyDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ps := bmock.NewMockPermissionService(ctrl)
			svc := &objectTypeService{ps: ps}
			ot := boundObjectType("ot1", "r1", "main")
			ot.RowCount, ot.RowCountTime = &tc.count, &tc.stamp
			resource := vegaResource("r1")
			if !tc.missing {
				resource.RowCount, resource.RowCountTime = &tc.count, &tc.stamp
			}
			lookup := vegaResourceLookup{resource: resource}
			if tc.proxyDenied {
				lookup.proxyChildren = map[string]struct{}{}
				lookup.err = errors.New("binding denied")
			}
			if !tc.missing && tc.count >= 0 && tc.stamp > 0 && !tc.proxyDenied {
				ops := []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}
				if tc.query {
					ops = append(ops, interfaces.OPERATION_TYPE_QUERY_DATA)
				}
				ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{"kn1/ot1"}, gomock.Nil()).Return(map[string]interfaces.PermissionResourceOps{"kn1/ot1": {ResourceID: "kn1/ot1", Operations: ops}}, nil)
				var decisions []interfaces.RowFilterDecisionEntry
				if tc.kind != "" {
					decisions = append(decisions, interfaces.RowFilterDecisionEntry{ObjectTypeRef: "kn1/ot1", Predicate: interfaces.RowFilterPredicate{Kind: tc.kind}})
				}
				var err error
				if tc.policyError {
					err = errors.New("policy unavailable")
				}
				ps.EXPECT().ResolveRowFilters(gomock.Any(), []string{"kn1/ot1"}).Return(decisions, err)
			}
			svc.enrichObjectTypeRowCounts(readerContext(), []*interfaces.ObjectType{nil, ot}, map[string]vegaResourceLookup{"r1": lookup})
			if tc.want {
				if ot.RowCount == nil || *ot.RowCount != tc.count || ot.RowCountTime == nil || *ot.RowCountTime != tc.stamp {
					t.Fatalf("count/time = %v/%v", ot.RowCount, ot.RowCountTime)
				}
			} else if ot.RowCount != nil || ot.RowCountTime != nil {
				t.Fatalf("restricted or missing count exposed: %#v", ot)
			}
		})
	}
}

func TestObjectTypeListAndSearchReuseCountResourceBatch(t *testing.T) {
	for _, summary := range []bool{false, true} {
		t.Run(fmt.Sprint("summary=", summary), func(t *testing.T) {
			var svc *objectTypeService
			var vbs *bmock.MockVegaBackendService
			if summary {
				ctrl := gomock.NewController(t)
				vbs = bmock.NewMockVegaBackendService(ctrl)
				svc = &objectTypeService{vbs: vbs, ps: bmock.NewMockPermissionService(ctrl)}
			} else {
				svc, vbs = newResourceSearchService(t, []string{"ot1"}, []map[string]any{resourceSearchEntry("ot1", "r1")})
			}
			resource := vegaResource("r1")
			count, stamp := int64(0), int64(100)
			resource.RowCount, resource.RowCountTime = &count, &stamp
			vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1"}, false).Return([]*interfaces.VegaResource{resource}, nil).Times(1)
			ps := svc.ps.(*bmock.MockPermissionService)
			ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE, []string{"kn1/ot1"}, gomock.Nil()).Return(map[string]interfaces.PermissionResourceOps{"kn1/ot1": {ResourceID: "kn1/ot1", Operations: []string{interfaces.OPERATION_TYPE_QUERY_DATA}}}, nil)
			ps.EXPECT().ResolveRowFilters(gomock.Any(), []string{"kn1/ot1"}).Return([]interfaces.RowFilterDecisionEntry{{ObjectTypeRef: "kn1/ot1", Predicate: interfaces.RowFilterPredicate{Kind: "true"}}}, nil)
			var ot *interfaces.ObjectType
			if summary {
				ot = boundObjectType("ot1", "r1", "main")
				svc.enrichObjectTypeIndexStatuses(readerContext(), []*interfaces.ObjectType{ot})
			} else {
				result, err := svc.SearchObjectTypes(readerContext(), searchQuery())
				if err != nil {
					t.Fatal(err)
				}
				ot = result.Entries[0]
			}
			encoded, err := json.Marshal(ot)
			if err != nil || !strings.Contains(string(encoded), `"row_count":0`) || !strings.Contains(string(encoded), `"row_count_time":100`) {
				t.Fatalf("response = %s, %v", encoded, err)
			}
		})
	}
}

func TestObjectTypeRowCountsBatchesPolicies(t *testing.T) {
	ctrl := gomock.NewController(t)
	ps := bmock.NewMockPermissionService(ctrl)
	svc := &objectTypeService{ps: ps}
	var objects []*interfaces.ObjectType
	resources := map[string]vegaResourceLookup{}
	count, stamp := int64(1), int64(100)
	for i := range 101 {
		id := fmt.Sprint(i)
		objects = append(objects, boundObjectType(id, id, "main"))
		resources[id] = vegaResourceLookup{resource: &interfaces.VegaResource{RowCount: &count, RowCountTime: &stamp}}
	}
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Nil()).DoAndReturn(func(_ context.Context, _ string, refs []string, _ []string) (map[string]interfaces.PermissionResourceOps, error) {
		ops := map[string]interfaces.PermissionResourceOps{}
		for _, ref := range refs {
			ops[ref] = interfaces.PermissionResourceOps{ResourceID: ref, Operations: []string{interfaces.OPERATION_TYPE_QUERY_DATA}}
		}
		return ops, nil
	}).AnyTimes()
	calls := 0
	ps.EXPECT().ResolveRowFilters(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, refs []string) ([]interfaces.RowFilterDecisionEntry, error) {
		calls++
		if len(refs) > 100 {
			return nil, errors.New("policy batch too large")
		}
		var entries []interfaces.RowFilterDecisionEntry
		for _, ref := range refs {
			entries = append(entries, interfaces.RowFilterDecisionEntry{ObjectTypeRef: ref, Predicate: interfaces.RowFilterPredicate{Kind: "true"}})
		}
		return entries, nil
	}).AnyTimes()
	svc.enrichObjectTypeRowCounts(readerContext(), objects, resources)
	if calls != 2 {
		t.Fatalf("policy calls = %d, want 2", calls)
	}
	for _, ot := range objects {
		if ot.RowCount == nil || *ot.RowCount != count {
			t.Fatalf("missing count for %s", ot.OTID)
		}
	}
}

// #3365: a field the bound resource cannot filter on is said so on the property, and the
// comparisons its type would offer are not; index operators read their own index fields and stay.
func TestProcessObjectTypeDetailsProjectsResourceFilterability(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	stale := true
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID:       "ot1",
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "r1"},
			DataProperties: []*interfaces.DataProperty{
				{Name: "code", Type: "string", MappedField: &interfaces.Field{Name: "code"}},
				// A stored definition may carry a value an earlier response had; it is not kept.
				{Name: "claim_value", Type: "json", MappedField: &interfaces.Field{Name: "claim_value"}, Filterable: &stale},
				{Name: "status", Type: "string", MappedField: &interfaces.Field{Name: "status"}},
				{Name: "summary", Type: "string", MappedField: &interfaces.Field{Name: "summary"}},
				{Name: "legacy", Type: "string", MappedField: &interfaces.Field{Name: "legacy"}},
				{Name: "body", Type: "text", MappedField: &interfaces.Field{Name: "body"}},
			},
		},
	}
	filterable, unfilterable := true, false
	resource := &interfaces.VegaResource{
		ID:               "r1",
		Category:         interfaces.ResourceCategoryDataset,
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "code", Type: "string", Filterable: &filterable},
			{Name: "claim_value", Type: "json", Filterable: &unfilterable},
			{Name: "status", Type: "string", Filterable: &unfilterable},
			{Name: "summary", Type: "string", Filterable: &unfilterable,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Fulltext}}},
			// An older vega-backend sends no switch at all.
			{Name: "legacy", Type: "string"},
			// Compared through its keyword subfield in the index, as Cypher and vega-backend do.
			{Name: "body", Type: "text", Filterable: &unfilterable,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Keyword}}},
		},
	}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"r1": {resource: resource},
	}); err != nil {
		t.Fatal(err)
	}
	props := objectType.DataProperties
	if props[0].Filterable == nil || !*props[0].Filterable || len(props[0].ConditionOperations) == 0 {
		t.Errorf("code: filterable = %v, ops = %v, want filterable with its comparisons", props[0].Filterable, props[0].ConditionOperations)
	}
	if props[1].Filterable == nil || *props[1].Filterable || len(props[1].ConditionOperations) != 0 {
		t.Errorf("claim_value: filterable = %v, ops = %v, want not filterable and no operators", props[1].Filterable, props[1].ConditionOperations)
	}
	if props[2].Filterable == nil || *props[2].Filterable || len(props[2].ConditionOperations) != 0 {
		t.Errorf("status: filterable = %v, ops = %v, want the type's comparisons dropped", props[2].Filterable, props[2].ConditionOperations)
	}
	if props[3].Filterable == nil || *props[3].Filterable || fmt.Sprint(props[3].ConditionOperations) != fmt.Sprint(interfaces.DSL_TEXT_OPS) {
		t.Errorf("summary: filterable = %v, ops = %v, want only its full-text operators %v",
			props[3].Filterable, props[3].ConditionOperations, interfaces.DSL_TEXT_OPS)
	}
	if props[4].Filterable != nil || len(props[4].ConditionOperations) == 0 {
		t.Errorf("legacy: filterable = %v, ops = %v, want it absent and the type's comparisons kept", props[4].Filterable, props[4].ConditionOperations)
	}
	if props[5].Filterable == nil || !*props[5].Filterable ||
		fmt.Sprint(props[5].ConditionOperations) != fmt.Sprint(interfaces.DSL_KEYWORD_OPS) {
		t.Errorf("body: filterable = %v, ops = %v, want filterable through its keyword subfield with only %v",
			props[5].Filterable, props[5].ConditionOperations, interfaces.DSL_KEYWORD_OPS)
	}
	encoded, err := json.Marshal(props[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"filterable":false`) {
		t.Errorf("claim_value encodes as %s, want filterable false on the wire", encoded)
	}
}

// A table is read from its data source by Cypher, where a text field whose own
// switch is off is refused even with a keyword subfield in its index; the detail
// says so too. The index's keyword operators stay listed.
func TestProcessObjectTypeDetailsKeepsATableTextFieldUnfilterable(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID:       "ot1",
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "r1"},
			DataProperties: []*interfaces.DataProperty{
				{Name: "body", Type: "text", MappedField: &interfaces.Field{Name: "body"}},
			},
		},
	}
	unfilterable := false
	resource := &interfaces.VegaResource{
		ID:               "r1",
		Category:         "table",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "body", Type: "text", Filterable: &unfilterable,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.FieldFeatureType_Keyword}}},
		},
	}

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"r1": {resource: resource},
	}); err != nil {
		t.Fatal(err)
	}
	body := objectType.DataProperties[0]
	if body.Filterable == nil || *body.Filterable ||
		fmt.Sprint(body.ConditionOperations) != fmt.Sprint(interfaces.DSL_KEYWORD_OPS) {
		t.Errorf("body: filterable = %v, ops = %v, want not filterable with the index's %v",
			body.Filterable, body.ConditionOperations, interfaces.DSL_KEYWORD_OPS)
	}
}

// A knn in an object type search picks its neighbours among the object types the caller may see
// and, when concept groups are asked for, among the groups' members (#3404).
func TestSearchObjectTypesScopesKnnToVisibleGroupMembers(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	cga := bmock.NewMockConceptGroupAccess(ctrl)
	mfs := bmock.NewMockModelFactoryService(ctrl)
	ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return([]string{"ot1", "ot2", "ot3"}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(allowAllPermissionResources).AnyTimes()
	mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{}, nil)
	mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), []string{"订单"}).
		Return([]*cond.VectorResp{{Vector: []float32{0.1}}}, nil)
	cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
	cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"cg1"},
		interfaces.MODULE_TYPE_OBJECT_TYPE).Return([]string{"ot2"}, nil)

	var knnFilters []map[string]any
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			outer, _ := params.FilterCondition["sub_conditions"].([]map[string]any)
			if len(outer) == 2 {
				knnFilters, _ = outer[0]["sub_conditions"].([]map[string]any)
			}
			return &interfaces.DatasetQueryResponse{}, nil
		})

	service := &objectTypeService{
		appSetting: &common.AppSetting{ServerSetting: common.ServerSetting{DefaultSmallModelEnabled: true}},
		vbs:        vbs, ps: ps, ota: ota, cga: cga, mfs: mfs,
	}
	query := searchQuery()
	query.ConceptGroups = []string{"cg1"}
	query.ActualCondition = &cond.CondCfg{Field: "*", Operation: cond.OperationKNN, Value: "订单",
		ValueFrom: cond.ValueFrom_Const, RemainCfg: map[string]any{"limit_key": "k", "limit_value": 1}}
	if _, err := service.SearchObjectTypes(context.Background(), query); err != nil {
		t.Fatal(err)
	}

	want := []map[string]any{
		{"field": "id", "operation": "in", "value": []string{"ot1", "ot2", "ot3"}, "value_from": "const"},
		{"field": "id", "operation": "in", "value": []string{"ot2"}, "value_from": "const"},
	}
	if fmt.Sprint(knnFilters) != fmt.Sprint(want) {
		t.Fatalf("knn filters = %v, want the visible IDs then the group members", knnFilters)
	}
}
