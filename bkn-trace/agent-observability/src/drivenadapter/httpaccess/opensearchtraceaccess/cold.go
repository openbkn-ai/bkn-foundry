// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearchtraceaccess

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

const (
	coldPageSize    = 256
	coldBatchBytes  = 4 << 20
	coldReadBytes   = 64 << 20
	coldReadBatches = 512
)

var ErrColdSpanBudget = errors.New("cold Span read budget exceeded")

const coldCatalogDefinition = `{"mappings":{"dynamic":"strict","properties":{"trace_ids":{"type":"keyword"},"object_key":{"type":"keyword","index":false},"sha256":{"type":"keyword","index":false},"byte_length":{"type":"integer","index":false}}}}`

type ColdSpanObjects interface {
	archivesvc.ChunkObjectStore
	ColdSpanObjectRef(digest string) string
}

type ColdSpanStore struct {
	client   *opensearch.Client
	hotIndex string
	catalog  string
	objects  ColdSpanObjects
}

func NewColdSpanStore(client *opensearch.Client, hotIndex string, objects ColdSpanObjects) *ColdSpanStore {
	digest := sha256.Sum256([]byte(hotIndex))
	return &ColdSpanStore{client: client, hotIndex: hotIndex, catalog: fmt.Sprintf("bkn-trace-cold-spans-v1-%x", digest[:8]), objects: objects}
}

type coldSpan struct {
	Document opensearch.FrozenDocument `json:"document"`
	TraceID  string                    `json:"trace_id"`
	Source   json.RawMessage           `json:"source"`
}

type coldBatchRef struct {
	TraceIDs  []string `json:"trace_ids"`
	ObjectKey string   `json:"object_key"`
	SHA256    string   `json:"sha256"`
	Bytes     int      `json:"byte_length"`
}

type ColdSweepResult struct{ Scanned, Linked, Archived, Oversized, Invalid int }

type LinkedTraceLookup func(context.Context, []string) (map[string]bool, error)

// Sweep uploads old unlinked spans, verifies the immutable object, publishes
// the lookup entry and makes it searchable before removing frozen versions.
func (store *ColdSpanStore) Sweep(ctx context.Context, before time.Time, linked LinkedTraceLookup) (ColdSweepResult, error) {
	var result ColdSweepResult
	if before.IsZero() || !before.Before(time.Now().UTC()) || linked == nil {
		return result, errors.New("invalid cold Span sweep scope")
	}
	if err := store.client.EnsureIndex(ctx, store.catalog, []byte(coldCatalogDefinition)); err != nil {
		return result, err
	}
	query, err := json.Marshal(map[string]any{
		"size": coldPageSize, "sort": []string{"_doc"},
		"seq_no_primary_term": true, "stored_fields": []string{"_routing"}, "_source": true,
		"query": map[string]any{"range": map[string]any{"startTime": map[string]any{"lt": before.UTC().Format(time.RFC3339Nano)}}},
	})
	if err != nil {
		return result, err
	}
	err = store.client.ScanFrozenSpans(ctx, store.hotIndex, query, func(raw []byte) error {
		records, invalid, err := decodeColdPage(raw, before)
		if err != nil {
			return err
		}
		result.Scanned += len(records) + invalid
		result.Invalid += invalid
		if len(records) == 0 {
			return nil
		}
		ids := map[string]struct{}{}
		for _, record := range records {
			ids[record.TraceID] = struct{}{}
		}
		active, err := linked(ctx, sortedKeys(ids))
		if err != nil {
			return err
		}
		var spans []coldSpan
		// Byte-budget by serialized entries, leaving room for the JSON array delimiters.
		bytesInBatch := 2
		writeBatch := func() error {
			if len(spans) == 0 {
				return nil
			}
			if err := store.archiveBatch(ctx, spans); err != nil {
				return err
			}
			result.Archived += len(spans)
			spans, bytesInBatch = nil, 2
			return nil
		}
		for _, record := range records {
			if active[record.TraceID] {
				result.Linked++
				continue
			}
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if len(data)+3 > coldBatchBytes {
				result.Oversized++
				continue
			}
			if bytesInBatch+len(data)+1 > coldBatchBytes {
				if err := writeBatch(); err != nil {
					return err
				}
			}
			spans = append(spans, record)
			bytesInBatch += len(data) + 1
		}
		return writeBatch()
	})
	return result, err
}

func decodeColdPage(raw []byte, before time.Time) ([]coldSpan, int, error) {
	var page archiveSearchResponse
	if json.Unmarshal(raw, &page) != nil || page.Hits == nil || page.Hits.Hits == nil || len(*page.Hits.Hits) > coldPageSize {
		return nil, 0, archivesvc.ErrIncompleteCandidates
	}
	records := make([]coldSpan, 0, len(*page.Hits.Hits))
	invalid := 0
	for _, hit := range *page.Hits.Hits {
		var span struct {
			TraceID string `json:"traceId"`
			SpanID  string `json:"spanId"`
			Start   string `json:"startTime"`
		}
		if json.Unmarshal(hit.Source, &span) != nil || span.TraceID == "" || span.SpanID == "" {
			invalid++
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, span.Start)
		if err != nil {
			invalid++
			continue
		}
		if !at.Before(before) {
			return nil, 0, archivesvc.ErrIncompleteCandidates
		}
		routing := hit.Routing
		if len(hit.Fields.Routing) > 1 || len(hit.Fields.Routing) == 1 && routing != "" && hit.Fields.Routing[0] != routing {
			invalid++
			continue
		}
		if len(hit.Fields.Routing) == 1 {
			routing = hit.Fields.Routing[0]
		}
		doc := opensearch.FrozenDocument{Index: hit.Index, ID: hit.ID, SeqNo: hit.SeqNo, PrimaryTerm: hit.PrimaryTerm, Routing: routing}
		if !validFrozenTraceDocument(doc) {
			invalid++
			continue
		}
		records = append(records, coldSpan{Document: doc, TraceID: span.TraceID, Source: hit.Source})
	}
	return records, invalid, nil
}

func (store *ColdSpanStore) archiveBatch(ctx context.Context, records []coldSpan) error {
	raw, err := json.Marshal(records)
	if err != nil {
		return err
	}
	if len(raw) > coldBatchBytes {
		return ErrColdSpanBudget
	}
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	if _, err = zipper.Write(raw); err != nil {
		return err
	}
	if err = zipper.Close(); err != nil {
		return err
	}
	digest := sha256.Sum256(compressed.Bytes())
	digestHex := hex.EncodeToString(digest[:])
	key := store.objects.ColdSpanObjectRef(digestHex)
	ids := map[string]struct{}{}
	docs := make([]opensearch.FrozenDocument, 0, len(records))
	for _, r := range records {
		ids[r.TraceID] = struct{}{}
		docs = append(docs, r.Document)
	}
	ref := coldBatchRef{TraceIDs: sortedKeys(ids), ObjectKey: key, SHA256: digestHex, Bytes: compressed.Len()}
	if err = store.objects.PutArchiveObject(ctx, key, compressed.Bytes()); err != nil {
		return err
	}
	if _, err = store.readBatch(ctx, ref); err != nil {
		return err
	}
	catalog, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	if _, err = store.client.IndexSearchableDocument(ctx, store.catalog, digestHex, catalog); err != nil {
		return err
	}
	return store.client.DeleteFrozenDocuments(ctx, docs)
}

func (store *ColdSpanStore) readBatch(ctx context.Context, ref coldBatchRef) ([]coldSpan, error) {
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	if ref.Bytes <= 0 || ref.Bytes > coldBatchBytes+(64<<10) || len(ref.SHA256) != sha256.Size*2 || ref.ObjectKey != store.objects.ColdSpanObjectRef(ref.SHA256) {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	reader, err := store.objects.Read(ctx, ref.ObjectKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	body, err := io.ReadAll(io.LimitReader(reader, int64(ref.Bytes)+1))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	if len(body) != ref.Bytes || hex.EncodeToString(digest[:]) != ref.SHA256 {
		return nil, errors.New("cold Span archive checksum mismatch")
	}
	zipper, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zipper.Close() }()
	raw, err := io.ReadAll(io.LimitReader(zipper, coldBatchBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > coldBatchBytes {
		return nil, ErrColdSpanBudget
	}
	var records []coldSpan
	if json.Unmarshal(raw, &records) != nil || len(records) == 0 || len(records) > coldPageSize {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	for _, r := range records {
		var id struct {
			Trace string `json:"traceId"`
			Span  string `json:"spanId"`
		}
		if json.Unmarshal(r.Source, &id) != nil || !validFrozenTraceDocument(r.Document) || id.Trace == "" || id.Trace != r.TraceID || id.Span == "" || !slices.Contains(ref.TraceIDs, r.TraceID) {
			return nil, archivesvc.ErrIncompleteCandidates
		}
	}
	return records, nil
}

// ListColdSpanTraceIDs reads only the catalog. It identifies which counts must
// be omitted when the archive bytes cannot be read for a batch of Trace IDs.
func (store *ColdSpanStore) ListColdSpanTraceIDs(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query, err := json.Marshal(map[string]any{
		"size":  0,
		"query": map[string]any{"terms": map[string]any{"trace_ids": ids}},
		"aggs": map[string]any{"matched": map[string]any{"terms": map[string]any{
			"field": "trace_ids", "include": ids, "size": len(ids), "shard_size": len(ids),
		}}},
	})
	if err != nil {
		return nil, err
	}
	raw, err := store.client.SearchBounded(ctx, store.catalog, query)
	if coldCatalogMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result struct {
		TimedOut *bool `json:"timed_out"`
		Shards   *struct {
			Failed *int `json:"failed"`
		} `json:"_shards"`
		Aggregations struct {
			Matched *struct {
				Other   *int `json:"sum_other_doc_count"`
				Buckets *[]struct {
					ID string `json:"key"`
				} `json:"buckets"`
			} `json:"matched"`
		} `json:"aggregations"`
	}
	if json.Unmarshal(raw, &result) != nil || result.TimedOut == nil || *result.TimedOut || result.Shards == nil || result.Shards.Failed == nil || *result.Shards.Failed != 0 || result.Aggregations.Matched == nil || result.Aggregations.Matched.Other == nil || *result.Aggregations.Matched.Other != 0 || result.Aggregations.Matched.Buckets == nil {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	matched := make([]string, 0, len(*result.Aggregations.Matched.Buckets))
	for _, bucket := range *result.Aggregations.Matched.Buckets {
		if !allowed[bucket.ID] {
			return nil, archivesvc.ErrIncompleteCandidates
		}
		delete(allowed, bucket.ID)
		matched = append(matched, bucket.ID)
	}
	return matched, nil
}

func coldCatalogMissing(err error) bool {
	var status *opensearch.StatusError
	return errors.As(err, &status) && status.StatusCode == http.StatusNotFound
}

// ReadColdSpans is called after reading hot spans. An archiver publishes the
// catalog before deleting hot copies, so a read crossing cleanup sees both or one.
func (store *ColdSpanStore) ReadColdSpans(ctx context.Context, traceIDs []string) ([]json.RawMessage, error) {
	if len(traceIDs) == 0 {
		return nil, nil
	}
	query, err := json.Marshal(map[string]any{"size": coldReadBatches + 1, "track_total_hits": true, "query": map[string]any{"terms": map[string]any{"trace_ids": traceIDs}}})
	if err != nil {
		return nil, err
	}
	raw, err := store.client.SearchBounded(ctx, store.catalog, query)
	if coldCatalogMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var page archiveSearchResponse
	if json.Unmarshal(raw, &page) != nil || !page.complete() || page.Hits.Total.Value != len(*page.Hits.Hits) {
		return nil, archivesvc.ErrIncompleteCandidates
	}
	if len(*page.Hits.Hits) > coldReadBatches {
		return nil, ErrColdSpanBudget
	}
	allowed := map[string]bool{}
	for _, id := range traceIDs {
		allowed[id] = true
	}
	type spanKey struct{ trace, span string }
	seen := map[spanKey]coldSpan{}
	size, readBytes := 0, 0
	for _, hit := range *page.Hits.Hits {
		var ref coldBatchRef
		if json.Unmarshal(hit.Source, &ref) != nil || hit.ID != ref.SHA256 {
			return nil, archivesvc.ErrIncompleteCandidates
		}
		readBytes += ref.Bytes
		if readBytes > coldReadBytes {
			return nil, ErrColdSpanBudget
		}
		records, err := store.readBatch(ctx, ref)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			if !allowed[record.TraceID] {
				continue
			}
			var id struct {
				Span string `json:"spanId"`
			}
			if json.Unmarshal(record.Source, &id) != nil {
				return nil, archivesvc.ErrIncompleteCandidates
			}
			key := spanKey{record.TraceID, id.Span}
			previous, found := seen[key]
			if found && *previous.Document.SeqNo >= *record.Document.SeqNo {
				continue
			}
			size += len(record.Source) - len(previous.Source)
			if size > coldReadBytes {
				return nil, ErrColdSpanBudget
			}
			seen[key] = record
		}
	}
	keys := make([]spanKey, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b spanKey) int {
		if a.trace < b.trace {
			return -1
		}
		if a.trace > b.trace {
			return 1
		}
		if a.span < b.span {
			return -1
		}
		if a.span > b.span {
			return 1
		}
		return 0
	})
	result := make([]json.RawMessage, 0, len(keys))
	for _, k := range keys {
		result = append(result, seen[k].Source)
	}
	return result, nil
}

type technicalSpanKey struct {
	TraceID string `json:"traceId"`
	SpanID  string `json:"spanId"`
}

func readTechnicalSpanKey(raw json.RawMessage) (technicalSpanKey, bool) {
	var key technicalSpanKey
	err := json.Unmarshal(raw, &key)
	return key, err == nil && key.TraceID != "" && key.SpanID != ""
}

func (store *ArchiveStore) readColdArchiveSpans(ctx context.Context, ids []string, hotKeys map[technicalSpanKey]bool) ([]json.RawMessage, error) {
	if store.cold == nil {
		return nil, nil
	}
	cold, err := store.cold.ReadColdSpans(ctx, ids)
	if err != nil {
		return nil, err
	}
	selected := cold[:0]
	for _, raw := range cold {
		key, valid := readTechnicalSpanKey(raw)
		if !valid {
			return nil, archivesvc.ErrIncompleteCandidates
		}
		if !hotKeys[key] {
			selected = append(selected, raw)
		}
	}
	return selected, nil
}
