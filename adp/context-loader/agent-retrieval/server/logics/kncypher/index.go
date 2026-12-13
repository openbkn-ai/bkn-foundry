// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package kncypher runs read-only Cypher against a knowledge network by asking
// bkn-backend to compile it.
//
// The compiler lives there because that is where the model lives: labels are
// object types, relationship types are join keys, properties are columns. This
// service adds no query language of its own -- it carries the caller's request
// across, and carries the compiler's refusal back with the construct it names,
// because that message is what tells the caller how to fix the query.
package kncypher

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/drivenadapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

var (
	// ErrKnIDRequired the knowledge network was not named.
	ErrKnIDRequired = errors.New("kn_id is required")
	// ErrQueryRequired the query was empty.
	ErrQueryRequired = errors.New("query is required")

	emitRunCypherEvents  = bkntrace.EmitRunCypherEvents
	emitRunCypherFailure = bkntrace.EmitRunCypherFailure
)

// RunCypherReq is the run_cypher input, shared by the MCP tool and the
// internal REST endpoint.
type RunCypherReq struct {
	KnID       string         `json:"kn_id"`
	Branch     string         `json:"branch"`
	Query      string         `json:"query"`
	Parameters map[string]any `json:"parameters"`
	// ObjectProperties names, per returned node variable, the properties its
	// node value should carry besides its identity.
	ObjectProperties map[string][]string `json:"object_properties"`
	// Explain asks for the plan instead of the rows; nothing is read.
	Explain bool `json:"explain"`
	// TimeoutSec asks for a shorter statement timeout than bkn-backend's
	// configured one, in seconds. Only the REST face takes it; the MCP tool
	// clears it, since an agent would set it as high as it could.
	TimeoutSec int `json:"timeout_sec"`
}

// KnCypherService runs one read-only Cypher query against a knowledge network.
type KnCypherService interface {
	RunCypher(ctx context.Context, req *RunCypherReq) (*interfaces.CypherQueryResp, error)
}

type knCypherService struct {
	bkn interfaces.BknBackendAccess
}

var (
	once     sync.Once
	instance KnCypherService
)

// NewKnCypherService creates the KnCypherService singleton.
func NewKnCypherService() KnCypherService {
	once.Do(func() {
		instance = &knCypherService{bkn: drivenadapters.NewBknBackendAccess()}
	})
	return instance
}

// NewKnCypherServiceWith builds the service with an injected dependency.
func NewKnCypherServiceWith(bkn interfaces.BknBackendAccess) KnCypherService {
	return &knCypherService{bkn: bkn}
}

// RunCypher validates what can be answered here and hands the rest to the
// compiler. Everything about the query itself -- which constructs are
// supported, which names exist, what the caller may read -- is decided there,
// so repeating any of it here would be a second opinion that can drift.
func (s *knCypherService) RunCypher(ctx context.Context, req *RunCypherReq) (*interfaces.CypherQueryResp, error) {
	knID, query := "", ""
	if req != nil {
		knID, query = strings.TrimSpace(req.KnID), req.Query
	}
	if knID == "" {
		emitRunCypherFailure(ctx, nil, knID, query, bkntrace.RunCypherFailure{
			Stage: "input_validation", Code: "RUN_CYPHER_KN_ID_REQUIRED", Summary: ErrKnIDRequired.Error(),
		})
		return nil, ErrKnIDRequired
	}
	if strings.TrimSpace(query) == "" {
		emitRunCypherFailure(ctx, nil, knID, query, bkntrace.RunCypherFailure{
			Stage: "input_validation", Code: "RUN_CYPHER_QUERY_REQUIRED", Summary: ErrQueryRequired.Error(),
		})
		return nil, ErrQueryRequired
	}

	resp, err := s.bkn.RunCypherQuery(ctx, &interfaces.CypherQueryReq{
		KnID:             knID,
		Branch:           strings.TrimSpace(req.Branch),
		Query:            query,
		Parameters:       req.Parameters,
		ObjectProperties: req.ObjectProperties,
		Explain:          req.Explain,
		TimeoutSec:       req.TimeoutSec,
	})
	if req.Explain {
		// An explained query reads nothing, so it is no evidence of a read
		// and no failure of one.
		return resp, err
	}
	if err != nil {
		emitRunCypherFailure(ctx, nil, knID, query, classifyRunCypherFailure(err))
		return nil, err
	}

	rowCount := 0
	if resp != nil {
		rowCount = len(resp.Entries)
		resp.Notes = append(resp.Notes, nullFigureNotes(resp)...)
	}
	emitRunCypherEvents(ctx, nil, knID, query, rowCount, resp.TraceDescriptor)
	return resp, nil
}

func classifyRunCypherFailure(err error) bkntrace.RunCypherFailure {
	failure := bkntrace.RunCypherFailure{
		Stage: "cypher_query", Code: "RUN_CYPHER_QUERY_FAILED", Summary: err.Error(),
	}
	switch {
	case errors.Is(err, context.Canceled):
		failure.Stage, failure.Code = "interrupted", "RUN_CYPHER_INTERRUPTED"
		return failure
	case errors.Is(err, context.DeadlineExceeded):
		failure.Stage, failure.Code = "interrupted", "RUN_CYPHER_TIMEOUT"
		return failure
	}
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		return failure
	}
	code := httpErr.ErrorCode
	if source, ok := httpErr.ErrorDetails.(httperrors.BaseError); ok {
		code = source.ErrorCode
	}
	code = strings.ToLower(code)
	switch {
	case strings.Contains(code, "cypher.syntaxerror"):
		failure.Stage, failure.Code = "parse", "RUN_CYPHER_PARSE_FAILED"
	case strings.Contains(code, "cypher.unsupported"), strings.Contains(code, "cypher.internalerror"):
		failure.Stage, failure.Code = "compile", "RUN_CYPHER_COMPILE_FAILED"
	case strings.Contains(code, "cypher.invalidquery"):
		failure.Stage, failure.Code = "bind", "RUN_CYPHER_BIND_FAILED"
	case strings.Contains(code, "cypher.queryfailed"):
		failure.Stage, failure.Code = "vega_execution", "RUN_CYPHER_VEGA_FAILED"
	}
	return failure
}

// numericColumnTypes are the column types a figure comes back in.
var numericColumnTypes = map[string]bool{
	"integer": true, "long": true, "float": true, "double": true, "decimal": true, "number": true,
}

// nullFigureNotes names each numeric column that is null in some rows, or 0
// in all of them. A null
// figure means nothing was recorded -- a sum over a property with no values, or
// a difference with one side missing -- and a reader who takes it for 0 reports
// a count or total the data never gave. Within a UNION, one part's figure can
// be null beside the others' values, so the rows are counted, not only the
// column as a whole. A figure that is 0 everywhere reads like a query that
// went wrong, and a reader who doubts it asks again in other ways; saying it
// is what the data records answers that doubt.
func nullFigureNotes(resp *interfaces.CypherQueryResp) []string {
	if len(resp.Entries) == 0 {
		return nil
	}
	var notes []string
	for _, column := range resp.Columns {
		if !numericColumnTypes[strings.ToLower(column.Type)] {
			continue
		}
		nulls, zeros := 0, 0
		for _, entry := range resp.Entries {
			switch value := entry[column.Name]; {
			case value == nil:
				nulls++
			case isZero(value):
				zeros++
			}
		}
		switch {
		case nulls > 0:
			notes = append(notes, fmt.Sprintf(
				"%s is null in %d of %d rows: nothing was recorded there, which is not 0",
				column.Name, nulls, len(resp.Entries)))
		case zeros == len(resp.Entries):
			notes = append(notes, fmt.Sprintf(
				"%s is 0 in all %d rows: that is what the data records, not a failed query",
				column.Name, len(resp.Entries)))
		}
	}
	return notes
}

// isZero tells whether a figure is 0, however it was decoded: a number, or a
// decimal kept as text such as "0.000".
func isZero(value any) bool {
	f, err := strconv.ParseFloat(fmt.Sprint(value), 64)
	return err == nil && f == 0
}
