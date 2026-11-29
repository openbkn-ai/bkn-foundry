// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.
package opensearch

import (
	"net/http"
	"testing"
	"time"
)

// Anything in the process may close the idle connections of http.DefaultTransport at any
// time (httptest.Server.Close always does), and a request that is just reusing one of them
// then fails with "http: CloseIdleConnections called". A client from New keeps its own
// connection pool so that cannot reach it.
func TestNewClientsKeepTheirOwnConnectionPool(t *testing.T) {
	first := New("http://first.example", AuthConfig{}, time.Second)
	second := New("http://second.example", AuthConfig{}, 2*time.Second)

	firstTransport, ok := first.httpClient.Transport.(*http.Transport)
	if !ok || firstTransport == nil || firstTransport == http.DefaultTransport {
		t.Fatalf("client from New uses the process-wide transport: %#v", first.httpClient.Transport)
	}
	if secondTransport, _ := second.httpClient.Transport.(*http.Transport); secondTransport == firstTransport {
		t.Fatal("two clients from New share one connection pool")
	}
	if first.httpClient.Timeout != time.Second || second.httpClient.Timeout != 2*time.Second {
		t.Fatalf("timeouts not kept: %v, %v", first.httpClient.Timeout, second.httpClient.Timeout)
	}
	if firstTransport.Proxy == nil {
		t.Fatal("client from New lost the default transport's proxy settings")
	}
}
