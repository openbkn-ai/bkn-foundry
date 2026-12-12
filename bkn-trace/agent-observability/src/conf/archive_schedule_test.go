// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package conf

import "testing"

func TestReadArchiveSchedule(t *testing.T) {
	const logs = "BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_LOGS_ENABLED"
	const traces = "BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_TRACES_ENABLED"
	const hour = "BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_HOUR_UTC"
	t.Setenv(logs, "")
	t.Setenv(traces, "")
	t.Setenv(hour, "")
	if schedule, err := ReadArchiveSchedule(); err != nil || schedule.Enabled() || schedule.HourUTC != 2 {
		t.Fatalf("unexpected default: %+v %v", schedule, err)
	}
	t.Setenv(traces, "true")
	t.Setenv(hour, "0")
	if schedule, err := ReadArchiveSchedule(); err != nil || schedule.LogsEnabled || !schedule.TracesEnabled || schedule.HourUTC != 0 {
		t.Fatalf("unexpected explicit config: %+v %v", schedule, err)
	}
	t.Setenv(hour, "24")
	if _, err := ReadArchiveSchedule(); err == nil {
		t.Fatal("out-of-range scheduling hour was accepted")
	}
	t.Setenv(hour, "2")
	t.Setenv(logs, "yes")
	if _, err := ReadArchiveSchedule(); err == nil {
		t.Fatal("invalid scheduling flag was accepted")
	}
}
