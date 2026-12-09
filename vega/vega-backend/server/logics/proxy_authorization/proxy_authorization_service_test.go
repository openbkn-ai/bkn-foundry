// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package proxy_authorization

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestProxyAuthorizationServiceGetManagedProxy(t *testing.T) {
	active := &interfaces.ManagedProxyAccount{
		ProxyAccountID: "proxy-1", AccountType: interfaces.ProxyAccountTypeApp,
		ManagedBy: interfaces.ProxyManagerBKN, ManagedResourceType: interfaces.ProxyManagedResourceTypeKN,
		ManagedResourceID: "kn-1", LifecycleStatus: interfaces.ProxyLifecycleActive, Enabled: true,
	}
	ctx := t.Context()

	t.Run("checks the current state on every request", func(t *testing.T) {
		disabled := *active
		disabled.Enabled = false
		disabled.LifecycleStatus = "disabling"
		access := vmock.NewMockProxyAuthorizationAccess(gomock.NewController(t))
		gomock.InOrder(
			access.EXPECT().GetManagedProxy(ctx, "proxy-1").Return(active, nil),
			access.EXPECT().GetManagedProxy(ctx, "proxy-1").Return(&disabled, nil),
		)
		service := &proxyAuthorizationService{paa: access}
		got, err := service.GetManagedProxy(ctx, "proxy-1")
		require.NoError(t, err)
		assert.Equal(t, active, got)

		got, err = service.GetManagedProxy(ctx, "proxy-1")
		require.ErrorIs(t, err, interfaces.ErrProxyAuthorizationDenied)
		assert.Nil(t, got)
	})

	for _, test := range []struct {
		name    string
		account *interfaces.ManagedProxyAccount
	}{
		{name: "missing proxy"},
		{name: "missing managed network", account: &interfaces.ManagedProxyAccount{
			ProxyAccountID: "proxy-1", AccountType: interfaces.ProxyAccountTypeApp,
			ManagedBy: interfaces.ProxyManagerBKN, ManagedResourceType: interfaces.ProxyManagedResourceTypeKN,
			LifecycleStatus: interfaces.ProxyLifecycleActive, Enabled: true,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			access := vmock.NewMockProxyAuthorizationAccess(gomock.NewController(t))
			access.EXPECT().GetManagedProxy(ctx, "proxy-1").Return(test.account, nil)
			service := &proxyAuthorizationService{paa: access}
			got, err := service.GetManagedProxy(ctx, "proxy-1")
			require.ErrorIs(t, err, interfaces.ErrProxyAuthorizationDenied)
			assert.Nil(t, got)
		})
	}

	t.Run("fails closed when bkn-safe state is unavailable", func(t *testing.T) {
		cause := errors.New("safe unavailable")
		access := vmock.NewMockProxyAuthorizationAccess(gomock.NewController(t))
		access.EXPECT().GetManagedProxy(ctx, "proxy-1").Return(nil, cause)
		service := &proxyAuthorizationService{paa: access}
		got, err := service.GetManagedProxy(ctx, "proxy-1")
		require.ErrorIs(t, err, interfaces.ErrProxyAuthorizationUnavailable)
		assert.ErrorIs(t, err, cause)
		assert.Nil(t, got)
	})
}
