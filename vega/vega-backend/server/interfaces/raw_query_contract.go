// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"fmt"
	"strings"

	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const (
	QueryFormatSQL QueryFormat = "sql"
	QueryFormatDSL QueryFormat = "dsl"

	PagingModeSingle PagingMode = "single"
	PagingModeCursor PagingMode = "cursor"

	DefaultPageLimit          = 20
	MinPageLimit              = 1
	MaxPageLimit              = 10000
	DefaultCursorKeepAliveSec = 1800
	MinCursorKeepAliveSec     = 60
	MaxCursorKeepAliveSec     = 3600
)

// QueryFormat describes the representation used for the client query.
type QueryFormat string

// PagingMode describes whether a request is one-shot or cursor-paged.
type PagingMode string

// PagingRequest is used for either a first cursor request or a continuation.
// A continuation has only Cursor set; all other fields are forbidden.
type PagingRequest struct {
	Mode         PagingMode `json:"mode,omitempty"`
	Offset       int        `json:"offset,omitempty"`
	Limit        int        `json:"limit,omitempty"`
	KeepAliveSec int        `json:"keep_alive_sec,omitempty"`
	Cursor       string     `json:"cursor,omitempty"`
}

// PagingResponse exposes only opaque cursor state to the client.
type PagingResponse struct {
	NextCursor *string `json:"next_cursor"`
	// ExpiresAtSec is a Unix timestamp in seconds. It is nil when there is no
	// valid cursor to continue, such as on the final page.
	ExpiresAtSec *int64 `json:"expires_at_sec"`
}

// RawQueryContract defines the SQL and DSL request shapes and paging rules.
type RawQueryContract struct {
	Query       any           `json:"query,omitempty"`
	QueryFormat QueryFormat   `json:"query_format,omitempty"`
	Paging      PagingRequest `json:"paging,omitempty"`
}

// IsContinuation reports whether the request contains a cursor continuation.
func (r RawQueryContract) IsContinuation() bool {
	return r.Paging.Cursor != ""
}

// Validate checks the mutually exclusive first-page and continuation forms.
func (r RawQueryContract) Validate() error {
	if r.IsContinuation() {
		if r.Query != nil || r.QueryFormat != "" || r.Paging.Mode != "" || r.Paging.Offset != 0 || r.Paging.Limit != 0 || r.Paging.KeepAliveSec != 0 {
			return fmt.Errorf("cursor continuation must contain only paging.cursor")
		}
		return nil
	}

	if r.Query == nil {
		return fmt.Errorf("query is required for an initial request")
	}
	if r.QueryFormat != QueryFormatSQL && r.QueryFormat != QueryFormatDSL {
		return fmt.Errorf("query_format must be either %q or %q", QueryFormatSQL, QueryFormatDSL)
	}
	if err := r.validateQueryShape(); err != nil {
		return err
	}

	if err := r.Paging.ValidateInitial(); err != nil {
		return err
	}
	if r.QueryFormat == QueryFormatDSL && r.Paging.Mode == PagingModeCursor {
		query := r.Query.(map[string]any)
		sort, ok := query["sort"].([]any)
		if !ok || len(sort) == 0 {
			return fmt.Errorf("sort is required for DSL cursor paging")
		}
	}
	if r.QueryFormat == QueryFormatDSL {
		query := r.Query.(map[string]any)
		_, hasAggs := query["aggs"]
		_, hasAggregations := query["aggregations"]
		if !hasAggs && !hasAggregations && r.Paging.Offset > MaxPageLimit-r.Paging.EffectiveLimit() {
			return fmt.Errorf("paging.offset + paging.limit must not exceed %d for OpenSearch queries", MaxPageLimit)
		}
	}

	return nil
}

// ValidateInitial checks the paging parameters for a first-page query.
func (p PagingRequest) ValidateInitial() error {
	if p.Cursor != "" {
		return fmt.Errorf("paging.cursor is only allowed on continuation")
	}
	switch p.Mode {
	case "", PagingModeSingle:
		// Single paging owns no cursor session. KeepAliveSec is therefore
		// intentionally ignored for forward-compatible clients.
	case PagingModeCursor:
		if p.Limit == 0 {
			return fmt.Errorf("paging.limit is required for cursor paging")
		}
		if p.KeepAliveSec != 0 && (p.KeepAliveSec < MinCursorKeepAliveSec || p.KeepAliveSec > MaxCursorKeepAliveSec) {
			return fmt.Errorf("paging.keep_alive_sec must be between %d and %d when provided", MinCursorKeepAliveSec, MaxCursorKeepAliveSec)
		}
	default:
		return fmt.Errorf("paging.mode must be either %q or %q", PagingModeSingle, PagingModeCursor)
	}
	if p.Offset < 0 {
		return fmt.Errorf("paging.offset must not be negative")
	}
	if p.Limit < 0 || p.Limit > MaxPageLimit {
		return fmt.Errorf("paging.limit must be between %d and %d when provided", MinPageLimit, MaxPageLimit)
	}
	if p.Mode == PagingModeCursor && p.Limit < MinPageLimit {
		return fmt.Errorf("paging.limit must be between %d and %d for cursor paging", MinPageLimit, MaxPageLimit)
	}
	return nil
}

func (p PagingRequest) EffectiveLimit() int {
	if p.Limit == 0 {
		return DefaultPageLimit
	}
	return p.Limit
}

func (p PagingRequest) Normalized() PagingRequest {
	if p.Mode == "" {
		p.Mode = PagingModeSingle
	}
	p.Limit = p.EffectiveLimit()
	return p
}

func (r RawQueryContract) validateQueryShape() error {
	switch r.QueryFormat {
	case QueryFormatSQL:
		// In-process callers may supply a builder. HTTP decoding produces a SQL string.
		if builder, ok := r.Query.(*sb.SelectBuilder); ok && builder != nil {
			return nil
		}
		query, ok := r.Query.(string)
		if !ok || strings.TrimSpace(query) == "" {
			return fmt.Errorf("query must be a non-empty SQL string")
		}
	case QueryFormatDSL:
		if _, ok := r.Query.(map[string]any); !ok {
			return fmt.Errorf("query must be a JSON object for DSL input")
		}
	}
	return nil
}
