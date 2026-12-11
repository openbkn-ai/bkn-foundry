// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package job

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
)

type cleaning struct {
	runs atomic.Int32
	err  error
}

func (c *cleaning) CleanExpired(context.Context) (entity.CleanResult, error) {
	c.runs.Add(1)
	return entity.CleanResult{Notifications: 3, Keys: 1}, c.err
}

func TestCleanerRunsAndCounts(t *testing.T) {
	work := &cleaning{}
	registry := metrics.New(nil)
	cleaner := &Cleaner{Cleaning: work, Metrics: registry, Interval: 10 * time.Millisecond, FirstDelay: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { cleaner.Run(ctx); close(done) }()
	deadline := time.After(2 * time.Second)
	for work.runs.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("the cleaner did not run twice")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done
	runs := float64(work.runs.Load())
	if registry.Value(metrics.CleanRuns, "ok") != runs || registry.Value(metrics.CleanedRows, "notification") != 3*runs {
		t.Fatalf("metrics after %v runs: ok %v, rows %v", runs, registry.Value(metrics.CleanRuns, "ok"), registry.Value(metrics.CleanedRows, "notification"))
	}
}

func TestCleanerCountsFailures(t *testing.T) {
	registry := metrics.New(nil)
	cleaner := &Cleaner{Cleaning: &cleaning{err: errors.New("db down")}, Metrics: registry}
	cleaner.runOnce(context.Background())
	if registry.Value(metrics.CleanRuns, "error") != 1 || registry.Value(metrics.CleanedRows, "notification") != 3 {
		t.Fatal("a failed run was not counted, or its partial progress was lost")
	}
}
