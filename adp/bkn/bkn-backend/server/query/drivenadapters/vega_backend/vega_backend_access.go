// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	bkninterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// vegaBackendAccess reads resources, and writes the rows of datasets, through
// bkn-backend's Vega client. It decides who each call goes out as and what a
// refusal tells the caller.
type vegaBackendAccess struct {
	vega bkninterfaces.VegaBackendAccess
}

// NewVegaBackendAccess reads resources through vega.
func NewVegaBackendAccess(vega bkninterfaces.VegaBackendAccess) interfaces.VegaBackendAccess {
	return &vegaBackendAccess{vega: vega}
}

// readsAsCaller reports whether a data call runs with the caller's own identity instead of
// the knowledge network proxy: the query, or the action being executed, is on the draft or a
// history version, and no proxy context was attached. A proxy context always wins, so a call
// that carries one is never downgraded to the caller path by accident.
func readsAsCaller(ctx context.Context) bool {
	if _, ok := interfaces.TrustedProxyContextFromContext(ctx); ok {
		return false
	}
	return interfaces.KNVersionPinFromContext(ctx).UsesCallerIdentity() ||
		interfaces.CallerIdentityExecutionFromContext(ctx)
}

// callerHeaders are the headers of a read made as the caller: the ordinary internal Vega
// API checks the caller's own permission on the resource.
func callerHeaders(ctx context.Context) (map[string]string, error) {
	caller, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if !ok || caller.ID == "" || caller.Type == "" {
		return nil, fmt.Errorf("request caller is unavailable")
	}
	return common.MergeTraceHeadersForChildOperation(ctx, map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   caller.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: caller.Type,
	}, "vega.resource.query", 1), nil
}

func (v *vegaBackendAccess) buildProxyHeaders(
	ctx context.Context, resourceID, operation string,
) (map[string]string, error) {
	proxy, ok := interfaces.TrustedProxyContextFromContext(ctx)
	if !ok || proxy.Proxy.ID == "" || proxy.Proxy.Type != interfaces.ProxyAccountTypeApp ||
		proxy.Caller.ID == "" || proxy.Caller.Type == "" || proxy.ProxyVersion <= 0 {
		return nil, fmt.Errorf("trusted proxy context is missing or incomplete")
	}
	binding := proxy.Binding
	if binding.TargetType != interfaces.ProxyTargetTypeResource ||
		binding.TargetID != resourceID || binding.Operation != operation ||
		binding.KNID == "" || binding.ChildType == "" || binding.ChildID == "" {
		return nil, fmt.Errorf("resource does not match the trusted published binding")
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:              interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:         proxy.Caller.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE:       proxy.Caller.Type,
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID:   proxy.Proxy.ID,
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE: proxy.Proxy.Type,
	}
	return common.MergeTraceHeadersForChildOperation(ctx, headers, "vega.resource.proxy.query", 1), nil
}

// identity is who a read of resourceID for operation goes out as: the caller
// when readsAsCaller, otherwise the trusted proxy bound to that resource and
// operation.
func (v *vegaBackendAccess) identity(ctx context.Context, resourceID, operation string) bkninterfaces.VegaIdentity {
	if readsAsCaller(ctx) {
		return bkninterfaces.VegaIdentity{Headers: callerHeaders}
	}
	return bkninterfaces.VegaIdentity{Proxy: true, Headers: func(ctx context.Context) (map[string]string, error) {
		return v.buildProxyHeaders(ctx, resourceID, operation)
	}}
}

func (v *vegaBackendAccess) GetResourceSchema(ctx context.Context,
	resourceID string) (*interfaces.ResourceSchemaResponse, error) {
	operation := interfaces.PermissionOperationViewDetail
	// A data read that needs the schema of what it reads asks under its own binding.
	if proxy, ok := interfaces.TrustedProxyContextFromContext(ctx); ok &&
		proxy.Binding.Operation == interfaces.PermissionOperationQueryData {
		operation = interfaces.PermissionOperationQueryData
	}
	var response interfaces.ResourceSchemaResponse
	err := v.vega.GetResourceSchemaAs(ctx, resourceID, operation, v.identity(ctx, resourceID, operation), &response)
	if refusal, ok := errors.AsType[*bkninterfaces.VegaRefusal](err); ok {
		return nil, interfaces.NewVegaDownstreamError(refusal.StatusCode, "")
	}
	if err != nil {
		return nil, err
	}
	if response.SchemaDefinition == nil {
		response.SchemaDefinition = []map[string]any{}
	}
	return &response, nil
}

func (v *vegaBackendAccess) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	as := v.identity(ctx, resourceID, interfaces.PermissionOperationQueryData)
	response, err := v.vega.QueryResourceDataAs(ctx, resourceID, normalizeResourceDataQueryParams(params), as)
	if err != nil {
		return nil, disclosedRefusal(err)
	}
	return response, nil
}

// WriteDatasetRow writes the whole row docID of a dataset.
func (v *vegaBackendAccess) WriteDatasetRow(ctx context.Context, resourceID, docID string, row map[string]any) error {
	as := v.identity(ctx, resourceID, interfaces.PermissionOperationDataWrite)
	return disclosedRefusal(v.vega.WriteDatasetDocumentAs(ctx, resourceID, docID, row, as))
}

// DeleteDatasetRow deletes the row docID of a dataset.
func (v *vegaBackendAccess) DeleteDatasetRow(ctx context.Context, resourceID, docID string) error {
	as := v.identity(ctx, resourceID, interfaces.PermissionOperationDataWrite)
	return disclosedRefusal(v.vega.DeleteDatasetDocumentAs(ctx, resourceID, docID, as))
}

// disclosedRefusal is what the caller may learn of a failed call. Restricted
// proxy responses may contain resource or catalog identifiers.
func disclosedRefusal(err error) error {
	refusal, ok := errors.AsType[*bkninterfaces.VegaRefusal](err)
	if !ok {
		return err
	}
	downstream := interfaces.NewVegaDownstreamError(refusal.StatusCode, string(refusal.Body))
	if !downstream.CanExposeQueryClientMessage() {
		return interfaces.NewVegaDownstreamError(refusal.StatusCode, "")
	}
	if refusal.StatusCode == http.StatusConflict {
		return &interfaces.VegaDownstreamError{
			StatusCode: refusal.StatusCode, ErrorCode: downstream.ErrorCode, Details: downstream.ClientMessage(),
		}
	}
	return downstream
}

// CloseResourceDataCursor releases a scan session as the original caller.
func (v *vegaBackendAccess) CloseResourceDataCursor(ctx context.Context, cursor string) error {
	return v.vega.CloseResourceDataCursorAs(ctx, cursor, bkninterfaces.VegaIdentity{Headers: callerHeaders})
}

// normalizeResourceDataQueryParams applies the default paging mode without
// changing the caller-owned request.
func normalizeResourceDataQueryParams(params *interfaces.ResourceDataQueryParams) *interfaces.ResourceDataQueryParams {
	if params == nil {
		return &interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{Mode: interfaces.ResourceDataPagingModeSingle},
		}
	}
	request := *params
	if request.Paging.Cursor == "" && request.Paging.Mode == "" {
		request.Paging.Mode = interfaces.ResourceDataPagingModeSingle
	}
	return &request
}
