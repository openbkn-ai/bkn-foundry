// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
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
