// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package job runs the periodic cleanup of expired notifications.
package job

import (
	"context"
	"log/slog"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

// Cleaner runs the cleanup once shortly after start and then every Interval.
// Replicas each run it; running it twice only deletes nothing the second time.
type Cleaner struct {
	Cleaning driver.Cleaning
	Metrics  *metrics.Registry
	Interval time.Duration
	// FirstDelay is the wait before the first run, so that a starting
	// replica does not add load while it becomes ready.
	FirstDelay time.Duration
}

// Run cleans until ctx ends.
func (c *Cleaner) Run(ctx context.Context) {
	timer := time.NewTimer(c.FirstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		c.runOnce(ctx)
		timer.Reset(c.Interval)
	}
}

func (c *Cleaner) runOnce(ctx context.Context) {
	start := time.Now()
	result, err := c.Cleaning.CleanExpired(ctx)
	c.Metrics.Add(metrics.CleanedRows, float64(result.Notifications), "notification")
	c.Metrics.Add(metrics.CleanedRows, float64(result.Keys), "key")
	c.Metrics.Add(metrics.CleanedRows, float64(result.MergeLocks), "merge_lock")
	c.Metrics.Add(metrics.CleanedRows, float64(result.Deliveries), "outbound")
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		c.Metrics.Add(metrics.CleanRuns, 1, "error")
		slog.ErrorContext(ctx, "cleanup of expired notifications failed",
			"notifications", result.Notifications, "keys", result.Keys, "merge_locks", result.MergeLocks, "error", err)
		return
	}
	c.Metrics.Add(metrics.CleanRuns, 1, "ok")
	slog.InfoContext(ctx, "cleaned expired notifications",
		"notifications", result.Notifications, "keys", result.Keys, "merge_locks", result.MergeLocks, "duration", time.Since(start).String())
}
