// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package rest

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenSearchClientCheckConnection(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusForbidden)
	var probed, malformed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		username, password, ok := r.BasicAuth()
		if !ok || username != "test-user" || password != "test-password" {
			t.Error("missing configured basic authentication")
		}
		probed.Store(true)
		code := int(status.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if malformed.Load() {
			_, _ = io.WriteString(w, "invalid JSON")
		} else if code == http.StatusOK {
			_, _ = io.WriteString(w, `{"name":"node","cluster_name":"test-cluster","version":{"number":"2.18.0"}}`)
		} else {
			_, _ = io.WriteString(w, `{"error":{"type":"security_exception","reason":"forbidden"},"status":403}`)
		}
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	client := NewOpenSearchClient(OpenSearchClientConfig{
		Protocol: "http", Host: addr.IP.String(), Port: addr.Port,
		Username: "test-user", Password: "test-password",
	})
	if client == nil {
		t.Fatal("initial probe failure should still return a client")
	}
	defer func() { _ = client.Close() }()
	if !probed.Load() {
		t.Fatal("constructor did not probe the configured endpoint")
	}
	if CheckConnection(t.Context(), client) {
		t.Fatal("connection check succeeded after HTTP 403")
	}
	status.Store(http.StatusOK)
	if !CheckConnection(t.Context(), client) {
		t.Fatal("connection check failed for a valid Info response")
	}
	malformed.Store(true)
	if CheckConnection(t.Context(), client) {
		t.Fatal("connection check succeeded for malformed Info JSON")
	}
}

func TestNewOpenSearchClientWithTimeoutBoundsStartupProbe(t *testing.T) {
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	t.Setenv("OPENSEARCH_GO_REQUEST_TIMEOUT", "")
	guard, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()

	var probed atomic.Bool
	probeCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !probed.Swap(true) {
			select {
			case <-r.Context().Done():
				close(probeCanceled)
			case <-guard.Done():
			}
			return
		}
		_, _ = io.WriteString(w, `{"cluster_name":"test-cluster","version":{"number":"2.18.0"}}`)
	}))
	defer server.Close()

	addr := server.Listener.Addr().(*net.TCPAddr)
	client := NewOpenSearchClientWithTimeout(OpenSearchClientConfig{
		Protocol: "http", Host: addr.IP.String(), Port: addr.Port,
	}, 200*time.Millisecond)
	if client == nil {
		t.Fatal("a timed-out startup probe should still return a client")
	}
	defer func() { _ = client.Close() }()
	if guard.Err() != nil {
		t.Fatal("startup probe blocked until the test deadline")
	}
	select {
	case <-probeCanceled:
	case <-guard.Done():
		t.Fatal("startup probe request was not canceled")
	}
	if !CheckConnection(guard, client) {
		t.Fatal("client could not connect after the startup probe timed out")
	}
}
