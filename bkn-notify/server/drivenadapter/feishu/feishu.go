// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package feishu sends notifications as direct messages of a Feishu app bot.
package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

const (
	// DefaultBaseURL is the Feishu open platform.
	DefaultBaseURL = "https://open.feishu.cn"

	// tokenMargin is how early a cached token is replaced.
	tokenMargin = 5 * time.Minute

	// Answer codes worth another attempt: rate limits and a token that is no
	// longer accepted.
	codeRateLimited  = 99991400
	codeSendTooFast  = 230020
	codeTokenInvalid = 99991663
	codeTokenExpired = 99991677
)

// Feishu is the Feishu channel.
type Feishu struct {
	baseURL, appID, appSecret string
	client                    *http.Client

	mu     sync.Mutex
	token  string
	expiry time.Time
}

var _ driven.Channel = (*Feishu)(nil)

// New returns the channel of one app.
func New(baseURL, appID, appSecret string) *Feishu {
	return &Feishu{
		baseURL: strings.TrimRight(baseURL, "/"), appID: appID, appSecret: appSecret,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

func (f *Feishu) Name() entity.Channel { return entity.ChannelFeishu }

func (f *Feishu) Address(contact entity.Contact) string { return contact.FeishuUserID }

type answer struct {
	Code    int    `json:"code"`
	Message string `json:"msg"`
	Token   string `json:"tenant_access_token"`
	Expire  int    `json:"expire"`
}

func (f *Feishu) post(ctx context.Context, path, token string, body any) (answer, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return answer{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return answer{}, err
	}
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := f.client.Do(request)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var result answer
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return answer{}, fmt.Errorf("feishu answered status %d: %w", response.StatusCode, err)
	}
	if result.Code == 0 && response.StatusCode != http.StatusOK {
		return answer{}, fmt.Errorf("feishu answered status %d", response.StatusCode)
	}
	return result, nil
}

func (f *Feishu) tenantToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && time.Now().Before(f.expiry) {
		return f.token, nil
	}
	result, err := f.post(ctx, "/open-apis/auth/v3/tenant_access_token/internal", "",
		map[string]string{"app_id": f.appID, "app_secret": f.appSecret})
	if err != nil {
		return "", err
	}
	if result.Code != 0 || result.Token == "" {
		return "", fmt.Errorf("feishu token refused: code %d %s", result.Code, result.Message)
	}
	f.token = result.Token
	f.expiry = time.Now().Add(time.Duration(result.Expire)*time.Second - tokenMargin)
	return f.token, nil
}

func plainText(content string) map[string]any {
	return map[string]any{"tag": "plain_text", "content": content}
}

// Send sends a card holding the title and one button to the link.
func (f *Feishu) Send(ctx context.Context, userID string, message entity.Message) error {
	token, err := f.tenantToken(ctx)
	if err != nil {
		return err
	}
	card, err := json.Marshal(map[string]any{
		"header": map[string]any{"title": plainText(message.Title)},
		"elements": []any{map[string]any{"tag": "action", "actions": []any{map[string]any{
			"tag": "button", "type": "primary", "text": plainText(message.Button), "url": message.Link,
		}}}},
	})
	if err != nil {
		return err
	}
	result, err := f.post(ctx, "/open-apis/im/v1/messages?receive_id_type=user_id", token,
		map[string]string{"receive_id": userID, "msg_type": "interactive", "content": string(card)})
	if err != nil {
		return err
	}
	switch result.Code {
	case 0:
		return nil
	case codeTokenInvalid, codeTokenExpired:
		f.mu.Lock()
		f.token = ""
		f.mu.Unlock()
		fallthrough
	case codeRateLimited, codeSendTooFast:
		return fmt.Errorf("feishu send: code %d %s", result.Code, result.Message)
	default:
		return fmt.Errorf("feishu send: code %d %s: %w", result.Code, result.Message, entity.ErrPermanent)
	}
}
