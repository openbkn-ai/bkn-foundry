// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
)

// Standard error codes of rules/DEVELOPMENT.md. The service adds none.
const (
	codeInvalidParameter = "INVALID_PARAMETER"
	codeUnauthorized     = "UNAUTHORIZED"
	codeNotFound         = "RESOURCE_NOT_FOUND"
	codeInternal         = "INTERNAL_ERROR"
)

// errorBody is the platform error response: trace_id equals the x-trace-id
// header; details name the rejected fields.
type errorBody struct {
	ErrorCode string        `json:"error_code"`
	Message   string        `json:"message"`
	TraceID   string        `json:"trace_id"`
	Details   []errorDetail `json:"details,omitempty"`
}

type errorDetail struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

func writeError(c *gin.Context, status int, code, message string, details ...errorDetail) {
	c.AbortWithStatusJSON(status, errorBody{ErrorCode: code, Message: message, TraceID: traceID(c), Details: details})
}

func invalidField(field, reason string) error {
	return &entity.ValidationError{Field: field, Reason: reason}
}

// fail writes the response for an error a use case returned. Validation
// errors are the caller's; unauthenticated means the credential; anything
// else is the service's own failure and is logged.
func fail(c *gin.Context, err error) {
	var verr *entity.ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(c, http.StatusBadRequest, codeInvalidParameter, verr.Error(),
			errorDetail{Field: verr.Field, Reason: verr.Reason})
	case errors.Is(err, entity.ErrUnauthenticated):
		writeError(c, http.StatusUnauthorized, codeUnauthorized, "The access token is missing, invalid or expired.")
	default:
		slog.ErrorContext(c.Request.Context(), "request failed",
			"trace_id", traceID(c), "request_id", requestID(c),
			"method", c.Request.Method, "route", c.FullPath(), "error", err)
		writeError(c, http.StatusInternalServerError, codeInternal, "Internal error.")
	}
}
