// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

type metadataPermissionStub struct {
	interfaces.PermissionService
	requests []queryinterfaces.DataPermissionsRequestItem
}

func (s *metadataPermissionStub) ResolveDataPermissions(_ context.Context, items []queryinterfaces.DataPermissionsRequestItem, _ string) (queryinterfaces.DataPermissionsResponse, error) {
	s.requests = items
	return queryinterfaces.DataPermissionsResponse{Entries: []queryinterfaces.DataPermissionsEntry{{
		RowFilterDecisionEntry: queryinterfaces.RowFilterDecisionEntry{ObjectTypeRef: "kn1/orders"},
		Properties: []queryinterfaces.PropertyAccessDecision{
			{Name: "visible", Level: queryinterfaces.PropertyAccessFull},
			{Name: "masked", Level: queryinterfaces.PropertyAccessMasked},
			{Name: "secret", Level: queryinterfaces.PropertyAccessNone},
		},
	}}}, nil
}

func TestControlledObjectMetadataUsesCombinedDecision(t *testing.T) {
	ctx := context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "user1", Type: interfaces.ACCESSOR_TYPE_USER})
	permission := &metadataPermissionStub{}
	service := &objectTypeService{ps: permission}
	object := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		OTID: "orders",
		DataProperties: []*interfaces.DataProperty{
			{Name: "visible"}, {Name: "masked"}, {Name: "secret"},
		},
		PrimaryKeys: []string{"secret"},
	}}

	filtered, err := service.FilterObjectTypesForRead(ctx, "kn1", []*interfaces.ObjectType{object})
	require.NoError(t, err)
	require.Len(t, permission.requests, 1)
	require.Equal(t, "kn1/orders", permission.requests[0].ObjectTypeRef)
	require.NotEmpty(t, permission.requests[0].ModelVersion)
	require.Equal(t, []string{"visible", "masked", "secret"}, permission.requests[0].Properties)
	require.Len(t, filtered, 1)
	require.Len(t, filtered[0].DataProperties, 2)
	require.Equal(t, "visible", filtered[0].DataProperties[0].Name)
	require.Equal(t, "masked", filtered[0].DataProperties[1].Name)
	require.Empty(t, filtered[0].PrimaryKeys)
}

func TestDataPermissionModelEnrichmentMatchesQueryFingerprint(t *testing.T) {
	ctx := context.Background()
	vbs := bmock.NewMockVegaBackendService(gomock.NewController(t))
	service := &objectTypeService{vbs: vbs}
	resource := vegaResource("r1")
	vbs.EXPECT().GetResourcesByIDs(gomock.Any(), []string{"r1"}, false).
		Return([]*interfaces.VegaResource{resource}, nil).Times(1)
	internal := boundObjectType("orders", "r1", interfaces.MAIN_BRANCH)
	queryModel := boundObjectType("orders", "r1", interfaces.MAIN_BRANCH)
	require.Empty(t, internal.DataProperties[0].MappedField.Type)

	fingerprint := func(object *interfaces.ObjectType) string {
		data, err := json.Marshal(object)
		require.NoError(t, err)
		var queryObject queryinterfaces.ObjectType
		require.NoError(t, json.Unmarshal(data, &queryObject))
		version, err := queryinterfaces.DataPolicyModelVersionForToken("", queryObject)
		require.NoError(t, err)
		return version
	}
	before := fingerprint(internal)
	require.NoError(t, service.processObjectTypeDetails(ctx, queryModel, map[string]vegaResourceLookup{
		"r1": {resource: resource},
	}))
	require.NoError(t, service.EnrichDataPermissionModels(ctx, []*interfaces.ObjectType{internal, queryModel}))
	require.Equal(t, "string", internal.DataProperties[0].MappedField.Type)
	require.Equal(t, fingerprint(queryModel), fingerprint(internal))
	require.NotEqual(t, before, fingerprint(internal))
}
