// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package ontology_manager

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

var (
	omAccessOnce sync.Once
	omAccess     interfaces.OntologyManagerAccess
)

type ontologyManagerAccess struct {
	appSetting         *common.AppSetting
	ontologyManagerUrl string
	httpClient         rest.HTTPClient
}

func NewOntologyManagerAccess(appSetting *common.AppSetting) interfaces.OntologyManagerAccess {
	omAccessOnce.Do(func() {
		omAccess = &ontologyManagerAccess{
			appSetting:         appSetting,
			ontologyManagerUrl: appSetting.BKNBackendUrl,
			httpClient:         newVersionAwareHTTPClient(),
		}
	})
	return omAccess
}

func (oma *ontologyManagerAccess) WithMetricExecutionModelAccess(ctx context.Context, knID string) context.Context {
	return interfaces.WithMetricExecutionModelAccess(ctx, knID)
}

// Get object type information.
func (oma *ontologyManagerAccess) GetObjectType(ctx context.Context, knID string, branch string, otID string) (interfaces.ObjectType, bool, error) {

	httpUrl := fmt.Sprintf("%s/%s/object-types/%s?branch=%s", oma.ontologyManagerUrl, knID, otID, branch) + versionQuery(ctx)
	// When the HTTP client sends a request, RoundTrip uses transport; at this point the transport is otelhttp.NewTransport.
	// otelhttp.NewTransport injects the propagator during RoundTrip, that is, t.propagators.Inject.
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 ontology-manager 获取对象类信息")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	var (
		respCode int
		result   []byte
		err      error
	)

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}
	if interfaces.UsesMetricExecutionModelAccess(ctx, knID, branch) {
		headers["X-Bkn-Model-Purpose"] = "metric-execution"
	}
	// Add a request handler to httpClient that supports context parameters.
	respCode, result, err = oma.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)

	var emptyObjectType interfaces.ObjectType
	if err != nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get object type request failed: %v", err), err)

		return emptyObjectType, false, fmt.Errorf("get request method failed: %w", err)
	}

	if respCode == http.StatusNotFound {
		if versionErr := versionRefusal(ctx, result); versionErr != nil {
			return emptyObjectType, false, versionErr
		}
		logger.Errorf("object type %s not exists", otID)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, fmt.Sprintf("Metric model [%s] not found", otID))

		return emptyObjectType, false, nil
	}

	if respCode != http.StatusOK {

		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {

			// Add trace attributes for the exception.
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal BaesError failed")
			// Log the exception.
			otellog.LogError(ctx, fmt.Sprintf("Unmalshal BaesError failed: %v", err), err)

			return emptyObjectType, false, err
		}
		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed, baseError)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get object type failed: %v", httpErr), httpErr)

		// Preserve the status-bearing error so the authorization layer can keep a
		// caller denial as 401/403 instead of presenting it as a dependency outage.
		return emptyObjectType, false, httpErr
	}

	if result == nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, "Http response body is null")

		return emptyObjectType, false, nil
	}

	// Process the response result.
	// var objectTypes []interfaces.ObjectType
	var response struct {
		ObjectTypes []interfaces.ObjectType `json:"entries"`
	}

	if err = jsoncodec.Unmarshal(result, &response); err != nil {

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal object type info failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Unmalshal object type info failed: %v", err), err)

		return emptyObjectType, false, err
	}

	if len(response.ObjectTypes) == 0 {
		return emptyObjectType, false, nil
	}

	// Add trace attributes for success.
	oteltrace.AddHttpAttrs4Ok(span, respCode)

	return response.ObjectTypes[0], true, nil
}

// GetObjectMetricExecutionContext loads one immutable object-metric version
// together with its complete, version-pinned dependency closure. The internal
// bkn-backend endpoint performs metric query_data authorization for the caller.
func (oma *ontologyManagerAccess) GetObjectMetricExecutionContext(ctx context.Context, knID string, branch string,
	metricID string, version int) (*interfaces.ObjectMetricExecutionContextV1, error) {

	httpURL := fmt.Sprintf("%s/%s/object-metrics/%s/execution-context?branch=%s&version=%d",
		oma.ontologyManagerUrl, knID, metricID, branch, version) + versionQuery(ctx)
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "Get object metric execution context")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl: httpURL, HttpMethod: http.MethodGet, HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}
	respCode, result, err := oma.httpClient.GetNoUnmarshal(ctx, httpURL, nil, headers)
	if err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "HTTP GET failed")
		return nil, fmt.Errorf("get object metric execution context: %w", err)
	}
	if respCode != http.StatusOK {
		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(result, &baseError); err != nil {
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal BaseError failed")
			return nil, err
		}
		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_Metric_InternalError_QueryFailed, baseError)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "HTTP status is not 200")
		return nil, httpErr
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("object metric execution context response is empty")
	}
	var executionContext interfaces.ObjectMetricExecutionContextV1
	if err := jsoncodec.Unmarshal(result, &executionContext); err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal execution context failed")
		return nil, err
	}
	if executionContext.Root == nil || executionContext.Root.Definition.ID != metricID ||
		executionContext.Root.Definition.Version != version {
		return nil, fmt.Errorf("object metric execution context does not match requested version")
	}
	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &executionContext, nil
}

// RunCypher runs a read-only Cypher statement as the account in ctx.
// API: POST /in/v1/knowledge-networks/{kn_id}/cypher-queries
func (oma *ontologyManagerAccess) RunCypher(ctx context.Context, knID string, branch string,
	query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {

	httpURL := fmt.Sprintf("%s/%s/cypher-queries?branch=%s", oma.ontologyManagerUrl, knID, branch) + versionQuery(ctx)
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "Run a Cypher query in bkn-backend")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl: httpURL, HttpMethod: http.MethodPost, HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}
	// Encoded here so that json.Number values go as they were written.
	body, err := json.Marshal(query)
	if err != nil {
		return nil, fmt.Errorf("run cypher query: encode the request: %w", err)
	}
	respCode, result, err := oma.httpClient.PostNoUnmarshal(ctx, httpURL, headers, body)
	if err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "HTTP POST failed")
		return nil, fmt.Errorf("run cypher query: %w", err)
	}
	if respCode != http.StatusOK {
		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(result, &baseError); err != nil {
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal BaseError failed")
			return nil, fmt.Errorf("run cypher query: status %d", respCode)
		}
		// A 400 is bkn-backend refusing the statement or a value bound into it: the caller's error.
		code := oerrors.OntologyQuery_ObjectType_InternalError_EvaluateLogicPropertyFailed
		if respCode == http.StatusBadRequest {
			code = oerrors.OntologyQuery_ObjectType_InvalidParameter
		}
		httpErr := newOntologyManagerError(ctx, respCode, code, baseError)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "HTTP status is not 200")
		return nil, httpErr
	}
	var response interfaces.CypherQueryResult
	if err := jsoncodec.Unmarshal(result, &response); err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmarshal cypher result failed")
		return nil, fmt.Errorf("run cypher query: decode result: %w", err)
	}
	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return &response, nil
}

func (oma *ontologyManagerAccess) GetRelationTypePathsBaseOnSource(ctx context.Context, knID string,
	branch string, query interfaces.PathsQueryBaseOnSource) ([]interfaces.RelationTypePath, error) {

	url := fmt.Sprintf("%s/%s/relation-type-paths?branch=%s", oma.ontologyManagerUrl, knID, branch) + versionQuery(ctx)

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 ontology-manager 获取关系类路径信息")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         url,
		HttpMethod:      http.MethodPost,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:           interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_METHOD_OVERRIDE: http.MethodGet,
		interfaces.HTTP_HEADER_ACCOUNT_ID:      accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE:    accountInfo.Type,
	}

	start := time.Now().UnixMilli()
	respCode, result, err := oma.httpClient.PostNoUnmarshal(ctx, url, headers, query)
	logger.Debugf("post [%s] with headers[%v] finished, request is [%v] response code is [%d],  error is [%v], 耗时: %dms",
		url, headers, query, respCode, err, time.Now().UnixMilli()-start)

	if err != nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get relation type paths request failed: %v", err), err)

		return nil, fmt.Errorf("get request method failed: %w", err)
	}

	if respCode != http.StatusOK {

		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {

			// Add trace attributes for the exception.
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal BaesError failed")
			// Log the exception.
			otellog.LogError(ctx, fmt.Sprintf("Unmalshal BaesError failed: %v", err), err)

			return nil, err
		}

		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, baseError)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get relation type paths failed: %v", httpErr), httpErr)

		// Keep the structured HTTP error in the chain so authorization callers can
		// distinguish an upstream 401/403 from an unavailable dependency.
		return nil, fmt.Errorf("get relation type paths failed: %w", httpErr)
	}

	if result == nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, "Http response body is null")

		return nil, nil
	}

	// Process the response result.
	// var typePaths []interfaces.RelationTypePath
	var response struct {
		TypePaths []interfaces.RelationTypePath `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &response); err != nil {

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal object type info failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Unmalshal relation type paths info failed: %v", err), err)

		return nil, err
	}

	if len(response.TypePaths) == 0 {
		return nil, nil
	}

	// Convert relation type mappings here.
	for i := range response.TypePaths {
		// Generate path IDs with simple numbers; they only need to be unique within the current query for later path quotas.
		response.TypePaths[i].ID = i
		for j := range response.TypePaths[i].TypeEdges {
			if err := decodeRelationTypeMappingRules(&response.TypePaths[i].TypeEdges[j].RelationType); err != nil {
				return nil, err
			}
		}
	}

	// Add trace attributes for success.
	oteltrace.AddHttpAttrs4Ok(span, respCode)

	return response.TypePaths, nil
}

func decodeRelationTypeMappingRules(relationType *interfaces.RelationType) error {
	if relationType == nil || relationType.MappingRules == nil {
		return nil
	}
	jsonData, err := jsoncodec.Marshal(relationType.MappingRules)
	if err != nil {
		return fmt.Errorf("derived Config Marshal error: %s", err.Error())
	}
	switch relationType.Type {
	case interfaces.RELATION_TYPE_DIRECT:
		var directMapping []interfaces.Mapping
		if err := jsoncodec.Unmarshal(jsonData, &directMapping); err != nil {
			return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
		}
		relationType.MappingRules = directMapping
		return nil
	case interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN:
		var filteredCrossJoin interfaces.FilteredCrossJoinMapping
		if err := jsoncodec.Unmarshal(jsonData, &filteredCrossJoin); err != nil {
			return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
		}
		relationType.MappingRules = &filteredCrossJoin
		return nil
	}
	if _, typed := relationType.MappingRules.(*interfaces.InDirectMapping); typed {
		return nil
	}
	if _, typed := relationType.MappingRules.(interfaces.InDirectMapping); typed {
		return nil
	}
	raw, isMap := relationType.MappingRules.(map[string]any)
	if !isMap {
		return nil
	}
	if _, indirect := raw["backing_data_source"]; !indirect {
		return nil
	}
	var indirectMapping interfaces.InDirectMapping
	if err := jsoncodec.Unmarshal(jsonData, &indirectMapping); err != nil {
		return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
	}
	relationType.MappingRules = &indirectMapping
	return nil
}

func (oma *ontologyManagerAccess) GetRelationType(ctx context.Context, knID string,
	branch string, rtID string) (interfaces.RelationType, bool, error) {

	httpUrl := fmt.Sprintf("%s/%s/relation-types/%s?branch=%s", oma.ontologyManagerUrl, knID, rtID, branch) + versionQuery(ctx)
	// When the HTTP client sends a request, RoundTrip uses transport; at this point the transport is otelhttp.NewTransport.
	// otelhttp.NewTransport injects the propagator during RoundTrip, that is, t.propagators.Inject.
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 ontology-manager 获取关系类信息")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	var (
		respCode int
		result   []byte
		err      error
	)

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}
	if interfaces.UsesMetricExecutionModelAccess(ctx, knID, branch) {
		headers["X-Bkn-Model-Purpose"] = "metric-execution"
	}
	// Add a request handler to httpClient that supports context parameters.
	respCode, result, err = oma.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)

	var emptyRelationType interfaces.RelationType
	if err != nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get relation type request failed: %v", err), err)

		return emptyRelationType, false, fmt.Errorf("get request method failed: %w", err)
	}

	if respCode == http.StatusNotFound {
		if versionErr := versionRefusal(ctx, result); versionErr != nil {
			return emptyRelationType, false, versionErr
		}
		logger.Errorf("relation type %s not exists", rtID)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, fmt.Sprintf("relation type [%s] not found", rtID))

		return emptyRelationType, false, nil
	}

	if respCode != http.StatusOK {

		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {

			// Add trace attributes for the exception.
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal BaesError failed")
			// Log the exception.
			otellog.LogError(ctx, fmt.Sprintf("Unmalshal BaesError failed: %v", err), err)

			return emptyRelationType, false, err
		}

		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, baseError)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get relation type failed: %v", httpErr), httpErr)

		return emptyRelationType, false, fmt.Errorf("get relation type failed: %w", httpErr)
	}

	if result == nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, "Http response body is null")

		return emptyRelationType, false, nil
	}

	// Process the response result.
	// var relationTypes []interfaces.RelationType
	var response struct {
		RelationTypes []interfaces.RelationType `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &response); err != nil {

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal relation type info failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Unmalshal relation type info failed: %v", err), err)

		return emptyRelationType, false, err
	}

	if len(response.RelationTypes) == 0 {
		return emptyRelationType, false, nil
	}

	if err := decodeRelationTypeMappingRules(&response.RelationTypes[0]); err != nil {
		return emptyRelationType, false, err
	}

	// Add trace attributes for success.
	oteltrace.AddHttpAttrs4Ok(span, respCode)

	return response.RelationTypes[0], true, nil
}

func (oma *ontologyManagerAccess) ListRelationTypes(ctx context.Context, knID string,
	branch string, query interfaces.RelationTypesQuery) ([]interfaces.RelationType, error) {

	httpUrl := fmt.Sprintf("%s/%s/relation-types?branch=%s&limit=-1", oma.ontologyManagerUrl, knID, branch) + versionQuery(ctx)

	// Support querying multiple object type IDs.
	if len(query.SourceObjectTypeIDs) > 0 {
		for _, otID := range query.SourceObjectTypeIDs {
			httpUrl += fmt.Sprintf("&source_object_type_id=%s", otID)
		}
	}

	if len(query.TargetObjectTypeIDs) > 0 {
		for _, otID := range query.TargetObjectTypeIDs {
			httpUrl += fmt.Sprintf("&target_object_type_id=%s", otID)
		}
	}

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 ontology-manager 获取关系类列表")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	var (
		respCode int
		result   []byte
		err      error
	)

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}

	respCode, result, err = oma.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)
	logger.Debugf("get [%s] with headers[%v] finished,response code is [%d],  error is [%v]",
		httpUrl, headers, respCode, err)

	if err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		otellog.LogError(ctx, fmt.Sprintf("List relation types request failed: %v", err), err)
		return nil, fmt.Errorf("get request method failed: %w", err)
	}

	if respCode != http.StatusOK {

		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal BaseError failed")
			otellog.LogError(ctx, fmt.Sprintf("Unmalshal BaseError failed: %v", err), err)
			return nil, err
		}

		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, baseError)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		otellog.LogError(ctx, fmt.Sprintf("List relation types failed: %v", httpErr), httpErr)
		return nil, fmt.Errorf("list relation types failed: %w", httpErr)
	}

	if result == nil {
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		otellog.LogWarn(ctx, "Http response body is null")
		return []interfaces.RelationType{}, nil
	}

	var response struct {
		RelationTypes []interfaces.RelationType `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &response); err != nil {
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal relation types info failed")
		otellog.LogError(ctx, fmt.Sprintf("Unmalshal relation types info failed: %v", err), err)
		return nil, err
	}

	if len(response.RelationTypes) == 0 {
		return []interfaces.RelationType{}, nil
	}

	// Convert MappingRules for each relation type.
	for i := range response.RelationTypes {
		if err := decodeRelationTypeMappingRules(&response.RelationTypes[i]); err != nil {
			return nil, err
		}
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return response.RelationTypes, nil
}

func (oma *ontologyManagerAccess) GetActionType(ctx context.Context, knID string,
	branch string, atID string) (interfaces.ActionType, map[string]any, bool, error) {

	httpUrl := fmt.Sprintf("%s/%s/action-types/%s?branch=%s", oma.ontologyManagerUrl, knID, atID, branch) + versionQuery(ctx)
	// When the HTTP client sends a request, RoundTrip uses transport; at this point the transport is otelhttp.NewTransport.
	// otelhttp.NewTransport injects the propagator during RoundTrip, that is, t.propagators.Inject.
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 ontology-manager 获取行动类信息")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	var (
		respCode int
		result   []byte
		err      error
	)

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}
	// Add a request handler to httpClient that supports context parameters.
	respCode, result, err = oma.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)

	var emptyActionType interfaces.ActionType
	if err != nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get action type request failed: %v", err), err)

		return emptyActionType, nil, false, fmt.Errorf("get request method failed: %w", err)
	}

	if respCode == http.StatusNotFound {
		if versionErr := versionRefusal(ctx, result); versionErr != nil {
			return emptyActionType, nil, false, versionErr
		}
		logger.Errorf("action type %s not exists", atID)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, fmt.Sprintf("action type [%s] not found", atID))

		return emptyActionType, nil, false, nil
	}

	if respCode != http.StatusOK {

		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {

			// Add trace attributes for the exception.
			oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal BaesError failed")
			// Log the exception.
			otellog.LogError(ctx, fmt.Sprintf("Unmalshal BaesError failed: %v", err), err)

			return emptyActionType, nil, false, err
		}

		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_ActionType_InternalError_GetActionTypesByIDFailed, baseError)

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http status is not 200")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Get action type failed: %v", httpErr), httpErr)

		return emptyActionType, nil, false, fmt.Errorf("get action type failed: %w", httpErr)
	}

	if result == nil {
		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		// Log that the model does not exist.
		otellog.LogWarn(ctx, "Http response body is null")

		return emptyActionType, nil, false, nil
	}

	// Handle the returned result by parsing it into a struct.
	var response struct {
		ActionTypes []interfaces.ActionType `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &response); err != nil {

		// Add trace attributes for the exception.
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Unmalshal action type info failed")
		// Log the exception.
		otellog.LogError(ctx, fmt.Sprintf("Unmalshal action type info failed: %v", err), err)

		return emptyActionType, nil, false, err
	}

	if len(response.ActionTypes) == 0 {
		return emptyActionType, nil, false, nil
	}

	// Also parse the raw JSON into map[string]any to keep the full data.
	var rawResponse struct {
		Entries []map[string]any `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &rawResponse); err != nil {
		logger.Errorf("unmalshal raw action type info failed: %v\n", err)
		// Still return the parsed struct, but leave raw data as nil.
		oteltrace.AddHttpAttrs4Ok(span, respCode)
		return response.ActionTypes[0], nil, true, nil
	}

	var rawActionType map[string]any
	if len(rawResponse.Entries) > 0 {
		rawActionType = rawResponse.Entries[0]
	}

	// Add trace attributes for success.
	oteltrace.AddHttpAttrs4Ok(span, respCode)

	return response.ActionTypes[0], rawActionType, true, nil
}

// GetRiskTypesByIDs fetches risk types by ID in batch through the bkn-backend internal API.
func (oma *ontologyManagerAccess) GetRiskTypesByIDs(ctx context.Context, knID string, branch string, riskTypeIDs []string) ([]interfaces.RiskType, error) {
	if len(riskTypeIDs) == 0 {
		return []interfaces.RiskType{}, nil
	}

	idsStr := strings.Join(riskTypeIDs, ",")
	httpUrl := fmt.Sprintf("%s/%s/risk-types?risk_type_ids=%s&branch=%s", oma.ontologyManagerUrl, knID, idsStr, branch) + versionQuery(ctx)

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "请求 bkn-backend 获取风险类")
	oteltrace.AddAttrs4InternalHttp(span, oteltrace.TraceAttrs{
		HttpUrl:         httpUrl,
		HttpMethod:      http.MethodGet,
		HttpContentType: rest.ContentTypeJson,
	})
	defer span.End()

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   accountInfo.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: accountInfo.Type,
	}

	respCode, result, err := oma.httpClient.GetNoUnmarshal(ctx, httpUrl, nil, headers)
	if err != nil {
		logger.Errorf("GetRiskTypesByIDs request failed: %v", err)
		oteltrace.AddHttpAttrs4Error(span, respCode, "InternalError", "Http Get Failed")
		return nil, fmt.Errorf("get risk types failed: %w", err)
	}

	if respCode != http.StatusOK {
		logger.Errorf("GetRiskTypesByIDs failed: %v", result)
		var baseError httperrors.BaseError
		if err = jsoncodec.Unmarshal(result, &baseError); err != nil {
			return nil, fmt.Errorf("decode risk types error response: %w", err)
		}
		httpErr := newOntologyManagerError(ctx, respCode, oerrors.OntologyQuery_RiskType_InternalError_GetRiskTypesByIDsFailed, baseError)
		return nil, fmt.Errorf("get risk types failed: %w", httpErr)
	}

	var response struct {
		Entries []interfaces.RiskType `json:"entries"`
	}
	if err = jsoncodec.Unmarshal(result, &response); err != nil {
		logger.Errorf("Unmarshal risk types failed: %v", err)
		return nil, fmt.Errorf("unmarshal risk types failed: %w", err)
	}

	oteltrace.AddHttpAttrs4Ok(span, respCode)
	return response.Entries, nil
}

// newOntologyManagerError keeps dependency details under a locally owned error.
// Authentication and permission refusals must not use an internal-failure message.
// versionRefusal returns bkn-backend's refusal when a 404 is about the requested version (it does
// not exist) rather than about the definition, so the caller is not told the definition is missing.
func versionRefusal(ctx context.Context, body []byte) *httperrors.HTTPError {
	var baseError httperrors.BaseError
	if len(body) == 0 || jsoncodec.Unmarshal(body, &baseError) != nil || !oerrors.IsPassThroughKNVersionError(baseError.ErrorCode) {
		return nil
	}
	return httperrors.NewHTTPError(ctx, http.StatusNotFound, baseError.ErrorCode)
}

func newOntologyManagerError(ctx context.Context, status int, code string, source httperrors.BaseError) *httperrors.HTTPError {
	// A refusal about the requested version keeps bkn-backend's code, so the caller sees why.
	if oerrors.IsPassThroughKNVersionError(source.ErrorCode) {
		return httperrors.NewHTTPError(ctx, status, source.ErrorCode)
	}
	switch status {
	case http.StatusUnauthorized:
		code = httperrors.PublicError_Unauthorized
	case http.StatusForbidden:
		code = httperrors.PublicError_Forbidden
	}
	return httperrors.NewHTTPError(ctx, status, code).WithErrorDetails(source)
}
