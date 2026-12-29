// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package feishu_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/feishu"
)

func TestSendCachesTheTokenAndSortsAnswers(t *testing.T) {
	tokens, code := 0, "0"
	var sent map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			tokens++
			_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"t-1","expire":7200}`)
			return
		}
		if r.URL.Query().Get("receive_id_type") != "user_id" || r.Header.Get("Authorization") != "Bearer t-1" {
			t.Errorf("request %s %v", r.URL, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = io.WriteString(w, `{"code":`+code+`}`)
	}))
	defer server.Close()
	channel := feishu.New(server.URL, "app", "secret")
	message := entity.Message{Title: "新的权限申请", Link: "https://studio.example.com/x", Button: "打开"}
	send := func() error { return channel.Send(context.Background(), "ou-1", message) }

	if err := send(); err != nil {
		t.Fatal(err)
	}
	want := `{"elements":[{"actions":[{"tag":"button","text":{"content":"打开","tag":"plain_text"},"type":"primary",` +
		`"url":"https://studio.example.com/x"}],"tag":"action"}],"header":{"title":{"content":"新的权限申请","tag":"plain_text"}}}`
	if sent["receive_id"] != "ou-1" || sent["msg_type"] != "interactive" || sent["content"] != want {
		t.Fatalf("sent %v", sent)
	}
	code = "99991400"
	if err := send(); err == nil || errors.Is(err, entity.ErrPermanent) {
		t.Fatalf("rate limit: %v", err)
	}
	code = "230013"
	if err := send(); !errors.Is(err, entity.ErrPermanent) {
		t.Fatalf("refusal: %v", err)
	}
	if tokens != 1 {
		t.Fatalf("token asked %d times, want 1", tokens)
	}
	code = "99991663"
	if err := send(); err == nil || errors.Is(err, entity.ErrPermanent) {
		t.Fatalf("stale token: %v", err)
	}
	code = "0"
	if err := send(); err != nil || tokens != 2 {
		t.Fatalf("after a stale token: %v, %d tokens", err, tokens)
	}
}
