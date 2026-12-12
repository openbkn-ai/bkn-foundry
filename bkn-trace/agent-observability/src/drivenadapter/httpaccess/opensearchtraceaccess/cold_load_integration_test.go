// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

//go:build integration

package opensearchtraceaccess

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/tracesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/ossgatewayarchive"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

// Run on a disposable index in the dedicated kind fixture namespace. In
// particular, the force merge below is never appropriate for the main index.
func TestColdSpanLoadIsolated(t *testing.T) {
	if os.Getenv("BKN_COLD_SPAN_LOAD_TEST") != "true" {
		t.Skip("explicit opt-in to isolated cold Span load test required")
	}
	endpoint := os.Getenv("TEST_OPENSEARCH")
	if endpoint != "http://opensearch:9200" || os.Getenv("POD_NAMESPACE") != "issue3459-8081-verify" {
		t.Fatal("refuse to load test a non-isolated OpenSearch endpoint")
	}
	const (
		coldTraces   = 4096
		linkedTraces = 128
		recentTraces = 128
		perTrace     = 8
		samples      = 96
		concurrency  = 6
	)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	search, err := opensearch.New(endpoint, opensearch.AuthConfig{}, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer search.Close()
	index := fmt.Sprintf("cold3532-load-%d", time.Now().UnixNano())
	client := &http.Client{Timeout: 90 * time.Second}
	request := func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/_bulk") {
			req.Header.Set("Content-Type", "application/x-ndjson")
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, fmt.Errorf("%s %s failed with HTTP %d: %.500s", method, path, res.StatusCode, data)
		}
		return data, nil
	}
	call := func(method, path string, body []byte) []byte {
		t.Helper()
		data, err := request(ctx, method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := search.EnsureIndex(ctx, index, []byte(`{"settings":{"number_of_shards":1,"number_of_replicas":0},"mappings":{"properties":{"traceId":{"type":"text","fields":{"keyword":{"type":"keyword"}}},"spanId":{"type":"text","fields":{"keyword":{"type":"keyword"}}},"startTime":{"type":"date"},"attributes":{"type":"object","enabled":false}}}}`)); err != nil {
		t.Fatal(err)
	}
	objects := ossgatewayarchive.New(ossgatewayarchive.Config{BaseURL: "http://oss-gateway-backend.openbkn.svc.cluster.local:8080/api/v1", Prefix: "isolated-3532-load/" + index})
	if ready, err := objects.Availability(ctx); err != nil || !ready {
		t.Fatalf("isolated object storage not ready: %v", err)
	}
	faults := &loadColdObjects{ColdSpanObjects: objects, mutateAt: 17, failReadAt: 9}
	store := NewColdSpanStore(search, index, faults)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		for _, name := range []string{index, store.catalog} {
			if _, err := request(cleanup, http.MethodDelete, "/"+name, nil); err != nil {
				t.Error(err)
			}
		}
	})
	query := tracesvc.New(New(search, index))
	query.SetColdSpanReader(store)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, 0, -40)
	cutoff := now.AddDate(0, 0, -30)
	traceKey := func(i int) string { return fmt.Sprintf("%032x", i+1) }
	linked := func(_ context.Context, keys []string) (map[string]bool, error) {
		found := map[string]bool{}
		for _, key := range keys {
			if key >= traceKey(coldTraces) && key < traceKey(coldTraces+linkedTraces) {
				found[key] = true
			}
		}
		return found, nil
	}
	var bulk bytes.Buffer
	enc := json.NewEncoder(&bulk)
	flush := func() {
		t.Helper()
		var result struct {
			Errors bool `json:"errors"`
		}
		if json.Unmarshal(call(http.MethodPost, "/_bulk", bulk.Bytes()), &result) != nil || result.Errors {
			t.Fatal("seed bulk was incomplete")
		}
		bulk.Reset()
	}
	rng := rand.NewChaCha8(sha256.Sum256([]byte("bkn3532 isolated cold archive load test")))
	payload := make([]byte, 2048)
	for i := 0; i < coldTraces+linkedTraces+recentTraces; i++ {
		at := old.Add(time.Duration(i) * time.Second)
		if i >= coldTraces+linkedTraces {
			at = now
		}
		for span := 0; span < perTrace; span++ {
			id := fmt.Sprintf("%016x", i*perTrace+span+1)
			_, _ = rng.Read(payload)
			if err := enc.Encode(map[string]any{"index": map[string]string{"_index": index, "_id": id}}); err != nil {
				t.Fatal(err)
			}
			if err := enc.Encode(map[string]any{"traceId": traceKey(i), "spanId": id, "name": "load fixture", "startTime": at, "endTime": at.Add(time.Second), "resource": map[string]string{"service.name": "cold-load-fixture"}, "attributes": map[string]string{"payload": base64.StdEncoding.EncodeToString(payload)}}); err != nil {
				t.Fatal(err)
			}
		}
		if i%64 == 63 {
			flush()
		}
	}
	if bulk.Len() > 0 {
		flush()
	}
	call(http.MethodPost, "/"+index+"/_flush", nil)
	if err := search.RefreshIndex(ctx, index); err != nil {
		t.Fatal(err)
	}
	type primaryStats struct {
		Docs struct {
			Count   int64 `json:"count"`
			Deleted int64 `json:"deleted"`
		} `json:"docs"`
		Store struct {
			Bytes int64 `json:"size_in_bytes"`
		} `json:"store"`
	}
	stats := func() primaryStats {
		t.Helper()
		var response struct {
			All struct {
				Primaries primaryStats `json:"primaries"`
			} `json:"_all"`
		}
		if err := json.Unmarshal(call(http.MethodGet, "/"+index+"/_stats/docs,store", nil), &response); err != nil {
			t.Fatal(err)
		}
		return response.All.Primaries
	}
	measure := func() []time.Duration {
		t.Helper()
		var workers sync.WaitGroup
		results := make([]time.Duration, samples)
		errorsBySample := make([]error, samples)
		for worker := 0; worker < concurrency; worker++ {
			workers.Go(func() {
				for n := worker; n < samples; n += concurrency {
					id := traceKey(n * 37 % coldTraces)
					begin := time.Now()
					graph, found, err := query.GetTraceGraphByTraceID(ctx, id)
					results[n] = time.Since(begin)
					if err != nil || !found || len(graph.Data.Nodes) != perTrace || graph.Page.Truncated {
						errorsBySample[n] = fmt.Errorf("sample %d (found=%t, spans=%d): %v", n, found, len(graph.Data.Nodes), err)
					}
				}
			})
		}
		workers.Wait()
		for _, err := range errorsBySample {
			if err != nil {
				t.Fatal(err)
			}
		}
		slices.Sort(results)
		return results
	}
	before := stats()
	if before.Docs.Count != (coldTraces+linkedTraces+recentTraces)*perTrace {
		t.Fatalf("unexpected seeded population: %+v", before)
	}
	hot := measure()
	faults.mutate = func(ctx context.Context, span coldSpan) error {
		var payload map[string]any
		if err := json.Unmarshal(span.Source, &payload); err != nil {
			return err
		}
		payload["name"] = "revised during cleanup"
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := search.IndexSearchableDocument(ctx, index, span.Document.ID, body); err != nil {
			return err
		}
		faults.mutated = span
		return nil
	}
	started := time.Now()
	beforeFailure, err := store.Sweep(ctx, cutoff, linked)
	if !errors.Is(err, errInjectedColdRead) || beforeFailure.Archived == 0 {
		t.Fatalf("unexpected object read fault: %+v err=%v", beforeFailure, err)
	}
	continued, err := store.Sweep(ctx, cutoff, linked)
	if err == nil || !strings.Contains(err.Error(), "document version changed") || continued.Archived == 0 {
		t.Fatalf("unexpected frozen version fault: %+v err=%v", continued, err)
	}
	if _, err := search.GetDocument(ctx, index, faults.mutated.Document.ID); err != nil {
		t.Fatalf("changed version was removed: %v", err)
	}
	retried, err := store.Sweep(ctx, cutoff, linked)
	if err != nil {
		t.Fatalf("retry failed: %+v err=%v", retried, err)
	}
	elapsed := time.Since(started)
	after := stats()
	if after.Docs.Count != (linkedTraces+recentTraces)*perTrace {
		t.Fatalf("wrong population after retry: %+v", after)
	}
	noOp, err := store.Sweep(ctx, cutoff, linked)
	if err != nil || noOp.Archived != 0 || noOp.Linked != linkedTraces*perTrace {
		t.Fatalf("non-idempotent repeat: %+v err=%v", noOp, err)
	}
	changed, err := store.ReadColdSpans(ctx, []string{faults.mutated.TraceID})
	if err != nil || len(changed) != perTrace {
		t.Fatalf("retried trace missing/duplicate: count=%d err=%v", len(changed), err)
	}
	var revised int
	for _, span := range changed {
		if bytes.Contains(span, []byte(`"name":"revised during cleanup"`)) {
			revised++
		}
	}
	if revised != 1 {
		t.Fatal("revised version was not returned exactly once")
	}
	cold := measure()
	t.Logf("cold rows=%d elapsed=%s rate=%.1f spans/s uploads=%d compressed_bytes=%d; object failure: archived=%d; CAS conflict: archived=%d; retry: archived=%d; repeat: archived=%d", coldTraces*perTrace, elapsed.Round(time.Millisecond), float64(coldTraces*perTrace)/elapsed.Seconds(), faults.uploads, faults.bytes, beforeFailure.Archived, continued.Archived, retried.Archived, noOp.Archived)
	t.Logf("Trace graph %d requests concurrency=%d; hot p50=%s p95=%s p99=%s max=%s; cold p50=%s p95=%s p99=%s max=%s", samples, concurrency, hot[47].Round(time.Microsecond), hot[91].Round(time.Microsecond), hot[95].Round(time.Microsecond), hot[95].Round(time.Microsecond), cold[47].Round(time.Microsecond), cold[91].Round(time.Microsecond), cold[95].Round(time.Microsecond), cold[95].Round(time.Microsecond))
	if cold[91] > 500*time.Millisecond || cold[95] > 2*time.Second {
		t.Fatalf("cold graph latency exceeded isolated budget: p95=%s max=%s", cold[91], cold[95])
	}
	// Commit the deletions before the merge. The force-merge flush runs after
	// rewriting segments and is too late to advance the prior safe commit.
	call(http.MethodPost, "/"+index+"/_flush?force=true&wait_if_ongoing=true", nil)
	call(http.MethodPost, "/"+index+"/_forcemerge?max_num_segments=1&flush=true", nil)
	if err := search.RefreshIndex(ctx, index); err != nil {
		t.Fatal(err)
	}
	merged := stats()
	// Store byte metrics use a separate cache from docs metrics. With the
	// OpenSearch default (10s) the first stats response can show pre-merge
	// bytes alongside the new segment document counts.
	waitForStore := time.NewTimer(35 * time.Second)
	defer waitForStore.Stop()
	pollStore := time.NewTicker(time.Second)
	defer pollStore.Stop()
wait:
	for merged.Store.Bytes >= before.Store.Bytes {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-waitForStore.C:
			break wait
		case <-pollStore.C:
			merged = stats()
		}
	}
	t.Logf("hot primaries before: live=%d deleted=%d bytes=%d; after sweep: live=%d deleted=%d bytes=%d; after isolated merge: live=%d deleted=%d bytes=%d", before.Docs.Count, before.Docs.Deleted, before.Store.Bytes, after.Docs.Count, after.Docs.Deleted, after.Store.Bytes, merged.Docs.Count, merged.Docs.Deleted, merged.Store.Bytes)
	if merged.Docs.Count != after.Docs.Count || merged.Store.Bytes >= before.Store.Bytes {
		t.Fatalf("physical space not reclaimed in fixture: %+v", merged)
	}

}

var errInjectedColdRead = errors.New("injected cold archive readback failure")

type loadColdObjects struct {
	ColdSpanObjects
	uploads, bytes       int
	mutateAt, failReadAt int
	readbackKey          string
	mutate               func(context.Context, coldSpan) error
	mutateSpan, mutated  coldSpan
}

func (store *loadColdObjects) PutArchiveObject(ctx context.Context, key string, data []byte) error {
	if err := store.ColdSpanObjects.PutArchiveObject(ctx, key, data); err != nil {
		return err
	}
	store.uploads++
	store.bytes += len(data)
	if store.uploads != store.mutateAt && store.uploads != store.failReadAt {
		return nil
	}
	store.readbackKey = key
	if store.uploads == store.failReadAt {
		return nil
	}
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer r.Close()
	var spans []coldSpan
	if err = json.NewDecoder(r).Decode(&spans); err != nil || len(spans) == 0 {
		return fmt.Errorf("cannot inject fixture conflict: %v", err)
	}
	store.mutateSpan = spans[0]
	return nil
}

func (store *loadColdObjects) Read(ctx context.Context, key string) (io.ReadCloser, error) {
	if store.readbackKey == key {
		store.readbackKey = ""
		if store.uploads == store.failReadAt {
			return nil, errInjectedColdRead
		}
		if err := store.mutate(ctx, store.mutateSpan); err != nil {
			return nil, err
		}
	}
	return store.ColdSpanObjects.Read(ctx, key)
}
