// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knowledge_network

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// apiRules are the refusals of a resource, as vega-backend makes them.
type apiRules struct {
	category     string
	unfilterable []string
	// direct binds filter fields to request parameters: equality and AND only.
	direct bool
}

const directRefusal = "direct API binding only supports constant equality, single-value IN, and AND"

func (r apiRules) refuse(condition *cond.CondCfg) string {
	refusal := ""
	if r.direct && condition != nil && condition.Operation == cond.OperationOr {
		return directRefusal
	}
	walkLeaves(condition, func(leaf *cond.CondCfg) {
		values, _ := leaf.Value.([]any)
		switch {
		case refusal != "":
		case slices.Contains(r.unfilterable, leaf.Name):
			refusal = fmt.Sprintf("API field %q is not filterable", leaf.Name)
		case r.category == "api" && len(values) > 10:
			refusal = "API collection filter requires one to 10 values"
		case r.direct && len(values) > 1:
			refusal = directRefusal
		}
	})
	return refusal
}

func (r apiRules) schema(fields ...string) *interfaces.ResourceSchemaResponse {
	response := &interfaces.ResourceSchemaResponse{Category: r.category}
	for _, field := range fields {
		response.SchemaDefinition = append(response.SchemaDefinition,
			map[string]any{"name": field, "filterable": !slices.Contains(r.unfilterable, field)})
	}
	return response
}

// ruledObjects serves object reads over rows under rules.
type ruledObjects struct {
	*customerObjects
	rules apiRules
	rows  []map[string]any
	reads []*cond.CondCfg
	scans int
}

func (o *ruledObjects) read(query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
	if refusal := o.rules.refuse(query.ActualCondition); refusal != "" {
		return interfaces.Objects{}, httperrors.NewHTTPError(context.Background(), http.StatusBadRequest,
			oerrors.OntologyQuery_ObjectType_InvalidParameter).WithErrorDetails(refusal)
	}
	objects := interfaces.Objects{ObjectType: &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: query.ObjectTypeID, PrimaryKeys: []string{"id"}}}}
	for _, row := range o.rows {
		if query.ActualCondition == nil || keyMatcher(query.ActualCondition)(row) {
			objects.Datas = append(objects.Datas, row)
		}
	}
	return objects, nil
}

func (o *ruledObjects) GetObjectsByObjectTypeID(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType) (interfaces.Objects, error) {
	o.reads = append(o.reads, query.ActualCondition)
	objects, err := o.read(query)
	if query.Limit > 0 && len(objects.Datas) > query.Limit {
		objects.Datas = objects.Datas[:query.Limit]
	}
	return objects, err
}

func (o *ruledObjects) ScanObjectsByObjectTypeID(_ context.Context, query *interfaces.ObjectQueryBaseOnObjectType, maxObjects int) (interfaces.Objects, error) {
	o.scans++
	objects, err := o.read(query)
	objects.Datas = objects.Datas[:min(len(objects.Datas), maxObjects+1)]
	return objects, err
}

func orders(customerIDs ...any) []interfaces.LevelObject {
	objects := make([]interfaces.LevelObject, len(customerIDs))
	for i, id := range customerIDs {
		objects[i] = interfaces.LevelObject{ObjectID: fmt.Sprintf("order-%d", i), ObjectData: map[string]any{"customer_ref": id}}
	}
	return objects
}

func customerRows(count int) []map[string]any {
	rows := make([]map[string]any, count)
	for i := range rows {
		id := fmt.Sprintf("C%02d", i+1)
		rows[i] = map[string]any{"id": id, "customer_id": id, "city": fmt.Sprintf("city-%d", i%2),
			interfaces.SYSTEM_PROPERTY_INSTANCE_ID: "customer-" + id}
	}
	return rows
}

func newDirectFixture(t *testing.T, rules apiRules, rows []map[string]any) (*knowledgeNetworkService, *ruledObjects, *interfaces.TypeEdge) {
	t.Helper()
	ctrl := gomock.NewController(t)
	models := omock.NewMockOntologyManagerAccess(ctrl)
	// Properties and columns are named apart: refusals are judged by column.
	models.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), "customer").AnyTimes().Return(interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "customer",
			DataSource: resourceBacking("customers"),
			DataProperties: []cond.DataProperty{
				{Name: "customer_id", MappedField: cond.Field{Name: "col_customer_id"}},
				{Name: "city", MappedField: cond.Field{Name: "col_city"}},
			}}}, true, nil)
	columns := apiRules{category: rules.category, direct: rules.direct}
	for _, field := range rules.unfilterable {
		columns.unfilterable = append(columns.unfilterable, "col_"+field)
	}
	vega := omock.NewMockVegaBackendAccess(ctrl)
	vega.EXPECT().GetResourceSchema(gomock.Any(), "customers").AnyTimes().DoAndReturn(
		func(ctx context.Context, _ string) (*interfaces.ResourceSchemaResponse, error) {
			return columns.schema("col_customer_id", "col_city"), nil
		})
	objects := &ruledObjects{customerObjects: &customerObjects{}, rules: rules, rows: rows}
	service := &knowledgeNetworkService{appSetting: &common.AppSetting{}, omAccess: models, vba: vega,
		proxy: &knowledgeNetworkProxyResolverStub{}, ots: objects}
	return service, objects, &interfaces.TypeEdge{RelationTypeId: "places", Direction: interfaces.DIRECTION_FORWARD,
		RelationType: interfaces.RelationType{RTID: "places", SourceObjectTypeID: "order", TargetObjectTypeID: "customer",
			MappingRules: []interfaces.Mapping{{SourceProp: interfaces.SimpleProperty{Name: "customer_ref"},
				TargetProp: interfaces.SimpleProperty{Name: "customer_id"}}}}}
}

func pairs(result map[string]interfaces.Objects) []string {
	found := []string{}
	for id, objects := range result {
		for _, object := range objects.Datas {
			found = append(found, fmt.Sprintf("%s>%v", id, object["customer_id"]))
		}
	}
	slices.Sort(found)
	return found
}

// Regression for #3764: a key the target resource cannot filter on is matched
// here, over every object of the target, before the limit applies.
func TestNextObjectsMatchUnfilterableKeys(t *testing.T) {
	service, objects, edge := newDirectFixture(t, apiRules{category: "api", unfilterable: []string{"customer_id"}}, customerRows(30))
	step := &stepTargetFilter{}
	target := interfaces.ObjectTypeWithKeyField{OTID: "customer", PageQuery: interfaces.PageQuery{Limit: 3}}

	result, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders("C29", "C29", nil, "none", "C02"), edge, target, step)
	if err != nil {
		t.Fatal(err)
	}
	if got := pairs(result); !slices.Equal(got, []string{"order-0>C29", "order-1>C29", "order-4>C02"}) {
		t.Fatalf("pairs = %v", got)
	}
	// The step's later batches reuse the read.
	result, err = service.getNextObjectsInStep(t.Context(), pathQuery(), orders("C30"), edge, target, step)
	if err != nil || !slices.Equal(pairs(result), []string{"order-0>C30"}) {
		t.Fatalf("second batch = %v, %v", pairs(result), err)
	}
	if objects.scans != 1 || len(objects.reads) != 1 {
		t.Fatalf("scans=%d refused reads=%d", objects.scans, len(objects.reads))
	}
}

func TestNextObjectsKeepPathConditionAndLimitWhenMatchingKeys(t *testing.T) {
	service, _, edge := newDirectFixture(t, apiRules{category: "api", unfilterable: []string{"customer_id"}}, customerRows(30))
	target := interfaces.ObjectTypeWithKeyField{OTID: "customer", PageQuery: interfaces.PageQuery{Limit: 1},
		ActualCondition: &cond.CondCfg{Name: "city", Operation: "==", Value: "city-1"}}
	result, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders("C01", "C02", "C04"), edge, target, nil)
	if err != nil || !slices.Equal(pairs(result), []string{"order-1>C02"}) {
		t.Fatalf("pairs = %v, %v", pairs(result), err)
	}
}

// A condition the caller wrote on a field that cannot be filtered on is still
// refused, naming the field, whether or not the key itself can be.
func TestNextObjectsStillRefuseCallerConditions(t *testing.T) {
	for _, unfilterable := range [][]string{{"city"}, {"customer_id", "city"}, {"customer_id"}} {
		service, _, edge := newDirectFixture(t, apiRules{category: "api", unfilterable: unfilterable}, customerRows(3))
		field := unfilterable[len(unfilterable)-1]
		target := interfaces.ObjectTypeWithKeyField{OTID: "customer",
			ActualCondition: &cond.CondCfg{Name: field, Operation: "==", Value: "x"}}
		_, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders("C01"), edge, target, nil)
		if err == nil || !strings.Contains(strings.ReplaceAll(err.Error(), `\`, ""), fmt.Sprintf("%q is not filterable", field)) {
			t.Fatalf("unfilterable %v: err = %v", unfilterable, err)
		}
	}
}

func TestNextObjectsFailWhenTooManyToMatch(t *testing.T) {
	previous := maxKeyScanObjects
	maxKeyScanObjects = 5
	t.Cleanup(func() { maxKeyScanObjects = previous })
	service, _, edge := newDirectFixture(t, apiRules{category: "api", unfilterable: []string{"customer_id"}}, customerRows(6))
	_, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders("C01"), edge,
		interfaces.ObjectTypeWithKeyField{OTID: "customer"}, nil)
	if err == nil || !strings.Contains(err.Error(), "more than 5 objects") {
		t.Fatalf("err = %v", err)
	}
}

// An HTTP API resource takes ten values in one IN; a batch carries up to fifty.
func TestNextObjectsSplitLongKeyLists(t *testing.T) {
	keys := []any{}
	want := []string{}
	for i := range 25 {
		id := fmt.Sprintf("C%02d", i%12+1)
		keys = append(keys, id)
		want = append(want, fmt.Sprintf("order-%d>%s", i, id))
	}
	slices.Sort(want)
	service, objects, edge := newDirectFixture(t, apiRules{category: "api"}, customerRows(30))
	result, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders(keys...), edge,
		interfaces.ObjectTypeWithKeyField{OTID: "customer"}, nil)
	if err != nil || !slices.Equal(pairs(result), want) {
		t.Fatalf("pairs = %v, %v", pairs(result), err)
	}
	// One refused read, then twelve distinct keys in two parts.
	if len(objects.reads) != 3 || objects.scans != 0 {
		t.Fatalf("reads=%d scans=%d", len(objects.reads), objects.scans)
	}
}

// An HTTP API that binds its filter fields directly takes one key per request.
func TestNextObjectsReadOneKeyAtATime(t *testing.T) {
	for _, tc := range []struct{ keys, reads int }{
		{1, 1},       // accepted as it is
		{3, 1 + 3},   // the refused list, then each key
		{12, 2 + 12}, // the refused list, its refused first part, then each key
	} {
		service, objects, edge := newDirectFixture(t, apiRules{category: "api", direct: true}, customerRows(30))
		step := &stepTargetFilter{}
		keys, want := []any{"C01"}, []string{"order-0>C01"} // a repeated key is read once
		for i := range tc.keys {
			id := fmt.Sprintf("C%02d", i+1)
			keys = append(keys, id)
			want = append(want, fmt.Sprintf("order-%d>%s", i+1, id))
		}
		if tc.keys == 1 {
			keys, want = keys[:1], want[:1]
		}
		slices.Sort(want)
		target := interfaces.ObjectTypeWithKeyField{OTID: "customer"}
		result, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders(keys...), edge, target, step)
		if err != nil || !slices.Equal(pairs(result), want) {
			t.Fatalf("%d keys: pairs = %v, %v", tc.keys, pairs(result), err)
		}
		if len(objects.reads) != tc.reads || objects.scans != 0 {
			t.Fatalf("%d keys: reads=%d scans=%d", tc.keys, len(objects.reads), objects.scans)
		}
	}
}

func TestSplitKeysOneCompositeKeyEach(t *testing.T) {
	key := func(id, city string) *cond.CondCfg {
		return groupConditions(cond.OperationAnd, []*cond.CondCfg{
			{Name: "id", Operation: "==", Value: id}, {Name: "city", Operation: "==", Value: city}})
	}
	conditions := []*cond.CondCfg{key("a", "x"), key("a", "y"), key("a", "x")}
	for i := range cond.MaxSubCondition {
		conditions = append(conditions, key(fmt.Sprint(i), "x"))
	}
	parts := splitKeys(groupConditions(cond.OperationOr, conditions), keySingle)
	if len(parts) != cond.MaxSubCondition+2 {
		t.Fatalf("parts = %d", len(parts))
	}
	for _, part := range parts {
		if part.Operation != cond.OperationAnd || len(part.SubConds) != 2 {
			t.Fatalf("part = %+v", part)
		}
	}
}

// A resource that accepts the key condition is read once, as before.
func TestNextObjectsPushAcceptedKeysOnce(t *testing.T) {
	service, objects, edge := newDirectFixture(t, apiRules{category: "table"}, customerRows(30))
	keys := []any{}
	for i := range 25 {
		keys = append(keys, fmt.Sprintf("C%02d", i+1))
	}
	result, err := service.getNextObjectsInStep(t.Context(), pathQuery(), orders(keys...), edge,
		interfaces.ObjectTypeWithKeyField{OTID: "customer"}, nil)
	if err != nil || len(pairs(result)) != 25 || len(objects.reads) != 1 || objects.scans != 0 {
		t.Fatalf("pairs=%d reads=%d scans=%d err=%v", len(pairs(result)), len(objects.reads), objects.scans, err)
	}
}

// ruledBacking is a backing table that refuses reads by rules.
type ruledBacking struct {
	*backingTableVega
	rules   apiRules
	refused int
}

func (v *ruledBacking) QueryResourceData(ctx context.Context, id string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	var refuse func(filter map[string]any) string
	refuse = func(filter map[string]any) string {
		if subs, ok := filter["sub_conditions"].([]any); ok {
			for _, sub := range subs {
				if refusal := refuse(sub.(map[string]any)); refusal != "" {
					return refusal
				}
			}
			return ""
		}
		name, _ := filter["field"].(string)
		return v.rules.refuse(&cond.CondCfg{Name: name, Value: filter["value"]})
	}
	if refusal := refuse(params.FilterCondition); refusal != "" {
		v.refused++
		return nil, interfaces.NewVegaDownstreamError(http.StatusBadRequest,
			fmt.Sprintf(`{"error_code":"VegaBackend.Query.InvalidParameter","error_details":%q}`, refusal))
	}
	return v.backingTableVega.QueryResourceData(ctx, id, params)
}

func (v *ruledBacking) GetResourceSchema(context.Context, string) (*interfaces.ResourceSchemaResponse, error) {
	return v.rules.schema("campaign_id", "customer_id"), nil
}

func TestIndirectRelationReadsRefusingBackingResource(t *testing.T) {
	var rows []map[string]any
	campaigns := idRange(101, 123)
	for _, campaign := range campaigns {
		rows = append(rows, map[string]any{"campaign_id": campaign, "customer_id": campaign + 100},
			map[string]any{"campaign_id": campaign, "customer_id": 7})
	}
	for _, tc := range []struct {
		name  string
		rules apiRules
	}{
		{"near key unfilterable", apiRules{category: "api", unfilterable: []string{"campaign_id"}}},
		{"far key unfilterable", apiRules{category: "api", unfilterable: []string{"customer_id"}}},
		{"long key list", apiRules{category: "api"}},
		{"one key at a time", apiRules{category: "api", direct: true}},
		{"table", apiRules{category: "table"}},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%t", tc.name, reverse), func(t *testing.T) {
				fixture := newIndirectFixture(rows)
				fixture.vega.batchSize = 10
				backing := &ruledBacking{backingTableVega: fixture.vega, rules: tc.rules}
				fixture.service.vba = backing
				batch, target := campaignObjects(campaigns...), exactCustomer(7)
				fixture.edge.Direction = interfaces.DIRECTION_FORWARD
				if reverse {
					fixture.edge.Direction = interfaces.DIRECTION_BACKWARD
					batch = customerObjectsOf(7)
					target = interfaces.ObjectTypeWithKeyField{OTID: "campaign"}
				}
				result, err := fixture.service.getNextObjectsInStep(t.Context(), pathQuery(), batch, fixture.edge, target, nil)
				if err != nil {
					t.Fatal(err)
				}
				if reverse {
					// The fake object service knows campaigns 101..106 only.
					if got := reachedIDs(result["customer-7"], "campaign_id"); !slices.Equal(got, idRange(101, 106)) {
						t.Fatalf("customer 7 is reached by %v", got)
					}
					return
				}
				for _, campaign := range campaigns {
					if got := reachedIDs(result[fmt.Sprintf("campaign-%d", campaign)], "customer_id"); !slices.Equal(got, []int{7}) {
						t.Fatalf("campaign %d reaches %v", campaign, got)
					}
				}
				want := min(len(tc.rules.unfilterable)+strings.Count(tc.rules.category, "api"), 1)
				if tc.rules.direct {
					want = 2 // the whole key list, then its first part
				}
				if backing.refused != want {
					t.Fatalf("refused reads = %d, want %d", backing.refused, want)
				}
			})
		}
	}
}
