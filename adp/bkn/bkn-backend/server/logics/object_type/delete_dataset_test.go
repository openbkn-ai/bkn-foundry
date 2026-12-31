// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

type deleteDatasetFixture struct {
	service *objectTypeService
	ota     *bmock.MockObjectTypeAccess
	rta     *bmock.MockRelationTypeAccess
	ps      *bmock.MockPermissionService
	vbs     *bmock.MockVegaBackendService
}

// own is the binding of the object type that is about to be deleted.
var own = &interfaces.DataResourceUsage{Kind: "object_type", KNID: "kn1", Branch: "main", ID: "order", Name: "采购单"}

func newDeleteDatasetFixture(t *testing.T) deleteDatasetFixture {
	ctrl := gomock.NewController(t)
	f := deleteDatasetFixture{
		ota: bmock.NewMockObjectTypeAccess(ctrl), rta: bmock.NewMockRelationTypeAccess(ctrl),
		ps: bmock.NewMockPermissionService(ctrl), vbs: bmock.NewMockVegaBackendService(ctrl),
	}
	kna := bmock.NewMockKNAccess(ctrl)
	kna.EXPECT().GetKNNamesByIDs(gomock.Any(), gomock.Any(), interfaces.MAIN_BRANCH).
		Return([]*interfaces.KNNameEntry{{ID: "kn1", Name: "采购"}, {ID: "kn2", Name: "仓储"}}, nil).AnyTimes()
	f.service = &objectTypeService{
		appSetting: &common.AppSetting{}, ota: f.ota, ps: f.ps, vbs: f.vbs, kna: kna, nr: &logics.NetworkRelations{RTA: f.rta},
	}
	return f
}

// bound stores the object type with the data source, which the caller may see.
func (f deleteDatasetFixture) bound(source *interfaces.ResourceInfo) {
	f.ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{Type: "object_type", ID: "kn1/order"},
		[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}).Return(nil)
	f.ota.EXPECT().GetObjectTypeByID(gomock.Any(), nil, "kn1", "main", "order").Return(&interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "order", OTName: "采购单", DataSource: source},
		KNID:                   "kn1", Branch: "main",
	}, nil)
}

func (f deleteDatasetFixture) resource(resource *interfaces.VegaResource) {
	f.bound(&interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: resource.ID})
	f.vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{resource.ID}, false).Return([]*interfaces.VegaResource{resource}, nil)
	f.vbs.EXPECT().GetCatalogByID(gomock.Any(), "cat1").Return(&interfaces.Catalog{ID: "cat1", Name: "采购数据"}, nil).AnyTimes()
}

func (f deleteDatasetFixture) usages(objectTypes, relationTypes []*interfaces.DataResourceUsage) {
	f.ota.EXPECT().ListDataResourceUsages(gomock.Any(), "ds1").Return(objectTypes, nil)
	f.rta.EXPECT().ListDataResourceUsages(gomock.Any(), "ds1").Return(relationTypes, nil)
}

// may gives the caller the operations on every object type and relation type named in it.
func (f deleteDatasetFixture) may(granted map[string][]string) {
	f.ps.EXPECT().FilterVisibleResourcesWithOperations(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, ids, _ []string) (map[string]interfaces.PermissionResourceOps, error) {
			visible := map[string]interfaces.PermissionResourceOps{}
			for _, id := range ids {
				if granted[id] != nil {
					visible[id] = interfaces.PermissionResourceOps{ResourceID: id, Operations: granted[id]}
				}
			}
			return visible, nil
		}).AnyTimes()
}

func orderDataset() *interfaces.VegaResource {
	rows := int64(12)
	return &interfaces.VegaResource{
		ID: "ds1", Name: "采购单数据", CatalogID: "cat1", Category: "dataset", RowCount: &rows,
		Operations: []string{"view_detail", "delete"},
	}
}

func TestGetBoundDataset(t *testing.T) {
	inKN2 := &interfaces.DataResourceUsage{Kind: "object_type", KNID: "kn2", Branch: "main", ID: "stock", Name: "库存"}
	cases := []struct {
		name          string
		change        func(*interfaces.VegaResource)
		objectTypes   []*interfaces.DataResourceUsage
		relationTypes []*interfaces.DataResourceUsage
		granted       map[string][]string
		kept          string
		shown         int
		hidden        bool
	}{
		{name: "only its own"},
		{name: "no permission to delete it", change: func(r *interfaces.VegaResource) { r.Operations = []string{"view_detail"} }, kept: "forbidden"},
		{name: "built in", change: func(r *interfaces.VegaResource) { r.Builtin = true }, kept: "platform_data"},
		{name: "another network uses it", objectTypes: []*interfaces.DataResourceUsage{inKN2},
			granted: map[string][]string{"kn2/stock": {"query_data"}}, kept: "in_use", shown: 1},
		{name: "a network the caller cannot see uses it", objectTypes: []*interfaces.DataResourceUsage{inKN2}, kept: "in_use", hidden: true},
		{name: "a published version uses it", objectTypes: []*interfaces.DataResourceUsage{
			{Kind: "object_type", KNID: "kn1", Branch: "v3", ID: "order", Name: "采购单"}},
			granted: map[string][]string{"kn1/order": {"view_detail"}}, kept: "in_use", shown: 1},
		{name: "a draft the caller may not read uses it", objectTypes: []*interfaces.DataResourceUsage{
			{Kind: "object_type", KNID: "kn2", Branch: "draft", ID: "stock", Name: "库存"}},
			granted: map[string][]string{"kn2/stock": {"view_detail"}}, kept: "in_use", hidden: true},
		{name: "a draft the caller may change uses it", objectTypes: []*interfaces.DataResourceUsage{
			{Kind: "object_type", KNID: "kn2", Branch: "draft", ID: "stock", Name: "库存"}},
			granted: map[string][]string{"kn2/stock": {"view_detail", "modify"}}, kept: "in_use", shown: 1},
		{name: "a relation type uses it", relationTypes: []*interfaces.DataResourceUsage{
			{Kind: "relation_type", KNID: "kn1", Branch: "main", ID: "order", Name: "供应"}},
			granted: map[string][]string{"kn1/order": {"view_detail"}}, kept: "in_use", shown: 1},
		{name: "a stored ID that no permission can name", objectTypes: []*interfaces.DataResourceUsage{
			{Kind: "object_type", KNID: "kn2", Branch: "main", ID: "a/b", Name: "旧"}}, kept: "in_use", hidden: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeleteDatasetFixture(t)
			resource := orderDataset()
			if tc.change != nil {
				tc.change(resource)
			}
			f.resource(resource)
			f.usages(append([]*interfaces.DataResourceUsage{own}, tc.objectTypes...), tc.relationTypes)
			f.may(tc.granted)
			dataset, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order")
			if err != nil {
				t.Fatal(err)
			}
			if dataset.ID != "ds1" || dataset.Name != "采购单数据" || dataset.CatalogName != "采购数据" || *dataset.RowCount != 12 {
				t.Errorf("dataset = %+v", dataset)
			}
			if dataset.KeptReason != tc.kept || dataset.Deletable != (tc.kept == "") {
				t.Errorf("deletable %v, reason %q, want reason %q", dataset.Deletable, dataset.KeptReason, tc.kept)
			}
			if len(dataset.Usages.Entries) != tc.shown || dataset.Usages.HasHidden != tc.hidden {
				t.Errorf("usages = %+v, want %d shown, hidden %v", dataset.Usages, tc.shown, tc.hidden)
			}
			for _, usage := range dataset.Usages.Entries {
				if usage.KNName == "" {
					t.Errorf("usage %+v has no network name", usage)
				}
			}
		})
	}
}

func TestGetBoundDatasetWithoutOne(t *testing.T) {
	t.Run("no data", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.bound(nil)
		if dataset, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order"); dataset != nil || err != nil {
			t.Errorf("got %+v, %v", dataset, err)
		}
	})
	t.Run("a table", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.resource(&interfaces.VegaResource{ID: "ds1", Category: "table"})
		if dataset, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order"); dataset != nil || err != nil {
			t.Errorf("got %+v, %v", dataset, err)
		}
	})
	t.Run("the resource is gone", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.bound(&interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "ds1"})
		f.vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"ds1"}, false).Return(nil, nil)
		if dataset, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order"); dataset != nil || err != nil {
			t.Errorf("got %+v, %v", dataset, err)
		}
	})
	// Saying nothing about the data would read as "there is none".
	t.Run("Vega does not answer", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.bound(&interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "ds1"})
		f.vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"ds1"}, false).Return(nil, errors.New("timeout"))
		f.vbs.EXPECT().GetResourceByID(gomock.Any(), "ds1").Return(nil, errors.New("timeout"))
		_, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order")
		refusal(t, err, http.StatusBadGateway, "绑定的数据失败")
	})
	t.Run("the object type is not for the caller", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("denied"))
		if _, err := f.service.GetBoundDataset(context.Background(), "kn1", "main", "order"); err == nil {
			t.Error("want an error")
		}
	})
}

// A caller without a permission on the Dataset itself learns that it stays, and nothing of its content.
func TestGetBoundDatasetReadByProxy(t *testing.T) {
	f := newDeleteDatasetFixture(t)
	resolver := bmock.NewMockKNProxyBindingResolver(gomock.NewController(t))
	f.service.kpr = resolver
	f.bound(&interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "ds1"})
	f.vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"ds1"}, false).Return(nil, forbidden("GetResourcesByIDs"))
	f.vbs.EXPECT().GetResourceByID(gomock.Any(), "ds1").Return(nil, forbidden("GetResourceByID"))
	binding := schemaBinding("order", "ds1")
	resolver.EXPECT().ResolveKNProxyBindings(gomock.Any(), "kn1", gomock.Any()).Return(readyProxy(), []interfaces.KNProxyBinding{binding}, nil)
	f.vbs.EXPECT().GetResourcesByIDs(proxyReadContext(), []string{"ds1"}, true).Return([]*interfaces.VegaResource{orderDataset()}, nil)
	f.usages([]*interfaces.DataResourceUsage{own}, nil)
	dataset, err := f.service.GetBoundDataset(readerContext(), "kn1", "main", "order")
	if err != nil {
		t.Fatal(err)
	}
	if dataset.Name != "采购单数据" || dataset.Deletable || dataset.KeptReason != "forbidden" ||
		dataset.RowCount != nil || dataset.CatalogID != "" {
		t.Errorf("dataset = %+v", dataset)
	}
}

func TestDatasetToDelete(t *testing.T) {
	t.Run("deletable", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.resource(orderDataset())
		f.usages([]*interfaces.DataResourceUsage{own}, nil)
		if dataset, err := f.service.DatasetToDelete(context.Background(), "kn1", "main", "order"); err != nil || dataset.ID != "ds1" {
			t.Errorf("got %+v, %v", dataset, err)
		}
	})
	t.Run("none", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.bound(nil)
		_, err := f.service.DatasetToDelete(context.Background(), "kn1", "main", "order")
		refusal(t, err, http.StatusBadRequest, "没有绑定 Dataset")
	})
	t.Run("forbidden", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		resource := orderDataset()
		resource.Operations = nil
		f.resource(resource)
		f.usages([]*interfaces.DataResourceUsage{own}, nil)
		_, err := f.service.DatasetToDelete(context.Background(), "kn1", "main", "order")
		refusal(t, err, http.StatusForbidden, "没有权限删除 Dataset 采购单数据")
	})
	t.Run("in use", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.resource(orderDataset())
		f.usages([]*interfaces.DataResourceUsage{own, {Kind: "object_type", KNID: "kn2", Branch: "v3", ID: "stock", Name: "库存"}}, nil)
		f.may(map[string][]string{"kn2/stock": {"view_detail"}})
		_, err := f.service.DatasetToDelete(context.Background(), "kn1", "main", "order")
		refusal(t, err, http.StatusConflict, "还在使用 Dataset 采购单数据", "仓储 / 库存 (v3)")
	})
	t.Run("in use where the caller cannot look", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.resource(orderDataset())
		f.usages([]*interfaces.DataResourceUsage{own, {Kind: "object_type", KNID: "kn2", Branch: "main", ID: "stock", Name: "库存"}}, nil)
		f.may(nil)
		_, err := f.service.DatasetToDelete(context.Background(), "kn1", "main", "order")
		refusal(t, err, http.StatusConflict, "还有其他对象类")
	})
}

func TestDeleteUnusedDataset(t *testing.T) {
	gone := &interfaces.VegaStatusError{Operation: "DeleteResource", HTTPStatus: http.StatusNotFound}
	for name, tc := range map[string]struct {
		used    bool
		deletes bool
		err     error
		kept    string
	}{
		"deleted":                   {deletes: true},
		"already gone":              {deletes: true, err: gone},
		"Vega refuses":              {deletes: true, err: forbidden("DeleteResource"), kept: "failed"},
		"bound again in the moment": {used: true, kept: "in_use"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeleteDatasetFixture(t)
			var usages []*interfaces.DataResourceUsage
			if tc.used {
				usages = append(usages, &interfaces.DataResourceUsage{Kind: "object_type", KNID: "kn2", Branch: "main", ID: "stock"})
			}
			f.usages(usages, nil)
			if tc.deletes {
				f.vbs.EXPECT().DeleteResource(gomock.Any(), "ds1").Return(tc.err)
			}
			result := f.service.DeleteUnusedDataset(context.Background(), &interfaces.BoundDataset{ID: "ds1", Name: "采购单数据"})
			if result.Name != "采购单数据" || result.KeptReason != tc.kept || result.Deleted != (tc.kept == "") {
				t.Errorf("result = %+v", result)
			}
		})
	}
	t.Run("the usages cannot be read", func(t *testing.T) {
		f := newDeleteDatasetFixture(t)
		f.ota.EXPECT().ListDataResourceUsages(gomock.Any(), "ds1").Return(nil, errors.New("database"))
		if result := f.service.DeleteUnusedDataset(context.Background(), &interfaces.BoundDataset{ID: "ds1"}); result.Deleted || result.KeptReason != "failed" {
			t.Errorf("result = %+v", result)
		}
	})
}
