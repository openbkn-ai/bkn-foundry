// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func TestReadDependencyResourceSchemaRejectsInvalidPreflight(t *testing.T) {
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "publisher", Type: interfaces.ACCESSOR_TYPE_USER})
	ctx = interfaces.WithVerifiedDependencySources(ctx, []interfaces.ProxyGrantResolvedSource{{
		ProxyGrantSourceSpec: interfaces.ProxyGrantSourceSpec{
			KNID: "kn-1", BindingType: interfaces.MODULE_TYPE_OBJECT_TYPE, BindingID: "ot-1",
			ResourceType: "resource", ResourceID: "resource-1", Operation: interfaces.OPERATION_TYPE_VIEW_DETAIL,
		},
		GrantedBy: "grantor",
	}})
	scopedCtx := interfaces.WithDependencyBindingScope(ctx, "kn-1", interfaces.MODULE_TYPE_OBJECT_TYPE, "ot-1")
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		resourceID string
		operation  string
	}{
		{"missing binding scope", ctx, "resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL},
		{"different binding", interfaces.WithDependencyBindingScope(ctx, "kn-1", interfaces.MODULE_TYPE_OBJECT_TYPE, "ot-2"),
			"resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL},
		{"different resource", scopedCtx, "resource-2", interfaces.OPERATION_TYPE_VIEW_DETAIL},
		{"different operation", scopedCtx, "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA},
		{"conflicting proxy", interfaces.WithProxyAccount(scopedCtx,
			interfaces.AccountInfo{ID: "kn-proxy", Type: interfaces.KNProxyAccountTypeApp}),
			"resource-1", interfaces.OPERATION_TYPE_VIEW_DETAIL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := bmock.NewMockVegaBackendService(gomock.NewController(t))
			resource, controlled, err := ReadDependencyResourceSchema(tc.ctx, vega, tc.resourceID, tc.operation)
			require.Nil(t, resource)
			require.True(t, controlled)
			var dependencyErr *interfaces.DependencyError
			require.ErrorAs(t, err, &dependencyErr)
			require.Equal(t, interfaces.DependencyInvalidResponse, dependencyErr.Kind)
		})
	}
}
