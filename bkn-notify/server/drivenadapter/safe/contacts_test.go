// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package safe_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/safe"
)

func TestContacts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/api/safe/in/v1/users/contacts" || string(body) != `{"ids":["u1","u9"]}` {
			t.Errorf("request %s %s %s", r.Method, r.URL.Path, body)
		}
		_, _ = io.WriteString(w, `{"entries":[{"id":"u1","name":"A","email":"u1@example.com","feishu_user_id":null,"enabled":true}]}`)
	}))
	defer server.Close()
	got, err := safe.New(server.URL, time.Second).Contacts(context.Background(), []string{"u1", "u9"})
	want := entity.Contact{ID: "u1", Email: "u1@example.com", Enabled: true}
	if err != nil || len(got) != 1 || got["u1"] != want {
		t.Fatalf("contacts %+v, %v", got, err)
	}
}
