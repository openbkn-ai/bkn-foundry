// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

// allowPropertyDocuments lets a test about object type documents ignore the property documents
// written after them; the tests below cover those.
func allowPropertyDocuments(vbs *bmock.MockVegaBackendService) {
	vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Cond(func(documents []interfaces.DatasetDocument) bool {
		return len(documents) > 0 && documents[0].Document["module_type"] == interfaces.MODULE_TYPE_DATA_PROPERTY
	})).Return(nil).AnyTimes()
}

func wideObjectType(otID, branch string) *interfaces.ObjectType {
	return &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: otID,
			DataProperties: []*interfaces.DataProperty{
				{Name: "vip_level", DisplayName: "会员等级", Comment: "客户的会员级别", Aliases: []string{"客户等级"}},
				{Name: "F017", Comment: "付款状态"},
				nil,
			},
		},
		KNID:       "kn1",
		Branch:     branch,
		UpdateTime: 42,
	}
}

func TestWritePropertyIndexReplacesTheDocumentsOfEachObjectType(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	var embedded []string
	embed := func(_ context.Context, texts []string) ([]*cond.VectorResp, error) {
		embedded = texts
		vectors := make([]*cond.VectorResp, len(texts))
		for i := range texts {
			vectors[i] = &cond.VectorResp{Vector: []float32{float32(i)}}
		}
		return vectors, nil
	}

	gomock.InOrder(
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(),
			propertyDocumentsFilter("kn1", interfaces.MAIN_BRANCH, []string{"customer"})).Return(nil),
		vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, documents []interfaces.DatasetDocument) error {
				if len(documents) != 2 {
					t.Fatalf("documents = %d, want one per named data property", len(documents))
				}
				want := map[string]any{
					"_id":            "kn1-data_property-customer.vip_level-main",
					"module_type":    interfaces.MODULE_TYPE_DATA_PROPERTY,
					"id":             "customer.vip_level",
					"object_type_id": "customer",
					"kn_id":          "kn1",
					"branch":         interfaces.MAIN_BRANCH,
					"name":           "vip_level",
					"detail":         "会员等级\n客户等级",
					"comment":        "客户的会员级别",
					"update_time":    "1970-01-01T08:00:00.042+08:00",
					"_vector":        []float32{0},
				}
				if !reflect.DeepEqual(documents[0].Document, want) {
					t.Fatalf("document = %#v, want %#v", documents[0].Document, want)
				}
				if documents[0].ID != want["_id"] {
					t.Fatalf("document id = %s", documents[0].ID)
				}
				if documents[1].Document["detail"] != "" || documents[1].Document["comment"] != "付款状态" {
					t.Fatalf("coded property = %#v", documents[1].Document)
				}
				return nil
			}),
	)

	if err := WritePropertyIndex(context.Background(), vbs, embed,
		[]*interfaces.ObjectType{wideObjectType("customer", interfaces.MAIN_BRANCH)}); err != nil {
		t.Fatal(err)
	}
	want := []string{"vip_level\n会员等级\n客户等级\n客户的会员级别", "F017\n付款状态"}
	if !reflect.DeepEqual(embedded, want) {
		t.Fatalf("embedded = %q, want %q", embedded, want)
	}
}

// Without the default small model a property document carries no vector; a search finds it by
// full text.
func TestWritePropertyIndexWithoutModelWritesNoVector(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil)
	vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(2)).DoAndReturn(
		func(_ context.Context, documents []interfaces.DatasetDocument) error {
			for _, document := range documents {
				if _, ok := document.Document["_vector"]; ok {
					t.Fatalf("document carries a vector: %#v", document.Document)
				}
			}
			return nil
		})

	if err := WritePropertyIndex(context.Background(), vbs, nil,
		[]*interfaces.ObjectType{wideObjectType("customer", interfaces.MAIN_BRANCH)}); err != nil {
		t.Fatal(err)
	}
}

// An object type whose properties were all removed keeps none of its old documents.
func TestWritePropertyIndexDeletesWhatAnObjectTypeNoLongerHas(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(),
		propertyDocumentsFilter("kn1", interfaces.MAIN_BRANCH, []string{"empty"})).Return(nil)

	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "empty"},
		KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
	}
	if err := WritePropertyIndex(context.Background(), vbs, nil, []*interfaces.ObjectType{objectType}); err != nil {
		t.Fatal(err)
	}
}

// Each branch's object types are replaced within that branch.
func TestWritePropertyIndexGroupsByBranch(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	gomock.InOrder(
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(),
			propertyDocumentsFilter("kn1", interfaces.MAIN_BRANCH, []string{"a", "c"})).Return(nil),
		vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(4)).Return(nil),
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(),
			propertyDocumentsFilter("kn1", interfaces.DRAFT_BRANCH, []string{"b"})).Return(nil),
		vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(2)).Return(nil),
	)

	err := WritePropertyIndex(context.Background(), vbs, nil, []*interfaces.ObjectType{
		wideObjectType("a", interfaces.MAIN_BRANCH),
		wideObjectType("b", interfaces.DRAFT_BRANCH),
		wideObjectType("c", interfaces.MAIN_BRANCH),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWritePropertyIndexFailures(t *testing.T) {
	objectTypes := []*interfaces.ObjectType{wideObjectType("customer", interfaces.MAIN_BRANCH)}
	cases := map[string]struct {
		embed  EmbedFunc
		expect func(vbs *bmock.MockVegaBackendService)
	}{
		"delete fails": {
			expect: func(vbs *bmock.MockVegaBackendService) {
				vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(errors.New("down"))
			},
		},
		"embedding fails": {
			embed: func(context.Context, []string) ([]*cond.VectorResp, error) { return nil, errors.New("model down") },
		},
		"embedding returns too few vectors": {
			embed: func(context.Context, []string) ([]*cond.VectorResp, error) {
				return []*cond.VectorResp{{Vector: []float32{1}}}, nil
			},
		},
		"write fails": {
			expect: func(vbs *bmock.MockVegaBackendService) {
				vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil)
				vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Any()).Return(errors.New("down"))
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			vbs := bmock.NewMockVegaBackendService(ctrl)
			if tc.expect != nil {
				tc.expect(vbs)
			}
			if err := WritePropertyIndex(context.Background(), vbs, tc.embed, objectTypes); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestWritePropertyIndexPreservesExistingDocumentsWhenTimestampIsInvalid(t *testing.T) {
	t.Setenv("TZ", "UTC")
	vbs := bmock.NewMockVegaBackendService(gomock.NewController(t))
	objectType := wideObjectType("customer", interfaces.MAIN_BRANCH)
	objectType.UpdateTime = 253402300800000
	err := WritePropertyIndex(t.Context(), vbs, nil, []*interfaces.ObjectType{objectType})
	if err == nil || !strings.Contains(err.Error(), "update_time") {
		t.Fatalf("WritePropertyIndex error = %v, want an update_time error", err)
	}
}

func TestDeletePropertyIndexWithoutObjectTypesDoesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	if err := DeletePropertyIndex(context.Background(), vbs, "kn1", interfaces.MAIN_BRANCH, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPropertyDocumentIDs(t *testing.T) {
	got := PropertyDocumentIDs(wideObjectType("customer", interfaces.DRAFT_BRANCH))
	want := []string{"kn1-data_property-customer.vip_level-draft", "kn1-data_property-customer.F017-draft"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
}

// The document id is a path segment of the Vega write URL: a slash in it made Vega answer 404.
func TestPropertyDocumentIDsAreSinglePathSegments(t *testing.T) {
	for _, id := range PropertyDocumentIDs(wideObjectType("customer", interfaces.MAIN_BRANCH)) {
		if strings.Contains(id, "/") {
			t.Fatalf("document id %q holds a slash", id)
		}
	}
}

// propertySearchService answers the store and the authorization of a property search: the
// object types ot1..ot3 exist and visible are the ones the caller may see in detail.
func propertySearchService(t *testing.T, modelEnabled bool, visible ...string) (*objectTypeService,
	*bmock.MockVegaBackendService, *bmock.MockPermissionService, *bmock.MockModelFactoryService) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	ps := bmock.NewMockPermissionService(ctrl)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	mfs := bmock.NewMockModelFactoryService(ctrl)
	ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
		Return([]string{"ot1", "ot2", "ot3"}, nil)
	ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, resourceType string, ids, operations []string) (map[string]interfaces.PermissionResourceOps, error) {
			all, _ := allowAllPermissionResources(ctx, resourceType, ids, operations)
			matched := map[string]interfaces.PermissionResourceOps{}
			for _, otID := range visible {
				id := interfaces.KNChildResourceID("kn1", otID)
				if ops, ok := all[id]; ok {
					matched[id] = ops
				}
			}
			return matched, nil
		}).AnyTimes()
	service := &objectTypeService{
		appSetting: &common.AppSetting{ServerSetting: common.ServerSetting{DefaultSmallModelEnabled: modelEnabled}},
		vbs:        vbs, ps: ps, ota: ota, mfs: mfs,
	}
	return service, vbs, ps, mfs
}

func propertySearchQuery(otIDs ...string) *interfaces.PropertySearchQuery {
	return &interfaces.PropertySearchQuery{KNID: "kn1", Branch: interfaces.MAIN_BRANCH, Query: "客户等级",
		ObjectTypeIDs: otIDs, LimitPerObject: 8}
}

// searchedObjectType reads which object type one property search was scoped to, from the
// object_type_id condition next to the match.
func searchedObjectType(filter map[string]any) string {
	subs, _ := filter["sub_conditions"].([]map[string]any)
	for _, sub := range subs {
		if sub["field"] == "object_type_id" {
			return fmt.Sprint(sub["value"])
		}
	}
	return ""
}

// findKnn returns the knn condition of a converted filter, at any depth.
func findKnn(filter map[string]any) map[string]any {
	if filter["operation"] == "knn_vector" {
		return filter
	}
	subs, _ := filter["sub_conditions"].([]map[string]any)
	for _, sub := range subs {
		if knn := findKnn(sub); knn != nil {
			return knn
		}
	}
	return nil
}

// matchedFields lists the fields a converted filter full-text matches, at any depth.
func matchedFields(filter map[string]any) []string {
	fields := []string{}
	if filter["operation"] == "match" {
		matched, _ := filter["fields"].([]string)
		fields = append(fields, matched...)
	}
	subs, _ := filter["sub_conditions"].([]map[string]any)
	for _, sub := range subs {
		fields = append(fields, matchedFields(sub)...)
	}
	return fields
}

func TestSearchObjectTypePropertiesSearchesEachVisibleObjectTypeOnItsOwn(t *testing.T) {
	service, vbs, ps, mfs := propertySearchService(t, true, "ot1", "ot2")
	mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "m"}, nil)
	mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), []string{"客户等级"}).
		Return([]*cond.VectorResp{{Vector: []float32{0.5}}}, nil).Times(1)

	// The object types are searched at the same time.
	var mu sync.Mutex
	searched := map[string]bool{}
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			otID := searchedObjectType(params.FilterCondition)
			mu.Lock()
			searched[otID] = true
			mu.Unlock()
			knn := findKnn(params.FilterCondition)
			if knn == nil || knn["limit_value"] != 8 {
				t.Errorf("%s: knn = %#v, want k = limit_per_object", otID, knn)
			}
			if knn != nil && searchedObjectType(knn) != otID {
				t.Errorf("%s: knn is not scoped to the object type: %#v", otID, knn["sub_conditions"])
			}
			// With a vector the search is by meaning alone.
			if fields := matchedFields(params.FilterCondition); len(fields) != 0 {
				t.Errorf("%s: full text %v next to the knn", otID, fields)
			}
			if params.Paging.Limit != 8 {
				t.Errorf("%s: limit = %d", otID, params.Paging.Limit)
			}
			if otID == "ot2" {
				return &interfaces.DatasetQueryResponse{}, nil
			}
			return &interfaces.DatasetQueryResponse{Entries: []map[string]any{
				{"name": "vip_level", "_score": 0.9},
				{"name": "secret_grade", "_score": 0.8},
				{"name": "vip_level", "_score": 0.1},
			}}, nil
		}).Times(2)
	ps.EXPECT().FilterVisiblePropertyAccess(gomock.Any(), interfaces.KNChildResourceID("kn1", "ot1"),
		[]string{"vip_level", "secret_grade"}).Return([]string{"vip_level"}, nil)
	ps.EXPECT().FilterVisiblePropertyAccess(gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{}, nil).AnyTimes()

	// ot3 is not visible in detail and "missing" is not in the store: neither is searched.
	result, err := service.SearchObjectTypeProperties(context.Background(),
		propertySearchQuery("ot1", "ot2", "ot3", "missing", "ot1"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(searched, map[string]bool{"ot1": true, "ot2": true}) {
		t.Fatalf("searched = %v", searched)
	}
	want := []*interfaces.ObjectTypePropertyHits{{ObjectTypeID: "ot1",
		Properties: []*interfaces.PropertyHit{{Name: "vip_level", Score: 0.9}}}}
	if !reflect.DeepEqual(result.Entries, want) {
		t.Fatalf("entries = %#v, want only ot1 with the property the caller may see", result.Entries)
	}
	if !result.Semantic {
		t.Fatal("a search by the query vector is not marked semantic")
	}
}

// Without the default small model the search is full text only.
func TestSearchObjectTypePropertiesWithoutModelMatchesText(t *testing.T) {
	service, vbs, ps, _ := propertySearchService(t, false, "ot1")
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			if knn := findKnn(params.FilterCondition); knn != nil {
				t.Errorf("knn without a model: %#v", knn)
			}
			if fields := matchedFields(params.FilterCondition); !reflect.DeepEqual(fields, []string{"name", "detail", "comment"}) {
				t.Errorf("full text on %v, want name, detail and comment", fields)
			}
			return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"name": "vip_level", "_score": 2.5}}}, nil
		})
	ps.EXPECT().FilterVisiblePropertyAccess(gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"vip_level"}, nil)

	result, err := service.SearchObjectTypeProperties(context.Background(), propertySearchQuery("ot1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 1 || result.Entries[0].Properties[0].Name != "vip_level" {
		t.Fatalf("entries = %#v", result.Entries)
	}
	// Context Loader reads this to leave such object types whole.
	if result.Semantic {
		t.Fatal("a full text search is marked semantic")
	}
}

func TestSearchObjectTypePropertiesWithNothingVisibleSearchesNothing(t *testing.T) {
	service, _, _, _ := propertySearchService(t, true)
	result, err := service.SearchObjectTypeProperties(context.Background(), propertySearchQuery("ot1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 0 {
		t.Fatalf("entries = %#v", result.Entries)
	}
}

func TestSearchObjectTypePropertiesReportsAFailedSearch(t *testing.T) {
	service, vbs, _, _ := propertySearchService(t, false, "ot1")
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	if _, err := service.SearchObjectTypeProperties(context.Background(), propertySearchQuery("ot1")); err == nil {
		t.Fatal("want an error")
	}
}

// Property documents only narrow search_schema and the concept syncer rewrites missing ones, so a
// failure to write them leaves the object type write to succeed.
func TestInsertDatasetDataSurvivesAPropertyIndexFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{
		appSetting: &common.AppSetting{ServerSetting: common.ServerSetting{DefaultSmallModelEnabled: false}},
		vbs:        vbs,
	}
	vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Cond(func(documents []interfaces.DatasetDocument) bool {
		return len(documents) == 1 && documents[0].Document["module_type"] != interfaces.MODULE_TYPE_DATA_PROPERTY
	})).Return(nil)
	vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(errors.New("version conflict"))

	if err := service.InsertDatasetData(context.Background(), []*interfaces.ObjectType{wideObjectType("ot1", interfaces.MAIN_BRANCH)}); err != nil {
		t.Fatalf("InsertDatasetData = %v, want the object type written despite the property index", err)
	}
}
