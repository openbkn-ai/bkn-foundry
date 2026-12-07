// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

//go:build integration

package opensearchtraceaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/internal/testopensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

func TestArchiveFrozenSafetyRealOpenSearch(t *testing.T) {
	endpoint := os.Getenv("BKN_FROZEN_ARCHIVE_TEST_URL")
	if endpoint == "" {
		t.Skip("isolated OpenSearch required")
	}
	if endpoint != "http://127.0.0.1:39258" && endpoint != "http://127.0.0.1:9200" {
		t.Fatal("endpoint guard")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	httpClient := &http.Client{Timeout: 5 * time.Second}
	prefix := fmt.Sprintf("frozen-test-%d", time.Now().UnixNano())
	indices := []string{prefix + "-a", prefix + "-b"}
	alias := prefix + "-alias"
	call := func(method, path string, body []byte) int {
		t.Helper()
		r, e := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		r.Header.Set("Content-Type", "application/json")
		res, e := httpClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	for _, index := range indices {
		if call("PUT", "/"+index, []byte(`{"mappings":{"properties":{"traceId":{"type":"text","fields":{"keyword":{"type":"keyword"}}}}}}`)) != 200 {
			t.Fatal("create index")
		}
		defer func(index string) {
			r, _ := http.NewRequest("DELETE", endpoint+"/"+index, nil)
			res, e := httpClient.Do(r)
			if e != nil {
				t.Error(e)
				return
			}
			res.Body.Close()
			if res.StatusCode >= 300 {
				t.Error("cleanup", res.StatusCode)
			}
		}(index)
		if call("POST", "/_aliases", []byte(fmt.Sprintf(`{"actions":[{"add":{"index":%q,"alias":%q}}]}`, index, alias))) != 200 {
			t.Fatal("alias")
		}
	}
	put := func(index, id, trace string) {
		t.Helper()
		if status := call("PUT", "/"+index+"/_doc/"+id+"?routing=route&refresh=true", []byte(fmt.Sprintf(`{"traceId":%q,"spanId":"span"}`, trace))); status != 200 && status != 201 {
			t.Fatal("put", status)
		}
	}
	for _, index := range indices {
		put(index, "same", "trace")
	}
	store := NewArchiveStore(testopensearch.New(t, endpoint, opensearch.AuthConfig{}, 5*time.Second), alias)
	candidates, e := store.Enrich(ctx, []archivesvc.Candidate{{ID: "candidate", Payload: []byte(`{"call_facts":[{"trace_id":"trace"}]}`)}})
	if e != nil {
		t.Fatal(e)
	}
	var payload struct {
		Records []opensearch.FrozenDocument `json:"technical_trace_records"`
	}
	if e = json.Unmarshal(candidates[0].Payload, &payload); e != nil || len(payload.Records) != 2 {
		t.Fatal("freeze", e)
	}
	for _, d := range payload.Records {
		if d.Routing != "route" || d.SeqNo == nil || d.PrimaryTerm == nil {
			t.Fatal("missing version/routing")
		}
	}
	put(indices[0], "late", "trace")
	if e = store.Purge(ctx, []archivesvc.Candidate{{Payload: []byte(`{"technical_trace_ids":["trace"],"technical_traces":[]}`)}}); e == nil {
		t.Fatal("legacy cleanup allowed")
	}
	// Change one frozen document. The other may delete, but changed/late must survive.
	put(indices[1], "same", "trace")
	if e = store.Purge(ctx, candidates); e == nil {
		t.Fatal("updated version deleted")
	}
	for _, path := range []string{indices[0] + "/_doc/late", indices[1] + "/_doc/same"} {
		if call("GET", "/"+path+"?routing=route", nil) != 200 {
			t.Fatal("unfrozen data removed")
		}
	}
	// A previously removed frozen version is a safe retry, even when CAS returns 409.
	if call("DELETE", "/"+indices[1]+"/_doc/same?routing=route&refresh=true", nil) != 200 {
		t.Fatal("fixture delete")
	}
	if e = store.Purge(ctx, candidates); e != nil {
		t.Fatalf("partially completed retry: %v", e)
	}
	if call("GET", "/"+indices[0]+"/_doc/late?routing=route", nil) != 200 {
		t.Fatal("late record deleted")
	}
	t.Log("alias concrete identities, routing/version freeze, CAS update protection, legacy refusal, partial-delete retry, late record retention passed")
}

// Exercise the actual OpenSearch result window, not only a synthetic response.
func TestArchiveCountLimitRealOpenSearch(t *testing.T) {
	endpoint := os.Getenv("BKN_FROZEN_ARCHIVE_TEST_URL")
	if endpoint == "" {
		t.Skip("isolated OpenSearch required")
	}
	if endpoint != "http://127.0.0.1:39258" && endpoint != "http://127.0.0.1:9200" {
		t.Fatal("endpoint guard")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 30 * time.Second}
	index := fmt.Sprintf("archive-count-test-%d", time.Now().UnixNano())
	call := func(method, path string, body []byte) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode >= 300 {
			t.Fatalf("fixture request failed: %s %s status=%d error=%v", method, path, res.StatusCode, err)
		}
		return raw
	}
	call("PUT", "/"+index, []byte(`{"mappings":{"properties":{"traceId":{"type":"keyword","fields":{"keyword":{"type":"keyword"}}}}}}`))
	defer func() {
		req, _ := http.NewRequest(http.MethodDelete, endpoint+"/"+index, nil)
		res, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		res.Body.Close()
		if res.StatusCode >= 300 {
			t.Error("fixture cleanup", res.StatusCode)
		}
	}()
	var bulk bytes.Buffer
	for i := 0; i < 15072; i++ {
		trace := "a"
		if i >= 10000 {
			trace = "b"
		}
		fmt.Fprintf(&bulk, `{"index":{"_index":%q,"_id":%q}}`+"\n"+`{"traceId":%q}`+"\n", index, fmt.Sprint(i), trace)
	}
	var result struct {
		Errors bool `json:"errors"`
	}
	if err := json.Unmarshal(call("POST", "/_bulk?refresh=true", bulk.Bytes()), &result); err != nil || result.Errors {
		t.Fatalf("bulk fixture failed: %v", err)
	}
	store := NewArchiveStore(testopensearch.New(t, endpoint, opensearch.AuthConfig{}, 30*time.Second), index)
	candidate := func(ids string) []archivesvc.Candidate {
		return []archivesvc.Candidate{{ID: "count-interaction", Payload: []byte(`{"technical_trace_ids":` + ids + `}`)}}
	}
	if got, err := store.Enrich(ctx, candidate(`["a"]`)); err != nil || len(got) != 1 {
		t.Fatalf("10000 boundary rejected: %v", err)
	}
	assertCount := func(ids string, want int64) {
		t.Helper()
		got, err := store.Enrich(ctx, candidate(ids))
		var detail *archivesvc.PayloadBudgetError
		if got != nil || !errors.As(err, &detail) || detail.Stage != "technical_count" || detail.Actual != want || detail.Limit != 10000 || detail.Unit != "rows" || errors.Is(err, archivesvc.ErrIncompleteCandidates) {
			t.Fatalf("count %d misclassified: %v", want, err)
		}
	}
	assertCount(`["a","b"]`, 15072)
	call("PUT", "/"+index+"/_doc/extra?refresh=true", []byte(`{"traceId":"a"}`))
	assertCount(`["a"]`, 10001)
	var count struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(call("GET", "/"+index+"/_count", nil), &count); err != nil || count.Count != 15073 {
		t.Fatalf("source changed during count rejection: %+v %v", count, err)
	}
}
