// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package boot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/opensearchtraceaccess"
)

func runColdSpanArchive(ctx context.Context, cold *opensearchtraceaccess.ColdSpanStore, linked opensearchtraceaccess.LinkedTraceLookup, locks archivesvc.KindLockStore, days int) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		runCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
		err := locks.WithKindLock(runCtx, "cold_span", func() error {
			result, err := cold.Sweep(runCtx, time.Now().UTC().AddDate(0, 0, -days), linked)
			slog.InfoContext(runCtx, "cold Span archive sweep finished", "scanned", result.Scanned, "linked", result.Linked, "archived", result.Archived, "oversized", result.Oversized, "invalid", result.Invalid, "completed", err == nil)
			return err
		})
		cancel()
		if err != nil && !errors.Is(err, archivesvc.ErrArchiveBusy) && ctx.Err() == nil {
			slog.WarnContext(ctx, "cold Span archive sweep interrupted", "error_type", fmt.Sprintf("%T", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
