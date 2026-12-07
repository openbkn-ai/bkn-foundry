// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearch_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

func TestNewRejectsUnsupportedEndpoints(t *testing.T) {
	for _, endpoint := range []string{"", "localhost:9200", "ftp://example.test", "http://", "http://%", "http://example.test/proxy", "http://example.test:99999"} {
		if client, err := opensearch.New(endpoint, opensearch.AuthConfig{}, time.Second); client != nil || err == nil {
			t.Errorf("New(%q) returned client=%v, err=%v", endpoint, client, err)
		}
	}
}

func TestSharedClientRetriesServiceUnavailableAndBoundsFinalResponse(t *testing.T) {
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	var probes, unavailableReads, redirects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != "reader" || password != "fixture" {
			t.Error("request is missing the configured basic authentication")
		}
		switch r.URL.EscapedPath() {
		case "/":
			probes.Add(1)
			_, _ = io.WriteString(w, `{"name":"node","cluster_name":"test-cluster","version":{"number":"2.18.0"}}`)
		case "/events/_doc/a%2Fb":
			unavailableReads.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, strings.Repeat("x", 128))
		case "/events/_doc/redirect":
			redirects.Add(1)
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(http.StatusFound)
			_, _ = io.WriteString(w, strings.Repeat("x", 128))
		default:
			t.Errorf("unexpected request path: %s", r.URL.EscapedPath())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := opensearch.New(server.URL+"/", opensearch.AuthConfig{Enabled: true, Username: "reader", Password: "fixture"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	for _, test := range []struct {
		id     string
		status int
	}{
		{id: "a/b", status: http.StatusServiceUnavailable},
		{id: "redirect", status: http.StatusFound},
	} {
		_, n, err := client.GetDocumentBounded(t.Context(), "events", test.id, 10)
		var status *opensearch.StatusError
		if n != 11 || !errors.Is(err, opensearch.ErrResponseReadBudget) ||
			!errors.As(err, &status) || status.StatusCode != test.status {
			t.Fatalf("expected bounded HTTP %d response, read=%d err=%v", test.status, n, err)
		}
	}
	if probes.Load() != 1 || unavailableReads.Load() != 2 || redirects.Load() != 1 {
		t.Fatalf("expected one probe, two attempts for 503, and no redirect follow, probes=%d attempts=%d redirects=%d", probes.Load(), unavailableReads.Load(), redirects.Load())
	}
}

func TestSharedClientTimeoutBoundsProbeAndStream(t *testing.T) {
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			_, _ = io.WriteString(w, `{"_source":`)
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush response headers: %v", err)
			}
		}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()

	client, err := opensearch.New(server.URL, opensearch.AuthConfig{}, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if ctx.Err() != nil {
		t.Fatal("startup probe did not time out before the caller deadline")
	}

	_, n, err := client.GetDocumentBounded(ctx, "events", "id", 1024)
	if n == 0 || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected timeout while reading the document stream, read=%d err=%v, caller err=%v", n, err, ctx.Err())
	}
}
