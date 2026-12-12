// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

var (
	ErrDocumentNotFound = errors.New("opensearch document not found")
	ErrVersionConflict  = errors.New("opensearch version conflict")
)

type Document struct {
	Version     int64
	Source      []byte
	SeqNo       int64
	PrimaryTerm int64
}

type MultiGetDocument struct {
	ID     string
	Found  bool
	Source []byte
}

// AdmissionMetrics is the small, read-only OpenSearch health sample used by
// Trace admission. Capacity is disk utilization across the reported nodes;
// heap is the aggregate JVM heap utilization. Both values are normalized to
// [0,1] and are intentionally sampled directly from OpenSearch rather than
// inferred from application traffic.
type AdmissionMetrics struct {
	Capacity  float64
	Heap      float64
	SampledAt time.Time
}

type StatusError struct {
	Operation  string
	StatusCode int
	Body       string
	// Type is the bounded OpenSearch exception identifier, without its reason,
	// document content, query text or other potentially sensitive response data.
	Type string
}

func (e *StatusError) Error() string {
	detail := e.Body
	if e.Type != "" {
		detail = e.Type
	}
	return fmt.Sprintf(
		"opensearch %s failed with status %d: %s",
		e.Operation, e.StatusCode, detail,
	)
}

func IsPermanentStatusError(err error) bool {
	var statusError *StatusError
	if !errors.As(err, &statusError) {
		return false
	}
	switch statusError.StatusCode {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly,
		http.StatusTooManyRequests:
		return false
	default:
		return statusError.StatusCode >= http.StatusBadRequest &&
			statusError.StatusCode < http.StatusInternalServerError
	}
}

type Client struct {
	api *opensearchapi.Client
}

type AuthConfig struct {
	Enabled  bool
	Username string
	Password string
}

// New creates a Trace adapter for the configured OpenSearch endpoint.
func New(endpoint string, auth AuthConfig, timeout time.Duration) (*Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("opensearch endpoint must be an absolute HTTP or HTTPS URL")
	}
	if (parsed.Path != "" && parsed.Path != "/") || parsed.User != nil || parsed.ForceQuery ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("opensearch endpoint must contain only a scheme, host and optional port")
	}

	port := 80
	if parsed.Scheme == "https" {
		port = 443
	}
	if value := parsed.Port(); value != "" {
		port, err = strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("opensearch endpoint port is invalid")
		}
	}
	host := parsed.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	config := rest.OpenSearchClientConfig{
		Protocol: parsed.Scheme,
		Host:     host,
		Port:     port,
	}
	if auth.Enabled {
		config.Username = auth.Username
		config.Password = auth.Password
	}
	api := rest.NewOpenSearchClientWithTimeout(config, timeout)
	if api == nil {
		return nil, errors.New("initialize opensearch SDK client")
	}
	return NewWithClient(api), nil
}

// NewWithClient wraps an existing SDK client. Closing the adapter closes the SDK client.
func NewWithClient(api *opensearchapi.Client) *Client {
	return &Client{api: api}
}

func (c *Client) Close() {
	if c != nil && c.api != nil {
		_ = c.api.Close()
	}
}

func (c *Client) stream(ctx context.Context, method string, req opensearch.Request) (*http.Response, error) {
	request, err := req.GetRequest(method)
	if err != nil {
		return nil, err
	}
	return c.api.Client.Stream(request.WithContext(ctx))
}

// ReadAdmissionMetrics reads the OpenSearch node filesystem and JVM stats.
// Missing or non-positive totals are errors: a caller must not turn an
// unavailable health source into a fabricated healthy budget.
func (c *Client) ReadAdmissionMetrics(ctx context.Context) (AdmissionMetrics, error) {
	if c == nil || c.api == nil {
		return AdmissionMetrics{}, errors.New("opensearch client is not configured")
	}
	request := opensearchapi.NodesStatsReq{Metric: []string{"jvm", "fs"}}
	resp, err := c.stream(ctx, http.MethodGet, request)
	if err != nil {
		return AdmissionMetrics{}, fmt.Errorf("execute opensearch admission metrics request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return AdmissionMetrics{}, fmt.Errorf("opensearch admission metrics returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Nodes map[string]struct {
			FS struct {
				Total struct {
					TotalInBytes     int64 `json:"total_in_bytes"`
					AvailableInBytes int64 `json:"available_in_bytes"`
				} `json:"total"`
			} `json:"fs"`
			JVM struct {
				Mem struct {
					HeapUsedInBytes int64 `json:"heap_used_in_bytes"`
					HeapMaxInBytes  int64 `json:"heap_max_in_bytes"`
				} `json:"mem"`
			} `json:"jvm"`
		} `json:"nodes"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&payload); err != nil {
		return AdmissionMetrics{}, fmt.Errorf("decode opensearch admission metrics: %w", err)
	}
	var totalBytes, availableBytes, heapUsedBytes, heapMaxBytes int64
	for _, node := range payload.Nodes {
		totalBytes += node.FS.Total.TotalInBytes
		availableBytes += node.FS.Total.AvailableInBytes
		heapUsedBytes += node.JVM.Mem.HeapUsedInBytes
		heapMaxBytes += node.JVM.Mem.HeapMaxInBytes
	}
	if totalBytes <= 0 || availableBytes < 0 || heapMaxBytes <= 0 || heapUsedBytes < 0 {
		return AdmissionMetrics{}, errors.New("opensearch admission metrics omitted positive filesystem or heap totals")
	}
	capacity := 1 - float64(availableBytes)/float64(totalBytes)
	heap := float64(heapUsedBytes) / float64(heapMaxBytes)
	return AdmissionMetrics{Capacity: clampAdmissionRatio(capacity), Heap: clampAdmissionRatio(heap), SampledAt: time.Now().UTC()}, nil
}

func clampAdmissionRatio(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

// EnsureTraceTimestampPipeline installs the OpenSearch-side compatibility
// repair for the Collector's SS4O trace encoder. The affected upstream encoder
// serializes @timestamp as Go's zero time while retaining span startTime. The
// condition deliberately requires a traceId, so logs never enter this path.
func (c *Client) EnsureTraceTimestampPipeline(ctx context.Context, name string, traceIndex string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	traceIndex = strings.Trim(strings.TrimSpace(traceIndex), "/")
	if traceIndex == "" {
		return errors.New("trace index is required when trace timestamp pipeline is enabled")
	}
	c.deleteLegacyTraceTimestampTemplate(ctx)
	body, err := json.Marshal(map[string]any{
		"description": "Repair zero @timestamp on OpenTelemetry SS4O trace spans from startTime.",
		"processors": []map[string]any{{
			"script": map[string]any{
				"lang":   "painless",
				"if":     "ctx.containsKey('traceId') && ctx.containsKey('startTime') && ctx.startTime != null && (!ctx.containsKey('@timestamp') || ctx['@timestamp'] == null || ctx['@timestamp'] == '0001-01-01T00:00:00Z')",
				"source": "ctx['@timestamp'] = ctx.startTime",
			},
		}},
	})
	if err != nil {
		return fmt.Errorf("encode trace timestamp pipeline: %w", err)
	}
	resp, err := c.api.Ingest.PutPipeline(ctx, opensearchapi.IngestPutPipelineReq{
		ID: name, BodyReader: bytes.NewReader(body),
	})
	if err := responseError("put trace timestamp pipeline", resp.Inspect().Response, err); err != nil {
		return err
	}

	indexSettings := map[string]string{"index.default_pipeline": name}
	indexSettingsBody, err := json.Marshal(indexSettings)
	if err != nil {
		return fmt.Errorf("encode trace index default pipeline setting: %w", err)
	}
	err = c.putIndexSettings(ctx, traceIndex, indexSettingsBody)
	var status *StatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		// Create the exact Trace index before the Collector writes its first document.
		indexDefinition, err := json.Marshal(map[string]any{"settings": indexSettings})
		if err != nil {
			return fmt.Errorf("encode trace index default pipeline definition: %w", err)
		}
		if err := c.EnsureIndex(ctx, traceIndex, indexDefinition); err != nil {
			return fmt.Errorf("create trace index default pipeline: %w", err)
		}
		return c.putIndexSettings(ctx, traceIndex, indexSettingsBody)
	}
	return err
}

// deleteLegacyTraceTimestampTemplate removes the legacy settings-only template,
// which could suppress matching SS4O mappings.
func (c *Client) deleteLegacyTraceTimestampTemplate(ctx context.Context) {
	_, _ = c.api.Indices.DeleteIndexTemplate(ctx, opensearchapi.IndicesDeleteIndexTemplateReq{
		Name: "bkn-trace-timestamp-default",
	})
}

func (c *Client) putIndexSettings(ctx context.Context, index string, body []byte) error {
	resp, err := c.api.Indices.PutSettings(ctx, &opensearchapi.IndicesPutSettingsReq{
		Indices: []string{index}, BodyReader: bytes.NewReader(body),
	})
	return responseError("trace index default pipeline setting", resp.Inspect().Response, err)
}

func (c *Client) Search(ctx context.Context, index string, query []byte) ([]byte, error) {
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{strings.TrimLeft(index, "/")}, BodyReader: bytes.NewReader(query),
	})
	raw := resp.Inspect().Response
	var partial *opensearchapi.PartialSearchError
	if errors.As(err, &partial) {
		// Preserve the original search response for callers that inspect shard outcomes.
		return raw.HijackBody(), nil
	}
	if err := responseError("search", raw, err); err != nil {
		return nil, err
	}
	return raw.HijackBody(), nil
}

// DeleteByQuery is used only after an archive bundle has been verified. The
// caller provides a frozen identity filter; it must never be a moving cutoff.
func (c *Client) DeleteByQuery(ctx context.Context, index string, query []byte) error {
	resp, err := c.api.DeleteByQuery(ctx, &opensearchapi.DeleteByQueryReq{
		Indices: []string{strings.TrimLeft(index, "/")}, BodyReader: bytes.NewReader(query),
		Params: &opensearchapi.DeleteByQueryParams{Conflicts: "proceed", Refresh: "true", WaitForCompletion: new(true)},
	})
	if err := responseError("delete-by-query", resp.Inspect().Response, err); err != nil {
		return err
	}
	var result struct {
		TimedOut  *bool              `json:"timed_out"`
		Total     *int64             `json:"total"`
		Deleted   *int64             `json:"deleted"`
		Conflicts *int64             `json:"version_conflicts"`
		Failed    *int64             `json:"failed"`
		Failures  *[]json.RawMessage `json:"failures"`
	}
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return fmt.Errorf("decode delete-by-query result: %w", err)
	}
	if result.TimedOut == nil || result.Total == nil || result.Deleted == nil || result.Conflicts == nil || result.Failures == nil {
		return fmt.Errorf("delete-by-query result lacks completion metadata")
	}
	if *result.TimedOut || *result.Total < 0 || *result.Deleted < 0 || *result.Conflicts != 0 || len(*result.Failures) != 0 || result.Failed != nil && *result.Failed != 0 || *result.Total != *result.Deleted {
		return fmt.Errorf("delete-by-query did not completely delete frozen candidates")
	}
	return nil
}

func (c *Client) IndexDocument(ctx context.Context, index string, documentID string, body []byte) ([]byte, error) {
	return c.putDocument(ctx, index, documentID, body, nil)
}

func (c *Client) IndexSearchableDocument(ctx context.Context, index, id string, body []byte) ([]byte, error) {
	return c.putDocument(ctx, index, id, body, &opensearchapi.IndexParams{Refresh: opensearchapi.RefreshWaitFor})
}

func (c *Client) IndexDocumentVersion(
	ctx context.Context, index, documentID string, version uint64, body []byte,
) ([]byte, error) {
	if version > math.MaxInt {
		return nil, errors.New("opensearch external document version exceeds signed integer range")
	}
	return c.putDocument(ctx, index, documentID, body, &opensearchapi.IndexParams{
		Version: new(int(version)), VersionType: "external",
	})
}

func (c *Client) MultiGetDocuments(
	ctx context.Context, index string, documentIDs []string,
) ([]MultiGetDocument, error) {
	body, err := json.Marshal(struct {
		IDs []string `json:"ids"`
	}{IDs: documentIDs})
	if err != nil {
		return nil, fmt.Errorf("encode opensearch multi-get request: %w", err)
	}
	resp, err := c.api.MGet(ctx, opensearchapi.MGetReq{
		Index: strings.TrimLeft(index, "/"), BodyReader: bytes.NewReader(body),
	})
	if err := responseError("multi-get", resp.Inspect().Response, err); err != nil {
		return nil, err
	}
	documents := make([]MultiGetDocument, 0, len(resp.Docs))
	for _, item := range resp.Docs {
		switch item.Type() {
		case opensearchapi.MGetRespItemGetResultType:
			doc, err := item.GetResult()
			if err != nil {
				return nil, err
			}
			documents = append(documents, MultiGetDocument{ID: doc.ID, Found: doc.Found, Source: doc.Source})
		case opensearchapi.MGetRespItemMultiGetErrorType:
			doc, err := item.MultiGetError()
			if err != nil {
				return nil, err
			}
			documents = append(documents, MultiGetDocument{ID: doc.ID})
		default:
			return nil, errors.New("opensearch multi-get response contains an unknown document result")
		}
	}
	return documents, nil
}

func (c *Client) CreateDocument(ctx context.Context, index string, documentID string, body []byte) ([]byte, error) {
	return c.putDocument(ctx, index, documentID, body, &opensearchapi.IndexParams{OpType: "create"})
}

func (c *Client) UpdateDocument(ctx context.Context, index string, documentID string, body []byte, seqNo, primaryTerm int64) ([]byte, error) {
	return c.putDocument(ctx, index, documentID, body, &opensearchapi.IndexParams{
		IfSeqNo: new(int(seqNo)), IfPrimaryTerm: new(int(primaryTerm)),
	})
}

func (c *Client) GetDocument(ctx context.Context, index string, documentID string) (Document, error) {
	resp, err := c.api.Doc.Get(ctx, opensearchapi.GetReq{
		Index: strings.TrimLeft(index, "/"), ID: strings.TrimLeft(documentID, "/"),
	})
	raw := resp.Inspect().Response
	if raw != nil && raw.StatusCode == http.StatusNotFound {
		return Document{}, ErrDocumentNotFound
	}
	if err := responseError("get", raw, err); err != nil {
		return Document{}, err
	}
	doc := Document{Source: resp.Source}
	if resp.SeqNo != nil {
		doc.SeqNo = *resp.SeqNo
	}
	if resp.PrimaryTerm != nil {
		doc.PrimaryTerm = *resp.PrimaryTerm
	}
	return doc, nil
}

func (c *Client) putDocument(ctx context.Context, index, id string, body []byte, params *opensearchapi.IndexParams) ([]byte, error) {
	resp, err := c.api.Doc.Index(ctx, opensearchapi.IndexReq{
		Index: strings.TrimLeft(index, "/"), ID: strings.TrimLeft(id, "/"),
		Body: bytes.NewReader(body), Params: params,
	})
	raw := resp.Inspect().Response
	if raw != nil && raw.StatusCode == http.StatusConflict {
		return nil, ErrVersionConflict
	}
	if err := responseError("index", raw, err); err != nil {
		return nil, err
	}
	return raw.HijackBody(), nil
}

func (c *Client) EnsureIndex(ctx context.Context, index string, mapping []byte) error {
	exists, err := c.IndexExists(ctx, index)
	if err != nil {
		return fmt.Errorf("check opensearch index: %w", err)
	}
	if exists {
		return c.ensureMapping(ctx, index, mapping)
	}

	resp, err := c.api.Indices.Create(ctx, opensearchapi.IndicesCreateReq{
		Index: strings.TrimLeft(index, "/"), BodyReader: bytes.NewReader(mapping),
	})
	raw := resp.Inspect().Response
	if raw != nil && raw.StatusCode == http.StatusBadRequest &&
		responseErrorType(raw.RawBody()) == "resource_already_exists_exception" {
		var definition struct {
			Mappings json.RawMessage `json:"mappings"`
		}
		if err := json.Unmarshal(mapping, &definition); err != nil {
			return fmt.Errorf("decode opensearch index definition: %w", err)
		}
		if len(definition.Mappings) == 0 {
			return nil
		}
		return c.ensureMapping(ctx, index, mapping)
	}
	return responseError("create-index", raw, err)
}

// EnsureMapping additively applies the mapping portion of an index definition
// to an existing index or alias. OpenSearch permits adding fields without
// rewriting existing documents.
func (c *Client) EnsureMapping(ctx context.Context, index string, indexDefinition []byte) error {
	return c.ensureMapping(ctx, index, indexDefinition)
}

// GetMappings reads each concrete target's mappings without modifying an alias.
func (c *Client) GetMappings(ctx context.Context, index string) (map[string]json.RawMessage, error) {
	resp, err := c.api.Indices.GetMapping(ctx, &opensearchapi.IndicesGetMappingReq{
		Indices: []string{strings.TrimLeft(index, "/")},
	})
	raw := resp.Inspect().Response
	if err := responseError("mapping read", raw, err); err != nil {
		return nil, err
	}
	// Archive validation needs the original mapping, including fields outside the SDK model.
	var payload map[string]struct {
		Mappings json.RawMessage `json:"mappings"`
	}
	if err := json.Unmarshal(raw.RawBody(), &payload); err != nil {
		return nil, fmt.Errorf("decode opensearch mappings: %w", err)
	}
	if len(payload) == 0 {
		return nil, errors.New("opensearch mappings contain no concrete targets")
	}
	mappings := make(map[string]json.RawMessage, len(payload))
	for target, entry := range payload {
		if strings.TrimSpace(target) == "" || len(entry.Mappings) == 0 || string(entry.Mappings) == "null" {
			return nil, errors.New("opensearch concrete target mapping is missing")
		}
		mappings[target] = entry.Mappings
	}
	return mappings, nil
}

func (c *Client) AliasExists(ctx context.Context, alias string) (bool, error) {
	resp, err := c.api.Indices.GetAlias(ctx, &opensearchapi.IndicesGetAliasReq{
		Name: []string{strings.TrimLeft(alias, "/")},
	})
	return resourceExists(resp.Inspect().Response, err)
}

func (c *Client) IndexExists(ctx context.Context, index string) (bool, error) {
	resp, err := c.api.Indices.Exists(ctx, &opensearchapi.IndicesExistsReq{
		Indices: []string{strings.TrimLeft(index, "/")},
	})
	return resourceExists(resp, err)
}

func resourceExists(resp *opensearch.Response, err error) (bool, error) {
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err := responseError("existence check", resp, err); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Client) CountDocuments(ctx context.Context, index string) (uint64, error) {
	resp, err := c.api.Count(ctx, &opensearchapi.CountReq{Indices: []string{strings.TrimLeft(index, "/")}})
	if err := responseError("count", resp.Inspect().Response, err); err != nil {
		return 0, err
	}
	if resp.Count < 0 {
		return 0, errors.New("opensearch count returned a negative result")
	}
	return uint64(resp.Count), nil
}

func (c *Client) RefreshIndex(ctx context.Context, index string) error {
	resp, err := c.api.Indices.Refresh(ctx, &opensearchapi.IndicesRefreshReq{
		Indices: []string{strings.TrimLeft(index, "/")},
	})
	return responseError("refresh", resp.Inspect().Response, err)
}

func (c *Client) SwitchAlias(ctx context.Context, alias, index string) error {
	body, err := json.Marshal(map[string]any{
		"actions": []map[string]any{
			{"remove": map[string]any{"index": "*", "alias": alias, "must_exist": false}},
			{"add": map[string]any{"index": index, "alias": alias}},
		},
	})
	if err != nil {
		return err
	}
	resp, err := c.api.Indices.UpdateAliases(ctx, &opensearchapi.IndicesUpdateAliasesReq{BodyReader: bytes.NewReader(body)})
	return responseError("alias switch", resp.Inspect().Response, err)
}

func (c *Client) ensureMapping(ctx context.Context, index string, indexDefinition []byte) error {
	var definition struct {
		Mappings json.RawMessage `json:"mappings"`
	}
	if err := json.Unmarshal(indexDefinition, &definition); err != nil {
		return fmt.Errorf("decode opensearch index mapping: %w", err)
	}
	if len(definition.Mappings) == 0 {
		return fmt.Errorf("opensearch index definition is missing mappings")
	}

	resp, err := c.api.Indices.PutMapping(ctx, &opensearchapi.IndicesPutMappingReq{
		Indices: []string{strings.TrimLeft(index, "/")}, BodyReader: bytes.NewReader(definition.Mappings),
	})
	return responseError("update-mapping", resp.Inspect().Response, err)
}

func responseError(operation string, resp *opensearch.Response, err error) error {
	if resp != nil && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices) {
		return &StatusError{
			Operation: operation, StatusCode: resp.StatusCode, Type: responseErrorType(resp.RawBody()),
		}
	}
	if errors.Is(err, opensearch.ErrJSONUnmarshalBody) {
		return fmt.Errorf("opensearch %s: %w", operation, opensearch.ErrJSONUnmarshalBody)
	}
	if err != nil {
		return fmt.Errorf("opensearch %s: %w", operation, err)
	}
	return nil
}

func responseErrorType(raw []byte) string {
	var result struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &result) != nil || len(result.Error.Type) > 128 {
		return ""
	}
	for _, r := range result.Error.Type {
		if r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return ""
		}
	}
	return result.Error.Type
}
