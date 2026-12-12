// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resource

import (
	"context"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestResourceServicePreviewAPI(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edit       bool
		missing    bool
		permission bool
		catalogID  string
		status     int
	}{
		{name: "extension unavailable", status: http.StatusNotImplemented},
		{name: "create requires catalog manage", status: http.StatusForbidden},
		{name: "create forwards an authorized draft", permission: true, status: http.StatusOK},
		{name: "edit requires modify and query", edit: true, status: http.StatusForbidden},
		{name: "missing edit resource", edit: true, missing: true, permission: true, status: http.StatusNotFound},
		{name: "edit rejects a different catalog", edit: true, permission: true, catalogID: "other", status: http.StatusBadRequest},
		{name: "edit delegates the saved API definition", edit: true, permission: true, catalogID: "api-catalog", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			previous := GetAPIResourceService()
			t.Cleanup(func() { SetAPIResourceService(previous) })
			SetAPIResourceService(nil)
			ctrl := gomock.NewController(t)
			ra, ps, cs := vmock.NewMockResourceAccess(ctrl), vmock.NewMockPermissionService(ctrl), vmock.NewMockCatalogService(ctrl)
			rs := &resourceService{ra: ra, ps: ps, cs: cs}
			draft := &interfaces.ResourceRequest{CatalogID: "api-catalog", Category: interfaces.ResourceCategoryAPI, APIEffectType: interfaces.APIEffectRead}
			want := &interfaces.ResourcePreview{APIPreview: &interfaces.APIResourcePreviewInfo{StatusCode: http.StatusOK, State: "ready"}}
			if tc.status != http.StatusNotImplemented {
				extension := vmock.NewMockAPIResourceService(ctrl)
				SetAPIResourceService(extension)
				var current *interfaces.Resource
				if tc.edit {
					draft.ID = "api-resource"
					var permissionErr error
					if !tc.permission {
						permissionErr = httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
					}
					ps.EXPECT().CheckPermission(ctx, interfaces.PermissionResource{
						Type: interfaces.AUTH_RESOURCE_TYPE_RESOURCE, ID: draft.ID,
					}, []string{interfaces.OPERATION_TYPE_MODIFY, interfaces.OPERATION_TYPE_QUERY_DATA}).Return(permissionErr)
					if tc.permission {
						if !tc.missing {
							current = &interfaces.Resource{
								ID: draft.ID, CatalogID: tc.catalogID, Category: draft.Category,
								LogicType: interfaces.APIEffectRead, LogicDefinitionStr: `{"request":{"method":"GET","path":"orders"}}`,
							}
						}
						ra.EXPECT().GetByID(gomock.Any(), nil, draft.ID).Return(current, nil)
					}
				} else {
					cs.EXPECT().CheckCatalogPermission(ctx, draft.CatalogID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true).
						Return(tc.permission, &interfaces.Catalog{ID: draft.CatalogID}, nil)
				}
				if tc.status == http.StatusOK {
					extension.EXPECT().Preview(ctx, current, draft).DoAndReturn(func(_ context.Context, saved *interfaces.Resource, _ *interfaces.ResourceRequest) (*interfaces.ResourcePreview, error) {
						if tc.edit {
							require.NotNil(t, saved.APIDefinition)
							require.NotNil(t, saved.APIDefinition.Request)
							assert.Equal(t, "orders", saved.APIDefinition.Request.Path)
						}
						return want, nil
					})
				}
			}
			result, err := rs.Preview(ctx, draft)
			if tc.status == http.StatusOK {
				require.NoError(t, err)
				assert.Same(t, want, result)
				return
			}
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Nil(t, result)
		})
	}
}
