// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package relation_type

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

// deniedPermissions answers every permission check with denied and counts the checks.
func deniedPermissions(ctrl *gomock.Controller, denied error, checks *int) *bmock.MockPermissionService {
	ps := bmock.NewMockPermissionService(ctrl)
	ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(context.Context, interfaces.PermissionResource, []string) error {
			*checks++
			return denied
		}).AnyTimes()
	ps.EXPECT().RequirePermissions(gomock.Any(), gomock.Any()).
		DoAndReturn(func(context.Context, []interfaces.PermissionRequirement) error {
			*checks++
			return denied
		}).AnyTimes()
	ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(context.Context, string, []string, []string) ([]string, error) {
			*checks++
			return nil, denied
		}).AnyTimes()
	ps.EXPECT().UpsertResourceParents(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	return ps
}

func systemRelation(id string) *interfaces.RelationType {
	return &interfaces.RelationType{
		RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: id, RTName: id},
		KNID:                     "kn1", Branch: interfaces.MAIN_BRANCH,
	}
}

// An event class saves its own system relation inside its authorized save, and marks that save
// prechecked. Updating the stored relation must not check relation_type modify again: a user granted
// modify on just that event class was refused 403 for a rename (#3462). The batch path never checked
// again; both shapes are covered.
func TestPrecheckedOverwriteDoesNotCheckTheRelationAgain(t *testing.T) {
	for _, ids := range [][]string{{"event_class_subject"}, {"event_a_subject", "event_b_subject"}} {
		t.Run(ids[0], func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rta := bmock.NewMockRelationTypeAccess(ctrl)
			vbs := bmock.NewMockVegaBackendService(ctrl)
			checks := 0
			ps := deniedPermissions(ctrl, errors.New("denied"), &checks)
			db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			service := &relationTypeService{appSetting: &common.AppSetting{}, db: db, rta: rta, ps: ps, vbs: vbs}

			relations := make([]*interfaces.RelationType, 0, len(ids))
			stored := make([]*interfaces.RelationType, 0, len(ids))
			for _, id := range ids {
				relations = append(relations, systemRelation(id))
				stored = append(stored, systemRelation(id))
			}
			smock.ExpectBegin()
			if len(ids) == 1 {
				rta.EXPECT().CheckRelationTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, ids[0]).
					Return(ids[0], true, nil).Times(2)
				rta.EXPECT().UpdateRelationType(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			} else {
				rta.EXPECT().GetRelationTypeIDsByIDs(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, ids).Return(ids, nil)
				rta.EXPECT().UpdateRelationTypes(gomock.Any(), gomock.Any(), relations).Return(nil)
			}
			rta.EXPECT().GetRelationTypesByIDs(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, ids).Return(stored, nil)
			vbs.EXPECT().WriteDatasetDocument(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			smock.ExpectCommit()

			ctx := permission.WithKNImportPermissionPrechecked(context.Background())
			if _, err := service.CreateRelationTypes(ctx, nil, relations, interfaces.ImportMode_Overwrite, true); err != nil {
				t.Fatalf("prechecked save of %v: %v", ids, err)
			}
			if checks != 0 {
				t.Fatalf("prechecked save of %v checked permission %d times, want none", ids, checks)
			}
		})
	}
}

// Without the precheck mark, an overwrite still needs modify on the relation type it updates, and
// a refusal stops it before anything is written.
func TestOverwriteWithoutPrecheckStillNeedsRelationModify(t *testing.T) {
	ctrl := gomock.NewController(t)
	rta := bmock.NewMockRelationTypeAccess(ctrl)
	checks := 0
	denied := errors.New("denied")
	ps := deniedPermissions(ctrl, denied, &checks)
	db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	service := &relationTypeService{appSetting: &common.AppSetting{}, db: db, rta: rta, ps: ps}

	smock.ExpectBegin()
	rta.EXPECT().CheckRelationTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "rt1").
		Return("rt1", true, nil)
	smock.ExpectRollback()

	_, err := service.CreateRelationTypes(context.Background(), nil,
		[]*interfaces.RelationType{systemRelation("rt1")}, interfaces.ImportMode_Overwrite, true)
	if !errors.Is(err, denied) {
		t.Fatalf("overwrite without modify: %v, want the refusal", err)
	}
	if checks == 0 {
		t.Fatal("overwrite without the precheck mark checked no permission")
	}
}
