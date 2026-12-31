// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

type deletionFixture struct {
	handler *restHandler
	engine  *gin.Engine
	ots     *bmock.MockObjectTypeService
	rts     *bmock.MockRelationTypeService
	ats     *bmock.MockActionTypeService
	kns     *bmock.MockKNService
}

// unreadableDraft lets the caller write to the network's draft but not read it.
type unreadableDraft struct{ resolvingVersions }

func (unreadableDraft) ResolveBranch(ctx context.Context, _ string, req interfaces.KNBranchRequest) (*interfaces.KNResolvedBranch, error) {
	if req.Write {
		return &interfaces.KNResolvedBranch{Branch: interfaces.DRAFT_BRANCH, Versioned: true}, nil
	}
	return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
}

// writesNameNoVersion refuses kn_version with a write, as the version service does.
type writesNameNoVersion struct{ resolvingVersions }

func (v writesNameNoVersion) ResolveBranch(ctx context.Context, knID string, req interfaces.KNBranchRequest) (*interfaces.KNResolvedBranch, error) {
	if req.Write && req.KNVersion != "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion)
	}
	return v.resolvingVersions.ResolveBranch(ctx, knID, req)
}

func newDeletionFixture(t *testing.T) deletionFixture {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	as := bmock.NewMockAuthService(ctrl)
	as.EXPECT().VerifyToken(gomock.Any(), gomock.Any()).AnyTimes().Return(hydra.Visitor{}, nil)
	f := deletionFixture{
		engine: gin.New(), ots: bmock.NewMockObjectTypeService(ctrl), rts: bmock.NewMockRelationTypeService(ctrl),
		ats: bmock.NewMockActionTypeService(ctrl), kns: bmock.NewMockKNService(ctrl),
	}
	f.handler = MockNewObjectTypeRestHandler(&common.AppSetting{}, as, f.ots, f.rts, f.ats, f.kns)
	f.handler.RegisterPublic(f.engine)
	return f
}

func (f deletionFixture) call(method, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	f.engine.ServeHTTP(recorder, httptest.NewRequest(method, "/api/bkn-backend/v1"+path, nil))
	return recorder
}

func expectAnswer(t *testing.T, recorder *httptest.ResponseRecorder, status int, parts ...string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status %d, want %d: %s", recorder.Code, status, recorder.Body)
	}
	for _, part := range parts {
		if !strings.Contains(recorder.Body.String(), part) {
			t.Errorf("answer %s, want %s in it", recorder.Body, part)
		}
	}
}

func TestGetObjectTypeDeletionImpact(t *testing.T) {
	const path = "/knowledge-networks/kn1/object-types/order/deletion-impact"
	actionTypes := func() []*interfaces.ActionType {
		return []*interfaces.ActionType{
			{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "confirm", ATName: "确认下单", ObjectTypeID: "order"}},
			{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "receive", ATName: "收货", ObjectTypeID: "stock",
				ImpactContracts: []interfaces.ImpactContractItem{{ObjectTypeID: "order"}}}},
			{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "count", ATName: "盘点", ObjectTypeID: "stock"}},
		}
	}
	expect := func(f deletionFixture, branch string) {
		f.ots.EXPECT().GetBoundDataset(gomock.Any(), "kn1", branch, "order").Return(&interfaces.BoundDataset{
			ID: "ds1", Name: "采购单数据", Deletable: true, Usages: &interfaces.DataResourceUsages{Entries: []*interfaces.DataResourceUsage{}},
		}, nil)
		f.rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return([]*interfaces.RelationType{
			{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: "supplies", RTName: "供应"}}}, 1, nil)
	}
	t.Run("everything that names it", func(t *testing.T) {
		f := newDeletionFixture(t)
		expect(f, "main")
		f.ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(actionTypes(), 3, nil)
		answer := f.call(http.MethodGet, path)
		expectAnswer(t, answer, http.StatusOK,
			`"relation_types":[{"id":"supplies","name":"供应","blocks_deletion":true}]`,
			`"action_types":[{"id":"confirm","name":"确认下单","blocks_deletion":true},{"id":"receive","name":"收货","blocks_deletion":false}]`,
			`"dataset":{"id":"ds1","name":"采购单数据","deletable":true,"usages":{"entries":[],"has_hidden":false}}`)
	})
	t.Run("an edition without action types", func(t *testing.T) {
		f := newDeletionFixture(t)
		f.handler.dynamicModelEntitled = func() bool { return false }
		expect(f, "main")
		expectAnswer(t, f.call(http.MethodGet, path), http.StatusOK, `"action_types":[]`)
	})
	t.Run("a versioned network is judged by its draft", func(t *testing.T) {
		f := newDeletionFixture(t)
		f.handler.kvs = resolvingVersions{versioned: true}
		expect(f, "draft")
		f.ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, 0, nil)
		expectAnswer(t, f.call(http.MethodGet, path), http.StatusOK)
	})
	t.Run("the draft named as any read names it", func(t *testing.T) {
		f := newDeletionFixture(t)
		f.handler.kvs = writesNameNoVersion{resolvingVersions{versioned: true}}
		expect(f, "draft")
		f.ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, 0, nil)
		expectAnswer(t, f.call(http.MethodGet, path+"?kn_version=draft"), http.StatusOK)
		expectAnswer(t, f.call(http.MethodGet, path+"?kn_version=2"), http.StatusBadRequest)
	})
	t.Run("a draft the caller may not read", func(t *testing.T) {
		f := newDeletionFixture(t)
		f.handler.kvs = unreadableDraft{}
		expectAnswer(t, f.call(http.MethodGet, path), http.StatusForbidden)
	})
	t.Run("no object type", func(t *testing.T) {
		f := newDeletionFixture(t)
		f.ots.EXPECT().GetBoundDataset(gomock.Any(), "kn1", "main", "order").
			Return(nil, httperrors.NewHTTPError(t.Context(), http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound))
		expectAnswer(t, f.call(http.MethodGet, path), http.StatusNotFound)
	})
}

func TestGetDataResourceUsages(t *testing.T) {
	f := newDeletionFixture(t)
	f.ots.EXPECT().GetDataResourceUsages(gomock.Any(), "ds1").Return(&interfaces.DataResourceUsages{
		Entries:   []*interfaces.DataResourceUsage{{Kind: "object_type", KNID: "kn1", KNName: "采购", Branch: "main", ID: "order", Name: "采购单"}},
		HasHidden: true,
	}, nil)
	expectAnswer(t, f.call(http.MethodGet, "/data-resources/ds1/usages"), http.StatusOK,
		`{"entries":[{"kind":"object_type","kn_id":"kn1","kn_name":"采购","branch":"main","id":"order","name":"采购单"}],"has_hidden":true}`)
}

func TestDeleteObjectTypeWithDataset(t *testing.T) {
	const path = "/knowledge-networks/kn1/object-types/order"
	dataset := &interfaces.BoundDataset{ID: "ds1", Name: "采购单数据", Deletable: true}
	stored := func(f deletionFixture, ids ...string) {
		f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn1", "main").Return("采购", true, nil)
		for _, id := range ids {
			f.ots.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", "main", id).Return(id, true, nil)
		}
		f.rts.EXPECT().ListRelationTypes(gomock.Any(), gomock.Any()).Return(nil, 0, nil)
		f.ats.EXPECT().ListActionTypes(gomock.Any(), gomock.Any()).Return(nil, 0, nil)
	}
	t.Run("the object type first, then its Dataset", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order")
		gomock.InOrder(
			f.ots.EXPECT().DatasetToDelete(gomock.Any(), "kn1", "main", "order").Return(dataset, nil),
			f.ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", "main", []string{"order"}).Return(nil),
			f.ots.EXPECT().DeleteUnusedDataset(gomock.Any(), dataset).
				Return(&interfaces.DeletedDataset{ID: "ds1", Name: "采购单数据", KeptReason: "failed"}),
		)
		expectAnswer(t, f.call(http.MethodDelete, path+"?delete_dataset=true"), http.StatusOK,
			`{"dataset":{"id":"ds1","name":"采购单数据","deleted":false,"kept_reason":"failed"}}`)
	})
	t.Run("nothing is deleted when the Dataset has to stay", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order")
		f.ots.EXPECT().DatasetToDelete(gomock.Any(), "kn1", "main", "order").
			Return(nil, httperrors.NewHTTPError(t.Context(), http.StatusConflict, berrors.BknBackend_ObjectType_DatasetNotDeletable))
		expectAnswer(t, f.call(http.MethodDelete, path+"?delete_dataset=true"), http.StatusConflict, "BknBackend.ObjectType.DatasetNotDeletable")
	})
	t.Run("the Dataset stays when the object type does", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order")
		f.ots.EXPECT().DatasetToDelete(gomock.Any(), "kn1", "main", "order").Return(dataset, nil)
		f.ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", "main", []string{"order"}).
			Return(httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden))
		expectAnswer(t, f.call(http.MethodDelete, path+"?delete_dataset=true"), http.StatusForbidden)
	})
	t.Run("not asked for", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order")
		f.ots.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), gomock.Any(), "kn1", "main", []string{"order"}).Return(nil)
		expectAnswer(t, f.call(http.MethodDelete, path), http.StatusNoContent)
	})
	t.Run("one object type at a time", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order", "line")
		expectAnswer(t, f.call(http.MethodDelete, path+",line?delete_dataset=true"), http.StatusBadRequest, "一次删除一个对象类")
	})
	t.Run("not a boolean", func(t *testing.T) {
		f := newDeletionFixture(t)
		stored(f, "order")
		expectAnswer(t, f.call(http.MethodDelete, path+"?delete_dataset=yes"), http.StatusBadRequest, "布尔值")
	})
}
