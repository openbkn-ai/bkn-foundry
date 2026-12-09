// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

// A property mapped to a field its resource does not have saved without a word and
// failed every read after (#3516): the customer's projectname was mapped by a name whose
// case differed from the resource's projectName.

func quotationType(properties ...*interfaces.DataProperty) *interfaces.ObjectType {
	return &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID: "quotation", OTName: "quotation",
			DataSource:     &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "res_quotation"},
			DataProperties: properties,
		},
		KNID: "kn1",
	}
}

func mapped(name, field string) *interfaces.DataProperty {
	return &interfaces.DataProperty{Name: name, Type: "string", MappedField: &interfaces.Field{Name: field}}
}

func quotationResource(category string) *interfaces.VegaResource {
	return &interfaces.VegaResource{
		ID: "res_quotation", Name: "quotation_main", Category: category,
		SchemaDefinition: []*interfaces.Property{{Name: "id"}, {Name: "projectName"}},
	}
}

func TestStrictValidationRefusesAMappedFieldTheResourceLacks(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().GetResourceSchema(gomock.Any(), "res_quotation", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).
		Return(quotationResource("table"), nil)
	service := &objectTypeService{vbs: vbs}

	err := service.validateObjectTypeStrictExternalDeps(context.Background(),
		quotationType(mapped("id", "id"), mapped("project", "projectname"), &interfaces.DataProperty{Name: "note"}))

	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
		httpErr.ErrorCode != berrors.BknBackend_ObjectType_InvalidParameter {
		t.Fatalf("err = %v, want 400 %s", err, berrors.BknBackend_ObjectType_InvalidParameter)
	}
	details := fmt.Sprint(httpErr.ErrorDetails)
	if !strings.Contains(details, "project (projectname)") || strings.Contains(details, "id (id)") ||
		strings.Contains(details, "note") {
		t.Errorf("details = %q, want only project (projectname) named", details)
	}
}

func TestStrictValidationAcceptsMappingsTheResourceCannotJudge(t *testing.T) {
	for _, category := range []string{"table", "dataset", "index", ""} {
		t.Run(category, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			vbs := bmock.NewMockVegaBackendService(ctrl)
			resource := quotationResource(category)
			properties := []*interfaces.DataProperty{mapped("project", "projectname")}
			if category == "table" {
				// A table judges, so the mapping it holds is the one a table accepts.
				properties = []*interfaces.DataProperty{mapped("project", "projectName")}
			}
			vbs.EXPECT().GetResourceSchema(gomock.Any(), "res_quotation", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).
				Return(resource, nil)
			service := &objectTypeService{vbs: vbs}

			if err := service.validateObjectTypeStrictExternalDeps(context.Background(), quotationType(properties...)); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		})
	}
}

func TestUpdatingDataPropertiesChecksOnlyTheUpdatedMappings(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().GetResourceSchema(gomock.Any(), "res_quotation", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).
		Return(quotationResource("table"), nil).Times(2)
	service := &objectTypeService{vbs: vbs}
	// A stored property went stale; updating another one must not be blocked by it.
	objectType := quotationType(mapped("id", "id"), mapped("stale", "gone"))

	if err := service.checkUpdatedMappedFields(context.Background(), objectType,
		[]*interfaces.DataProperty{mapped("id", "id")}); err != nil {
		t.Fatalf("updating an intact mapping: err = %v, want nil", err)
	}
	err := service.checkUpdatedMappedFields(context.Background(), objectType,
		[]*interfaces.DataProperty{mapped("project", "projectname")})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
		!strings.Contains(fmt.Sprint(httpErr.ErrorDetails), "project (projectname)") ||
		strings.Contains(fmt.Sprint(httpErr.ErrorDetails), "stale") {
		t.Fatalf("err = %v, want 400 naming only project (projectname)", err)
	}
}

func TestUpdatingDataPropertiesSkipsTheCheckWhenTheResourceCannotBeRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	vbs := bmock.NewMockVegaBackendService(ctrl)
	vbs.EXPECT().GetResourceSchema(gomock.Any(), "res_quotation", interfaces.OPERATION_TYPE_VIEW_DETAIL, false).
		Return(nil, errors.New("vega unavailable"))
	service := &objectTypeService{vbs: vbs}

	if err := service.checkUpdatedMappedFields(context.Background(), quotationType(),
		[]*interfaces.DataProperty{mapped("project", "projectname")}); err != nil {
		t.Fatalf("err = %v, want nil when the resource cannot be read", err)
	}
}

func TestDetailMarksTheMappingsItsResourceNoLongerHas(t *testing.T) {
	service := &objectTypeService{appSetting: &common.AppSetting{}}
	intact := mapped("id", "id")
	// A value decoded from a stored document means nothing.
	intact.MappedFieldMissing = true
	objectType := quotationType(intact, mapped("project", "projectname"), &interfaces.DataProperty{Name: "note"})

	if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
		"res_quotation": {resource: quotationResource("table")},
	}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, property := range objectType.DataProperties {
		got[property.Name] = property.MappedFieldMissing
	}
	if got["id"] || !got["project"] || got["note"] {
		t.Fatalf("mapped_field_missing = %v, want only project", got)
	}
	encoded, err := json.Marshal(objectType.DataProperties)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(encoded), `"mapped_field_missing":true`) != 1 {
		t.Fatalf("data properties = %s, want one mapped_field_missing", encoded)
	}
}

func TestDetailLeavesMappingsUnmarkedWhenTheResourceCannotJudge(t *testing.T) {
	for _, category := range []string{"dataset", ""} {
		t.Run(category, func(t *testing.T) {
			service := &objectTypeService{appSetting: &common.AppSetting{}}
			objectType := quotationType(mapped("project", "projectname"))

			if err := service.processObjectTypeDetails(context.Background(), objectType, map[string]vegaResourceLookup{
				"res_quotation": {resource: quotationResource(category)},
			}); err != nil {
				t.Fatal(err)
			}
			if objectType.DataProperties[0].MappedFieldMissing {
				t.Fatal("a resource that cannot judge marked the mapping missing")
			}
		})
	}
}
