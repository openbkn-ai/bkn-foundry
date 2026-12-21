// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"encoding/json"
)

const (
	// CYPHER_DEFAULT_LIMIT caps a query that did not write its own LIMIT.
	CYPHER_DEFAULT_LIMIT = 1000
	// CYPHER_MAX_LIMIT is the largest LIMIT a query may ask for. It matches
	// the page ceiling of vega-backend's raw query interface, which would
	// otherwise cut the result down without saying so.
	CYPHER_MAX_LIMIT = 10000
	// CYPHER_DEFAULT_TIMEOUT_SEC bounds one statement at the connector when
	// the service is not configured otherwise; see
	// common.ServerSetting.CypherQueryTimeoutSec.
	CYPHER_DEFAULT_TIMEOUT_SEC = 55
	// CYPHER_MAX_TIMEOUT_SEC is the most vega-backend accepts for one
	// statement; a configured timeout past it is held to it.
	CYPHER_MAX_TIMEOUT_SEC = 3600
	// CYPHER_MAX_PATH_LENGTH bounds how many relationships one pattern may
	// hold. Each is a join, and the row limit bounds what comes back rather
	// than what it costs to produce, so the number of joins is bounded here.
	CYPHER_MAX_PATH_LENGTH = 8
	// CYPHER_MAX_PATTERN_NODES bounds how many nodes one query's patterns may
	// hold. Relationships are not the only cost: a node that no relationship
	// reaches is a table of its own, joined to the rest with nothing to
	// constrain it, so bounding relationships alone leaves the number of
	// tables open. Nine is what a path of CYPHER_MAX_PATH_LENGTH
	// relationships needs.
	CYPHER_MAX_PATTERN_NODES = CYPHER_MAX_PATH_LENGTH + 1
)

// CypherQuery is one read-only query against a knowledge network.
type CypherQuery struct {
	KNID   string
	Branch string
	// RunningVersion marks Branch as the running version of a versioned network, whose content
	// main mirrors, so a refused statement may fall back to the proxy as on main.
	RunningVersion bool
	Query          string
	// Parameters supply the values the query refers to as $name. They are
	// values only: a parameter can change which rows come back, never which
	// resource or column is read.
	Parameters map[string]any
	// ObjectProperties names, per node variable, the properties a returned
	// node carries besides its identity. Each one is authorized like any
	// property the query names.
	ObjectProperties map[string][]string
	// Explain asks for the query's plan instead of its rows. The query is
	// read, authorized and compiled exactly as it would be to run, so it is
	// refused in exactly the same cases, but nothing is read from the data.
	Explain bool
	// TimeoutSec asks for a shorter statement timeout than the service's
	// configured one; zero means the configured one. More than that is
	// refused.
	TimeoutSec int
}

// CypherQueryResult carries the rows a query produced. The generated SQL is
// deliberately absent: it names physical tables and columns, which the caller
// is not entitled to just because they may read the data.
type CypherQueryResult struct {
	Columns []RawQueryColumn `json:"columns"`
	Entries []map[string]any `json:"entries"`
	// ValueTypes and Execution are set when the query returns graph values:
	// what each column holds, and how complete the answer is.
	ValueTypes map[string]*CypherValueType `json:"value_types,omitempty"`
	Execution  *CypherExecution            `json:"execution,omitzero"`
	// PermissionImpacts is returned only on the internal HTTP face. It lets an
	// agent explain which object-type access rules narrowed or refused a query.
	PermissionImpacts []CypherPermissionImpact `json:"-"`
	// TraceDescriptor is returned only on the internal HTTP face. The public
	// REST response keeps its existing shape.
	TraceDescriptor json.RawMessage `json:"-"`
	// Plan is set, instead of any rows, when the query asked to be explained.
	Plan *CypherPlan `json:"plan,omitzero"`
	// Limited says the query wrote no LIMIT and returned as many rows as the
	// default allows, so more may match.
	Limited bool `json:"limited,omitzero"`
}

// CypherPermissionImpact identifies one object type whose row or property
// policy affected a Cypher query. Properties contains logical property names:
// those refused when the query was refused, or those returned masked when it
// ran.
type CypherPermissionImpact struct {
	ObjectTypeID     string   `json:"object_type_id"`
	Properties       []string `json:"properties,omitempty"`
	RowFilterApplied bool     `json:"row_filter_applied,omitzero"`
}

//go:generate mockgen -source ../interfaces/cypher_query_service.go -destination ../interfaces/mock/mock_cypher_query_service.go
type CypherQueryService interface {
	Query(ctx context.Context, query CypherQuery) (*CypherQueryResult, error)
}
