// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package connector_type

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/licverify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestConnectorTypeDiscoveryCapability(t *testing.T) {
	for _, tc := range []struct {
		name      string
		category  string
		available bool
		enabled   bool
		supported bool
		wantJSON  string
	}{
		{name: "API connector supports discovery", category: interfaces.ConnectorCategoryAPI, available: true, enabled: true, supported: true, wantJSON: "true"},
		{name: "table connector does not support discovery", category: interfaces.ConnectorCategoryTable, available: true, enabled: true, wantJSON: "false"},
		{name: "disabled and unavailable connector retains declared support", category: interfaces.ConnectorCategoryTable, supported: true, wantJSON: "true"},
		{name: "unregistered connector reports false", category: interfaces.ConnectorCategoryAPI, enabled: true, wantJSON: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, cta, _ := newTestConnectorTypeService(t)
			connector := &interfaces.ConnectorType{Type: "custom", Category: tc.category, Enabled: tc.enabled}
			factory := vmock.NewMockConnectorFactory(gomock.NewController(t))
			service.cf = factory
			factory.EXPECT().GetConnectorAvailability(connector.Type).
				Return(interfaces.ConnectorAvailability{Available: tc.available, SupportDiscover: tc.supported}).Times(2)
			if tc.available {
				factory.EXPECT().GetConnectorFieldConfig(gomock.Any(), connector).Return(nil, nil)
			}
			params := interfaces.ConnectorTypesQueryParams{
				PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1},
			}
			cta.EXPECT().List(gomock.Any(), params).Return([]*interfaces.ConnectorType{connector}, int64(1), nil)
			cta.EXPECT().GetByType(gomock.Any(), connector.Type).Return(connector, nil)

			ctx := context.Background()
			types, total, err := service.List(ctx, params)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, types, 1)
			assertCapability := func(got *interfaces.ConnectorType) {
				t.Helper()
				payload, err := json.Marshal(got)
				require.NoError(t, err)
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(payload, &fields))
				assert.Equal(t, tc.wantJSON, string(fields["support_discover"]))
				assert.Equal(t, tc.enabled, got.Enabled)
			}
			assertCapability(types[0])
			detail, err := service.GetByType(ctx, connector.Type)
			require.NoError(t, err)
			assertCapability(detail)
		})
	}
}

func newTestConnectorTypeService(t *testing.T) (*connectorTypeService, *vmock.MockConnectorTypeAccess, *vmock.MockPermissionService) {
	t.Helper()

	ctrl := gomock.NewController(t)
	cta := vmock.NewMockConnectorTypeAccess(ctrl)
	ps := vmock.NewMockPermissionService(ctrl)

	return &connectorTypeService{
		cta: cta,
		ps:  ps,
	}, cta, ps
}

func mockConnectorAvailability(t *testing.T, service *connectorTypeService, availableByType map[string]bool, requiredEditions map[string]licverify.Edition) {
	t.Helper()

	connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
	connectorFactory.EXPECT().GetConnectorAvailability(gomock.Any()).AnyTimes().
		DoAndReturn(func(tp string) interfaces.ConnectorAvailability {
			return interfaces.ConnectorAvailability{
				Available:       availableByType[tp],
				RequiredEdition: requiredEditions[tp],
			}
		})
	service.cf = connectorFactory
}

func TestConnectorTypeServiceRegister(t *testing.T) {
	t.Run("persists validated connector definition before enabling it", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		request := &interfaces.ConnectorTypeReq{
			Type:        "localdb",
			Name:        "Local DB",
			Description: "Local database",
			Mode:        interfaces.ConnectorModeLocal,
			Category:    interfaces.ConnectorCategoryTable,
			Enabled:     true,
		}
		events := make([]string, 0, 3)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		connectorFactory.EXPECT().ValidateConnectorTypeRegistration(gomock.Any()).
			DoAndReturn(func(got *interfaces.ConnectorType) error {
				events = append(events, "validate")
				assert.Nil(t, got.FieldConfig)
				return nil
			})
		connectorFactory.EXPECT().RegisterConnector(gomock.Any(), request.Type, gomock.Any()).
			DoAndReturn(func(_ context.Context, connectorType string, got *interfaces.ConnectorType) error {
				events = append(events, "register")
				assert.Equal(t, request.Type, connectorType)
				assert.Equal(t, request.Name, got.Name)
				return nil
			})
		ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
			Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
			ID:   interfaces.RESOURCE_ID_ALL,
		}, []string{interfaces.OPERATION_TYPE_CREATE}).Return(nil)
		cta.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got *interfaces.ConnectorType) error {
			events = append(events, "create")
			assert.Equal(t, request.Type, got.Type)
			return nil
		})

		err := service.Register(context.Background(), request)

		require.NoError(t, err)
		assert.Equal(t, []string{"validate", "create", "register"}, events)
	})

	t.Run("rejects unavailable local connector before database write", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		connectorFactory.EXPECT().ValidateConnectorTypeRegistration(gomock.Any()).
			Return(errors.New("local connector is unavailable"))
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		err := service.Register(context.Background(), &interfaces.ConnectorTypeReq{
			Type: "future-local", Mode: interfaces.ConnectorModeLocal,
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "VegaBackend.ConnectorType.BadRequest")
	})

	t.Run("does not enable connector when database write fails", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		connectorFactory.EXPECT().ValidateConnectorTypeRegistration(gomock.Any()).Return(nil)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		cta.EXPECT().Create(gomock.Any(), gomock.Any()).Return(errors.New("database unavailable"))

		err := service.Register(context.Background(), &interfaces.ConnectorTypeReq{
			Type: "localdb", Mode: interfaces.ConnectorModeLocal,
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})

	t.Run("checks type-level create permission before side effects", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		denied := errors.New("create denied")
		ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
			Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
			ID:   interfaces.RESOURCE_ID_ALL,
		}, []string{interfaces.OPERATION_TYPE_CREATE}).Return(denied)

		err := service.Register(context.Background(), &interfaces.ConnectorTypeReq{Type: "remote-api"})

		require.ErrorIs(t, err, denied)
	})
}

func TestConnectorTypeServiceGetByType(t *testing.T) {
	t.Run("returns connector type with read-only operations", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		connectorType := &interfaces.ConnectorType{Type: "remote-api", Name: "Remote API"}
		mockConnectorAvailability(t, service, map[string]bool{"remote-api": true}, nil)

		cta.EXPECT().GetByType(gomock.Any(), "remote-api").Return(connectorType, nil)
		service.cf.(*vmock.MockConnectorFactory).EXPECT().
			GetConnectorFieldConfig(gomock.Any(), connectorType).
			Return(map[string]interfaces.ConnectorFieldConfig{"host": {Type: "string", Required: true}}, nil)

		got, err := service.GetByType(context.Background(), "remote-api")

		require.NoError(t, err)
		require.Same(t, connectorType, got)
		assert.True(t, got.Available)
		assert.Empty(t, got.RequiredEdition)
		assert.Equal(t, map[string]interfaces.ConnectorFieldConfig{"host": {Type: "string", Required: true}}, got.FieldConfig)
		assert.Equal(t, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, got.Operations)
	})

	t.Run("returns not found when access returns nil", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		cta.EXPECT().GetByType(gomock.Any(), "missing").Return(nil, nil)

		got, err := service.GetByType(context.Background(), "missing")

		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "VegaBackend.ConnectorType.NotFound")
	})

	t.Run("returns unavailable connector metadata without runtime field config", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		connectorType := &interfaces.ConnectorType{Type: "licensed-table", Name: "Licensed table connector"}
		mockConnectorAvailability(t, service, map[string]bool{"licensed-table": false}, map[string]licverify.Edition{
			"licensed-table": licverify.EditionProfessional,
		})

		cta.EXPECT().GetByType(gomock.Any(), "licensed-table").Return(connectorType, nil)

		got, err := service.GetByType(context.Background(), "licensed-table")

		require.NoError(t, err)
		assert.Same(t, connectorType, got)
		assert.False(t, got.Available)
		assert.Equal(t, licverify.EditionProfessional, got.RequiredEdition)
		assert.Nil(t, got.FieldConfig)
		assert.Equal(t, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, got.Operations)
	})

	t.Run("returns a dedicated error when runtime field config is unavailable", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		connectorType := &interfaces.ConnectorType{Type: "remote-api", Name: "Remote API"}
		mockConnectorAvailability(t, service, map[string]bool{"remote-api": true}, nil)

		cta.EXPECT().GetByType(gomock.Any(), "remote-api").Return(connectorType, nil)
		service.cf.(*vmock.MockConnectorFactory).EXPECT().
			GetConnectorFieldConfig(gomock.Any(), connectorType).
			Return(nil, errors.New("field config is unavailable"))

		got, err := service.GetByType(context.Background(), "remote-api")

		require.Nil(t, got)
		require.Error(t, err)
		var httpErr *httperrors.HTTPError
		ok := errors.As(err, &httpErr)
		require.True(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_ConnectorType_FieldConfigUnavailable, httpErr.ErrorCode)
	})

	t.Run("returns detail without connector permission", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		mockConnectorAvailability(t, service, map[string]bool{"remote-api": false}, nil)
		cta.EXPECT().GetByType(gomock.Any(), "remote-api").
			Return(&interfaces.ConnectorType{Type: "remote-api"}, nil)

		got, err := service.GetByType(context.Background(), "remote-api")

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, got.Operations)
	})
}

func TestConnectorTypeServiceList(t *testing.T) {
	t.Run("lists connector types without permission filtering then paginates", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		mockConnectorAvailability(t, service, map[string]bool{"a": true, "c": true}, nil)
		params := interfaces.ConnectorTypesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 1, Limit: 1},
		}
		types := []*interfaces.ConnectorType{
			{Type: "a", Name: "A"},
			{Type: "b", Name: "B", FieldConfig: map[string]interfaces.ConnectorFieldConfig{
				"password": {Encrypted: true},
			}, Operations: []string{interfaces.OPERATION_TYPE_DELETE}},
			{Type: "c", Name: "C"},
		}

		cta.EXPECT().List(gomock.Any(), params).Return(types, int64(len(types)), nil)

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, got, 1)
		assert.Equal(t, "b", got[0].Type)
		assert.Nil(t, got[0].FieldConfig)
		assert.Equal(t, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}, got[0].Operations)
	})

	t.Run("limit -1 returns all connector types", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		mockConnectorAvailability(t, service, map[string]bool{"a": true, "b": true}, map[string]licverify.Edition{
			"a": licverify.EditionCommunity,
			"b": licverify.EditionProfessional,
		})
		params := interfaces.ConnectorTypesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Limit: -1},
		}
		types := []*interfaces.ConnectorType{{Type: "a"}, {Type: "b"}}

		cta.EXPECT().List(gomock.Any(), params).Return(types, int64(len(types)), nil)

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(2), total)
		assert.Len(t, got, 2)
		assert.True(t, got[0].Available)
		assert.True(t, got[1].Available)
		assert.Equal(t, licverify.EditionCommunity, got[0].RequiredEdition)
		assert.Equal(t, licverify.EditionProfessional, got[1].RequiredEdition)
	})

	t.Run("filters by runtime availability before pagination", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		available := true
		params := interfaces.ConnectorTypesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 1, Limit: 1},
			Available:             &available,
		}
		types := []*interfaces.ConnectorType{
			{Type: "a"},
			{Type: "b"},
			{Type: "c"},
		}
		mockConnectorAvailability(t, service, map[string]bool{"b": true, "c": true}, nil)

		cta.EXPECT().List(gomock.Any(), params).Return(types, int64(len(types)), nil)

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(2), total)
		require.Len(t, got, 1)
		assert.Equal(t, "c", got[0].Type)
		assert.True(t, got[0].Available)
	})

	t.Run("offset outside list returns empty page with total", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		mockConnectorAvailability(t, service, map[string]bool{"a": true}, nil)
		params := interfaces.ConnectorTypesQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 2, Limit: 10},
		}

		cta.EXPECT().List(gomock.Any(), params).
			Return([]*interfaces.ConnectorType{{Type: "a"}}, int64(1), nil)

		got, total, err := service.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		assert.Empty(t, got)
	})

	t.Run("access error is wrapped", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		cta.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, int64(0), errors.New("db down"))

		got, total, err := service.List(context.Background(), interfaces.ConnectorTypesQueryParams{})

		require.Error(t, err)
		assert.Nil(t, got)
		assert.Zero(t, total)
		assert.Contains(t, err.Error(), "db down")
	})
}

func TestConnectorTypeServiceListAuthResources(t *testing.T) {
	t.Run("returns access entries and total", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		params := interfaces.AuthResourceQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 1, Limit: 1},
		}
		entries := []*interfaces.AuthResourceEntry{
			{ID: "c", Name: "C"},
		}

		cta.EXPECT().ListAuthResourceEntries(gomock.Any(), params).Return(entries, int64(3), nil)

		got, total, err := service.ListAuthResourceEntries(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, got, 1)
		assert.Equal(t, "c", got[0].ID)
	})

	t.Run("empty access result short circuits permission filter", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		params := interfaces.AuthResourceQueryParams{}

		cta.EXPECT().ListAuthResourceEntries(gomock.Any(), params).Return(nil, int64(3), nil)

		got, total, err := service.ListAuthResourceEntries(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		assert.Empty(t, got)
	})
}

func TestConnectorTypeServiceUpdate(t *testing.T) {
	t.Run("uses resolved code definition when updating local connector", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		current := &interfaces.ConnectorType{
			Type: "localdb", Name: "Local DB", Mode: interfaces.ConnectorModeLocal,
			Category: interfaces.ConnectorCategoryTable,
		}
		request := &interfaces.ConnectorTypeReq{
			Type: "localdb", Name: "Renamed Local DB", Mode: interfaces.ConnectorModeLocal,
			Category: interfaces.ConnectorCategoryTable,
			Enabled:  true,
		}
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		connectorFactory.EXPECT().ValidateConnectorTypeRegistration(gomock.Any()).
			DoAndReturn(func(candidate *interfaces.ConnectorType) error {
				assert.Nil(t, candidate.FieldConfig)
				assert.Equal(t, "Renamed Local DB", candidate.Name)
				return nil
			})
		cta.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
		connectorFactory.EXPECT().RegisterConnector(gomock.Any(), "localdb", gomock.Any()).Return(nil)
		ps.EXPECT().UpdateResource(gomock.Any(), interfaces.PermissionResource{
			ID: "localdb", Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE, Name: "Renamed Local DB",
		}).Return(nil)

		err := service.Update(context.Background(), current, request)

		require.NoError(t, err)
	})
}

func TestConnectorTypeServiceCheckExistByType(t *testing.T) {
	t.Run("checks existence by type", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		cta.EXPECT().GetByType(gomock.Any(), "exists").
			Return(&interfaces.ConnectorType{Type: "exists"}, nil)

		exists, err := service.CheckExistByType(context.Background(), "exists")

		require.NoError(t, err)
		assert.True(t, exists)
	})

}

func TestConnectorTypeServiceCheckExistByName(t *testing.T) {
	t.Run("checks absence by name", func(t *testing.T) {
		service, cta, _ := newTestConnectorTypeService(t)
		cta.EXPECT().GetByName(gomock.Any(), "missing").Return(nil, nil)

		exists, err := service.CheckExistByName(context.Background(), "missing")

		require.NoError(t, err)
		assert.False(t, exists)
	})

}

func TestConnectorTypeServiceDeleteByType(t *testing.T) {
	params := interfaces.CatalogsQueryParams{ConnectorType: "remote-api", IncludeBuiltin: true}

	t.Run("referenced types cannot be deleted even without catalog visibility", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		ctrl := gomock.NewController(t)
		ca := vmock.NewMockCatalogAccess(ctrl)
		service.ca = ca
		service.cf = vmock.NewMockConnectorFactory(ctrl)
		ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
			Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
			ID:   "remote-api",
		}, []string{interfaces.OPERATION_TYPE_DELETE}).Return(nil)
		ca.EXPECT().ListPermissionRefs(gomock.Any(), params).
			Return([]interfaces.CatalogPermissionRef{{CatalogID: "hidden-catalog"}}, nil)

		err := service.DeleteByType(context.Background(), "remote-api")

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_ConnectorType_InUse, httpErr.ErrorCode)
		assert.NotContains(t, err.Error(), "hidden-catalog")
	})

	t.Run("failed reference checks do not delete registration or permissions", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		ctrl := gomock.NewController(t)
		ca := vmock.NewMockCatalogAccess(ctrl)
		service.ca = ca
		service.cf = vmock.NewMockConnectorFactory(ctrl)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ca.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(nil, errors.New("reference query failed"))

		err := service.DeleteByType(context.Background(), "remote-api")

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_ConnectorType_InternalError_DeleteFailed, httpErr.ErrorCode)
		assert.NotContains(t, err.Error(), "reference query failed")
	})

	t.Run("permission refusal precedes reference checks", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		ctrl := gomock.NewController(t)
		service.ca = vmock.NewMockCatalogAccess(ctrl)
		service.cf = vmock.NewMockConnectorFactory(ctrl)
		denied := httperrors.NewHTTPError(context.Background(), http.StatusForbidden, httperrors.PublicError_Forbidden)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(denied)

		require.ErrorIs(t, service.DeleteByType(context.Background(), "remote-api"), denied)
	})

	t.Run("deletes unreferenced registration before cache and permission cleanup", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		ctrl := gomock.NewController(t)
		ca := vmock.NewMockCatalogAccess(ctrl)
		connectorFactory := vmock.NewMockConnectorFactory(ctrl)
		service.ca, service.cf = ca, connectorFactory
		gomock.InOrder(
			ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
				ID:   "remote-api",
			}, []string{interfaces.OPERATION_TYPE_DELETE}).Return(nil),
			ca.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(nil, nil),
			cta.EXPECT().DeleteByType(gomock.Any(), "remote-api").Return(nil),
			connectorFactory.EXPECT().DeleteConnector("remote-api"),
			ps.EXPECT().DeleteResources(gomock.Any(), interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE, []string{"remote-api"}).Return(nil),
		)

		require.NoError(t, service.DeleteByType(context.Background(), "remote-api"))
	})

	t.Run("failed database deletion does not unregister the connector", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		ctrl := gomock.NewController(t)
		ca := vmock.NewMockCatalogAccess(ctrl)
		service.ca = ca
		service.cf = vmock.NewMockConnectorFactory(ctrl)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		ca.EXPECT().ListPermissionRefs(gomock.Any(), params).Return(nil, nil)
		cta.EXPECT().DeleteByType(gomock.Any(), "remote-api").Return(errors.New("deletion failed"))

		err := service.DeleteByType(context.Background(), "remote-api")

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_ConnectorType_InternalError_DeleteFailed, httpErr.ErrorCode)
	})
}

func TestConnectorTypeServiceSetEnabled(t *testing.T) {
	t.Run("set enabled checks modify permission and updates access", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		ps.EXPECT().
			CheckPermission(gomock.Any(), interfaces.PermissionResource{
				Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
				ID:   "remote-api",
			}, []string{interfaces.OPERATION_TYPE_MODIFY}).
			Return(nil)
		cta.EXPECT().SetEnabled(gomock.Any(), "remote-api", true).Return(nil)
		connectorFactory.EXPECT().SetConnectorEnabled("remote-api", true)

		require.NoError(t, service.SetEnabled(context.Background(), "remote-api", true))
	})

	t.Run("permission denial prevents enabled-state changes", func(t *testing.T) {
		service, _, ps := newTestConnectorTypeService(t)
		denied := errors.New("modify denied")
		ps.EXPECT().CheckPermission(gomock.Any(), interfaces.PermissionResource{
			Type: interfaces.AUTH_RESOURCE_TYPE_CONNECTOR_TYPE,
			ID:   "remote-api",
		}, []string{interfaces.OPERATION_TYPE_MODIFY}).Return(denied)

		err := service.SetEnabled(context.Background(), "remote-api", true)

		require.ErrorIs(t, err, denied)
	})

	t.Run("set enabled wraps access error", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		cta.EXPECT().SetEnabled(gomock.Any(), "remote-api", false).Return(errors.New("db down"))

		err := service.SetEnabled(context.Background(), "remote-api", false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "db down")
	})

	t.Run("allows updating unavailable connector during binary downgrade", func(t *testing.T) {
		service, cta, ps := newTestConnectorTypeService(t)
		connectorFactory := vmock.NewMockConnectorFactory(gomock.NewController(t))
		service.cf = connectorFactory
		ps.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		cta.EXPECT().SetEnabled(gomock.Any(), "enterprise-local", false).Return(nil)
		connectorFactory.EXPECT().SetConnectorEnabled("enterprise-local", false)

		require.NoError(t, service.SetEnabled(context.Background(), "enterprise-local", false))
	})
}
