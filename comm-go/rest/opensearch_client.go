// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package rest

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
)

// OpenSearchClientConfig configures an OpenSearch client.
type OpenSearchClientConfig struct {
	Protocol string
	Host     string
	Port     int
	Username string
	Password string `json:"-"`
}

// NewOpenSearchClient creates a client and probes the configured endpoint.
// A construction error returns nil. A failed probe leaves the client available
// for later requests. The caller should close the client when it is retired.
func NewOpenSearchClient(cfg OpenSearchClientConfig) *opensearchapi.Client {
	return NewOpenSearchClientWithTimeout(cfg, 0)
}

// NewOpenSearchClientWithTimeout bounds each request attempt, including startup probe attempts.
// A valid OPENSEARCH_GO_REQUEST_TIMEOUT value takes precedence over timeout.
// Zero uses the SDK default. The caller should close the client when it is retired.
func NewOpenSearchClientWithTimeout(cfg OpenSearchClientConfig, timeout time.Duration) *opensearchapi.Client {
	// Initialize the HTTP client.
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second, // Connection timeout.
			KeepAlive: 60 * time.Second, // Keep-alive duration.
		}).DialContext, // Dialer configuration.
		MaxIdleConns:          1000,             // Maximum idle connections.
		IdleConnTimeout:       60 * time.Second, // Idle connection timeout.
		ExpectContinueTimeout: 30 * time.Second, // Wait time for the first response.
		MaxIdleConnsPerHost:   500,              // Maximum idle connections per host.
		TLSHandshakeTimeout:   30 * time.Second,
		//nolint:gosec // Existing deployments may use self-signed certificates.
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	// Endpoint address.
	address := fmt.Sprintf("%s://%s:%d", cfg.Protocol, cfg.Host, cfg.Port)

	clientConfig := opensearch.Config{
		Addresses:      []string{address},
		Username:       cfg.Username,
		Password:       cfg.Password,
		Transport:      transport,
		RequestTimeout: timeout,
		RetryOnStatus:  []int{502, 503, 504, 429},
		MaxRetries:     1,
		// The configured endpoint may be a gateway; discovered node addresses
		// need not be reachable and may require additional cluster permissions.
		DiscoverNodesOnStart:  new(false),
		DiscoverNodesInterval: -1,
		NodeStatsInterval:     -1,
	}
	osc, err := opensearchapi.NewClient(opensearchapi.Config{Client: clientConfig})
	if err != nil {
		logger.Errorf("failed to initialize OpenSearch client: %v", err)
		return nil
	}
	CheckConnection(context.Background(), osc)
	return osc
}

// CheckConnection verifies that the client can retrieve cluster information.
func CheckConnection(ctx context.Context, osc *opensearchapi.Client) bool {
	info, err := osc.Info(ctx, nil)
	if err != nil {
		logger.Errorf("failed to get OpenSearch cluster info: %v", err)
		return false
	}
	logger.Debugf("connected to OpenSearch: cluster_name=%s version=%s", info.ClusterName, info.Version.Number)
	return true
}
