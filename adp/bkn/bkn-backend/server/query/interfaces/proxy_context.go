// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"fmt"
	"strings"

	bkninterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

const (
	HTTP_HEADER_PROXY_ACCOUNT_ID   = bkninterfaces.HTTP_HEADER_PROXY_ACCOUNT_ID
	HTTP_HEADER_PROXY_ACCOUNT_TYPE = bkninterfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE
	HTTPHeaderBKNKnowledgeID       = "x-bkn-kn-id"
	HTTPHeaderBKNChildType         = "x-bkn-child-type"
	HTTPHeaderBKNChildID           = "x-bkn-child-id"
	HTTPHeaderBKNProxyVersion      = "x-bkn-proxy-version"
	HTTPHeaderBKNTargetType        = "x-bkn-target-type"
	HTTPHeaderBKNTargetID          = "x-bkn-target-id"
	HTTPHeaderBKNOperation         = "x-bkn-operation"
	HTTPHeaderBKNExecutionID       = "x-bkn-execution-id"

	ProxyAccountTypeApp = "app"

	ProxyLifecycleActive    = "active"
	ProxyLifecycleDisabling = "disabling"
	ProxyLifecycleArchived  = "archived"
	ProxySyncPending        = "pending"
	ProxySyncReady          = "ready"
	ProxySyncFailed         = "failed"

	ProxyTargetTypeResource = "resource"
	ProxyTargetTypeToolBox  = "tool_box"
	ProxyTargetTypeFunction = "function"
	ProxyTargetTypeMCP      = "mcp"
)

type proxyContextKey struct{}

// KnowledgeNetworkProxyAccount is the runtime subset of BKN's authoritative
// knowledge-network-to-proxy mapping.
type KnowledgeNetworkProxyAccount struct {
	KNID                  string               `json:"kn_id"`
	ProxyAccountID        string               `json:"proxy_account_id"`
	ProxyAccountType      string               `json:"proxy_account_type"`
	LifecycleStatus       string               `json:"lifecycle_status"`
	Version               int64                `json:"version"`
	SyncStatus            string               `json:"sync_status"`
	PublishedModelVersion string               `json:"published_model_version"`
	SyncedModelVersion    string               `json:"synced_model_version"`
	ResolvedBinding       *TrustedProxyBinding `json:"resolved_binding,omitempty"`
}

// KnowledgeNetworkProxyResolveError preserves only the stable status and code
// returned by BKN. Response descriptions and internal details are deliberately
// not propagated across the service boundary.
type KnowledgeNetworkProxyResolveError struct {
	StatusCode int
	Code       string
}

func (e *KnowledgeNetworkProxyResolveError) Error() string {
	return fmt.Sprintf("knowledge network proxy resolution failed with status %d and code %s", e.StatusCode, e.Code)
}

// TrustedProxyBinding identifies one downstream target derived from the
// published main model. Public request payloads must never populate it.
type TrustedProxyBinding struct {
	KNID       string `json:"kn_id"`
	ChildType  string `json:"child_type"`
	ChildID    string `json:"child_id"`
	TargetType string `json:"target_type"`
	TargetID   string `json:"target_id"`
	Operation  string `json:"operation"`
	// Branch is the running version the binding belongs to ("v<N>"); empty means main.
	Branch string `json:"branch,omitempty"`
}

// TrustedProxyContext keeps the real caller separate from the effective
// downstream principal used by restricted proxy entry points.
type TrustedProxyContext struct {
	Caller                AccountInfo         `json:"caller"`
	Proxy                 AccountInfo         `json:"proxy"`
	ProxyVersion          int64               `json:"proxy_version"`
	PublishedModelVersion string              `json:"published_model_version"`
	Binding               TrustedProxyBinding `json:"binding"`
	ExecutionID           string              `json:"execution_id,omitempty"`
}

// WithTrustedProxyContext attaches only a server-derived proxy context.
func WithTrustedProxyContext(ctx context.Context, proxy *TrustedProxyContext) context.Context {
	return context.WithValue(ctx, proxyContextKey{}, proxy)
}

// TrustedProxyContextFromContext returns the server-derived proxy context.
func TrustedProxyContextFromContext(ctx context.Context) (*TrustedProxyContext, bool) {
	if ctx == nil {
		return nil, false
	}
	proxy, ok := ctx.Value(proxyContextKey{}).(*TrustedProxyContext)
	return proxy, ok && proxy != nil
}

// RowFilterCallerFromContext returns the identity whose rows must be filtered.
// Ordinary requests use the authenticated account. A server-created proxy
// context always switches that identity to its Caller, never to the managed
// Proxy account or a resource-grant principal. A malformed identity fails
// closed instead of allowing the execution layer to apply the TRUE fallback
// reserved for a genuinely policy-free user.
func RowFilterCallerFromContext(ctx context.Context) (AccountInfo, bool) {
	if ctx == nil {
		return AccountInfo{}, false
	}
	if proxy, ok := TrustedProxyContextFromContext(ctx); ok {
		return validRowFilterCaller(proxy.Caller)
	}
	account, ok := ctx.Value(ACCOUNT_INFO_KEY).(AccountInfo)
	if !ok {
		return AccountInfo{}, false
	}
	return validRowFilterCaller(account)
}

func validRowFilterCaller(account AccountInfo) (AccountInfo, bool) {
	if account.ID == "" || account.Type == "" || strings.TrimSpace(account.ID) != account.ID ||
		strings.TrimSpace(account.Type) != account.Type {
		return AccountInfo{}, false
	}
	return account, true
}

type callerRuntimeCredentialKey struct{}

// CallerRuntimeCredential is the invoking caller's own platform credential and,
// when the caller is inside one, its managed Conversation and the registered
// operation that made this call. It is handed only to
// this deployment's Function runtime, so a Function backing a logic property
// reads BKN as the caller who asked for it, and to a registered business relay
// reached through an OpenAPI toolbox, which acts in business systems as that
// caller. It never authorizes the proxied
// execution itself: that still runs as the knowledge network's proxy account.
type CallerRuntimeCredential struct {
	Authorization          string
	ApplicationPrincipalID string
	ConversationID         string
	InteractionID          string
	ParentOperationID      string
}

// WithCallerRuntimeCredential attaches the caller's credential captured from
// the inbound request. A blank credential attaches nothing.
func WithCallerRuntimeCredential(ctx context.Context, credential CallerRuntimeCredential) context.Context {
	if credential.Authorization == "" {
		return ctx
	}
	return context.WithValue(ctx, callerRuntimeCredentialKey{}, credential)
}

// CallerRuntimeCredentialFromContext returns the captured caller credential.
func CallerRuntimeCredentialFromContext(ctx context.Context) (CallerRuntimeCredential, bool) {
	if ctx == nil {
		return CallerRuntimeCredential{}, false
	}
	credential, ok := ctx.Value(callerRuntimeCredentialKey{}).(CallerRuntimeCredential)
	return credential, ok && credential.Authorization != ""
}

// KnowledgeNetworkProxyAccess loads the authoritative proxy mapping from BKN.
type KnowledgeNetworkProxyAccess interface {
	ResolveKnowledgeNetworkProxy(ctx context.Context, binding TrustedProxyBinding) (*KnowledgeNetworkProxyAccount, error)
}

// ProxyContextResolver validates the mapping state and constructs a trusted
// dual-principal context for one published binding.
type ProxyContextResolver interface {
	Resolve(ctx context.Context, binding TrustedProxyBinding) (*TrustedProxyContext, error)
}
