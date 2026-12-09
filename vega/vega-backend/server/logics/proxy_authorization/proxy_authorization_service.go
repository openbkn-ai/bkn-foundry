// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package proxy_authorization

import (
	"context"
	"fmt"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

var (
	paServiceOnce sync.Once
	paService     interfaces.ProxyAuthorizationService
)

type proxyAuthorizationService struct {
	appSetting *common.AppSetting
	paa        interfaces.ProxyAuthorizationAccess
}

func NewProxyAuthorizationService(appSetting *common.AppSetting,
	paa interfaces.ProxyAuthorizationAccess) interfaces.ProxyAuthorizationService {
	paServiceOnce.Do(func() {
		paService = &proxyAuthorizationService{
			appSetting: appSetting,
			paa:        paa,
		}
	})
	return paService
}

// GetActiveManagedProxy 检查账号是否为当前启用的 BKN 受管代理。
func (pas *proxyAuthorizationService) GetManagedProxy(ctx context.Context, proxyID string) (*interfaces.ManagedProxyAccount, error) {
	account, err := pas.paa.GetManagedProxy(ctx, proxyID)
	if err != nil {
		return nil, fmt.Errorf("%w: load managed proxy: %w", interfaces.ErrProxyAuthorizationUnavailable, err)
	}
	if account == nil || account.ProxyAccountID != proxyID ||
		account.AccountType != interfaces.ProxyAccountTypeApp || account.ManagedBy != interfaces.ProxyManagerBKN ||
		account.ManagedResourceType != interfaces.ProxyManagedResourceTypeKN || account.ManagedResourceID == "" ||
		account.LifecycleStatus != interfaces.ProxyLifecycleActive || !account.Enabled {
		return nil, interfaces.ErrProxyAuthorizationDenied
	}

	return account, nil
}
