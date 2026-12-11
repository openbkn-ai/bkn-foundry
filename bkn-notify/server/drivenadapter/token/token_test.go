// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package token

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

// issuer stands in for Hydra's admin API and bkn-safe's key introspection.
func issuer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/oauth2/introspect", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("hydra got content type %q", r.Header.Get("Content-Type"))
		}
		switch r.FormValue("token") {
		case "user-token":
			_, _ = w.Write([]byte(`{"active":true,"sub":"u1","client_id":"studio"}`))
		case "app-token":
			_, _ = w.Write([]byte(`{"active":true,"sub":"app1","client_id":"app1"}`))
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"active":false}`))
		}
	})
	mux.HandleFunc("POST /api/safe/v1/api-keys/introspect", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["token"] == "bak_good" {
			_, _ = w.Write([]byte(`{"active":true,"sub":"u2","account_type":"user"}`))
			return
		}
		_, _ = w.Write([]byte(`{"active":false}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestVerifier(t *testing.T) {
	server := issuer(t)
	v := New(server.URL+"/", server.URL, time.Second)
	ctx := context.Background()
	cases := []struct {
		token string
		want  entity.Caller
		err   error
	}{
		{"user-token", entity.Caller{AccountID: "u1", AccountType: "user"}, nil},
		{"app-token", entity.Caller{AccountID: "app1", AccountType: "app"}, nil},
		{"bak_good", entity.Caller{AccountID: "u2", AccountType: "user"}, nil},
		{"revoked", entity.Caller{}, entity.ErrUnauthenticated},
		{"bak_revoked", entity.Caller{}, entity.ErrUnauthenticated},
	}
	for _, tc := range cases {
		got, err := v.Verify(ctx, tc.token)
		if !errors.Is(err, tc.err) || got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v, %v", tc.token, got, err, tc.want, tc.err)
		}
	}
	if _, err := v.Verify(ctx, "broken"); err == nil || errors.Is(err, entity.ErrUnauthenticated) {
		t.Errorf("an issuer failure must not read as an inactive token: %v", err)
	}
}

type countingVerifier struct {
	calls atomic.Int32
	err   error
	block chan struct{}
}

func (c *countingVerifier) Verify(ctx context.Context, token string) (entity.Caller, error) {
	c.calls.Add(1)
	if c.block != nil {
		<-c.block
		if err := ctx.Err(); err != nil {
			return entity.Caller{}, err
		}
	}
	if c.err != nil {
		return entity.Caller{}, c.err
	}
	return entity.Caller{AccountID: token}, nil
}

func TestCachedKeepsSuccessesForTTL(t *testing.T) {
	inner := &countingVerifier{}
	cached := NewCached(inner, 30*time.Second)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cached.now = func() time.Time { return now }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if got, err := cached.Verify(ctx, "t1"); err != nil || got.AccountID != "t1" {
			t.Fatalf("verify: %+v %v", got, err)
		}
	}
	if inner.calls.Load() != 1 {
		t.Fatalf("%d introspections within the ttl", inner.calls.Load())
	}
	now = now.Add(30 * time.Second)
	if _, err := cached.Verify(ctx, "t1"); err != nil || inner.calls.Load() != 2 {
		t.Fatalf("expired entry was served: %d calls", inner.calls.Load())
	}
}

func TestCachedNeverKeepsFailures(t *testing.T) {
	inner := &countingVerifier{err: entity.ErrUnauthenticated}
	cached := NewCached(inner, time.Minute)
	for i := 0; i < 2; i++ {
		if _, err := cached.Verify(context.Background(), "t1"); !errors.Is(err, entity.ErrUnauthenticated) {
			t.Fatalf("verify: %v", err)
		}
	}
	if inner.calls.Load() != 2 {
		t.Fatalf("a failure was cached: %d calls", inner.calls.Load())
	}
}

func TestCachedMergesConcurrentChecks(t *testing.T) {
	inner := &countingVerifier{block: make(chan struct{})}
	cached := NewCached(inner, 0)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	results := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cached.Verify(ctx, "t1")
			results <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	// The first caller going away does not fail the shared check.
	cancel()
	close(inner.block)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("merged check failed: %v", err)
		}
	}
	if inner.calls.Load() != 1 {
		t.Fatalf("%d introspections for concurrent checks", inner.calls.Load())
	}
	// With ttl 0 nothing is cached.
	if _, err := cached.Verify(context.Background(), "t1"); err != nil || inner.calls.Load() != 2 {
		t.Fatalf("ttl 0 cached a result: %d calls", inner.calls.Load())
	}
}

func TestCachedIsBounded(t *testing.T) {
	cached := NewCached(&countingVerifier{}, time.Minute)
	for i := 0; i < maxCachedTokens+10; i++ {
		if _, err := cached.Verify(context.Background(), string(rune(i))+"-token"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(cached.entries); n > maxCachedTokens {
		t.Fatalf("cache holds %d entries", n)
	}
}
