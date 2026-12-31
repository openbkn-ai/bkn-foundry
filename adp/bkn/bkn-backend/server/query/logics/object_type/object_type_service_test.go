// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	. "github.com/smartystreets/goconvey/convey"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

type objectTypeProxyResolverStub struct {
	bindings []interfaces.TrustedProxyBinding
	err      error
}

func TestSelectedObjectLogicPropertiesPreservesAccessAndOrder(t *testing.T) {
	logic := []*interfaces.LogicProperty{
		{Name: "hidden", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
			DataSource: &interfaces.ResourceInfo{BoxID: "box", ToolID: "hidden-tool"}},
		{Name: "first", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
			DataSource: &interfaces.ResourceInfo{BoxID: "box", ToolID: "first-tool"}},
		{Name: "second", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
			DataSource: &interfaces.ResourceInfo{BoxID: "box", ToolID: "second-tool"}},
	}
	objectType := interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		LogicProperties: logic,
	}}
	plan := &propertyAccessPlan{returnLogic: map[string]struct{}{"first": {}, "second": {}}}
	selected := selectedObjectLogicProperties(objectType, plan)
	if len(selected) != 2 || selected[0] != logic[1] || selected[1] != logic[2] {
		t.Fatalf("selected logical properties = %#v", selected)
	}
	row := map[string]any{}
	service := &objectTypeService{}
	if err := service.addLogicProperties(context.Background(), row, selected); err != nil {
		t.Fatalf("addLogicProperties() error = %v", err)
	}
	if _, exists := row["hidden"]; exists {
		t.Fatal("unapproved logical property was constructed")
	}
	for _, name := range []string{"first", "second"} {
		if _, exists := row[name].(interfaces.CypherProperty); !exists {
			t.Fatalf("approved logical property %q is missing: %#v", name, row)
		}
	}
}

type fullPropertyAccessStub struct{}

type trueRowFilterStub struct{}

func (trueRowFilterStub) ResolveRowFilters(_ context.Context,
	refs []string) ([]interfaces.RowFilterDecisionEntry, error) {
	entries := make([]interfaces.RowFilterDecisionEntry, 0, len(refs))
	for _, ref := range refs {
		entries = append(entries, interfaces.RowFilterDecisionEntry{
			ObjectTypeRef: ref, Predicate: interfaces.RowFilterPredicate{Kind: "true"},
			EffectiveRowFilterDigest: "sha256:test-row-filter-true",
		})
	}
	return entries, nil
}

func (fullPropertyAccessStub) ResolvePropertyLevels(_ context.Context,
	items []interfaces.PropertyLevelsRequestItem) ([]interfaces.PropertyLevelsDecisionEntry, error) {
	entries := make([]interfaces.PropertyLevelsDecisionEntry, 0, len(items))
	for _, item := range items {
		entry := interfaces.PropertyLevelsDecisionEntry{ObjectTypeRef: item.ObjectTypeRef}
		for _, name := range item.Properties {
			entry.Properties = append(entry.Properties, interfaces.PropertyAccessDecision{
				Name: name, Level: interfaces.PropertyAccessFull, Source: "test",
			})
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (s *objectTypeProxyResolverStub) Resolve(ctx context.Context,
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

func Test_NewObjectTypeService(t *testing.T) {
	Convey("Test NewObjectTypeService", t, func() {
		appSetting := &common.AppSetting{}

		Convey("成功 - 创建服务实例", func() {
			service := NewObjectTypeService(appSetting)
			So(service, ShouldNotBeNil)
		})

		Convey("成功 - 单例模式", func() {
			service1 := NewObjectTypeService(appSetting)
			service2 := NewObjectTypeService(appSetting)
			So(service1, ShouldEqual, service2)
		})
	})
}

func TestObjectTypeSchemaUsesPublishedViewDetailBinding(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	vega := omock.NewMockVegaBackendAccess(ctrl)
	proxy := &objectTypeProxyResolverStub{}
	service := &objectTypeService{omAccess: models, vba: vega, proxy: proxy, propertyAccess: fullPropertyAccessStub{}, rowFilters: trueRowFilterStub{}}

	models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
		interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID: "ot-1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
				DataProperties: []cond.DataProperty{{Name: "id", Type: "string", MappedField: cond.Field{Name: "id"}}},
			},
			KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		}, true, nil)
	vega.EXPECT().GetResourceSchema(gomock.Any(), "resource-1").DoAndReturn(
		func(ctx context.Context, _ string) (*interfaces.ResourceSchemaResponse, error) {
			trusted, ok := interfaces.TrustedProxyContextFromContext(ctx)
			if !ok || trusted.Binding.Operation != interfaces.PermissionOperationViewDetail {
				t.Fatalf("missing view_detail proxy context: %#v", trusted)
			}
			return &interfaces.ResourceSchemaResponse{SchemaDefinition: []map[string]any{{"name": "id", "type": "string"}}}, nil
		})

	got, err := service.GetObjectTypeSchema(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1")
	if err != nil {
		t.Fatalf("GetObjectTypeSchema() error = %v", err)
	}
	if len(got.SchemaDefinition) != 1 || proxy.bindings[0].TargetID != "resource-1" ||
		proxy.bindings[0].Operation != interfaces.PermissionOperationViewDetail {
		t.Fatalf("unexpected schema/proxy binding: %#v %#v", got, proxy.bindings)
	}
}

func TestObjectTypeSchemaSupportsLegacyResourceBindingWithoutType(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	vega := omock.NewMockVegaBackendAccess(ctrl)
	proxy := &objectTypeProxyResolverStub{}
	service := &objectTypeService{omAccess: models, vba: vega, proxy: proxy, propertyAccess: fullPropertyAccessStub{}, rowFilters: trueRowFilterStub{}}

	models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
		interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID: "ot-1", DataSource: &interfaces.ResourceInfo{ID: "resource-1"},
				DataProperties: []cond.DataProperty{{Name: "id", Type: "string", MappedField: cond.Field{Name: "id"}}},
			},
			KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		}, true, nil)
	vega.EXPECT().GetResourceSchema(gomock.Any(), "resource-1").Return(
		&interfaces.ResourceSchemaResponse{SchemaDefinition: []map[string]any{{"name": "id", "type": "string"}}}, nil)

	got, err := service.GetObjectTypeSchema(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1")
	if err != nil {
		t.Fatalf("GetObjectTypeSchema() error = %v", err)
	}
	if len(got.SchemaDefinition) != 1 || len(proxy.bindings) != 1 || proxy.bindings[0].TargetID != "resource-1" {
		t.Fatalf("unexpected schema/proxy binding: %#v %#v", got, proxy.bindings)
	}
}

// The properties of an object type without data, and what the caller may see of them, are defined
// all the same; there is only no resource to read them from.
func TestObjectTypeSchemaWithoutADataSource(t *testing.T) {
	for name, source := range map[string]*interfaces.ResourceInfo{"absent": nil, "without an id": {Type: interfaces.DATA_SOURCE_TYPE_RESOURCE}} {
		ctrl := gomock.NewController(t)
		models := omock.NewMockOntologyManagerAccess(ctrl)
		proxy := &objectTypeProxyResolverStub{}
		service := &objectTypeService{omAccess: models, vba: omock.NewMockVegaBackendAccess(ctrl), proxy: proxy,
			propertyAccess: fullPropertyAccessStub{}, rowFilters: trueRowFilterStub{}}
		models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
			interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot-1", DataSource: source, DataProperties: []cond.DataProperty{{Name: "id", Type: "string"}},
				},
				KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
			}, true, nil)

		got, err := service.GetObjectTypeSchema(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1")
		if err != nil {
			t.Fatalf("%s: GetObjectTypeSchema() error = %v", name, err)
		}
		if got.SchemaDefinition == nil || len(got.SchemaDefinition) != 0 || len(got.EffectivePermissions) != 1 || len(proxy.bindings) != 0 {
			t.Fatalf("%s: schema = %#v, proxy bindings = %#v", name, got, proxy.bindings)
		}
	}
}

func TestObjectTypeSampleDataUsesQueryDataProxyBinding(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	vega := &vegaStubForOTQuery{resp: &interfaces.DatasetQueryResponse{
		Entries: []map[string]any{{"field1": "sample"}}, TotalCount: new(int64(1)),
	}}
	proxy := &objectTypeProxyResolverStub{}
	service := &objectTypeService{omAccess: models, vba: vega, proxy: proxy, propertyAccess: fullPropertyAccessStub{}, rowFilters: trueRowFilterStub{}}
	models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
		interfaces.ObjectType{
			ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
				OTID: "ot-1", OTName: "Orders",
				DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
				DataProperties: []cond.DataProperty{{
					Name: "order_id", DisplayName: "Order ID", MappedField: cond.Field{Name: "field1"},
				}},
				PrimaryKeys: []string{"order_id"}, DisplayKey: "order_id",
			},
			KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		}, true, nil)

	got, err := service.GetObjectTypeSampleData(context.Background(), &interfaces.ObjectQueryBaseOnObjectType{
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, ObjectTypeID: "ot-1",
	})
	if err != nil {
		t.Fatalf("GetObjectTypeSampleData() error = %v", err)
	}
	if got.Name != "Orders" || len(got.Columns) != 1 || got.Columns[0].DataIndex != "order_id" ||
		len(got.Entries) != 1 || got.Entries[0]["order_id"] != "sample" ||
		proxy.bindings[0].Operation != interfaces.PermissionOperationQueryData {
		t.Fatalf("unexpected sample response/binding: %#v %#v", got, proxy.bindings)
	}
}

func cypherLogicProperty(statement string, parameters ...interfaces.Parameter) *interfaces.LogicProperty {
	return &interfaces.LogicProperty{
		Name: "active_materials", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
		DataSource: &interfaces.ResourceInfo{Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER, Statement: statement},
		Parameters: parameters,
	}
}

func cypherResult(column string, values ...any) *interfaces.CypherQueryResult {
	result := &interfaces.CypherQueryResult{Columns: []interfaces.CypherColumn{{Name: column}}}
	for _, value := range values {
		result.Entries = append(result.Entries, map[string]any{column: value})
	}
	return result
}

// A cypher logic property is evaluated by bkn-backend as the caller, with the instance's values
// bound to the statement's parameters, and without any call to the Execution Factory: the
// service has no access to it at all.
func TestCypherLogicPropertyRunsTheStatementWithTheInstanceValues(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	service := &objectTypeService{omAccess: models}
	statement := "MATCH (s:supplier {supplier_id: $id})-[:supplies]->(m:material) WHERE m.region = $region AND m.grade = $grade RETURN count(m)"
	logicProperty := cypherLogicProperty(statement,
		interfaces.Parameter{Name: "id", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_PROP, Value: "supplier_id"},
		interfaces.Parameter{Name: "region", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT},
		interfaces.Parameter{Name: "grade", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_CONST, Value: "A"},
	)
	row := map[string]any{"supplier_id": "s-1"}
	if err := service.addLogicProperties(context.Background(), row, []*interfaces.LogicProperty{logicProperty}); err != nil {
		t.Fatal(err)
	}
	models.EXPECT().RunCypher(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, gomock.Any()).
		DoAndReturn(func(ctx context.Context, _, _ string, query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				t.Error("the evaluation has no timeout")
			}
			if query.Query != statement {
				t.Errorf("statement = %q", query.Query)
			}
			want := map[string]any{"id": "s-1", "region": "north", "grade": "A"}
			if !reflect.DeepEqual(query.Parameters, want) {
				t.Errorf("parameters = %#v, want %#v", query.Parameters, want)
			}
			return cypherResult("count(m)", json.Number("7")), nil
		})

	value, err := service.processLogicProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1",
		"active_materials", row["active_materials"], logicProperty,
		map[string]map[string]any{"active_materials": {"region": "north"}})
	if err != nil || value != json.Number("7") {
		t.Fatalf("processLogicProperty() = %#v, %v", value, err)
	}
}

func TestCypherLogicPropertyResultShapes(t *testing.T) {
	tests := []struct {
		name    string
		result  *interfaces.CypherQueryResult
		want    any
		wantErr string
	}{
		{name: "no row is null", result: cypherResult("v"), want: nil},
		{name: "one scalar row", result: cypherResult("v", "ok"), want: "ok"},
		{name: "a null value", result: cypherResult("v", nil), want: nil},
		{name: "more than one row", result: cypherResult("v", 1, 2), wantErr: "returned 2 rows"},
		{name: "two columns", result: &interfaces.CypherQueryResult{
			Columns: []interfaces.CypherColumn{{Name: "a"}, {Name: "b"}}, Entries: []map[string]any{{"a": 1, "b": 2}}},
			wantErr: "one column"},
		{name: "a map is not a scalar", result: cypherResult("v", map[string]any{"id": 1}), wantErr: "object or a list"},
		{name: "a list is not a scalar", result: cypherResult("v", []any{1}), wantErr: "object or a list"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			models := omock.NewMockOntologyManagerAccess(ctrl)
			models.EXPECT().RunCypher(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.result, nil)
			service := &objectTypeService{omAccess: models}
			ctx := i18n.WithLanguage(context.Background(), i18n.AmericanEnglish)

			value, err := service.handleCypherProperty(ctx, "kn-1", interfaces.MAIN_BRANCH, "p",
				interfaces.CypherProperty{Parameters: map[string]any{}}, cypherLogicProperty("MATCH (n:x) RETURN n.v"), nil)
			if tc.wantErr != "" {
				var httpErr *httperrors.HTTPError
				if !errors.As(err, &httpErr) || !strings.Contains(fmt.Sprint(httpErr.ErrorDetails), tc.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || value != tc.want {
				t.Fatalf("value = %#v, %v; want %#v", value, err, tc.want)
			}
		})
	}
}

// Cypher takes no null: an instance that lacks the value of a parameter has no result, and the
// statement is not run.
func TestCypherLogicPropertyWithANullParameterIsNull(t *testing.T) {
	ctrl := gomock.NewController(t)
	service := &objectTypeService{omAccess: omock.NewMockOntologyManagerAccess(ctrl)}

	value, err := service.handleCypherProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "p",
		interfaces.CypherProperty{Parameters: map[string]any{"id": nil}}, cypherLogicProperty("MATCH (n:x) RETURN n.v"), nil)
	if err != nil || value != nil {
		t.Fatalf("value = %#v, %v", value, err)
	}
}

func TestCypherLogicPropertyInputParameters(t *testing.T) {
	logicProperty := cypherLogicProperty("MATCH (n:x {k: $region}) RETURN count(n)",
		interfaces.Parameter{Name: "region", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT, Default: "all"})
	property := interfaces.CypherProperty{Parameters: map[string]any{}, Inputs: logicProperty.Parameters}

	t.Run("the default stands in for a missing input", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		models := omock.NewMockOntologyManagerAccess(ctrl)
		models.EXPECT().RunCypher(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ string, query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
				if query.Parameters["region"] != "all" {
					t.Errorf("parameters = %#v", query.Parameters)
				}
				return cypherResult("v", 1), nil
			})
		service := &objectTypeService{omAccess: models}
		if _, err := service.handleCypherProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "p", property, logicProperty, nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a missing input without a default is refused", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := &objectTypeService{omAccess: omock.NewMockOntologyManagerAccess(ctrl)}
		required := interfaces.CypherProperty{Parameters: map[string]any{}, Inputs: []interfaces.Parameter{
			{Name: "region", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT}}}
		_, err := service.handleCypherProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "p", required, logicProperty, nil)
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest {
			t.Fatalf("error = %v", err)
		}
	})
}

// A statement that bkn-backend refuses keeps the status of the refusal, so a viewer without the
// permission gets a 403 and not a server error.
func TestCypherLogicPropertyKeepsTheStatusOfARefusal(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	models.EXPECT().RunCypher(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden))
	service := &objectTypeService{omAccess: models}

	_, err := service.handleCypherProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "p",
		interfaces.CypherProperty{Parameters: map[string]any{}}, cypherLogicProperty("MATCH (n:x) RETURN n.v"), nil)
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusForbidden {
		t.Fatalf("error = %v", err)
	}
}

// A stored tool-backed logic property is retired: it has no value and does not break the read.
func TestRetiredToolLogicPropertyHasNoValue(t *testing.T) {
	service := &objectTypeService{}
	row := map[string]any{}
	retired := &interfaces.LogicProperty{Name: "legacy", Type: "tool",
		DataSource: &interfaces.ResourceInfo{Type: "tool", BoxID: "box", ToolID: "tool"}}
	if err := service.addLogicProperties(context.Background(), row, []*interfaces.LogicProperty{retired}); err != nil {
		t.Fatal(err)
	}
	if _, built := row["legacy"]; built {
		t.Fatalf("a retired tool property was built: %#v", row)
	}
	value, err := service.processLogicProperty(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1", "legacy", nil, retired, nil)
	if err != nil || value != nil {
		t.Fatalf("value = %#v, %v", value, err)
	}
}

func Test_objectTypeService_GetObjectsByObjectTypeID(t *testing.T) {
	Convey("Test objectTypeService GetObjectsByObjectTypeID", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		omAccess := omock.NewMockOntologyManagerAccess(mockCtrl)
		osa := omock.NewMockOpenSearchAccess(mockCtrl)
		mfa := omock.NewMockModelFactoryAccess(mockCtrl)

		logics.OMA = omAccess
		logics.OSA = osa
		logics.MFA = mfa

		service := &objectTypeService{
			appSetting:     appSetting,
			omAccess:       omAccess,
			mfa:            mfa,
			proxy:          &objectTypeProxyResolverStub{},
			propertyAccess: fullPropertyAccessStub{},
			rowFilters:     trueRowFilterStub{},
		}

		ctx := context.Background()
		knID := "kn1"
		branch := "main"
		objectTypeID := "ot1"

		Convey("失败 - 对象类不存在", func() {
			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(interfaces.ObjectType{}, false, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusNotFound)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 获取对象类错误", func() {
			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(interfaces.ObjectType{}, false, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, oerrors.OntologyQuery_InternalError))

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 无效的排序字段", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{Name: "prop1"},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Sort: []*interfaces.SortParams{
						{Field: "invalid_field"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 无效的属性", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{Name: "prop1"},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				Properties:   []string{"invalid_prop"},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("成功 - resource 数据源且 IndexAvailable 时仍走 vega 而非索引", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DisplayKey:  "prop1",
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
					Index:          "should_not_query",
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit:     10,
					NeedTotal: false,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "v1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
		})

		Convey("成功 - resource 数据源 Sort 从属性名映射为资源列字段", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DisplayKey:  "prop1",
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
					Index:          "should_not_query",
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit:     10,
					NeedTotal: false,
					Sort: []*interfaces.SortParams{
						{Field: "prop1", Direction: interfaces.ASC_DIRECTION},
					},
				},
			}

			stub := &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "v1"},
					},
				},
			}
			service.vba = stub

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(stub.lastParams, ShouldNotBeNil)
			So(len(stub.lastParams.Sort), ShouldEqual, 1)
			So(stub.lastParams.Sort[0].Field, ShouldEqual, "field1")
			So(stub.lastParams.Sort[0].Direction, ShouldEqual, interfaces.ASC_DIRECTION)
			So(len(result.Datas), ShouldEqual, 1)
		})

		Convey("成功 - resource 数据源查询（原视图路径）", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
		})

		Convey("失败 - 重写条件失败", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				ActualCondition: &cond.CondCfg{
					Name:      "invalid_field",
					Operation: "==",
					Value:     "value1",
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 唯一标识缺少主键字段", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{Name: "prop1"},
					},
					PrimaryKeys: []string{"id", "name"},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				ObjectQueryInfo: &interfaces.ObjectQueryInfo{
					InstanceIdentity: []map[string]any{
						{"id": "123"}, // Missing name.
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 属性查询的属性不存在", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{Name: "prop1"},
					},
					PrimaryKeys: []string{"id"},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				ObjectQueryInfo: &interfaces.ObjectQueryInfo{
					InstanceIdentity: []map[string]any{
						{"id": "123"},
					},
					Properties: []string{"invalid_prop"},
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("成功 - IgnoreLocalIndex=true 时走 resource 数据源", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
				Status: &interfaces.ObjectTypeStatus{
					IndexAvailable: true,
					Index:          "index1",
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IgnoreLocalIndex: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
		})

		Convey("失败 - 视图数据源为空", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource:  nil, // Data source is empty.
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("失败 - 视图数据源ID为空", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						ID: "", // IDempty.
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)
			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(result.Datas, ShouldBeNil)
		})

		Convey("成功 - IncludeTypeInfo=true", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IncludeTypeInfo: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(result.ObjectType, ShouldNotBeNil)
			So(result.ObjectType.OTID, ShouldEqual, objectTypeID)
		})

		Convey("成功 - 包含LOGIC_PARAMS_VALUE_FROM_CONST的逻辑属性", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							DataSource: &interfaces.ResourceInfo{
								ID: "metric1",
							},
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_CONST,
									Value:     "const_value",
								},
							},
						},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IncludeLogicParams: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
			So(result.Datas[0]["logic_prop1"], ShouldNotBeNil)
		})

		Convey("成功 - 包含LOGIC_PARAMS_VALUE_FROM_INPUT的逻辑属性", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							DataSource: &interfaces.ResourceInfo{
								ID: "metric1",
							},
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT,
								},
							},
						},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IncludeLogicParams: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
			So(result.Datas[0]["logic_prop1"], ShouldNotBeNil)
		})

		Convey("成功 - 包含工具逻辑属性", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:ot1 {id: $param1}) RETURN count(n)",
							},
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_PROP,
									Value:     "prop1",
								},
							},
						},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IncludeLogicParams: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
			So(result.Datas[0]["logic_prop1"], ShouldNotBeNil)
		})

		Convey("成功 - 不支持的逻辑属性类型", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: objectTypeID,
					DataProperties: []cond.DataProperty{
						{
							Name: "prop1",
							MappedField: cond.Field{
								Name: "field1",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: "unsupported_type",
							DataSource: &interfaces.ResourceInfo{
								ID: "resource1",
							},
						},
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				CommonQueryParameters: interfaces.CommonQueryParameters{
					IncludeLogicParams: true,
				},
				PageQuery: interfaces.PageQuery{
					Limit: 10,
				},
			}

			service.vba = &vegaStubForOTQuery{
				resp: &interfaces.DatasetQueryResponse{
					TotalCount: new(int64(1)),
					Entries: []map[string]any{
						{"field1": "value1", "id": "123", "prop1": "value1"},
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			result, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
			// Unsupported logical property types are not added to the result.
		})

		Convey("vega 返回 4xx 时保留状态码但不泄漏底层详情", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:        objectTypeID,
					PrimaryKeys: []string{"id"},
					DataProperties: []cond.DataProperty{
						{Name: "prop1", MappedField: cond.Field{Name: "field1"}},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery:    interfaces.PageQuery{Limit: 10},
			}

			details := "operation match is not supported by the sql query channel; " +
				"full-text operations need a local index on the resource"
			service.vba = &vegaStubForOTQuery{
				err: interfaces.NewVegaDownstreamError(http.StatusBadRequest,
					`{"error_code":"VegaBackend.Query.InvalidParameter","description":"查询参数错误",`+
						`"error_details":"`+details+`"}`),
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			_, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)

			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			// Reporting parameter issues as 500 makes callers check service health, while the real fix is changing the query or building the index.
			So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
			So(httpErr.ErrorDetails, ShouldEqual, details)
		})

		for _, tc := range []struct {
			name             string
			field            string
			ambiguous        bool
			expectedProperty string
		}{
			{name: "keyword limits name the caller property", field: "field1", expectedProperty: "prop1"},
			{name: "keyword limits omit ambiguous property names", field: "field1", ambiguous: true},
			{name: "keyword limits omit unknown property names", field: "unknown_field"},
		} {
			Convey(tc.name, func() {
				objectType := interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID:        objectTypeID,
						PrimaryKeys: []string{"id"},
						DataProperties: []cond.DataProperty{
							{Name: "prop1", MappedField: cond.Field{Name: "field1"}},
						},
						DataSource: &interfaces.ResourceInfo{
							Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
							ID:   "res1",
						},
					},
				}

				if tc.ambiguous {
					objectType.DataProperties = append(objectType.DataProperties, cond.DataProperty{Name: "prop2", MappedField: cond.Field{Name: "field1"}})
				}
				query := &interfaces.ObjectQueryBaseOnObjectType{
					KNID:         knID,
					Branch:       branch,
					ObjectTypeID: objectTypeID,
					PageQuery:    interfaces.PageQuery{Limit: 10},
				}

				downstream := interfaces.NewVegaDownstreamError(http.StatusBadRequest,
					fmt.Sprintf(`{"error_code":"VegaBackend.Resource.QueryValueExceedsKeywordLimit","error_details":"private diagnostic","metadata":{"field":%q,"limit":256,"private":"secret"}}`, tc.field))
				service.vba = &vegaStubForOTQuery{err: downstream}

				omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

				_, err := service.GetObjectsByObjectTypeID(ctx, query)
				So(err, ShouldNotBeNil)

				httpErr, ok := err.(*httperrors.HTTPError)
				So(ok, ShouldBeTrue)
				So(httpErr.HTTPCode, ShouldEqual, http.StatusBadRequest)
				if tc.expectedProperty != "" {
					So(httpErr.ErrorDetails, ShouldContainSubstring, tc.expectedProperty)
					So(httpErr.ErrorDetails, ShouldContainSubstring, "256 UTF-16")
					So(httpErr.Metadata["field"], ShouldEqual, tc.expectedProperty)
					So(len(httpErr.Metadata), ShouldEqual, 2)
				} else {
					_, hasField := httpErr.Metadata["field"]
					So(hasField, ShouldBeFalse)
					So(len(httpErr.Metadata), ShouldEqual, 1)
				}
				So(httpErr.ErrorDetails, ShouldNotContainSubstring, tc.field)
				So(downstream.Metadata["field"], ShouldEqual, tc.field)
				So(httpErr.ErrorDetails, ShouldNotContainSubstring, "private")
				So(httpErr.Metadata["limit"], ShouldEqual, float64(256))
			})

		}

		Convey("vega 返回 5xx 时仍认定为依赖故障", func() {
			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID:        objectTypeID,
					PrimaryKeys: []string{"id"},
					DataProperties: []cond.DataProperty{
						{Name: "prop1", MappedField: cond.Field{Name: "field1"}},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			query := &interfaces.ObjectQueryBaseOnObjectType{
				KNID:         knID,
				Branch:       branch,
				ObjectTypeID: objectTypeID,
				PageQuery:    interfaces.PageQuery{Limit: 10},
			}

			service.vba = &vegaStubForOTQuery{
				err: interfaces.NewVegaDownstreamError(http.StatusInternalServerError,
					`{"error_code":"VegaBackend.Resource.InternalError","description":"数据资源内部错误"}`),
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)

			_, err := service.GetObjectsByObjectTypeID(ctx, query)
			So(err, ShouldNotBeNil)

			httpErr, ok := err.(*httperrors.HTTPError)
			So(ok, ShouldBeTrue)
			So(httpErr.HTTPCode, ShouldEqual, http.StatusInternalServerError)
		})
	})
}

func Test_objectTypeService_GetObjectPropertyValue(t *testing.T) {
	Convey("Test objectTypeService GetObjectPropertyValue", t, func() {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		appSetting := &common.AppSetting{}
		omAccess := omock.NewMockOntologyManagerAccess(mockCtrl)
		osa := omock.NewMockOpenSearchAccess(mockCtrl)
		vba := omock.NewMockVegaBackendAccess(mockCtrl)
		mqs := omock.NewMockObjectMetricQueryServiceV1(mockCtrl)
		logics.SetObjectMetricQueryService(mqs)
		t.Cleanup(func() { logics.SetObjectMetricQueryService(nil) })
		mfa := omock.NewMockModelFactoryAccess(mockCtrl)

		logics.OMA = omAccess
		logics.OSA = osa
		logics.VBA = vba
		logics.MFA = mfa

		service := &objectTypeService{
			appSetting:     appSetting,
			omAccess:       omAccess,
			vba:            vba,
			mfa:            mfa,
			proxy:          &objectTypeProxyResolverStub{},
			propertyAccess: fullPropertyAccessStub{},
			rowFilters:     trueRowFilterStub{},
		}

		ctx := context.Background()

		Convey("成功 - 获取对象属性值", func() {
			query := &interfaces.ObjectPropertyValueQuery{
				KNID:         "kn1",
				Branch:       "main",
				ObjectTypeID: "ot1",
				InstanceIdentities: []map[string]any{
					{"id": "123"},
				},
				Properties: []string{"prop1"},
			}

			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot1",
					DataProperties: []cond.DataProperty{
						{Name: "id", MappedField: cond.Field{Name: "id"}},
						{Name: "prop1", MappedField: cond.Field{Name: "prop1"}},
					},
					PrimaryKeys: []string{"id"},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			// GetObjectPropertyValue internally calls GetObjectsByObjectTypeID.
			// GetObjectsByObjectTypeID needs these dependencies.
			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)
			vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
				Entries:  []map[string]any{{"id": "123", "prop1": "value1"}},
				IsSorted: true,
			}, nil)

			result, err := service.GetObjectPropertyValue(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
			So(result.Datas[0]["prop1"], ShouldEqual, "value1")
			So(result.Datas[0]["id"], ShouldEqual, "123")
			So(result.IsSorted, ShouldBeTrue)
		})

		Convey("失败 - 获取对象错误", func() {
			query := &interfaces.ObjectPropertyValueQuery{
				KNID:         "kn1",
				Branch:       "main",
				ObjectTypeID: "ot1",
				InstanceIdentities: []map[string]any{
					{"id": "123"},
				},
				Properties: []string{"prop1"},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(interfaces.ObjectType{}, false, nil)

			result, err := service.GetObjectPropertyValue(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Datas), ShouldEqual, 0)
		})

		Convey("成功 - 包含工具类型逻辑属性", func() {
			query := &interfaces.ObjectPropertyValueQuery{
				KNID:         "kn1",
				Branch:       "main",
				ObjectTypeID: "ot1",
				InstanceIdentities: []map[string]any{
					{"id": "123"},
				},
				Properties: []string{"logic_prop1"},
				DynamicParams: map[string]map[string]any{
					"logic_prop1": {
						"param1": "value1",
					},
				},
			}

			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot1",
					DataProperties: []cond.DataProperty{
						{Name: "id", MappedField: cond.Field{Name: "id"}},
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT,
									Source:    interfaces.PARAMETER_BODY,
								},
							},
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:ot1 {id: $param1}) RETURN count(n)",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)
			vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
				Entries: []map[string]any{{"id": "123"}},
			}, nil)
			omAccess.EXPECT().RunCypher(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(cypherResult("v", "success"), nil)

			result, err := service.GetObjectPropertyValue(ctx, query)
			So(err, ShouldBeNil)
			So(len(result.Datas), ShouldEqual, 1)
		})

		Convey("失败 - 工具执行失败", func() {
			query := &interfaces.ObjectPropertyValueQuery{
				KNID:         "kn1",
				Branch:       "main",
				ObjectTypeID: "ot1",
				InstanceIdentities: []map[string]any{
					{"id": "123"},
				},
				Properties: []string{"logic_prop1"},
				DynamicParams: map[string]map[string]any{
					"logic_prop1": {
						"param1": "value1",
					},
				},
			}

			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot1",
					DataProperties: []cond.DataProperty{
						{Name: "id", MappedField: cond.Field{Name: "id"}},
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT,
									Source:    interfaces.PARAMETER_BODY,
								},
							},
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:ot1 {id: $param1}) RETURN count(n)",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)
			vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
				Entries: []map[string]any{{"id": "123"}},
			}, nil)
			omAccess.EXPECT().RunCypher(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("cypher failed"))

			result, err := service.GetObjectPropertyValue(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Datas), ShouldEqual, 0)
		})

		Convey("失败 - 工具缺少动态参数", func() {
			query := &interfaces.ObjectPropertyValueQuery{
				KNID:         "kn1",
				Branch:       "main",
				ObjectTypeID: "ot1",
				InstanceIdentities: []map[string]any{
					{"id": "123"},
				},
				Properties:    []string{"logic_prop1"},
				DynamicParams: map[string]map[string]any{}, // Missing dynamic parameters.
			}

			objectType := interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot1",
					DataProperties: []cond.DataProperty{
						{Name: "id", MappedField: cond.Field{Name: "id"}},
					},
					PrimaryKeys: []string{"id"},
					LogicProperties: []*interfaces.LogicProperty{
						{
							Name: "logic_prop1",
							Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
							Parameters: []interfaces.Parameter{
								{
									Name:      "param1",
									ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT,
									Source:    interfaces.PARAMETER_BODY,
								},
							},
							DataSource: &interfaces.ResourceInfo{
								Type:      interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
								Statement: "MATCH (n:ot1 {id: $param1}) RETURN count(n)",
							},
						},
					},
					DataSource: &interfaces.ResourceInfo{
						Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
						ID:   "res1",
					},
				},
			}

			omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(objectType, true, nil)
			vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
				Entries: []map[string]any{{"id": "123"}},
			}, nil)

			result, err := service.GetObjectPropertyValue(ctx, query)
			So(err, ShouldNotBeNil)
			So(len(result.Datas), ShouldEqual, 0)
		})
	})
}

func TestObjectTypeProxyFailureStopsVegaRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	vega := omock.NewMockVegaBackendAccess(ctrl)
	proxyErr := errors.New("proxy unavailable")
	service := &objectTypeService{
		omAccess:       models,
		vba:            vega,
		proxy:          &objectTypeProxyResolverStub{err: proxyErr},
		propertyAccess: fullPropertyAccessStub{},
		rowFilters:     trueRowFilterStub{},
	}
	models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
		interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
			OTID:           "ot-1",
			DataProperties: []cond.DataProperty{{Name: "id", MappedField: cond.Field{Name: "id"}}},
			DataSource: &interfaces.ResourceInfo{
				Type: interfaces.DATA_SOURCE_TYPE_RESOURCE,
				ID:   "resource-1",
			},
		}}, true, nil)

	_, err := service.GetObjectsByObjectTypeID(context.Background(), &interfaces.ObjectQueryBaseOnObjectType{
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH, ObjectTypeID: "ot-1",
	})
	if !errors.Is(err, proxyErr) {
		t.Fatalf("GetObjectsByObjectTypeID() error = %v, want proxy failure", err)
	}
}

// vegaStubForOTQuery implements interfaces.VegaBackendAccess for tests.
type vegaStubForOTQuery struct {
	interfaces.VegaBackendAccess
	resp          *interfaces.DatasetQueryResponse
	responses     []*interfaces.DatasetQueryResponse
	err           error
	errors        []error
	lastParams    *interfaces.ResourceDataQueryParams
	paramsHistory []*interfaces.ResourceDataQueryParams
}

func (v *vegaStubForOTQuery) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	v.lastParams = params
	v.paramsHistory = append(v.paramsHistory, params)
	if len(v.errors) > 0 {
		err := v.errors[0]
		v.errors = v.errors[1:]
		return nil, err
	}
	if v.err != nil {
		return nil, v.err
	}
	if len(v.responses) > 0 {
		response := v.responses[0]
		v.responses = v.responses[1:]
		return response, nil
	}
	return v.resp, nil
}

func (v *vegaStubForOTQuery) GetResourceSchema(context.Context, string) (*interfaces.ResourceSchemaResponse, error) {
	return &interfaces.ResourceSchemaResponse{SchemaDefinition: []map[string]any{}}, nil
}

// A Vega 404 on the object type's data resource has its own code, carrying the ids, so a caller
// can tell a dangling data source from a refusal. Every other 4xx keeps its pass-through code.
func TestObjectTypeSchemaNamesAMissingDataResource(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantCode string
	}{
		{"resource gone", http.StatusNotFound, oerrors.OntologyQuery_ObjectType_DataSourceNotFound},
		{"forbidden", http.StatusForbidden, oerrors.OntologyQuery_Proxy_PermissionDenied},
		{"unauthorized", http.StatusUnauthorized, downstreamErrorCode(http.StatusUnauthorized)},
		{"bad request", http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			models := omock.NewMockOntologyManagerAccess(ctrl)
			vega := omock.NewMockVegaBackendAccess(ctrl)
			service := &objectTypeService{omAccess: models, vba: vega, proxy: &objectTypeProxyResolverStub{},
				propertyAccess: fullPropertyAccessStub{}, rowFilters: trueRowFilterStub{}}
			models.EXPECT().GetObjectType(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, "ot-1").Return(
				interfaces.ObjectType{
					ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
						OTID: "ot-1", DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
						DataProperties: []cond.DataProperty{{Name: "id", Type: "string", MappedField: cond.Field{Name: "id"}}},
					},
					KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
				}, true, nil)
			vega.EXPECT().GetResourceSchema(gomock.Any(), "resource-1").Return(nil, interfaces.NewVegaDownstreamError(c.status, ""))

			_, err := service.GetObjectTypeSchema(context.Background(), "kn-1", interfaces.MAIN_BRANCH, "ot-1")
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != c.status || httpErr.ErrorCode != c.wantCode {
				t.Fatalf("error = %v, want %d %s", err, c.status, c.wantCode)
			}
			if c.status != http.StatusNotFound {
				return
			}
			details, _ := httpErr.ErrorDetails.(string)
			if !strings.Contains(details, "resource-1") || !strings.Contains(details, "ot-1") ||
				httpErr.Metadata["resource_id"] != "resource-1" || httpErr.Metadata["object_type_id"] != "ot-1" {
				t.Fatalf("error carries details %q, metadata %v; want the object type and resource ids", details, httpErr.Metadata)
			}
		})
	}
}
