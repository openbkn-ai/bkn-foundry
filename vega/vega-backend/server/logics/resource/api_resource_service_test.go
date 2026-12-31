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
		name          string
		edit          bool
		missing       bool
		permission    bool
		draftBuiltin  *bool
		savedBuiltin  bool
		savedCategory string
		catalogID     string
		status        int
	}{
		{name: "extension unavailable", status: http.StatusNotImplemented},
		{name: "create requires catalog manage", status: http.StatusForbidden},
		{name: "create rejects built_in different from its catalog", permission: true, draftBuiltin: new(true), status: http.StatusBadRequest},
		{name: "create forwards an authorized draft", permission: true, status: http.StatusOK},
		{name: "edit requires modify and query", edit: true, status: http.StatusForbidden},
		{name: "missing edit resource", edit: true, missing: true, permission: true, status: http.StatusNotFound},
		{name: "edit rejects a different catalog", edit: true, permission: true, catalogID: "other", savedCategory: interfaces.ResourceCategoryAPI, status: http.StatusBadRequest},
		{name: "edit rejects a built-in resource for a regular user", edit: true, permission: true, catalogID: "api-catalog", savedCategory: interfaces.ResourceCategoryAPI, savedBuiltin: true, status: http.StatusForbidden},
		{name: "edit rejects a saved non-API resource in the same catalog", edit: true, permission: true, catalogID: "api-catalog", savedCategory: interfaces.ResourceCategoryTable, status: http.StatusBadRequest},
		{name: "edit delegates the saved API definition", edit: true, permission: true, catalogID: "api-catalog", savedCategory: interfaces.ResourceCategoryAPI, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "test-user", Type: "user"})
			previous := GetAPIResourceService()
			t.Cleanup(func() { SetAPIResourceService(previous) })
			SetAPIResourceService(nil)
			ctrl := gomock.NewController(t)
			ra, ps, cs := vmock.NewMockResourceAccess(ctrl), vmock.NewMockPermissionService(ctrl), vmock.NewMockCatalogService(ctrl)
			rs := &resourceService{ra: ra, ps: ps, cs: cs}
			draft := &interfaces.CreateResourceRequest{
				CatalogID: "api-catalog", Category: interfaces.ResourceCategoryAPI, APIEffectType: interfaces.APIEffectRead,
				Builtin: tc.draftBuiltin,
			}
			want := &interfaces.ResourcePreview{APIPreview: &interfaces.APIResourcePreviewInfo{StatusCode: http.StatusOK, State: "ready"}}
			if tc.status != http.StatusNotImplemented {
				extension := vmock.NewMockAPIResourceService(ctrl)
				SetAPIResourceService(extension)
				var current *interfaces.Resource
				catalog := &interfaces.Catalog{ID: draft.CatalogID, Enabled: true, Category: interfaces.ConnectorCategoryAPI}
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
								EntityMetadata: interfaces.EntityMetadata{ID: draft.ID}, CatalogID: tc.catalogID, Category: tc.savedCategory, Builtin: tc.savedBuiltin,
								LogicType: interfaces.APIEffectRead, LogicDefinitionStr: `{"request":{"method":"GET","path":"orders"}}`,
							}
						}
						ra.EXPECT().GetByID(gomock.Any(), nil, draft.ID).Return(current, nil)
					}
				} else {
					expected := cs.EXPECT().GetAuthorizedCatalog(ctx, draft.CatalogID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, true)
					if tc.permission {
						expected.Return(catalog, nil)
					} else {
						expected.Return(nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden))
					}
				}
				if tc.status == http.StatusOK {
					if tc.edit {
						cs.EXPECT().InternalGetByID(ctx, draft.CatalogID, true).Return(catalog, nil)
					}
					extension.EXPECT().Preview(ctx, current, draft, catalog).DoAndReturn(func(_ context.Context, saved *interfaces.Resource, _ *interfaces.CreateResourceRequest, executionCatalog *interfaces.Catalog) (*interfaces.ResourcePreview, error) {
						assert.Same(t, catalog, executionCatalog)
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
