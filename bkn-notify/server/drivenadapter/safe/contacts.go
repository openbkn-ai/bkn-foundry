// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package safe looks up in bkn-safe how accounts are reached.
package safe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// Directory calls bkn-safe's internal contacts route.
type Directory struct {
	url    string
	client *http.Client
}

var _ driven.Directory = (*Directory)(nil)

// New returns a directory on bkn-safe at baseURL.
func New(baseURL string, timeout time.Duration) *Directory {
	return &Directory{
		url:    strings.TrimRight(baseURL, "/") + "/api/safe/in/v1/users/contacts",
		client: &http.Client{Timeout: timeout},
	}
}

// Contacts looks up at most 200 ids. Nothing is kept: addresses are read at
// send time.
func (d *Directory) Contacts(ctx context.Context, ids []string) (map[string]entity.Contact, error) {
	body, err := json.Marshal(map[string][]string{"ids": ids})
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := d.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("contacts request: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("contacts request: status %d", response.StatusCode)
	}
	var answer struct {
		Entries []struct {
			ID           string `json:"id"`
			Email        string `json:"email"`
			FeishuUserID string `json:"feishu_user_id"`
			Enabled      bool   `json:"enabled"`
		} `json:"entries"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return nil, fmt.Errorf("contacts response: %w", err)
	}
	contacts := make(map[string]entity.Contact, len(answer.Entries))
	for _, e := range answer.Entries {
		contacts[e.ID] = entity.Contact{
			ID: e.ID, Email: e.Email, FeishuUserID: e.FeishuUserID, Enabled: e.Enabled,
		}
	}
	return contacts, nil
}
