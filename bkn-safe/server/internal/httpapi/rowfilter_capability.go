// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/config"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	rowfiltersocket "github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
)

const (
	rowFilterCapabilityPath      = "/api/ontology-query/in/v1/row-filter-capabilities"
	rowFilterAccountIDHeader     = "x-account-id"
	rowFilterAccountTypeHeader   = "x-account-type"
	rowFilterOperatorAccountType = "user"
)

// NewRowFilterPublishedObjectTypeResolver connects the Core-owned row-filter
// management service to ontology-query's published-model capability contract.
// The upstream is mandatory: management writes must fail closed when it is
// unavailable, rather than accepting a policy which a read path cannot safely
// enforce.
func NewRowFilterPublishedObjectTypeResolver(upstream, relationUpstream config.UpstreamConfig) (RowFilterPublishedObjectTypeResolver, error) {
	baseURL, err := url.ParseRequestURI(upstream.BaseURL)
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return nil, fmt.Errorf("invalid ontology-query base URL")
	}
	if upstream.Timeout <= 0 {
		return nil, fmt.Errorf("ontology-query timeout must be positive")
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	relationURL, err := url.ParseRequestURI(relationUpstream.BaseURL)
	if err != nil || relationURL.Scheme == "" || relationURL.Host == "" || relationUpstream.Timeout <= 0 {
		return nil, fmt.Errorf("invalid BKN backend upstream")
	}
	relationURL.Path = strings.TrimRight(relationURL.Path, "/") + "/api/bkn-backend/in/v1/data-permission-relations"
	baseURL.Path = basePath + rowFilterCapabilityPath
	return &rowFilterPublishedObjectTypeResolver{endpoint: baseURL.String(), relationEndpoint: relationURL.String(), client: &http.Client{Timeout: upstream.Timeout}, relationClient: &http.Client{Timeout: relationUpstream.Timeout}}, nil
}

type rowFilterPublishedObjectTypeResolver struct {
	endpoint         string
	relationEndpoint string
	client           *http.Client
	relationClient   *http.Client
}

func (resolver *rowFilterPublishedObjectTypeResolver) ResolvePublishedObjectType(ctx context.Context, operatorID, objectTypeRef string) (rowfiltersocket.PublishedObjectType, error) {
	if operatorID == "" {
		return rowfiltersocket.PublishedObjectType{}, fmt.Errorf("row-filter capability operator is required")
	}
	payload, err := json.Marshal(struct {
		ObjectTypeRef string `json:"object_type_ref"`
	}{ObjectTypeRef: objectTypeRef})
	if err != nil {
		return rowfiltersocket.PublishedObjectType{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, resolver.endpoint, bytes.NewReader(payload))
	if err != nil {
		return rowfiltersocket.PublishedObjectType{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(rowFilterAccountIDHeader, operatorID)
	request.Header.Set(rowFilterAccountTypeHeader, rowFilterOperatorAccountType)
	response, err := resolver.client.Do(request)
	if err != nil {
		return rowfiltersocket.PublishedObjectType{}, fmt.Errorf("row-filter capability request: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return rowfiltersocket.PublishedObjectType{}, fmt.Errorf("row-filter capability upstream returned status %d", response.StatusCode)
	}
	var capability rowfiltersocket.PublishedObjectType
	decoder := json.NewDecoder(response.Body)
	if err := decoder.Decode(&capability); err != nil {
		return rowfiltersocket.PublishedObjectType{}, fmt.Errorf("decode row-filter capability: %w", err)
	}
	if capability.ObjectTypeRef != objectTypeRef {
		return rowfiltersocket.PublishedObjectType{}, fmt.Errorf("row-filter capability object type mismatch")
	}
	return capability, nil
}

// ResolveRelationPath invokes BKN's private, bounded relation evaluator using
// the validated publisher identity. The requested path is not user input on
// the data-query surface: it comes from the versioned permission configuration.
func (resolver *rowFilterPublishedObjectTypeResolver) ResolveRelationPath(ctx context.Context, actor string, body datapolicy.RelationPathRequest) (datapolicy.RelationPathResponse, error) {
	if actor == "" {
		return datapolicy.RelationPathResponse{}, fmt.Errorf("relation permission actor is required")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return datapolicy.RelationPathResponse{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, resolver.relationEndpoint, bytes.NewReader(payload))
	if err != nil {
		return datapolicy.RelationPathResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(rowFilterAccountIDHeader, actor)
	request.Header.Set(rowFilterAccountTypeHeader, rowFilterOperatorAccountType)
	response, err := resolver.relationClient.Do(request)
	if err != nil {
		return datapolicy.RelationPathResponse{}, fmt.Errorf("relation permission resolution: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return datapolicy.RelationPathResponse{}, fmt.Errorf("relation permission upstream returned status %d", response.StatusCode)
	}
	var result datapolicy.RelationPathResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return datapolicy.RelationPathResponse{}, err
	}
	if result.Version == "" || (!body.ValidateOnly && result.Version != body.Path.Version) || len(result.Values) > 1000 {
		return datapolicy.RelationPathResponse{}, fmt.Errorf("invalid relation permission result")
	}
	if result.Relation != nil {
		if body.ValidateOnly || len(result.Values) != 0 {
			return datapolicy.RelationPathResponse{}, fmt.Errorf("unexpected relation membership result")
		}
		scope, err := relationfilter.Normalize(*result.Relation)
		if err != nil {
			return datapolicy.RelationPathResponse{}, err
		}
		result.Relation = &scope
	}
	return result, nil
}
