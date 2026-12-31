// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func importedKN(newDatasets *interfaces.KNNewDatasets) *interfaces.KN {
	return &interfaces.KN{
		KNID: "kn1", KNName: "采购", Branch: interfaces.MAIN_BRANCH, KeepDataBindings: true, NewDatasets: newDatasets,
	}
}

// unboundType is an object type as a package without a Data Source gives it.
func unboundType(id, name string) *interfaces.ObjectType {
	objectType := orderType(id, name)
	objectType.DataSource = nil
	return objectType
}

func boundType(id, name, resourceID string) *interfaces.ObjectType {
	objectType := orderType(id, name)
	objectType.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: resourceID}
	return objectType
}

func managed(id, name string) *interfaces.Catalog {
	return &interfaces.Catalog{ID: id, Name: name, Type: interfaces.CatalogTypeLogical, Enabled: true,
		Operations: []string{"view_detail", interfaces.CatalogOperationResourceManage}}
}

func (f newDatasetFixture) storedNetwork(objectTypes ...*interfaces.ObjectType) {
	stored := map[string]*interfaces.ObjectType{}
	for _, objectType := range objectTypes {
		stored[objectType.OTID] = objectType
	}
	f.ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH).Return(stored, nil)
}

func (f newDatasetFixture) mayModify(t *testing.T, err error) {
	permissions := bmock.NewMockPermissionService(gomock.NewController(t))
	permissions.EXPECT().CheckPermission(gomock.Any(),
		interfaces.PermissionResource{Type: interfaces.RESOURCE_TYPE_KN, ID: "kn1"},
		[]string{interfaces.OPERATION_TYPE_MODIFY}).Return(err)
	f.service.ps = permissions
}

func vegaRefuses(status int) error {
	return &interfaces.VegaStatusError{Operation: "Vega", HTTPStatus: status}
}

func TestImportKeepsTheStoredDataBinding(t *testing.T) {
	f := newDatasetService(t)
	stored := boundType("po", "采购单", "res1")
	stored.DataProperties[0].MappedField = &interfaces.Field{Name: "ORDER_NO"}
	stored.DataProperties = stored.DataProperties[:2]
	f.storedNetwork(stored)
	kept, bound, fresh := unboundType("po", "采购单"), boundType("line", "采购单行", "res2"), unboundType("new", "供应商")

	finish, err := f.service.PrepareImportData(t.Context(), importedKN(nil),
		[]*interfaces.ObjectType{kept, bound, fresh}, true)
	if err != nil {
		t.Fatal(err)
	}
	if saveErr := errors.New("save failed"); finish(saveErr) != saveErr {
		t.Error("the import's own error is changed")
	}

	if kept.DataSource == nil || kept.DataSource.ID != "res1" || kept.DataSource == stored.DataSource {
		t.Errorf("data source = %+v, want a copy of the stored one", kept.DataSource)
	}
	var fields []string
	for _, property := range kept.DataProperties {
		if property.MappedField != nil {
			fields = append(fields, property.Name+"="+property.MappedField.Name)
		}
	}
	if got := strings.Join(fields, " "); got != "order_no=ORDER_NO amount=other" {
		t.Errorf("mappings = %s", got)
	}
	if bound.DataSource.ID != "res2" || fresh.DataSource != nil {
		t.Errorf("other object types changed: %+v, %+v", bound.DataSource, fresh.DataSource)
	}
}

// An object type with a kind gets its data from the platform, before and after the import.
func TestImportLeavesObjectTypesWithAKindAlone(t *testing.T) {
	event := unboundType("alarm", "告警")
	event.Kinds = []string{"event"}
	f := newDatasetService(t)
	if _, err := f.service.PrepareImportData(t.Context(), importedKN(&interfaces.KNNewDatasets{}),
		[]*interfaces.ObjectType{event}, true); err != nil || event.DataSource != nil {
		t.Errorf("err = %v, data source = %+v", err, event.DataSource)
	}

	stored := boundType("alarm", "告警", "platform")
	stored.Kinds = []string{"event"}
	f.storedNetwork(stored)
	event.Kinds = nil
	if _, err := f.service.PrepareImportData(t.Context(), importedKN(nil),
		[]*interfaces.ObjectType{event}, true); err != nil || event.DataSource != nil {
		t.Errorf("err = %v, data source = %+v", err, event.DataSource)
	}
}

func TestImportMakesDatasets(t *testing.T) {
	f := newDatasetService(t)
	f.vbs.EXPECT().ListLogicalCatalogs(gomock.Any()).Return(nil, nil)
	var catalog *interfaces.CatalogRequest
	f.vbs.EXPECT().CreateCatalog(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *interfaces.CatalogRequest) (*interfaces.Catalog, error) {
			catalog = req
			return &interfaces.Catalog{ID: req.ID}, nil
		})
	var names []string
	f.vbs.EXPECT().HasResourceNamed(gomock.Any(), gomock.Any(), gomock.Any()).Times(2).
		DoAndReturn(func(_ context.Context, catalogID, name string) (bool, error) {
			names = append(names, name)
			return false, nil
		})
	f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Return(nil).Times(2)
	kn := importedKN(&interfaces.KNNewDatasets{})
	order, supplier := unboundType("po", "采购单"), unboundType("supplier", "供应商")
	// A data source without an ID names the Dataset.
	supplier.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, Name: "供应商主数据"}

	if _, err := f.service.PrepareImportData(t.Context(), kn, []*interfaces.ObjectType{supplier, order}, false); err != nil {
		t.Fatal(err)
	}
	if catalog.Name != "采购" || !catalog.Enabled || catalog.Builtin || !strings.Contains(catalog.Description, "采购") {
		t.Errorf("catalog = %+v", catalog)
	}
	if got := strings.Join(names, " "); got != "采购单 供应商主数据" {
		t.Errorf("Dataset names = %s", got)
	}
	if len(kn.NewDatasets.Created) != 2 {
		t.Fatalf("created = %+v", kn.NewDatasets.Created)
	}
	for i, objectType := range []*interfaces.ObjectType{order, supplier} {
		want := interfaces.NewDataset{ID: objectType.DataSource.ID, Name: names[i], CatalogID: catalog.ID,
			CatalogName: "采购", ObjectTypeID: objectType.OTID, ObjectTypeName: objectType.OTName}
		if got := *kn.NewDatasets.Created[i]; got != want || got.ID == "" {
			t.Errorf("created %+v, want %+v", got, want)
		}
		if objectType.DataSource.CatalogID != "" || objectType.DataProperties[1].MappedField.Name != "amount" {
			t.Errorf("%s is not bound to its Dataset: %+v", objectType.OTName, objectType.DataSource)
		}
	}
}

func TestImportListsEveryProblemBeforeMakingAnything(t *testing.T) {
	f := newDatasetService(t)
	f.storedNetwork(boundType("bound", "合同", "res"))
	f.mayModify(t, nil)
	noKey, badType, bound := unboundType("po", "采购单"), unboundType("line", "采购单行"), unboundType("bound", "合同")
	noKey.PrimaryKeys, noKey.DataProperties[1].Name = nil, "2nd-amount"
	badType.DataProperties[1].Type = "vector"
	kn := importedKN(&interfaces.KNNewDatasets{})
	kn.KeepDataBindings = false

	_, err := f.service.PrepareImportData(t.Context(), kn, []*interfaces.ObjectType{noKey, badType, bound}, true)
	refusal(t, err, http.StatusBadRequest, "primary_keys", "2nd-amount", "采购单行", "amount (vector)", "合同")
	if lines := strings.Split(fmt.Sprint(err.(*httperrors.HTTPError).ErrorDetails), "\n"); len(lines) != 4 {
		t.Errorf("problems = %q, want 4 lines", lines)
	}
}

func TestImportMakesNothingWithoutPermission(t *testing.T) {
	f := newDatasetService(t)
	f.storedNetwork()
	f.mayModify(t, httperrors.NewHTTPError(t.Context(), http.StatusForbidden, httperrors.PublicError_Forbidden))
	_, err := f.service.PrepareImportData(t.Context(), importedKN(&interfaces.KNNewDatasets{}),
		[]*interfaces.ObjectType{unboundType("po", "采购单")}, true)
	refusal(t, err, http.StatusForbidden)
}

func TestImportChoosesTheCatalog(t *testing.T) {
	disabled, builtin, shown, physical := managed("off", "采购"), managed("sys", "采购"), managed("shown", "采购"), managed("db", "采购")
	disabled.Enabled, builtin.Builtin, shown.Operations, physical.Type = false, true, []string{"view_detail"}, "physical"
	datasets := []*interfaces.VegaResource{{ID: "res1", CatalogID: "used"}, {ID: "res2", CatalogID: "shown"}, {ID: "res3", CatalogID: "other"}}

	for name, c := range map[string]struct {
		catalogs []*interfaces.Catalog
		imported []*interfaces.ObjectType
		stored   []*interfaces.ObjectType
		creates  []error // what Vega answers each creation of a catalog with
		want     string
	}{
		"of the network's Datasets": {
			catalogs: []*interfaces.Catalog{managed("named", "采购"), managed("used", "主数据")},
			stored:   []*interfaces.ObjectType{boundType("a", "合同", "table1"), boundType("b", "供应商", "res1")}, want: "主数据"},
		"of the package's Datasets first": {
			catalogs: []*interfaces.Catalog{managed("other", "其他"), managed("used", "主数据")},
			imported: []*interfaces.ObjectType{boundType("z", "发票", "res3")},
			stored:   []*interfaces.ObjectType{boundType("b", "供应商", "res1")}, want: "其他"},
		"the same whatever the package's order": {
			catalogs: []*interfaces.Catalog{managed("other", "其他"), managed("used", "主数据")},
			imported: []*interfaces.ObjectType{boundType("z", "发票", "res3"), boundType("b", "供应商", "res1")}, want: "主数据"},
		"not one the person cannot manage": {
			catalogs: []*interfaces.Catalog{shown, managed("named", "采购_kn1")},
			stored:   []*interfaces.ObjectType{boundType("b", "供应商", "res2")}, want: "采购_kn1"},
		"named after the network":     {catalogs: []*interfaces.Catalog{managed("w", "workshop_results"), managed("named", "采购")}, want: "采购"},
		"never the only one there is": {catalogs: []*interfaces.Catalog{managed("w", "workshop_results")}, creates: []error{nil}, want: "采购"},
		"new, when the name is taken": {
			catalogs: []*interfaces.Catalog{disabled, builtin, shown, physical},
			creates:  []error{vegaRefuses(http.StatusConflict), nil}, want: "采购_kn1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatasetService(t)
			f.storedNetwork(c.stored...)
			f.mayModify(t, nil)
			f.vbs.EXPECT().ListLogicalCatalogs(gomock.Any()).Return(c.catalogs, nil)
			f.vbs.EXPECT().ListDatasets(gomock.Any()).Return(datasets, nil).AnyTimes()
			created := 0
			f.vbs.EXPECT().CreateCatalog(gomock.Any(), gomock.Any()).Times(len(c.creates)).
				DoAndReturn(func(context.Context, *interfaces.CatalogRequest) (*interfaces.Catalog, error) {
					created++
					return &interfaces.Catalog{}, c.creates[created-1]
				})
			f.vbs.EXPECT().HasResourceNamed(gomock.Any(), gomock.Any(), "采购单").Return(false, nil)
			f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Return(nil)
			kn := importedKN(&interfaces.KNNewDatasets{})
			if _, err := f.service.PrepareImportData(t.Context(), kn,
				append(c.imported, unboundType("po", "采购单")), true); err != nil {
				t.Fatal(err)
			}
			if got := kn.NewDatasets.Created[0].CatalogName; got != c.want {
				t.Errorf("catalog = %s, want %s", got, c.want)
			}
		})
	}
}

func TestImportUsesTheCatalogItIsGiven(t *testing.T) {
	f := newDatasetService(t)
	f.catalog()
	f.vbs.EXPECT().HasResourceNamed(gomock.Any(), "cat1", "采购单").Return(false, nil)
	f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Return(vegaRefuses(http.StatusForbidden))
	f.stored()
	// The catalog is not the import's own, so it stays.
	f.vbs.EXPECT().DeleteResource(gomock.Any(), gomock.Any()).Return(nil)
	_, err := f.service.PrepareImportData(t.Context(), importedKN(&interfaces.KNNewDatasets{CatalogID: "cat1"}),
		[]*interfaces.ObjectType{unboundType("po", "采购单")}, false)
	refusal(t, err, http.StatusForbidden, "采购", "resource_manage")
}

func TestImportWithoutACatalog(t *testing.T) {
	for name, c := range map[string]struct {
		answer  error
		removed bool
		status  int
		want    string
	}{
		"not allowed to create one": {vegaRefuses(http.StatusForbidden), false, http.StatusForbidden, "--catalog-id"},
		"refused":                   {vegaRefuses(http.StatusBadRequest), false, http.StatusBadRequest, "采购"},
		// The catalog may have been made.
		"no answer":    {errors.New("vega dependency request failed"), true, http.StatusBadGateway, "采购"},
		"server error": {vegaRefuses(http.StatusInternalServerError), true, http.StatusBadGateway, "采购"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatasetService(t)
			f.vbs.EXPECT().ListLogicalCatalogs(gomock.Any()).Return(nil, nil)
			var id string
			f.vbs.EXPECT().CreateCatalog(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, req *interfaces.CatalogRequest) (*interfaces.Catalog, error) {
					id = req.ID
					return nil, c.answer
				})
			if c.removed {
				f.vbs.EXPECT().DeleteCatalog(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, removed string) error {
						if removed != id {
							t.Errorf("removed %s, made %s", removed, id)
						}
						return vegaRefuses(http.StatusNotFound)
					})
			}
			_, err := f.service.PrepareImportData(t.Context(), importedKN(&interfaces.KNNewDatasets{}),
				[]*interfaces.ObjectType{unboundType("po", "采购单")}, false)
			refusal(t, err, c.status, c.want)
		})
	}
}

func TestFailedImportRemovesItsDatasetsAndCatalog(t *testing.T) {
	saveErr := httperrors.NewHTTPError(t.Context(), http.StatusConflict, httperrors.PublicError_Conflict).WithErrorDetails("保存失败")
	for name, c := range map[string]struct {
		createDataset error
		deleteCatalog error
		status        int
		want          []string
	}{
		"the save fails":                 {nil, nil, http.StatusConflict, []string{"保存失败"}},
		"the Dataset cannot be made":     {vegaRefuses(http.StatusInternalServerError), nil, http.StatusBadGateway, []string{"采购单"}},
		"the catalog holds data by then": {nil, vegaRefuses(http.StatusConflict), http.StatusConflict, []string{"保存失败"}},
		"the catalog cannot be removed":  {nil, vegaRefuses(http.StatusInternalServerError), http.StatusConflict, []string{"保存失败", "数据目录 采购"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatasetService(t)
			f.vbs.EXPECT().ListLogicalCatalogs(gomock.Any()).Return(nil, nil)
			f.vbs.EXPECT().CreateCatalog(gomock.Any(), gomock.Any()).Return(&interfaces.Catalog{}, nil)
			f.vbs.EXPECT().HasResourceNamed(gomock.Any(), gomock.Any(), "采购单").Return(false, nil)
			f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Return(c.createDataset)
			f.stored()
			gomock.InOrder(
				f.vbs.EXPECT().DeleteResource(gomock.Any(), gomock.Any()).Return(nil),
				f.vbs.EXPECT().DeleteCatalog(gomock.Any(), gomock.Any()).Return(c.deleteCatalog),
			)
			finish, err := f.service.PrepareImportData(t.Context(), importedKN(&interfaces.KNNewDatasets{}),
				[]*interfaces.ObjectType{unboundType("po", "采购单")}, false)
			if err == nil {
				if done := finish(nil); done != nil {
					t.Fatalf("finish(nil) = %v", done)
				}
				err = finish(saveErr)
			}
			refusal(t, err, c.status, c.want...)
			if name != "the catalog cannot be removed" && strings.Contains(fmt.Sprint(err.(*httperrors.HTTPError).ErrorDetails), "自动删除") {
				t.Errorf("details = %v", err.(*httperrors.HTTPError).ErrorDetails)
			}
		})
	}
}
