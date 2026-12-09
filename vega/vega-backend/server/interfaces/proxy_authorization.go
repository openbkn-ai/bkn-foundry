// Copyright openbkn.ai
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"errors"
)

const (
	HTTP_HEADER_PROXY_ACCOUNT_ID   = "x-proxy-account-id"
	HTTP_HEADER_PROXY_ACCOUNT_TYPE = "x-proxy-account-type"

	ProxyAccountTypeApp        = "app"
	ProxyManagerBKN            = "bkn"
	ProxyManagedResourceTypeKN = "knowledge_network"
	ProxyLifecycleActive       = "active"
)

var (
	ErrProxyAuthorizationDenied      = errors.New("proxy authorization denied")
	ErrProxyAuthorizationUnavailable = errors.New("proxy authorization unavailable")
)

// ManagedProxyAccount is the current managed proxy state returned by bkn-safe.
type ManagedProxyAccount struct {
	ProxyAccountID      string `json:"proxy_account_id"`
	AccountType         string `json:"account_type"`
	ManagedBy           string `json:"managed_by"`
	ManagedResourceType string `json:"managed_resource_type"`
	ManagedResourceID   string `json:"managed_resource_id"`
	LifecycleStatus     string `json:"lifecycle_status"`
	Enabled             bool   `json:"enabled"`
	Version             uint64 `json:"version"`
}

//go:generate mockgen -source ../interfaces/proxy_authorization.go -destination ../interfaces/mock/mock_proxy_authorization.go

// ProxyAuthorizationService 读取 bkn-safe 中的受管代理状态。
type ProxyAuthorizationService interface {
	GetManagedProxy(ctx context.Context, proxyID string) (*ManagedProxyAccount, error)
}

// ProxyAuthorizationAccess 读取 bkn-safe 中的受管代理状态。
type ProxyAuthorizationAccess interface {
	GetManagedProxy(ctx context.Context, proxyID string) (*ManagedProxyAccount, error)
}
