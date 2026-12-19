// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permission

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

const permissionRequestTimeoutSeconds = 5

type permissionAccess struct {
	baseURL    string
	httpClient rest.HTTPClient
}

func NewPermissionAccess(appSetting *common.AppSetting) interfaces.PermissionAccess {
	return newPermissionAccess(appSetting)
}

func newPermissionAccess(appSetting *common.AppSetting) *permissionAccess {
	baseURL := ""
	if appSetting != nil {
		baseURL = strings.TrimRight(strings.TrimSpace(appSetting.BknSafeURL), "/")
	}
	return &permissionAccess{
		baseURL: baseURL,
		httpClient: rest.NewHTTPClientWithOptions(rest.HttpClientOptions{
			TimeOut: permissionRequestTimeoutSeconds,
		}),
	}
}

func (pa *permissionAccess) FilterResources(ctx context.Context,
	request interfaces.PermissionFilterRequest) (interfaces.PermissionFilterResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "FilterQueryResources")
	defer span.End()

	var response interfaces.PermissionFilterResponse
	endpoint, err := pa.resourceFilterEndpoint()
	if err != nil {
		return response, err
	}

	respCode, body, err := pa.httpClient.PostNoUnmarshal(ctx, endpoint, map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}, request)
	if err != nil {
		return response, fmt.Errorf("call bkn-safe resource-filter: %w", err)
	}
	if respCode != http.StatusOK {
		return response, fmt.Errorf("bkn-safe resource-filter returned status %d", respCode)
	}
	if len(body) == 0 {
		return response, fmt.Errorf("bkn-safe resource-filter returned an empty response")
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("decode bkn-safe resource-filter response: %w", err)
	}
	if response.Resources == nil {
		return response, fmt.Errorf("bkn-safe resource-filter response omitted resources")
	}
	return response, nil
}

func (pa *permissionAccess) CheckPermissions(ctx context.Context,
	request interfaces.PermissionChecksRequest) (interfaces.PermissionChecksResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CheckPermissions")
	defer span.End()

	var response interfaces.PermissionChecksResponse
	endpoint, err := pa.endpoint("/api/safe/v1/authz/checks")
	if err != nil {
		return response, err
	}
	respCode, body, err := pa.httpClient.PostNoUnmarshal(ctx, endpoint, map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}, request)
	if err != nil {
		return response, fmt.Errorf("call bkn-safe checks: %w", err)
	}
	if respCode != http.StatusOK {
		return response, fmt.Errorf("bkn-safe checks returned status %d", respCode)
	}
	if len(body) == 0 {
		return response, fmt.Errorf("bkn-safe checks returned an empty response")
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("decode bkn-safe checks response: %w", err)
	}
	if response.Results == nil {
		return response, fmt.Errorf("bkn-safe checks response omitted results")
	}
	return response, nil
}

func (pa *permissionAccess) ResolvePropertyLevels(ctx context.Context,
	request interfaces.PropertyLevelsRequest) (interfaces.PropertyLevelsResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ResolvePropertyLevels")
	defer span.End()

	var response interfaces.PropertyLevelsResponse
	endpoint, err := pa.endpoint("/api/safe/v1/authz/property-levels")
	if err != nil {
		return response, err
	}
	respCode, body, err := pa.httpClient.PostNoUnmarshal(ctx, endpoint, map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}, request)
	if err != nil {
		return response, fmt.Errorf("call bkn-safe property-levels: %w", err)
	}
	if respCode != http.StatusOK {
		return response, fmt.Errorf("bkn-safe property-levels returned status %d", respCode)
	}
	if len(body) == 0 {
		return response, fmt.Errorf("bkn-safe property-levels returned an empty response")
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("decode bkn-safe property-levels response: %w", err)
	}
	if response.Entries == nil {
		return response, fmt.Errorf("bkn-safe property-levels response omitted entries")
	}
	return response, nil
}

func (pa *permissionAccess) ResolveRowFilters(ctx context.Context,
	request interfaces.RowFiltersRequest) (interfaces.RowFiltersResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ResolveRowFilters")
	defer span.End()

	var response interfaces.RowFiltersResponse
	endpoint, err := pa.endpoint("/api/safe/v1/authz/row-filters")
	if err != nil {
		return response, err
	}
	respCode, body, err := pa.httpClient.PostNoUnmarshal(ctx, endpoint, map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}, request)
	if err != nil {
		return response, fmt.Errorf("call bkn-safe row-filters: %w", err)
	}
	if respCode != http.StatusOK {
		return response, fmt.Errorf("bkn-safe row-filters returned status %d", respCode)
	}
	if len(body) == 0 {
		return response, fmt.Errorf("bkn-safe row-filters returned an empty response")
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("decode bkn-safe row-filters response: %w", err)
	}
	if response.Entries == nil {
		return response, fmt.Errorf("bkn-safe row-filters response omitted entries")
	}
	return response, nil
}

func (pa *permissionAccess) resourceFilterEndpoint() (string, error) {
	return pa.endpoint("/api/safe/v1/authz/resource-filter")
}

func (pa *permissionAccess) endpoint(path string) (string, error) {
	if pa == nil || pa.httpClient == nil {
		return "", fmt.Errorf("bkn-safe permission client is not configured")
	}
	parsed, err := url.Parse(pa.baseURL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("BKN_SAFE_BASE_URL is missing or invalid")
	}
	return pa.baseURL + path, nil
}

// NewDataPermissionsAccess shares the Safe HTTP configuration with the existing
// permission adapters while keeping their public contracts compatible.
func NewDataPermissionsAccess(appSetting *common.AppSetting) interfaces.DataPermissionsAccess {
	return newPermissionAccess(appSetting)
}

func (pa *permissionAccess) ResolveDataPermissions(ctx context.Context, request interfaces.DataPermissionsRequest) (interfaces.DataPermissionsResponse, error) {
	var response interfaces.DataPermissionsResponse
	endpoint, err := pa.endpoint("/api/safe/v1/authz/data-permissions")
	if err != nil {
		return response, err
	}
	status, body, err := pa.httpClient.PostNoUnmarshal(ctx, endpoint, map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}, request)
	if err != nil {
		return response, fmt.Errorf("call bkn-safe data-permissions: %w", err)
	}
	if status == http.StatusConflict {
		return response, &DataPermissionConflictError{}
	}
	if status != http.StatusOK {
		return response, fmt.Errorf("bkn-safe data-permissions returned status %d", status)
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return response, fmt.Errorf("decode data permission decision: %w", err)
	}
	return response, nil
}

type DataPermissionConflictError struct{}

func (*DataPermissionConflictError) Error() string {
	return "data permission decision or model version changed"
}
