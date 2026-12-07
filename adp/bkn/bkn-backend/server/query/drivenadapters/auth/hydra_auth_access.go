// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

type hydraAuthAccess struct {
	hydra hydra.Hydra
}

func NewHydraAuthAccess(appSetting *common.AppSetting) interfaces.AuthAccess {
	return &hydraAuthAccess{
		hydra: hydra.NewHydra(appSetting.HydraAdminSetting),
	}
}

func (h *hydraAuthAccess) VerifyToken(ctx context.Context, c *gin.Context) (hydra.Visitor, error) {
	return h.hydra.VerifyToken(ctx, c)
}

var (
	ErrInactiveMetricToken    = errors.New("active OAuth bearer token required")
	ErrMetricOAuthUnavailable = errors.New("OAuth introspection unavailable")
)

// MetricOAuthFailure carries only operator-safe diagnostics about introspection.
type MetricOAuthFailure struct {
	Reason         string
	UpstreamStatus int
}

func (*MetricOAuthFailure) Error() string { return ErrMetricOAuthUnavailable.Error() }
func (*MetricOAuthFailure) Unwrap() error { return ErrMetricOAuthUnavailable }

func metricOAuthTransportFailure(err error) *MetricOAuthFailure {
	var networkError net.Error
	var dnsError *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return &MetricOAuthFailure{Reason: "canceled"}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		return &MetricOAuthFailure{Reason: "timeout"}
	case errors.As(err, &dnsError):
		return &MetricOAuthFailure{Reason: "dns_failure"}
	default:
		return &MetricOAuthFailure{Reason: "transport_failure"}
	}
}

type objectMetricHydraAuth struct {
	endpoint string
	client   *http.Client
}

// NewObjectMetricHydraAuth distinguishes an inactive token from a failed introspection.
func NewObjectMetricHydraAuth(setting hydra.HydraAdminSetting) interfaces.AuthService {
	scheme := setting.HydraAdminProcotol
	if scheme == "" {
		scheme = "http"
	}
	endpoint := url.URL{Scheme: scheme, Host: net.JoinHostPort(setting.HydraAdminHost, strconv.Itoa(setting.HydraAdminPort)), Path: "/admin/oauth2/introspect"}
	return objectMetricHydraAuth{
		endpoint: endpoint.String(),
		client: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				IdleConnTimeout:     90 * time.Second,
				MaxIdleConnsPerHost: 16,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (h objectMetricHydraAuth) VerifyToken(ctx context.Context, c *gin.Context) (hydra.Visitor, error) {
	fields := strings.Fields(c.GetHeader("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return hydra.Visitor{}, ErrInactiveMetricToken
	}
	body := url.Values{"token": {fields[1]}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, strings.NewReader(body))
	if err != nil {
		return hydra.Visitor{}, &MetricOAuthFailure{Reason: "invalid_configuration"}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := h.client.Do(request)
	if err != nil {
		return hydra.Visitor{}, metricOAuthTransportFailure(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return hydra.Visitor{}, &MetricOAuthFailure{Reason: "upstream_status", UpstreamStatus: response.StatusCode}
	}
	const maxIntrospectionBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxIntrospectionBytes+1))
	if err != nil {
		failure := metricOAuthTransportFailure(err)
		failure.UpstreamStatus = response.StatusCode
		return hydra.Visitor{}, failure
	}
	var info struct {
		Active   *bool  `json:"active"`
		Subject  string `json:"sub"`
		ClientID string `json:"client_id"`
		Ext      struct {
			VisitorType hydra.VisitorType `json:"visitor_type"`
		} `json:"ext"`
	}
	if len(raw) > maxIntrospectionBytes || jsoncodec.Unmarshal(raw, &info) != nil || info.Active == nil {
		return hydra.Visitor{}, &MetricOAuthFailure{Reason: "invalid_response", UpstreamStatus: response.StatusCode}
	}
	if !*info.Active {
		return hydra.Visitor{}, ErrInactiveMetricToken
	}
	if strings.TrimSpace(info.Subject) == "" {
		return hydra.Visitor{}, &MetricOAuthFailure{Reason: "invalid_response", UpstreamStatus: response.StatusCode}
	}
	kind := info.Ext.VisitorType
	if info.Subject == info.ClientID {
		kind = hydra.VisitorType_App
	}
	switch kind {
	case hydra.VisitorType_RealName:
		kind = hydra.VisitorType_User
	case hydra.VisitorType_User, hydra.VisitorType_App, hydra.VisitorType_Anonymous:
	default:
		return hydra.Visitor{}, &MetricOAuthFailure{Reason: "invalid_response", UpstreamStatus: response.StatusCode}
	}
	return hydra.Visitor{ID: info.Subject, Type: kind, ClientID: info.ClientID}, nil
}
