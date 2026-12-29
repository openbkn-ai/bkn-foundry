// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package api serves the HTTP interface: the user API under /api/notify/v1,
// which Ingress exposes, and the internal API under /api/notify/in/v1, which
// only workloads in the cluster reach.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/driveradapter/metrics"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

const (
	// UserPrefix is the user API; Ingress routes only this prefix.
	UserPrefix = "/api/notify/v1"
	// InternalPrefix is the internal API; it must never be routed by Ingress.
	InternalPrefix = "/api/notify/in/v1"

	maxUserBody     = 16 << 10
	maxInternalBody = 64 << 10
	readyTimeout    = 2 * time.Second
)

// Options are what the router serves.
type Options struct {
	Inbox      driver.Inbox
	Publishing driver.Publishing
	Metrics    *metrics.Registry
	// Ready reports whether the service can serve, for the readiness probe.
	Ready func(context.Context) error
}

// New returns the HTTP handler.
func New(opts Options) http.Handler {
	r := gin.New()
	r.HandleMethodNotAllowed = false
	r.Use(identifiers(), recovery())

	r.GET("/health/alive", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	r.GET("/health/ready", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), readyTimeout)
		defer cancel()
		if opts.Ready != nil {
			if err := opts.Ready(ctx); err != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/metrics", gin.WrapH(opts.Metrics))

	user := userHandlers{inbox: opts.Inbox}
	me := r.Group(UserPrefix+"/me/notifications", limitBody(maxUserBody))
	me.GET("/summary", authenticate(opts.Inbox, true), user.summary)
	authed := me.Group("", authenticate(opts.Inbox, false))
	authed.GET("", user.list)
	authed.POST("/seen", user.seen)
	authed.POST("/read", user.read)
	authed.POST("/unread", user.byIDs(user.unread))
	authed.POST("/delete", user.byIDs(user.remove))
	authed.POST("/restore", user.byIDs(user.restore))
	authed.POST("/purge", user.purge)

	channels := r.Group(UserPrefix+"/settings/channels", limitBody(maxUserBody), authenticate(opts.Inbox, false))
	channels.GET("", user.channelSettings)
	channels.PUT("", user.setChannelMode)

	internal := internalHandlers{publishing: opts.Publishing, metrics: opts.Metrics}
	in := r.Group(InternalPrefix+"/notifications", limitBody(maxInternalBody))
	in.POST("", internal.publish)
	in.POST("/close", internal.close)

	r.NoRoute(func(c *gin.Context) {
		writeError(c, http.StatusNotFound, codeNotFound, "No such route.")
	})
	return r
}

func limitBody(n int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, n)
		c.Next()
	}
}

// decodeJSON reads one JSON object. Unknown fields are ignored, so that a
// newer publish client still works against this server.
func decodeJSON(c *gin.Context, v any) error {
	decoder := json.NewDecoder(c.Request.Body)
	if err := decoder.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return invalidField("body", entity.ReasonTooLong)
		}
		if errors.Is(err, io.EOF) {
			return invalidField("body", entity.ReasonRequired)
		}
		// Name the top-level field, as validation does: "ids", not "ids.0".
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			return invalidField(strings.SplitN(typeErr.Field, ".", 2)[0], entity.ReasonMalformed)
		}
		return invalidField("body", entity.ReasonMalformed)
	}
	if decoder.More() {
		return invalidField("body", entity.ReasonMalformed)
	}
	return nil
}
