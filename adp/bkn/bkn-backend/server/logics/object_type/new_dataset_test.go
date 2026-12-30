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

func orderType(id, name string) *interfaces.ObjectType {
	return &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: id, OTName: name,
			DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, CatalogID: "cat1"},
			DataProperties: []*interfaces.DataProperty{
				{Name: "order_no", DisplayName: "单号", Type: "string", Comment: "采购单号"},
				{Name: "amount", DisplayName: "金额", Type: "decimal", MappedField: &interfaces.Field{Name: "other"}},
				{Name: "tax", DisplayName: "金额 ", Type: "decimal"},
				{Name: "note", DisplayName: "tax", Type: "text"},
			},
			PrimaryKeys: []string{"order_no"},
		},
		KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
	}
}

type newDatasetFixture struct {
	service *objectTypeService
	ota     *bmock.MockObjectTypeAccess
	vbs     *bmock.MockVegaBackendService
}

func newDatasetService(t *testing.T) newDatasetFixture {
	ctrl := gomock.NewController(t)
	f := newDatasetFixture{ota: bmock.NewMockObjectTypeAccess(ctrl), vbs: bmock.NewMockVegaBackendService(ctrl)}
	f.service = &objectTypeService{ota: f.ota, vbs: f.vbs}
	return f
}

// absent says that no object type of the save is stored yet.
func (f newDatasetFixture) absent() {
	f.ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any()).Return("", false, nil).AnyTimes()
	f.ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any()).Return("", false, nil).AnyTimes()
	f.ota.EXPECT().GetObjectTypeIdentitiesByIDsOrNames(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, gomock.Any(), gomock.Any()).
		Return(nil, nil).AnyTimes()
}

func (f newDatasetFixture) catalog() {
	f.vbs.EXPECT().GetCatalogByID(gomock.Any(), "cat1").
		Return(&interfaces.Catalog{ID: "cat1", Name: "采购", Type: interfaces.CatalogTypeLogical, Enabled: true}, nil)
}

func (f newDatasetFixture) stored(objectTypes ...*interfaces.ObjectType) *gomock.Call {
	return f.ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn1", interfaces.MAIN_BRANCH, gomock.Any()).Return(objectTypes, nil)
}

func refusal(t *testing.T, err error, status int, parts ...string) {
	t.Helper()
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != status {
		t.Fatalf("err = %v, want HTTP %d", err, status)
	}
	for _, part := range parts {
		if !strings.Contains(fmt.Sprint(httpErr.ErrorDetails), part) {
			t.Errorf("details = %v, want %q in them", httpErr.ErrorDetails, part)
		}
	}
}

func TestCreateNewDatasetsBindsTheObjectType(t *testing.T) {
	f := newDatasetService(t)
	f.absent()
	f.catalog()
	f.vbs.EXPECT().HasResourceNamed(gomock.Any(), "cat1", "采购单").Return(false, nil)
	var made *interfaces.VegaResource
	f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, dataset *interfaces.VegaResource) error { made = dataset; return nil })
	objectType := orderType("", "采购单")

	finish, err := f.service.CreateNewDatasets(t.Context(), []*interfaces.ObjectType{objectType}, interfaces.ImportMode_Normal)
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(nil); err != nil {
		t.Fatalf("finish(nil) = %v", err)
	}

	if made.ID == "" || made.CatalogID != "cat1" || made.Name != "采购单" || made.Category != interfaces.ResourceCategoryDataset {
		t.Errorf("dataset = %+v", made)
	}
	if *objectType.DataSource != (interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: made.ID, Name: "采购单", NewDataset: true}) {
		t.Errorf("data source = %+v, want the new Dataset without the catalog", objectType.DataSource)
	}
	var fields []string
	for i, field := range made.SchemaDefinition {
		fields = append(fields, fmt.Sprintf("%s %s %s %v", field.Name, field.Type, field.DisplayName, field.Attributes))
		if got := objectType.DataProperties[i].MappedField.Name; got != objectType.DataProperties[i].Name {
			t.Errorf("property %s is mapped to %s", objectType.DataProperties[i].Name, got)
		}
	}
	want := []string{
		"order_no string 单号 map[]",
		"amount decimal 金额 map[precision:18 scale:6]",
		// The label is taken by another field, or is another field's name.
		"tax decimal tax map[precision:18 scale:6]",
		"note text note map[]",
	}
	if strings.Join(fields, "\n") != strings.Join(want, "\n") {
		t.Errorf("fields:\n%s\nwant:\n%s", strings.Join(fields, "\n"), strings.Join(want, "\n"))
	}
	if made.SchemaDefinition[0].Description != "采购单号" {
		t.Errorf("description = %q", made.SchemaDefinition[0].Description)
	}
}

func TestValidateNewDatasetNamesWhatToCorrect(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*interfaces.ObjectType)
		want   []string
	}{
		"both id and catalog": {func(o *interfaces.ObjectType) { o.DataSource.ID = "res" }, []string{"catalog_id"}},
		"no primary key":      {func(o *interfaces.ObjectType) { o.PrimaryKeys = nil }, []string{"primary_keys"}},
		"kind":                {func(o *interfaces.ObjectType) { o.Kinds = []string{"event"} }, []string{"catalog_id"}},
		"long name":           {func(o *interfaces.ObjectType) { o.DataSource.Name = strings.Repeat("长", 129) }, []string{"128"}},
		"every bad name": {func(o *interfaces.ObjectType) {
			o.DataProperties[1].Name, o.DataProperties[2].Name = "2nd-amount", "tax-rate"
		}, []string{"2nd-amount, tax-rate"}},
		"every bad type": {func(o *interfaces.ObjectType) {
			o.DataProperties[1].Type, o.DataProperties[2].Type, o.DataProperties[3].Type = "keyword", "vector", ""
		}, []string{"amount (keyword), tax (vector), note ()"}},
	} {
		t.Run(name, func(t *testing.T) {
			objectType := orderType("po", "采购单")
			if err := ValidateNewDataset(t.Context(), objectType); err != nil {
				t.Fatalf("the unchanged object type is refused: %v", err)
			}
			c.change(objectType)
			refusal(t, ValidateNewDataset(t.Context(), objectType), http.StatusBadRequest, c.want...)
		})
	}
}

func TestCreateNewDatasetsRefusesBeforeMakingAny(t *testing.T) {
	catalog := func(change func(*interfaces.Catalog)) func(newDatasetFixture) {
		return func(f newDatasetFixture) {
			f.absent()
			c := &interfaces.Catalog{ID: "cat1", Name: "采购", Type: interfaces.CatalogTypeLogical, Enabled: true}
			change(c)
			f.vbs.EXPECT().GetCatalogByID(gomock.Any(), "cat1").Return(c, nil)
		}
	}
	for name, c := range map[string]struct {
		mode   string
		setup  func(newDatasetFixture)
		status int
		want   string
	}{
		"physical catalog": {interfaces.ImportMode_Normal, catalog(func(c *interfaces.Catalog) { c.Type = "physical" }), http.StatusBadRequest, "采购"},
		"built-in catalog": {interfaces.ImportMode_Normal, catalog(func(c *interfaces.Catalog) { c.Builtin = true }), http.StatusBadRequest, "采购"},
		"disabled catalog": {interfaces.ImportMode_Normal, catalog(func(c *interfaces.Catalog) { c.Enabled = false }), http.StatusBadRequest, "采购"},
		"missing catalog": {interfaces.ImportMode_Normal, func(f newDatasetFixture) {
			f.absent()
			f.vbs.EXPECT().GetCatalogByID(gomock.Any(), "cat1").Return(nil, nil)
		}, http.StatusBadRequest, "cat1"},
		"name taken": {interfaces.ImportMode_Normal, func(f newDatasetFixture) {
			f.absent()
			f.catalog()
			f.vbs.EXPECT().HasResourceNamed(gomock.Any(), "cat1", "采购单").Return(true, nil)
		}, http.StatusBadRequest, "data_source.name"},
		"object type exists": {interfaces.ImportMode_Normal, func(f newDatasetFixture) {
			f.ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "po").Return("采购单", true, nil)
			f.ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "采购单").Return("po", true, nil)
		}, http.StatusBadRequest, "po"},
		"bound already": {interfaces.ImportMode_Overwrite, func(f newDatasetFixture) {
			f.ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "po").Return("采购单", true, nil)
			f.ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "采购单").Return("po", true, nil)
			bound := orderType("po", "采购单")
			bound.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "res"}
			f.stored(bound)
		}, http.StatusBadRequest, "catalog_id"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatasetService(t)
			c.setup(f)
			finish, err := f.service.CreateNewDatasets(t.Context(),
				[]*interfaces.ObjectType{orderType("po", "采购单")}, c.mode)
			refusal(t, err, c.status, c.want)
			if finish != nil {
				t.Error("a refused request returned a function to finish")
			}
		})
	}
}

func TestCreateNewDatasetsLeavesWhatAnIgnoreImportSkips(t *testing.T) {
	f := newDatasetService(t)
	f.ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "po").Return("采购单", true, nil)
	f.ota.EXPECT().CheckObjectTypeExistByName(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "采购单").Return("po", true, nil)
	objectType := orderType("po", "采购单")

	if _, err := f.service.CreateNewDatasets(t.Context(), []*interfaces.ObjectType{objectType}, interfaces.ImportMode_Ignore); err != nil {
		t.Fatal(err)
	}
	if WantsNewDataset(objectType) {
		t.Error("the skipped object type still asks for a Dataset, which the save refuses")
	}
}

// The second creation fails: the first Dataset goes, and so does the second, which a request
// without an answer may have made.
func TestCreateNewDatasetsRemovesAllWhenOneFails(t *testing.T) {
	for name, c := range map[string]struct {
		failure error
		status  int
	}{
		"no answer": {errors.New("vega dependency request failed"), http.StatusBadGateway},
		"forbidden": {&interfaces.VegaStatusError{Operation: "CreateResource", HTTPStatus: http.StatusForbidden}, http.StatusForbidden},
		"refused": {&interfaces.VegaStatusError{Operation: "CreateResource", HTTPStatus: http.StatusBadRequest,
			Details: "采购单行 has a field Vega does not take"}, http.StatusBadRequest},
		"server error": {&interfaces.VegaStatusError{Operation: "CreateResource", HTTPStatus: http.StatusInternalServerError}, http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatasetService(t)
			f.absent()
			f.catalog()
			f.stored()
			f.vbs.EXPECT().HasResourceNamed(gomock.Any(), "cat1", gomock.Any()).Return(false, nil).Times(2)
			var ids []string
			f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Times(2).
				DoAndReturn(func(_ context.Context, dataset *interfaces.VegaResource) error {
					ids = append(ids, dataset.ID)
					if len(ids) == 2 {
						return c.failure
					}
					return nil
				})
			var removed []string
			f.vbs.EXPECT().DeleteResource(gomock.Any(), gomock.Any()).Times(2).
				DoAndReturn(func(_ context.Context, id string) error {
					removed = append(removed, id)
					if len(removed) == 2 {
						return &interfaces.VegaStatusError{Operation: "DeleteResource", HTTPStatus: http.StatusNotFound}
					}
					return nil
				})

			_, err := f.service.CreateNewDatasets(t.Context(),
				[]*interfaces.ObjectType{orderType("po", "采购单"), orderType("line", "采购单行")}, interfaces.ImportMode_Normal)
			refusal(t, err, c.status, "采购单行")
			if strings.Join(ids, ",") != strings.Join(removed, ",") {
				t.Errorf("made %v, removed %v", ids, removed)
			}
		})
	}
}

func TestFinishAfterAFailedSave(t *testing.T) {
	saveErr := httperrors.NewHTTPError(t.Context(), http.StatusConflict, httperrors.PublicError_Conflict).WithErrorDetails("保存失败")
	begin := func(t *testing.T) (newDatasetFixture, *interfaces.ObjectType, func(error) error) {
		f := newDatasetService(t)
		f.absent()
		f.catalog()
		f.vbs.EXPECT().HasResourceNamed(gomock.Any(), "cat1", "采购单").Return(false, nil)
		f.vbs.EXPECT().CreateResource(gomock.Any(), gomock.Any()).Return(nil)
		objectType := orderType("po", "采购单")
		finish, err := f.service.CreateNewDatasets(t.Context(), []*interfaces.ObjectType{objectType}, interfaces.ImportMode_Normal)
		if err != nil {
			t.Fatal(err)
		}
		return f, objectType, finish
	}

	t.Run("removes the Dataset", func(t *testing.T) {
		f, objectType, finish := begin(t)
		f.stored()
		f.vbs.EXPECT().DeleteResource(gomock.Any(), objectType.DataSource.ID).Return(nil)
		if err := finish(saveErr); err != error(saveErr) {
			t.Errorf("err = %v, want the save's own error", err)
		}
	})
	t.Run("names the Dataset it could not remove", func(t *testing.T) {
		f, _, finish := begin(t)
		f.stored()
		f.vbs.EXPECT().DeleteResource(gomock.Any(), gomock.Any()).Return(errors.New("vega dependency request failed"))
		refusal(t, finish(saveErr), http.StatusConflict, "保存失败", "采购单", "采购")
	})
	t.Run("keeps the Dataset of a save that was committed", func(t *testing.T) {
		f, objectType, finish := begin(t)
		f.stored(objectType)
		if err := finish(saveErr); err != error(saveErr) {
			t.Errorf("err = %v, want the save's own error", err)
		}
	})
	t.Run("keeps the Dataset when it cannot tell", func(t *testing.T) {
		f, _, finish := begin(t)
		f.ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn1", interfaces.MAIN_BRANCH, gomock.Any()).
			Return(nil, errors.New("database is down"))
		refusal(t, finish(saveErr), http.StatusConflict, "保存失败", "采购单")
	})
}

// Two saves of one unbound object type each make a Dataset. The second must not take the object
// type away from the first one's Dataset.
func TestUpdateRefusesAnObjectTypeBoundMeanwhile(t *testing.T) {
	f := newDatasetService(t)
	ctrl := gomock.NewController(t)
	permissions := bmock.NewMockPermissionService(ctrl)
	permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	f.service.ps = permissions
	f.ota.EXPECT().CheckObjectTypeExistByID(gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "po").Return("采购单", true, nil)
	first, second := orderType("po", "采购单"), orderType("po", "采购单")
	first.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "first"}
	second.DataSource = &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "second", NewDataset: true}
	f.ota.EXPECT().GetObjectTypeByID(gomock.Any(), gomock.Any(), "kn1", interfaces.MAIN_BRANCH, "po").Return(first, nil)

	refusal(t, f.service.UpdateObjectType(t.Context(), nil, second, false), http.StatusBadRequest, "采购单")
}

func TestSavesThatMakeNoDatasetRefuseACatalog(t *testing.T) {
	f := newDatasetService(t)
	_, err := f.service.CreateObjectTypes(t.Context(), nil, []*interfaces.ObjectType{orderType("po", "采购单")},
		interfaces.ImportMode_Normal, true, false)
	refusal(t, err, http.StatusBadRequest, "采购单")
	refusal(t, f.service.UpdateObjectType(t.Context(), nil, orderType("po", "采购单"), false), http.StatusBadRequest, "采购单")
}
