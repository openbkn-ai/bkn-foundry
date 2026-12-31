// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package boot

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/feishu"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/mariadb"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/smtp"
)

// DefaultSources are the publishers of the first release. Metrics keep these
// as source labels and count any other source as "other".
var DefaultSources = []string{
	"vega-backend", "bkn-safe", "agent-retrieval", "bkn-project",
	"eval-runtime", "bkn-agent", "bkn-governance", "workshop",
}

// Config is the runtime configuration, read from NOTIFY_* environment
// variables.
type Config struct {
	HTTPAddr      string
	DB            mariadb.Config
	HydraAdminURL string
	BknSafeURL    string
	// IntrospectTimeout bounds one credential check.
	IntrospectTimeout time.Duration
	// SummaryTokenCacheTTL is how long a verified credential is trusted on
	// the summary route; 0 turns the cache off.
	SummaryTokenCacheTTL time.Duration
	Retention            time.Duration
	TrashRetention       time.Duration
	CleanInterval        time.Duration
	CleanBatch           int
	MetricSources        []string
	LogLevel             string
	// StudioURL is the public address of Studio, which links in outbound
	// messages start with. Without it, or without a channel's own settings,
	// that channel is not available.
	StudioURL string
	// DefaultLocale is the language of outbound messages for a user with none
	// stored.
	DefaultLocale   string
	SMTP            smtp.Config
	FeishuAppID     string
	FeishuAppSecret string
	FeishuBaseURL   string
}

// LoadConfig reads the configuration from the environment.
func LoadConfig() (Config, error) { return loadConfig(os.Getenv) }

func loadConfig(getenv func(string) string) (Config, error) {
	r := reader{getenv: getenv}
	cfg := Config{
		HTTPAddr: r.str("NOTIFY_HTTP_ADDR", ":8080"),
		DB: mariadb.Config{
			Host:         r.str("NOTIFY_DB_HOST", ""),
			Port:         r.integer("NOTIFY_DB_PORT", 3306),
			User:         r.str("NOTIFY_DB_USER", ""),
			Password:     getenv("NOTIFY_DB_PASSWORD"),
			Database:     r.str("NOTIFY_DB_NAME", "openbkn"),
			MaxOpenConns: r.integer("NOTIFY_DB_MAX_OPEN_CONNS", 20),
		},
		HydraAdminURL:        r.str("NOTIFY_HYDRA_ADMIN_URL", "http://bkn-safe-hydra-admin:4445"),
		BknSafeURL:           r.str("NOTIFY_BKN_SAFE_URL", "http://bkn-safe:3000"),
		IntrospectTimeout:    r.duration("NOTIFY_INTROSPECT_TIMEOUT", 5*time.Second),
		SummaryTokenCacheTTL: r.duration("NOTIFY_SUMMARY_TOKEN_CACHE_TTL", 30*time.Second),
		Retention:            time.Duration(r.integer("NOTIFY_RETENTION_DAYS", 90)) * 24 * time.Hour,
		TrashRetention:       time.Duration(r.integer("NOTIFY_TRASH_RETENTION_DAYS", 30)) * 24 * time.Hour,
		CleanInterval:        r.duration("NOTIFY_CLEAN_INTERVAL", 24*time.Hour),
		CleanBatch:           r.integer("NOTIFY_CLEAN_BATCH", 1000),
		MetricSources:        r.list("NOTIFY_METRIC_SOURCES", DefaultSources),
		LogLevel:             r.str("NOTIFY_LOG_LEVEL", "info"),
		StudioURL:            strings.TrimRight(r.str("NOTIFY_STUDIO_URL", ""), "/"),
		DefaultLocale:        r.str("NOTIFY_DEFAULT_LOCALE", "zh-CN"),
		SMTP: smtp.Config{
			Host:     r.str("NOTIFY_SMTP_HOST", ""),
			Port:     r.integer("NOTIFY_SMTP_PORT", 587),
			User:     r.str("NOTIFY_SMTP_USER", ""),
			Password: getenv("NOTIFY_SMTP_PASSWORD"),
			From:     r.str("NOTIFY_SMTP_FROM", ""),
		},
		FeishuAppID:     r.str("NOTIFY_FEISHU_APP_ID", ""),
		FeishuAppSecret: r.str("NOTIFY_FEISHU_APP_SECRET", ""),
		FeishuBaseURL:   r.str("NOTIFY_FEISHU_BASE_URL", feishu.DefaultBaseURL),
	}
	if u, err := url.Parse(cfg.StudioURL); cfg.StudioURL != "" &&
		(err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
		r.errs = append(r.errs, fmt.Errorf("NOTIFY_STUDIO_URL %q: an http or https address is needed", cfg.StudioURL))
	}
	// The store needs MariaDB 10.10 or later: the search lowers text by a
	// uca1400 collation, as the platform's bkn-agent migrations already
	// require. NOTIFY_DB_TYPE comes from the platform's depServices.rds.type,
	// which deployments on an external database may set to MySQL, often with a
	// MariaDB behind it; so MySQL is accepted as a label for compatibility, not
	// as support for a MySQL server. The version is not checked here.
	if dbType := strings.TrimSpace(getenv("NOTIFY_DB_TYPE")); dbType != "" &&
		!strings.EqualFold(dbType, "MariaDB") && !strings.EqualFold(dbType, "MySQL") {
		r.errs = append(r.errs, fmt.Errorf("NOTIFY_DB_TYPE %q: bkn-notify needs MariaDB 10.10 or later "+
			"(MariaDB or MySQL, the latter a compatibility label only, not MySQL server support)", dbType))
	}
	if cfg.DB.Host == "" {
		r.errs = append(r.errs, errors.New("NOTIFY_DB_HOST is required"))
	}
	if cfg.DB.User == "" {
		r.errs = append(r.errs, errors.New("NOTIFY_DB_USER is required"))
	}
	for name, positive := range map[string]bool{
		"NOTIFY_RETENTION_DAYS":       cfg.Retention > 0,
		"NOTIFY_TRASH_RETENTION_DAYS": cfg.TrashRetention > 0,
		"NOTIFY_CLEAN_INTERVAL":       cfg.CleanInterval > 0,
		"NOTIFY_CLEAN_BATCH":          cfg.CleanBatch > 0,
		"NOTIFY_INTROSPECT_TIMEOUT":   cfg.IntrospectTimeout > 0,
	} {
		if !positive {
			r.errs = append(r.errs, fmt.Errorf("%s must be positive", name))
		}
	}
	return cfg, errors.Join(r.errs...)
}

type reader struct {
	getenv func(string) string
	errs   []error
}

func (r *reader) str(name, fallback string) string {
	if v := strings.TrimSpace(r.getenv(name)); v != "" {
		return v
	}
	return fallback
}

func (r *reader) integer(name string, fallback int) int {
	v := strings.TrimSpace(r.getenv(name))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not an integer", name, v))
		return fallback
	}
	return n
}

func (r *reader) duration(name string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(r.getenv(name))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not a duration", name, v))
		return fallback
	}
	return d
}

func (r *reader) list(name string, fallback []string) []string {
	v := strings.TrimSpace(r.getenv(name))
	if v == "" {
		return fallback
	}
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
