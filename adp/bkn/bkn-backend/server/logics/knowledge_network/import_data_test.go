// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knowledge_network

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

type importFixture struct {
	service *knowledgeNetworkService
	kna     *bmock.MockKNAccess
	ots     *bmock.MockObjectTypeService
	ps      *bmock.MockPermissionService
	vbs     *bmock.MockVegaBackendService
	smock   sqlmock.Sqlmock
}

// newImport is a service that is about to create the network kn1.
func newImport(t *testing.T) importFixture {
	ctrl := gomock.NewController(t)
	db, smock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	f := importFixture{kna: bmock.NewMockKNAccess(ctrl), ots: bmock.NewMockObjectTypeService(ctrl),
		ps: bmock.NewMockPermissionService(ctrl), vbs: bmock.NewMockVegaBackendService(ctrl), smock: smock}
	f.service = &knowledgeNetworkService{
		appSetting: &common.AppSetting{}, kna: f.kna, ots: f.ots, ps: f.ps, vbs: f.vbs, db: db,
	}
	f.ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	f.kna.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return("", false, nil)
	f.kna.EXPECT().CheckKNExistByName(gomock.Any(), "采购", interfaces.MAIN_BRANCH).Return("", false, nil)
	return f
}

// The import binds its object types to data before anything else is written, and gives that up
// again when it fails later.
func TestCreateKNFinishesTheImportData(t *testing.T) {
	refused, begin, removed := errors.New("a problem"), errors.New("begin failed"), errors.New("begin failed, and a Dataset stays")
	for name, c := range map[string]struct {
		prepare  error // what PrepareImportData answers
		begin    error // what starting the transaction answers
		finished bool
		want     error
	}{
		"refused": {prepare: refused, want: refused},
		"fails":   {begin: begin, finished: true, want: removed},
		"works":   {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImport(t)
			kn := &interfaces.KN{KNID: "kn1", KNName: "采购", Branch: interfaces.MAIN_BRANCH, KeepDataBindings: true}
			finished := false
			f.ots.EXPECT().PrepareImportData(gomock.Any(), kn, gomock.Any(), false).
				Return(func(error) error { finished = true; return removed }, c.prepare)
			switch {
			case c.prepare != nil:
			case c.begin != nil:
				f.smock.ExpectBegin().WillReturnError(c.begin)
			default:
				f.smock.ExpectBegin()
				f.kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), kn).Return(nil)
				f.vbs.EXPECT().WriteConceptDatasetDocuments(gomock.Any(), gomock.Any()).Return(nil)
				f.ps.EXPECT().CreateResources(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				f.smock.ExpectCommit()
			}

			_, err := f.service.CreateKN(t.Context(), kn, interfaces.ImportMode_Normal, false)
			if err != c.want || finished != c.finished {
				t.Errorf("err = %v, finished = %v, want %v, %v", err, finished, c.want, c.finished)
			}
			if err := f.smock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// What the import binds the object types to is what is stored: the plan works on copies.
func TestCreateKNPreparesTheObjectTypesItStores(t *testing.T) {
	f := newImport(t)
	kn := &interfaces.KN{KNID: "kn1", KNName: "采购", NewDatasets: &interfaces.KNNewDatasets{},
		ObjectTypes: []*interfaces.ObjectType{{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "po", OTName: "采购单"},
		}}}
	f.ots.EXPECT().PrepareImportData(gomock.Any(), kn, gomock.Len(1), false).
		DoAndReturn(func(_ context.Context, _ *interfaces.KN, objectTypes []*interfaces.ObjectType, _ bool) (func(error) error, error) {
			if objectTypes[0].KNID != "kn1" || objectTypes[0].Branch != interfaces.MAIN_BRANCH {
				t.Errorf("object type = %+v, want its network filled in", objectTypes[0])
			}
			objectTypes[0].DataSource = &interfaces.ResourceInfo{ID: "ds1"}
			return func(err error) error { return err }, nil
		})
	f.smock.ExpectBegin()
	f.kna.EXPECT().CreateKN(gomock.Any(), gomock.Any(), kn).Return(nil)
	stored := ""
	f.ots.EXPECT().CreateObjectTypes(gomock.Any(), gomock.Any(), gomock.Len(1), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ any, objectTypes []*interfaces.ObjectType, _ string, _, _ bool) ([]string, error) {
			stored = objectTypes[0].DataSource.ID
			return nil, errors.New("enough")
		})
	f.smock.ExpectRollback()
	if _, err := f.service.CreateKN(t.Context(), kn, interfaces.ImportMode_Normal, false); err == nil || stored != "ds1" {
		t.Errorf("err = %v, stored data source = %q", err, stored)
	}
}
