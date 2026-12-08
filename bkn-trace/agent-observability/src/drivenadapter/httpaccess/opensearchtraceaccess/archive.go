// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearchtraceaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

// ArchiveStore copies the raw OTel documents referred to by frozen Operation
// facts into the same JSONL record. Cleanup uses only the concrete document
// versions frozen with that record; Trace IDs select reads, never deletes.
type ArchiveStore struct {
	client *opensearch.Client
	index  string
}

func NewArchiveStore(client *opensearch.Client, index string) *ArchiveStore {
	return &ArchiveStore{client: client, index: index}
}

type archiveSearchResponse struct {
	TimedOut        *bool `json:"timed_out"`
	TerminatedEarly bool  `json:"terminated_early"`
	Shards          *struct {
		Total      *int `json:"total"`
		Successful *int `json:"successful"`
		Failed     *int `json:"failed"`
	} `json:"_shards"`
	Hits *struct {
		Total *struct {
			Value    int    `json:"value"`
			Relation string `json:"relation"`
		} `json:"total"`
		Hits *[]struct {
			Index       string `json:"_index"`
			ID          string `json:"_id"`
			SeqNo       *int64 `json:"_seq_no"`
			PrimaryTerm *int64 `json:"_primary_term"`
			Routing     string `json:"_routing"`
			Fields      struct {
				Routing []string `json:"_routing"`
			} `json:"fields"`
			Source json.RawMessage   `json:"_source"`
			Sort   []json.RawMessage `json:"sort"`
		} `json:"hits"`
	} `json:"hits"`
}

func (response archiveSearchResponse) complete() bool {
	return !(response.TimedOut == nil || *response.TimedOut || response.TerminatedEarly || response.Shards == nil || response.Shards.Total == nil || *response.Shards.Total < 0 || response.Shards.Successful == nil || *response.Shards.Successful != *response.Shards.Total || response.Shards.Failed == nil || *response.Shards.Failed != 0 || response.Hits == nil || response.Hits.Total == nil || response.Hits.Total.Relation != "eq" || response.Hits.Total.Value < 0 || response.Hits.Hits == nil)
}

func (store *ArchiveStore) Enrich(ctx context.Context, candidates []archivesvc.Candidate) ([]archivesvc.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Validate core payloads before decoding or issuing any upstream request.
	inputBytes := 0
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(candidate.Payload)+1 > archivesvc.MaxTraceArchiveBatchBytes-inputBytes {
			return nil, archiveBudgetError(candidates, "technical_batch", inputBytes+len(candidate.Payload)+1, archivesvc.MaxTraceArchiveBatchBytes, false)
		}
		if len(candidate.Payload) > archivesvc.MaxTraceArchiveCandidateBytes {
			return nil, archiveBudgetError([]archivesvc.Candidate{candidate}, "technical_input", len(candidate.Payload), archivesvc.MaxTraceArchiveCandidateBytes, false)
		}
		inputBytes += len(candidate.Payload) + 1
	}
	idsByCandidate := map[string][]string{}
	all := map[string]struct{}{}
	for _, candidate := range candidates {
		ids, err := traceIDs(candidate.Payload)
		if err != nil {
			return nil, err
		}
		idsByCandidate[candidate.ID] = ids
		for _, id := range ids {
			all[id] = struct{}{}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return candidates, nil
	}
	ids := sortedKeys(all)
	query, _ := json.Marshal(map[string]any{"size": archivesvc.MaxTraceArchiveTechnicalDocuments, "track_total_hits": true, "seq_no_primary_term": true, "stored_fields": []string{"_routing"}, "_source": true, "query": map[string]any{"terms": map[string]any{"traceId.keyword": ids}}})
	body, err := store.client.SearchBounded(ctx, store.index, query, archivesvc.MaxTraceArchiveResponseBytes)
	if err != nil {
		if errors.Is(err, opensearch.ErrSearchResponseBudget) {
			return nil, errors.Join(archiveBudgetError(candidates, "technical_response", archivesvc.MaxTraceArchiveResponseBytes+1, archivesvc.MaxTraceArchiveResponseBytes, true), err)
		}
		return nil, err
	}
	var response archiveSearchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("%w: decode technical trace archive result", archivesvc.ErrIncompleteCandidates)
	}
	if !response.complete() {
		return nil, fmt.Errorf("%w: technical trace archive search is incomplete or unverifiable", archivesvc.ErrIncompleteCandidates)
	}
	hits := *response.Hits.Hits
	// Only a complete response window with a verified exact total proves a
	// deterministic count limit. Short or malformed windows remain retryable.
	if response.Hits.Total.Value > archivesvc.MaxTraceArchiveTechnicalDocuments && len(hits) == archivesvc.MaxTraceArchiveTechnicalDocuments {
		if len(candidates) != 1 {
			return nil, archivesvc.ErrArchivePayloadTooLarge
		}
		return nil, &archivesvc.PayloadBudgetError{InteractionID: candidates[0].ID, Stage: "technical_count", Actual: int64(response.Hits.Total.Value), Limit: archivesvc.MaxTraceArchiveTechnicalDocuments, Unit: "rows"}
	}
	if response.Hits.Total.Value != len(hits) || len(hits) > archivesvc.MaxTraceArchiveTechnicalDocuments {
		return nil, fmt.Errorf("%w: technical trace archive exceeds its complete 10000-record window", archivesvc.ErrIncompleteCandidates)
	}
	byTrace := map[string][]json.RawMessage{}
	recordsByTrace := map[string][]opensearch.FrozenDocument{}
	bytesByTrace := map[string]int{}
	seen := map[frozenDocumentKey]struct{}{}
	for _, hit := range hits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var source struct {
			TraceID string `json:"traceId"`
		}
		if json.Unmarshal(hit.Source, &source) != nil {
			return nil, fmt.Errorf("%w: invalid technical trace archive source", archivesvc.ErrIncompleteCandidates)
		}
		if _, ok := all[source.TraceID]; !ok {
			return nil, fmt.Errorf("%w: technical trace archive source is outside selection", archivesvc.ErrIncompleteCandidates)
		}
		if len(hit.Fields.Routing) > 1 || len(hit.Fields.Routing) == 1 && hit.Routing != "" && hit.Routing != hit.Fields.Routing[0] {
			return nil, fmt.Errorf("%w: ambiguous technical trace routing", archivesvc.ErrIncompleteCandidates)
		}
		routing := hit.Routing
		if len(hit.Fields.Routing) == 1 {
			routing = hit.Fields.Routing[0]
		}
		document := opensearch.FrozenDocument{Index: hit.Index, ID: hit.ID, SeqNo: hit.SeqNo, PrimaryTerm: hit.PrimaryTerm, Routing: routing}
		if !validFrozenTraceDocument(document) {
			return nil, fmt.Errorf("%w: technical trace archive omitted document identity or version", archivesvc.ErrIncompleteCandidates)
		}
		// Bound raw source and identity strings before marshaling even one frozen
		// metadata entry. Serialized metadata is then included in the preflight sum.
		if len(hit.Source)+len(document.Index)+len(document.ID)+len(document.Routing) > archivesvc.MaxTraceArchiveCandidateBytes {
			return nil, archiveBudgetError(candidates, "technical_document", len(hit.Source)+len(document.Index)+len(document.ID)+len(document.Routing), archivesvc.MaxTraceArchiveCandidateBytes, false)
		}
		metadata, err := json.Marshal(document)
		if err != nil {
			return nil, err
		}
		cost := len(hit.Source) + len(metadata) + 2
		if cost > archivesvc.MaxTraceArchiveCandidateBytes-bytesByTrace[source.TraceID] {
			return nil, archiveBudgetError(candidates, "technical_trace", bytesByTrace[source.TraceID]+cost, archivesvc.MaxTraceArchiveCandidateBytes, false)
		}
		bytesByTrace[source.TraceID] += cost
		key := frozenDocumentKey{document.Index, document.ID, document.Routing}
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("%w: duplicate technical trace archive document", archivesvc.ErrIncompleteCandidates)
		}
		seen[key] = struct{}{}
		byTrace[source.TraceID] = append(byTrace[source.TraceID], hit.Source)
		recordsByTrace[source.TraceID] = append(recordsByTrace[source.TraceID], document)
	}
	result := make([]archivesvc.Candidate, 0, len(candidates))
	outputBytes := 0
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(candidate.Payload, &payload); err != nil {
			return nil, err
		}
		ids := idsByCandidate[candidate.ID]
		// The sum deliberately includes the bounded core bytes, raw sources,
		// frozen document metadata and repeated Trace IDs before assembling JSON.
		preflightBytes := len(candidate.Payload)
		for _, id := range ids {
			cost := bytesByTrace[id] + len(id)
			if cost > archivesvc.MaxTraceArchiveCandidateBytes-preflightBytes {
				return nil, archiveBudgetError([]archivesvc.Candidate{candidate}, "technical_bundle", preflightBytes+cost, archivesvc.MaxTraceArchiveCandidateBytes, false)
			}
			preflightBytes += cost
		}
		if preflightBytes+1 > archivesvc.MaxTraceArchiveBatchBytes-outputBytes {
			return nil, archiveBudgetError(candidates, "technical_batch", outputBytes+preflightBytes+1, archivesvc.MaxTraceArchiveBatchBytes, false)
		}
		technical := make([]json.RawMessage, 0)
		records := make([]opensearch.FrozenDocument, 0)
		for _, id := range ids {
			technical = append(technical, byTrace[id]...)
			records = append(records, recordsByTrace[id]...)
		}
		payload["technical_trace_ids"], err = json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		payload["technical_traces"], err = json.Marshal(technical)
		if err != nil {
			return nil, err
		}
		payload["technical_trace_records"], err = json.Marshal(records)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// JSON escaping and added field/array delimiters can grow the preflight
		// representation. Check the exact persisted payload and JSONL batch bytes.
		if len(encoded)+1 > archivesvc.MaxTraceArchiveBatchBytes-outputBytes {
			return nil, archiveBudgetError(candidates, "technical_batch", outputBytes+len(encoded)+1, archivesvc.MaxTraceArchiveBatchBytes, false)
		}
		if len(encoded) > archivesvc.MaxTraceArchiveCandidateBytes {
			return nil, archiveBudgetError([]archivesvc.Candidate{candidate}, "enriched_json", len(encoded), archivesvc.MaxTraceArchiveCandidateBytes, false)
		}
		outputBytes += len(encoded) + 1
		candidate.Payload = encoded
		result = append(result, candidate)
	}
	return result, nil
}

// Enrichment in TraceBundleSource is deliberately one interaction per call.
// A multi-candidate legacy call cannot attribute a response-wide budget to one ID.
func archiveBudgetError(candidates []archivesvc.Candidate, stage string, actual, limit int, atLeast bool) error {
	if len(candidates) != 1 {
		return archivesvc.ErrArchivePayloadTooLarge
	}
	return &archivesvc.PayloadBudgetError{InteractionID: candidates[0].ID, Stage: stage, Actual: int64(actual), Limit: int64(limit), Unit: "bytes", AtLeast: atLeast}
}

type frozenDocumentKey struct{ index, id, routing string }

func validFrozenTraceDocument(d opensearch.FrozenDocument) bool {
	return strings.TrimSpace(d.Index) != "" && strings.TrimSpace(d.ID) != "" && d.SeqNo != nil && *d.SeqNo >= 0 && d.PrimaryTerm != nil && *d.PrimaryTerm > 0
}

func (store *ArchiveStore) Purge(ctx context.Context, candidates []archivesvc.Candidate) error {
	documents := make([]opensearch.FrozenDocument, 0)
	seen := map[frozenDocumentKey]opensearch.FrozenDocument{}
	// Validate every frozen candidate before making any destructive request.
	for _, candidate := range candidates {
		ids, err := traceIDs(candidate.Payload)
		if err != nil {
			return err
		}
		var payload struct {
			Records *[]opensearch.FrozenDocument `json:"technical_trace_records"`
			Sources *[]json.RawMessage           `json:"technical_traces"`
		}
		if err := json.Unmarshal(candidate.Payload, &payload); err != nil {
			return fmt.Errorf("decode frozen technical trace cleanup: %w", err)
		}
		if len(ids) == 0 && payload.Records == nil && payload.Sources == nil {
			continue
		}
		if payload.Records == nil || payload.Sources == nil || len(*payload.Records) != len(*payload.Sources) {
			return fmt.Errorf("%w: technical trace cleanup requires frozen document metadata; legacy cleanup was not attempted", archivesvc.ErrIncompleteCandidates)
		}
		allowed := map[string]struct{}{}
		for _, id := range ids {
			allowed[id] = struct{}{}
		}
		for i, d := range *payload.Records {
			var source struct {
				TraceID string `json:"traceId"`
			}
			if json.Unmarshal((*payload.Sources)[i], &source) != nil {
				return fmt.Errorf("%w: invalid frozen technical trace source", archivesvc.ErrIncompleteCandidates)
			}
			if _, ok := allowed[source.TraceID]; !ok || !validFrozenTraceDocument(d) {
				return fmt.Errorf("%w: invalid frozen technical trace cleanup selection", archivesvc.ErrIncompleteCandidates)
			}
			key := frozenDocumentKey{d.Index, d.ID, d.Routing}
			if previous, ok := seen[key]; ok {
				if *previous.SeqNo != *d.SeqNo || *previous.PrimaryTerm != *d.PrimaryTerm {
					return fmt.Errorf("%w: conflicting frozen technical trace versions", archivesvc.ErrIncompleteCandidates)
				}
				continue
			}
			seen[key] = d
			documents = append(documents, d)
		}
	}
	return store.client.DeleteFrozenDocuments(ctx, documents)
}

type archivePayload struct {
	CallFacts []struct {
		TraceID string `json:"trace_id"`
	} `json:"call_facts"`
	TechnicalTraceIDs []string `json:"technical_trace_ids"`
}

func traceIDs(payload []byte) ([]string, error) {
	var value archivePayload
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, fmt.Errorf("decode archive trace ids: %w", err)
	}
	unique := map[string]struct{}{}
	for _, fact := range value.CallFacts {
		if fact.TraceID != "" {
			unique[fact.TraceID] = struct{}{}
		}
	}
	for _, id := range value.TechnicalTraceIDs {
		if id != "" {
			unique[id] = struct{}{}
		}
	}
	return sortedKeys(unique), nil
}
func sortedKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

var _ archivesvc.TraceTechnicalStore = (*ArchiveStore)(nil)
