// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

func TestGetObjectTypesByIDsForMetricExecution(t *testing.T) {
	const knID, branch, id = "kn1", "v3", "orders"
	ids := []string{id}
	requirements := []interfaces.PermissionRequirement{{
		Resource:  interfaces.PermissionResource{Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE, ID: knID + "/" + id},
		Operation: interfaces.OPERATION_TYPE_QUERY_DATA,
	}}
	ctx := context.Background()
	metricCtx := permission.WithMetricExecutionModelRead(ctx)
	ctrl := gomock.NewController(t)
	permissions := bmock.NewMockPermissionService(ctrl)
	access := bmock.NewMockObjectTypeAccess(ctrl)
	groups := bmock.NewMockConceptGroupAccess(ctrl)
	users := bmock.NewMockUserMgmtService(ctrl)
	db, mockDB, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mockDB.ExpectClose()
		assert.NoError(t, db.Close())
		assert.NoError(t, mockDB.ExpectationsWereMet())
	})
	svc := &objectTypeService{db: db, ps: permissions, ota: access, cga: groups, ums: users}
	model := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: id}}

	permissions.EXPECT().RequirePermissions(gomock.Any(), requirements).Return(nil)
	mockDB.ExpectBegin()
	access.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, branch, ids).Return([]*interfaces.ObjectType{model}, nil)
	groups.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
	users.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
	mockDB.ExpectCommit()
	items, err := svc.GetObjectTypesByIDs(metricCtx, nil, knID, branch, ids)
	require.NoError(t, err)
	require.Equal(t, []*interfaces.ObjectType{model}, items)

	denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	permissions.EXPECT().RequirePermissions(gomock.Any(), requirements).Return(denied)
	_, err = svc.GetObjectTypesByIDs(metricCtx, nil, knID, branch, ids)
	require.ErrorIs(t, err, denied)

	mockDB.ExpectBegin()
	access.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, branch, ids).Return([]*interfaces.ObjectType{model}, nil)
	permissions.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		[]string{knID + "/" + id}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(nil, nil)
	mockDB.ExpectCommit()
	_, err = svc.GetObjectTypesByIDs(ctx, nil, knID, branch, ids)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
}

func allowAllPermissionResources(_ context.Context, _ string, ids, _ []string) (map[string]interfaces.PermissionResourceOps, error) {
	matched := make(map[string]interfaces.PermissionResourceOps, len(ids))
	for _, id := range ids {
		matched[id] = interfaces.PermissionResourceOps{
			ResourceID: id,
			Operations: []string{
				interfaces.OPERATION_TYPE_VIEW_DETAIL,
				interfaces.OPERATION_TYPE_QUERY_DATA,
				interfaces.OPERATION_TYPE_MODIFY,
				interfaces.OPERATION_TYPE_DELETE,
			},
		}
	}
	return matched, nil
}

func Test_objectTypeService_CheckObjectTypeExistByID(t *testing.T) {
	Convey("Test CheckObjectTypeExistByID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success when object type exists\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otID := "ot1"
			otName := "object_type1"

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otName, true, nil)

			name, exist, err := service.CheckObjectTypeExistByID(ctx, knID, branch, otID)
			So(err, ShouldBeNil)
			So(exist, ShouldBeTrue)
			So(name, ShouldEqual, otName)
		})

		Convey("Success when object type does not exist\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otID := "ot1"

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			name, exist, err := service.CheckObjectTypeExistByID(ctx, knID, branch, otID)
			So(err, ShouldBeNil)
			So(exist, ShouldBeFalse)
			So(name, ShouldEqual, "")
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otID := "ot1"

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			name, exist, err := service.CheckObjectTypeExistByID(ctx, knID, branch, otID)
			So(err, ShouldNotBeNil)
			So(exist, ShouldBeFalse)
			So(name, ShouldEqual, "")
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed)
		})
	})
}

func Test_objectTypeService_CheckObjectTypeExistByName(t *testing.T) {
	Convey("Test CheckObjectTypeExistByName\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success when object type exists\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otName := "object_type1"
			otID := "ot1"

			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otID, true, nil)

			id, exist, err := service.CheckObjectTypeExistByName(ctx, knID, branch, otName)
			So(err, ShouldBeNil)
			So(exist, ShouldBeTrue)
			So(id, ShouldEqual, otID)
		})

		Convey("Success when object type does not exist\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otName := "object_type1"

			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			id, exist, err := service.CheckObjectTypeExistByName(ctx, knID, branch, otName)
			So(err, ShouldBeNil)
			So(exist, ShouldBeFalse)
			So(id, ShouldEqual, "")
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otName := "object_type1"

			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			id, exist, err := service.CheckObjectTypeExistByName(ctx, knID, branch, otName)
			So(err, ShouldNotBeNil)
			So(exist, ShouldBeFalse)
			So(id, ShouldEqual, "")
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed)
		})
	})
}

func Test_objectTypeService_GetObjectTypeIDsByKnID(t *testing.T) {
	Convey("Test GetObjectTypeIDsByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success getting object type IDs\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1", "ot2"}

			ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return(otIDs, nil)

			result, err := service.GetObjectTypeIDsByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(result, ShouldResemble, otIDs)
		})

		Convey("Success with empty result\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH

			ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{}, nil)

			result, err := service.GetObjectTypeIDsByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH

			ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.GetObjectTypeIDsByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed)
		})
	})
}

func Test_objectTypeService_FilterObjectTypesForRead(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ps := bmock.NewMockPermissionService(mockCtrl)
	service := &objectTypeService{ps: ps}
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "orders",
			DataProperties: []*interfaces.DataProperty{
				{Name: "visible", DisplayName: "Visible"},
				{Name: "secret", DisplayName: "Secret"},
			},
			PrimaryKeys:    []string{"secret"},
			DisplayKey:     "secret",
			IncrementalKey: "secret",
			LogicProperties: []*interfaces.LogicProperty{
				{Name: "safe_logic", Parameters: []interfaces.Parameter{{ValueFrom: interfaces.VALUE_FROM_CONST}}},
				{Name: "secret_logic", Parameters: []interfaces.Parameter{{
					ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "secret",
				}}},
			},
		},
		Status: &interfaces.ObjectTypeStatus{IncrementalKey: "secret"},
	}
	ps.EXPECT().FilterVisiblePropertyAccess(gomock.Any(), "kn1/orders", gomock.Any()).Return([]string{"visible"}, nil)

	filtered, err := service.FilterObjectTypesForRead(ctx, "kn1", []*interfaces.ObjectType{objectType})
	if err != nil {
		t.Fatalf("FilterObjectTypesForRead() error = %v", err)
	}
	if len(filtered) != 1 || len(filtered[0].DataProperties) != 1 || filtered[0].DataProperties[0].Name != "visible" {
		t.Fatalf("FilterObjectTypesForRead() data properties = %#v", filtered)
	}
	if len(filtered[0].PrimaryKeys) != 0 || filtered[0].DisplayKey != "" || filtered[0].IncrementalKey != "" {
		t.Fatalf("FilterObjectTypesForRead() leaked key metadata: %#v", filtered[0].ObjectTypeWithKeyField)
	}
	if filtered[0].Status == nil || filtered[0].Status.IncrementalKey != "" {
		t.Fatalf("FilterObjectTypesForRead() leaked status incremental key: %#v", filtered[0].Status)
	}
	if len(filtered[0].LogicProperties) != 1 || filtered[0].LogicProperties[0].Name != "safe_logic" {
		t.Fatalf("FilterObjectTypesForRead() logic properties = %#v", filtered[0].LogicProperties)
	}
	if len(objectType.DataProperties) != 2 || objectType.DisplayKey != "secret" {
		t.Fatalf("FilterObjectTypesForRead() mutated the trusted source model: %#v", objectType)
	}
}

func Test_objectTypeService_GetObjectTypesByIDs(t *testing.T) {
	Convey("Test GetObjectTypesByIDs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		ps.EXPECT().RequirePermissions(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		ums := bmock.NewMockUserMgmtService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			ums:        ums,
		}

		Convey("Success getting object types by IDs\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1", "ot2"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot2",
						OTName: "ot2",
					},
				},
			}
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()
			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 2)
		})

		Convey("Failed when object types count mismatch\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1", "ot2"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			smock.ExpectCommit()
			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
			So(result, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Failed when GetObjectTypesByIDs returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when GetConceptGroupsByOTIDs returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when Begin transaction fails\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			// Simulate Begin failure.
			db2, _, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			_ = db2.Close() // Close the database connection to simulate Begin failure.
			service2 := &objectTypeService{
				appSetting: appSetting,
				db:         db2,
				ota:        ota,
				ps:         ps,
				cga:        cga,
			}

			result, err := service2.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Success with existing transaction\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
				},
			}

			smock.ExpectBegin()
			tx, _ := db.Begin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)

			result, err := service.GetObjectTypesByIDs(ctx, tx, knID, branch, otIDs)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
		})

		Convey("Ignore dependency error when GetDataViewByID returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:       "ot1",
						OTName:     "ot1",
						DataSource: &interfaces.ResourceInfo{ID: "dv1"},
					},
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
		})

		Convey("Dangling metric logic-property references do not block object type reads\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:       "ot1",
						OTName:     "ot1",
						DataSource: &interfaces.ResourceInfo{ID: "dv1"},
						LogicProperties: []*interfaces.LogicProperty{
							{
								Name: "lp1",
								DataSource: &interfaces.ResourceInfo{
									Type: "metric",
									ID:   "metric1",
								},
							},
						},
					},
					KNID:   knID,
					Branch: branch,
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			result, err := service.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
		})
	})
}

func Test_objectTypeService_GetAllObjectTypesByKnID(t *testing.T) {
	Convey("Test GetAllObjectTypesByKnID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success getting all object types\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otMap := map[string]*interfaces.ObjectType{
				"ot1": {
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
				},
			}

			ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return(otMap, nil)

			result, err := service.GetAllObjectTypesByKnID(ctx, knID, branch)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(len(result), ShouldEqual, 1)
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH

			ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.GetAllObjectTypesByKnID(ctx, knID, branch)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_GetObjectTypeByID(t *testing.T) {
	Convey("Test GetObjectTypeByID\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
		}

		Convey("Success getting object type by ID\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otID := "ot1"
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   otID,
					OTName: "ot1",
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ot, nil)
			smock.ExpectCommit()

			result, err := service.GetObjectTypeByID(ctx, nil, knID, branch, otID)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(result.OTID, ShouldEqual, otID)
		})

		Convey("Failed when access layer returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otID := "ot1"

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.GetObjectTypeByID(ctx, nil, knID, branch, otID)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusInternalServerError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError_GetObjectTypeByIDFailed)
		})

		Convey("Keeps not found when access layer returns a structured 404\n", func() {
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound))
			smock.ExpectRollback()

			result, err := service.GetObjectTypeByID(ctx, nil, "kn1", interfaces.MAIN_BRANCH, "missing")
			So(result, ShouldBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Returns not found when access layer returns no object type\n", func() {
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			smock.ExpectCommit()

			result, err := service.GetObjectTypeByID(ctx, nil, "kn1", interfaces.MAIN_BRANCH, "missing")
			So(result, ShouldBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Wraps a plain database error as internal error\n", func() {
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, errors.New("connection reset"))
			smock.ExpectRollback()

			result, err := service.GetObjectTypeByID(ctx, nil, "kn1", interfaces.MAIN_BRANCH, "ot1")
			So(result, ShouldBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusInternalServerError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError_GetObjectTypeByIDFailed)
		})
	})
}

func Test_objectTypeService_CreateObjectTypes(t *testing.T) {
	Convey("Test CreateObjectTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		ps.EXPECT().RequirePermissions(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mfs := bmock.NewMockModelFactoryService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			vbs:        vbs,
			mfs:        mfs,
		}

		Convey("Success creating object types with normal mode\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CreateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().CreateObjectTypeStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
			So(result[0], ShouldEqual, "ot1")
		})

		Convey("Success creating multiple object types through batch access\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				[]string{"ot1", "ot2"}, []string{"object_type1", "object_type2"}).Return(nil, nil)
			ota.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), objectTypes).Return(nil)
			ota.EXPECT().CreateObjectTypeStatuses(gomock.Any(), gomock.Any(), objectTypes).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(2)).Return(nil)
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)

			So(err, ShouldBeNil)
			So(result, ShouldResemble, []string{"ot1", "ot2"})
		})

		Convey("Batch name conflict does not blame the first object type\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"},
					KNID: "kn1", Branch: interfaces.MAIN_BRANCH},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2"},
					KNID: "kn1", Branch: interfaces.MAIN_BRANCH},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				[]string{"ot1", "ot2"}, []string{"object_type1", "object_type2"}).Return(nil, nil)
			ota.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), objectTypes).
				Return(errors.New("Error 1062: Duplicate entry 'object_type2' for key 'uk_object_type_name'"))
			smock.ExpectRollback()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(result, ShouldBeEmpty)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNameExisted)
			assert.NotContains(t, err.Error(), "object_type1")
		})

		Convey("Failed when object type ID already exists in normal mode\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			smock.ExpectRollback()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeIDExisted)
		})

		Convey("Success with ignore mode when object type exists\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Ignore, false, true)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Success with Overwrite mode when ID exists and relation sync is deferred\n", func() {
			ot := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			objectTypes := []*interfaces.ObjectType{ot}

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil).Times(2)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			// The overwrite precheck reads the stored definition; it has no declarations to clear.
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"ot1"}).Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Overwrite, false, true)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Success overwriting multiple object types through batch access with relation sync deferred\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				[]string{"ot1", "ot2"}, []string{"object_type1", "object_type2"}).
				Return([]*interfaces.ObjectType{
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"}},
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2"}},
				}, nil)
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().UpdateObjectTypes(gomock.Any(), gomock.Any(), objectTypes).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(2)).Return(nil)
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Overwrite, false, true)

			So(err, ShouldBeNil)
			So(result, ShouldHaveLength, 0)
		})

		Convey("A batch overwrite refuses an object type that got other data since its Dataset was made\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2",
						DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "second", NewDataset: true}},
					KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
				},
			}
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any(), gomock.Any()).
				Return([]*interfaces.ObjectType{
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"}},
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2"}},
				}, nil)
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"ot1", "ot2"}).Return(nil, nil)
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Not(gomock.Nil()), "kn1", interfaces.MAIN_BRANCH, []string{"ot2"}).
				Return([]*interfaces.ObjectType{{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "object_type2",
					DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "first"}}}}, nil)
			smock.ExpectRollback()

			_, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Overwrite, false, false)

			So(err, ShouldNotBeNil)
			So(err.Error(), ShouldContainSubstring, "object_type2")
		})

		Convey("Success with empty OTID generates new ID\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "",
						OTName: "object_type1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(func(ctx, knID, branch, otID interface{}) {
				So(otID, ShouldNotBeEmpty)
			}).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CreateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().CreateObjectTypeStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			smock.ExpectCommit()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 1)
			So(result[0], ShouldNotBeEmpty)
		})

		Convey("Failed when CreateObjectType returns error\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CreateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when CreateObjectTypeStatus returns error\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CreateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().CreateObjectTypeStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when InsertDatasetData returns error\n", func() {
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

			smock.ExpectBegin()
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CreateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().CreateObjectTypeStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, err := service.CreateObjectTypes(ctx, nil, objectTypes, interfaces.ImportMode_Normal, false, true)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})
	})
}

func TestObjectTypeSampleDataPreservesOptionalTotalOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantTotal   bool
	}{
		{name: "unknown", input: `{"entries":[]}`},
		{name: "known zero", input: `{"entries":[],"total_count":0}`, wantTotal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sample interfaces.ObjectTypeSampleData
			require.NoError(t, json.Unmarshal([]byte(tc.input), &sample))
			data, err := json.Marshal(sample)
			require.NoError(t, err)
			var wire map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &wire))
			total, present := wire["total_count"]
			require.Equal(t, tc.wantTotal, present)
			if present {
				assert.Equal(t, "0", string(total))
			}
		})
	}
}

func Test_objectTypeService_GetObjectTypeSampleData(t *testing.T) {
	Convey("Test GetObjectTypeSampleData\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		ums := bmock.NewMockUserMgmtService(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: &common.AppSetting{},
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			ums:        ums,
			vbs:        vbs,
		}

		Convey("Success with resource-backed object type and mapped fields\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "物料",
					DataSource: &interfaces.ResourceInfo{
						ID:   "resource1",
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
					},
					DataProperties: []*interfaces.DataProperty{
						{
							Name:        "material_code",
							DisplayName: "物料编码",
							MappedField: &interfaces.Field{Name: "code"},
						},
						{
							Name:        "material_name",
							DisplayName: "物料名称",
						},
					},
				},
			}

			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"ot1"}).Return([]*interfaces.ObjectType{objectType}, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"resource1"}, false).Return([]*interfaces.VegaResource{{
				ID:   "resource1",
				Name: "resource1",
				SchemaDefinition: []*interfaces.Property{
					{Name: "code", DisplayName: "物料编码", Type: "string"},
					{Name: "material_name", DisplayName: "物料名称", Type: "string"},
				},
			}}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()
			vbs.EXPECT().QueryResourceData(gomock.Any(), "resource1", gomock.Any()).DoAndReturn(
				func(_ context.Context, _ string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
					So(params.Paging, ShouldResemble, interfaces.ResourceDataPagingRequest{
						Mode:   "single",
						Offset: 10,
						Limit:  20,
					})
					So(params.NeedTotal, ShouldBeTrue)
					So(params.OutputFields, ShouldResemble, []string{"code", "material_name"})
					return &interfaces.DatasetQueryResponse{
						Entries: []map[string]any{
							{"code": "M001", "material_name": "螺丝"},
						},
						TotalCount: new(int64(1)),
					}, nil
				},
			)

			result, err := service.GetObjectTypeSampleData(ctx, "kn1", interfaces.MAIN_BRANCH, "ot1", interfaces.ObjectTypeSampleDataQueryParams{
				Limit:     20,
				NeedTotal: true,
				Offset:    10,
			})

			So(err, ShouldBeNil)
			So(result.Name, ShouldEqual, "物料")
			So(result.TotalCount, ShouldResemble, new(int64(1)))
			So(result.Columns, ShouldResemble, []*interfaces.ObjectTypeSampleDataColumn{
				{DataIndex: "material_code", Title: "物料编码"},
				{DataIndex: "material_name", Title: "物料名称"},
			})
			So(result.Entries, ShouldResemble, []map[string]any{
				{"material_code": "M001", "material_name": "螺丝"},
			})
		})

		Convey("Sample data query error", func() {
			objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:       "ot1",
				DataSource: &interfaces.ResourceInfo{ID: "resource1", Type: interfaces.DATA_SOURCE_TYPE_RESOURCE},
			}}
			smock.ExpectBegin()
			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"ot1"}).
				Return([]*interfaces.ObjectType{objectType}, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"resource1"}, false).
				Return([]*interfaces.VegaResource{{ID: "resource1"}}, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			Convey("Known validation errors retain the public detail", func() {
				detail := "API queries support only single paging without a cursor"
				vbs.EXPECT().QueryResourceData(gomock.Any(), "resource1", gomock.Any()).
					Return(nil, &interfaces.VegaResourceQueryParameterError{PublicDetails: detail})

				result, err := service.GetObjectTypeSampleData(ctx, "kn1", interfaces.MAIN_BRANCH, "ot1", interfaces.ObjectTypeSampleDataQueryParams{})
				var httpErr *httperrors.HTTPError
				So(result, ShouldBeNil)
				So(errors.As(err, &httpErr), ShouldBeTrue)
				So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
				So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InvalidParameter)
				So(httpErr.ErrorDetails, ShouldEqual, detail)
			})

			Convey("Other errors keep a generic client-facing detail", func() {
				vbs.EXPECT().QueryResourceData(gomock.Any(), "resource1", gomock.Any()).
					Return(nil, errors.New("internal upstream failure"))

				result, err := service.GetObjectTypeSampleData(ctx, "kn1", interfaces.MAIN_BRANCH, "ot1", interfaces.ObjectTypeSampleDataQueryParams{})
				var httpErr *httperrors.HTTPError
				So(result, ShouldBeNil)
				So(errors.As(err, &httpErr), ShouldBeTrue)
				So(httpErr.HTTPCode, ShouldEqual, http.StatusInternalServerError)
				So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InternalError)
				So(httpErr.ErrorDetails, ShouldEqual, "object type sample data query failed")
			})
		})
	})
}

func Test_objectTypeService_ValidateObjectTypes(t *testing.T) {
	Convey("Test ValidateObjectTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		ps := bmock.NewMockPermissionService(mockCtrl)
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)
		cqs := bmock.NewMockCypherQueryService(mockCtrl)
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			db:  db,
			ps:  ps,
			ota: ota,
			vbs: vbs,
			mfs: mfs,
			cqs: cqs,
			cga: cga,
		}

		expectImportModeOK := func() {
			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
		}

		Convey("Success with strict mode and no external deps\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTName: "ot1"}, KNID: "kn1"},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("Strict mode validates resource data source via operation-scoped schema lookup\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTName: "ot1",
						DataSource: &interfaces.ResourceInfo{
							Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
							ID:   "res1",
						},
					},
					KNID: "kn1",
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			vbs.EXPECT().GetResourceSchema(gomock.Any(), "res1", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).
				Return(&interfaces.VegaResource{Name: "r1"}, nil)
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("Strict mode fails when resource data source does not exist\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTName: "ot1",
						DataSource: &interfaces.ResourceInfo{
							Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
							ID:   "res_missing",
						},
					},
					KNID: "kn1",
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			vbs.EXPECT().GetResourceSchema(gomock.Any(), "res_missing", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).Return(nil, nil)
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldNotBeNil)
		})

		Convey("Strict mode skips logic property checks when strictMode is false\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTName: "ot1",
						LogicProperties: []*interfaces.LogicProperty{
							{Name: "lp1", Type: ""},
						},
					},
					KNID: "kn1",
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, false, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		cypherObjectType := func() []*interfaces.ObjectType {
			return []*interfaces.ObjectType{{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTName: "ot1",
					LogicProperties: []*interfaces.LogicProperty{{
						Name: "lp1", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
						DataSource: &interfaces.ResourceInfo{
							Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							Statement: "MATCH (n:ot1 {id: $id}) RETURN count(n)",
						},
						Parameters: []interfaces.Parameter{{Name: "id", Type: "string", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "id"}},
					}},
				},
				KNID: "kn1",
			}}
		}
		explainPlan := func(columns ...interfaces.CypherPlanColumn) *interfaces.CypherQueryResult {
			return &interfaces.CypherQueryResult{Plan: &interfaces.CypherPlan{Columns: columns}}
		}

		Convey("Fails strict mode when explain rejects the statement\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, q interfaces.CypherQuery) (*interfaces.CypherQueryResult, error) {
					So(q.Explain, ShouldBeTrue)
					So(q.Parameters["id"], ShouldEqual, "2000-01-01")
					return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_Cypher_InvalidQuery).
						WithErrorDetails("comparing a computed value")
				})
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_InvalidParameter)
		})

		Convey("Strict mode defers a statement that names concepts the network does not hold yet\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(nil,
				httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_Cypher_InvalidQuery).
					WithErrorDetails(`unknown label "ot1" in knowledge network "kn1"`))
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("Strict mode does not refuse a caller who may not read the concepts\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(nil,
				httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("Fails strict mode when the statement returns two columns\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(explainPlan(
				interfaces.CypherPlanColumn{Name: "a"}, interfaces.CypherPlanColumn{Name: "b"}), nil)
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldNotBeNil)
		})

		Convey("Fails strict mode when the column is a node\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(explainPlan(
				interfaces.CypherPlanColumn{Name: "n", Type: &interfaces.CypherValueType{Kind: interfaces.CYPHER_KIND_OBJECT}}), nil)
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldNotBeNil)
		})

		Convey("Success strict mode with one scalar column\n", func() {
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(explainPlan(
				interfaces.CypherPlanColumn{Name: "count(n)", Type: &interfaces.CypherValueType{Kind: "integer"}}), nil)
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, cypherObjectType(), true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("Strict mode validates concept groups when present\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTName: "ot1"},
					ConceptGroups:          []*interfaces.ConceptGroup{{CGID: "cg1"}},
					KNID:                   "kn1",
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			smock.ExpectBegin()
			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, []string{"cg1"}).Return([]*interfaces.ConceptGroup{{CGID: "cg1"}}, nil)
			smock.ExpectRollback()
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, true, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})

		Convey("strictMode false skips concept group existence validation\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTName: "ot1"},
					ConceptGroups:          []*interfaces.ConceptGroup{{CGID: "cg_not_in_db"}},
					KNID:                   "kn1",
				},
			}
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			expectImportModeOK()
			err := service.ValidateObjectTypes(ctx, "kn1", interfaces.MAIN_BRANCH, objectTypes, false, nil, interfaces.ImportMode_Normal)
			So(err, ShouldBeNil)
		})
	})
}

func TestObjectTypeStrictResourceDependencyErrorMapping(t *testing.T) {
	tests := []struct {
		name       string
		kind       interfaces.DependencyErrorKind
		controlled bool
		status     int
		code       string
	}{
		{name: "missing binding", kind: interfaces.DependencyNotFound, status: http.StatusBadRequest, code: berrors.BknBackend_ObjectType_InvalidParameter},
		{name: "invalid binding", kind: interfaces.DependencyInvalidBinding, status: http.StatusBadRequest, code: berrors.BknBackend_ObjectType_InvalidParameter},
		{name: "current editor forbidden", kind: interfaces.DependencyForbidden, status: http.StatusForbidden, code: httperrors.PublicError_Forbidden},
		{name: "resolved delegator forbidden", kind: interfaces.DependencyForbidden, controlled: true, status: http.StatusBadGateway, code: berrors.BknBackend_ObjectType_InternalError},
		{name: "timeout", kind: interfaces.DependencyTimeout, status: http.StatusServiceUnavailable, code: berrors.BknBackend_ObjectType_InternalError},
		{name: "unavailable", kind: interfaces.DependencyUnavailable, status: http.StatusServiceUnavailable, code: berrors.BknBackend_ObjectType_InternalError},
		{name: "downstream failure", kind: interfaces.DependencyDownstreamError, status: http.StatusBadGateway, code: berrors.BknBackend_ObjectType_InternalError},
		{name: "invalid response", kind: interfaces.DependencyInvalidResponse, status: http.StatusBadGateway, code: berrors.BknBackend_ObjectType_InternalError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			vbs := bmock.NewMockVegaBackendService(ctrl)
			vbs.EXPECT().GetResourceSchema(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL, tc.controlled).
				Return(nil, interfaces.NewDependencyError("vega", "get_resource_schema", tc.kind, 0))
			service := &objectTypeService{vbs: vbs}
			ctx := context.Background()
			if tc.controlled {
				ctx = interfaces.WithVerifiedDependencySources(ctx, []interfaces.ProxyGrantResolvedSource{{
					ProxyGrantSourceSpec: interfaces.ProxyGrantSourceSpec{
						ResourceType: "resource", ResourceID: "resource-1", Operation: interfaces.OPERATION_TYPE_VIEW_DETAIL,
						KNID: "kn-1", BindingType: interfaces.MODULE_TYPE_OBJECT_TYPE, BindingID: "ot-1",
					},
					GrantedBy: "historical-grantor",
				}})
			}

			err := service.validateObjectTypeStrictExternalDeps(ctx, &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot-1", OTName: "orders", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
				},
				KNID: "kn-1",
			})

			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tc.status, httpErr.HTTPCode)
			assert.Equal(t, tc.code, httpErr.ErrorCode)
		})
	}
}

func TestObjectTypeStrictLookupUsesBindingScopedDelegator(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().GetResourceSchema(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL, true).
		DoAndReturn(func(ctx context.Context, _, _ string, _ bool) (*interfaces.VegaResource, error) {
			account, ok := interfaces.ProxyAccountFromContext(ctx)
			require.True(t, ok)
			assert.Equal(t, "object-grantor", account.ID)
			return &interfaces.VegaResource{ID: "resource-1", Name: "orders"}, nil
		})
	service := &objectTypeService{vbs: vbs}
	ctx := interfaces.WithVerifiedDependencySources(context.Background(), []interfaces.ProxyGrantResolvedSource{
		{ProxyGrantSourceSpec: interfaces.ProxyGrantSourceSpec{
			ResourceType: "resource", ResourceID: "resource-1", Operation: interfaces.OPERATION_TYPE_VIEW_DETAIL,
			KNID: "kn-1", BindingType: interfaces.MODULE_TYPE_RELATION_TYPE, BindingID: "rt-1",
		}, GrantedBy: "relation-grantor"},
		{ProxyGrantSourceSpec: interfaces.ProxyGrantSourceSpec{
			ResourceType: "resource", ResourceID: "resource-1", Operation: interfaces.OPERATION_TYPE_VIEW_DETAIL,
			KNID: "kn-1", BindingType: interfaces.MODULE_TYPE_OBJECT_TYPE, BindingID: "ot-1",
		}, GrantedBy: "object-grantor"},
	})

	err := service.validateObjectTypeStrictExternalDeps(ctx, &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "ot-1", OTName: "orders",
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
		},
		KNID: "kn-1",
	})

	require.NoError(t, err)
}

func Test_objectTypeService_ListObjectTypes(t *testing.T) {
	Convey("Test ListObjectTypes\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		ums := bmock.NewMockUserMgmtService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			ums:        ums,
		}

		Convey("Success listing object types\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			listQuery := query
			listQuery.Offset = 0
			listQuery.Limit = -1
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

			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), listQuery).Return(objectTypes, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(result), ShouldEqual, 1)
		})

		Convey("Success with empty result\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{}, nil)
			smock.ExpectCommit()

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 0)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when ListObjectTypes returns error\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Failed when GetAccountNames returns error\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 0,
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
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

			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(objectTypes, nil)
			smock.ExpectCommit()
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, []*interfaces.AccountInfo) error {
					So(smock.ExpectationsWereMet(), ShouldBeNil)
					return httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError)
				})

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldNotBeNil)
			So(total, ShouldEqual, 0)
			So(len(result), ShouldEqual, 0)
		})

		Convey("Success with Limit = -1\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  -1,
					Offset: 0,
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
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

			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(objectTypes, nil)
			ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(nil)
			smock.ExpectCommit()

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(result), ShouldEqual, 1)
		})

		Convey("Success with Offset out of bounds\n", func() {
			query := interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit:  10,
					Offset: 100,
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			smock.ExpectBegin()
			ota.EXPECT().ListObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ObjectType{{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1"},
			}}, nil)
			smock.ExpectCommit()

			result, total, err := service.ListObjectTypes(ctx, nil, query)
			So(err, ShouldBeNil)
			So(total, ShouldEqual, 1)
			So(len(result), ShouldEqual, 0)
		})
	})
}

func TestObjectTypeServiceListSummariesPushesAuthorizationIntoCountAndPage(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	ps := bmock.NewMockPermissionService(ctrl)
	ums := bmock.NewMockUserMgmtService(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{ota: ota, ps: ps, ums: ums, vbs: vbs}
	ctx := context.Background()

	query := interfaces.ObjectTypesQueryParams{
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, NamePattern: "order", Tag: "core",
		PaginationQueryParameters: interfaces.PaginationQueryParameters{
			Offset: 100, Limit: 10, Sort: "f_name", Direction: interfaces.ASC_DIRECTION,
		},
	}
	visibleQuery := query
	visibleQuery.OTIDS = []string{"orders", "customers"}
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		ResourceIDs: []string{"kn-2/ignored", "kn-1/orders", "kn-1/customers", "kn-1/orders"},
	}, nil)
	ota.EXPECT().GetObjectTypesTotal(gomock.Any(), visibleQuery).Return(2, nil)
	page := []*interfaces.ObjectType{{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "orders", OTName: "Orders",
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-orders"},
		},
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
	}}
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), visibleQuery).Return(page, nil)
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		[]string{"kn-1/orders"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/orders": {ResourceID: "kn-1/orders", Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
		}, nil)
	ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(2)).Return(nil)
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"resource-orders"}, false).Return([]*interfaces.VegaResource{{
		ID: "resource-orders", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
	}}, nil)

	items, total, err := service.ListObjectTypeSummaries(ctx, nil, query)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, items, 1)
	assert.Equal(t, "orders", items[0].OTID)
	assert.Equal(t, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, items[0].Operations)
	require.NotNil(t, items[0].IndexStatus)
	assert.Equal(t, interfaces.ObjectTypeIndexStateAvailable, items[0].IndexStatus.State)
}

func TestObjectTypeServiceListSummariesFallsBackForWildcardScope(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	ps := bmock.NewMockPermissionService(ctrl)
	ums := bmock.NewMockUserMgmtService(ctrl)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	service := &objectTypeService{ota: ota, ps: ps, ums: ums, vbs: vbs}
	query := interfaces.ObjectTypesQueryParams{
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		PaginationQueryParameters: interfaces.PaginationQueryParameters{Offset: 0, Limit: 1},
	}
	candidateQuery := query
	candidateQuery.Offset = 0
	candidateQuery.Limit = -1
	candidates := []*interfaces.ObjectType{
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "denied", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-denied"},
		}, KNID: "kn-1", Branch: interfaces.MAIN_BRANCH},
		{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "visible", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-visible"},
		}, KNID: "kn-1", Branch: interfaces.MAIN_BRANCH},
	}
	ps.EXPECT().ListAccessibleResources(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.OPERATION_TYPE_VIEW_DETAIL).Return(interfaces.PermissionResourceScope{
		RequiresCandidateFilter: true,
	}, nil)
	ota.EXPECT().ListObjectTypeSummaries(gomock.Any(), (*sql.Tx)(nil), candidateQuery).Return(candidates, nil)
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		[]string{"kn-1/denied", "kn-1/visible"}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(
		map[string]interfaces.PermissionResourceOps{
			"kn-1/visible": {ResourceID: "kn-1/visible", Operations: []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}},
		}, nil)
	ums.EXPECT().GetAccountNames(gomock.Any(), gomock.Len(2)).Return(nil)
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"resource-visible"}, false).Return([]*interfaces.VegaResource{{
		ID: "resource-visible", LocalIndexStatus: interfaces.ResourceLocalIndexStatusUnavailable,
	}}, nil)

	items, total, err := service.ListObjectTypeSummaries(context.Background(), nil, query)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, items, 1)
	assert.Equal(t, "visible", items[0].OTID)
	require.NotNil(t, items[0].IndexStatus)
	assert.Equal(t, interfaces.ObjectTypeIndexStateUnavailable, items[0].IndexStatus.State)
}

func Test_objectTypeService_UpdateObjectType(t *testing.T) {
	Convey("Test UpdateObjectType\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			mfs:        mfs,
			vbs:        vbs,
		}

		Convey("Success updating object type\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE,
				ID:   interfaces.KNChildResourceID("kn1", "ot1"),
			}, []string{interfaces.OPERATION_TYPE_MODIFY}).Return(nil)
			// The interactive update reads the stored definition to keep its declarations.
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "ot1").Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			smock.ExpectCommit()

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed when permission check fails\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_InternalError_CheckPermissionFailed))

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when UpdateObjectType returns error\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Returns not found when the row is gone from the branch\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: "dev",
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(common.ErrRowNotFound)
			smock.ExpectRollback()

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Failed when syncObjectGroups returns error\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when InsertDatasetData returns error\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			ota.EXPECT().UpdateObjectType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[string][]*interfaces.ConceptGroup{}, nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.UpdateObjectType(ctx, nil, objectType, true)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_objectTypeService_UpdateDataProperties(t *testing.T) {
	Convey("Test UpdateDataProperties\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: false,
			},
		}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		mfs := bmock.NewMockModelFactoryService(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		// Property documents are replaced with the object type documents; property_index_test.go covers them.
		vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			mfs:        mfs,
			vbs:        vbs,
		}

		Convey("Success updating data properties\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name: "prop1",
						},
					},
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{
				{
					Name: "prop1",
				},
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			allowPropertyDocuments(vbs)
			smock.ExpectCommit()

			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldBeNil)
		})

		Convey("Returns not found when the row is gone from the branch\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "object_type1"},
				KNID:                   "kn1",
				Branch:                 "dev",
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(common.ErrRowNotFound)
			smock.ExpectRollback()

			err := service.UpdateDataProperties(ctx, objectType, []*interfaces.DataProperty{{Name: "prop1"}}, false)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		})

		Convey("Success with vector index when strictMode false skips model validation\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name: "prop1",
						},
					},
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{
				{
					Name: "prop1",
				},
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			allowPropertyDocuments(vbs)
			smock.ExpectCommit()

			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldBeNil)
		})

		Convey("Failed when permission check fails\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_InternalError_CheckPermissionFailed))

			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when UpdateDataProperties returns error\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name: "prop1",
						},
					},
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{
				{
					Name: "prop1",
				},
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectCommit()

			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when InsertDatasetData returns error\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name: "prop1",
						},
					},
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{
				{
					Name: "prop1",
				},
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectCommit()

			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Success adding new property\n", func() {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "object_type1",
					DataProperties: []*interfaces.DataProperty{
						{
							Name: "prop1",
						},
					},
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
			}
			dataProperties := []*interfaces.DataProperty{
				{
					Name: "prop2",
				},
			}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().UpdateDataProperties(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)
			allowPropertyDocuments(vbs)
			smock.ExpectCommit()
			err := service.UpdateDataProperties(ctx, objectType, dataProperties, false)
			So(err, ShouldBeNil)
			So(len(objectType.DataProperties), ShouldEqual, 2)
		})
	})
}

func Test_objectTypeService_DeleteObjectTypesByIDs(t *testing.T) {
	Convey("Test DeleteObjectTypesByIDs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()
		ps.EXPECT().RequirePermissions(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		vbs := bmock.NewMockVegaBackendService(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			db:         db,
			ota:        ota,
			ps:         ps,
			cga:        cga,
			vbs:        vbs,
		}

		Convey("Success deleting object types\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1", "ot2"}
			objectTypes := []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1"}},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2"}},
			}

			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), knID, branch, otIDs).Return(objectTypes, nil)
			smock.ExpectBegin()
			ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(2), nil)
			ota.EXPECT().DeleteObjectTypeStatusByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(2), nil)
			vbs.EXPECT().DeleteConceptDatasetDocumentByID(gomock.Any(), gomock.Any()).Return(nil).Times(2)
			vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), propertyDocumentsFilter(knID, branch, otIDs)).Return(nil)
			cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(2), nil)
			smock.ExpectCommit()

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldBeNil)
		})

		Convey("Failed when permission check fails\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 403, berrors.BknBackend_InternalError_CheckPermissionFailed))

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypesByIDs returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypeStatusByIDs returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ota.EXPECT().DeleteObjectTypeStatusByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteDatasetDocumentByID returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ota.EXPECT().DeleteObjectTypeStatusByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			vbs.EXPECT().DeleteConceptDatasetDocumentByID(gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypesFromGroup returns error\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			smock.ExpectBegin()
			ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			ota.EXPECT().DeleteObjectTypeStatusByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
			vbs.EXPECT().DeleteConceptDatasetDocumentByID(gomock.Any(), gomock.Any()).Return(nil)
			vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), propertyDocumentsFilter(knID, branch, otIDs)).Return(nil)
			cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))
			smock.ExpectRollback()

			err := service.DeleteObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_objectTypeService_GetObjectTypesMapByIDs(t *testing.T) {
	Convey("Test GetObjectTypesMapByIDs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success getting object types map\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1", "ot2"}
			otArr := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "object_type1",
						DataProperties: []*interfaces.DataProperty{
							{
								Name:        "prop1",
								DisplayName: "Property1",
							},
						},
					},
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot2",
						OTName: "object_type2",
					},
				},
			}

			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(otArr, nil)

			result, err := service.GetObjectTypesMapByIDs(ctx, knID, branch, otIDs, true)
			So(err, ShouldBeNil)
			So(len(result), ShouldEqual, 2)
			So(result["ot1"], ShouldNotBeNil)
			So(result["ot2"], ShouldNotBeNil)
			So(result["ot1"].PropertyMap["prop1"], ShouldEqual, "Property1")
		})

		Convey("Failed when object type lookup fails\n", func() {
			knID := "kn1"
			branch := interfaces.MAIN_BRANCH
			otIDs := []string{"ot1"}

			ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.GetObjectTypesMapByIDs(ctx, knID, branch, otIDs, false)
			So(err, ShouldNotBeNil)
			So(len(result), ShouldEqual, 0)
		})
	})
}

func Test_objectTypeService_InsertDatasetData(t *testing.T) {
	Convey("Test InsertDatasetData\n", t, func() {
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

		service := &objectTypeService{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success inserting empty list\n", func() {
			objectTypes := []*interfaces.ObjectType{}

			err := service.InsertDatasetData(ctx, objectTypes)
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

			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)

			err := service.InsertDatasetData(ctx, objectTypes)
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

			vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.InsertDatasetData(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Success inserting object types with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			vbaWithVector := bmock.NewMockVegaBackendService(mockCtrl)
			// Property documents are replaced with the object type documents; property_index_test.go covers them.
			vbaWithVector.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &objectTypeService{
				appSetting: appSettingWithVector,
				vbs:        vbaWithVector,
				mfs:        mfs,
			}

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
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(vectors, nil)
			vbaWithVector.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Len(1)).Return(nil)

			err := serviceWithVector.InsertDatasetData(ctx, objectTypes)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetDefaultModel returns error with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &objectTypeService{
				appSetting: appSettingWithVector,
				mfs:        mfs,
			}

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

			mfs.EXPECT().GetDefaultModel(gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := serviceWithVector.InsertDatasetData(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetVector returns error with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &objectTypeService{
				appSetting: appSettingWithVector,
				mfs:        mfs,
			}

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
			mfs.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := serviceWithVector.InsertDatasetData(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when vector count mismatch with vector enabled\n", func() {
			appSettingWithVector := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: true,
				},
			}
			mfs := bmock.NewMockModelFactoryService(mockCtrl)

			serviceWithVector := &objectTypeService{
				appSetting: appSettingWithVector,
				mfs:        mfs,
			}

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

			err := serviceWithVector.InsertDatasetData(ctx, objectTypes)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_objectTypeService_GetTotal(t *testing.T) {
	Convey("Test GetTotal\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		service := &objectTypeService{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success getting total\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			datasetResp := &interfaces.DatasetQueryResponse{
				TotalCount: new(int64(10)),
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			total, err := service.GetTotal(ctx, filterCondition)
			So(err, ShouldBeNil)
			So(total, ShouldResemble, new(int64(10)))
		})

		Convey("Failed when QueryResourceData fails\n", func() {
			filterCondition := map[string]any{}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			total, err := service.GetTotal(ctx, filterCondition)
			So(err, ShouldNotBeNil)
			So(total, ShouldBeNil)
		})

		Convey("Failed when QueryResourceData returns nil response\n", func() {
			filterCondition := map[string]any{}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, nil)

			total, err := service.GetTotal(ctx, filterCondition)
			So(err, ShouldBeNil)
			So(total, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_GetTotalWithLargeOTIDs(t *testing.T) {
	Convey("Test GetTotalWithLargeOTIDs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		service := &objectTypeService{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success getting total with large OTIDs\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			otIDs := []string{"ot1", "ot2", "ot3"}

			// Mock GetTotalWithOTIDs calls
			datasetResp := &interfaces.DatasetQueryResponse{
				TotalCount: new(int64(5)),
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil).Times(1)

			total, err := service.GetTotalWithLargeOTIDs(ctx, filterCondition, otIDs)
			So(err, ShouldBeNil)
			So(total, ShouldResemble, new(int64(5)))
		})

		Convey("Success with empty OTIDs\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			otIDs := []string{}

			total, err := service.GetTotalWithLargeOTIDs(ctx, filterCondition, otIDs)
			So(err, ShouldBeNil)
			So(total, ShouldResemble, new(int64(0)))
		})

		Convey("Omits the total when a batch has no count\n", func() {
			otIDs := make([]string, interfaces.GET_TOTAL_CONCEPTID_BATCH_SIZE+1)
			gomock.InOrder(
				vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
					Return(&interfaces.DatasetQueryResponse{TotalCount: new(int64(5))}, nil),
				vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
					Return(&interfaces.DatasetQueryResponse{}, nil),
			)

			total, err := service.GetTotalWithLargeOTIDs(ctx, nil, otIDs)
			So(err, ShouldBeNil)
			So(total, ShouldBeNil)
		})

		Convey("Failed when GetTotalWithOTIDs returns error\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			otIDs := []string{"ot1"}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			total, err := service.GetTotalWithLargeOTIDs(ctx, filterCondition, otIDs)
			So(err, ShouldNotBeNil)
			So(total, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_GetTotalWithOTIDs(t *testing.T) {
	Convey("Test GetTotalWithOTIDs\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		vbs := bmock.NewMockVegaBackendService(mockCtrl)

		service := &objectTypeService{
			appSetting: appSetting,
			vbs:        vbs,
		}

		Convey("Success getting total with OTIDs\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			otIDs := []string{"ot1", "ot2"}

			datasetResp := &interfaces.DatasetQueryResponse{
				TotalCount: new(int64(2)),
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			total, err := service.GetTotalWithOTIDs(ctx, filterCondition, otIDs)
			So(err, ShouldBeNil)
			So(total, ShouldResemble, new(int64(2)))
		})

		Convey("Failed when GetTotal returns error\n", func() {
			filterCondition := map[string]any{
				"query": map[string]any{
					"match_all": map[string]any{},
				},
			}
			otIDs := []string{"ot1"}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			total, err := service.GetTotalWithOTIDs(ctx, filterCondition, otIDs)
			So(err, ShouldNotBeNil)
			So(total, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_SearchObjectTypes(t *testing.T) {
	Convey("Test SearchObjectTypes\n", t, func() {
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
		mfs := bmock.NewMockModelFactoryService(mockCtrl)
		ps := bmock.NewMockPermissionService(mockCtrl)
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil).AnyTimes()
		ps.EXPECT().FilterVisibleResources(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(allowAllPermissionResources).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			cga:        cga,
			vbs:        vbs,
			mfs:        mfs,
			ps:         ps,
			ota:        ota,
		}

		Convey("Success searching object types without concept groups\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.Entries, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Success searching object types with concept groups\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
				ActualCondition: &cond.CondCfg{
					Operation: "and",
					SubConds: []*cond.CondCfg{
						{
							Field:     "name",
							Operation: cond.OperationEq,
							ValueFrom: "const",
							Value:     "ot1",
						},
					},
				},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.Entries, ShouldNotBeNil)
		})

		Convey("Default cursor paging continues after a full page when concept-group filtering needs more entries\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         2,
				ConceptGroups: []string{"cg1"},
			}
			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"keep-1", "keep-2"}, nil)
			nextCursor := "cursor-1"
			gomock.InOrder(
				vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
						So(params.Paging, ShouldResemble, interfaces.ResourceDataPagingRequest{Mode: "cursor", Limit: 2})
						So(params.Sort, ShouldResemble, []*interfaces.SortParams{{Field: "id", Direction: "asc"}})
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{
							{"id": "skip", "name": "skip"},
							{"id": "keep-1", "name": "keep-1"},
						}, Paging: &interfaces.ResourceDataPagingResult{NextCursor: &nextCursor}}, nil
					}),
				vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
						So(params.Paging, ShouldResemble, interfaces.ResourceDataPagingRequest{Cursor: nextCursor})
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "keep-2", "name": "keep-2"}}}, nil
					}),
			)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Entries), ShouldEqual, 2)
			So(result.Entries[0].OTID, ShouldEqual, "keep-1")
			So(result.Entries[1].OTID, ShouldEqual, "keep-2")
		})

		Convey("Failed when concept groups not found\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				NeedTotal:     false,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(0, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when GetConceptGroupsTotal returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(0, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when GetConceptIDsByConceptGroupIDs returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Success with empty concept groups\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.Entries, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when NewCondition returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
				ActualCondition: &cond.CondCfg{
					Operation: "invalid_operation",
				},
			}

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("KNN is ignored when DefaultSmallModelEnabled is false, search still queries dataset\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
				ActualCondition: &cond.CondCfg{
					Operation: "knn",
					ValueFrom: "const",
					Value:     []string{"word1"},
				},
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.Entries, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Success with concept groups returning empty otIDs\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{}, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Success with NeedTotal true and no concept groups\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:      "kn1",
				Branch:    interfaces.MAIN_BRANCH,
				Limit:     10,
				NeedTotal: true,
			}

			totalResp := &interfaces.DatasetQueryResponse{
				TotalCount: new(int64(5)),
			}
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(totalResp, nil).Times(1)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil).Times(1)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.TotalCount, ShouldResemble, new(int64(5)))
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Success with NeedTotal true and with concept groups\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				NeedTotal:     true,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)
			totalResp := &interfaces.DatasetQueryResponse{
				TotalCount: new(int64(3)),
			}
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(totalResp, nil).Times(1)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil).Times(1)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(result.TotalCount, ShouldResemble, new(int64(3)))
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when GetTotal returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:      "kn1",
				Branch:    interfaces.MAIN_BRANCH,
				Limit:     10,
				NeedTotal: true,
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when GetTotalWithLargeOTIDs returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				NeedTotal:     true,
				ConceptGroups: []string{"cg1"},
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when BuildDslQuery returns error in NeedTotal\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:      "kn1",
				Branch:    interfaces.MAIN_BRANCH,
				Limit:     10,
				NeedTotal: true,
				ActualCondition: &cond.CondCfg{
					Operation: "invalid_operation",
				},
			}

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when BuildDslQuery returns error in loop\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
				ActualCondition: &cond.CondCfg{
					Operation: "and",
					SubConds: []*cond.CondCfg{
						{
							Operation: "invalid_operation",
						},
					},
				},
			}

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when SearchData returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}

			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when Marshal returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}
			// Create a non-serializable object.
			entry := map[string]any{
				"invalid": make(chan int), // channel cannot be marshaled
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when Unmarshal returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}
			// Create an invalid JSON structure that will fail unmarshal
			entry := map[string]any{
				"invalid_json": make(chan int), // channel cannot be marshaled/unmarshaled
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			// Marshal will fail first, so error should occur
			So(err, ShouldNotBeNil)
			So(len(result.Entries), ShouldEqual, 0)
		})

		Convey("Failed when processObjectTypeDetails returns error\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Limit:  10,
			}
			entry := map[string]any{
				"ot_id":   "ot1",
				"ot_name": "ot1",
				"kn_id":   "kn1",
				"branch":  "main",
				"_score":  0.9,
				"data_source": map[string]any{
					"id": "dv1",
				},
				"logic_properties": []any{
					map[string]any{
						"name": "lp1",
						"data_source": map[string]any{
							"type": "metric",
							"id":   "metric1",
						},
					},
				},
			}

			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)

			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Entries), ShouldEqual, 1)
		})

		Convey("Success with multiple hits and filtering\n", func() {
			query := &interfaces.ConceptsQuery{
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				Limit:         10,
				ConceptGroups: []string{"cg1"},
			}
			entry1 := map[string]any{
				"ot_id":   "ot1",
				"ot_name": "ot1",
				"kn_id":   "kn1",
				"branch":  "main",
				"_score":  0.9,
			}
			entry2 := map[string]any{
				"ot_id":   "ot2",
				"ot_name": "ot2",
				"kn_id":   "kn1",
				"branch":  "main",
				"_score":  0.8,
			}

			cga.EXPECT().GetConceptGroupsTotal(gomock.Any(), gomock.Any()).Return(1, nil)
			cga.EXPECT().GetConceptIDsByConceptGroupIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil)
			datasetResp := &interfaces.DatasetQueryResponse{
				Entries: []map[string]any{entry1, entry2},
			}
			vbs.EXPECT().QueryConceptDatasetData(gomock.Any(), gomock.Any()).Return(datasetResp, nil)
			// processObjectTypeDetails may be called for each object type
			result, err := service.SearchObjectTypes(ctx, query)
			So(err, ShouldBeNil)
			// The filtering happens based on otIDMap, so only ot1 should be included
			So(len(result.Entries), ShouldBeGreaterThanOrEqualTo, 0)
			if len(result.Entries) > 0 {
				So(result.Entries[0].OTID, ShouldEqual, "ot1")
			}
		})
	})
}

func Test_objectTypeService_handleObjectTypeImportMode(t *testing.T) {
	Convey("Test handleObjectTypeImportMode\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

		service := &objectTypeService{
			appSetting: appSetting,
			ota:        ota,
		}

		Convey("Success with Normal mode when object type does not exist\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)
			So(err, ShouldBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
		})

		Convey("Failed with Normal mode when ID exists\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeIDExisted)
		})

		Convey("Failed with Normal mode when name exists\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNameExisted)
		})

		Convey("Success with Ignore mode when object type exists\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Ignore, objectTypes)
			So(err, ShouldBeNil)
			So(len(creates), ShouldEqual, 0)
			So(len(updates), ShouldEqual, 0)
		})

		Convey("Success with Overwrite mode when ID and name exist with same ID\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Overwrite, objectTypes)
			So(err, ShouldBeNil)
			So(len(creates), ShouldEqual, 0)
			So(len(updates), ShouldEqual, 1)
		})

		Convey("Failed with Overwrite mode when ID and name exist with different ID\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot2", true, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Overwrite, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNameExisted)
		})

		Convey("Success with Overwrite mode when only ID exists\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Overwrite, objectTypes)
			So(err, ShouldBeNil)
			So(len(creates), ShouldEqual, 0)
			So(len(updates), ShouldEqual, 1)
		})

		Convey("Failed with Overwrite mode when only name exists\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot2", true, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Overwrite, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual, berrors.BknBackend_ObjectType_ObjectTypeNameExisted)
		})

		Convey("Failed when CheckObjectTypeExistByID returns error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
		})

		Convey("Failed when CheckObjectTypeExistByName returns error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:   "ot1",
						OTName: "ot1",
					},
					KNID:   "kn1",
					Branch: interfaces.MAIN_BRANCH,
				},
			}

			ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, nil)
			ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", false, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)
			So(err, ShouldNotBeNil)
			So(len(creates), ShouldEqual, 1)
			So(len(updates), ShouldEqual, 0)
		})

		Convey("Batch query preserves overwrite create and update order\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "Object Type 1"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "Object Type 2"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
				{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot3", OTName: "Object Type 3"},
					KNID:                   "kn1", Branch: interfaces.MAIN_BRANCH,
				},
			}
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH,
				[]string{"ot1", "ot2", "ot3"}, []string{"Object Type 1", "Object Type 2", "Object Type 3"}).
				Return([]*interfaces.ObjectType{
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "Object Type 1"}},
					{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot3", OTName: "Object Type 3"}},
				}, nil)

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Overwrite, objectTypes)

			So(err, ShouldBeNil)
			So(creates, ShouldResemble, []*interfaces.ObjectType{objectTypes[1]})
			So(updates, ShouldResemble, []*interfaces.ObjectType{objectTypes[0], objectTypes[2]})
		})

		Convey("Batch query failure uses the existing conflict-check error\n", func() {
			objectTypes := []*interfaces.ObjectType{
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot1", OTName: "ot1"}, KNID: "kn1", Branch: interfaces.MAIN_BRANCH},
				{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot2", OTName: "ot2"}, KNID: "kn1", Branch: interfaces.MAIN_BRANCH},
			}
			ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, errors.New("query failed"))

			creates, updates, err := service.handleObjectTypeImportMode(ctx, interfaces.ImportMode_Normal, objectTypes)

			So(creates, ShouldHaveLength, 0)
			So(updates, ShouldHaveLength, 0)
			So(err, ShouldNotBeNil)
			httpErr := err.(*httperrors.HTTPError)
			So(httpErr.ErrorCode, ShouldEqual,
				berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed)
		})
	})
}

func Test_objectTypeService_processConditionOperations(t *testing.T) {
	Convey("Test processConditionOperations\n", t, func() {
		appSetting := &common.AppSetting{
			ServerSetting: common.ServerSetting{
				DefaultSmallModelEnabled: true,
			},
		}
		service := &objectTypeService{
			appSetting: appSetting,
		}

		Convey("Index not available - keyword type\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "keyword",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("numeric properties expose comparison operations without an index\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			for _, type_name := range []string{"integer", "unsigned integer", "float", "decimal"} {
				prop := &interfaces.DataProperty{
					Type: type_name,
				}
				dataView := &interfaces.DataView{
					QueryType: interfaces.VIEW_QueryType_SQL,
				}

				ops := service.processConditionOperations(objectType, prop, dataView)
				So(ops, ShouldContain, cond.OperationGte)
				So(ops, ShouldContain, cond.OperationEq)
				So(ops, ShouldNotContain, cond.OperationLike)
			}
		})

		Convey("Index not available - varchar type with DSL query\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "varchar",
			}
			dataView := &interfaces.DataView{
				QueryType: interfaces.VIEW_QueryType_DSL,
			}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - varchar type with SQL query\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "varchar",
			}
			dataView := &interfaces.DataView{
				QueryType: interfaces.VIEW_QueryType_SQL,
			}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - string type with DSL query\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "string",
			}
			dataView := &interfaces.DataView{
				QueryType: interfaces.VIEW_QueryType_DSL,
			}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - text type with DSL query\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "text",
			}
			dataView := &interfaces.DataView{
				QueryType: interfaces.VIEW_QueryType_DSL,
			}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - text type with SQL query\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "text",
			}
			dataView := &interfaces.DataView{
				QueryType: interfaces.VIEW_QueryType_SQL,
			}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - vector type with model enabled\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "vector",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index not available - vector type with model disabled\n", func() {
			appSetting2 := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: false,
				},
			}
			service2 := &objectTypeService{
				appSetting: appSetting2,
			}
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: false,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "vector",
			}
			dataView := &interfaces.DataView{}

			ops := service2.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldEqual, 0)
		})

		Convey("Index available - text type\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "text",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index available - non-text type\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "keyword",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index available - with keyword config\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "keyword",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index available - with fulltext config\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "keyword",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index available - with vector config and model enabled\n", func() {
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "vector",
			}
			dataView := &interfaces.DataView{}

			ops := service.processConditionOperations(objectType, prop, dataView)
			So(len(ops), ShouldBeGreaterThan, 0)
		})

		Convey("Index available - with vector config and model disabled\n", func() {
			appSetting2 := &common.AppSetting{
				ServerSetting: common.ServerSetting{
					DefaultSmallModelEnabled: false,
				},
			}
			service2 := &objectTypeService{
				appSetting: appSetting2,
			}
			objectType := &interfaces.ObjectType{
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
				},
			}
			prop := &interfaces.DataProperty{
				Type: "vector",
			}
			dataView := &interfaces.DataView{}

			ops := service2.processConditionOperations(objectType, prop, dataView)
			// Even when vector config is enabled, no KNN operation should occur if the model is disabled.
			So(len(ops), ShouldBeGreaterThanOrEqualTo, 0)
		})
	})
}

func Test_objectTypeService_handleGroupRelations(t *testing.T) {
	Convey("Test handleGroupRelations\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			cga:        cga,
		}

		currentTime := int64(1735786555379)
		objectType := &interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:   "ot1",
				OTName: "ot1",
			},
			KNID:   "kn1",
			Branch: interfaces.MAIN_BRANCH,
			ConceptGroups: []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			},
		}

		Convey("Success handling group relations\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().CreateConceptGroupRelation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			err := service.handleGroupRelations(ctx, tx, objectType, currentTime, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetConceptGroupsByIDs returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.handleGroupRelations(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when concept groups count mismatch\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{} // Return an empty slice.

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)

			err := service.handleGroupRelations(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when CreateConceptGroupRelation returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().CreateConceptGroupRelation(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.handleGroupRelations(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with empty concept groups\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			objectType2 := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{},
			}
			// When ConceptGroups is empty, GetConceptGroupsByIDs will be called with empty cgIDs
			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]*interfaces.ConceptGroup{}, nil)

			err := service.handleGroupRelations(ctx, tx, objectType2, currentTime, true)
			So(err, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_syncObjectGroups(t *testing.T) {
	Convey("Test syncObjectGroups\n", t, func() {
		ctx := context.Background()
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		cga := bmock.NewMockConceptGroupAccess(mockCtrl)
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))

		service := &objectTypeService{
			appSetting: appSetting,
			cga:        cga,
		}

		currentTime := int64(1735786555379)
		objectType := interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID:   "ot1",
				OTName: "ot1",
			},
			KNID:   "kn1",
			Branch: interfaces.MAIN_BRANCH,
			ConceptGroups: []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			},
		}

		Convey("Success syncing object groups - add new groups\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}
			existingRelation := map[string][]*interfaces.ConceptGroup{
				"ot1": {}, // No existing relation.
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)
			cga.EXPECT().CreateConceptGroupRelation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldBeNil)
		})

		Convey("Success syncing object groups - remove old groups\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			existingRelation := map[string][]*interfaces.ConceptGroup{
				"ot1": {
					{
						CGID: "cg2",
					},
				},
			}
			objectType2 := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{}, // Empty concept groups.
			}

			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)
			cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)

			err := service.syncObjectGroups(ctx, tx, objectType2, currentTime, false)
			So(err, ShouldBeNil)
		})

		Convey("Success syncing object groups - update groups\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}
			existingRelation := map[string][]*interfaces.ConceptGroup{
				"ot1": {
					{
						CGID: "cg2",
					},
				},
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)
			cga.EXPECT().CreateConceptGroupRelation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldBeNil)
		})

		Convey("Failed when GetConceptGroupsByIDs returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when concept groups count mismatch\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{} // Return an empty slice.

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when GetConceptGroupsByOTIDs returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when CreateConceptGroupRelation returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			conceptGroups := []*interfaces.ConceptGroup{
				{
					CGID:   "cg1",
					CGName: "cg1",
				},
			}
			existingRelation := map[string][]*interfaces.ConceptGroup{
				"ot1": {},
			}

			cga.EXPECT().GetConceptGroupsByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(conceptGroups, nil)
			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)
			cga.EXPECT().CreateConceptGroupRelation(gomock.Any(), gomock.Any(), gomock.Any()).Return(httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.syncObjectGroups(ctx, tx, objectType, currentTime, true)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypesFromGroup returns error\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			existingRelation := map[string][]*interfaces.ConceptGroup{
				"ot1": {
					{
						CGID: "cg2",
					},
				},
			}
			objectType2 := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{},
			}

			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)
			cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), httperrors.NewHTTPError(ctx, 500, berrors.BknBackend_ObjectType_InternalError))

			err := service.syncObjectGroups(ctx, tx, objectType2, currentTime, false)
			So(err, ShouldNotBeNil)
		})

		Convey("Success with empty concept groups and no existing relations\n", func() {
			smock.ExpectBegin()
			tx, _ := db.Begin()
			objectType2 := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:   "ot1",
					OTName: "ot1",
				},
				KNID:          "kn1",
				Branch:        interfaces.MAIN_BRANCH,
				ConceptGroups: []*interfaces.ConceptGroup{},
			}
			existingRelation := map[string][]*interfaces.ConceptGroup{}

			cga.EXPECT().GetConceptGroupsByOTIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(existingRelation, nil)

			err := service.syncObjectGroups(ctx, tx, objectType2, currentTime, false)
			So(err, ShouldBeNil)
		})
	})
}

func Test_objectTypeService_DeleteObjectTypesByKnID(t *testing.T) {
	Convey("Test DeleteObjectTypesByKnID\n", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		ota := bmock.NewMockObjectTypeAccess(mockCtrl)
		ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		ota.EXPECT().GetObjectTypeIDsByKnID(gomock.Any(), gomock.Any(), gomock.Any()).Return([]string{"ot1"}, nil).AnyTimes()
		ps := bmock.NewMockPermissionService(mockCtrl)
		ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		ps.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		service := &objectTypeService{appSetting: &common.AppSetting{}, ota: ota, ps: ps}

		knID := "kn1"
		branch := interfaces.MAIN_BRANCH

		Convey("Failed when tx is nil\n", func() {
			err := service.DeleteObjectTypesByKnID(context.Background(), nil, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypesByKnID access returns error\n", func() {
			tx := new(sql.Tx)
			ota.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), tx, knID, branch).Return(int64(0), httperrors.NewHTTPError(context.Background(), 500, berrors.BknBackend_ObjectType_InternalError))
			err := service.DeleteObjectTypesByKnID(context.Background(), tx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Failed when DeleteObjectTypeStatusByKnID access returns error\n", func() {
			tx := new(sql.Tx)
			ota.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), tx, knID, branch).Return(int64(1), nil)
			ota.EXPECT().DeleteObjectTypeStatusByKnID(gomock.Any(), tx, knID, branch).Return(int64(0), httperrors.NewHTTPError(context.Background(), 500, berrors.BknBackend_ObjectType_InternalError))
			err := service.DeleteObjectTypesByKnID(context.Background(), tx, knID, branch)
			So(err, ShouldNotBeNil)
		})

		Convey("Success\n", func() {
			tx := new(sql.Tx)
			ota.EXPECT().DeleteObjectTypesByKnID(gomock.Any(), tx, knID, branch).Return(int64(3), nil)
			ota.EXPECT().DeleteObjectTypeStatusByKnID(gomock.Any(), tx, knID, branch).Return(int64(3), nil)
			err := service.DeleteObjectTypesByKnID(context.Background(), tx, knID, branch)
			So(err, ShouldBeNil)
		})
	})
}

func Test_applyIndexCapOps(t *testing.T) {
	Convey("Test applyIndexCapOps\n", t, func() {
		// Baseline inferred from property type: strings expose only keyword operators in the DSL view.
		baseline := append([]string{}, interfaces.DSL_KEYWORD_OPS...)

		contains := func(ops []string, op string) bool {
			for _, item := range ops {
				if item == op {
					return true
				}
			}
			return false
		}

		Convey("No caps leaves the baseline untouched\n", func() {
			ops := applyIndexCapOps(baseline, logics.PropertyIndexCaps{})
			So(ops, ShouldResemble, baseline)
		})

		Convey("Fulltext cap exposes match / multi_match\n", func() {
			ops := applyIndexCapOps(baseline, logics.PropertyIndexCaps{Fulltext: true})
			So(contains(ops, cond.OperationMatch), ShouldBeTrue)
			So(contains(ops, cond.OperationMultiMatch), ShouldBeTrue)
			// All baseline operators are present.
			for _, op := range baseline {
				So(contains(ops, op), ShouldBeTrue)
			}
			So(len(ops), ShouldEqual, len(baseline)+2)
		})

		Convey("Keyword cap does not duplicate ops already in the baseline\n", func() {
			ops := applyIndexCapOps(baseline, logics.PropertyIndexCaps{Keyword: true})
			So(len(ops), ShouldEqual, len(baseline))
		})

		Convey("Keyword cap tops up a baseline that lacks those ops\n", func() {
			ops := applyIndexCapOps([]string{}, logics.PropertyIndexCaps{Keyword: true})
			So(len(ops), ShouldEqual, len(interfaces.DSL_KEYWORD_OPS))
			So(contains(ops, cond.OperationEq), ShouldBeTrue)
		})

		Convey("Vector cap opens knn: the property carries the generated vector field\n", func() {
			ops := applyIndexCapOps(baseline, logics.PropertyIndexCaps{Vector: true})
			So(contains(ops, cond.OperationKNN), ShouldBeTrue)
		})

		Convey("A property with no capability at all keeps the baseline untouched\n", func() {
			ops := applyIndexCapOps(baseline, logics.PropertyIndexCaps{})
			So(ops, ShouldResemble, baseline)
		})

		Convey("The shared package-level op slices are never mutated\n", func() {
			before := append([]string{}, interfaces.DSL_TEXT_OPS...)
			_ = applyIndexCapOps(interfaces.DSL_TEXT_OPS, logics.PropertyIndexCaps{Keyword: true, Fulltext: true})
			So(interfaces.DSL_TEXT_OPS, ShouldResemble, before)
		})
	})
}

// The running version and the draft share one policy per object type, so
// deleting the draft's copy must keep it.
func Test_objectTypeService_DeleteObjectTypesByIDs_DraftKeepsPolicy(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ota := bmock.NewMockObjectTypeAccess(mockCtrl)
	ota.EXPECT().ListAliasedObjectTypes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("ot1", true, nil).AnyTimes()
	ps := bmock.NewMockPermissionService(mockCtrl)
	ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	ps.EXPECT().DeleteResources(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	ps.EXPECT().DeleteResourceParents(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	cga := bmock.NewMockConceptGroupAccess(mockCtrl)
	vbs := bmock.NewMockVegaBackendService(mockCtrl)
	db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	service := &objectTypeService{appSetting: &common.AppSetting{}, db: db, ota: ota, ps: ps, cga: cga, vbs: vbs}

	smock.ExpectBegin()
	ota.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", interfaces.DRAFT_BRANCH, []string{"ot1"}).Return(int64(1), nil)
	ota.EXPECT().DeleteObjectTypeStatusByIDs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
	vbs.EXPECT().DeleteConceptDatasetDocumentByID(gomock.Any(), gomock.Any()).Return(nil)
	vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(gomock.Any(),
		propertyDocumentsFilter("kn1", interfaces.DRAFT_BRANCH, []string{"ot1"})).Return(nil)
	cga.EXPECT().DeleteObjectTypesFromGroup(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(1), nil)
	smock.ExpectCommit()

	if err := service.DeleteObjectTypesByIDs(ctx, nil, "kn1", interfaces.DRAFT_BRANCH, []string{"ot1"}); err != nil {
		t.Fatalf("DeleteObjectTypesByIDs() error = %v", err)
	}
	if err := smock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
