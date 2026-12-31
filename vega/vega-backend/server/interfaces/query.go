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

// PreparedSQLQuery carries a bound initial SQL query from preparation to execution.
// Resources are the directly authorized objects. Sources are the unique physical tables.
// Foundry sets Conn during execution preparation and owns it until it closes or a cursor retains it.
type PreparedSQLQuery struct {
	Query           *sb.SelectBuilder
	Resources       []*Resource
	Sources         []*Resource
	Catalog         *Catalog
	Conn            TableConnector
	Paging          PagingRequest
	QueryTimeoutSec int
	NeedTotal       bool
	FullIndexBuild  bool
	ViewBinding     any
	Warnings        []string
}

// PreparedDSLQuery carries a bound initial OpenSearch query and its execution source.
// Resource is the directly authorized object. Source is the physical index.
type PreparedDSLQuery struct {
	Query                 map[string]any
	Resource              *Resource
	Source                *Resource
	Catalog               *Catalog
	Conn                  IndexConnector
	Paging                PagingRequest
	QueryTimeoutSec       int
	NeedTotal             bool
	Warning               string
	AggregationOutputKeys []string
	ViewBinding           any
	FixedFilter           FilterCondition // Merged into Query and cleared during preparation.
}

// RawQueryService runs public Raw Query requests and bound SQL from trusted callers.
type RawQueryService interface {
	// Execute parses and authorizes a public SQL or DSL request.
	Execute(ctx context.Context, req *RawQueryRequest) (*ResourceDataQueryResult, error)

	// InternalExecuteSQL takes ownership of the prepared connector and executes a saved SQL view's first page.
	InternalExecuteSQL(ctx context.Context, query *PreparedSQLQuery) (*ResourceDataQueryResult, error)

	// ContinueResourceSQL resumes a saved view's read session using its current resource snapshot.
	ContinueResourceSQL(ctx context.Context, resource *Resource, cursor string) (*ResourceDataQueryResult, error)

	// RunSQLDraft takes ownership of the probe connector and runs both statements on it.
	RunSQLDraft(ctx context.Context, draft *SQLViewDraft) error
}
