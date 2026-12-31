// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package boot wires the adapters to the use cases. It is the only package
// that knows both sides; a single-process build (mini) calls Boot and Run as
// the service's own main does.
package boot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/feishu"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/mariadb"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/safe"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/smtp"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/token"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/api"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/job"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

const (
	firstCleanDelay = time.Minute
	sendInterval    = 5 * time.Second
	shutdownTimeout = 10 * time.Second
)

// Options adjust Boot. The zero value reads the configuration from the
// environment.
type Options struct {
	Config *Config
}

// App is a booted service, ready to Run.
type App struct {
	cfg     Config
	db      *sql.DB
	server  *http.Server
	cleaner *job.Cleaner
	sender  *job.Sender // nil when no channel is configured
	cancel  context.CancelFunc
}

// Boot loads the configuration, connects to the database and builds the
// handler. It does not listen yet.
func Boot(opts Options) (*App, error) {
	var cfg Config
	if opts.Config != nil {
		cfg = *opts.Config
	} else {
		loaded, err := LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("configuration: %w", err)
		}
		cfg = loaded
	}
	db, err := mariadb.Open(context.Background(), cfg.DB)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	store := mariadb.New(db)
	verifier := token.New(cfg.HydraAdminURL, cfg.BknSafeURL, cfg.IntrospectTimeout)
	svc := &service.Service{
		Store:          store,
		Verifier:       verifier,
		CachedVerifier: token.NewCached(verifier, cfg.SummaryTokenCacheTTL),
		Retention:      cfg.Retention,
		TrashRetention: cfg.TrashRetention,
		CleanBatch:     cfg.CleanBatch,
	}
	channels, err := outboundChannels(cfg)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configuration: %w", err)
	}
	svc.Channels, svc.StudioURL = channels, cfg.StudioURL
	svc.DefaultLocale = cfg.DefaultLocale
	svc.Directory = safe.New(cfg.BknSafeURL, cfg.IntrospectTimeout)
	registry := metrics.New(cfg.MetricSources)
	gin.SetMode(gin.ReleaseMode)
	handler := api.New(api.Options{Inbox: svc, Publishing: svc, Metrics: registry, Ready: store.Ping})
	var sender *job.Sender
	if len(channels) > 0 {
		sender = &job.Sender{Delivering: svc, Metrics: registry, Interval: sendInterval}
	}
	return &App{
		sender: sender,
		cfg:    cfg,
		db:     db,
		server: &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       2 * time.Minute,
		},
		cleaner: &job.Cleaner{Cleaning: svc, Metrics: registry, Interval: cfg.CleanInterval, FirstDelay: firstCleanDelay},
	}, nil
}

// outboundChannels are the channels the configuration completes.
func outboundChannels(cfg Config) ([]driven.Channel, error) {
	var channels []driven.Channel
	if cfg.StudioURL == "" {
		return channels, nil
	}
	if cfg.SMTP.Host != "" && cfg.SMTP.From != "" {
		email, err := smtp.New(cfg.SMTP)
		if err != nil {
			return nil, fmt.Errorf("NOTIFY_SMTP_FROM: %w", err)
		}
		channels = append(channels, email)
	}
	if cfg.FeishuAppID != "" && cfg.FeishuAppSecret != "" {
		channels = append(channels, feishu.New(cfg.FeishuBaseURL, cfg.FeishuAppID, cfg.FeishuAppSecret))
	}
	return channels, nil
}

// Addr is the configured listen address.
func (a *App) Addr() string { return a.cfg.HTTPAddr }

// Run serves and cleans until Shutdown, or until the listener fails.
func (a *App) Run() error {
	listener, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	go a.cleaner.Run(ctx)
	if a.sender != nil {
		go a.sender.Run(ctx)
	}
	slog.Info("bkn-notify listening", "addr", listener.Addr().String())
	err = a.server.Serve(listener)
	cancel()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting requests, waits for those in flight, stops the
// cleanup and closes the database.
func (a *App) Shutdown(ctx context.Context) error {
	if a.cancel != nil {
		a.cancel()
	}
	ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	err := a.server.Shutdown(ctx)
	return errors.Join(err, a.db.Close())
}
