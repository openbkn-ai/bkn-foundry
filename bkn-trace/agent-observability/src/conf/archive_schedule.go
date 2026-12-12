// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package conf

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/service/archivesvc"
)

func ReadArchiveSchedule() (archivesvc.Schedule, error) {
	schedule := archivesvc.Schedule{HourUTC: 2}
	for name, enabled := range map[string]*bool{
		"BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_LOGS_ENABLED":   &schedule.LogsEnabled,
		"BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_TRACES_ENABLED": &schedule.TracesEnabled,
	} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			flag, err := strconv.ParseBool(value)
			if err != nil {
				return schedule, fmt.Errorf("%s must be a boolean", name)
			}
			*enabled = flag
		}
	}
	if value := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_HOUR_UTC")); value != "" {
		hour, err := strconv.Atoi(value)
		if err != nil || hour < 0 || hour > 23 {
			return schedule, fmt.Errorf("BKN_OBSERVABILITY_ARCHIVE_SCHEDULE_HOUR_UTC must be an integer from 0 to 23")
		}
		schedule.HourUTC = hour
	}
	return schedule, nil
}

// ColdSpanConfig separates reader rollout from enabling hot-index cleanup.
type ColdSpanConfig struct {
	ReadEnabled   bool
	RetentionDays int
}

func ReadColdSpanConfig() (ColdSpanConfig, error) {
	var cfg ColdSpanConfig
	if raw := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_COLD_SPAN_READS")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return cfg, fmt.Errorf("BKN_OBSERVABILITY_COLD_SPAN_READS must be boolean")
		}
		cfg.ReadEnabled = enabled
	}
	if raw := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_COLD_SPAN_RETENTION_DAYS")); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 0 || days > 3650 {
			return cfg, fmt.Errorf("BKN_OBSERVABILITY_COLD_SPAN_RETENTION_DAYS must be an integer from 0 to 3650")
		}
		cfg.RetentionDays = days
	}
	if cfg.RetentionDays > 0 && !cfg.ReadEnabled {
		return cfg, fmt.Errorf("cold Span retention requires cold reads enabled on every query replica")
	}
	return cfg, nil
}
