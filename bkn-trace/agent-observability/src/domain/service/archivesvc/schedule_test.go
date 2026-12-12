// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

func TestScheduledArchiveSharesManualRunAndDeduplicatesAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	logKind, traceKind := observabilityvo.ArchiveKindLog, observabilityvo.ArchiveKindTrace
	source := newBatchSourceFixture(t, 3, 2)
	runs := source.store.(RunStore)
	objectStore := &batchObjectFixture{s: source}
	clock := &runClock{now: time.Date(2026, 12, 12, 1, 59, 0, 0, time.UTC)}
	first := runService(source, source, objectStore, clock, Options{})
	second := runService(source, source, objectStore, clock, Options{})
	schedule := Schedule{LogsEnabled: true, HourUTC: 2}

	first.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{})
	if _, found, err := runs.LatestRun(ctx, logKind); err != nil || found {
		t.Fatalf("archive was scheduled before the configured hour: found=%v err=%v", found, err)
	}
	clock.now = clock.now.Add(time.Minute)
	var replicas sync.WaitGroup
	for _, replica := range []*Service{first, second} {
		replicas.Go(func() { replica.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{}) })
	}
	replicas.Wait()
	run, found, err := runs.ActiveRun(ctx, logKind)
	if err != nil || !found || run.Trigger != RunTriggerArchive || !run.RangeTo.Equal(time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("scheduled log archive has unexpected state: %+v %v", run, err)
	}
	if _, found, err := runs.LatestRun(ctx, traceKind); err != nil || found {
		t.Fatalf("disabled Trace archive was scheduled: found=%v err=%v", found, err)
	}
	second.processDue(ctx, logKind)
	if result := runState(t, first, run.ID); result.Status != RunCompleted || result.ProcessedCount != 3 || source.purges != 2 {
		t.Fatalf("scheduled run did not use normal verified archival: %+v", result)
	}

	// Leave newly eligible data in the source to expose duplicate scheduling.
	source.rows = append(source.rows, Candidate{ID: "late"})
	first.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{})
	if latest, found, err := runs.LatestRun(ctx, logKind); err != nil || !found || latest.ID != run.ID {
		t.Fatal("the second replica submitted another run for the same UTC day")
	}
	clock.now = clock.now.Add(24 * time.Hour)
	manual := mustSubmit(t, first, logKind)
	second.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{})
	if latest, found, err := runs.LatestRun(ctx, logKind); err != nil || !found || latest.ID != manual.ID {
		t.Fatal("the schedule did not share the existing manual run")
	}
}

func TestScheduledArchiveSkipsEmptySourceAndSchedulesNextDay(t *testing.T) {
	ctx := context.Background()
	kind := observabilityvo.ArchiveKindTrace
	source := newBatchSourceFixture(t, 0, 2)
	runs := source.store.(RunStore)
	clock := &runClock{now: time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC)}
	service := runService(source, source, &batchObjectFixture{s: source}, clock, Options{})
	schedule := Schedule{TracesEnabled: true}
	service.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{})
	if _, found, err := runs.LatestRun(ctx, kind); err != nil || found {
		t.Fatalf("empty source created an archive run: found=%v err=%v", found, err)
	}
	manualTime := clock.now
	source.rows = append(source.rows, Candidate{ID: "existing", Payload: []byte(`{}`)})
	previous := mustSubmit(t, service, kind)
	service.processDue(ctx, kind)
	if result := runState(t, service, previous.ID); result.Status != RunCompleted {
		t.Fatalf("previous run failed: %+v", result)
	}
	source.rows = append(source.rows, Candidate{ID: "newly-eligible"})
	clock.now = manualTime.Add(time.Hour)
	service.submitScheduled(ctx, schedule, map[observabilityvo.ArchiveKind]time.Time{})
	next, found, err := runs.ActiveRun(ctx, kind)
	if err != nil || !found || next.ID == previous.ID || !next.RangeTo.Equal(previous.RangeTo.AddDate(0, 0, 1)) {
		t.Fatalf("next day was not scheduled with its own cutoff: %+v %v", next, err)
	}
}

func TestScheduledArchiveReportsUnfinishedCleanupOncePerDay(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := context.Background()
	kind := observabilityvo.ArchiveKindLog
	source := newBatchSourceFixture(t, 1, 1)
	clock := &runClock{now: time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)}
	if err := source.store.Create(Job{ID: "pending", Kind: kind, Status: observabilityvo.ArchiveStatusCleanupIncomplete, CreatedAt: clock.now}); err != nil {
		t.Fatal(err)
	}
	service := runService(source, source, &batchObjectFixture{s: source}, clock, Options{})
	schedule := Schedule{LogsEnabled: true}
	warned := map[observabilityvo.ArchiveKind]time.Time{}
	service.submitScheduled(ctx, schedule, warned)
	service.submitScheduled(ctx, schedule, warned)
	clock.now = clock.now.AddDate(0, 0, 1)
	service.submitScheduled(ctx, schedule, warned)
	if count := strings.Count(logs.String(), "scheduled archive blocked by unfinished cleanup"); count != 2 {
		t.Fatalf("expected one warning per UTC day, got %d: %s", count, logs.String())
	}
}
