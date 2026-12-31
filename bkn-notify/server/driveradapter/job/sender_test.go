// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package job

import (
	"context"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
)

// delivering sends one message in the first run, and ends the sender in the second.
type delivering struct {
	runs int
	stop context.CancelFunc
}

func (d *delivering) SendDue(context.Context) ([]entity.DeliveryResult, error) {
	d.runs++
	if d.runs > 1 {
		return nil, nil
	}
	return []entity.DeliveryResult{{Channel: entity.ChannelEmail, Status: entity.DeliverySent, Took: 90 * time.Second}}, nil
}

func (d *delivering) Backlog(context.Context) (map[entity.Channel]int, error) {
	if d.runs > 1 {
		d.stop()
		return map[entity.Channel]int{}, nil
	}
	return map[entity.Channel]int{entity.ChannelEmail: 4}, nil
}

func TestSenderCountsTheTimeAndTheBacklog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	work := &delivering{stop: cancel}
	registry := metrics.New(nil)
	(&Sender{Delivering: work, Metrics: registry, Interval: time.Millisecond}).Run(ctx)
	if got := registry.Value(metrics.OutboundSeconds, "email"); got != 90 {
		t.Fatalf("delivery seconds %v", got)
	}
	// A channel with nothing left goes back to 0 instead of keeping its last value.
	if got := registry.Value(metrics.OutboundPending, "email"); work.runs != 2 || got != 0 {
		t.Fatalf("pending %v after %d runs", got, work.runs)
	}
}
