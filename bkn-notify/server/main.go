// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Command bkn-notify serves in-app notifications. Configuration comes from
// NOTIFY_* environment variables; see boot.Config.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/boot"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level(os.Getenv("NOTIFY_LOG_LEVEL"))})))

	app, err := boot.Boot(boot.Options{})
	if err != nil {
		fatal("boot", err)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	stopped := make(chan struct{})
	go func() {
		<-stop
		slog.Info("shutting down")
		if err := app.Shutdown(context.Background()); err != nil {
			slog.Error("shutdown", "error", err)
		}
		close(stopped)
	}()
	if err := app.Run(); err != nil {
		fatal("serve", err)
	}
	<-stopped
}

func level(name string) slog.Level {
	switch strings.ToLower(name) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func fatal(msg string, err error) {
	slog.Error(msg, "error", err)
	os.Exit(1)
}
