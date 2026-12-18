// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"fmt"

	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const (
	QueryType_Standard = "standard" // Standard Query
	QueryType_Stream   = "stream"   // Stream query
)

// RawQueryRequest SQL query request
type RawQueryRequest struct {
	Query           any           `json:"query,omitempty"`
	QueryFormat     QueryFormat   `json:"query_format,omitempty"`
	Paging          PagingRequest `json:"paging,omitempty"`
	QueryTimeoutSec int           `json:"query_timeout_sec,omitempty"` // Query timeout time (in seconds), default 60, minimum 1, maximum 3600
	NeedTotal       bool          `json:"need_total,omitempty"`        // Whether to return the complete total
}

func (r RawQueryRequest) Contract() RawQueryContract {
	return RawQueryContract{
		Query:       r.Query,
		QueryFormat: r.QueryFormat,
		Paging:      r.Paging,
	}
}

func (r RawQueryRequest) IsContinuation() bool {
	return r.Contract().IsContinuation()
}

func (r RawQueryRequest) ValidateContract() error {
	if r.IsContinuation() && r.QueryTimeoutSec != 0 {
		return fmt.Errorf("query_timeout_sec is only allowed for an initial request")
	}
	return r.Contract().Validate()
}

func (r *RawQueryRequest) NormalizePaging() {
	if !r.IsContinuation() {
		r.Paging = r.Paging.Normalized()
	}
}

//go:generate mockgen -source ../interfaces/query.go -destination ../interfaces/mock/mock_query.go

// SQLExecutionRequest carries a bound SQL query and its physical sources from a trusted service.
// The caller authorizes use of any underlying sources on behalf of the requested resource.
// An initial request supplies the source metadata used to bind its query.
// A continuation carries only its paging cursor and the resource ID and version.
type SQLExecutionRequest struct {
	Query                  *sb.SelectBuilder
	Sources                []*Resource
	DraftSources           []*Resource // Authorized direct resources for draft results and error messages.
	Paging                 PagingRequest
	QueryTimeoutSec        int
	NeedTotal              bool
	ResourceDataResourceID string
	ResourceDataUpdateTime int64
	FullIndexBuild         bool // The initial build request can use CursorValidator to compare revisions.
	CursorValidator        SQLQueryCursorValidator
}

// RawQueryService runs public Raw Query requests and bound SQL from trusted callers.
type RawQueryService interface {
	// Execute parses and authorizes a public SQL or DSL request.
	Execute(ctx context.Context, req *RawQueryRequest) (*ResourceDataQueryResult, error)

	// InternalExecuteSQL reads bound SQL or continues a resource data SQL cursor.
	InternalExecuteSQL(ctx context.Context, req *SQLExecutionRequest) (*ResourceDataQueryResult, error)
}
