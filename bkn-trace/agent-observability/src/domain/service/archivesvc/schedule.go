// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

type Schedule struct {
	LogsEnabled   bool
	TracesEnabled bool
	HourUTC       int
}

func (schedule Schedule) Enabled() bool { return schedule.LogsEnabled || schedule.TracesEnabled }

var errArchiveAlreadyScheduled = errors.New("an archive run has already started today")

// RunSchedule submits ordinary archive runs. The run store and kind lock
// coordinate scheduling with other replicas and manual requests.
func (service *Service) RunSchedule(ctx context.Context, schedule Schedule) {
	if !schedule.Enabled() {
		return
	}
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	warnedCleanup := map[observabilityvo.ArchiveKind]time.Time{}
	for ctx.Err() == nil {
		service.submitScheduled(ctx, schedule, warnedCleanup)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (service *Service) submitScheduled(ctx context.Context, schedule Schedule, warnedCleanup map[observabilityvo.ArchiveKind]time.Time) {
	now := service.now().UTC()
	if now.Hour() < schedule.HourUTC {
		return
	}
	day := now.Truncate(24 * time.Hour)
	for _, entry := range []struct {
		enabled bool
		kind    observabilityvo.ArchiveKind
	}{{schedule.LogsEnabled, observabilityvo.ArchiveKindLog}, {schedule.TracesEnabled, observabilityvo.ArchiveKindTrace}} {
		if !entry.enabled || ctx.Err() != nil {
			continue
		}
		submitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := service.submitArchive(submitCtx, entry.kind, day)
		cancel()
		switch {
		case errors.Is(err, ErrCleanupRequired):
			if !warnedCleanup[entry.kind].Equal(day) {
				slog.WarnContext(ctx, "scheduled archive blocked by unfinished cleanup", "archive_kind", entry.kind)
				warnedCleanup[entry.kind] = day
			}
		case err == nil, errors.Is(err, errArchiveAlreadyScheduled), errors.Is(err, ErrNothingToArchive), errors.Is(err, ErrArchiveBusy), errors.Is(err, context.Canceled):
		default:
			slog.WarnContext(ctx, "scheduled archive submission failed", "archive_kind", entry.kind, "error_type", fmt.Sprintf("%T", err))
		}
	}
}
