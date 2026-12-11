// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package api

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driver"
)

const (
	traceHeader   = "x-trace-id"
	requestHeader = "x-request-id"
	callerKey     = "bkn-notify.caller"
	maxRequestID  = 128
)

// identifiers sets x-trace-id and x-request-id on every response, success or
// failure. The trace id comes from the request's x-trace-id or W3C
// traceparent header when it carries a valid one, so the response joins the
// caller's trace; otherwise it is new. The request id is the caller's when
// given, otherwise new.
func identifiers() gin.HandlerFunc {
	return func(c *gin.Context) {
		trace := validTraceID(c.GetHeader(traceHeader))
		if trace == "" {
			if parts := strings.Split(strings.TrimSpace(c.GetHeader("traceparent")), "-"); len(parts) == 4 {
				trace = validTraceID(parts[1])
			}
		}
		if trace == "" {
			trace = randomHex(16)
		}
		request := c.GetHeader(requestHeader)
		if !validRequestID(request) {
			request = "req_" + randomHex(12)
		}
		c.Header(traceHeader, trace)
		c.Header(requestHeader, request)
		c.Next()
	}
}

func traceID(c *gin.Context) string   { return c.Writer.Header().Get(traceHeader) }
func requestID(c *gin.Context) string { return c.Writer.Header().Get(requestHeader) }

func validTraceID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 32 || value == strings.Repeat("0", 32) {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	return value
}

func validRequestID(value string) bool {
	if value == "" || len(value) > maxRequestID {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// recovery turns a panic into a logged 500 with the platform error body.
func recovery() gin.HandlerFunc {
	return gin.CustomRecovery(func(c *gin.Context, recovered any) {
		slog.ErrorContext(c.Request.Context(), "request panicked",
			"trace_id", traceID(c), "request_id", requestID(c),
			"method", c.Request.Method, "route", c.FullPath(), "panic", recovered)
		writeError(c, http.StatusInternalServerError, codeInternal, "Internal error.")
	})
}

// authenticate resolves the bearer credential to the caller. The summary,
// which the bell polls, may use the short-lived verification cache.
func authenticate(inbox driver.Inbox, cached bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok {
			token = ""
		}
		caller, err := inbox.Identify(c.Request.Context(), strings.TrimSpace(token), cached)
		if err != nil {
			fail(c, err)
			return
		}
		c.Set(callerKey, caller)
		c.Next()
	}
}

func callerOf(c *gin.Context) entity.Caller {
	caller, _ := c.Get(callerKey)
	return caller.(entity.Caller)
}
