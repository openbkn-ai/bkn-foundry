// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
	appSetting *common.AppSetting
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

// NewVegaBackendAccess creates a new vega-backend access instance
func NewVegaBackendAccess(appSetting *common.AppSetting) interfaces.VegaBackendAccess {
	vbAccessOnce.Do(func() {
		vbAccess = &vegaBackendAccess{
			appSetting: appSetting,
			httpClient: common.NewHTTPClient(),
			baseUrl:    appSetting.VegaBackendUrl,
		}
	})

	return vbAccess
}

func (vba *vegaBackendAccess) buildHeaders(ctx context.Context) map[string]string {
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}

	// accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
		headers[interfaces.HTTP_HEADER_ACCOUNT_ID] = accountInfo.ID
		headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE] = accountInfo.Type
	} else {
		headers[interfaces.HTTP_HEADER_ACCOUNT_ID] = interfaces.ADMIN_ACCOUNT_ID
		headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE] = interfaces.ADMIN_ACCOUNT_TYPE
	}

	return headers
}

func (vba *vegaBackendAccess) buildDatasetDataHeaders(ctx context.Context, datasetID string) map[string]string {
	headers := vba.buildHeaders(ctx)
	if datasetID == interfaces.BKN_DATASET_ID {
		if accountInfo, ok := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo); ok && accountInfo.ID != "" {
			headers[interfaces.HTTP_HEADER_BKN_CALLER_ID] = accountInfo.ID
		}
		// The concept dataset requires administrator access. The separate caller
		// header is used only for cursor quota accounting in Vega.
		headers[interfaces.HTTP_HEADER_ACCOUNT_ID] = interfaces.ADMIN_ACCOUNT_ID
		headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE] = interfaces.ADMIN_ACCOUNT_TYPE
	}
	return headers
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

	headers := vba.buildHeaders(ctx)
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

	headers := vba.buildHeaders(ctx)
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

	headers := vba.buildHeaders(ctx)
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
func (vba *vegaBackendAccess) GetResourcesByIDs(ctx context.Context, ids []string) ([]*interfaces.VegaResource, error) {
	return vba.getResourcesByIDs(ctx, "GetResourcesByIDs", nil, ids)
}

// GetResourcesByIDsAs is GetResourcesByIDs made as an explicit account, such as a knowledge network's
// managed proxy, rather than the account in the context. Vega authorizes the whole batch against that
// account. There is no fallback: an incomplete account fails before any request is made.
func (vba *vegaBackendAccess) GetResourcesByIDsAs(ctx context.Context, account interfaces.AccountInfo,
	ids []string) ([]*interfaces.VegaResource, error) {
	if strings.TrimSpace(account.ID) == "" || strings.TrimSpace(account.Type) == "" {
		return nil, fmt.Errorf("GetResourcesByIDsAs requires an explicit account")
	}
	return vba.getResourcesByIDs(ctx, "GetResourcesByIDsAs", &account, ids)
}

// getResourcesByIDs reads ids with ignore_missing, as the given account or, when it is nil, as the
// account in the context.
func (vba *vegaBackendAccess) getResourcesByIDs(ctx context.Context, operation string,
	account *interfaces.AccountInfo, ids []string) ([]*interfaces.VegaResource, error) {
	if len(ids) == 0 {
		return []*interfaces.VegaResource{}, nil
	}
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get resources by IDs")
	defer span.End()

	span.SetAttributes(attr.Key("resource_count").Int(len(ids)))

	escaped := make([]string, len(ids))
	for i, id := range ids {
		escaped[i] = url.PathEscape(id)
	}
	httpUrl := fmt.Sprintf("%s/resources/%s", vba.baseUrl, strings.Join(escaped, ","))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})

	headers := vba.buildHeaders(ctx)
	if account != nil {
		headers[interfaces.HTTP_HEADER_ACCOUNT_ID] = account.ID
		headers[interfaces.HTTP_HEADER_ACCOUNT_TYPE] = account.Type
	}
	respCode, respData, err := vba.httpClient.GetNoUnmarshal(ctx, httpUrl,
		url.Values{"ignore_missing": []string{"true"}}, headers)
	logger.Debugf("%s finished, response code is [%d], %s", operation, respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, operation+" http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http get resources by IDs failed")
		return nil, fmt.Errorf("vega dependency request failed")
	}

	if respCode != http.StatusOK {
		err := &interfaces.VegaStatusError{Operation: operation, HTTPStatus: respCode}
		common.LogSafeError(ctx, operation+" failed", err)
		logger.Debugf("%s response: %s", operation, common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var resourceData struct {
		Entries []*interfaces.VegaResource `json:"entries"`
	}
	if err := json.Unmarshal([]byte(respData), &resourceData); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal "+operation+" response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal GetResourcesByIDs response failed")
		return nil, fmt.Errorf("failed to unmarshal %s response: %v", operation, err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return resourceData.Entries, nil
}

// GetResourceSchema reads only the schema required by strict model validation.
// A resolved historical delegator from bkn-safe takes precedence over the
// current editor, and Vega rechecks the exact declared operation.
func (vba *vegaBackendAccess) GetResourceSchema(ctx context.Context, id, operation string) (*interfaces.VegaResource, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Get resource schema")
	defer span.End()

	if id == "" || (operation != interfaces.OPERATION_TYPE_VIEW_DETAIL && operation != interfaces.OPERATION_TYPE_QUERY_DATA) {
		return nil, interfaces.NewDependencyError("vega", "get_resource_schema",
			interfaces.DependencyInvalidBinding, 0)
	}

	httpURL := fmt.Sprintf("%s/resources/%s/schema", vba.baseUrl, url.PathEscape(id))
	params := url.Values{"operation": []string{operation}}
	account := interfaces.AccountInfo{}
	if resolvedAccount, ok := interfaces.VerifiedDependencyAccount(ctx, "resource", id, operation); ok {
		account = resolvedAccount
	} else if interfaces.HasVerifiedDependencySources(ctx) {
		return nil, interfaces.NewDependencyError("vega", "get_resource_schema",
			interfaces.DependencyInvalidResponse, 0)
	} else if value := ctx.Value(interfaces.ACCOUNT_INFO_KEY); value != nil {
		account, _ = value.(interfaces.AccountInfo)
	}
	if account.ID == "" || account.Type == "" {
		return nil, interfaces.NewDependencyError("vega", "get_resource_schema",
			interfaces.DependencyForbidden, http.StatusForbidden)
	}
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   account.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: account.Type,
	}

	respCode, respData, err := vba.httpClient.GetNoUnmarshal(ctx, httpURL, params, headers)
	logger.Debugf("GetResourceSchema finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))
	if err != nil {
		common.LogSafeError(ctx, "GetResourceSchema request failed", err)
		kind := interfaces.DependencyTransportKind(err)
		return nil, interfaces.NewDependencyError("vega", "get_resource_schema", kind, respCode)
	}

	kind := dependencyKindForStatus(respCode)
	if kind != "" {
		logger.Debugf("GetResourceSchema response: %s", common.SafeTextSummary("response", string(respData)))
		return nil, interfaces.NewDependencyError("vega", "get_resource_schema", kind, respCode)
	}

	var payload struct {
		ID               string                  `json:"id"`
		Name             string                  `json:"name"`
		Category         string                  `json:"category"`
		SchemaDefinition *[]*interfaces.Property `json:"schema_definition"`
	}
	if err := jsoncodec.Unmarshal(respData, &payload); err != nil || payload.ID != id ||
		payload.Name == "" || payload.SchemaDefinition == nil {
		invalidErr := interfaces.NewDependencyError("vega", "get_resource_schema",
			interfaces.DependencyInvalidResponse, respCode)
		if err != nil {
			common.LogSafeError(ctx, "GetResourceSchema response was invalid", err)
		} else {
			common.LogSafeError(ctx, "GetResourceSchema response was invalid", invalidErr)
		}
		return nil, invalidErr
	}
	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &interfaces.VegaResource{
		ID: payload.ID, Name: payload.Name, Category: payload.Category, SchemaDefinition: *payload.SchemaDefinition,
	}, nil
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

	headers := vba.buildHeaders(ctx)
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

	headers := vba.buildHeaders(ctx)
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

func (vba *vegaBackendAccess) DeleteDatasetDocumentByID(ctx context.Context, datasetID string, docID string) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Delete dataset document by ID")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))
	span.SetAttributes(attr.Key("doc_id").String(docID))

	httpUrl := fmt.Sprintf("%s/resources/%s/data/%s", vba.baseUrl, url.PathEscape(datasetID), url.PathEscape(docID))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:    httpUrl,
		HttpMethod: http.MethodDelete,
	})

	headers := vba.buildDatasetDataHeaders(ctx, datasetID)
	respCode, respData, err := vba.httpClient.DeleteNoUnmarshal(ctx, httpUrl, headers)
	logger.Debugf("DeleteDatasetDocumentByID finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		common.LogSafeError(ctx, "DeleteDatasetDocumentByID http request failed", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http delete dataset document by ID failed")
		return fmt.Errorf("vega dependency request failed")
	}

	// Whole-network deletion is replayable. A document already absent from the
	// index is the desired result, not a reason to strand the business row.
	if respCode != http.StatusNoContent && respCode != http.StatusOK && respCode != http.StatusNotFound {
		err := fmt.Errorf("DeleteDatasetDocumentByID returned HTTP %d", respCode)
		common.LogSafeError(ctx, "DeleteDatasetDocumentByID failed", err)
		logger.Debugf("DeleteDatasetDocumentByID response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 204, 200 or 404")
		return err
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return nil
}

func (vba *vegaBackendAccess) DeleteDatasetDocumentsByQuery(ctx context.Context, datasetID string, filterCondition map[string]any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Delete dataset documents by query")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))

	httpUrl := fmt.Sprintf("%s/resources/%s/data", vba.baseUrl, url.PathEscape(datasetID))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	reqBody := map[string]any{
		"filter_condition": filterCondition,
	}

	headers := vba.buildDatasetDataHeaders(ctx, datasetID)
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

// GetData retrieves data from a Vega resource.
func (vba *vegaBackendAccess) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Query dataset data")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(resourceID))

	httpUrl := fmt.Sprintf("%s/resources/%s/data", vba.baseUrl, url.PathEscape(resourceID))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})

	request, err := resourceDataQueryRequest(params)
	if err != nil {
		return nil, err
	}
	headers := vba.buildDatasetDataHeaders(ctx, resourceID)
	headers[oteltrace.HTTP_HEADER_METHOD_OVERRIDE] = http.MethodGet
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, request)
	logger.Debugf("QueryDatasetData finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		safeErr := fmt.Errorf("vega dependency request failed")
		common.LogSafeError(ctx, "QueryDatasetData failed: "+common.SafeErrorSummary(err), safeErr)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http query dataset data failed")
		return nil, safeErr
	}

	if respCode != http.StatusOK {
		err := fmt.Errorf("QueryDatasetData returned HTTP %d", respCode)
		common.LogSafeError(ctx, "QueryDatasetData failed", err)
		logger.Debugf("QueryDatasetData response: %s", common.SafeTextSummary("response", string(respData)))
		if respCode == http.StatusBadRequest {
			var failure httperrors.BaseError
			if jsoncodec.Unmarshal(respData, &failure) == nil {
				switch failure.ErrorCode {
				case "VegaBackend.Query.InvalidParameter",
					"VegaBackend.Query.InvalidParameter.OutputField":
					oteltrace.AddHttpAttrs4Error(span, respCode, failure.ErrorCode, "Vega rejected resource query parameters")
					detail, _ := failure.ErrorDetails.(string)
					return nil, &interfaces.VegaResourceQueryParameterError{PublicDetails: detail}
				}
			}
		}
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var response interfaces.DatasetQueryResponse
	// Dynamic resource fields must keep their original JSON number representation.
	if err := jsoncodec.Unmarshal(respData, &response); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal QueryDatasetData response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal QueryDatasetData response failed")
		return nil, fmt.Errorf("failed to unmarshal QueryDatasetData response: %v", err)
	}
	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &response, nil
}

func (vba *vegaBackendAccess) QueryResourceDataAs(ctx context.Context, account interfaces.AccountInfo,
	resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Query resource data as account")
	defer span.End()

	if account.ID == "" || account.Type == "" {
		err := fmt.Errorf("resource data query requires an account to run under, none given")
		common.LogSafeError(ctx, "QueryResourceDataAs refused: account missing", err)
		oteltrace.AddHttpAttrs4Error(span, 0, "InternalError", "Resource data query without an account")
		return nil, err
	}
	request, err := resourceDataQueryRequest(params)
	if err != nil {
		return nil, err
	}

	httpUrl := fmt.Sprintf("%s/resources/%s/data", vba.baseUrl, url.PathEscape(resourceID))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:          interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:     account.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE:   account.Type,
		oteltrace.HTTP_HEADER_METHOD_OVERRIDE: http.MethodGet,
	}
	respCode, respData, err := vba.httpClient.PostNoUnmarshal(ctx, httpUrl, headers, request)
	logger.Debugf("QueryResourceDataAs finished, response code is [%d], %s", respCode, common.SafeErrorSummary(err))

	if err != nil {
		// The filter carries the caller's values, so it never reaches the
		// caller's error; only the summary goes to the log.
		safeErr := interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyTransportKind(err), respCode)
		common.LogSafeError(ctx, "QueryResourceDataAs failed: "+common.SafeErrorSummary(err), safeErr)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http resource data query failed")
		return nil, safeErr
	}
	if respCode != http.StatusOK {
		err := interfaces.NewDependencyError("vega", "resource_data", dependencyKindForStatus(respCode), respCode)
		common.LogSafeError(ctx, fmt.Sprintf("QueryResourceDataAs returned HTTP %d", respCode), err)
		logger.Debugf("QueryResourceDataAs response: %s", common.SafeTextSummary("response", string(respData)))
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		return nil, err
	}

	var response interfaces.DatasetQueryResponse
	// Dynamic resource fields must keep their original JSON number representation.
	if err := jsoncodec.Unmarshal(respData, &response); err != nil {
		common.LogSafeError(ctx, "Failed to unmarshal QueryResourceDataAs response", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal resource data response failed")
		return nil, interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyInvalidResponse, respCode)
	}
	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &response, nil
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

func (vba *vegaBackendAccess) WriteDatasetDocument(ctx context.Context, datasetID, docID string, document map[string]any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Write dataset document")
	defer span.End()

	span.SetAttributes(attr.Key("dataset_id").String(datasetID))
	httpURL := fmt.Sprintf("%s/resources/%s/data/%s", vba.baseUrl, url.PathEscape(datasetID), url.PathEscape(docID))
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpURL,
		HttpMethod:      http.MethodPut,
		HttpContentType: rest.ContentTypeJson,
	})

	respCode, respData, err := vba.httpClient.PutNoUnmarshal(ctx, httpURL,
		vba.buildDatasetDataHeaders(ctx, datasetID), document)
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

// buildUserHeaders is buildHeaders without the admin fallback.
//
// buildHeaders substitutes the admin account when the context carries no
// identity, which suits the modelling calls that own it. Raw query cannot use
// that: vega checks view_detail on every resource the statement references,
// against whoever the headers name. Falling back to admin would authorize the
// read as the platform rather than as the caller, disabling that check without
// any signal. Missing identity is a bug in the calling path, so it fails here.
func (vba *vegaBackendAccess) buildUserHeaders(ctx context.Context) (map[string]string, error) {
	value := ctx.Value(interfaces.ACCOUNT_INFO_KEY)
	if value == nil {
		return nil, fmt.Errorf("raw query requires the caller's identity, none in context")
	}
	accountInfo, ok := value.(interfaces.AccountInfo)
	if !ok || accountInfo.ID == "" {
		return nil, fmt.Errorf("raw query requires the caller's identity, none in context")
	}

	return map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}, nil
}

// RawQuery runs a read-only SQL statement through vega-backend under the
// caller's own identity.
func (vba *vegaBackendAccess) RawQuery(ctx context.Context, req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Vega raw query")
	defer span.End()

	headers, err := vba.buildUserHeaders(ctx)
	if err != nil {
		// The message stays static: the adapter package must not put error text
		// into a log line, and this one is already known to be about identity.
		common.LogSafeError(ctx, "RawQuery refused: caller identity missing", err)
		oteltrace.AddHttpAttrs4Error(span, 0, "InternalError", "Raw query without caller identity")
		return nil, err
	}
	return vba.rawQuery(ctx, span, headers, req)
}

// RawQueryAs runs a read-only SQL statement through the same vega-backend
// route as RawQuery, under an account the calling service names rather than
// the one in the context.
//
// vega-backend authorizes whoever the x-account-* headers name, so the
// account decides what the statement may read. An incomplete one is a bug in
// the calling path, and it is refused here rather than falling back to the
// context's identity or the admin account.
func (vba *vegaBackendAccess) RawQueryAs(ctx context.Context, account interfaces.AccountInfo,
	req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "driven layer: Vega raw query as account")
	defer span.End()

	if account.ID == "" || account.Type == "" {
		err := fmt.Errorf("raw query requires an account to run under, none given")
		common.LogSafeError(ctx, "RawQueryAs refused: account missing", err)
		oteltrace.AddHttpAttrs4Error(span, 0, "InternalError", "Raw query without an account")
		return nil, err
	}
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   account.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: account.Type,
	}
	return vba.rawQuery(ctx, span, headers, req)
}

// rawQuery sends one raw query under the given headers and reads its result.
// A non-success answer comes back as a DependencyError carrying only the
// status, so a caller can tell a forbidden read from a failed one without
// anything from the response body -- which may quote the statement, and with
// it physical table and column names -- leaving this adapter.
func (vba *vegaBackendAccess) rawQuery(ctx context.Context, span trace.Span, headers map[string]string,
	req *interfaces.RawQueryRequest) (*interfaces.RawQueryResponse, error) {
	if req == nil || req.Query == "" {
		return nil, fmt.Errorf("raw query statement is required")
	}
	if req.QueryFormat == "" {
		req.QueryFormat = interfaces.VEGA_QUERY_FORMAT_SQL
	}

	httpUrl := fmt.Sprintf("%s/resources/query", vba.baseUrl)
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
		kind := dependencyKindForStatus(respCode)
		if rawQuerySourceUnsupported(respCode, respData) {
			kind = interfaces.DependencyUnsupportedSource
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
