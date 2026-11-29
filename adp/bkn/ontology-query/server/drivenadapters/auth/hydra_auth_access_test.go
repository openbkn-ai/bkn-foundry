// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type metricRoundTripper func(*http.Request) (*http.Response, error)

func (f metricRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestMetricOAuthFailureCarriesOnlySafeDiagnostics(t *testing.T) {
	const private = "internal upstream diagnostic"
	for _, tc := range []struct {
		reason string
		status int
		cause  error
		body   string
	}{
		{reason: "timeout", cause: context.DeadlineExceeded},
		{reason: "dns_failure", cause: &net.DNSError{Err: private, Name: private}},
		{reason: "transport_failure", cause: errors.New(private)},
		{reason: "upstream_status", status: http.StatusBadGateway, body: private},
		{reason: "invalid_response", status: http.StatusOK, body: private},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			adapter := objectMetricHydraAuth{
				endpoint: "http://hydra.invalid/admin/oauth2/introspect",
				client: &http.Client{Transport: metricRoundTripper(func(*http.Request) (*http.Response, error) {
					if tc.cause != nil {
						return nil, tc.cause
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})},
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Request.Header.Set("Authorization", "Bearer unit-test-token")
			_, err := adapter.VerifyToken(context.Background(), c)
			var failure *MetricOAuthFailure
			if !errors.Is(err, ErrMetricOAuthUnavailable) || !errors.As(err, &failure) ||
				failure.Reason != tc.reason || failure.UpstreamStatus != tc.status || strings.Contains(err.Error(), private) {
				t.Fatalf("failure = %+v, error = %v", failure, err)
			}
		})
	}
}
