// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package notification

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
)

func reset(t *testing.T) {
	t.Helper()
	shared.Lock()
	shared.publisher = nil
	shared.Unlock()
	t.Cleanup(func() {
		shared.Lock()
		shared.publisher = nil
		shared.Unlock()
	})
}

func TestShutdownWithoutAPublisherIsANoOp(t *testing.T) {
	reset(t)
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyURLPublishesNothing(t *testing.T) {
	reset(t)
	t.Setenv(urlEnv, " ")

	publisher := Publisher()
	if publisher != Publisher() {
		t.Fatal("Publisher built a second publisher")
	}
	// The no-op publisher accepts anything without checking it.
	if err := publisher.Publish(context.Background(), notify.Notification{}); err != nil {
		t.Fatal(err)
	}
}

func TestPublisherSendsAsAgentRetrievalAndDrainsOnShutdown(t *testing.T) {
	reset(t)
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"created":1,"duplicates":0}`))
	}))
	defer server.Close()
	t.Setenv(urlEnv, server.URL)

	err := Publisher().Publish(context.Background(), notify.Notification{
		Kind:          Source + ".object_type.access_denied",
		DedupKey:      "perm:test:2026-12-14",
		Recipients:    []string{"u-1"},
		FallbackTitle: "title",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || bodies[0]["source"] != "agent-retrieval" || bodies[0]["kind"] != "agent-retrieval.object_type.access_denied" {
		t.Fatalf("bkn-notify received %+v", bodies)
	}
}
