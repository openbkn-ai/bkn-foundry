// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package token resolves a bearer credential to its account: an OAuth token
// through Hydra's introspection, an API key a person issued in bkn-safe
// (bak_…) through bkn-safe's key introspection, as the other services do.
package token

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

const (
	apiKeyPrefix        = "bak_"
	hydraIntrospectPath = "/admin/oauth2/introspect"
	apiKeyIntrospectURI = "/api/safe/v1/api-keys/introspect"
	maxResponseBytes    = 1 << 20
	accountTypeApp      = "app"
	accountTypeUser     = "user"
)

// Verifier checks a credential against the service that issued it.
type Verifier struct {
	hydraURL  string
	apiKeyURL string
	client    *http.Client
}

var _ driven.TokenVerifier = (*Verifier)(nil)

// New returns a verifier for Hydra's admin endpoint and bkn-safe's base URL,
// for example http://bkn-safe-hydra-admin:4445 and http://bkn-safe:3000.
func New(hydraAdminURL, bknSafeURL string, timeout time.Duration) *Verifier {
	return &Verifier{
		hydraURL:  strings.TrimSuffix(hydraAdminURL, "/") + hydraIntrospectPath,
		apiKeyURL: strings.TrimSuffix(bknSafeURL, "/") + apiKeyIntrospectURI,
		client:    &http.Client{Timeout: timeout},
	}
}

// introspection holds the fields both endpoints answer with that are used
// here. Hydra marks a client-credentials token by sub equal to client_id.
type introspection struct {
	Active      bool   `json:"active"`
	Sub         string `json:"sub"`
	ClientID    string `json:"client_id"`
	AccountType string `json:"account_type"`
}

// Verify returns the credential's account, or entity.ErrUnauthenticated when
// the issuer does not accept it. Other errors mean the issuer could not be
// asked.
func (v *Verifier) Verify(ctx context.Context, token string) (entity.Caller, error) {
	var (
		info introspection
		err  error
	)
	if strings.HasPrefix(token, apiKeyPrefix) {
		body, _ := json.Marshal(map[string]string{"token": token})
		info, err = v.post(ctx, v.apiKeyURL, "application/json", body)
	} else {
		form := url.Values{"token": {token}}.Encode()
		info, err = v.post(ctx, v.hydraURL, "application/x-www-form-urlencoded", []byte(form))
		if info.AccountType == "" && info.Sub != "" {
			info.AccountType = accountTypeUser
			if info.Sub == info.ClientID {
				info.AccountType = accountTypeApp
			}
		}
	}
	if err != nil {
		return entity.Caller{}, err
	}
	if !info.Active || info.Sub == "" {
		return entity.Caller{}, entity.ErrUnauthenticated
	}
	return entity.Caller{AccountID: info.Sub, AccountType: info.AccountType}, nil
}

func (v *Verifier) post(ctx context.Context, endpoint, contentType string, body []byte) (introspection, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return introspection{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return introspection{}, fmt.Errorf("introspect credential: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return introspection{}, fmt.Errorf("introspect credential: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return introspection{}, fmt.Errorf("introspect credential: status %d", resp.StatusCode)
	}
	var info introspection
	if err := json.Unmarshal(data, &info); err != nil {
		return introspection{}, fmt.Errorf("introspect credential: %w", err)
	}
	return info, nil
}
