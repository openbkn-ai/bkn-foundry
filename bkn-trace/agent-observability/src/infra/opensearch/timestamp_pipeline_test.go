// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearch_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/internal/testopensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

func TestEnsureTraceTimestampPipelineRepairsOnlyZeroSpanTimestamps(t *testing.T) {
	requests := 0
	settingsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/_index_template/bkn-trace-timestamp-default":
			w.WriteHeader(http.StatusNotFound)
			return
		case r.Method == http.MethodPut && r.URL.Path == "/_ingest/pipeline/bkn-trace-span-timestamp-v1":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			content := string(body)
			if !strings.Contains(content, "startTime") || !strings.Contains(content, "0001-01-01T00:00:00Z") {
				t.Fatalf("pipeline must repair only zero trace timestamps: %s", content)
			}
			if !strings.Contains(content, "ctx.containsKey('traceId')") {
				t.Fatalf("pipeline must not alter log records: %s", content)
			}
		case r.Method == http.MethodPut && r.URL.Path == "/ss4o_traces-default-namespace/_settings":
			settingsCalls++
			if settingsCalls == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
			return
		case r.Method == http.MethodHead && r.URL.Path == "/ss4o_traces-default-namespace":
			w.WriteHeader(http.StatusNotFound)
			return
		case r.Method == http.MethodPut && r.URL.Path == "/ss4o_traces-default-namespace":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), `"index.default_pipeline":"bkn-trace-span-timestamp-v1"`) {
				t.Fatalf("new trace index must configure the timestamp repair pipeline: %s", body)
			}
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"acknowledged":true}`)
	}))
	defer server.Close()

	client := testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second)
	if err := client.EnsureTraceTimestampPipeline(t.Context(), "bkn-trace-span-timestamp-v1", "ss4o_traces-default-namespace"); err != nil {
		t.Fatalf("ensure timestamp pipeline: %v", err)
	}
	if requests != 6 {
		t.Fatalf("expected legacy cleanup, pipeline, two settings updates, existence check and index creation requests, got %d", requests)
	}
}

func TestEnsureTraceTimestampPipelineUpdatesExistingTraceIndex(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_index_template/bkn-trace-timestamp-default":
			if r.Method != http.MethodDelete {
				t.Fatalf("expected legacy template deletion, got %s", r.Method)
			}
			w.WriteHeader(http.StatusNotFound)
			return
		case "/_ingest/pipeline/bkn-trace-span-timestamp-v1":
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case "/ss4o_traces-default-namespace/_settings":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), `"index.default_pipeline":"bkn-trace-span-timestamp-v1"`) {
				t.Fatalf("existing trace index must use the timestamp repair pipeline: %s", body)
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second)
	if err := client.EnsureTraceTimestampPipeline(t.Context(), "bkn-trace-span-timestamp-v1", "ss4o_traces-default-namespace"); err != nil {
		t.Fatalf("ensure timestamp pipeline: %v", err)
	}
}

func TestEnsureTraceTimestampPipelineHandlesConcurrentIndexCreation(t *testing.T) {
	settingsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_index_template/bkn-trace-timestamp-default":
			w.WriteHeader(http.StatusNotFound)
		case "/_ingest/pipeline/bkn-trace-span-timestamp-v1":
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case "/ss4o_traces-default-namespace/_settings":
			settingsCalls++
			if settingsCalls == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case "/ss4o_traces-default-namespace":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"resource_already_exists_exception"}}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second)
	if err := client.EnsureTraceTimestampPipeline(t.Context(), "bkn-trace-span-timestamp-v1", "ss4o_traces-default-namespace"); err != nil {
		t.Fatalf("ensure timestamp pipeline after concurrent index creation: %v", err)
	}
	if settingsCalls != 2 {
		t.Fatalf("expected a settings retry after index creation race, got %d calls", settingsCalls)
	}
}

func TestEnsureTraceTimestampPipelineContinuesWhenLegacyTemplateCleanupFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_index_template/bkn-trace-timestamp-default":
			w.WriteHeader(http.StatusForbidden)
		case "/_ingest/pipeline/bkn-trace-span-timestamp-v1", "/ss4o_traces-default-namespace/_settings":
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second)
	if err := client.EnsureTraceTimestampPipeline(t.Context(), "bkn-trace-span-timestamp-v1", "ss4o_traces-default-namespace"); err != nil {
		t.Fatalf("legacy template cleanup must not block timestamp repair: %v", err)
	}
}
