// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package conf

import (
	"errors"
	"log/slog"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type ObservabilityConfig struct {
	CursorSigningKey               []byte
	SourceTimeout                  time.Duration
	MaxConcurrentSources           int
	AuditProducerStatusEndpoint    string
	SourceCoverageMetricsEndpoint  string
	SourceCoverageSourceID         string
	SourceCoverageDeploymentID     string
	SourceCoverageInterval         time.Duration
	ChunkedTraceArchiveWrites      bool
	ArchiveObjectStoreURL          string
	ArchiveObjectStorageID         string
	ArchiveObjectPrefix            string
	AdmissionBudgetProfile         string
	AdmissionBudgetMetricsEndpoint string
	AdmissionBudgetThresholds      AdmissionBudgetThresholdsConfig
}

type AdmissionBudgetThresholdsConfig struct {
	OpenSearchCapacity float64
	OpenSearchHeap     float64
	CollectorQueue     float64
	StoragePool        float64
}

// AdmissionCollectorMetricsEndpoint keeps the source-coverage endpoint as a
// fallback for existing installations.
func (config ObservabilityConfig) AdmissionCollectorMetricsEndpoint() (string, error) {
	endpoint := strings.TrimSpace(config.AdmissionBudgetMetricsEndpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(config.SourceCoverageMetricsEndpoint)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return endpoint, errors.New("collector metrics endpoint must be a complete HTTP(S) URL")
	}
	return endpoint, nil
}

func NewObservabilityConfig() ObservabilityConfig {
	sourceTimeout := 3 * time.Second
	if value := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_SOURCE_TIMEOUT")); value != "" {
		configured, err := time.ParseDuration(value)
		if err != nil || configured <= 0 {
			slog.Warn("invalid observability source timeout; using default", "value", value, "default", sourceTimeout)
		} else {
			sourceTimeout = configured
		}
	}
	maxConcurrentSources := 4
	if value := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_MAX_CONCURRENT_SOURCES")); value != "" {
		configured, err := strconv.Atoi(value)
		if err != nil || configured <= 0 {
			slog.Warn("invalid observability source concurrency; using default", "value", value, "default", maxConcurrentSources)
		} else {
			maxConcurrentSources = configured
		}
	}
	coverageInterval := 30 * time.Second
	if value := strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_SOURCE_COVERAGE_INTERVAL")); value != "" {
		configured, err := time.ParseDuration(value)
		if err != nil || configured <= 0 {
			slog.Warn("invalid source coverage interval; using default", "value", value, "default", coverageInterval)
		} else {
			coverageInterval = configured
		}
	}
	return ObservabilityConfig{
		CursorSigningKey:               []byte(os.Getenv("BKN_OBSERVABILITY_CURSOR_SIGNING_KEY")),
		SourceTimeout:                  sourceTimeout,
		MaxConcurrentSources:           maxConcurrentSources,
		AuditProducerStatusEndpoint:    strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_AUDIT_PRODUCER_STATUS_ENDPOINT")),
		SourceCoverageMetricsEndpoint:  strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_SOURCE_COVERAGE_METRICS_ENDPOINT")),
		SourceCoverageSourceID:         strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_SOURCE_COVERAGE_SOURCE_ID")),
		SourceCoverageDeploymentID:     strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_SOURCE_COVERAGE_DEPLOYMENT_ID")),
		SourceCoverageInterval:         coverageInterval,
		ChunkedTraceArchiveWrites:      strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_ARCHIVE_CHUNKED_WRITES")), "true"),
		ArchiveObjectStoreURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_ARCHIVE_OSS_GATEWAY_URL")), "/"),
		ArchiveObjectStorageID:         strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_ARCHIVE_STORAGE_ID")),
		ArchiveObjectPrefix:            strings.Trim(strings.TrimSpace(os.Getenv("BKN_OBSERVABILITY_ARCHIVE_PREFIX")), "/"),
		AdmissionBudgetProfile:         admissionBudgetProfile(),
		AdmissionBudgetMetricsEndpoint: strings.TrimSpace(os.Getenv("BKN_TRACE_ADMISSION_COLLECTOR_METRICS_ENDPOINT")),
		AdmissionBudgetThresholds: AdmissionBudgetThresholdsConfig{
			OpenSearchCapacity: admissionBudgetThreshold("BKN_TRACE_ADMISSION_OPENSEARCH_CAPACITY_THRESHOLD"),
			OpenSearchHeap:     admissionBudgetThreshold("BKN_TRACE_ADMISSION_OPENSEARCH_HEAP_THRESHOLD"),
			CollectorQueue:     admissionBudgetThreshold("BKN_TRACE_ADMISSION_COLLECTOR_QUEUE_THRESHOLD"),
			StoragePool:        admissionBudgetThreshold("BKN_TRACE_ADMISSION_STORAGE_POOL_THRESHOLD"),
		},
	}
}

func admissionBudgetProfile() string {
	profile := strings.TrimSpace(os.Getenv("BKN_TRACE_ADMISSION_BUDGET_PROFILE"))
	if profile == "" {
		return "default"
	}
	return profile
}

const defaultAdmissionBudgetThreshold = 0.90

func admissionBudgetThreshold(name string) float64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultAdmissionBudgetThreshold
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed <= 0 || parsed > 1 {
		slog.Warn("invalid Trace admission budget threshold; leaving source unavailable", "name", name, "value", value)
		return 0
	}
	return parsed
}
