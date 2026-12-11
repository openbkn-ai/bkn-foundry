// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func syncedObjectType(otID string, updateTime int64, properties ...string) *interfaces.ObjectType {
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: otID, OTName: otID},
		KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH, UpdateTime: updateTime,
	}
	for _, name := range properties {
		objectType.DataProperties = append(objectType.DataProperties, &interfaces.DataProperty{Name: name})
	}
	return objectType
}

func isModuleType(moduleType string) gomock.Matcher {
	return gomock.Cond(func(params *interfaces.ResourceDataQueryParams) bool {
		subs, _ := params.FilterCondition["sub_conditions"].([]map[string]any)
		for _, sub := range subs {
			if sub["field"] == "module_type" {
				return sub["value"] == moduleType
			}
		}
		return false
	})
}

// The object types whose own document is current get their property documents rewritten when
// those are missing, from an older version of the object type or written apart: an object type
// indexed before property documents existed, or one whose property write failed.
func TestConceptSyncerRewritesMissingAndStalePropertyDocuments(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	cs := &ConceptSyncer{appSetting: &common.AppSetting{}, ota: ota, vbs: vbs}

	inDB := map[string]*interfaces.ObjectType{
		"current": syncedObjectType("current", 10, "a"),
		"missing": syncedObjectType("missing", 10, "a"),
		"stale":   syncedObjectType("stale", 20, "a", "b"),
		"mixed":   syncedObjectType("mixed", 30, "a", "b"),
		"bare":    syncedObjectType("bare", 10),
	}
	ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(inDB, nil)
	objectEntries := []map[string]any{}
	for _, objectType := range inDB {
		objectEntries = append(objectEntries, map[string]any{"id": objectType.OTID, "update_time": objectType.UpdateTime})
	}
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_OBJECT_TYPE)).
		Return(&interfaces.DatasetQueryResponse{Entries: objectEntries}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_DATA_PROPERTY)).DoAndReturn(
		func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
			if !reflect.DeepEqual(params.OutputFields, []string{"object_type_id", "update_time"}) {
				t.Errorf("output fields = %v", params.OutputFields)
			}
			return &interfaces.DatasetQueryResponse{Entries: []map[string]any{
				{"object_type_id": "current", "update_time": float64(10)},
				{"object_type_id": "stale", "update_time": float64(19)},
				{"object_type_id": "stale", "update_time": float64(19)},
				{"object_type_id": "mixed", "update_time": float64(30)},
				{"object_type_id": "mixed", "update_time": float64(29)},
			}}, nil
		})
	var rewritten []string
	vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, filter map[string]any) error {
			subs := filter["sub_conditions"].([]map[string]any)
			rewritten = subs[len(subs)-1]["value"].([]string)
			return nil
		})
	vbs.EXPECT().WriteConceptDatasetDocuments(conceptSyncAccount(), gomock.Len(5)).Return(nil)

	_, needUpdate, _, err := cs.handleObjectTypes(context.Background(), "kn1", interfaces.MAIN_BRANCH)
	if err != nil {
		t.Fatal(err)
	}
	if needUpdate {
		t.Fatal("property documents do not change the network detail")
	}
	if want := []string{"missing", "mixed", "stale"}; !reflect.DeepEqual(rewritten, want) {
		t.Fatalf("rewritten = %v, want %v", rewritten, want)
	}
}

func TestConceptSyncerLeavesCurrentPropertyDocuments(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	cs := &ConceptSyncer{appSetting: &common.AppSetting{}, ota: ota, vbs: vbs}

	ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
		Return(map[string]*interfaces.ObjectType{"ot1": syncedObjectType("ot1", 10, "a")}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_OBJECT_TYPE)).
		Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "ot1", "update_time": int64(10)}}}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_DATA_PROPERTY)).
		Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{{"object_type_id": "ot1", "update_time": float64(10)}}}, nil)

	if _, _, _, err := cs.handleObjectTypes(context.Background(), "kn1", interfaces.MAIN_BRANCH); err != nil {
		t.Fatal(err)
	}
}

// A network without object types that have data properties reads no property documents.
func TestConceptSyncerSkipsPropertyReadWithoutProperties(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	cs := &ConceptSyncer{appSetting: &common.AppSetting{}, ota: ota, vbs: vbs}

	ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
		Return(map[string]*interfaces.ObjectType{"ot1": syncedObjectType("ot1", 10)}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_OBJECT_TYPE)).
		Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "ot1", "update_time": int64(10)}}}, nil)

	if _, _, _, err := cs.handleObjectTypes(context.Background(), "kn1", interfaces.MAIN_BRANCH); err != nil {
		t.Fatal(err)
	}
}

func TestConceptSyncerReportsAFailedPropertyRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	cs := &ConceptSyncer{appSetting: &common.AppSetting{}, ota: ota, vbs: vbs}

	ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).
		Return(map[string]*interfaces.ObjectType{"ot1": syncedObjectType("ot1", 10, "a")}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_OBJECT_TYPE)).
		Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "ot1", "update_time": int64(10)}}}, nil)
	vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), isModuleType(interfaces.MODULE_TYPE_DATA_PROPERTY)).
		Return(nil, errors.New("down"))

	if _, _, _, err := cs.handleObjectTypes(context.Background(), "kn1", interfaces.MAIN_BRANCH); err == nil {
		t.Fatal("want an error")
	}
}
