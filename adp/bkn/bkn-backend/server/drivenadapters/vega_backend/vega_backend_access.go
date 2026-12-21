// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

var (
	vbAccessOnce sync.Once
	vbAccess     interfaces.VegaBackendAccess
)

type vegaBackendAccess struct {
	httpClient rest.HTTPClient
	baseUrl    string
	// now reads the clock a raw query is timed with; nil is the wall clock.
	now func() time.Time
}

func (vba *vegaBackendAccess) clock() time.Time {
	if vba.now != nil {
		return vba.now()
	}
	return time.Now()
}

// NewVegaBackendAccess returns the process's vega-backend client.
func NewVegaBackendAccess(appSetting *common.AppSetting) interfaces.VegaBackendAccess {
	vbAccessOnce.Do(func() {
		vbAccess = New(appSetting.VegaBackendUrl, common.NewHTTPClient())
	})
	return vbAccess
}

// New creates a vega-backend client that sends through httpClient.
func New(baseURL string, httpClient rest.HTTPClient) interfaces.VegaBackendAccess {
	return &vegaBackendAccess{httpClient: httpClient, baseUrl: baseURL}
}

func (vba *vegaBackendAccess) buildHeaders(ctx context.Context, isProxyReq bool) (map[string]string, error) {
	account, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if !ok || strings.TrimSpace(account.ID) == "" || strings.TrimSpace(account.Type) == "" {
		return nil, interfaces.NewDependencyError("vega", "caller_identity", interfaces.DependencyForbidden, http.StatusForbidden)
	}
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   account.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: account.Type,
	}
	if !isProxyReq {
		return headers, nil
	}
	proxy, ok := interfaces.ProxyAccountFromContext(ctx)
	if !ok || strings.TrimSpace(proxy.ID) == "" || strings.TrimSpace(proxy.Type) == "" {
		return nil, interfaces.NewDependencyError("vega", "proxy_identity", interfaces.DependencyForbidden, http.StatusForbidden)
	}
	headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID] = proxy.ID
	headers[interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE] = proxy.Type
	return headers, nil
}

func (vba *vegaBackendAccess) resourceBaseURL(isProxyReq bool) string {
	if isProxyReq {
		return vba.baseUrl + "/proxy/resources"
	}
	return vba.baseUrl + "/resources"
}

func (vba *vegaBackendAccess) resourceDataURL(resourceID string, isProxyReq bool) string {
	return fmt.Sprintf("%s/%s/data", vba.resourceBaseURL(isProxyReq), url.PathEscape(resourceID))
}

func (vba *vegaBackendAccess) GetCatalogByID(ctx context.Context, id string) (*interfaces.Catalog, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get catalog by ID")
	defer span.End()

	span.SetAttributes(attr.Key("catalog_id").String(id))

	httpUrl := fmt.Sprintf("%s/catalogs/%s", vba.baseUrl, url.PathEscape(id))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})

	headers, err := vba.buildHeaders(ctx, false)
	if err != nil {
		return nil, err
	}
	respCode, respData, err := vba.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)
	logger.Debugf("GetCatalogByID finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "GetCatalogByID http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http get catalog by ID failed")
		return nil, fmt.Errorf("vega dependency request failed")
	}

	if respCode == http.StatusNotFound {
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		return nil, nil
	}

	if respCode != http.StatusOK {
		err := fmt.Errorf("GetCatalogByID returned HTTP %d", respCode)
		common.LogSafeError(ctx, "GetCatalogByID failed", err)
		logger.Debugf("GetCatalogByID response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var catalog interfaces.Catalog
	if err := json.Unmarshal([]byte(respData), &catalog); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal GetCatalogByID response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal GetCatalogByID response failed")
		return nil, fmt.Errorf("failed to unmarshal GetCatalogByID response: %v", err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &catalog, nil
}

func (vba *vegaBackendAccess) CreateCatalog(ctx context.Context, req *interfaces.CatalogRequest) (*interfaces.Catalog, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Create catalog")
	defer span.End()

	span.SetAttributes(attr.Key("catalog_name").String(req.Name))

	httpUrl := fmt.Sprintf("%s/catalogs", vba.baseUrl)
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	headers, err := vba.buildHeaders(ctx, false)
	if err != nil {
		return nil, err
	}
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, req)
	logger.Debugf("CreateCatalog finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "CreateCatalog http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http create catalog failed")
		return nil, fmt.Errorf("vega dependency request failed")
	}

	if respCode != http.StatusCreated && respCode != http.StatusOK {
		err := fmt.Errorf("CreateCatalog returned HTTP %d", respCode)
		common.LogSafeError(ctx, "CreateCatalog failed", err)
		logger.Debugf("CreateCatalog response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 201 or 200")
		return nil, err
	}

	var catalog interfaces.Catalog
	if err := json.Unmarshal([]byte(respData), &catalog); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal CreateCatalog response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal CreateCatalog response failed")
		return nil, fmt.Errorf("failed to unmarshal CreateCatalog response: %v", err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &catalog, nil
}

func (vba *vegaBackendAccess) GetResourceByID(ctx context.Context, id string) (*interfaces.VegaResource, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get resource by ID")
	defer span.End()

	span.SetAttributes(attr.Key("resource_id").String(id))

	httpUrl := fmt.Sprintf("%s/resources/%s", vba.baseUrl, url.PathEscape(id))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})

	headers, err := vba.buildHeaders(ctx, false)
	if err != nil {
		return nil, err
	}
	respCode, respData, err := vba.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)
	logger.Debugf("GetResourceByID finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "GetResourceByID http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http get resource by ID failed")
		return nil, fmt.Errorf("vega dependency request failed")
	}

	if respCode == http.StatusNotFound {
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		return nil, nil
	}

	if respCode != http.StatusOK {
		err := &interfaces.VegaStatusError{Operation: "GetResourceByID", HTTPStatus: respCode}
		common.LogSafeError(ctx, "GetResourceByID failed", err)
		logger.Debugf("GetResourceByID response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var resourceData struct {
		Entries []*interfaces.VegaResource `json:"entries"`
	}
	if err := json.Unmarshal([]byte(respData), &resourceData); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal GetResourceByID response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal GetResourceByID response failed")
		return nil, fmt.Errorf("failed to unmarshal GetResourceByID response: %v", err)
	}

	if len(resourceData.Entries) == 0 {
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		return nil, nil
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return resourceData.Entries[0], nil
}

// GetResourcesByIDs reads several resources in one request. Ids that do not exist are left out of the
// result rather than failing the request (ignore_missing), so callers detect them by absence. Vega
// still refuses the whole batch when the caller may not view any one of them.
func (vba *vegaBackendAccess) GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*interfaces.VegaResource, error) {
	if len(ids) == 0 && !isProxyReq {
		return []*interfaces.VegaResource{}, nil
	}
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get resources by IDs")
	defer span.End()
	span.SetAttributes(attr.Key("resource_count").Int(len(ids)))

	headers, err := vba.buildHeaders(ctx, isProxyReq)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []*interfaces.VegaResource{}, nil
	}
	escaped := make([]string, len(ids))
	for i, id := range ids {
		escaped[i] = url.PathEscape(id)
	}
	httpUrl := fmt.Sprintf("%s/%s", vba.resourceBaseURL(isProxyReq), strings.Join(escaped, ","))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})

	respCode, respData, err := vba.httpClient.GetNoUnmarshal(ctx, httpUrl,
		url.Values{"ignore_missing": []string{"true"}}, headers)
	logger.Debugf("GetResourcesByIDs finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "GetResourcesByIDs http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http get resources by IDs failed")
		return nil, fmt.Errorf("vega dependency request failed")
	}

	if respCode != http.StatusOK {
		err := &interfaces.VegaStatusError{Operation: "GetResourcesByIDs", HTTPStatus: respCode}
		common.LogSafeError(ctx, "GetResourcesByIDs failed", err)
		logger.Debugf("GetResourcesByIDs response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var resourceData struct {
		Entries []*interfaces.VegaResource `json:"entries"`
	}
	if err := json.Unmarshal([]byte(respData), &resourceData); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal GetResourcesByIDs response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal GetResourcesByIDs response failed")
		return nil, fmt.Errorf("failed to unmarshal GetResourcesByIDs response: %v", err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return resourceData.Entries, nil
}

// GetResourceSchema reads the schema using the caller and optional proxy from
// ctx. Vega rechecks permission for the exact declared operation.
func (vba *vegaBackendAccess) GetResourceSchema(ctx context.Context, id, operation string, isProxyReq bool) (*interfaces.VegaResource, error) {
	failed := func(kind interfaces.DependencyErrorKind, status int) error {
		return interfaces.NewDependencyError("vega", "get_resource_schema", kind, status)
	}
	if id == "" || (operation != interfaces.OPERATION_TYPE_VIEW_DETAIL && operation != interfaces.OPERATION_TYPE_QUERY_DATA) {
		return nil, failed(interfaces.DependencyInvalidBinding, 0)
	}
	as := interfaces.VegaIdentity{Proxy: isProxyReq, Headers: func(ctx context.Context) (map[string]string, error) {
		headers, err := vba.buildHeaders(ctx, isProxyReq)
		if err != nil {
			return nil, failed(interfaces.DependencyForbidden, http.StatusForbidden)
		}
		return headers, nil
	}}
	var payload struct {
		ID               string                  `json:"id"`
		Name             string                  `json:"name"`
		Category         string                  `json:"category"`
		SchemaDefinition *[]*interfaces.Property `json:"schema_definition"`
	}
	if err := vba.GetResourceSchemaAs(ctx, id, operation, as, &payload); err != nil {
		return nil, dependencyError("get_resource_schema", err)
	}
	if payload.ID != id || payload.Name == "" || payload.SchemaDefinition == nil {
		invalidErr := failed(interfaces.DependencyInvalidResponse, http.StatusOK)
		common.LogSafeError(ctx, "GetResourceSchema response was invalid", invalidErr)
		return nil, invalidErr
	}
	return &interfaces.VegaResource{
		ID: payload.ID, Name: payload.Name, Category: payload.Category, SchemaDefinition: *payload.SchemaDefinition,
	}, nil
}

// GetResourceSchemaAs reads a resource schema as `as` and decodes Vega's
// answer into schema.
func (vba *vegaBackendAccess) GetResourceSchemaAs(ctx context.Context, id, operation string, as interfaces.VegaIdentity, schema any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get resource schema")
	defer span.End()

	httpURL := fmt.Sprintf("%s/%s/schema", vba.resourceBaseURL(as.Proxy), url.PathEscape(id))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{HttpUrl: httpURL, HttpMethod: http.MethodGet})
	return vba.read(ctx, span, "get_resource_schema", as, func(headers map[string]string) (int, []byte, error) {
		return vba.httpClient.GetNoUnmarshal(ctx, httpURL, url.Values{"operation": []string{operation}}, headers)
	}, schema, http.StatusOK)
}

// identity is who this module's own resource reads go out as: the caller in
// ctx, plus the proxy in ctx when isProxyReq.
func (vba *vegaBackendAccess) identity(isProxyReq bool) interfaces.VegaIdentity {
	return interfaces.VegaIdentity{Proxy: isProxyReq, Headers: func(ctx context.Context) (map[string]string, error) {
		return vba.buildHeaders(ctx, isProxyReq)
	}}
}

// read sends one resource read as `as` inside span and decodes Vega's answer
// into out when out is not nil. Vega answering a status outside accept comes
// back as a *interfaces.VegaRefusal and a request that got no answer as a
// *transportFailure.
func (vba *vegaBackendAccess) read(ctx context.Context, span trace.Span, operation string, as interfaces.VegaIdentity,
	send func(headers map[string]string) (int, []byte, error), out any, accept ...int) error {
	headers, err := as.Headers(ctx)
	if err != nil {
		return err
	}
	status, body, err := send(headers)
	logger.Debugf("vega %s finished, response code is [%d], %s", operation, status, common.SafeErrorSummary(err))
	if err != nil {
		common.LogSafeError(ctx, "vega "+operation+" request failed", err)
		oteltrace.AddHttpAttrs4Error(span, status, "InternalError", "Http request failed")
		return &transportFailure{error: err, status: status}
	}
	if !slices.Contains(accept, status) {
		refusal := &interfaces.VegaRefusal{StatusCode: status, Body: body}
		common.LogSafeError(ctx, "vega "+operation+" failed", refusal)
		logger.Debugf("vega %s response: %s", operation, common.SafeTextSummary("response", string(body)))
		oteltrace.AddHttpAttrs4Error(span, status, "InternalError", "Http unexpected response status")
		return refusal
	}
	// Dynamic resource fields keep their original JSON number representation.
	if out != nil {
		if err := jsoncodec.Unmarshal(body, out); err != nil {
			common.LogSafeError(ctx, "vega "+operation+" response was invalid", err)
			oteltrace.AddHttpAttrs4Error(span, status, "InternalError", "Unmarshal response failed")
			return interfaces.NewDependencyError("vega", operation, interfaces.DependencyInvalidResponse, status)
		}
	}
	oteltrace.AddHttpAttrs4Ok(span, status)
	return nil
}

// transportFailure is a resource read that got no answer from Vega: the cause
// as is, plus any status that came back before the read failed.
type transportFailure struct {
	error
	status int
}

func (e *transportFailure) Unwrap() error { return e.error }

// dependencyError is a resource read failure as this module hands it out: a
// DependencyError that keeps neither the network cause nor Vega's answer.
func dependencyError(operation string, err error) error {
	if transport, ok := errors.AsType[*transportFailure](err); ok {
		return interfaces.NewDependencyError("vega", operation, interfaces.DependencyTransportKind(transport.error), transport.status)
	}
	if refusal, ok := errors.AsType[*interfaces.VegaRefusal](err); ok {
		return interfaces.NewDependencyError("vega", operation, dependencyKindForStatus(refusal.StatusCode), refusal.StatusCode)
	}
	return err
}

// rawQuerySourceUnsupported reports a raw query refused for where its
// resources live rather than for what it says: a resource outside a SQL data
// source, whose catalog has no SQL connector, or resources in more than one
// data source. Only the error code and the start of its details are read; the
// rest of the body never leaves this adapter.
func rawQuerySourceUnsupported(status int, body []byte) bool {
	var refusal struct {
		ErrorCode    string `json:"error_code"`
		ErrorDetails any    `json:"error_details"`
	}
	if json.Unmarshal(body, &refusal) != nil {
		return false
	}
	switch {
	case status == http.StatusNotImplemented && refusal.ErrorCode == "VegaBackend.Query.MultiCatalogNotSupported":
		return true
	case status == http.StatusBadRequest && refusal.ErrorCode == "VegaBackend.Query.InvalidParameter":
		details, _ := refusal.ErrorDetails.(string)
		return strings.HasPrefix(details, "unsupported connector type")
	default:
		return false
	}
}

// rawQueryUnknownColumn reports a raw query the data source refused for reading
// a column its table does not have. vega-backend answers that and a value the
// source will not take, such as a string compared with a date column, with the
// same code, and tells them apart only by the detail's wording. The column the
// detail may name is not kept: it is the statement's.
func rawQueryUnknownColumn(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	var refusal struct {
		ErrorCode    string `json:"error_code"`
		ErrorDetails any    `json:"error_details"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.ErrorCode != "VegaBackend.Query.InvalidParameter" {
		return false
	}
	details, _ := refusal.ErrorDetails.(string)
	return strings.HasPrefix(details, "query references an unknown column")
}

// rawQueryParameterReason recognizes public Raw Query parameter reasons.
func rawQueryParameterReason(status int, body []byte) interfaces.DependencyErrorKind {
	if status != http.StatusBadRequest && status != http.StatusNotImplemented {
		return ""
	}
	var refusal struct {
		ErrorCode    string          `json:"error_code"`
		ErrorDetails json.RawMessage `json:"error_details"`
		Metadata     struct {
			Reason interfaces.DependencyErrorKind `json:"reason"`
		} `json:"metadata"`
	}
	if json.Unmarshal(body, &refusal) != nil {
		return ""
	}
	switch {
	case status == http.StatusBadRequest && refusal.ErrorCode == "VegaBackend.Query.InvalidParameter" &&
		(refusal.Metadata.Reason == interfaces.DependencyInvalidTemporalFormat ||
			refusal.Metadata.Reason == interfaces.DependencyUnsupportedViewSQLSource):
		return refusal.Metadata.Reason
	case status == http.StatusNotImplemented && refusal.ErrorCode == "VegaBackend.Query.MultiCatalogNotSupported" &&
		refusal.Metadata.Reason == interfaces.DependencyUnsupportedViewSQLSource:
		return refusal.Metadata.Reason
	case status == http.StatusBadRequest && refusal.ErrorCode == "VegaBackend.LogicalView.DefinitionInvalid":
		var details struct {
			Reason interfaces.DependencyErrorKind `json:"reason"`
		}
		if json.Unmarshal(refusal.ErrorDetails, &details) == nil && details.Reason == interfaces.DependencyViewSourceFieldMismatch {
			return details.Reason
		}
	}
	return ""
}

// rawQueryTimedOut reports a raw query vega-backend gave up on at the
// statement's own timeout. vega-backend answers that with the same 500 as any
// other failed statement and nothing in the body tells them apart, so it is
// read off the time the failure took: one that ran the whole query_timeout_sec
// is the statement having been stopped there.
func rawQueryTimedOut(req *interfaces.RawQueryRequest, kind interfaces.DependencyErrorKind, elapsed time.Duration) bool {
	return kind == interfaces.DependencyDownstreamError && req.QueryTimeoutSec > 0 &&
		elapsed >= time.Duration(req.QueryTimeoutSec)*time.Second
}

func dependencyKindForStatus(status int) interfaces.DependencyErrorKind {
	switch status {
	case http.StatusOK:
		return ""
	case http.StatusUnauthorized, http.StatusForbidden:
		return interfaces.DependencyForbidden
	case http.StatusNotFound:
		return interfaces.DependencyNotFound
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return interfaces.DependencyTimeout
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable:
		return interfaces.DependencyUnavailable
	default:
		return interfaces.DependencyDownstreamError
	}
}

func (vba *vegaBackendAccess) CreateResource(ctx context.Context, req *interfaces.VegaResource) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Create resource")
	defer span.End()

	span.SetAttributes(attr.Key("resource_name").String(req.Name))

	httpUrl := fmt.Sprintf("%s/resources", vba.baseUrl)
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	headers, err := vba.buildHeaders(ctx, false)
	if err != nil {
		return err
	}
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, req)
	logger.Debugf("CreateResource finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "CreateResource http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http create resource failed")
		return fmt.Errorf("vega dependency request failed")
	}

	if respCode != http.StatusCreated && respCode != http.StatusOK {
		err := fmt.Errorf("CreateResource returned HTTP %d", respCode)
		common.LogSafeError(ctx, "CreateResource failed", err)
		logger.Errorf("CreateResource failed: response_code=%d, response=%s", respCode, string(respData))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 201 or 200")
		return err
	}

	var resource interfaces.VegaResource
	if err := json.Unmarshal([]byte(respData), &resource); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal CreateResource response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal CreateResource response failed")
		return fmt.Errorf("failed to unmarshal CreateResource response: %v", err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return nil
}

func (vba *vegaBackendAccess) DeleteResource(ctx context.Context, id string) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Delete resource")
	defer span.End()

	span.SetAttributes(attr.Key("resource_id").String(id))

	httpUrl := fmt.Sprintf("%s/resources/%s", vba.baseUrl, url.PathEscape(id))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodDelete,
		HttpContentType: rest.ContentTypeJson,
	})

	headers, err := vba.buildHeaders(ctx, false)
	if err != nil {
		return err
	}
	respCode, respData, err := vba.httpClient.DeleteNoUnmarshal(ctx, httpUrl, headers)
	logger.Debugf("DeleteResource finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "DeleteResource http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http delete resource failed")
		return fmt.Errorf("vega dependency request failed")
	}

	if respCode != http.StatusNoContent && respCode != http.StatusOK {
		err := fmt.Errorf("DeleteResource returned HTTP %d", respCode)
		common.LogSafeError(ctx, "DeleteResource failed", err)
		logger.Debugf("DeleteResource response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 204 or 200")
		return err
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return nil
}

func (vba *vegaBackendAccess) DeleteDatasetDocumentByID(ctx context.Context, datasetID string, docID string, isProxyReq bool) error {
	return vba.deleteDatasetDocuments(ctx, datasetID, url.PathEscape(docID), isProxyReq, false)
}

func (vba *vegaBackendAccess) DeleteDatasetDocumentsByIDs(ctx context.Context, datasetID string, docIDs []string, isProxyReq bool) error {
	if len(docIDs) == 0 {
		return nil
	}
	encodedIDs := make([]string, 0, len(docIDs))
	for _, id := range docIDs {
		// The batch endpoint splits commas and trims whitespace after decoding the path.
		if id == "" || strings.TrimSpace(id) != id || strings.Contains(id, ",") {
			return fmt.Errorf("invalid document ID for Vega batch deletion")
		}
		encodedIDs = append(encodedIDs, url.PathEscape(id))
	}
	return vba.deleteDatasetDocuments(ctx, datasetID, strings.Join(encodedIDs, ","), isProxyReq, true)
}

func (vba *vegaBackendAccess) deleteDatasetDocuments(ctx context.Context, datasetID, encodedIDs string, isProxyReq, ignoreMissing bool) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Delete dataset documents by ID")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))
	if !ignoreMissing {
		docID, _ := url.PathUnescape(encodedIDs)
		span.SetAttributes(attr.Key("doc_id").String(docID))
	}

	headers, err := vba.buildHeaders(ctx, isProxyReq)
	if err != nil {
		return err
	}
	httpUrl := vba.resourceDataURL(datasetID, isProxyReq) + "/" + encodedIDs
	if ignoreMissing {
		httpUrl += "?ignore_missing=true"
	}
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:    httpUrl,
		HttpMethod: http.MethodDelete,
	})

	respCode, respData, err := vba.httpClient.DeleteNoUnmarshal(ctx, httpUrl, headers)
	logger.Debugf("DeleteDatasetDocumentByID finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "DeleteDatasetDocumentByID http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http delete dataset document by ID failed")
		return fmt.Errorf("vega dependency request failed")
	}

	// Whole-network deletion is replayable. A document already absent from the
	// index is the desired result, not a reason to strand the business row.
	if respCode != http.StatusNoContent && respCode != http.StatusOK && (ignoreMissing || respCode != http.StatusNotFound) {
		err := fmt.Errorf("DeleteDatasetDocumentByID returned HTTP %d", respCode)
		common.LogSafeError(ctx, "DeleteDatasetDocumentByID failed", err)
		logger.Debugf("DeleteDatasetDocumentByID response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http unexpected response status")
		return err
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return nil
}

func (vba *vegaBackendAccess) DeleteDatasetDocumentsByQuery(ctx context.Context, datasetID string, filterCondition map[string]any, isProxyReq bool) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Delete dataset documents by query")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))

	headers, err := vba.buildHeaders(ctx, isProxyReq)
	if err != nil {
		return err
	}
	httpUrl := vba.resourceDataURL(datasetID, isProxyReq)
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	reqBody := map[string]any{
		"filter_condition": filterCondition,
	}

	headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE] = http.MethodDelete
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, reqBody)
	logger.Debugf("DeleteDatasetDocumentsByQuery finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		safeErr := fmt.Errorf("vega dependency request failed")
		common.LogSafeError(ctx, "DeleteDatasetDocumentsByQuery failed: "+common.SafeErrorSummary(err), safeErr)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http delete dataset documents by query failed")
		return safeErr
	}

	if respCode != http.StatusNoContent && respCode != http.StatusOK {
		err := fmt.Errorf("DeleteDatasetDocumentsByQuery returned HTTP %d", respCode)
		common.LogSafeError(ctx, "DeleteDatasetDocumentsByQuery failed", err)
		logger.Debugf("DeleteDatasetDocumentsByQuery response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 204 or 200")
		return err
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return nil
}

// QueryResourceData reads through the caller, managed proxy, or concept dataset route.
func (vba *vegaBackendAccess) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams, isProxyReq bool) (*interfaces.DatasetQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Query dataset data")
	defer span.End()

	response, err := vba.queryResourceData(ctx, span, resourceID, params, vba.identity(isProxyReq))
	if refusal, ok := errors.AsType[*interfaces.VegaRefusal](err); ok {
		if parameterErr := resourceQueryParameterError(refusal); parameterErr != nil {
			oteltrace.AddHttpAttrs4Error(span, refusal.StatusCode, parameterErr.ErrorCode, "Vega rejected resource query parameters")
			return nil, parameterErr
		}
	}
	if err != nil {
		return nil, dependencyError("resource_data", err)
	}
	return response, nil
}

// QueryResourceDataAs reads one page of resource data as `as`.
func (vba *vegaBackendAccess) QueryResourceDataAs(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams, as interfaces.VegaIdentity) (*interfaces.DatasetQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Query dataset data")
	defer span.End()
	return vba.queryResourceData(ctx, span, resourceID, params, as)
}

func (vba *vegaBackendAccess) queryResourceData(ctx context.Context, span trace.Span, resourceID string,
	params *interfaces.ResourceDataQueryParams, as interfaces.VegaIdentity) (*interfaces.DatasetQueryResponse, error) {
	span.SetAttributes(attr.Key("dataset_id").String(resourceID))
	request, err := resourceDataQueryRequest(params)
	if err != nil {
		return nil, err
	}
	httpURL := vba.resourceDataURL(resourceID, as.Proxy)
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpURL,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})
	var response interfaces.DatasetQueryResponse
	if err := vba.read(ctx, span, "resource_data", as, func(headers map[string]string) (int, []byte, error) {
		headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE] = http.MethodGet
		return vba.httpClient.PostNoUnmarshal(ctx, httpURL, headers, request)
	}, &response, http.StatusOK); err != nil {
		return nil, err
	}
	return &response, nil
}

// resourceQueryParameterError is a 400 Vega gives for the query's own
// parameters, carrying its public detail; nil for any other refusal.
func resourceQueryParameterError(refusal *interfaces.VegaRefusal) *interfaces.VegaResourceQueryParameterError {
	var failure httperrors.BaseError
	if refusal.StatusCode != http.StatusBadRequest || jsoncodec.Unmarshal(refusal.Body, &failure) != nil {
		return nil
	}
	temporal := failure.Metadata["reason"] == string(interfaces.DependencyInvalidTemporalFormat) &&
		(failure.ErrorCode == "VegaBackend.Resource.InvalidParameter" || failure.ErrorCode == "VegaBackend.Query.InvalidParameter")
	if !temporal && failure.ErrorCode != "VegaBackend.Query.InvalidParameter" &&
		failure.ErrorCode != "VegaBackend.Query.InvalidParameter.OutputField" {
		return nil
	}
	detail, _ := failure.ErrorDetails.(string)
	parameterErr := &interfaces.VegaResourceQueryParameterError{PublicDetails: detail, ErrorCode: failure.ErrorCode}
	if temporal {
		parameterErr.Kind = interfaces.DependencyInvalidTemporalFormat
	}
	return parameterErr
}

func resourceDataQueryRequest(params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryParams, error) {
	if params == nil {
		return nil, fmt.Errorf("resource data query params are required")
	}
	request := *params
	if request.Paging.Cursor == "" && request.Paging.Mode == "" {
		return nil, fmt.Errorf("resource data paging mode or cursor is required")
	}
	return &request, nil
}

// CloseResourceDataCursor releases a cursor through the route that opened it. A
// cursor that has already expired or ended answers 404, which leaves nothing to release.
func (vba *vegaBackendAccess) CloseResourceDataCursor(ctx context.Context, cursor string, isProxyReq bool) error {
	return dependencyError("resource_cursor", vba.CloseResourceDataCursorAs(ctx, cursor, vba.identity(isProxyReq)))
}

// CloseResourceDataCursorAs releases a cursor as `as`, which must be the
// identity and route that opened it.
func (vba *vegaBackendAccess) CloseResourceDataCursorAs(ctx context.Context, cursor string, as interfaces.VegaIdentity) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Close resource data cursor")
	defer span.End()

	cursorsURL := vba.resourceBaseURL(as.Proxy) + "/cursors"
	// The cursor is a bearer handle for the rows behind it; the span names the route only.
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{HttpUrl: cursorsURL, HttpMethod: http.MethodDelete})
	return vba.read(ctx, span, "resource_cursor", as, func(headers map[string]string) (int, []byte, error) {
		return vba.httpClient.DeleteNoUnmarshal(ctx, cursorsURL+"/"+url.PathEscape(cursor), headers)
	}, nil, http.StatusNoContent, http.StatusOK, http.StatusNotFound)
}

func (vba *vegaBackendAccess) WriteDatasetDocument(ctx context.Context, datasetID, docID string, document map[string]any, isProxyReq bool) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Write dataset document")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))
	headers, err := vba.buildHeaders(ctx, isProxyReq)
	if err != nil {
		return err
	}
	httpURL := vba.resourceDataURL(datasetID, isProxyReq) + "/" + url.PathEscape(docID)
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpURL,
		HttpMethod:      http.MethodPut,
		HttpContentType: rest.ContentTypeJson,
	})

	respCode, respData, err := vba.httpClient.PutNoUnmarshal(ctx, httpURL, headers, document)
	logger.Debugf("WriteDatasetDocument finished, document_id is [%s], response code is [%d], %s",
		docID, respCode, common.SafeErrorSummary(err))
	if err != nil {
		safeErr := fmt.Errorf("vega dependency request failed")
		common.LogSafeError(ctx, "WriteDatasetDocument failed: "+common.SafeErrorSummary(err), safeErr)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http replace dataset document failed")
		return safeErr
	}
	if respCode != http.StatusOK {
		err := fmt.Errorf("WriteDatasetDocument returned HTTP %d", respCode)
		common.LogSafeError(ctx, "WriteDatasetDocument failed", err)
		logger.Debugf("WriteDatasetDocument response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return err
	}

	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	return nil
}

func (vba *vegaBackendAccess) RawQuery(ctx context.Context, req *interfaces.RawQueryRequest, isProxyReq bool) (*interfaces.RawQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Vega raw query")
	defer span.End()

	headers, err := vba.buildHeaders(ctx, isProxyReq)
	if err != nil {
		common.LogSafeError(ctx, "RawQuery refused: invalid request identity", err)
		oteltrace.AddHttpAttrs4Error(span, http.StatusForbidden, "Forbidden", "Raw query with an invalid identity")
		return nil, err
	}
	if req == nil || req.Query == "" {
		return nil, fmt.Errorf("raw query statement is required")
	}
	if req.QueryFormat == "" {
		req.QueryFormat = interfaces.VEGA_QUERY_FORMAT_SQL
	}

	httpUrl := vba.resourceBaseURL(isProxyReq) + "/query"
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	started := vba.clock()
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, req)
	elapsed := vba.clock().Sub(started)
	logger.Debugf("RawQuery finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		// The statement carries physical table and column names, so it never
		// reaches the caller; only the summary goes to the log.
		safeErr := interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyTransportKind(err), respCode)
		common.LogSafeError(ctx, "RawQuery failed: "+common.SafeErrorSummary(err), safeErr)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http raw query failed")
		return nil, safeErr
	}

	if respCode != http.StatusOK {
		kind := rawQueryParameterReason(respCode, respData)
		if kind == "" {
			switch {
			case rawQuerySourceUnsupported(respCode, respData):
				kind = interfaces.DependencyUnsupportedSource
			case rawQueryUnknownColumn(respCode, respData):
				kind = interfaces.DependencyUnknownColumn
			default:
				kind = dependencyKindForStatus(respCode)
			}
		}
		if rawQueryTimedOut(req, kind, elapsed) {
			kind = interfaces.DependencyTimeout
		}
		err := interfaces.NewDependencyError("vega", "raw_query", kind, respCode)
		common.LogSafeError(ctx, fmt.Sprintf("RawQuery returned HTTP %d", respCode), err)
		logger.Debugf("RawQuery response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var response interfaces.RawQueryResponse
	// Result values keep their original JSON number representation: an id or a
	// decimal amount must not be narrowed to float64 on the way through.
	if err := jsoncodec.Unmarshal(respData, &response); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal RawQuery response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal RawQuery response failed")
		return nil, interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyInvalidResponse, respCode)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &response, nil
}
