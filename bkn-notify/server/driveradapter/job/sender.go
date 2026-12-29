// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package job

import (
	"context"
	"log/slog"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

// Sender sends the due outbound messages every Interval. Replicas each run it;
// a send is claimed before it leaves.
type Sender struct {
	Delivering driver.Delivering
	Metrics    *metrics.Registry
	Interval   time.Duration
}

// Run sends until ctx ends.
func (s *Sender) Run(ctx context.Context) {
	known := map[entity.Channel]bool{}
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		results, err := s.Delivering.SendDue(ctx)
		for _, result := range results {
			s.Metrics.Add(metrics.OutboundSends, 1, string(result.Channel), string(result.Status))
			s.Metrics.Add(metrics.OutboundSeconds, result.Took.Seconds(), string(result.Channel))
		}
		if err == nil {
			var backlog map[entity.Channel]int
			backlog, err = s.Delivering.Backlog(ctx)
			for channel := range backlog {
				known[channel] = true
			}
			for channel := range known {
				s.Metrics.Set(metrics.OutboundPending, float64(backlog[channel]), string(channel))
			}
		}
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "sending outbound notifications failed", "error", err)
		}
	}
}
