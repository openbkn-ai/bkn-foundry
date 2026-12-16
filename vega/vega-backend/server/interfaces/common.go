// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
)

type contextKey string // Customize the exclusive key type

const (
	CONTENT_TYPE_NAME = "Content-Type"
	CONTENT_TYPE_JSON = "application/json"

	HTTP_HEADER_METHOD_OVERRIDE = "x-http-method-override"
	HTTP_HEADER_ACCOUNT_ID      = "x-account-id"
	HTTP_HEADER_ACCOUNT_TYPE    = "x-account-type"

	X_REQUEST_TOOK = "x-request-took"

	ACCOUNT_INFO_KEY  contextKey = "x-account-info"  // Avoid using string directly
	PROXY_ACCOUNT_KEY contextKey = "x-proxy-account" // Avoid using string directly

	// ADMIN_ACCOUNT_ID is the bkn-safe built-in administrator. Internal Vega
	// catalogs and resources are intentionally visible only to this account.
	ADMIN_ACCOUNT_ID   = "266c6a42-6131-4d62-8f39-853e7093701c"
	ADMIN_ACCOUNT_TYPE = "user"

	NAME_MAX_LENGTH        = 255
	DESCRIPTION_MAX_LENGTH = 1000

	DEFAULT_OFFSET    = "0"
	DEFAULT_LIMIT     = "20"
	DEFAULT_DIRECTION = "DESC"
	DESC_DIRECTION    = "DESC"
	ASC_DIRECTION     = "ASC"
	MIN_OFFSET        = 0
	MIN_LIMIT         = 1
	MAX_LIMIT         = 1000
	NO_LIMIT          = "-1"

	TAG_INVALID_CHARACTER = "/:?\\\"<>|：？‘’“”！《》,#[]{}%&*$^!=.'"
	TAG_MAX_LENGTH        = 40
	TAGS_MAX_NUMBER       = 5
	// Verification of id
	RegexPattern_Builtin_ID    = "^[a-z0-9_][a-z0-9_-]{0,39}$"
	RegexPattern_NonBuiltin_ID = "^[a-z0-9][a-z0-9_-]{0,39}$"

	MODULE_TYPE_CATALOG        = "catalog"
	MODULE_TYPE_RESOURCE       = "resource"
	MODULE_TYPE_CONNECTOR_TYPE = "connector_type"
)

// EntityMetadata holds common identity and descriptive fields for catalogs and resources.
type EntityMetadata struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Tags        []string `json:"tags"`
	Description string   `json:"description"`
}

// AccountInfo represents user/account information.
type AccountInfo struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// WithProxyAccount 将已校验的代理账号写入请求上下文。
func WithProxyAccount(ctx context.Context, proxyAccount AccountInfo) context.Context {
	return context.WithValue(ctx, PROXY_ACCOUNT_KEY, proxyAccount)
}

// ProxyAccountFromContext 返回代理入口设置的账号。
func ProxyAccountFromContext(ctx context.Context) (AccountInfo, bool) {
	proxyAccount, ok := ctx.Value(PROXY_ACCOUNT_KEY).(AccountInfo)
	return proxyAccount, ok
}

// AuthorizationAccount selects the validated read account or the original caller.
func AuthorizationAccount(ctx context.Context) AccountInfo {
	if proxyAccount, ok := ProxyAccountFromContext(ctx); ok {
		return proxyAccount
	}
	account, _ := ctx.Value(ACCOUNT_INFO_KEY).(AccountInfo)
	return account
}

// IsBuiltinAdmin reports whether ctx belongs to the only account allowed to
// access Vega internal catalogs and the resources they contain.
func IsBuiltinAdmin(ctx context.Context) bool {
	return AuthorizationAccount(ctx).ID == ADMIN_ACCOUNT_ID
}

// PaginationQueryParams holds common pagination parameters.
type PaginationQueryParams struct {
	Offset    int    `form:"offset" json:"offset"`
	Limit     int    `form:"limit" json:"limit"`
	Sort      string `form:"sort" json:"sort"`
	Direction string `form:"direction" json:"direction"`
}

// KeyValue represents one named component of an ordered composite value.
// It is shared by sync checkpoints and document identity generation.
type KeyValue struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}
