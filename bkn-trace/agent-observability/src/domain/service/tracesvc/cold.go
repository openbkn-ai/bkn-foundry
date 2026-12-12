// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package tracesvc

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/oteltracevo"
)

func (s *TraceQueryService) readColdTrace(ctx context.Context, traceID string) ([]spanRecord, error) {
	if s.coldSpans == nil {
		return nil, nil
	}
	sources, err := s.coldSpans.ReadColdSpans(ctx, []string{traceID})
	if err != nil {
		return nil, err
	}
	records := make([]spanRecord, 0, len(sources))
	for _, source := range sources {
		spans, _ := spanRecordsFromSource(source, traceID)
		if len(spans) != 1 {
			return nil, errors.New("invalid cold Span trace identity")
		}
		records = append(records, spans[0])
	}
	return records, nil
}

func (s *TraceQueryService) ListTraceSpanPage(ctx context.Context, traceID, after string) (SpanPage, error) {
	page, err := s.listHotTraceSpanPage(ctx, traceID, after)
	if err != nil {
		return page, err
	}
	cold, err := s.readColdTrace(ctx, traceID)
	if err != nil || len(cold) == 0 {
		return page, err
	}
	// Unseen hot spans sort after the final hot entry on this page. The merged
	// response can use that same ordered cursor without skipping any cold span.
	entries := make(map[string]oteltracevo.TraceGraphNode, len(page.Entries)+len(cold))
	for _, n := range page.Entries {
		entries[n.SpanID] = n
	}
	for _, record := range cold {
		span := record.Span
		if span.SpanID <= after {
			continue
		}
		if _, found := entries[span.SpanID]; found {
			continue
		}
		start, ok := parseNano(span.StartTimeUnixNano)
		end, endOK := parseNano(span.EndTimeUnixNano)
		if !ok || !endOK || end < start {
			end = start
		}
		entries[span.SpanID] = oteltracevo.TraceGraphNode{SpanID: span.SpanID, ParentSpanID: span.ParentSpanID, Name: span.Name, Kind: span.Kind, ServiceName: record.ServiceName, Status: spanStatus(span.Status), StartNano: start, EndNano: end, DurationNano: end - start}
	}
	keys := make([]string, 0, len(entries))
	for id := range entries {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	page.HasMore = page.HasMore || len(keys) > SpanBrowsePageSize
	keys = keys[:min(SpanBrowsePageSize, len(keys))]
	page.Entries = page.Entries[:0]
	for _, id := range keys {
		page.Entries = append(page.Entries, entries[id])
	}
	page.AfterKey = ""
	if page.HasMore && len(keys) != 0 {
		page.AfterKey = keys[len(keys)-1]
	}
	return page, nil
}

func (s *TraceQueryService) countColdSpans(ctx context.Context, ids []string, counts map[string]int) (map[string]int, error) {
	if s.coldSpans == nil {
		return counts, nil
	}
	sources, err := s.coldSpans.ReadColdSpans(ctx, ids)
	if err != nil {
		matched, catalogErr := s.coldSpans.ListColdSpanTraceIDs(ctx, ids)
		if catalogErr != nil {
			return nil, errors.Join(err, catalogErr)
		}
		for _, id := range matched {
			delete(counts, id)
		}
		return counts, nil
	}
	if len(sources) == 0 {
		return counts, nil
	}
	cold := map[string][]string{}
	for _, source := range sources {
		var id struct {
			Trace string `json:"traceId"`
			Span  string `json:"spanId"`
		}
		if json.Unmarshal(source, &id) != nil || id.Trace == "" || id.Span == "" {
			return nil, errors.New("invalid cold Span identity")
		}
		cold[id.Trace] = append(cold[id.Trace], id.Span)
	}
	withoutColdCounts := func() map[string]int {
		for id := range cold {
			delete(counts, id)
		}
		return counts
	}
	filters := map[string]any{}
	for id, spans := range cold {
		filters[id] = map[string]any{"bool": map[string]any{"filter": []any{
			map[string]any{"term": map[string]string{"traceId.keyword": id}},
			map[string]any{"terms": map[string][]string{"spanId.keyword": spans}},
		}}}
	}
	q, err := json.Marshal(map[string]any{"size": 0, "aggs": map[string]any{"overlap": map[string]any{"filters": map[string]any{"filters": filters}, "aggs": map[string]any{"unique_spans": map[string]any{"cardinality": map[string]string{"field": "spanId.keyword"}}}}}})
	if err != nil {
		return nil, err
	}
	raw, err := s.traceQueryPort.SearchTraces(ctx, q)
	if err != nil {
		return withoutColdCounts(), nil
	}
	var result struct {
		TimedOut bool `json:"timed_out"`
		Shards   struct {
			Failed int `json:"failed"`
		} `json:"_shards"`
		Aggregations struct {
			Overlap struct {
				Buckets map[string]struct {
					Unique struct {
						Value int `json:"value"`
					} `json:"unique_spans"`
				} `json:"buckets"`
			} `json:"overlap"`
		} `json:"aggregations"`
	}
	if json.Unmarshal(raw, &result) != nil || result.TimedOut || result.Shards.Failed != 0 || len(result.Aggregations.Overlap.Buckets) != len(cold) {
		return withoutColdCounts(), nil
	}
	for id, spans := range cold {
		overlap, ok := result.Aggregations.Overlap.Buckets[id]
		if !ok || overlap.Unique.Value < 0 || overlap.Unique.Value > len(spans) {
			delete(counts, id)
			continue
		}
		counts[id] = max(counts[id], overlap.Unique.Value) + len(spans) - overlap.Unique.Value
	}
	return counts, nil
}
