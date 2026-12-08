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
	"io"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

type streamedTraceDocument struct {
	Document opensearch.FrozenDocument `json:"document"`
	TraceID  string                    `json:"trace_id"`
}

const maxTechnicalArchiveCheckpoint = 2 << 20

func (store *ArchiveStore) StreamArchiveTechnical(ctx context.Context, interactionID string, ids []string, output io.Writer) (json.RawMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	idJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(output, `,"technical_trace_ids":%s,"technical_traces":[`, idJSON); err != nil {
		return nil, err
	}
	pit, err := store.client.OpenPointInTime(ctx, store.index)
	if err != nil {
		return nil, err
	}
	defer func() {
		closeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = store.client.ClosePointInTime(closeContext, pit)
	}()
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	seen := make(map[frozenDocumentKey]bool)
	documents := make([]streamedTraceDocument, 0)
	var after []json.RawMessage
	exactTotal, checkpointSize := -1, 0
	size := 64
	for {
		query := map[string]any{
			"size": size, "track_total_hits": true, "seq_no_primary_term": true,
			"stored_fields": []string{"_routing"}, "_source": true,
			"sort":  []string{"traceId.keyword", "spanId.keyword"},
			"query": map[string]any{"terms": map[string]any{"traceId.keyword": ids}},
		}
		if after != nil {
			query["search_after"] = after
		}
		body, err := json.Marshal(query)
		if err != nil {
			return nil, err
		}
		raw, err := store.client.SearchPointInTime(ctx, pit, body)
		if errors.Is(err, opensearch.ErrPointInTimeResponseBudgetExceeded) {
			if size == 1 {
				return nil, &archivesvc.PayloadBudgetError{InteractionID: interactionID, Stage: "technical_response", Actual: (32 << 20) + 1, Limit: 32 << 20, Unit: "bytes", AtLeast: true}
			}
			size /= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		var page archiveSearchResponse
		if json.Unmarshal(raw, &page) != nil || !page.complete() {
			return nil, archivesvc.ErrIncompleteCandidates
		}
		if exactTotal < 0 {
			exactTotal = page.Hits.Total.Value
			if exactTotal > archivesvc.MaxTraceArchiveTechnicalDocuments {
				return nil, &archivesvc.PayloadBudgetError{InteractionID: interactionID, Stage: "technical_count", Actual: int64(exactTotal), Limit: archivesvc.MaxTraceArchiveTechnicalDocuments, Unit: "rows"}
			}
		}
		hits := *page.Hits.Hits
		if page.Hits.Total.Value != exactTotal || len(hits) > size || len(documents)+len(hits) > exactTotal {
			return nil, archivesvc.ErrIncompleteCandidates
		}
		for _, hit := range hits {
			var trace struct {
				ID   string `json:"traceId"`
				Span string `json:"spanId"`
			}
			if json.Unmarshal(hit.Source, &trace) != nil || !allowed[trace.ID] || trace.Span == "" || len(hit.Sort) != 2 {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			var sortTrace, sortSpan string
			if json.Unmarshal(hit.Sort[0], &sortTrace) != nil || json.Unmarshal(hit.Sort[1], &sortSpan) != nil || sortTrace != trace.ID || sortSpan != trace.Span {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			if after != nil && string(after[0]) == string(hit.Sort[0]) && string(after[1]) == string(hit.Sort[1]) {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			after = hit.Sort
			if len(hit.Fields.Routing) > 1 || len(hit.Fields.Routing) == 1 && hit.Routing != "" && hit.Routing != hit.Fields.Routing[0] {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			routing := hit.Routing
			if len(hit.Fields.Routing) == 1 {
				routing = hit.Fields.Routing[0]
			}
			doc := opensearch.FrozenDocument{Index: hit.Index, ID: hit.ID, SeqNo: hit.SeqNo, PrimaryTerm: hit.PrimaryTerm, Routing: routing}
			key := frozenDocumentKey{doc.Index, doc.ID, doc.Routing}
			if !validFrozenTraceDocument(doc) || seen[key] {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			seen[key] = true
			record := streamedTraceDocument{Document: doc, TraceID: trace.ID}
			recordJSON, err := json.Marshal(record)
			if err != nil {
				return nil, err
			}
			checkpointSize += len(recordJSON) + 1
			if checkpointSize > maxTechnicalArchiveCheckpoint {
				return nil, &archivesvc.PayloadBudgetError{InteractionID: interactionID, Stage: "technical_checkpoint", Actual: int64(checkpointSize), Limit: maxTechnicalArchiveCheckpoint, Unit: "bytes"}
			}
			if len(documents) > 0 {
				if _, err := io.WriteString(output, ","); err != nil {
					return nil, err
				}
			}
			compactSource, err := json.Marshal(hit.Source)
			if err != nil {
				return nil, err
			}
			if _, err := output.Write(compactSource); err != nil {
				return nil, err
			}
			documents = append(documents, record)
		}
		if len(documents) == exactTotal {
			break
		}
		if len(hits) == 0 {
			return nil, archivesvc.ErrIncompleteCandidates
		}
	}
	frozen := make([]opensearch.FrozenDocument, 0, len(documents))
	for _, document := range documents {
		frozen = append(frozen, document.Document)
	}
	data, err := json.Marshal(frozen)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(output, `],"technical_trace_records":%s`, data); err != nil {
		return nil, err
	}
	return json.Marshal(documents)
}

func (store *ArchiveStore) PurgeArchiveTechnical(ctx context.Context, records json.RawMessage, traceIDs, shared []string) error {
	if len(records) == 0 {
		return nil
	}
	var checkpoint []streamedTraceDocument
	if len(records) > maxTechnicalArchiveCheckpoint+1 || json.Unmarshal(records, &checkpoint) != nil || checkpoint == nil || len(checkpoint) > archivesvc.MaxTraceArchiveTechnicalDocuments {
		return archivesvc.ErrIncompleteCandidates
	}
	documents := make([]opensearch.FrozenDocument, 0, len(checkpoint))
	seen := make(map[frozenDocumentKey]bool, len(checkpoint))
	for _, record := range checkpoint {
		doc := record.Document
		key := frozenDocumentKey{doc.Index, doc.ID, doc.Routing}
		if record.TraceID == "" || !slices.Contains(traceIDs, record.TraceID) || !validFrozenTraceDocument(doc) || seen[key] {
			return archivesvc.ErrIncompleteCandidates
		}
		seen[key] = true
		if !slices.Contains(shared, record.TraceID) {
			documents = append(documents, doc)
		}
	}
	return store.client.DeleteFrozenDocuments(ctx, documents)
}
