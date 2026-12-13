// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package notification holds context-loader's one bkn-notify publisher.
//
// The MCP tool surface is assembled once per locale and profile, so the
// publisher is shared rather than built with each assembly: one queue and one
// pair of senders per process, and one place to drain them at shutdown.
package notification

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
)

// Source is context-loader's name in bkn-notify, its Helm chart name. Every
// kind it publishes starts with "agent-retrieval.".
const Source = "agent-retrieval"

// urlEnv holds bkn-notify's in-cluster address; empty turns notifications off.
const urlEnv = "BKN_NOTIFY_URL"

var shared struct {
	sync.Mutex
	publisher notify.Publisher
}

// Publisher returns the process's publisher, built on first use from
// BKN_NOTIFY_URL. With the variable empty it does nothing.
func Publisher() notify.Publisher {
	shared.Lock()
	defer shared.Unlock()
	if shared.publisher == nil {
		shared.publisher = notify.NewPublisher(notify.Config{
			BaseURL: strings.TrimSpace(os.Getenv(urlEnv)),
			Source:  Source,
		})
	}
	return shared.publisher
}

// Shutdown sends what is still queued, for at most five seconds or until ctx
// ends. It is a no-op when nothing built the publisher.
func Shutdown(ctx context.Context) error {
	shared.Lock()
	publisher := shared.publisher
	shared.Unlock()
	if publisher == nil {
		return nil
	}
	return publisher.Shutdown(ctx)
}
