// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode"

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

type bknBackendAccess struct {
	logger     interfaces.Logger
	baseURL    string
	httpClient interfaces.HTTPClient
}

var (
	bknAccessOnce sync.Once
	bknAccess     interfaces.BknBackendAccess
)

// NewBknBackendAccess creates a BknBackendAccess.
func NewBknBackendAccess() interfaces.BknBackendAccess {
	bknAccessOnce.Do(func() {
		conf := config.NewConfigLoader()
		bknAccess = &bknBackendAccess{
			logger:     conf.GetLogger(),
			baseURL:    conf.BknBackend.BuildURL("/api/bkn-backend"),
			httpClient: newKnVersionClient(rest.NewHTTPClient()),
		}
	})
	return bknAccess
}

// ListKnowledgeNetworks lists knowledge networks (GET /in/v1/knowledge-networks), used to let external callers discover kn_id.
func (b *bknBackendAccess) ListKnowledgeNetworks(ctx context.Context, req *interfaces.ListKnReq) (resp *interfaces.ListKnResp, err error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks", b.baseURL)
	header := common.GetHeaderForChildOperation(ctx, "bkn.knowledge_network.list", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	queryValues := url.Values{}
	if req != nil {
		if req.NamePattern != "" {
			queryValues.Set("name_pattern", req.NamePattern)
		}
		if req.Limit > 0 {
			queryValues.Set("limit", strconv.Itoa(req.Limit))
		}
		if req.Offset > 0 {
			queryValues.Set("offset", strconv.Itoa(req.Offset))
		}
		if req.Sort != "" {
			queryValues.Set("sort", req.Sort)
		}
		if req.Direction != "" {
			queryValues.Set("direction", req.Direction)
		}
	}

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] ListKnowledgeNetworks request failed, err: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] ListKnowledgeNetworks request failed, err: %v", err))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] ListKnowledgeNetworks get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmarshal BaseError failed: %v\n", err)
			return nil, err
		}

		return nil, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	resp = &interfaces.ListKnResp{}
	if len(respBody) == 0 {
		return resp, nil
	}
	// bkn-backend calls the description `comment`; this tool has always answered it as
	// `description`, so it is renamed here rather than in what callers read.
	listed := &struct {
		Entries []*struct {
			interfaces.KnBrief
			Comment string `json:"comment"`
		} `json:"entries"`
		TotalCount int64 `json:"total_count"`
	}{}
	if err := jsoncodec.Unmarshal(respBody, listed); err != nil {
		b.logger.Errorf("[BknBackendAccess] ListKnowledgeNetworks unmarshal response failed: %v\n", err)
		return nil, err
	}
	resp.TotalCount = listed.TotalCount
	resp.Entries = make([]*interfaces.KnBrief, 0, len(listed.Entries))
	for _, e := range listed.Entries {
		if e == nil {
			continue
		}
		brief := e.KnBrief
		if brief.Description == "" {
			brief.Description = e.Comment
		}
		resp.Entries = append(resp.Entries, &brief)
	}
	return resp, nil
}

// GetKnowledgeNetworkDetail assembles the concept model of a knowledge network as the caller may
// see it: the network record plus its concept groups, object types, relation types and action
// types.
//
// It deliberately does not read mode=export. Export is the network's complete definition, the
// one Studio downloads and BKN re-imports, so it requires view_detail on the network itself. A
// caller authorized only on some child resources was therefore refused outright (#1532), even
// though bkn-backend would have shown them those children. The default read returns the network
// record -- a navigation shell for such a caller -- and every child list is filtered per caller
// by bkn-backend. That is the same composition Studio uses for its network page, so both
// surfaces answer one identity the same way.
//
// The network read comes first and alone. The child lists only check that the network exists,
// so for a caller who can see nothing they answer with empty lists; reading them first would turn
// a refusal into an empty network. The four lists are then read concurrently, and any failure
// fails the whole answer: a model missing its relation types reads as one that has none.
//
// On error the returned detail carries only the id.
func (b *bknBackendAccess) GetKnowledgeNetworkDetail(ctx context.Context, knID string) (*interfaces.KnowledgeNetworkDetail, error) {
	return b.GetKnowledgeNetworkDetailBranch(ctx, knID, "main")
}

func setMetricDiscoveryBranch(query url.Values, branch string) {
	if normalized := metricBranch(branch); normalized != "main" {
		query.Set("branch", normalized)
	}
}

func (b *bknBackendAccess) GetKnowledgeNetworkDetailBranch(ctx context.Context, knID, branch string) (*interfaces.KnowledgeNetworkDetail, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s", b.baseURL, url.PathEscape(knID))

	network := &interfaces.KnowledgeNetworkDetail{ID: knID}
	networkQuery := url.Values{}
	setMetricDiscoveryBranch(networkQuery, branch)
	if err := b.getKnowledgeNetworkJSON(ctx, src, "bkn.knowledge_network.get", networkQuery, network); err != nil {
		return &interfaces.KnowledgeNetworkDetail{ID: knID}, err
	}

	conceptGroups := &knListEnvelope[*interfaces.ConceptGroup]{}
	objectTypes := &knListEnvelope[*interfaces.ObjectType]{}
	relationTypes := &knListEnvelope[*interfaces.RelationType]{}
	actionTypes := &actionTypeList{}
	lists := []struct {
		path      string
		operation string
		out       any
	}{
		{"concept-groups", "bkn.concept_group.list", conceptGroups},
		{"object-types", "bkn.object_type.list", objectTypes},
		{"relation-types", "bkn.relation_type.list", relationTypes},
		{"action-types", "bkn.action_type.list", actionTypes},
	}

	errs := make([]error, len(lists))
	var wg sync.WaitGroup
	for i, list := range lists {
		wg.Add(1)
		go func(i int, path, operation string, out any) {
			defer wg.Done()
			// The whole list, not a page: a page of the object types is not the network's model.
			// The export read had no order at all; name order keeps the answer stable between
			// calls. One set of values per request, because the HTTP client merges into the one
			// it is given.
			query := url.Values{}
			query.Set("limit", "-1")
			setMetricDiscoveryBranch(query, branch)
			query.Set("sort", "name")
			query.Set("direction", "asc")
			errs[i] = b.getKnowledgeNetworkJSON(ctx, src+"/"+path, operation, query, out)
		}(i, list.path, list.operation, list.out)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return &interfaces.KnowledgeNetworkDetail{ID: knID}, err
		}
	}

	return &interfaces.KnowledgeNetworkDetail{
		ID:            knID,
		Name:          network.Name,
		Comment:       network.Comment,
		ConceptGroups: conceptGroups.Entries,
		ObjectTypes:   objectTypes.Entries,
		RelationTypes: relationTypes.Entries,
		ActionTypes:   actionTypes.Entries,
	}, nil
}

// knListEnvelope is the {"entries": [...]} wrapper bkn-backend puts around every list.
type knListEnvelope[T any] struct {
	Entries []T `json:"entries"`
}

// actionTypeList is a list of action types from bkn-backend without the recognition actions of
// event classes: only the platform runs them, on their schedule, so an agent can neither use nor
// execute them. Their executions stay where they are; only the definitions are left out.
type actionTypeList struct {
	Entries []*interfaces.ActionType
	// TotalCount is the count bkn-backend gave, less the recognition actions left out.
	TotalCount int64
}

func (l *actionTypeList) UnmarshalJSON(data []byte) error {
	var all struct {
		Entries    []*interfaces.ActionType `json:"entries"`
		TotalCount int64                    `json:"total_count"`
	}
	if err := jsoncodec.Unmarshal(data, &all); err != nil {
		return err
	}
	var kinds struct {
		Entries []struct {
			OperationConfig json.RawMessage `json:"operation_config"`
		} `json:"entries"`
	}
	if err := jsoncodec.Unmarshal(data, &kinds); err != nil {
		return err
	}
	l.Entries = make([]*interfaces.ActionType, 0, len(all.Entries))
	l.TotalCount = all.TotalCount
	for i, entry := range all.Entries {
		if i < len(kinds.Entries) && recordsEvents(kinds.Entries[i].OperationConfig) {
			l.TotalCount--
			continue
		}
		l.Entries = append(l.Entries, entry)
	}
	return nil
}

// recordsEvents says whether an operation configuration is that of a recognition action. A
// concept search hit may carry it as its JSON text.
func recordsEvents(raw json.RawMessage) bool {
	var text string
	if jsoncodec.Unmarshal(raw, &text) == nil {
		raw = json.RawMessage(text)
	}
	var config struct {
		Type string `json:"type"`
	}
	return len(raw) > 0 && jsoncodec.Unmarshal(raw, &config) == nil && config.Type == "event"
}

// getKnowledgeNetworkJSON reads one bkn-backend knowledge-network endpoint into out, keeping
// bkn-backend's own error code, description and details when the read is refused or fails.
func (b *bknBackendAccess) getKnowledgeNetworkJSON(ctx context.Context, src, operation string,
	query url.Values, out any) error {
	header := common.GetHeaderForChildOperation(ctx, operation, 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, query, header)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] %s request failed, err: %v", operation, err)
		return infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] %s request failed, err: %v", operation, err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmarshal BaseError failed: %v\n", err)
			return err
		}

		return infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	// bkn-backend always answers these reads with a JSON object. An empty body would otherwise
	// decode as a network with nothing in it, which is the one wrong answer that looks right.
	if len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] empty response, [%s]", src)
		return infraErr.DefaultHTTPError(ctx, http.StatusServiceUnavailable,
			"BKN returned an incomplete protected response")
	}
	if err := jsoncodec.Unmarshal(respBody, out); err != nil {
		b.logger.Errorf("[BknBackendAccess] %s unmarshal failed: %v\n", operation, err)
		return err
	}
	return nil
}

// RunCypherQuery compiles a read-only Cypher query against a knowledge network
// and returns its rows.
//
// The caller's identity travels in the headers this builder produces, so the
// authorization bkn-backend performs -- query_data on every object type and
// relation type the query names, inherited from a grant on the network, and
// view_detail per resource further down in vega-backend -- is the caller's
// own. Proxying the query does not widen what the caller may read; it only
// saves them from having to speak SQL.
func (b *bknBackendAccess) RunCypherQuery(ctx context.Context, req *interfaces.CypherQueryReq) (*interfaces.CypherQueryResp, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/cypher-queries", b.baseURL, url.PathEscape(req.KnID))
	if branch := strings.TrimSpace(req.Branch); branch != "" {
		src = fmt.Sprintf("%s?branch=%s", src, url.QueryEscape(branch))
	}
	header := common.GetHeaderForChildOperation(ctx, "bkn.cypher.query", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	respCode, respBody, err := b.httpClient.PostNoUnmarshal(ctx, src, header, req)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] RunCypherQuery request failed, err: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] RunCypherQuery request failed, err: %v", err))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		// A refusal from the compiler names the construct and its position,
		// and that is the whole value of it to a caller writing a query, so it
		// is carried through rather than flattened into a generic failure.
		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("[BknBackendAccess] RunCypherQuery unmarshal BaseError failed: %v\n", err)
			return nil, infraErr.DefaultHTTPError(ctx, respCode,
				fmt.Sprintf("[BknBackendAccess] RunCypherQuery failed, [%s]", src))
		}
		// A 4xx is the query's or the caller's, not a dependency fault:
		// labelled "dependency service error" it read as an outage, and the
		// model kept rewriting a query that could not run (bkn-foundry issue
		// 3283). Only a 5xx stays one.
		if respCode >= http.StatusBadRequest && respCode < http.StatusInternalServerError {
			return nil, infraErr.DefaultHTTPError(ctx, respCode, baseError)
		}
		return nil, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	resp := &interfaces.CypherQueryResp{}
	if len(respBody) == 0 {
		return resp, nil
	}
	var wire struct {
		Columns           []interfaces.CypherQueryColumn      `json:"columns"`
		Entries           []map[string]any                    `json:"entries"`
		ValueTypes        json.RawMessage                     `json:"value_types"`
		Execution         json.RawMessage                     `json:"execution"`
		Plan              json.RawMessage                     `json:"plan"`
		Limited           bool                                `json:"limited"`
		Trace             json.RawMessage                     `json:"_trace"`
		PermissionImpacts []interfaces.ObjectPermissionImpact `json:"permission_impacts"`
	}
	// Keep dynamic numbers exact before REST or TOON formats the query rows.
	if err := jsoncodec.Unmarshal(respBody, &wire); err != nil {
		b.logger.Errorf("[BknBackendAccess] RunCypherQuery unmarshal response failed: %v\n", err)
		return nil, err
	}
	resp.Columns, resp.Entries, resp.TraceDescriptor = wire.Columns, wire.Entries, wire.Trace
	resp.ValueTypes, resp.Execution, resp.Plan = wire.ValueTypes, wire.Execution, wire.Plan
	resp.Limited = wire.Limited
	resp.PermissionImpacts = wire.PermissionImpacts
	return resp, nil
}

// SearchObjectTypes searches object types.
func (b *bknBackendAccess) SearchObjectTypes(ctx context.Context, query *interfaces.QueryConceptsReq) (objectTypes *interfaces.ObjectTypeConcepts, err error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/object-types", b.baseURL, url.PathEscape(query.KnID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.object_type.search", 1)
	header["Content-Type"] = "application/json"
	header["x-http-method-override"] = "GET"
	respCode, respBody, err := b.httpClient.PostNoUnmarshal(ctx, src, header, query)

	objectTypes = &interfaces.ObjectTypeConcepts{}
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] SearchObjectTypes request failed, err: %v", err)
		return objectTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] SearchObjectTypes request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return objectTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] SearchObjectTypes， get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return objectTypes, err
		}

		return objectTypes, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	if len(respBody) == 0 {
		return objectTypes, nil
	}

	// Handle the returned result.
	if err := jsoncodec.Unmarshal(respBody, objectTypes); err != nil {
		b.logger.Errorf("[BknBackendAccess] SearchObjectTypes unmarshal ObjectTypes failed: %v\n", err)
		return nil, err
	}

	return objectTypes, nil
}

// pathIDList writes ids as one path segment, each escaped on its own and then
// joined by the comma the batch endpoints split on. Ids and network ids reach
// this adapter from callers, and one holding a % or a control character written
// raw made the URL fail to parse before any request was sent -- an error with
// no status code, which no caller could tell apart from the service being down.
func pathIDList(ids []string) string {
	escaped := make([]string, len(ids))
	for i, id := range ids {
		escaped[i] = url.PathEscape(id)
	}
	return strings.Join(escaped, ",")
}

// knPagedEnvelope is the list wrapper above, plus the total bkn-backend reports
// when the read is paged.
type knPagedEnvelope[T any] struct {
	Entries    []T   `json:"entries"`
	TotalCount int64 `json:"total_count"`
}

// ListObjectTypes reads one page of a knowledge network's object type index.
//
// An index entry, not a definition: bkn-backend's list endpoint selects
// f_id / f_name / f_tags / f_comment / f_data_source and the audit columns, with
// no property columns and no include_detail to ask for them. That is the right
// shape for this call. What a caller without ids needs is ids -- something to
// choose by, and then to name in a by-id read. Answering with full definitions
// would hand back roughly 60KB an object type on the network of #1877, so a page
// of twenty would be over a megabyte: the answer #1877 exists to prevent, and it
// would cost one property-plan read per object type to build.
//
// bkn-backend filters by the caller's authorization before it pages, so the total
// and the offsets are over what this caller may see, not over what the network
// holds.
func (b *bknBackendAccess) ListObjectTypes(ctx context.Context, knID string, offset, limit int) (*interfaces.ObjectTypePage, error) {
	return b.ListObjectTypesBranch(ctx, knID, "main", offset, limit)
}

func (b *bknBackendAccess) ListObjectTypesBranch(ctx context.Context, knID, branch string, offset, limit int) (*interfaces.ObjectTypePage, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/object-types", b.baseURL, url.PathEscape(knID))
	query := url.Values{}
	setMetricDiscoveryBranch(query, branch)
	query.Set("offset", strconv.Itoa(offset))
	query.Set("limit", strconv.Itoa(limit))
	query.Set("sort", "name")
	query.Set("direction", "asc")

	page := &knPagedEnvelope[*interfaces.ObjectType]{}
	if err := b.getKnowledgeNetworkJSON(ctx, src, "bkn.object_type.list", query, page); err != nil {
		return nil, err
	}
	return &interfaces.ObjectTypePage{
		Entries: page.Entries, TotalCount: page.TotalCount, Scanned: len(page.Entries),
	}, nil
}

// ListValueTypes reads every value type of a knowledge network's main branch in one page. A
// network has few value types; the long ones are enums, which search_schema needs whole to match
// enum_query against.
func (b *bknBackendAccess) ListValueTypes(ctx context.Context, knID string) ([]*interfaces.ValueType, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/value-types", b.baseURL, url.PathEscape(knID))
	query := url.Values{}
	query.Set("limit", "-1")

	page := &knPagedEnvelope[*interfaces.ValueType]{}
	if err := b.getKnowledgeNetworkJSON(ctx, src, "bkn.value_type.list", query, page); err != nil {
		return nil, err
	}
	return page.Entries, nil
}

// GetObjectTypeDetail gets object type details.
func (b *bknBackendAccess) GetObjectTypeDetail(ctx context.Context, knID string, otIds []string, includeDetail bool) ([]*interfaces.ObjectType, error) {
	return b.GetObjectTypeDetailBranch(ctx, knID, "main", otIds, includeDetail)
}

func (b *bknBackendAccess) GetObjectTypeDetailBranch(ctx context.Context, knID, branch string, otIds []string, includeDetail bool) ([]*interfaces.ObjectType, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/object-types/%s", b.baseURL, url.PathEscape(knID), pathIDList(otIds))
	header := common.GetHeaderForChildOperation(ctx, "bkn.object_type.get", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	queryValues := url.Values{}
	setMetricDiscoveryBranch(queryValues, branch)
	queryValues.Set("include_detail", strconv.FormatBool(includeDetail))

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)

	var emptyObjectTypes []*interfaces.ObjectType
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] GetObjectTypeDetail request failed, err: %v", err)
		return emptyObjectTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] GetObjectTypeDetail request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return emptyObjectTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] GetObjectTypeDetail get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return emptyObjectTypes, err
		}

		return emptyObjectTypes, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	if len(respBody) == 0 {
		return emptyObjectTypes, nil
	}

	// Handle the returned result and adapt to the new response structure {"entries": []}.
	var response struct {
		Entries []*interfaces.ObjectType `json:"entries"`
	}
	if err := jsoncodec.Unmarshal(respBody, &response); err != nil {
		b.logger.Errorf("[BknBackendAccess]GetObjectTypeDetail unmalshal ObjectTypes failed: %v\n", err)
		return emptyObjectTypes, err
	}

	return response.Entries, nil
}

// SearchRelationTypes searches relation types.
func (b *bknBackendAccess) SearchRelationTypes(ctx context.Context, query *interfaces.QueryConceptsReq) (releationTypes *interfaces.RelationTypeConcepts, err error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/relation-types", b.baseURL, url.PathEscape(query.KnID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.relation_type.search", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	respCode, respBody, err := b.httpClient.PostNoUnmarshal(ctx, src, header, query)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] SearchRelationTypes request failed, err: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] SearchRelationTypes request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] SearchRelationTypes get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return nil, err
		}

		return nil, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	releationTypes = &interfaces.RelationTypeConcepts{}
	if len(respBody) == 0 {
		return releationTypes, nil
	}

	// Handle the returned result.
	if err := jsoncodec.Unmarshal(respBody, releationTypes); err != nil {
		b.logger.Errorf("[BknBackendAccess]SearchRelationTypes unmalshal RelationTypes failed: %v\n", err)
		return nil, err
	}

	return releationTypes, nil
}

// GetRelationTypeDetail gets relation type details.
func (b *bknBackendAccess) GetRelationTypeDetail(ctx context.Context, knID string, rtIDs []string, includeDetail bool) ([]*interfaces.RelationType, error) {
	return b.GetRelationTypeDetailBranch(ctx, knID, "main", rtIDs, includeDetail)
}

// ListRelationTypesBranch reads one page of a knowledge network's relation types in name
// order, for a caller that has no ids yet. objectTypeIDs keeps the relation types that
// start or end at one of them -- bkn-backend's bound_object_type_id -- which is how a
// caller who has picked object types finds what connects them without walking the list.
//
// bkn-backend filters by the caller's authorization before it pages, so the total and the
// offsets are over what this caller may see.
func (b *bknBackendAccess) ListRelationTypesBranch(ctx context.Context, knID, branch string, objectTypeIDs []string,
	offset, limit int) (*interfaces.RelationTypePage, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/relation-types", b.baseURL, url.PathEscape(knID))
	query := url.Values{}
	setMetricDiscoveryBranch(query, branch)
	for _, id := range objectTypeIDs {
		query.Add("bound_object_type_id", id)
	}
	query.Set("offset", strconv.Itoa(offset))
	query.Set("limit", strconv.Itoa(limit))
	query.Set("sort", "name")
	query.Set("direction", "asc")

	page := &knPagedEnvelope[*interfaces.RelationType]{}
	if err := b.getKnowledgeNetworkJSON(ctx, src, "bkn.relation_type.list", query, page); err != nil {
		return nil, err
	}
	return &interfaces.RelationTypePage{
		Entries: page.Entries, TotalCount: page.TotalCount, Scanned: len(page.Entries),
	}, nil
}

func (b *bknBackendAccess) GetRelationTypeDetailBranch(ctx context.Context, knID, branch string, rtIDs []string, includeDetail bool) ([]*interfaces.RelationType, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/relation-types/%s", b.baseURL, url.PathEscape(knID), pathIDList(rtIDs))
	header := common.GetHeaderForChildOperation(ctx, "bkn.relation_type.get", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	queryValues := url.Values{}
	setMetricDiscoveryBranch(queryValues, branch)
	queryValues.Set("include_detail", strconv.FormatBool(includeDetail))

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)

	var emptyRelationTypes []*interfaces.RelationType
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] GetRelationTypeDetail request failed, err: %v", err)
		return emptyRelationTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] GetRelationTypeDetail request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return emptyRelationTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] GetRelationTypeDetail get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return emptyRelationTypes, err
		}

		return emptyRelationTypes, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	if len(respBody) == 0 {
		return emptyRelationTypes, nil
	}

	// bkn-backend wraps the list as {"entries": []}, as it does for object types.
	var response struct {
		Entries []*interfaces.RelationType `json:"entries"`
	}
	if err := jsoncodec.Unmarshal(respBody, &response); err != nil {
		b.logger.Errorf("[BknBackendAccess]GetRelationTypeDetail unmalshal releationTypes failed: %v\n", err)
		return emptyRelationTypes, err
	}

	return response.Entries, nil
}

// SearchActionTypes searches action types.
func (b *bknBackendAccess) SearchActionTypes(ctx context.Context, query *interfaces.QueryConceptsReq) (actionTypes *interfaces.ActionTypeConcepts, err error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/action-types", b.baseURL, url.PathEscape(query.KnID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.action_type.search", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	respCode, respBody, err := b.httpClient.PostNoUnmarshal(ctx, src, header, query)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] SearchActionTypes request failed, err: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] SearchActionTypes request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] SearchActionTypes get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return nil, err
		}

		return nil, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	actionTypes = &interfaces.ActionTypeConcepts{}
	if len(respBody) == 0 {
		return actionTypes, nil
	}

	// Handle the returned result.
	var found actionTypeList
	if err := jsoncodec.Unmarshal(respBody, &found); err != nil {
		b.logger.Errorf("[BknBackendAccess]SearchActionTypes unmalshal actionTypes failed: %v\n", err)
		return nil, err
	}
	actionTypes.Entries, actionTypes.TotalCount = found.Entries, found.TotalCount

	return actionTypes, nil
}

// SearchMetricTypes searches published object-metric definitions. The old
// concept-index endpoint was retired with legacy metrics, so recall uses the
// versioned registry's caller-filtered catalogue.
func (b *bknBackendAccess) SearchMetricTypes(ctx context.Context, query *interfaces.QueryConceptsReq) (metricTypes *interfaces.MetricTypeConcepts, err error) {
	metricTypes = &interfaces.MetricTypeConcepts{Entries: []*interfaces.MetricType{}}
	if query == nil || strings.TrimSpace(query.KnID) == "" {
		return metricTypes, nil
	}
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/object-metrics", b.baseURL, url.PathEscape(query.KnID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.object_metric.list", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	entries, err := b.listMetricsPage(ctx, src, header, query.KnID)
	if err != nil {
		return nil, err
	}
	var groupObjectIDs map[string]struct{}
	if len(query.ConceptGroups) > 0 {
		groupObjectIDs, err = b.metricGroupObjectIDs(ctx, query.KnID, query.ConceptGroups)
		if err != nil {
			return nil, err
		}
	}
	term, scopeRefs := metricSearchCriteria(query.Cond)
	term = strings.TrimSpace(term)
	for _, entry := range entries {
		definition := entry.Definition
		if definition.Lifecycle.Status != "published" || definition.Version < 1 {
			continue
		}
		if groupObjectIDs != nil {
			if _, ok := groupObjectIDs[definition.OwnerObjectTypeID]; !ok {
				continue
			}
		}
		if len(scopeRefs) > 0 {
			if _, ok := scopeRefs[definition.OwnerObjectTypeID]; !ok {
				continue
			}
		} else if term != "" && !metricTextMatches(definition.Name+" "+definition.Description+" "+definition.Code+" "+definition.ID, term) {
			continue
		}
		metric := &interfaces.MetricType{
			ID: definition.ID, Version: definition.Version, Name: definition.Name,
			Comment: definition.Description, MetricType: definition.MetricType,
			ScopeType: "object_type", ScopeRef: definition.OwnerObjectTypeID,
		}
		if unit := definition.ResultSemantics.Value.Unit; unit != nil {
			metric.Unit, metric.UnitType = unit.Code, unit.QuantityKind
		}
		metricTypes.Entries = append(metricTypes.Entries, metric)
	}
	metricTypes.TotalCount = int64(len(metricTypes.Entries))
	if query.Limit > 0 && len(metricTypes.Entries) > query.Limit {
		metricTypes.Entries = metricTypes.Entries[:query.Limit]
	}
	return metricTypes, nil
}

func metricTextMatches(text, query string) bool {
	normalize := strings.NewReplacer("_", " ", "-", " ")
	text = strings.ToLower(normalize.Replace(text))
	query = strings.ToLower(normalize.Replace(query))
	for _, term := range strings.Fields(query) {
		if !strings.Contains(text, term) && !hasHanPhraseContainedByQuery(text, term) {
			return false
		}
	}
	return true
}

func hasHanPhraseContainedByQuery(text, query string) bool {
	var phrase []rune
	for _, char := range text + " " {
		if unicode.Is(unicode.Han, char) {
			phrase = append(phrase, char)
			continue
		}
		if len(phrase) >= 2 && strings.Contains(query, string(phrase)) {
			return true
		}
		phrase = phrase[:0]
	}
	return false
}

func (b *bknBackendAccess) metricGroupObjectIDs(ctx context.Context, knID string, requested []string) (map[string]struct{}, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/concept-groups", b.baseURL, url.PathEscape(knID))
	query := url.Values{}
	query.Set("limit", "-1")
	groups := &knListEnvelope[*interfaces.ConceptGroup]{}
	if err := b.getKnowledgeNetworkJSON(ctx, src, "bkn.concept_group.list", query, groups); err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(requested))
	for _, id := range requested {
		wanted[id] = struct{}{}
	}
	objectIDs := make(map[string]struct{})
	for _, group := range groups.Entries {
		if group == nil {
			continue
		}
		if _, ok := wanted[group.ID]; !ok {
			continue
		}
		for _, id := range group.ObjectTypeIDs {
			objectIDs[id] = struct{}{}
		}
	}
	return objectIDs, nil
}

func metricSearchCriteria(condition *interfaces.KnCondition) (string, map[string]struct{}) {
	refs := make(map[string]struct{})
	var term string
	var walk func(*interfaces.KnCondition)
	walk = func(cond *interfaces.KnCondition) {
		if cond == nil {
			return
		}
		if cond.Field == "scope_ref" && cond.Operation == interfaces.KnOperationTypeIn {
			if ids, ok := cond.Value.([]string); ok {
				for _, id := range ids {
					refs[id] = struct{}{}
				}
			}
		} else if term == "" && cond.Field == "*" {
			if value, ok := cond.Value.(string); ok {
				term = value
			}
		}
		for _, child := range cond.SubConditions {
			walk(child)
		}
	}
	walk(condition)
	return term, refs
}

// GetActionTypeDetail gets action type details.
func (b *bknBackendAccess) GetActionTypeDetail(ctx context.Context, knID string, atIDs []string, includeDetail bool) ([]*interfaces.ActionType, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/action-types/%s", b.baseURL, url.PathEscape(knID), pathIDList(atIDs))
	header := common.GetHeaderForChildOperation(ctx, "bkn.action_type.get", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON
	header["x-http-method-override"] = "GET"
	queryValues := url.Values{}
	queryValues.Set("include_detail", strconv.FormatBool(includeDetail))

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)

	var emptyActionTypes []*interfaces.ActionType
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] GetActionTypeDetail request failed, err: %v", err)
		return emptyActionTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] GetActionTypeDetail request failed, err: %v", err))
	}

	if respCode == http.StatusNotFound && len(respBody) == 0 {
		b.logger.WithContext(ctx).Warnf("[BknBackendAccess] request not found, [%s]", src)
		return emptyActionTypes, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] request not found, [%s]", src))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.Errorf("[BknBackendAccess] GetActionTypeDetail get resp failed, [%s], %v\n", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return emptyActionTypes, err
		}

		return emptyActionTypes, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	if len(respBody) == 0 {
		return emptyActionTypes, nil
	}

	// bkn-backend wraps the list as {"entries": []}, as it does for object and relation types.
	var response struct {
		Entries []*interfaces.ActionType `json:"entries"`
	}
	if err := jsoncodec.Unmarshal(respBody, &response); err != nil {
		b.logger.Errorf("[BknBackendAccess]GetActionTypeDetail unmalshal actionTypes failed: %v\n", err)
		return emptyActionTypes, err
	}

	return response.Entries, nil
}

// metricsListEntry is one entry of the bkn-backend Object Metrics V1 list.
type metricsListEntry struct {
	Definition struct {
		ID                string `json:"id"`
		Code              string `json:"code"`
		Version           int    `json:"version"`
		Name              string `json:"name"`
		Description       string `json:"description"`
		MetricType        string `json:"metric_type"`
		OwnerObjectTypeID string `json:"owner_object_type_id"`
		ResultSemantics   struct {
			Value struct {
				Unit *struct {
					Code         string `json:"code"`
					QuantityKind string `json:"quantity_kind"`
				} `json:"unit"`
			} `json:"value"`
		} `json:"result_semantics"`
		QueryCapabilities struct {
			AnalysisDimensions []struct {
				ObjectTypeID      string `json:"object_type_id"`
				PropertyName      string `json:"property_name"`
				RelationPathAlias string `json:"relation_path_alias"`
			} `json:"analysis_dimensions"`
			TimeDimensions []struct {
				ObjectTypeID      string `json:"object_type_id"`
				PropertyName      string `json:"property_name"`
				RelationPathAlias string `json:"relation_path_alias"`
			} `json:"time_dimensions"`
		} `json:"query_capabilities"`
		Lifecycle struct {
			Status string `json:"status"`
		} `json:"lifecycle"`
	} `json:"definition"`
}

// metricsListResp is the bkn-backend GET .../object-metrics response.
type metricsListResp struct {
	Entries    []metricsListEntry `json:"entries"`
	TotalCount int64              `json:"total_count"`
}

const (
	// metricsPageSize is one request's worth of metrics; bkn-backend's own MAX_LIMIT.
	metricsPageSize = 500
	// maxScopedMetrics bounds the paged walk of one batch. It is a runaway guard for
	// a knowledge network with an absurd metric count, not the expected ceiling.
	maxScopedMetrics = 10000
)

// ListMetricsPage fetches one batch of metrics for object types, paginates until all are fetched.
//
// Paging instead of truncation: The truncated answer is exactly the same as "This object type has no pointer" in the eyes of the caller.
// And that is what pushes the Agent to re-derive the metric in a query of its own - the reason for this link's existence is to prevent it.
func (b *bknBackendAccess) listMetricsPage(ctx context.Context, src string, header map[string]string,
	knID string, branch ...string) ([]metricsListEntry, error) {
	entries := make([]metricsListEntry, 0, metricsPageSize)
	var total int64
	for offset := 0; offset < maxScopedMetrics; offset += metricsPageSize {
		queryValues := url.Values{}
		queryValues.Set("status", "published")
		if len(branch) > 0 {
			setMetricDiscoveryBranch(queryValues, branch[0])
		}
		queryValues.Set("limit", strconv.Itoa(metricsPageSize))
		queryValues.Set("offset", strconv.Itoa(offset))

		respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)
		if err != nil {
			b.logger.WithContext(ctx).Warnf("[BknBackendAccess] ListMetricsByObjectTypes request failed, err: %v", err)
			return nil, infraErr.DefaultHTTPError(ctx, respCode,
				fmt.Sprintf("[BknBackendAccess] ListMetricsByObjectTypes request failed, err: %v", err))
		}
		// Object Metrics is an optional Enterprise capability. Community
		// bkn-backend instances do not register this route, and an entitlement
		// middleware may hide it with the same status. In either case the
		// caller still needs the rest of the knowledge-network schema.
		if respCode == http.StatusNotFound {
			return entries, nil
		}

		if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
			b.logger.WithContext(ctx).Warnf("[BknBackendAccess] ListMetricsByObjectTypes failed, [%s], code %d", src, respCode)

			var baseError httperrors.BaseError
			if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
				return nil, infraErr.DefaultHTTPError(ctx, respCode,
					fmt.Sprintf("[BknBackendAccess] ListMetricsByObjectTypes failed, code %d", respCode))
			}
			return nil, infraErr.NewHTTPError(ctx, respCode,
				infraErr.ErrExtCommonExternalServerError, baseError)
		}

		if len(respBody) == 0 {
			break
		}

		parsed := &metricsListResp{}
		if err := jsoncodec.Unmarshal(respBody, parsed); err != nil {
			b.logger.WithContext(ctx).Errorf("[BknBackendAccess] ListMetricsByObjectTypes unmarshal failed: %v", err)
			return nil, err
		}
		total = parsed.TotalCount
		entries = append(entries, parsed.Entries...)
		if len(parsed.Entries) < metricsPageSize || int64(len(entries)) >= parsed.TotalCount {
			break
		}
	}

	// A partial catalogue would hide metrics from callers. Fail instead of
	// advertising an incomplete set as if it were authoritative.
	if total > int64(len(entries)) {
		return nil, fmt.Errorf("object metric catalogue incomplete for kn=%s: fetched %d of %d", knID, len(entries), total)
	}
	return entries, nil
}

// ListMetricsByObjectTypes enumerates published V1 object metrics visible to the
// caller and returns only definitions owned by the requested object types.
func (b *bknBackendAccess) ListMetricsByObjectTypes(ctx context.Context, knID string, otIDs []string) ([]*interfaces.RelatedMetric, error) {
	return b.ListMetricsByObjectTypesBranch(ctx, knID, "main", otIDs)
}

func (b *bknBackendAccess) ListMetricsByObjectTypesBranch(ctx context.Context, knID, branch string, otIDs []string) ([]*interfaces.RelatedMetric, error) {
	scopeRefs := make([]string, 0, len(otIDs))
	seen := make(map[string]struct{}, len(otIDs))
	for _, id := range otIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		scopeRefs = append(scopeRefs, id)
	}
	if strings.TrimSpace(knID) == "" || len(scopeRefs) == 0 {
		return nil, nil
	}

	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/object-metrics", b.baseURL, url.PathEscape(knID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.object_metric.list", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	entries, err := b.listMetricsPage(ctx, src, header, knID, branch)
	if err != nil {
		return nil, err
	}

	metrics := make([]*interfaces.RelatedMetric, 0, len(entries))
	for _, e := range entries {
		definition := e.Definition
		if definition.Lifecycle.Status != "published" || definition.Version < 1 {
			continue
		}
		if _, ok := seen[definition.OwnerObjectTypeID]; !ok {
			continue
		}
		metric := &interfaces.RelatedMetric{
			ID:                definition.ID,
			Version:           definition.Version,
			Name:              definition.Name,
			Comment:           definition.Description,
			MetricType:        definition.MetricType,
			OwnerObjectTypeID: definition.OwnerObjectTypeID,
		}
		if unit := definition.ResultSemantics.Value.Unit; unit != nil {
			metric.Unit = unit.Code
			metric.UnitType = unit.QuantityKind
		}
		for _, d := range definition.QueryCapabilities.AnalysisDimensions {
			if d.ObjectTypeID != "" && d.PropertyName != "" {
				metric.AnalysisDimensions = append(metric.AnalysisDimensions, interfaces.ObjectMetricPropertyRef{ObjectTypeID: d.ObjectTypeID, PropertyName: d.PropertyName, RelationPathAlias: d.RelationPathAlias})
			}
		}
		for _, d := range definition.QueryCapabilities.TimeDimensions {
			if d.ObjectTypeID != "" && d.PropertyName != "" {
				metric.TimeDimensions = append(metric.TimeDimensions, interfaces.ObjectMetricPropertyRef{ObjectTypeID: d.ObjectTypeID, PropertyName: d.PropertyName, RelationPathAlias: d.RelationPathAlias})
			}
		}
		metrics = append(metrics, metric)
	}
	return metrics, nil
}

// capabilityListNoLimit disables paging on bkn-backend's capability listing. The binding list is
// a scope, and a scope cannot be a page.
const capabilityListNoLimit = "-1"

// ListKNCapabilities reads the capability bindings of one knowledge network branch from the
// internal face, which answers with bare references rather than backfilled metadata.
//
// A branch that has bound nothing comes back as an empty slice and no error. Callers must not
// widen that into "everything": an unconfigured network having no scope is the intended answer.
func (b *bknBackendAccess) ListKNCapabilities(ctx context.Context, knID, branch,
	capabilityType string) ([]*interfaces.CapabilityRef, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/capabilities", b.baseURL, url.PathEscape(knID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.capability.list", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	queryValues := url.Values{}
	if branch != "" {
		queryValues.Set("branch", branch)
	}
	if capabilityType != "" {
		queryValues.Set("type", capabilityType)
	}
	// The whole list, not a page of it. bkn-backend defaults this endpoint to ten rows, and a
	// page of the bindings is not a scope: the eleventh mounted tool would be invisible to
	// search_capabilities and refused by execute_tool as "not mounted on this network", with the
	// truncation showing up nowhere in the answer. "-1" is that endpoint's disable-paging value.
	queryValues.Set("limit", capabilityListNoLimit)

	respCode, respBody, err := b.httpClient.GetNoUnmarshal(ctx, src, queryValues, header)
	if err != nil {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] ListKNCapabilities request failed, err: %v", err)
		return nil, infraErr.DefaultHTTPError(ctx, respCode,
			fmt.Sprintf("[BknBackendAccess] ListKNCapabilities request failed, err: %v", err))
	}

	if (respCode < http.StatusOK) || (respCode >= http.StatusMultipleChoices) {
		b.logger.WithContext(ctx).Errorf("[BknBackendAccess] ListKNCapabilities get resp failed, [%s], %v", src, respBody)

		var baseError httperrors.BaseError
		if err := jsoncodec.Unmarshal(respBody, &baseError); err != nil {
			b.logger.Errorf("unmalshal BaseError failed: %v\n", err)
			return nil, err
		}
		return nil, infraErr.NewHTTPError(ctx, respCode,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	if len(respBody) == 0 {
		return []*interfaces.CapabilityRef{}, nil
	}

	var response struct {
		Entries    []*interfaces.CapabilityRef `json:"entries"`
		TotalCount int                         `json:"total_count"`
	}
	if err := jsoncodec.Unmarshal(respBody, &response); err != nil {
		b.logger.Errorf("[BknBackendAccess] ListKNCapabilities unmarshal failed: %v\n", err)
		return nil, err
	}
	if response.Entries == nil {
		return []*interfaces.CapabilityRef{}, nil
	}
	// A short answer means the scope is not what the caller thinks it is, and every symptom of
	// that appears far from here — a tool missing from search, or refused by execute as unmounted.
	// Say so at the boundary where it is still explainable.
	if response.TotalCount > 0 && len(response.Entries) < response.TotalCount {
		b.logger.WithContext(ctx).Warnf(
			"[BknBackendAccess] ListKNCapabilities returned %d of %d bindings for kn_id=%s: scope is incomplete",
			len(response.Entries), response.TotalCount, knID)
	}
	return response.Entries, nil
}

// ResolveKNProxyBinding asks BKN to validate the exact mounted capability and
// return its current managed proxy mapping. No proxy identity is accepted from
// the public request.
func (b *bknBackendAccess) ResolveKNProxyBinding(ctx context.Context,
	binding interfaces.KNProxyBinding) (*interfaces.KNProxyAccount, error) {
	src := fmt.Sprintf("%s/in/v1/knowledge-networks/%s/proxy-account/resolve",
		b.baseURL, url.PathEscape(binding.KNID))
	header := common.GetHeaderForChildOperation(ctx, "bkn.proxy.resolve", 1)
	header[rest.ContentTypeKey] = rest.ContentTypeJSON

	status, body, err := b.httpClient.PostNoUnmarshal(ctx, src, header, binding)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ToolAuthorizationUnavailable", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusBadGateway, localizedText)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		var baseError httperrors.BaseError
		if decodeErr := jsoncodec.Unmarshal(body, &baseError); decodeErr != nil {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ToolAuthorizationUnavailable", map[string]any{})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return nil, infraErr.DefaultHTTPError(ctx, http.StatusBadGateway, localizedText)
		}
		return nil, infraErr.NewHTTPError(ctx, status,
			infraErr.ErrExtCommonExternalServerError, baseError)
	}

	var mapping interfaces.KNProxyAccount
	if len(body) == 0 || jsoncodec.Unmarshal(body, &mapping) != nil ||
		mapping.KNID != binding.KNID || strings.TrimSpace(mapping.ProxyAccountID) == "" ||
		mapping.ProxyAccountType != string(interfaces.AccessorTypeApp) || mapping.Version <= 0 ||
		mapping.LifecycleStatus != "active" || mapping.SyncStatus != "ready" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ToolAuthorizationUnavailable", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusServiceUnavailable, localizedText)
	}
	return &mapping, nil
}
