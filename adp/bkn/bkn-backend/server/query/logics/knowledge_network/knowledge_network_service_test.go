// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knowledge_network

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/data_type"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

type knowledgeNetworkProxyResolverStub struct {
	bindings []interfaces.TrustedProxyBinding
	err      error
}

func TestFilteredCrossJoinLikeUsesVegaResults(t *testing.T) {
	ctrl := gomock.NewController(t)
	objects := omock.NewMockObjectTypeService(ctrl)
	service := &knowledgeNetworkService{ots: objects}
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "products", PrimaryKeys: []string{"id"}}}
	input := []interfaces.LevelObject{
		{ObjectID: "id-1", ObjectUK: map[string]any{"id": "1"}, ObjectData: map[string]any{"name": "Apple"}, ObjectType: objectType},
		{ObjectID: "id-2", ObjectUK: map[string]any{"id": "2"}, ObjectData: map[string]any{"name": "banana"}, ObjectType: objectType},
	}
	objects.EXPECT().ScanObjectsByObjectTypeID(gomock.Any(), gomock.Any(), 2).DoAndReturn(
		func(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType, limit int) (interfaces.Objects, error) {
			if query.KNID != "kn" || query.ObjectTypeID != "products" || !query.IgnoreLocalIndex || query.ActualCondition.Operation != cond.OperationAnd ||
				len(query.ActualCondition.SubConds) != 2 || query.ActualCondition.SubConds[1].Value != "apple" {
				t.Fatalf("wrong Vega query: %#v", query)
			}
			return interfaces.Objects{Datas: []map[string]any{{interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "id-1"}}}, nil
		})
	filtered, err := service.filterLevelObjectsByCondition(context.Background(), "kn", "main", true, input,
		&cond.CondCfg{Name: "name", Operation: cond.OperationLike, Value: "apple"}, false)
	if err != nil || len(filtered) != 1 || filtered[0].ObjectID != "id-1" {
		t.Fatalf("filtered = %#v, err = %v", filtered, err)
	}
}

func TestFilteredCrossJoinExpandPreservesSourceFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	objects := omock.NewMockObjectTypeService(ctrl)
	service := &knowledgeNetworkService{ots: objects, appSetting: &common.AppSetting{}}
	sourceErr := httperrors.NewHTTPError(context.Background(), http.StatusServiceUnavailable, oerrors.OntologyQuery_InternalError)
	objects.EXPECT().ScanObjectsByObjectTypeID(gomock.Any(), gomock.Any(), 1).
		Return(interfaces.Objects{}, sourceErr)
	_, err := service.expandFilteredCrossJoin(context.Background(),
		&interfaces.SubGraphQueryBaseOnSource{KNID: "kn", Branch: "main"},
		[]interfaces.LevelObject{{ObjectID: "source-1", ObjectUK: map[string]any{"id": "1"},
			ObjectType: &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "source"}}}},
		&interfaces.TypeEdge{}, interfaces.ObjectTypeWithKeyField{}, true,
		&interfaces.FilteredCrossJoinMapping{SourceCondition: &cond.CondCfg{Name: "name", Operation: cond.OperationLike, Value: "%test%"}})
	if err != sourceErr {
		t.Fatalf("expand error = %v, want source error %v", err, sourceErr)
	}
}

func TestFilteredCrossJoinMatchSkipsInvalidInstance(t *testing.T) {
	service := &knowledgeNetworkService{appSetting: &common.AppSetting{}}
	objectType := &interfaces.ObjectType{}
	source := []interfaces.LevelObject{
		{ObjectID: "invalid", ObjectData: map[string]any{"date": "not-a-date"}, ObjectType: objectType},
		{ObjectID: "valid", ObjectData: map[string]any{"date": "2025-01-01T00:00:00Z"}, ObjectType: objectType},
	}
	target := []interfaces.LevelObject{{ObjectID: "target", ObjectType: objectType}}
	edge := &interfaces.TypeEdge{RelationTypeId: "relation", RelationType: interfaces.RelationType{
		RTName: "relation", MappingRules: &interfaces.FilteredCrossJoinMapping{
			SourceCondition: &cond.CondCfg{Name: "date", Operation: cond.OperationBefore, Value: "2026-01-01T00:00:00Z"},
		},
	}}
	relations, err := service.matchFilteredCrossJoinRelations(context.Background(),
		&interfaces.SubGraphQueryBaseOnObjects{KNID: "kn", Branch: "main"}, source, target, edge)
	if err != nil || len(relations) != 1 || relations[0].SourceObjectId != "valid" || relations[0].TargetObjectId != "target" {
		t.Fatalf("relations = %#v, err = %v", relations, err)
	}
}

func (s *knowledgeNetworkProxyResolverStub) Resolve(ctx context.Context,
	binding interfaces.TrustedProxyBinding) (*interfaces.TrustedProxyContext, error) {
	s.bindings = append(s.bindings, binding)
	if s.err != nil {
		return nil, s.err
	}
	caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if caller.ID == "" {
		caller = interfaces.AccountInfo{ID: "test-caller", Type: "user"}
	}
	return &interfaces.TrustedProxyContext{
		Caller:                caller,
		Proxy:                 interfaces.AccountInfo{ID: "test-proxy", Type: interfaces.ProxyAccountTypeApp},
		ProxyVersion:          2,
		PublishedModelVersion: "model-v2",
		Binding:               binding,
	}, nil
}

func Test_NewKnowledgeNetworkService(t *testing.T) {
	Convey("Test NewKnowledgeNetworkService", t, func() {
		appSetting := &common.AppSetting{}

		Convey("成功 - 创建服务实例", func() {
			service := NewKnowledgeNetworkService(appSetting)
			So(service, ShouldNotBeNil)
		})

		Convey("成功 - 单例模式", func() {
			service1 := NewKnowledgeNetworkService(appSetting)
			service2 := NewKnowledgeNetworkService(appSetting)
			So(service1, ShouldEqual, service2)
		})
	})
}

func Test_knowledgeNetworkService_SearchSubgraph(t *testing.T) {
	Convey("Test knowledgeNetworkService SearchSubgraph", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		omAccess := omock.NewMockOntologyManagerAccess(mockCtrl)
		ots := omock.NewMockObjectTypeService(mockCtrl)

		logics.OMA = omAccess

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			omAccess:   omAccess,
			ots:        ots,
		}

		ctx := context.Background()
		knID := "kn1"
		branch := "main"
		sourceObjectTypeID := "ot1"

		Convey("失败 - 获取路径错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				Branch:            branch,
				SourceObjecTypeId: sourceObjectTypeID,
				Direction:         interfaces.DIRECTION_FORWARD,
				PathLength:        2,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			omAccess.EXPECT().GetRelationTypePathsBaseOnSource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.SearchSubgraph(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.RelationPaths, ShouldBeNil)
		})

		Convey("成功 - 查询子图", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				Branch:            branch,
				SourceObjecTypeId: sourceObjectTypeID,
				Direction:         interfaces.DIRECTION_FORWARD,
				PathLength:        2,
				Condition:         map[string]any{"field": "id", "operation": "==", "value": "123"},
				ActualCondition:   &cond.CondCfg{Name: "id", Operation: cond.OperationEq, Value: "123"},
				PageQuery: interfaces.PageQuery{
					Limit: 10, Offset: 20, NeedTotal: true,
				},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit: 100,
				},
			}

			typePaths := []interfaces.RelationTypePath{
				{
					ID: 1,
					ObjectTypes: []interfaces.ObjectTypeWithKeyField{
						{OTID: sourceObjectTypeID},
						{OTID: "ot2"},
					},
					TypeEdges: []interfaces.TypeEdge{
						{
							RelationTypeId:     "rt1",
							SourceObjectTypeId: sourceObjectTypeID,
							TargetObjectTypeId: "ot2",
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				TotalCount: new(int64(24)),
				Warnings:   []string{"API Resource does not support sorting; sort was ignored"},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			omAccess.EXPECT().GetRelationTypePathsBaseOnSource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(typePaths, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Cond(func(q *interfaces.ObjectQueryBaseOnObjectType) bool {
				return q.NeedTotal && q.Limit == 10 && q.Offset == 20 && q.Cursor == "" &&
					q.PagingMode != nil && *q.PagingMode == interfaces.ResourceDataPagingModeSingle &&
					q.Condition["value"] == "123" && q.ActualCondition == query.ActualCondition
			})).Return(startObjects, nil)

			result, err := service.SearchSubgraph(ctx, query)
			So(err, ShouldBeNil)
			So(result.TotalCount, ShouldNotBeNil)
			So(*result.TotalCount, ShouldEqual, 24)
			wire, err := jsoncodec.Marshal(result)
			So(err, ShouldBeNil)
			So(string(wire), ShouldNotContainSubstring, `"cursor"`)
			So(string(wire), ShouldContainSubstring, `"is_sorted":false`)
			So(string(wire), ShouldContainSubstring, `"warnings":["API Resource does not support sorting; sort was ignored"]`)

		})

		Convey("成功 - limit为0时使用默认值", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				Branch:            branch,
				SourceObjecTypeId: sourceObjectTypeID,
				Direction:         interfaces.DIRECTION_FORWARD,
				PathLength:        2,
				PageQuery: interfaces.PageQuery{
					Limit: 0,
				},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit: 100,
				},
			}

			typePaths := []interfaces.RelationTypePath{}
			startObjects := interfaces.Objects{
				Datas:      []map[string]any{},
				TotalCount: new(int64(0)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: sourceObjectTypeID,
					},
				},
			}

			omAccess.EXPECT().GetRelationTypePathsBaseOnSource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(typePaths, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
				So(q.Limit, ShouldEqual, interfaces.DEFAULT_LIMIT)
				So(*q.PagingMode, ShouldEqual, interfaces.ResourceDataPagingModeSingle)
				return startObjects, nil
			})

			result, err := service.SearchSubgraph(ctx, query)
			So(err, ShouldBeNil)
			So(result.TotalCount, ShouldNotBeNil)
			So(*result.TotalCount, ShouldEqual, 0)
			raw, err := jsoncodec.Marshal(result)
			So(err, ShouldBeNil)
			var fields map[string]json.RawMessage
			So(json.Unmarshal(raw, &fields), ShouldBeNil)
			So(string(fields["current_path_number"]), ShouldEqual, "0")
		})

		Convey("失败 - 获取起点对象错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				Branch:            branch,
				SourceObjecTypeId: sourceObjectTypeID,
				Direction:         interfaces.DIRECTION_FORWARD,
				PathLength:        2,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			typePaths := []interfaces.RelationTypePath{
				{
					ID: 1,
					ObjectTypes: []interfaces.ObjectTypeWithKeyField{
						{OTID: sourceObjectTypeID},
					},
				},
			}

			omAccess.EXPECT().GetRelationTypePathsBaseOnSource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(typePaths, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.SearchSubgraph(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.RelationPaths, ShouldBeNil)
		})

		Convey("失败 - 构建对象子图错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				Branch:            branch,
				SourceObjecTypeId: sourceObjectTypeID,
				Direction:         interfaces.DIRECTION_FORWARD,
				PathLength:        2,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					UsedQuota:          sync.Map{},
					RequestPathTypeNum: 1,
				},
			}

			typePaths := []interfaces.RelationTypePath{
				{
					ID: 1,
					ObjectTypes: []interfaces.ObjectTypeWithKeyField{
						{OTID: sourceObjectTypeID},
						{OTID: "ot2"},
					},
					TypeEdges: []interfaces.TypeEdge{
						{
							RelationTypeId:     "rt1",
							SourceObjectTypeId: sourceObjectTypeID,
							TargetObjectTypeId: "ot2",
							Direction:          interfaces.DIRECTION_FORWARD,
							RelationType: interfaces.RelationType{
								SourceObjectTypeID: sourceObjectTypeID,
								TargetObjectTypeID: "ot2",
								MappingRules: []interfaces.Mapping{
									{
										SourceProp: interfaces.SimpleProperty{Name: "id"},
										TargetProp: interfaces.SimpleProperty{Name: "target_id"},
									},
								},
							},
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				TotalCount: new(int64(1)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			omAccess.EXPECT().GetRelationTypePathsBaseOnSource(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(typePaths, nil)
			omAccess.EXPECT().GetObjectType(gomock.Any(), knID, branch, sourceObjectTypeID).Return(interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: sourceObjectTypeID,
					DataProperties: []cond.DataProperty{
						{Name: "id"},
					},
				},
			}, true, nil)
			omAccess.EXPECT().GetObjectType(gomock.Any(), knID, branch, "ot2").Return(interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot2",
					DataProperties: []cond.DataProperty{
						{Name: "target_id"},
					},
				},
			}, true, nil)

			// First call: get the source object in SearchSubgraph.
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
				switch q.ObjectTypeID {
				case sourceObjectTypeID:
					// Get the source object.
					return startObjects, nil
				case "ot2":
					// Get next-layer objects in buildObjectSubgraph -> getNextObjectsBatchByRelation and return an error.
					return interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError)
				}
				return interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError)
			}).AnyTimes()

			result, err := service.SearchSubgraph(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.RelationPaths, ShouldBeNil)
		})
	})
}

func TestBuildSubgraphFromObjectsOmitsUncomputedPathCount(t *testing.T) {
	service := &knowledgeNetworkService{}
	graph := service.buildSubgraphFromObjects(&interfaces.SubGraphQueryBaseOnObjects{}, nil, []interfaces.Relation{{}}, nil)
	if len(graph.RelationPaths) != 1 {
		t.Fatalf("got %d relation paths, want 1", len(graph.RelationPaths))
	}
	raw, err := jsoncodec.Marshal(graph)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields["current_path_number"]; present {
		t.Fatalf("current_path_number must be absent: %s", raw)
	}
}

func TestSearchSubgraphByTypePathCollectsParallelResultsInRequestOrder(t *testing.T) {
	ctrl := gomock.NewController(t)
	objects := omock.NewMockObjectTypeService(ctrl)
	metadata := omock.NewMockOntologyManagerAccess(ctrl)
	service := &knowledgeNetworkService{ots: objects, omAccess: metadata}
	relation := interfaces.RelationType{RTID: "rt1", RTName: "relation1", SourceObjectTypeID: "ot1", TargetObjectTypeID: "ot2"}
	metadata.EXPECT().GetRelationType(gomock.Any(), "kn", interfaces.MAIN_BRANCH, "rt1").
		Return(relation, true, nil).Times(2)
	const sortWarning = "API Resource does not support sorting; sort was ignored"
	expectPage := func(offset, limit int, response interfaces.Objects) {
		objects.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Cond(func(q *interfaces.ObjectQueryBaseOnObjectType) bool {
			return q.Offset == offset && q.Limit == limit && q.Cursor == "" &&
				q.PagingMode != nil && *q.PagingMode == interfaces.ResourceDataPagingModeSingle
		})).Return(response, nil)
	}
	expectPage(10, 5, interfaces.Objects{TotalCount: new(int64(25)), Warnings: []string{sortWarning}})
	expectPage(20, 10, interfaces.Objects{TotalCount: new(int64(42)), IsSorted: true})
	makePath := func(offset, limit int) interfaces.QueryRelationTypePath {
		return interfaces.QueryRelationTypePath{
			ObjectTypes: []interfaces.ObjectTypeWithKeyField{
				{OTID: "ot1", PageQuery: interfaces.PageQuery{Offset: offset, Limit: limit}},
				{OTID: "ot2"},
			},
			Edges: []interfaces.TypeEdge{{RelationTypeId: "rt1", SourceObjectTypeId: "ot1", TargetObjectTypeId: "ot2"}},
			Limit: 1,
		}
	}
	result, err := service.SearchSubgraphByTypePath(t.Context(), &interfaces.SubGraphQueryBaseOnTypePath{
		KNID: "kn", Branch: interfaces.MAIN_BRANCH,
		Paths: interfaces.QueryRelationTypePaths{
			TypePaths: []interfaces.QueryRelationTypePath{makePath(10, 5), makePath(20, 10)},
		},
	})
	if err != nil || len(result.Entries) != 2 {
		t.Fatalf("unexpected path results: %#v, error %v", result, err)
	}
	wire, err := jsoncodec.Marshal(result)
	if err != nil || strings.Contains(string(wire), `"cursor"`) {
		t.Fatalf("unexpected path response: %s, error %v", wire, err)
	}
	for index, want := range []struct {
		total    int64
		isSorted bool
		warnings []string
	}{
		{total: 25, warnings: []string{sortWarning}},
		{total: 42, isSorted: true},
	} {
		got := result.Entries[index]
		if got.TotalCount == nil || *got.TotalCount != want.total ||
			got.IsSorted == nil || *got.IsSorted != want.isSorted || !slices.Equal(got.Warnings, want.warnings) {
			t.Errorf("path %d: wrong paging or sorting metadata in %#v", index, got)
		}
	}
}

func Test_knowledgeNetworkService_SearchSubgraphByTypePath(t *testing.T) {
	Convey("Test knowledgeNetworkService SearchSubgraphByTypePath", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		omAccess := omock.NewMockOntologyManagerAccess(mockCtrl)
		ots := omock.NewMockObjectTypeService(mockCtrl)

		logics.OMA = omAccess

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			omAccess:   omAccess,
			ots:        ots,
		}

		ctx := context.Background()
		knID := "kn1"
		branch := "main"

		Convey("成功 - 查询路径子图", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							ObjectTypes: []interfaces.ObjectTypeWithKeyField{
								{OTID: "ot1"},
								{OTID: "ot2"},
							},
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId:     "rt1",
									SourceObjectTypeId: "ot1",
									TargetObjectTypeId: "ot2",
								},
							},
						},
					},
				},
			}

			relationType := interfaces.RelationType{
				RTID:               "rt1",
				RTName:             "relation1",
				SourceObjectTypeID: "ot1",
				TargetObjectTypeID: "ot2",
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				TotalCount: new(int64(1)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot1",
						PrimaryKeys: []string{"id"},
					},
				},
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(relationType, true, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Cond(func(q *interfaces.ObjectQueryBaseOnObjectType) bool {
				return q.PagingMode != nil && *q.PagingMode == interfaces.ResourceDataPagingModeSingle
			})).Return(startObjects, nil)

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Entries), ShouldEqual, 1)
			So(result.Entries[0].CuurentPathNumber, ShouldResemble, new(len(result.Entries[0].RelationPaths)))
		})

		Convey("失败 - 关系类不存在", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId: "rt1",
								},
							},
						},
					},
				},
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(interfaces.RelationType{}, false, nil)

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(result.Entries, ShouldBeNil)
		})

		Convey("失败 - 获取关系类错误", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId: "rt1",
								},
							},
						},
					},
				},
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(interfaces.RelationType{}, false, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.Entries, ShouldBeNil)
		})

		Convey("失败 - 获取起点对象错误", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							ObjectTypes: []interfaces.ObjectTypeWithKeyField{
								{OTID: "ot1"},
								{OTID: "ot2"},
							},
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId:     "rt1",
									SourceObjectTypeId: "ot1",
									TargetObjectTypeId: "ot2",
								},
							},
						},
					},
				},
			}

			relationType := interfaces.RelationType{
				RTID:               "rt1",
				RTName:             "relation1",
				SourceObjectTypeID: "ot1",
				TargetObjectTypeID: "ot2",
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(relationType, true, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.Entries, ShouldBeNil)
		})

		Convey("成功 - 反向方向的关系", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							ObjectTypes: []interfaces.ObjectTypeWithKeyField{
								{OTID: "ot1"},
								{OTID: "ot2"},
							},
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId:     "rt1",
									SourceObjectTypeId: "ot2", // Reverse: the path source is the relation type target.
									TargetObjectTypeId: "ot1",
								},
							},
						},
					},
				},
			}

			relationType := interfaces.RelationType{
				RTID:               "rt1",
				RTName:             "relation1",
				SourceObjectTypeID: "ot1", // The relation type source is ot1.
				TargetObjectTypeID: "ot2", // The relation type target is ot2.
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"id": "123"},
				},
				TotalCount: new(int64(1)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot2",
						PrimaryKeys: []string{"id"},
					},
				},
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(relationType, true, nil)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(startObjects, nil)

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Entries), ShouldEqual, 1)
		})

		// Such an edge used to fall through to backward and be walked from the relation's
		// target side; it is rejected before any object is read.
		Convey("失败 - 边的端点不是关系类的两端", func() {
			query := &interfaces.SubGraphQueryBaseOnTypePath{
				KNID:   knID,
				Branch: branch,
				Paths: interfaces.QueryRelationTypePaths{
					TypePaths: []interfaces.QueryRelationTypePath{
						{
							ObjectTypes: []interfaces.ObjectTypeWithKeyField{
								{OTID: "ot3"},
								{OTID: "ot2"},
							},
							Edges: []interfaces.TypeEdge{
								{
									RelationTypeId:     "rt1",
									SourceObjectTypeId: "ot3",
									TargetObjectTypeId: "ot2",
								},
							},
						},
					},
				},
			}

			relationType := interfaces.RelationType{
				RTID:               "rt1",
				RTName:             "relation1",
				SourceObjectTypeID: "ot1",
				TargetObjectTypeID: "ot2",
			}

			omAccess.EXPECT().GetRelationType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(relationType, true, nil)

			result, err := service.SearchSubgraphByTypePath(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(httpErr.ErrorCode, ShouldEqual, oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter_TypePath)
			So(result.Entries, ShouldBeNil)
		})
	})
}

func Test_knowledgeNetworkService_isPathEndsWith(t *testing.T) {
	Convey("Test knowledgeNetworkService isPathEndsWith", t, func() {
		service := &knowledgeNetworkService{}

		Convey("成功 - 路径以指定对象ID结尾", func() {
			path := interfaces.RelationPath{
				Relations: []interfaces.Relation{
					{
						SourceObjectId: "obj1",
						TargetObjectId: "obj2",
					},
				},
			}

			result := service.isPathEndsWith(path, "obj2")
			So(result, ShouldBeTrue)
		})

		Convey("失败 - 路径不以指定对象ID结尾", func() {
			path := interfaces.RelationPath{
				Relations: []interfaces.Relation{
					{
						SourceObjectId: "obj1",
						TargetObjectId: "obj2",
					},
				},
			}

			result := service.isPathEndsWith(path, "obj3")
			So(result, ShouldBeFalse)
		})

		Convey("成功 - 空路径", func() {
			path := interfaces.RelationPath{
				Relations: []interfaces.Relation{},
			}

			result := service.isPathEndsWith(path, "obj1")
			So(result, ShouldBeTrue) // An empty path returns true.
		})
	})
}

func Test_knowledgeNetworkService_extendPathsWithNewEdge(t *testing.T) {
	Convey("Test knowledgeNetworkService extendPathsWithNewEdge", t, func() {
		service := &knowledgeNetworkService{}

		Convey("成功 - 扩展路径", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				BatchQueryState: interfaces.BatchQueryState{
					Visited: make(map[string]bool),
				},
			}

			paths := []interfaces.RelationPath{
				{
					Relations: []interfaces.Relation{
						{
							SourceObjectId: "obj1",
							TargetObjectId: "obj2",
						},
					},
					Length: 1,
				},
			}

			edge := interfaces.TypeEdge{
				RelationTypeId: "rt1",
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			newPaths, pathExisted := service.extendPathsWithNewEdge(query, paths, "obj2", "obj3", edge)
			So(len(newPaths), ShouldEqual, 1)
			So(newPaths[0].Length, ShouldEqual, 2)
			So(len(newPaths[0].Relations), ShouldEqual, 2)
			So(pathExisted, ShouldBeFalse)
		})

		Convey("成功 - 路径不匹配", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				BatchQueryState: interfaces.BatchQueryState{
					Visited: make(map[string]bool),
				},
			}

			paths := []interfaces.RelationPath{
				{
					Relations: []interfaces.Relation{
						{
							SourceObjectId: "obj1",
							TargetObjectId: "obj2",
						},
					},
					Length: 1,
				},
			}

			edge := interfaces.TypeEdge{
				RelationTypeId: "rt1",
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			newPaths, pathExisted := service.extendPathsWithNewEdge(query, paths, "obj999", "obj3", edge)
			So(len(newPaths), ShouldEqual, 0)
			So(pathExisted, ShouldBeFalse)
		})

		Convey("成功 - 检测到重复路径", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				BatchQueryState: interfaces.BatchQueryState{
					Visited: make(map[string]bool),
				},
			}

			paths := []interfaces.RelationPath{
				{
					Relations: []interfaces.Relation{
						{
							RelationTypeId: "rt1",
							SourceObjectId: "obj1",
							TargetObjectId: "obj2",
						},
					},
					Length: 1,
				},
			}

			edge := interfaces.TypeEdge{
				RelationTypeId: "rt1",
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			// Add the path once first.
			newPaths1, pathExisted1 := service.extendPathsWithNewEdge(query, paths, "obj2", "obj3", edge)
			So(len(newPaths1), ShouldEqual, 1)
			So(pathExisted1, ShouldBeFalse)

			// Add the same path again; duplication should be detected.
			newPaths2, pathExisted2 := service.extendPathsWithNewEdge(query, paths, "obj2", "obj3", edge)
			So(len(newPaths2), ShouldEqual, 1)
			So(pathExisted2, ShouldBeTrue)
		})
	})
}

func Test_knowledgeNetworkService_isObjectRelated(t *testing.T) {
	Convey("Test knowledgeNetworkService isObjectRelated", t, func() {
		service := &knowledgeNetworkService{}

		Convey("成功 - 直接映射匹配", func() {
			currentObjectData := map[string]any{
				"id": "123",
			}
			nextObject := map[string]any{
				"target_id": "123",
			}
			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			result := service.isObjectRelated(currentObjectData, nextObject, edge, true, nil)
			So(result, ShouldBeTrue)
		})

		Convey("失败 - 直接映射不匹配", func() {
			currentObjectData := map[string]any{
				"id": "123",
			}
			nextObject := map[string]any{
				"target_id": "456",
			}
			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			result := service.isObjectRelated(currentObjectData, nextObject, edge, true, nil)
			So(result, ShouldBeFalse)
		})

		Convey("成功 - 间接映射匹配", func() {
			currentObjectData := map[string]any{
				"id": "123",
			}
			nextObject := map[string]any{
				"target_id": "456",
			}
			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: &interfaces.InDirectMapping{
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}
			viewData := []map[string]any{
				{
					"view_id":        "123",
					"view_target_id": "456",
				},
			}

			result := service.isObjectRelated(currentObjectData, nextObject, edge, true, viewData)
			So(result, ShouldBeTrue)
		})
	})
}

func Test_knowledgeNetworkService_mapResultsToObjects(t *testing.T) {
	Convey("Test knowledgeNetworkService mapResultsToObjects", t, func() {
		service := &knowledgeNetworkService{}

		Convey("成功 - 映射结果到对象", func() {
			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"target_id": "123", "name": "test"},
					{"target_id": "456", "name": "test2"},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: "ot2",
					},
				},
			}

			result := make(map[string]interfaces.Objects)
			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			service.mapResultsToObjects(currentLevelObjects, nextObjects, result, edge, true, nil)
			So(len(result), ShouldEqual, 1)
			So(result["obj1"], ShouldNotBeNil)
			So(len(result["obj1"].Datas), ShouldEqual, 1)
		})
	})
}

func Test_knowledgeNetworkService_buildObjectSubgraph(t *testing.T) {
	Convey("Test knowledgeNetworkService buildObjectSubgraph", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ots := omock.NewMockObjectTypeService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			ots:        ots,
		}

		ctx := context.Background()
		knID := "kn1"
		sourceObjectTypeID := "ot1"

		Convey("成功 - 构建对象子图", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					RequestPathTypeNum: 1,
				},
			}

			typePaths := []interfaces.RelationTypePath{
				{
					ID: 1,
					ObjectTypes: []interfaces.ObjectTypeWithKeyField{
						{OTID: sourceObjectTypeID},
						{OTID: "ot2"},
					},
					TypeEdges: []interfaces.TypeEdge{
						{
							RelationTypeId:     "rt1",
							SourceObjectTypeId: sourceObjectTypeID,
							TargetObjectTypeId: "ot2",
							Direction:          interfaces.DIRECTION_FORWARD,
							RelationType: interfaces.RelationType{
								MappingRules: []interfaces.Mapping{
									{
										SourceProp: interfaces.SimpleProperty{Name: "id"},
										TargetProp: interfaces.SimpleProperty{Name: "target_id"},
									},
								},
							},
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"target_id": "123", "name": "test",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID:       "ot2-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"target_id": "123"},
					},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot2",
						PrimaryKeys: []string{"target_id"},
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(nextObjects, nil)

			result, err := service.buildObjectSubgraph(ctx, query, typePaths, startObjects)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(result.Objects, ShouldNotBeNil)
		})

		Convey("成功 - 空路径列表", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					RequestPathTypeNum: 0,
				},
			}

			typePaths := []interfaces.RelationTypePath{}
			startObjects := interfaces.Objects{
				Datas: []map[string]any{},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: sourceObjectTypeID,
					},
				},
			}

			result, err := service.buildObjectSubgraph(ctx, query, typePaths, startObjects)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(len(result.RelationPaths), ShouldEqual, 0)
		})

		Convey("失败 - 获取下一层对象错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					RequestPathTypeNum: 1,
				},
			}

			typePaths := []interfaces.RelationTypePath{
				{
					ID: 1,
					ObjectTypes: []interfaces.ObjectTypeWithKeyField{
						{OTID: sourceObjectTypeID},
						{OTID: "ot2"},
					},
					TypeEdges: []interfaces.TypeEdge{
						{
							RelationTypeId:     "rt1",
							SourceObjectTypeId: sourceObjectTypeID,
							TargetObjectTypeId: "ot2",
							Direction:          interfaces.DIRECTION_FORWARD,
							RelationType: interfaces.RelationType{
								MappingRules: []interfaces.Mapping{
									{
										SourceProp: interfaces.SimpleProperty{Name: "id"},
										TargetProp: interfaces.SimpleProperty{Name: "target_id"},
									},
								},
							},
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.buildObjectSubgraph(ctx, query, typePaths, startObjects)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})
	})
}

func Test_knowledgeNetworkService_expandObjectPathsBatch(t *testing.T) {
	Convey("Test knowledgeNetworkService expandObjectPathsBatch", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ots := omock.NewMockObjectTypeService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			ots:        ots,
		}

		ctx := context.Background()
		knID := "kn1"
		sourceObjectTypeID := "ot1"

		Convey("成功 - 扩展对象路径", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					RequestPathTypeNum: 1,
				},
				BatchQueryState: interfaces.BatchQueryState{
					BatchSize: 50,
					Visited:   make(map[string]bool),
				},
			}

			typePath := interfaces.RelationTypePath{
				ID: 1,
				ObjectTypes: []interfaces.ObjectTypeWithKeyField{
					{OTID: sourceObjectTypeID},
					{OTID: "ot2"},
				},
				TypeEdges: []interfaces.TypeEdge{
					{
						RelationTypeId:     "rt1",
						SourceObjectTypeId: sourceObjectTypeID,
						TargetObjectTypeId: "ot2",
						Direction:          interfaces.DIRECTION_FORWARD,
						RelationType: interfaces.RelationType{
							MappingRules: []interfaces.Mapping{
								{
									SourceProp: interfaces.SimpleProperty{Name: "id"},
									TargetProp: interfaces.SimpleProperty{Name: "target_id"},
								},
							},
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"id":                                   "123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "ot1-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": "123"},
					},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{
						"target_id": "123", "name": "test",
						interfaces.SYSTEM_PROPERTY_INSTANCE_ID:       "ot2-123",
						interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"target_id": "123"},
					},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot2",
						PrimaryKeys: []string{"target_id"},
					},
				},
			}

			objectsMap := make(map[string]interfaces.ObjectInfoInSubgraph)
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(nextObjects, nil)

			result, err := service.expandObjectPathsBatch(ctx, query, typePath, startObjects, objectsMap)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})

		// Regression for #532: every hop must be read with that hop's own filter,
		// not just the source hop's.
		Convey("成功 - 两跳路径第二跳按 eq 条件过滤", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PageQuery:         interfaces.PageQuery{Limit: 10},
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					RequestPathTypeNum: 1,
				},
				BatchQueryState: interfaces.BatchQueryState{
					BatchSize: 50,
					Visited:   make(map[string]bool),
				},
			}

			edgeTo := func(from, to string) interfaces.TypeEdge {
				return interfaces.TypeEdge{
					RelationTypeId:     from + "_" + to,
					SourceObjectTypeId: from,
					TargetObjectTypeId: to,
					Direction:          interfaces.DIRECTION_FORWARD,
					RelationType: interfaces.RelationType{
						SourceObjectTypeID: from,
						TargetObjectTypeID: to,
						MappingRules: []interfaces.Mapping{{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "parent_id"},
						}},
					},
				}
			}
			activeOnly := &cond.CondCfg{
				Name:      "status",
				Operation: cond.OperationEq,
				ValueFrom: "const", Value: "active",
			}
			typePath := interfaces.RelationTypePath{
				ID: 1,
				ObjectTypes: []interfaces.ObjectTypeWithKeyField{
					{OTID: sourceObjectTypeID},
					{OTID: "ot2"},
					{OTID: "ot3", ActualCondition: activeOnly},
				},
				TypeEdges: []interfaces.TypeEdge{edgeTo(sourceObjectTypeID, "ot2"), edgeTo("ot2", "ot3")},
			}

			row := func(otID, id, parentID, status string) map[string]any {
				return map[string]any{
					"id": id, "parent_id": parentID, "status": status,
					interfaces.SYSTEM_PROPERTY_INSTANCE_ID:       otID + "-" + id,
					interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY: map[string]any{"id": id},
				}
			}
			objectsOf := func(otID string, datas []map[string]any) interfaces.Objects {
				return interfaces.Objects{
					Datas:      datas,
					TotalCount: new(int64(len(datas))),
					ObjectType: &interfaces.ObjectType{
						ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
							OTID:        otID,
							PrimaryKeys: []string{"id"},
						},
					},
				}
			}
			store := map[string][]map[string]any{
				"ot2": {row("ot2", "b1", "a1", "inactive")},
				"ot3": {
					row("ot3", "c1", "b1", "active"),
					row("ot3", "c2", "b1", "inactive"),
				},
			}

			// Fake object store: evaluates the pushed-down condition, so a hop
			// filter that never reaches the query lets the inactive row through.
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
					var hits []map[string]any
					for _, data := range store[q.ObjectTypeID] {
						if matchesTestCondition(q.ActualCondition, data) {
							hits = append(hits, data)
						}
					}
					return objectsOf(q.ObjectTypeID, hits), nil
				}).Times(2)

			startObjects := objectsOf(sourceObjectTypeID, []map[string]any{row(sourceObjectTypeID, "a1", "", "")})
			objectsMap := make(map[string]interfaces.ObjectInfoInSubgraph)

			result, err := service.expandObjectPathsBatch(ctx, query, typePath, startObjects, objectsMap)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
			So(len(result[0].Relations), ShouldEqual, 2)
			// The first hop has no filter, so its inactive object stays on the path.
			So(result[0].Relations[0].TargetObjectId, ShouldEqual, "ot2-b1")
			So(result[0].Relations[1].TargetObjectId, ShouldEqual, "ot3-c1")
			So(objectsMap, ShouldContainKey, "ot3-c1")
			So(objectsMap, ShouldNotContainKey, "ot3-c2")
		})

		Convey("成功 - 达到路径终点", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         100,
					GlobalCount:        0,
					RequestPathTypeNum: 1,
				},
				BatchQueryState: interfaces.BatchQueryState{
					BatchSize: 50,
				},
			}

			typePath := interfaces.RelationTypePath{
				ID: 1,
				ObjectTypes: []interfaces.ObjectTypeWithKeyField{
					{OTID: sourceObjectTypeID},
				},
				TypeEdges: []interfaces.TypeEdge{},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"id": "123"},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			objectsMap := make(map[string]interfaces.ObjectInfoInSubgraph)

			result, err := service.expandObjectPathsBatch(ctx, query, typePath, startObjects, objectsMap)
			So(err, ShouldBeNil)
			So(len(result), ShouldBeGreaterThanOrEqualTo, 0)
		})

		Convey("成功 - 达到配额限制", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:              knID,
				SourceObjecTypeId: sourceObjectTypeID,
				PathQuotaManager: &interfaces.PathQuotaManager{
					TotalLimit:         0,
					GlobalCount:        0,
					RequestPathTypeNum: 1,
				},
				BatchQueryState: interfaces.BatchQueryState{
					BatchSize: 50,
				},
			}

			typePath := interfaces.RelationTypePath{
				ID: 1,
				ObjectTypes: []interfaces.ObjectTypeWithKeyField{
					{OTID: sourceObjectTypeID},
					{OTID: "ot2"},
				},
				TypeEdges: []interfaces.TypeEdge{
					{
						RelationTypeId:     "rt1",
						SourceObjectTypeId: sourceObjectTypeID,
						TargetObjectTypeId: "ot2",
						Direction:          interfaces.DIRECTION_FORWARD,
						RelationType: interfaces.RelationType{
							MappingRules: []interfaces.Mapping{
								{
									SourceProp: interfaces.SimpleProperty{Name: "id"},
									TargetProp: interfaces.SimpleProperty{Name: "target_id"},
								},
							},
						},
					},
				},
			}

			startObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"id": "123"},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        sourceObjectTypeID,
						PrimaryKeys: []string{"id"},
					},
				},
			}

			objectsMap := make(map[string]interfaces.ObjectInfoInSubgraph)

			result, err := service.expandObjectPathsBatch(ctx, query, typePath, startObjects, objectsMap)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 0)
		})
	})
}

func Test_knowledgeNetworkService_getNextObjectsBatchByRelation(t *testing.T) {
	Convey("Test knowledgeNetworkService getNextObjectsBatchByRelation", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ots := omock.NewMockObjectTypeService(mockCtrl)

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			ots:        ots,
		}

		ctx := context.Background()
		knID := "kn1"
		branch := "main"

		Convey("成功 - 正向关系获取下一层对象", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot1",
				TargetObjectTypeId: "ot2",
				Direction:          interfaces.DIRECTION_FORWARD,
				RelationType: interfaces.RelationType{
					SourceObjectTypeID: "ot1",
					TargetObjectTypeID: "ot2",
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot2",
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"target_id": "123", "name": "test"},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot2",
						PrimaryKeys: []string{"target_id"},
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(nextObjects, nil)

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(len(result), ShouldEqual, 1)
		})

		Convey("成功 - 复合键候选在limit前按记录分组", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
				PageQuery: interfaces.PageQuery{
					Limit: 1,
				},
			}
			batch := []interfaces.LevelObject{
				{
					ObjectID: "employee-E01",
					ObjectData: map[string]any{
						"employee_code": "U001",
						"org_code":      "A",
					},
				},
			}
			mappingRules := compositeEmployeeProjectMappingRules()
			edge := &interfaces.TypeEdge{
				RelationTypeId:     "employee-project",
				SourceObjectTypeId: "employee",
				TargetObjectTypeId: "project",
				Direction:          interfaces.DIRECTION_FORWARD,
				RelationType: interfaces.RelationType{
					RTID:               "employee-project",
					SourceObjectTypeID: "employee",
					TargetObjectTypeID: "project",
					MappingRules:       mappingRules,
				},
			}
			service.proxy = &knowledgeNetworkProxyResolverStub{}
			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"membership_employee_code": "U001",
							"membership_employee_org":  "A",
							"membership_project_code":  "PR001",
							"membership_project_org":   "A",
						},
						{
							"membership_employee_code": "U001",
							"membership_employee_org":  "A",
							"membership_project_code":  "PR002",
							"membership_project_org":   "B",
						},
					},
				},
			}

			candidates := []map[string]any{
				{"project_code": "PR001", "org_code": "B"},
				{"project_code": "PR001", "org_code": "A"},
				{"project_code": "PR002", "org_code": "B"},
			}
			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
					So(q.Limit, ShouldEqual, 1)
					So(matchesTestCondition(q.ActualCondition, candidates[0]), ShouldBeFalse)
					So(matchesTestCondition(q.ActualCondition, candidates[1]), ShouldBeTrue)
					So(matchesTestCondition(q.ActualCondition, candidates[2]), ShouldBeTrue)

					var hits []map[string]any
					for _, candidate := range candidates {
						if matchesTestCondition(q.ActualCondition, candidate) {
							hits = append(hits, candidate)
						}
						if len(hits) == q.Limit {
							break
						}
					}
					return interfaces.Objects{
						Datas: hits,
						ObjectType: &interfaces.ObjectType{
							ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
								OTID:        "project",
								PrimaryKeys: []string{"project_code", "org_code"},
							},
						},
					}, nil
				})

			result, err := service.getNextObjectsBatchByRelation(
				ctx,
				query,
				batch,
				edge,
				interfaces.ObjectTypeWithKeyField{OTID: "project"},
			)
			So(err, ShouldBeNil)
			So(result, ShouldContainKey, "employee-E01")
			So(result["employee-E01"].Datas, ShouldResemble, []map[string]any{
				{"project_code": "PR001", "org_code": "A"},
			})
		})

		Convey("成功 - 反向关系获取下一层对象-1", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"target_id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot2",
				TargetObjectTypeId: "ot1",
				Direction:          interfaces.DIRECTION_BACKWARD,
				RelationType: interfaces.RelationType{
					SourceObjectTypeID: "ot1",
					TargetObjectTypeID: "ot2",
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot1",
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"id": "123", "name": "test"},
				},
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        "ot1",
						PrimaryKeys: []string{"id"},
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(nextObjects, nil)

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})

		Convey("成功 - 无查询条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID:   "obj1",
					ObjectData: map[string]any{},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot1",
				TargetObjectTypeId: "ot2",
				Direction:          interfaces.DIRECTION_FORWARD,
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot2",
			}

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldBeNil)
			So(result, ShouldBeNil)
		})

		Convey("失败 - 获取对象错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot1",
				TargetObjectTypeId: "ot2",
				Direction:          interfaces.DIRECTION_FORWARD,
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot2",
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).Return(interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})

		Convey("成功 - 反向关系获取下一层对象", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"target_id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot2",
				TargetObjectTypeId: "ot1",
				Direction:          interfaces.DIRECTION_BACKWARD,
				RelationType: interfaces.RelationType{
					SourceObjectTypeID: "ot1",
					TargetObjectTypeID: "ot2",
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot1",
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"id": "123"},
				},
				TotalCount: new(int64(1)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: "ot1",
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
				So(q.ObjectTypeID, ShouldEqual, "ot1")
				return nextObjects, nil
			})

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})

		Convey("成功 - 多个条件和对象类过滤条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:   knID,
				Branch: branch,
			}

			batch := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
				{
					ObjectID: "obj2",
					ObjectData: map[string]any{
						"id": "456",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId:     "rt1",
				SourceObjectTypeId: "ot1",
				TargetObjectTypeId: "ot2",
				Direction:          interfaces.DIRECTION_FORWARD,
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			objectType := interfaces.ObjectTypeWithKeyField{
				OTID: "ot2",
				ActualCondition: &cond.CondCfg{
					Name:      "status",
					Operation: "==",
					Value:     "active",
				},
				PageQuery: interfaces.PageQuery{
					Sort: []*interfaces.SortParams{
						{
							Field:     "name",
							Direction: interfaces.ASC_DIRECTION,
						},
					},
					Limit: 100,
				},
			}

			nextObjects := interfaces.Objects{
				Datas: []map[string]any{
					{"target_id": "123", "status": "active"},
					{"target_id": "456", "status": "active"},
				},
				TotalCount: new(int64(2)),
				ObjectType: &interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: "ot2",
					},
				},
			}

			ots.EXPECT().GetObjectsByObjectTypeID(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, q *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
				So(q.ActualCondition, ShouldNotBeNil)
				So(q.Sort, ShouldNotBeNil)
				So(q.Limit, ShouldEqual, 100)
				return nextObjects, nil
			})

			result, err := service.getNextObjectsBatchByRelation(ctx, query, batch, edge, objectType)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})
	})
}

func Test_knowledgeNetworkService_buildBatchConditions(t *testing.T) {
	Convey("Test knowledgeNetworkService buildBatchConditions", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			proxy:      &knowledgeNetworkProxyResolverStub{},
		}

		ctx := context.Background()
		knID := "kn1"

		Convey("成功 - 直接映射构建条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(len(conditions), ShouldBeGreaterThan, 0)
			So(viewDataMap, ShouldNotBeNil)
		})

		Convey("成功 - 间接映射构建条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"view_id":        "123",
							"view_target_id": "456",
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(viewDataMap, ShouldNotBeNil)
		})

		Convey("成功 - 混合映射", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
				{
					ObjectID: "obj2",
					ObjectData: map[string]any{
						"id": "456",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					MappingRules: []interfaces.Mapping{
						{
							SourceProp: interfaces.SimpleProperty{Name: "id"},
							TargetProp: interfaces.SimpleProperty{Name: "target_id"},
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(viewDataMap, ShouldNotBeNil)
		})
	})
}

func Test_knowledgeNetworkService_buildIndirectBatchConditions(t *testing.T) {
	Convey("Test knowledgeNetworkService buildIndirectBatchConditions", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			proxy:      &knowledgeNetworkProxyResolverStub{},
		}

		ctx := context.Background()
		knID := "kn1"

		Convey("失败 - 视图ID为空", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: &interfaces.ResourceInfo{
							ID: "",
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(conditions, ShouldBeNil)
			So(viewDataMap, ShouldBeNil)
		})

		Convey("成功 - 构建间接映射条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"view_id":        "123",
							"view_target_id": "456",
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(viewDataMap, ShouldNotBeNil)
			So(len(viewDataMap), ShouldBeGreaterThan, 0)
		})

		Convey("失败 - 获取视图数据错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				err: httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError),
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldNotBeNil)
			So(conditions, ShouldBeNil)
			So(viewDataMap, ShouldBeNil)
		})

		Convey("成功 - 反向映射构建条件", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"target_id": "456", // For reverse mapping, batchGetViewData uses TargetMappingRules and needs the target_id field.
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"view_id":        "123",
							"view_target_id": "456",
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, false)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(len(conditions), ShouldBeGreaterThan, 0)
			So(viewDataMap, ShouldNotBeNil)
			So(len(viewDataMap), ShouldBeGreaterThan, 0)
			So(len(viewDataMap["obj1"]), ShouldEqual, 1)
		})

		Convey("成功 - 空视图数据", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(len(conditions), ShouldEqual, 0)
			So(len(viewDataMap), ShouldEqual, 0)
		})

		Convey("成功 - 单个映射规则且多个值使用in操作", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
				{
					ObjectID: "obj2",
					ObjectData: map[string]any{
						"id": "456",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
					MappingRules: &interfaces.InDirectMapping{
						BackingDataSource: resourceBacking("res1"),
						SourceMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "id"},
								TargetProp: interfaces.SimpleProperty{Name: "view_id"},
							},
						},
						TargetMappingRules: []interfaces.Mapping{
							{
								SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
								TargetProp: interfaces.SimpleProperty{Name: "target_id"},
							},
						},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{"view_id": "123", "view_target_id": "789"},
						{"view_id": "456", "view_target_id": "790"},
					},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(ctx, query, currentLevelObjects, edge, true)
			So(err, ShouldBeNil)
			So(conditions, ShouldNotBeNil)
			So(len(conditions), ShouldEqual, 1)
			So(conditions[0].Operation, ShouldEqual, "in")
			So(viewDataMap, ShouldNotBeNil)
		})

		Convey("成功 - 复合键按中间表记录生成OR包含AND", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{KNID: knID}
			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "employee-E01",
					ObjectData: map[string]any{
						"employee_code": "U001",
						"org_code":      "A",
					},
				},
			}
			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName:       "employee-project",
					MappingRules: compositeEmployeeProjectMappingRules(),
				},
			}
			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"membership_employee_code": "U001",
							"membership_employee_org":  "A",
							"membership_project_code":  "PR001",
							"membership_project_org":   "A",
						},
						{
							"membership_employee_code": "U001",
							"membership_employee_org":  "A",
							"membership_project_code":  "PR002",
							"membership_project_org":   "B",
						},
					},
				},
			}

			conditions, viewDataMap, err := service.buildIndirectBatchConditions(
				ctx,
				query,
				currentLevelObjects,
				edge,
				true,
			)
			So(err, ShouldBeNil)
			So(viewDataMap["employee-E01"], ShouldHaveLength, 2)
			So(conditions, ShouldHaveLength, 1)
			So(conditions[0].Operation, ShouldEqual, cond.OperationOr)
			So(conditions[0].SubConds, ShouldHaveLength, 2)
			So(conditions[0].SubConds[0].Operation, ShouldEqual, cond.OperationAnd)
			So(conditions[0].SubConds[1].Operation, ShouldEqual, cond.OperationAnd)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR001",
				"org_code":     "A",
			}), ShouldBeTrue)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR002",
				"org_code":     "B",
			}), ShouldBeTrue)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR001",
				"org_code":     "B",
			}), ShouldBeFalse)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR999",
				"org_code":     "A",
			}), ShouldBeFalse)
		})

		Convey("成功 - 复合键条件去重并按子条件上限分组", func() {
			uniqueTargetCount := cond.MaxSubCondition + 1
			entries := make([]map[string]any, 0, uniqueTargetCount+1)
			for i := 0; i < uniqueTargetCount; i++ {
				entries = append(entries, map[string]any{
					"membership_employee_code": "U001",
					"membership_employee_org":  "A",
					"membership_project_code":  fmt.Sprintf("PR%03d", i),
					"membership_project_org":   fmt.Sprintf("ORG%03d", i),
				})
			}
			entries = append(entries, map[string]any{
				"membership_employee_code": "U001",
				"membership_employee_org":  "A",
				"membership_project_code":  "PR000",
				"membership_project_org":   "ORG000",
			})

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{Entries: entries},
			}
			conditions, viewDataMap, err := service.buildIndirectBatchConditions(
				ctx,
				&interfaces.SubGraphQueryBaseOnSource{KNID: knID},
				[]interfaces.LevelObject{
					{
						ObjectID: "employee-E01",
						ObjectData: map[string]any{
							"employee_code": "U001",
							"org_code":      "A",
						},
					},
				},
				&interfaces.TypeEdge{
					RelationType: interfaces.RelationType{
						RTName:       "employee-project",
						MappingRules: compositeEmployeeProjectMappingRules(),
					},
				},
				true,
			)
			So(err, ShouldBeNil)
			So(viewDataMap["employee-E01"], ShouldHaveLength, uniqueTargetCount+1)
			So(conditions, ShouldHaveLength, 1)
			So(maxConditionFanOut(conditions[0]), ShouldBeLessThanOrEqualTo, cond.MaxSubCondition)
			So(countConditionOperations(conditions[0], cond.OperationAnd), ShouldEqual, uniqueTargetCount)

			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR000",
				"org_code":     "ORG000",
			}), ShouldBeTrue)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": fmt.Sprintf("PR%03d", uniqueTargetCount-1),
				"org_code":     fmt.Sprintf("ORG%03d", uniqueTargetCount-1),
			}), ShouldBeTrue)
			So(matchesTestCondition(conditions[0], map[string]any{
				"project_code": "PR000",
				"org_code":     "ORG001",
			}), ShouldBeFalse)

			fieldsMap := map[string]*cond.DataProperty{
				"project_code": {
					Name:        "project_code",
					Type:        dtype.DATATYPE_STRING,
					MappedField: cond.Field{Name: "project_code"},
				},
				"org_code": {
					Name:        "org_code",
					Type:        dtype.DATATYPE_STRING,
					MappedField: cond.Field{Name: "org_code"},
				},
			}
			_, err = cond.RewriteCondition(ctx, conditions[0], fieldsMap, nil)
			So(err, ShouldBeNil)
		})
	})
}

func Test_knowledgeNetworkService_compositeIndirectRelationFixture(t *testing.T) {
	Convey("Test composite indirect relation fixture", t, func() {
		service := &knowledgeNetworkService{
			appSetting: &common.AppSetting{},
			proxy:      &knowledgeNetworkProxyResolverStub{},
		}
		service.vba = &vegaStubForKNQuery{
			resp: &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{
					{"membership_id": "M01", "membership_employee_code": "U001", "membership_employee_org": "A", "membership_project_code": "PR001", "membership_project_org": "A"},
					{"membership_id": "M02", "membership_employee_code": "U001", "membership_employee_org": "A", "membership_project_code": "PR002", "membership_project_org": "A"},
					{"membership_id": "M03", "membership_employee_code": "U001", "membership_employee_org": "B", "membership_project_code": "PR001", "membership_project_org": "B"},
					{"membership_id": "M04", "membership_employee_code": "U002", "membership_employee_org": "A", "membership_project_code": "PR001", "membership_project_org": "A"},
					{"membership_id": "M05", "membership_employee_code": "U001", "membership_employee_org": "Z", "membership_project_code": "PR003", "membership_project_org": "C"},
					{"membership_id": "M06", "membership_employee_code": "U999", "membership_employee_org": "A", "membership_project_code": "PR003", "membership_project_org": "C"},
					{"membership_id": "M07", "membership_employee_code": "U001", "membership_employee_org": "A", "membership_project_code": "PR003", "membership_project_org": "Z"},
					{"membership_id": "M08", "membership_employee_code": "U001", "membership_employee_org": "A", "membership_project_code": "PR999", "membership_project_org": "C"},
					{"membership_id": "M09", "membership_employee_code": "U999", "membership_employee_org": "Z", "membership_project_code": "PR999", "membership_project_org": "Z"},
					{"membership_id": "M10", "membership_employee_code": "U003", "membership_employee_org": "C", "membership_project_code": "PR003", "membership_project_org": "C"},
					{"membership_id": "M11", "membership_employee_code": "U001", "membership_employee_org": "B", "membership_project_code": "PR003", "membership_project_org": "C"},
					{"membership_id": "M12", "membership_employee_code": "U002", "membership_employee_org": "A", "membership_project_code": "PR001", "membership_project_org": "B"},
				},
			},
		}
		currentLevelObjects := []interfaces.LevelObject{
			{ObjectID: "E01", ObjectData: map[string]any{"employee_code": "U001", "org_code": "A"}},
			{ObjectID: "E02", ObjectData: map[string]any{"employee_code": "U001", "org_code": "B"}},
			{ObjectID: "E03", ObjectData: map[string]any{"employee_code": "U002", "org_code": "A"}},
			{ObjectID: "E04", ObjectData: map[string]any{"employee_code": "U003", "org_code": "C"}},
		}
		edge := &interfaces.TypeEdge{
			RelationType: interfaces.RelationType{
				RTName:       "employee-project",
				MappingRules: compositeEmployeeProjectMappingRules(),
			},
		}

		conditions, viewDataMap, err := service.buildIndirectBatchConditions(
			context.Background(),
			&interfaces.SubGraphQueryBaseOnSource{KNID: "kn1"},
			currentLevelObjects,
			edge,
			true,
		)
		So(err, ShouldBeNil)
		So(conditions, ShouldHaveLength, 4)
		So(conditions[3].Operation, ShouldEqual, cond.OperationAnd)
		So(conditions[3].SubConds, ShouldHaveLength, 2)
		So(viewDataMap["E01"], ShouldHaveLength, 4)
		So(viewDataMap["E02"], ShouldHaveLength, 2)
		So(viewDataMap["E03"], ShouldHaveLength, 2)
		So(viewDataMap["E04"], ShouldHaveLength, 1)

		nextObjects := interfaces.Objects{
			Datas: []map[string]any{
				{"project_uid": "P01", "project_code": "PR001", "org_code": "A"},
				{"project_uid": "P02", "project_code": "PR001", "org_code": "B"},
				{"project_uid": "P03", "project_code": "PR002", "org_code": "A"},
				{"project_uid": "P04", "project_code": "PR003", "org_code": "C"},
			},
		}
		result := make(map[string]interfaces.Objects)
		service.mapResultsToObjects(currentLevelObjects, nextObjects, result, edge, true, viewDataMap)

		projectIDs := func(objects interfaces.Objects) []string {
			ids := make([]string, 0, len(objects.Datas))
			for _, project := range objects.Datas {
				ids = append(ids, project["project_uid"].(string))
			}
			return ids
		}
		So(projectIDs(result["E01"]), ShouldResemble, []string{"P01", "P03"})
		So(projectIDs(result["E02"]), ShouldResemble, []string{"P02", "P04"})
		So(projectIDs(result["E03"]), ShouldResemble, []string{"P01", "P02"})
		So(projectIDs(result["E04"]), ShouldResemble, []string{"P04"})
		So(*result["E01"].TotalCount+*result["E02"].TotalCount+*result["E03"].TotalCount+*result["E04"].TotalCount, ShouldEqual, int64(7))
	})
}

func Test_knowledgeNetworkService_batchGetViewData(t *testing.T) {
	Convey("Test knowledgeNetworkService batchGetViewData", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}

		service := &knowledgeNetworkService{
			appSetting: appSetting,
			proxy:      &knowledgeNetworkProxyResolverStub{},
		}

		ctx := context.Background()
		knID := "kn1"

		Convey("成功 - 批量获取视图数据", func() {
			proxy := &knowledgeNetworkProxyResolverStub{}
			service.proxy = proxy
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID:                  knID,
				CommonQueryParameters: interfaces.CommonQueryParameters{IgnoreLocalIndex: true},
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationTypeId: "rt1",
				RelationType: interfaces.RelationType{
					RTID:   "rt1",
					RTName: "relation1",
				},
			}

			mappingRules := &interfaces.InDirectMapping{
				BackingDataSource: resourceBacking("res1"),
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
				TargetMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
						TargetProp: interfaces.SimpleProperty{Name: "target_id"},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{
							"view_id":        "123",
							"view_target_id": "456",
						},
					},
				},
			}

			result, err := service.batchGetViewData(ctx, query, edge, currentLevelObjects, mappingRules, true)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(service.vba.(*vegaStubForKNQuery).lastParams.IgnoreLocalIndex, ShouldNotBeNil)
			So(*service.vba.(*vegaStubForKNQuery).lastParams.IgnoreLocalIndex, ShouldBeTrue)
			So(len(result), ShouldBeGreaterThan, 0)
			So(proxy.bindings, ShouldHaveLength, 1)
			So(proxy.bindings[0], ShouldResemble, interfaces.TrustedProxyBinding{
				KNID:       knID,
				ChildType:  interfaces.PermissionResourceTypeRelationType,
				ChildID:    "rt1",
				TargetType: interfaces.ProxyTargetTypeResource,
				TargetID:   "res1",
				Operation:  interfaces.PermissionOperationQueryData,
			})
		})

		Convey("失败 - 获取视图数据错误", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			mappingRules := &interfaces.InDirectMapping{
				BackingDataSource: resourceBacking("res1"),
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				err: httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError),
			}

			result, err := service.batchGetViewData(ctx, query, edge, currentLevelObjects, mappingRules, true)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})

		Convey("成功 - 批量处理多个对象", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			// Create an object list larger than the batch size, where the batch size is 50.
			currentLevelObjects := make([]interfaces.LevelObject, 60)
			for i := 0; i < 60; i++ {
				currentLevelObjects[i] = interfaces.LevelObject{
					ObjectID: fmt.Sprintf("obj%d", i),
					ObjectData: map[string]any{
						"id": fmt.Sprintf("%d", i),
					},
				}
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			mappingRules := &interfaces.InDirectMapping{
				BackingDataSource: resourceBacking("res1"),
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
				TargetMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "view_target_id"},
						TargetProp: interfaces.SimpleProperty{Name: "target_id"},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{"view_id": "0", "view_target_id": "100"},
						{"view_id": "1", "view_target_id": "101"},
					},
				},
			}

			result, err := service.batchGetViewData(ctx, query, edge, currentLevelObjects, mappingRules, true)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})

		Convey("成功 - 单个映射规则使用in操作", func() {
			query := &interfaces.SubGraphQueryBaseOnSource{
				KNID: knID,
			}

			currentLevelObjects := []interfaces.LevelObject{
				{
					ObjectID: "obj1",
					ObjectData: map[string]any{
						"id": "123",
					},
				},
				{
					ObjectID: "obj2",
					ObjectData: map[string]any{
						"id": "456",
					},
				},
			}

			edge := &interfaces.TypeEdge{
				RelationType: interfaces.RelationType{
					RTName: "relation1",
				},
			}

			mappingRules := &interfaces.InDirectMapping{
				BackingDataSource: resourceBacking("res1"),
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
			}

			service.vba = &vegaStubForKNQuery{
				resp: &interfaces.DatasetQueryResponse{
					Entries: []map[string]any{
						{"view_id": "123"},
						{"view_id": "456"},
					},
				},
			}

			result, err := service.batchGetViewData(ctx, query, edge, currentLevelObjects, mappingRules, true)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
		})
	})
}

func Test_knowledgeNetworkService_mapViewDataToObjects(t *testing.T) {
	Convey("Test knowledgeNetworkService mapViewDataToObjects", t, func() {
		service := &knowledgeNetworkService{}

		Convey("成功 - 映射视图数据到对象", func() {
			viewData := []map[string]any{
				{
					"view_id":        "123",
					"view_target_id": "456",
				},
			}

			batchConditions := []*cond.CondCfg{
				{
					Name:      "view_id",
					Operation: "==",
					Value:     "123",
				},
			}

			objectMapping := map[int]string{
				0: "obj1",
			}

			mappingRules := &interfaces.InDirectMapping{
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
			}

			result := make(map[string][]map[string]any)

			service.mapViewDataToObjects(viewData, batchConditions, objectMapping, mappingRules, true, result)
			So(len(result), ShouldBeGreaterThan, 0)
		})

		Convey("成功 - 空视图数据", func() {
			viewData := []map[string]any{}

			batchConditions := []*cond.CondCfg{}
			objectMapping := map[int]string{}
			mappingRules := &interfaces.InDirectMapping{}

			result := make(map[string][]map[string]any)

			service.mapViewDataToObjects(viewData, batchConditions, objectMapping, mappingRules, true, result)
			So(len(result), ShouldEqual, 0)
		})

		Convey("成功 - 条件索引越界", func() {
			viewData := []map[string]any{
				{
					"view_id":        "123",
					"view_target_id": "456",
				},
			}

			batchConditions := []*cond.CondCfg{
				{
					Name:      "view_id",
					Operation: "==",
					Value:     "123",
				},
			}

			objectMapping := map[int]string{
				0: "obj1",
				5: "obj2", // Index 5 exceeds batchConditions length.
			}

			mappingRules := &interfaces.InDirectMapping{
				SourceMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"},
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
			}

			result := make(map[string][]map[string]any)

			service.mapViewDataToObjects(viewData, batchConditions, objectMapping, mappingRules, true, result)
			So(len(result), ShouldBeGreaterThan, 0)
		})

		Convey("成功 - 反向映射规则", func() {
			viewData := []map[string]any{
				{
					"id":             "123", // For reverse mapping, CheckViewDataMatchesCondition uses SourceProp.Name, which is "id".
					"view_id":        "123",
					"view_target_id": "456",
				},
			}

			batchConditions := []*cond.CondCfg{
				{
					Name:      "id", // The condition field name should correspond to SourceProp.Name.
					Operation: "==",
					Value:     "123",
				},
			}

			objectMapping := map[int]string{
				0: "obj1",
			}

			mappingRules := &interfaces.InDirectMapping{
				TargetMappingRules: []interfaces.Mapping{
					{
						SourceProp: interfaces.SimpleProperty{Name: "id"}, // Use SourceProp.Name for reverse mapping.
						TargetProp: interfaces.SimpleProperty{Name: "view_id"},
					},
				},
			}

			result := make(map[string][]map[string]any)

			service.mapViewDataToObjects(viewData, batchConditions, objectMapping, mappingRules, false, result)
			So(len(result), ShouldBeGreaterThan, 0)
			So(len(result["obj1"]), ShouldEqual, 1)
		})
	})
}

type vegaStubForKNQuery struct {
	interfaces.VegaBackendAccess
	lastParams *interfaces.ResourceDataQueryParams
	resp       *interfaces.DatasetQueryResponse
	err        error
}

func (v *vegaStubForKNQuery) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	v.lastParams = params
	if v.err != nil {
		return nil, v.err
	}
	if v.resp != nil && v.resp.Paging == nil {
		response := *v.resp
		response.Paging = &interfaces.ResourceDataPagingResponse{}
		return &response, nil
	}
	return v.resp, nil
}

func (v *vegaStubForKNQuery) GetResourceSchema(context.Context, string) (*interfaces.ResourceSchemaResponse, error) {
	return &interfaces.ResourceSchemaResponse{SchemaDefinition: []map[string]any{}}, nil
}

func resourceBacking(id string) *interfaces.ResourceInfo {
	return &interfaces.ResourceInfo{
		Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
		ID:   id,
	}
}

func compositeEmployeeProjectMappingRules() *interfaces.InDirectMapping {
	return &interfaces.InDirectMapping{
		BackingDataSource: resourceBacking("membership-resource"),
		SourceMappingRules: []interfaces.Mapping{
			{
				SourceProp: interfaces.SimpleProperty{Name: "employee_code"},
				TargetProp: interfaces.SimpleProperty{Name: "membership_employee_code"},
			},
			{
				SourceProp: interfaces.SimpleProperty{Name: "org_code"},
				TargetProp: interfaces.SimpleProperty{Name: "membership_employee_org"},
			},
		},
		TargetMappingRules: []interfaces.Mapping{
			{
				SourceProp: interfaces.SimpleProperty{Name: "membership_project_code"},
				TargetProp: interfaces.SimpleProperty{Name: "project_code"},
			},
			{
				SourceProp: interfaces.SimpleProperty{Name: "membership_project_org"},
				TargetProp: interfaces.SimpleProperty{Name: "org_code"},
			},
		},
	}
}

func maxConditionFanOut(condition *cond.CondCfg) int {
	if condition == nil {
		return 0
	}

	maxFanOut := len(condition.SubConds)
	for _, subCondition := range condition.SubConds {
		if subFanOut := maxConditionFanOut(subCondition); subFanOut > maxFanOut {
			maxFanOut = subFanOut
		}
	}
	return maxFanOut
}

func countConditionOperations(condition *cond.CondCfg, operation string) int {
	if condition == nil {
		return 0
	}

	count := 0
	if condition.Operation == operation {
		count++
	}
	for _, subCondition := range condition.SubConds {
		count += countConditionOperations(subCondition, operation)
	}
	return count
}

// matchesTestCondition evaluates the and/or/==/in subset of conditions the
// subgraph expansion pushes down, so fake object stores can filter like Vega.
func matchesTestCondition(c *cond.CondCfg, data map[string]any) bool {
	if c == nil {
		return true
	}
	switch c.Operation {
	case cond.OperationAnd:
		for _, sub := range c.SubConds {
			if !matchesTestCondition(sub, data) {
				return false
			}
		}
		return true
	case cond.OperationOr:
		for _, sub := range c.SubConds {
			if matchesTestCondition(sub, data) {
				return true
			}
		}
		return false
	case cond.OperationEq:
		return fmt.Sprint(data[c.Name]) == fmt.Sprint(c.Value)
	case cond.OperationIn:
		values, _ := c.Value.([]any)
		for _, v := range values {
			if fmt.Sprint(data[c.Name]) == fmt.Sprint(v) {
				return true
			}
		}
		return false
	default:
		panic("matchesTestCondition: unsupported operation " + c.Operation)
	}
}
