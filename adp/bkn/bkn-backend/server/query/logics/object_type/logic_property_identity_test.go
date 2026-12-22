package object_type

import (
	"context"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

func cypherLogicObjectType() interfaces.ObjectType {
	return interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "ot1",
		DataProperties: []cond.DataProperty{
			{Name: "id", MappedField: cond.Field{Name: "id"}},
			{Name: "region", MappedField: cond.Field{Name: "region"}},
		},
		PrimaryKeys: []string{"id"},
		LogicProperties: []*interfaces.LogicProperty{{
			Name: "logic_prop1", Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER,
			Parameters: []interfaces.Parameter{{
				Name: "id", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_PROP, Value: "id",
			}, {
				Name: "region", ValueFrom: interfaces.LOGIC_PARAMS_VALUE_FROM_PROP, Value: "region",
			}},
			DataSource: &interfaces.ResourceInfo{
				Type: interfaces.LOGIC_PROPERTY_TYPE_CYPHER, Statement: "MATCH (n:ot1 {id: $id}) WHERE n.region = $region RETURN count(n)",
			},
		}},
		DataSource: &interfaces.ResourceInfo{Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: "res1"},
	}}
}

func newCypherLogicService(t *testing.T, access interfaces.PropertyAccessService) (*objectTypeService,
	*omock.MockOntologyManagerAccess, *omock.MockVegaBackendAccess) {
	ctrl := gomock.NewController(t)
	omAccess := omock.NewMockOntologyManagerAccess(ctrl)
	vba := omock.NewMockVegaBackendAccess(ctrl)
	logics.OMA = omAccess
	logics.VBA = vba
	return &objectTypeService{
		appSetting: &common.AppSetting{}, omAccess: omAccess, vba: vba,
		proxy: &objectTypeProxyResolverStub{}, propertyAccess: access, rowFilters: trueRowFilterStub{},
	}, omAccess, vba
}

// A logic property reads its inputs from the instance, so it is allowed only when the caller has full
// knowledge-network access to every property it binds. A caller without that gets what it always got:
// the property is left out of the answer, and the statement is not sent anywhere. The mock has no RunCypher expectation, so a call would fail the test.
func TestCypherLogicPropertyIsLeftOutForCallerWithoutKnowledgeNetworkPermission(t *testing.T) {
	service, omAccess, vba := newCypherLogicService(t, propertyAccessStub{levels: map[string]interfaces.PropertyAccessLevel{
		"id": interfaces.PropertyAccessFull, "region": interfaces.PropertyAccessMasked,
	}})
	omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(cypherLogicObjectType(), true, nil).AnyTimes()
	vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
		Entries: []map[string]any{{"id": "123", "region": "north"}},
	}, nil).AnyTimes()

	result, err := service.GetObjectPropertyValue(context.Background(), &interfaces.ObjectPropertyValueQuery{
		KNID: "kn1", Branch: "main", ObjectTypeID: "ot1",
		InstanceIdentities: []map[string]any{{"id": "123"}}, Properties: []string{"logic_prop1"},
	})
	if err != nil {
		if httpErr, ok := err.(*httperrors.HTTPError); !ok || httpErr.HTTPCode >= http.StatusInternalServerError {
			t.Fatalf("GetObjectPropertyValue() error = %#v", err)
		}
		return
	}
	for _, data := range result.Datas {
		if _, exists := data["logic_prop1"]; exists {
			t.Fatalf("the logic property was returned to a caller without permission: %#v", data)
		}
	}
}

// A caller with knowledge-network permission is evaluated with its own identity on the way to
// bkn-backend. The Cypher route there applies the same knowledge-network checks and, when
// Vega refuses the caller on the resource, reads under the network's managed proxy, so the
// caller needs no permission on the resource itself. Here the resource read of the instance is
// served and the statement reaches bkn-backend carrying the caller.
func TestCypherLogicPropertyReachesBknBackendAsTheCaller(t *testing.T) {
	service, omAccess, vba := newCypherLogicService(t, fullPropertyAccessStub{})
	omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(cypherLogicObjectType(), true, nil)
	vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).Return(&interfaces.DatasetQueryResponse{
		Entries: []map[string]any{{"id": "123", "region": "north"}},
	}, nil)
	omAccess.EXPECT().RunCypher(gomock.Any(), "kn1", "main", gomock.Any()).
		DoAndReturn(func(ctx context.Context, _, _ string, _ *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
			caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
			if caller.ID != "caller-1" {
				t.Errorf("the statement was sent as %q, want the caller", caller.ID)
			}
			return cypherResult("count(n)", 3), nil
		})

	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "caller-1", Type: "user"})
	result, err := service.GetObjectPropertyValue(ctx, &interfaces.ObjectPropertyValueQuery{
		KNID: "kn1", Branch: "main", ObjectTypeID: "ot1",
		InstanceIdentities: []map[string]any{{"id": "123"}}, Properties: []string{"logic_prop1"},
	})
	if err != nil || len(result.Datas) != 1 || result.Datas[0]["logic_prop1"] != 3 {
		t.Fatalf("GetObjectPropertyValue() = %#v, %v", result.Datas, err)
	}
}

// The objects behind a logic-property query are read the way the caller asked: an MCP query on a
// network that skips the index reads them from the data source, like an instance query does.
func TestObjectPropertyValueReadsObjectsAsAsked(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		service, omAccess, vba := newCypherLogicService(t, fullPropertyAccessStub{})
		omAccess.EXPECT().GetObjectType(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(cypherLogicObjectType(), true, nil)
		vba.EXPECT().QueryResourceData(gomock.Any(), "res1", gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
				if got := params.IgnoreLocalIndex != nil && *params.IgnoreLocalIndex; got != ignore {
					t.Errorf("ignore_local_index sent to Vega = %v, want %v", got, ignore)
				}
				return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "123", "region": "north"}}}, nil
			})

		query := &interfaces.ObjectPropertyValueQuery{
			KNID: "kn1", Branch: "main", ObjectTypeID: "ot1",
			InstanceIdentities: []map[string]any{{"id": "123"}}, Properties: []string{"region"},
		}
		query.IgnoreLocalIndex = ignore
		if _, err := service.GetObjectPropertyValue(context.Background(), query); err != nil {
			t.Fatalf("GetObjectPropertyValue() error = %v", err)
		}
	}
}
