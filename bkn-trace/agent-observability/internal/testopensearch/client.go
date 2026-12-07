// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package testopensearch constructs SDK-backed Trace clients for tests.
package testopensearch

import (
	"net/http"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
	sdk "github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func New(t testing.TB, endpoint string, auth opensearch.AuthConfig, timeout time.Duration) *opensearch.Client {
	t.Helper()
	return NewWithHTTPClient(t, endpoint, auth, &http.Client{Timeout: timeout})
}

func NewWithHTTPClient(t testing.TB, endpoint string, auth opensearch.AuthConfig, httpClient *http.Client) *opensearch.Client {
	t.Helper()
	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// Keep SDK background health checks out of the test's request sequence.
	const probeHeader = "X-Test-OpenSearch-Probe"
	config := sdk.Config{
		Addresses: []string{endpoint},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get(probeHeader) != "" {
				return nil, http.ErrNotSupported
			}
			return client.Do(req)
		}),
		RetryOnStatus:         []int{502, 503, 504, 429},
		MaxRetries:            1,
		DiscoverNodesOnStart:  new(false),
		DiscoverNodesInterval: -1,
		NodeStatsInterval:     -1,
		HealthCheckRequestModifier: func(req *http.Request) {
			req.Header.Set(probeHeader, "1")
		},
	}

	if auth.Enabled {
		config.Username = auth.Username
		config.Password = auth.Password
	}
	api, err := opensearchapi.NewClient(opensearchapi.Config{Client: config})
	if err != nil {
		t.Fatal(err)
	}
	adapter := opensearch.NewWithClient(api)
	t.Cleanup(adapter.Close)
	return adapter
}
