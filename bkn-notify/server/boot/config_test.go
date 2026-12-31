// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package boot

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"NOTIFY_DB_HOST": "db", "NOTIFY_DB_USER": "u"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":8080" || cfg.DB.Port != 3306 || cfg.DB.Database != "openbkn" ||
		cfg.Retention != 90*24*time.Hour || cfg.TrashRetention != 30*24*time.Hour ||
		cfg.SummaryTokenCacheTTL != 30*time.Second || cfg.CleanInterval != 24*time.Hour || cfg.CleanBatch != 1000 ||
		len(cfg.MetricSources) != len(DefaultSources) {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"NOTIFY_DB_HOST": "db", "NOTIFY_DB_USER": "u", "NOTIFY_DB_TYPE": "mysql",
		"NOTIFY_SUMMARY_TOKEN_CACHE_TTL": "0s", "NOTIFY_METRIC_SOURCES": " a, ,b ",
		"NOTIFY_RETENTION_DAYS": "7",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SummaryTokenCacheTTL != 0 || strings.Join(cfg.MetricSources, ",") != "a,b" || cfg.Retention != 7*24*time.Hour {
		t.Fatalf("overrides: %+v", cfg)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	_, err := loadConfig(env(map[string]string{
		"NOTIFY_DB_TYPE": "DM8", "NOTIFY_DB_PORT": "x", "NOTIFY_CLEAN_INTERVAL": "daily", "NOTIFY_CLEAN_BATCH": "0",
	}))
	if err == nil {
		t.Fatal("bad configuration accepted")
	}
	for _, want := range []string{"NOTIFY_DB_TYPE", "NOTIFY_DB_HOST", "NOTIFY_DB_USER", "NOTIFY_DB_PORT", "NOTIFY_CLEAN_INTERVAL", "NOTIFY_CLEAN_BATCH"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

// MySQL stays accepted as the label external-database deployments put in
// depServices.rds.type; any other database is refused at start.
func TestLoadConfigDatabaseType(t *testing.T) {
	for dbType, accepted := range map[string]bool{
		"": true, "MariaDB": true, " mariadb ": true, "MARIADB": true, "MySQL": true, "mysql": true,
		"postgres": false, "DM8": false, "KDB9": false,
	} {
		_, err := loadConfig(env(map[string]string{"NOTIFY_DB_HOST": "db", "NOTIFY_DB_USER": "u", "NOTIFY_DB_TYPE": dbType}))
		if accepted && err != nil {
			t.Errorf("%q refused: %v", dbType, err)
		}
		if !accepted && (err == nil || !strings.Contains(err.Error(), "MariaDB 10.10 or later")) {
			t.Errorf("%q: %v", dbType, err)
		}
	}
}

func TestOutboundChannelsNeedTheirSettings(t *testing.T) {
	email := map[string]string{"NOTIFY_SMTP_HOST": "mail", "NOTIFY_SMTP_FROM": "no-reply@example.com"}
	studio := map[string]string{"NOTIFY_STUDIO_URL": "https://studio.example.com/"}
	for name, tc := range map[string]struct {
		settings []map[string]string
		want     int
	}{
		"nothing":            {nil, 0},
		"no Studio address":  {[]map[string]string{email}, 0},
		"email":              {[]map[string]string{email, studio}, 1},
		"Feishu half set up": {[]map[string]string{studio, {"NOTIFY_FEISHU_APP_ID": "a"}}, 0},
	} {
		values := map[string]string{"NOTIFY_DB_HOST": "db", "NOTIFY_DB_USER": "u"}
		for _, settings := range tc.settings {
			maps.Copy(values, settings)
		}
		cfg, err := loadConfig(env(values))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		channels, err := outboundChannels(cfg)
		if err != nil || len(channels) != tc.want {
			t.Errorf("%s: %d channels, %v", name, len(channels), err)
		}
	}
}
