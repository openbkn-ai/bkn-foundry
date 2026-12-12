// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package tracesvc

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/opensearchvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/oteltracevo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/port/driven/ihttpaccess/tracequeryport"
)

type TraceQueryService struct {
	traceQueryPort tracequeryport.TraceQueryPort
	coldSpans      ColdSpanReader
}

type ColdSpanReader interface {
	ReadColdSpans(context.Context, []string) ([]json.RawMessage, error)
	ListColdSpanTraceIDs(context.Context, []string) ([]string, error)
}

// SetColdSpanReader installs the archive reader before serving requests.
func (s *TraceQueryService) SetColdSpanReader(reader ColdSpanReader) {
	s.coldSpans = reader
}

const DefaultTraceGraphSpanLimit = 1000

func New(traceQueryPort tracequeryport.TraceQueryPort) *TraceQueryService {
	return &TraceQueryService{traceQueryPort: traceQueryPort}
}

func (s *TraceQueryService) SearchTraces(ctx context.Context, query json.RawMessage) (opensearchvo.SearchResult, error) {
	return s.traceQueryPort.SearchTraces(ctx, query)
}

func (s *TraceQueryService) CountSpansByTraceIDs(ctx context.Context, traceIDs []string) (map[string]int, error) {
	unique := make([]string, 0, len(traceIDs))
	seen := make(map[string]struct{}, len(traceIDs))
	for _, traceID := range traceIDs {
		traceID = strings.TrimSpace(traceID)
		if traceID == "" {
			continue
		}
		if _, exists := seen[traceID]; exists {
			continue
		}
		seen[traceID] = struct{}{}
		unique = append(unique, traceID)
	}
	sort.Strings(unique)
	if len(unique) == 0 {
		return map[string]int{}, nil
	}
	query, err := json.Marshal(map[string]any{
		"size":  0,
		"query": map[string]any{"terms": map[string]any{"traceId.keyword": unique}},
		"aggs": map[string]any{
			"by_trace": map[string]any{
				// The selected trace IDs are a small set. Avoid building global
				// ordinals for every trace in the index after each refresh.
				"terms": map[string]any{"field": "traceId.keyword", "size": len(unique), "execution_hint": "map"},
				"aggs": map[string]any{"span_count": map[string]any{
					"cardinality": map[string]any{"field": "spanId.keyword"},
				}},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	result, err := s.traceQueryPort.SearchTraces(ctx, query)
	if err != nil {
		return nil, err
	}
	var response struct {
		Aggregations struct {
			ByTrace struct {
				Buckets []struct {
					Key       string `json:"key"`
					SpanCount struct {
						Value float64 `json:"value"`
					} `json:"span_count"`
				} `json:"buckets"`
			} `json:"by_trace"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(response.Aggregations.ByTrace.Buckets))
	for _, bucket := range response.Aggregations.ByTrace.Buckets {
		counts[bucket.Key] = int(bucket.SpanCount.Value)
	}
	return s.countColdSpans(ctx, unique, counts)
}

func (s *TraceQueryService) GetTraceGraphByTraceID(ctx context.Context, traceID string) (oteltracevo.TraceGraphResponse, bool, error) {
	traceID = strings.TrimSpace(traceID)
	query, err := json.Marshal(map[string]any{
		"size": DefaultTraceGraphSpanLimit + 1,
		"query": map[string]any{
			"term": map[string]string{
				"traceId": traceID,
			},
		},
		"sort": []map[string]any{
			{
				"startTime": map[string]string{
					"order":         "asc",
					"unmapped_type": "date",
				},
			},
			{"spanId.keyword": map[string]string{"order": "asc", "unmapped_type": "keyword"}},
		},
	})
	if err != nil {
		return oteltracevo.TraceGraphResponse{}, false, err
	}
	result, err := s.traceQueryPort.SearchTraces(ctx, query)
	if err != nil {
		return oteltracevo.TraceGraphResponse{}, false, err
	}
	spans, metadata, err := parseSpanSearchResult(result, traceID)
	if err != nil {
		return oteltracevo.TraceGraphResponse{}, false, err
	}
	cold, err := s.readColdTrace(ctx, traceID)
	if err != nil {
		return oteltracevo.TraceGraphResponse{}, false, err
	}
	if len(spans) == 0 && len(cold) == 0 {
		return oteltracevo.TraceGraphResponse{}, false, nil
	}
	spans = deduplicateSpanRecords(append(spans, cold...))
	// Apply the graph limit after ordering the union, so a cold root is not omitted
	// when the hot part alone reaches the legacy graph limit.
	if len(cold) > 0 {
		sortSpanRecords(spans)
	}
	// Deduplication must not disguise a raw-record window that may hide later Spans.
	truncated := metadata.windowIncomplete
	if len(spans) > DefaultTraceGraphSpanLimit {
		truncated = true
		spans = spans[:DefaultTraceGraphSpanLimit]
	}
	graph := buildTraceGraph(traceID, spans, truncated)
	graph.Page.RawRecordCount = metadata.rawCount
	graph.Page.LegacyEnvelope = metadata.legacyEnvelope
	return graph, true, nil
}

type searchResponse struct {
	TimedOut bool `json:"timed_out"`
	Shards   struct {
		Failed int `json:"failed"`
	} `json:"_shards"`
	Hits struct {
		Total struct {
			Value    int    `json:"value"`
			Relation string `json:"relation"`
		} `json:"total"`
		Hits []struct {
			Source json.RawMessage `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

type spanRecord struct {
	Span        oteltracevo.Span
	ServiceName string
}

type ss4oFlatSpan struct {
	TraceID      string             `json:"traceId"`
	SpanID       string             `json:"spanId"`
	ParentSpanID string             `json:"parentSpanId"`
	Name         string             `json:"name"`
	Kind         string             `json:"kind"`
	StartTime    string             `json:"startTime"`
	EndTime      string             `json:"endTime"`
	Resource     map[string]string  `json:"resource"`
	Status       oteltracevo.Status `json:"status"`
}

type spanSearchMetadata struct {
	rawCount         int
	legacyEnvelope   bool
	windowIncomplete bool
}

func spansFromSearchResult(result opensearchvo.SearchResult, traceID string) ([]spanRecord, error) {
	records, _, err := parseSpanSearchResult(result, traceID)
	return records, err
}

func parseSpanSearchResult(result opensearchvo.SearchResult, traceID string) ([]spanRecord, spanSearchMetadata, error) {
	var response searchResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, spanSearchMetadata{}, err
	}
	if response.TimedOut || response.Shards.Failed > 0 {
		return nil, spanSearchMetadata{}, ErrSpanPageIncomplete
	}
	metadata := spanSearchMetadata{rawCount: len(response.Hits.Hits)}
	exhausted := response.Hits.Total.Relation == "eq" && response.Hits.Total.Value <= metadata.rawCount
	metadata.windowIncomplete = !exhausted && (metadata.rawCount >= DefaultTraceGraphSpanLimit+1 || response.Hits.Total.Value > metadata.rawCount)
	var records []spanRecord
	for _, hit := range response.Hits.Hits {
		items, legacy := spanRecordsFromSource(hit.Source, traceID)
		metadata.legacyEnvelope = metadata.legacyEnvelope || legacy
		records = append(records, items...)
	}
	return records, metadata, nil
}

func spanRecordsFromSource(source json.RawMessage, traceID string) ([]spanRecord, bool) {
	var traceData oteltracevo.TraceData
	if err := json.Unmarshal(source, &traceData); err == nil && len(traceData.ResourceSpans) > 0 {
		return spansFromTraceData(traceData, traceID), true
	}
	var flatSpan ss4oFlatSpan
	if err := json.Unmarshal(source, &flatSpan); err == nil && isSS4OFlatSpan(flatSpan, traceID) {
		return []spanRecord{{Span: oteltracevo.Span{
			TraceID: flatSpan.TraceID, SpanID: flatSpan.SpanID, ParentSpanID: flatSpan.ParentSpanID,
			Name: flatSpan.Name, Kind: flatSpan.Kind, StartTimeUnixNano: rfc3339ToNanoString(flatSpan.StartTime),
			EndTimeUnixNano: rfc3339ToNanoString(flatSpan.EndTime), Status: flatSpan.Status,
		}, ServiceName: flatSpan.Resource["service.name"]}}, false
	}
	var span oteltracevo.Span
	if err := json.Unmarshal(source, &span); err == nil && isOTLPSpan(span, traceID) {
		return []spanRecord{{Span: span}}, false
	}
	return nil, false
}

func isSS4OFlatSpan(span ss4oFlatSpan, traceID string) bool {
	return span.TraceID == traceID && span.SpanID != "" && (span.StartTime != "" || span.EndTime != "")
}

func isOTLPSpan(span oteltracevo.Span, traceID string) bool {
	return span.TraceID == traceID && span.SpanID != "" && (span.StartTimeUnixNano != "" || span.EndTimeUnixNano != "")
}

func spansFromTraceData(traceData oteltracevo.TraceData, traceID string) []spanRecord {
	var records []spanRecord
	for _, resourceSpan := range traceData.ResourceSpans {
		serviceName := resourceAttribute(resourceSpan.Resource, "service.name")
		for _, scopeSpan := range resourceSpan.ScopeSpans {
			for _, span := range scopeSpan.Spans {
				if span.TraceID == traceID {
					records = append(records, spanRecord{Span: span, ServiceName: serviceName})
				}
			}
		}
	}
	return records
}

func deduplicateSpanRecords(records []spanRecord) []spanRecord {
	seen := map[string]struct{}{}
	unique := make([]spanRecord, 0, len(records))
	for _, record := range records {
		if record.Span.SpanID == "" {
			unique = append(unique, record)
			continue
		}
		if _, ok := seen[record.Span.SpanID]; ok {
			continue
		}
		seen[record.Span.SpanID] = struct{}{}
		unique = append(unique, record)
	}
	return unique
}

func sortSpanRecords(records []spanRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		left, _ := parseNano(records[i].Span.StartTimeUnixNano)
		right, _ := parseNano(records[j].Span.StartTimeUnixNano)
		if left == right {
			return records[i].Span.SpanID < records[j].Span.SpanID
		}
		return left < right
	})
}

func buildTraceGraph(traceID string, records []spanRecord, truncated bool) oteltracevo.TraceGraphResponse {
	sortSpanRecords(records)

	response := oteltracevo.TraceGraphResponse{
		TraceID: traceID,
		Status:  "ok",
	}
	seen := map[string]struct{}{}
	partialReasons := map[string]struct{}{}
	var minStart, maxEnd int64
	for i, record := range records {
		span := record.Span
		start, startOK := parseNano(span.StartTimeUnixNano)
		end, endOK := parseNano(span.EndTimeUnixNano)
		duration := int64(0)
		if !startOK || !endOK || end < start {
			partialReasons["invalid_span_timestamp"] = struct{}{}
			end = start
		} else {
			duration = end - start
		}
		if i == 0 || start < minStart {
			minStart = start
		}
		if end > maxEnd {
			maxEnd = end
		}
		status := spanStatus(span.Status)
		if status == "error" {
			response.Status = "error"
		}
		seen[span.SpanID] = struct{}{}
		response.Data.Nodes = append(response.Data.Nodes, oteltracevo.TraceGraphNode{
			SpanID:       span.SpanID,
			ParentSpanID: span.ParentSpanID,
			Name:         span.Name,
			Kind:         span.Kind,
			ServiceName:  record.ServiceName,
			Status:       status,
			ErrorMessage: span.Status.Message,
			StartNano:    start,
			EndNano:      end,
			DurationNano: duration,
		})
	}
	for _, node := range response.Data.Nodes {
		if node.ParentSpanID == "" {
			continue
		}
		if _, ok := seen[node.ParentSpanID]; !ok {
			// A server span may legitimately start at the OpenBKN boundary while
			// its remote Agent parent is retained only through trace propagation.
			if strings.EqualFold(node.Kind, "server") {
				continue
			}
			if truncated {
				// Only absence from the loaded window is known. The parent may
				// be uncollected or outside the read; do not assert either.
				partialReasons["parent_outside_display"] = struct{}{}
			} else {
				partialReasons["orphan_span"] = struct{}{}
			}
			continue
		}
		response.Data.Edges = append(response.Data.Edges, oteltracevo.TraceGraphEdge{
			ID:       "edge:" + strconv.Itoa(len(response.Data.Edges)+1),
			ParentID: node.ParentSpanID,
			ChildID:  node.SpanID,
			EdgeType: "parent_child",
		})
	}
	response.DurationNano = maxEnd - minStart
	if response.DurationNano < 0 {
		response.DurationNano = 0
	}
	response.Page.NodeCount = len(response.Data.Nodes)
	response.Page.EdgeCount = len(response.Data.Edges)
	response.Page.Truncated = truncated
	if truncated {
		partialReasons["trace_query_truncated"] = struct{}{}
	}
	response.PartialReasons = sortedKeys(partialReasons)
	response.Partial = len(response.PartialReasons) > 0
	return response
}

func resourceAttribute(resource oteltracevo.Resource, key string) string {
	for _, attribute := range resource.Attributes {
		if attribute.Key == key {
			return attribute.Value.StringValue
		}
	}
	return ""
}

func spanStatus(status oteltracevo.Status) string {
	switch strings.ToUpper(status.Code) {
	case "STATUS_CODE_ERROR", "ERROR":
		return "error"
	default:
		return "ok"
	}
}

func parseNano(value string) (int64, bool) {
	parsed, err := strconv.ParseInt(value, 10, 64)
	return parsed, err == nil
}

func rfc3339ToNanoString(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(parsed.UnixNano(), 10)
}

func sortedKeys(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
