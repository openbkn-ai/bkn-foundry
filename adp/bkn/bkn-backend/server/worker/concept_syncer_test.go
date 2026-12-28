// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func TestNewConceptSyncer(t *testing.T) {
	Convey("Test NewConceptSyncer", t, func() {
		appSetting := &common.AppSetting{}

		syncer1 := NewConceptSyncer(appSetting)
		syncer2 := NewConceptSyncer(appSetting)

		Convey("Should return singleton instance", func() {
			So(syncer1, ShouldNotBeNil)
			So(syncer2, ShouldEqual, syncer1)
		})
	})
}

func TestConceptSyncerGetDefaultModelCachesForSyncRound(t *testing.T) {
	ctrl := gomock.NewController(t)
	mfs := bmock.NewMockModelFactoryService(ctrl)
	model := &interfaces.SmallModel{ModelID: "model-1"}
	mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(model, nil).Times(2)
	cs := &ConceptSyncer{mfs: mfs}

	first, err := cs.getDefaultModel(context.Background())
	if err != nil {
		t.Fatalf("first getDefaultModel() error = %v", err)
	}
	second, err := cs.getDefaultModel(context.Background())
	if err != nil {
		t.Fatalf("second getDefaultModel() error = %v", err)
	}
	if first != model || second != model {
		t.Fatalf("cached model = %v, want %v", second, model)
	}

	cs.resetDefaultModelCache()
	if _, err := cs.getDefaultModel(context.Background()); err != nil {
		t.Fatalf("next-round getDefaultModel() error = %v", err)
	}
}

func TestConceptSyncerQueryAllDatasetEntriesUsesCursor(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	vbs := bmock.NewMockVegaBackendService(ctrl)
	cs := &ConceptSyncer{vbs: vbs}
	nextCursor := "cursor-1"
	filter := map[string]any{"field": "module_type"}

	gomock.InOrder(
		vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
				if params.Paging.Mode != "cursor" || params.Paging.Limit != 1000 || len(params.Sort) != 1 || params.Sort[0].Field != "id" {
					t.Fatalf("unexpected initial paging request: %#v", params)
				}
				return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "1"}}, Paging: &interfaces.ResourceDataPagingResult{NextCursor: &nextCursor}}, nil
			}),
		vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
				if params.Paging.Cursor != nextCursor {
					t.Fatalf("unexpected continuation request: %#v", params)
				}
				return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "2"}}}, nil
			}),
	)

	entries, err := cs.queryAllDatasetEntries(context.Background(), filter)
	if err != nil {
		t.Fatalf("queryAllDatasetEntries() error = %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("queryAllDatasetEntries() returned %d entries, want 2", len(entries))
	}
}

func TestConceptSyncer_handleKNs(t *testing.T) {
	Convey("Test handleKNs", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		kna := bmock.NewMockKNAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			kna:        kna,
			vbs:        vbs,
		}

		Convey("Success with no knowledge networks", func() {
			kna.EXPECT().GetAllKNs(ctx).Return([]*interfaces.KN{}, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			err := cs.handleKNs()
			So(err, ShouldBeNil)
		})

		Convey("Success with knowledge networks needing update", func() {
			knID := "kn1"
			branch := "main"
			kn := &interfaces.KN{
				KNID:       knID,
				KNName:     "test_kn",
				Branch:     branch,
				UpdateTime: time.Now().UnixMilli(),
			}

			ota := bmock.NewMockObjectTypeAccess(mockCtrl)
			rta := bmock.NewMockRelationTypeAccess(mockCtrl)
			ata := bmock.NewMockActionTypeAccess(mockCtrl)
			cga := bmock.NewMockConceptGroupAccess(mockCtrl)

			cs.ota = ota
			cs.rta = rta
			cs.ata = ata
			cs.cga = cga

			// handleKNs call order:
			// 1. GetAllKNs
			kna.EXPECT().GetAllKNs(ctx).Return([]*interfaces.KN{kn}, nil)
			// 2. getAllKNsFromDataset (internally calls QueryResourceData)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).Return(datasetResp, nil)
			// 3. handleKnowledgeNetwork calls several getAllXXXFromDatasetByKnID methods.
			// Each calls QueryResourceData.
			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).Return(datasetResp, nil).Times(4)

			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)

			kna.EXPECT().UpdateKNDetail(ctx, nil, knID, branch, gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.handleKNs()
			So(err, ShouldBeNil)
		})

		// Each branch of a network has its own concept document. Keyed by network id alone, one
		// branch's document hid the other's and that branch was rebuilt every round.
		Convey("Skips every branch whose concept document is current", func() {
			ota := bmock.NewMockObjectTypeAccess(mockCtrl)
			rta := bmock.NewMockRelationTypeAccess(mockCtrl)
			ata := bmock.NewMockActionTypeAccess(mockCtrl)
			cga := bmock.NewMockConceptGroupAccess(mockCtrl)
			cs.ota, cs.rta, cs.ata, cs.cga = ota, rta, ata, cga

			kns := []*interfaces.KN{
				{KNID: "kn1", Branch: "main", UpdateTime: 100},
				{KNID: "kn1", Branch: "dev", UpdateTime: 200},
			}
			kna.EXPECT().GetAllKNs(ctx).Return(kns, nil)
			docs := []map[string]any{
				{"id": "kn1", "branch": "main", "update_time": int64(100)},
				{"id": "kn1", "branch": "dev", "update_time": int64(200)},
			}
			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).
				DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
					if params.FilterCondition["field"] == "module_type" {
						return &interfaces.DatasetQueryResponse{Entries: docs}, nil
					}
					return &interfaces.DatasetQueryResponse{Entries: []map[string]any{}}, nil
				}).AnyTimes()
			for _, branch := range []string{"main", "dev"} {
				ota.EXPECT().GetAllObjectTypesByKnID(ctx, "kn1", branch).Return(map[string]*interfaces.ObjectType{}, nil)
				rta.EXPECT().GetAllRelationTypesByKnID(ctx, "kn1", branch).Return(map[string]*interfaces.RelationType{}, nil)
				ata.EXPECT().GetAllActionTypesByKnID(ctx, "kn1", branch).Return(map[string]*interfaces.ActionType{}, nil)
				cga.EXPECT().GetAllConceptGroupsByKnID(ctx, "kn1", branch).Return(map[string]*interfaces.ConceptGroup{}, nil)
			}
			// No UpdateKNDetail and no WriteDatasetDocument: gomock fails the test on either call.

			err := cs.handleKNs()
			So(err, ShouldBeNil)
		})

		Convey("Failed to get knowledge networks", func() {
			kna.EXPECT().GetAllKNs(ctx).Return(nil, errors.New("db error"))

			err := cs.handleKNs()
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to get knowledge networks from dataset", func() {
			kna.EXPECT().GetAllKNs(ctx).Return([]*interfaces.KN{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			err := cs.handleKNs()
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleKnowledgeNetwork(t *testing.T) {
	Convey("Test handleKnowledgeNetwork", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		kna := bmock.NewMockKNAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			kna:        kna,
			vbs:        vbs,
			ota:        ota,
			rta:        rta,
			ata:        ata,
			cga:        cga,
		}

		knID := "kn1"
		branch := "main"
		kn := &interfaces.KN{
			KNID:       knID,
			KNName:     "test_kn",
			Branch:     branch,
			UpdateTime: time.Now().UnixMilli(),
		}

		Convey("Success handling knowledge network", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil).Times(4)

			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)

			kna.EXPECT().UpdateKNDetail(ctx, nil, knID, branch, gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldBeNil)
		})

		Convey("No update needed", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil).Times(4)

			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)

			err := cs.handleKnowledgeNetwork(ctx, kn, false, nil)
			So(err, ShouldBeNil)
		})

		Convey("Failed to handle object types", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleObjectTypes(t *testing.T) {
	Convey("Test handleObjectTypes", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		cs := &ConceptSyncer{
			appSetting: appSetting,
			ota:        ota,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success handling object types", func() {
			objectTypes := map[string]*interfaces.ObjectType{
				"ot1": {
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(objectTypes, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			simpleItems, needUpdate, _, err := cs.handleObjectTypes(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(needUpdate, ShouldBeTrue)
			So(len(simpleItems), ShouldEqual, 1)
			So(simpleItems[0].OTID, ShouldEqual, "ot1")
			So(simpleItems[0].OTName, ShouldEqual, "object_type1")
		})

		Convey("Failed to get object types", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			_, _, _, err := cs.handleObjectTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleRelationTypes(t *testing.T) {
	Convey("Test handleRelationTypes", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			rta:        rta,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success handling relation types", func() {
			relationTypes := map[string]*interfaces.RelationType{
				"rt1": {
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:               "rt1",
						RTName:             "relation_type1",
						SourceObjectTypeID: "ot1",
						TargetObjectTypeID: "ot2",
					},
				},
			}

			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(relationTypes, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			simpleItems, needUpdate, _, err := cs.handleRelationTypes(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(needUpdate, ShouldBeTrue)
			So(len(simpleItems), ShouldEqual, 1)
			So(simpleItems[0].RTID, ShouldEqual, "rt1")
			So(simpleItems[0].SourceObjectTypeID, ShouldEqual, "ot1")
			So(simpleItems[0].TargetObjectTypeID, ShouldEqual, "ot2")
		})

		Convey("Failed to get relation types", func() {
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			_, _, _, err := cs.handleRelationTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleActionTypes(t *testing.T) {
	Convey("Test handleActionTypes", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			ata:        ata,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success handling action types", func() {
			actionTypes := map[string]*interfaces.ActionType{
				"at1": {
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:         "at1",
						ATName:       "action_type1",
						ObjectTypeID: "ot1",
					},
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(actionTypes, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			simpleItems, needUpdate, _, err := cs.handleActionTypes(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(needUpdate, ShouldBeTrue)
			So(len(simpleItems), ShouldEqual, 1)
			So(simpleItems[0].ATID, ShouldEqual, "at1")
			So(simpleItems[0].ObjectTypeID, ShouldEqual, "ot1")
		})

		Convey("Failed to get action types", func() {
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			_, _, _, err := cs.handleActionTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleConceptGroups(t *testing.T) {
	Convey("Test handleConceptGroups", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			cga:        cga,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success handling concept groups", func() {
			conceptGroups := map[string]*interfaces.ConceptGroup{
				"cg1": {
					CGID:       "cg1",
					CGName:     "concept_group1",
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(conceptGroups, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			simpleItems, needUpdate, err := cs.handleConceptGroups(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(needUpdate, ShouldBeTrue)
			So(len(simpleItems), ShouldEqual, 1)
			So(simpleItems[0].CGID, ShouldEqual, "cg1")
			So(simpleItems[0].CGName, ShouldEqual, "concept_group1")
		})

		Convey("Failed to get concept groups", func() {
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			_, _, err := cs.handleConceptGroups(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForKN(t *testing.T) {
	t.Setenv("TZ", "Asia/Shanghai")
	Convey("Test insertDatasetDataForKN", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		kn := &interfaces.KN{
			KNID:   "kn1",
			KNName: "test_kn",
			Branch: "main",
		}

		Convey("Success inserting KN data", func() {
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldBeNil)
		})

		Convey("Failed to insert KN data", func() {
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error"))

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Omits child concepts from the network document (#1710)", func() {
			actionType := &interfaces.ActionType{}
			actionType.Parameters = []interfaces.Parameter{{Value: "3"}, {Value: []any{1, 2, 3}}}
			fullKN := *kn
			fullKN.CreateTime = 1760445296123
			fullKN.UpdateTime = 1760445296450
			fullKN.ConceptGroups = []*interfaces.ConceptGroup{{}}
			fullKN.ObjectTypes = []*interfaces.ObjectType{{}}
			fullKN.RelationTypes = []*interfaces.RelationType{{}}
			fullKN.ActionTypes = []*interfaces.ActionType{actionType}
			fullKN.RiskTypes = []*interfaces.RiskType{{}}
			fullKN.ObjectMetrics = []*interfaces.ObjectMetricRecordV1{{}}

			var written map[string]any
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).
				DoAndReturn(func(_ context.Context, document interfaces.DatasetDocument) error {
					doc := document.Document
					written = doc
					return nil
				})

			So(cs.insertDatasetDataForKN(ctx, &fullKN), ShouldBeNil)
			for _, field := range []string{"concept_groups", "object_types", "relation_types",
				"action_types", "risk_types", "object_metrics", "metrics"} {
				So(written, ShouldNotContainKey, field)
			}
			So(written["id"], ShouldEqual, "kn1")
			So(written["create_time"], ShouldEqual, "2025-10-14T20:34:56.123+08:00")
			So(written["update_time"], ShouldEqual, "2025-10-14T20:34:56.45+08:00")
			So(fullKN.ActionTypes, ShouldHaveLength, 1)
		})
	})
}

func TestConceptSyncer_getAllKNsFromDataset(t *testing.T) {
	Convey("Test getAllKNsFromDataset", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			vbs: vbs,
		}

		Convey("Success getting KNs from dataset", func() {
			entry := map[string]any{
				"kn_id":   "kn1",
				"kn_name": "test_kn",
				"branch":  "main",
			}
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry},
			}

			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).Return(datasetResp, nil)

			kns, err := cs.getAllKNsFromDataset(ctx)
			So(err, ShouldBeNil)
			So(len(kns), ShouldEqual, 1)
		})

		Convey("Failed to query KNs", func() {
			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, err := cs.getAllKNsFromDataset(ctx)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to decode KN from entry", func() {
			entry := map[string]any{
				"name": make(chan int), // Non-decodable type.
			}
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry},
			}

			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).Return(datasetResp, nil)

			_, err := cs.getAllKNsFromDataset(ctx)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForKN_WithVector(t *testing.T) {
	Convey("Test insertDatasetDataForKN with vector enabled\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		kn := &interfaces.KN{
			KNID:   "kn1",
			KNName: "test_kn",
			Branch: "main",
			CommonInfo: interfaces.CommonInfo{
				Tags:          []string{"tag1"},
				Comment:       "comment",
				BKNRawContent: "detail",
			},
		}
		vectors := []*cond.VectorResp{
			{
				Vector: []float32{0.1, 0.2, 0.3},
			},
		}

		Convey("Success inserting KN data with vector\n", func() {
			mfs.EXPECT().GetDefaultModel(ctx).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil).AnyTimes()
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil).AnyTimes()

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error\n", func() {
			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, errors.New("model error"))

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error\n", func() {
			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("vector error"))

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when InsertData returns error\n", func() {
			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil).AnyTimes()
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error")).AnyTimes()

			err := cs.insertDatasetDataForKN(ctx, kn)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForObjectTypes(t *testing.T) {
	Convey("Test insertDatasetDataForObjectTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success with empty list\n", func() {
			objectTypes := []*interfaces.ObjectType{}

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldBeNil)
		})

		Convey("Success inserting object types\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			expectedDocID := interfaces.GenerateConceptDocuemtnID("kn1", interfaces.MODULE_TYPE_OBJECT_TYPE, "ot1", interfaces.MAIN_BRANCH)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Cond(func(document interfaces.DatasetDocument) bool {
				return document.ID == expectedDocID
			})).Return(nil)

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when InsertData returns error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error"))

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForObjectTypes_WithVector(t *testing.T) {
	Convey("Test insertDatasetDataForObjectTypes with vector enabled\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		Convey("Success inserting object types with vector\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					CommonInfo: interfaces.CommonInfo{
						Tags:          []string{"tag1"},
						Comment:       "comment",
						BKNRawContent: "bkn",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{
				{
					Vector: []float32{0.1, 0.2, 0.3},
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil).AnyTimes()
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil).AnyTimes()

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, errors.New("model error"))

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("vector error"))

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when vector count mismatch\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)

			err := cs.insertDatasetDataForObjectTypes(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForRelationTypes(t *testing.T) {
	Convey("Test insertDatasetDataForRelationTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success with empty list\n", func() {
			relationTypes := []*interfaces.RelationType{}

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldBeNil)
		})

		Convey("Success inserting relation types\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when InsertData returns error\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error"))

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForRelationTypes_WithVector(t *testing.T) {
	Convey("Test insertDatasetDataForRelationTypes with vector enabled\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		Convey("Success inserting relation types with vector\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					CommonInfo: interfaces.CommonInfo{
						Tags:          []string{"tag1"},
						Comment:       "comment",
						BKNRawContent: "bkn",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{
				{
					Vector: []float32{0.1, 0.2, 0.3},
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, errors.New("model error"))

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("vector error"))

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when vector count mismatch\n", func() {
			relationTypes := []*interfaces.RelationType{
				{
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil).AnyTimes()

			err := cs.insertDatasetDataForRelationTypes(ctx, relationTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForActionTypes(t *testing.T) {
	Convey("Test insertDatasetDataForActionTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success with empty list\n", func() {
			actionTypes := []*interfaces.ActionType{}

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldBeNil)
		})

		Convey("Success inserting action types\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when InsertData returns error\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error"))

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForActionTypes_WithVector(t *testing.T) {
	Convey("Test insertDatasetDataForActionTypes with vector enabled\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		Convey("Success inserting action types with vector\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					CommonInfo: interfaces.CommonInfo{
						Tags:          []string{"tag1"},
						Comment:       "comment",
						BKNRawContent: "bkn",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{
				{
					Vector: []float32{0.1, 0.2, 0.3},
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, errors.New("model error"))

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("vector error"))

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when vector count mismatch\n", func() {
			actionTypes := []*interfaces.ActionType{
				{
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)

			err := cs.insertDatasetDataForActionTypes(ctx, actionTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForConceptGroups(t *testing.T) {
	Convey("Test insertDatasetDataForConceptGroups\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success with empty list\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{}

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldBeNil)
		})

		Convey("Success inserting concept groups\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldBeNil)
		})

		Convey("Failed when InsertData returns error\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("opensearch error"))

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_insertDatasetDataForConceptGroups_WithVector(t *testing.T) {
	Convey("Test insertDatasetDataForConceptGroups with vector enabled\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			vbs:        vbs,
			mfs:        mfs,
		}

		Convey("Success inserting concept groups with vector\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					CommonInfo: interfaces.CommonInfo{
						Tags:          []string{"tag1"},
						Comment:       "comment",
						BKNRawContent: "bkn",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{
				{
					Vector: []float32{0.1, 0.2, 0.3},
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(nil)

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, errors.New("model error"))

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("vector error"))

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when vector count mismatch\n", func() {
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "concept_group1",
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}
			vectors := []*cond.VectorResp{}

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(&interfaces.SmallModel{ModelID: "model1"}, nil)
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)

			err := cs.insertDatasetDataForConceptGroups(ctx, conceptGroups)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_getAllObjectTypesFromDatasetByKnID(t *testing.T) {
	Convey("Test getAllObjectTypesFromDatasetByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			vbs: vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success getting object types from dataset\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"ot_id":   "ot1",
						"ot_name": "object_type1",
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			objectTypes, err := cs.getAllObjectTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(len(objectTypes), ShouldEqual, 1)
		})

		Convey("Failed to search object types\n", func() {
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, err := cs.getAllObjectTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to decode object type from entry\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"name": make(chan int), // Non-decodable type.
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			_, err := cs.getAllObjectTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_getAllRelationTypesFromDatasetByKnID(t *testing.T) {
	Convey("Test getAllRelationTypesFromDatasetByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			vbs: vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success getting relation types from dataset\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"rt_id":   "rt1",
						"rt_name": "relation_type1",
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			relationTypes, err := cs.getAllRelationTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(len(relationTypes), ShouldEqual, 1)
		})

		Convey("Failed to search relation types\n", func() {
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, err := cs.getAllRelationTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to decode relation type from entry\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"name": make(chan int), // Non-decodable type.
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			_, err := cs.getAllRelationTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_getAllActionTypesFromDatasetByKnID(t *testing.T) {
	Convey("Test getAllActionTypesFromDatasetByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			vbs: vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success getting action types from dataset\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"at_id":   "at1",
						"at_name": "action_type1",
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			actionTypes, err := cs.getAllActionTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(len(actionTypes), ShouldEqual, 1)
		})

		Convey("Failed to search action types\n", func() {
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, err := cs.getAllActionTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to decode action type from entry\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"name": make(chan int), // Non-decodable type.
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			_, err := cs.getAllActionTypesFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_getAllConceptGroupsFromDatasetByKnID(t *testing.T) {
	Convey("Test getAllConceptGroupsFromDatasetByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			vbs: vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Success getting concept groups from dataset\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"cg_id":   "cg1",
						"cg_name": "concept_group1",
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			conceptGroups, err := cs.getAllConceptGroupsFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(len(conceptGroups), ShouldEqual, 1)
		})

		Convey("Failed to search concept groups\n", func() {
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, err := cs.getAllConceptGroupsFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to decode concept group from entry\n", func() {
			response := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{
						"name": make(chan int), // Non-decodable type.
					},
				},
				TotalCount: new(int64(1)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(response, nil)

			_, err := cs.getAllConceptGroupsFromDatasetByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleKnowledgeNetwork_Errors(t *testing.T) {
	Convey("Test handleKnowledgeNetwork error cases\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		kna := bmock.NewMockKNAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			kna:        kna,
			vbs:        vbs,
			ota:        ota,
			rta:        rta,
			ata:        ata,
			cga:        cga,
		}

		knID := "kn1"
		branch := "main"
		kn := &interfaces.KN{
			KNID:       knID,
			KNName:     "test_kn",
			Branch:     branch,
			UpdateTime: time.Now().UnixMilli(),
		}

		Convey("Failed to handle relation types\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to handle action types\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil).Times(2)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to handle concept groups\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil).Times(3)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(nil, errors.New("db error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to update KN detail\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil).Times(4)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)
			kna.EXPECT().UpdateKNDetail(ctx, nil, knID, branch, gomock.Any()).Return(errors.New("db error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to insert dataset data for KN\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil).Times(4)
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)
			kna.EXPECT().UpdateKNDetail(ctx, nil, knID, branch, gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("dataset error"))

			err := cs.handleKnowledgeNetwork(ctx, kn, true, nil)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleObjectTypes_Errors(t *testing.T) {
	Convey("Test handleObjectTypes error cases\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			ota:        ota,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Failed to get object types from dataset\n", func() {
			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ObjectType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, _, _, err := cs.handleObjectTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to insert dataset data\n", func() {
			objectTypes := map[string]*interfaces.ObjectType{
				"ot1": {
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
					},
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			ota.EXPECT().GetAllObjectTypesByKnID(ctx, knID, branch).Return(objectTypes, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("dataset error"))

			_, _, _, err := cs.handleObjectTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleRelationTypes_Errors(t *testing.T) {
	Convey("Test handleRelationTypes error cases\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		rta := bmock.NewMockRelationTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			rta:        rta,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Failed to get relation types from dataset\n", func() {
			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.RelationType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, _, _, err := cs.handleRelationTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to insert dataset data\n", func() {
			relationTypes := map[string]*interfaces.RelationType{
				"rt1": {
					RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
						RTID:   "rt1",
						RTName: "relation_type1",
					},
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			rta.EXPECT().GetAllRelationTypesByKnID(ctx, knID, branch).Return(relationTypes, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("dataset error"))

			_, _, _, err := cs.handleRelationTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleActionTypes_Errors(t *testing.T) {
	Convey("Test handleActionTypes error cases\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		ata := bmock.NewMockActionTypeAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			ata:        ata,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Failed to get action types from dataset\n", func() {
			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(map[string]*interfaces.ActionType{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, _, _, err := cs.handleActionTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to insert dataset data\n", func() {
			actionTypes := map[string]*interfaces.ActionType{
				"at1": {
					ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
						ATID:   "at1",
						ATName: "action_type1",
					},
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			ata.EXPECT().GetAllActionTypesByKnID(ctx, knID, branch).Return(actionTypes, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("dataset error"))

			_, _, _, err := cs.handleActionTypes(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func TestConceptSyncer_handleConceptGroups_Errors(t *testing.T) {
	Convey("Test handleConceptGroups error cases\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}

		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		cs := &ConceptSyncer{
			appSetting: appSetting,
			cga:        cga,
			vbs:        vbs,
		}

		knID := "kn1"
		branch := "main"

		Convey("Failed to get concept groups from dataset\n", func() {
			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(map[string]*interfaces.ConceptGroup{}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, errors.New("dataset error"))

			_, _, err := cs.handleConceptGroups(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed to insert dataset data\n", func() {
			conceptGroups := map[string]*interfaces.ConceptGroup{
				"cg1": {
					CGID:       "cg1",
					CGName:     "concept_group1",
					UpdateTime: time.Now().UnixMilli(),
				},
			}

			cga.EXPECT().GetAllConceptGroupsByKnID(ctx, knID, branch).Return(conceptGroups, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{}, TotalCount: new(int64(0))}, nil)
			vbs.EXPECT().WriteConceptDatasetDocument(conceptSyncAccount(), gomock.Any()).Return(errors.New("dataset error"))

			_, _, err := cs.handleConceptGroups(ctx, knID, branch)
			So(err, ShouldNotBeNil)
		})
	})
}

func conceptSyncAccount() gomock.Matcher {
	return gomock.Cond(func(ctx context.Context) bool {
		account, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
		_, delegated := interfaces.ProxyAccountFromContext(ctx)
		return ok && account.ID == interfaces.ADMIN_ACCOUNT_ID && account.Type == interfaces.ADMIN_ACCOUNT_TYPE &&
			!delegated
	})
}
