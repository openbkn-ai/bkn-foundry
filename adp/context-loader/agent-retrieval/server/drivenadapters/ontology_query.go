// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"context"
	"crypto/sha256"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type ontologyQueryClient struct {
	logger     interfaces.Logger
	baseURL    string
	httpClient interfaces.HTTPClient
	// channel, when set, tells bkn-backend which channel the instance, subgraph and logic-property
	// queries come through, so the network's settings for that channel apply.
	channel string
}

// channelMCP marks the queries agents run: bkn-backend applies the network's MCP query
// settings to them, such as reading the data sources instead of the local index.
const channelMCP = "mcp"

var (
	ontologyQueryOnce sync.Once
	ontologyQuery     interfaces.DrivenOntologyQuery

	mcpOntologyQueryOnce sync.Once
	mcpOntologyQuery     interfaces.DrivenOntologyQuery
)

const (
	// https://{host}:{port}/api/ontology-query/in/v1/knowledge-networks/:kn_id/object-types/:ot_id
	//
	// Query parameters are assembled with url.Values at call time rather than baked
	// into this format string: the set is no longer fixed (exclude_system_properties
	// repeats, ignore_local_index is conditional), and ot_id reaches us straight
	// from an agent, so an unescaped "?" or "&" in it would smuggle parameters into
	// the downstream request — so it is escaped at call time.
	queryObjectInstancesURI  = "/in/v1/knowledge-networks/%s/object-types/%s"
	queryObjectTypeSchemaURI = "/in/v1/knowledge-networks/%s/object-types/%s/schema"
	// https://{host}:{port}/api/ontology-query/in/v1/knowledge-networks/:kn_id/object-types/:ot_id/properties
	queryLogicPropertiesURI = "/in/v1/knowledge-networks/%s/object-types/%s/properties"
	// https://{host}:{port}/api/ontology-query/in/v1/knowledge-networks/:kn_id/subgraph
	queryInstanceSubgraphURI = "/in/v1/knowledge-networks/%s/subgraph"
)

func metricBranch(branch string) string {
	if branch = strings.TrimSpace(branch); branch != "" {
		return branch
	}
	return "main"
}

// NewOntologyQueryAccess creates an OntologyQueryAccess.
func NewOntologyQueryAccess() interfaces.DrivenOntologyQuery {
	ontologyQueryOnce.Do(func() {
		configLoader := config.NewConfigLoader()
		ontologyQuery = &ontologyQueryClient{
			logger:     configLoader.GetLogger(),
			baseURL:    configLoader.OntologyQuery.BuildURL("/api/ontology-query"),
			httpClient: newKnVersionClient(rest.NewHTTPClient()),
		}
	})
	return ontologyQuery
}

// NewMCPOntologyQueryAccess creates the client for the instance queries agents run: it marks
// them channel=mcp, so the network's MCP query settings apply to them.
func NewMCPOntologyQueryAccess() interfaces.DrivenOntologyQuery {
	mcpOntologyQueryOnce.Do(func() {
		configLoader := config.NewConfigLoader()
		mcpOntologyQuery = &ontologyQueryClient{
			logger:     configLoader.GetLogger(),
			baseURL:    configLoader.OntologyQuery.BuildURL("/api/ontology-query"),
			httpClient: newKnVersionClient(rest.NewHTTPClient()),
			channel:    channelMCP,
		}
	})
	return mcpOntologyQuery
}

// NewObjectSchemaAccess returns the same ontology-query client through the
// schema-only capability used by Context Loader object surfaces.
func NewObjectSchemaAccess() interfaces.ObjectSchemaAccess {
	return NewOntologyQueryAccess().(interfaces.ObjectSchemaAccess)
}

// Only a credential verified at the public boundary may supply the
// application principal for downstream Evidence ownership.
func withVerifiedApplicationPrincipal(ctx context.Context, headers map[string]string) map[string]string {
	auth, ok := common.GetAccountAuthContextFromCtx(ctx)
	if !ok || auth == nil || auth.TokenInfo == nil ||
		(auth.AuthMethod != "oauth" && auth.AuthMethod != "api_key") {
		return headers
	}
	if clientID := strings.TrimSpace(auth.TokenInfo.ClientID); clientID != "" {
		headers["X-BKN-Application-Principal-ID"] = clientID
	}
	return headers
}

// GetObjectTypeSchema retrieves the authorization-safe schema and effective
// property permissions. Response bodies are never logged because even a
// malformed downstream response may contain protected values.
func (o *ontologyQueryClient) GetObjectTypeSchema(ctx context.Context, knID, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	return o.GetObjectTypeSchemaBranch(ctx, knID, "main", otID)
}

func (o *ontologyQueryClient) GetObjectTypeSchemaBranch(ctx context.Context, knID, branch, otID string) (*interfaces.ObjectTypeSchemaResp, error) {
	uri := fmt.Sprintf(queryObjectTypeSchemaURI, url.PathEscape(knID), url.PathEscape(otID))
	target := o.baseURL + uri
	if branch = metricBranch(branch); branch != "main" {
		target += "?branch=" + url.QueryEscape(branch)
	}
	header := common.GetHeaderForChildOperationIdentity(ctx, "ontology.object.schema", ontologyQueryIdentity(strings.TrimPrefix(target, o.baseURL), nil))

	_, respBody, err := o.httpClient.GetBytes(ctx, target, nil, header)
	if err != nil {
		o.logger.WithContext(ctx).Warnf("[OntologyQuery#GetObjectTypeSchema] kn=%s ot=%s failed: %v", knID, otID, err)
		classified := classifyQueryError(ctx, err)
		if code := schemaNotFoundCode(err); code != "" {
			return nil, &interfaces.ObjectTypeSchemaGoneError{Err: classified, DataSourceGone: code == objectTypeDataSourceGoneCode}
		}
		return nil, classified
	}

	resp := &interfaces.ObjectTypeSchemaResp{}
	if err := jsoncodec.Unmarshal(respBody, resp); err != nil {
		o.logger.WithContext(ctx).Errorf("[OntologyQuery#GetObjectTypeSchema] invalid response: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, err.Error())
	}
	return resp, nil
}

// QueryObjectInstances retrieves detailed data for objects of the specified object type.
// expandFilters converts the flat Filters shortcut into a nested AND
// condition so downstream only ever sees `condition`. It is a no-op when
// there are no filters. When condition is already set it leaves condition
// untouched (condition wins), but it always clears Filters so the sugar
// field is never forwarded to ontology-query. Each filter becomes a leaf
// with value_from=const.
func expandFilters(req *interfaces.QueryObjectInstancesReq) {
	if len(req.Filters) == 0 {
		return
	}
	if req.Cond == nil {
		subs := make([]*interfaces.KnCondition, 0, len(req.Filters))
		for _, f := range req.Filters {
			subs = append(subs, &interfaces.KnCondition{
				Field:     f.Field,
				Operation: f.Op,
				Value:     f.Value,
				ValueFrom: interfaces.CondValueFromConst,
			})
		}
		req.Cond = &interfaces.KnCondition{
			Operation:     interfaces.KnOperationTypeAnd,
			SubConditions: subs,
		}
	}
	req.Filters = nil
}

// rejectNilSortEntries turns a null element in `sort` into a 400 here instead of
// letting it become a panic downstream.
//
// A JSON `"sort": [null]` binds to []*SortSpec{nil} and is forwarded verbatim, and
// ontology-query dereferences the element without a nil guard in two places —
// driveradapters/validate.go (validateObjectSearchRequest reads sp.Field) and
// logics/common.go (BuildDslQuery reads sp.Field/sp.Direction). So external input
// crashes the downstream service rather than earning a 400.
//
// This is not the "validate half of it here" mistake the SortSpec comment warns
// about: whether a field belongs to an object type is downstream's knowledge, but a
// nil element is malformed structure that can produce no downstream verdict at all.
func rejectNilSortEntries(ctx context.Context, sort []*interfaces.SortSpec) error {
	for i, sp := range sort {
		if sp == nil {
			return infraErr.DefaultHTTPError(ctx, http.StatusBadRequest,
				fmt.Sprintf("sort[%d] 不能为 null，每个排序项都必须带 field 与 direction", i))
		}
	}
	return nil
}

func (o *ontologyQueryClient) QueryObjectInstances(ctx context.Context, req *interfaces.QueryObjectInstancesReq) (resp *interfaces.QueryObjectInstancesResp, err error) {
	if err = rejectNilSortEntries(ctx, req.Sort); err != nil {
		return nil, err
	}

	// Expand the flat `filters` sugar into a nested condition before forwarding.
	expandFilters(req)

	// Ask for a total when the resource can provide one.
	req.NeedTotal = true

	uri := fmt.Sprintf(queryObjectInstancesURI, url.PathEscape(req.KnID), url.PathEscape(req.OtID))
	query := url.Values{}
	query.Set("include_type_info", strconv.FormatBool(req.IncludeTypeInfo))
	query.Set("include_logic_params", strconv.FormatBool(req.IncludeLogicParams))
	if req.IgnoreLocalIndex {
		query.Set("ignore_local_index", "true")
	}
	if o.channel != "" {
		query.Set("channel", o.channel)
	}
	for _, prop := range req.ExcludeSystemProperties {
		query.Add("exclude_system_properties", prop)
	}
	target := fmt.Sprintf("%s%s?%s", o.baseURL, uri, query.Encode())

	header := withVerifiedApplicationPrincipal(ctx, common.GetHeaderForChildOperationIdentity(ctx, "ontology.object.query", ontologyQueryIdentity(uri+"?"+query.Encode(), req)))
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	_, respBody, err := o.httpClient.PostBytes(ctx, target, header, req)
	if err != nil {
		o.logger.WithContext(ctx).Warnf("[OntologyQuery#QueryObjectInstances] QueryObjectInstances request failed, err: %v", err)
		err = classifyQueryError(ctx, err)
		return
	}
	resp = &interfaces.QueryObjectInstancesResp{}
	err = jsoncodec.Unmarshal(respBody, resp)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("[OntologyQuery#QueryObjectInstances] invalid response: %v", err)
		err = infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	return
}

func ontologyQueryIdentity(target string, body any) string {
	encoded, err := jsoncodec.Marshal(struct {
		Target string `json:"target"`
		Body   any    `json:"body"`
	}{Target: target, Body: body}, jsonv2.Deterministic(true))
	if err != nil {
		return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(target)))
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(encoded))
}

// classifyQueryError re-classifies a downstream client error (4xx) from
// ontology-query. The shared HTTP client flattens every non-2xx into
// CommonExternalServerError ("dependency service error"), which mislabels a caller mistake
// — most notably a knn condition on a non-vector string field
// ("OntologyQuery.InvalidParameter.Condition: left field is not a vector field")
// — as a dependency outage, so the caller cannot tell "my query is wrong" from
// "the service is down".
//
// When the downstream body is its standard error envelope (non-empty error_code),
// the caller gets that envelope as it is (infraErr.DownstreamError); the rest of
// this comment describes what is returned when it is not.
//
// A 4xx is the caller's, so re-map it away from the dependency-error class while
// PRESERVING the downstream status code: a 400 stays a BadRequest, a 404 stays a
// NotFound (e.g. an unknown kn_id/ot_id), a 403 a Forbidden — collapsing them all
// to 400 would lose that distinction. The downstream detail is carried through so
// the caller sees the actionable cause. A 5xx genuinely IS a dependency fault, so
// it (and a transport error, which carries no HTTP code) stays as CommonExternalServerError.
//
// agent-retrieval deliberately does NOT pre-validate that a field is a vector
// field before forwarding: a property's condition_operations list is declared
// by the client at KN-build time and stored as-is (untrusted), so a field
// marked "knn" may still not be backed by a vector mapping, and vice versa. The
// downstream ontology-query verdict is the only authoritative signal, so the
// fix is to surface it clearly rather than guess here.
func classifyQueryError(ctx context.Context, err error) error {
	var he *httperrors.HTTPError
	if !errors.As(err, &he) {
		return err
	}
	// The error kept for in-process classifiers: a 4xx is the caller's, a 5xx
	// stays the error the shared client returned, dependency error and body
	// included, which the permission filter reads to degrade one object type.
	legacy := err
	if he.HTTPCode >= http.StatusBadRequest && he.HTTPCode < http.StatusInternalServerError {
		legacy = infraErr.DefaultHTTPError(ctx, he.HTTPCode, downstreamErrorDetails(err))
	}
	// A downstream standard error envelope reaches the caller as it is.
	var dependency *infraErr.DependencyError
	if errors.As(err, &dependency) {
		if downstream := infraErr.NewDownstreamError(he.HTTPCode, dependency.Body, legacy); downstream != nil {
			return downstream
		}
	}
	return legacy
}

// objectTypeSchemaGoneCode is ontology-query's answer to a schema read of an
// object type it cannot find in the network.
const objectTypeSchemaGoneCode = "OntologyQuery.ObjectType.ObjectTypeNotFound"

// objectTypeDataSourceGoneCode is its answer when the object type is there but the
// Vega resource it is bound to is not (#3436).
const objectTypeDataSourceGoneCode = "OntologyQuery.ObjectType.DataSourceNotFound"

// schemaNotFoundCode returns the code of a schema read ontology-query answered 404
// with objectTypeSchemaGoneCode or objectTypeDataSourceGoneCode, and "" for anything
// else. Any other 404 -- another code, or no ontology-query envelope at all, as from a
// missing route -- is not one, and neither is a refusal (401/403) or another 4xx.
func schemaNotFoundCode(err error) string {
	var he *httperrors.HTTPError
	if !errors.As(err, &he) || he.HTTPCode != http.StatusNotFound {
		return ""
	}
	var dependency *infraErr.DependencyError
	if !errors.As(err, &dependency) || len(dependency.Body) == 0 {
		return ""
	}
	var envelope struct {
		ErrorCode string `json:"error_code"`
	}
	if jsoncodec.Unmarshal(dependency.Body, &envelope) != nil {
		return ""
	}
	switch envelope.ErrorCode {
	case objectTypeSchemaGoneCode, objectTypeDataSourceGoneCode:
		return envelope.ErrorCode
	}
	return ""
}

// downstreamErrorDetails is what a caller needs from a downstream 4xx, as
// "<error_code>: <error_details>": ontology-query's code says which rule the
// request broke and its details say how (for a path query: which edge, and which
// endpoints were expected). The shared HTTP client's own detail wraps both in a
// transport string that also carries the internal service URL; it is kept only
// when the body is not an ontology-query error envelope.
func downstreamErrorDetails(err error) any {
	var he *httperrors.HTTPError
	errors.As(err, &he)
	var dependency *infraErr.DependencyError
	errors.As(err, &dependency)
	var envelope struct {
		ErrorCode    string `json:"error_code"`
		Description  string `json:"description"`
		ErrorDetails any    `json:"error_details"`
	}
	if dependency != nil && len(dependency.Body) > 0 && jsoncodec.Unmarshal(dependency.Body, &envelope) == nil && envelope.ErrorCode != "" {
		details := envelope.Description
		switch d := envelope.ErrorDetails.(type) {
		case nil:
		case string:
			if d != "" {
				details = d
			}
		default:
			if encoded, err := jsoncodec.Marshal(d); err == nil {
				details = string(encoded)
			}
		}
		if details == "" {
			return envelope.ErrorCode
		}
		return envelope.ErrorCode + ": " + details
	}
	if he.ErrorDetails != nil {
		return he.ErrorDetails
	}
	return he.Error()
}

// withFunctionRuntimeCredential forwards the caller's own credential, so a
// Function backing a logic property or action reads BKN as the caller who asked
// for it. ontology-query still authorizes the request by the account headers;
// it hands this credential only to the Execution Factory Function runtime.
func withFunctionRuntimeCredential(ctx context.Context, header map[string]string) {
	if token, ok := common.GetRawTokenFromCtx(ctx); ok {
		header["Authorization"] = "Bearer " + token
	}
}

// QueryLogicProperties queries logical property values.
func (o *ontologyQueryClient) QueryLogicProperties(ctx context.Context, req *interfaces.QueryLogicPropertiesReq) (resp *interfaces.QueryLogicPropertiesResp, err error) {
	uri := fmt.Sprintf(queryLogicPropertiesURI, url.PathEscape(req.KnID), url.PathEscape(req.OtID))
	if o.channel != "" {
		uri += "?channel=" + url.QueryEscape(o.channel)
	}
	url := fmt.Sprintf("%s%s", o.baseURL, uri)

	// Build the request body.
	body := map[string]any{
		"_instance_identities": req.InstanceIdentities,
		"properties":           req.Properties,
		"dynamic_params":       req.DynamicParams,
	}

	o.logger.WithContext(ctx).Debugf("[OntologyQuery#QueryLogicProperties] kn=%s ot=%s identities=%d properties=%d",
		req.KnID, req.OtID, len(req.InstanceIdentities), len(req.Properties))

	header := common.GetHeaderForChildOperation(ctx, "ontology.logic_property.query", 1)
	withFunctionRuntimeCredential(ctx, header)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"

	_, respBody, err := o.httpClient.PostBytes(ctx, url, header, body)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("  └─ [ontology-query 响应] ❌ 请求失败: %v", err)
		return nil, classifyQueryError(ctx, err)
	}

	resp = &interfaces.QueryLogicPropertiesResp{}
	err = jsoncodec.Unmarshal(respBody, resp)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("  └─ [ontology-query 响应] ❌ JSON 解析失败: %v", err)
		err = infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, err.Error())
		return nil, err
	}

	o.logger.WithContext(ctx).Debugf("[OntologyQuery#QueryLogicProperties] succeeded: rows=%d", len(resp.Datas))
	return resp, nil
}

// ExploreSubgraph source-based exploratory subgraph query.
//
// It uses the same downstream endpoint as QueryInstanceSubgraph. The only difference is query_type:
// QueryInstanceSubgraph fixes it to relation_path to fetch data by the caller-provided path template,
// while this flow **leaves it empty** to use the downstream "source + direction + hop count" exploration branch.
// Leaving it empty is not omission; the downstream handler switches on c.DefaultQuery("query_type", ""),
// and the empty string is the explicit value for exploration mode.
func (o *ontologyQueryClient) ExploreSubgraph(ctx context.Context, req *interfaces.ExploreSubgraphReq) (resp *interfaces.ExploreSubgraphResp, err error) {
	if err = rejectNilSortEntries(ctx, req.Sort); err != nil {
		return nil, err
	}

	// Ask for the total of the starting objects when the resource can provide it.
	req.NeedTotal = true

	uri := fmt.Sprintf(queryInstanceSubgraphURI, url.PathEscape(req.KnID))
	query := url.Values{}
	// Query_type is explicitly left blank: the downstream selects the exploration branch according to the empty string, and it becomes another mode when written as relation_path.
	query.Set("query_type", "")
	query.Set("include_logic_params", strconv.FormatBool(req.IncludeLogicParams))
	if req.IgnoreLocalIndex {
		query.Set("ignore_local_index", "true")
	}
	if o.channel != "" {
		query.Set("channel", o.channel)
	}
	for _, prop := range req.ExcludeSystemProperties {
		query.Add("exclude_system_properties", prop)
	}
	target := fmt.Sprintf("%s%s?%s", o.baseURL, uri, query.Encode())

	header := withVerifiedApplicationPrincipal(ctx, common.GetHeaderForChildOperationIdentity(ctx, "ontology.subgraph.explore", ontologyQueryIdentity(uri+"?"+query.Encode(), req)))
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"

	o.logger.WithContext(ctx).Debugf("[OntologyQuery#ExploreSubgraph] URL: %s", target)

	_, respBody, err := o.httpClient.PostBytes(ctx, target, header, req)
	if err != nil {
		o.logger.WithContext(ctx).Warnf("[OntologyQuery#ExploreSubgraph] request failed, err: %v", err)
		// The starting object type does not exist, the direction is illegal, and path_length exceeds 3. It is the fault of the caller, and 400/404 will be returned downstream.
		// And with executable details, reuse the object to query the set of categories, so as not to collapse into a dependency failure.
		return nil, classifyQueryError(ctx, err)
	}

	resp = &interfaces.ExploreSubgraphResp{}
	if err = jsoncodec.Unmarshal(respBody, resp); err != nil {
		o.logger.WithContext(ctx).Errorf("[OntologyQuery#ExploreSubgraph] invalid response: %v", err)
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.SubgraphQueryResponseInvalid", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, localizedText)
	}
	return resp, nil
}

// QueryInstanceSubgraph queries the object subgraph.
func (o *ontologyQueryClient) QueryInstanceSubgraph(ctx context.Context, req *interfaces.QueryInstanceSubgraphReq) (resp *interfaces.QueryInstanceSubgraphResp, err error) {
	// Build query parameters with QueryType fixed to "relation_path".
	queryParams := []string{}
	if req.IncludeLogicParams {
		queryParams = append(queryParams, fmt.Sprintf("include_logic_params=%v", req.IncludeLogicParams))
	}
	if o.channel != "" {
		queryParams = append(queryParams, "channel="+url.QueryEscape(o.channel))
	}
	// Fix query_type to relation_path.
	queryParams = append(queryParams, "query_type=relation_path")

	queryStr := ""
	if len(queryParams) > 0 {
		queryStr = "?" + queryParams[0]
		for i := 1; i < len(queryParams); i++ {
			queryStr += "&" + queryParams[i]
		}
	}

	uri := fmt.Sprintf(queryInstanceSubgraphURI, url.PathEscape(req.KnID)) + queryStr
	url := fmt.Sprintf("%s%s", o.baseURL, uri)

	// Build the request body and pass RelationTypePaths (any) through directly.
	body := map[string]any{
		"relation_type_paths": req.RelationTypePaths,
	}

	o.logger.WithContext(ctx).Debugf("[OntologyQuery#QueryInstanceSubgraph] kn=%s", req.KnID)

	// Build request headers.
	header := withVerifiedApplicationPrincipal(ctx, common.GetHeaderForChildOperationIdentity(ctx, "ontology.subgraph.query", ontologyQueryIdentity(uri, body)))
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"

	// Send the request.
	_, respBody, err := o.httpClient.PostBytes(ctx, url, header, body)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("[OntologyQuery#QueryInstanceSubgraph] Request failed, err: %v", err)
		return nil, classifyQueryError(ctx, err)
	}

	// Parse the response directly into any.
	resp = &interfaces.QueryInstanceSubgraphResp{}
	err = jsoncodec.Unmarshal(respBody, resp)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("[OntologyQuery#QueryInstanceSubgraph] invalid response: %v", err)
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.SubgraphQueryResponseInvalid", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		err = infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, localizedText)
		return nil, err
	}

	return resp, nil
}
