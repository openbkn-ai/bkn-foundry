// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package kncypher

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// recordingBkn embeds the interface so only the one method under test needs a
// body; any other call would panic, which is what we want from a stub.
type recordingBkn struct {
	interfaces.BknBackendAccess
	req  *interfaces.CypherQueryReq
	resp *interfaces.CypherQueryResp
	err  error
}

func (b *recordingBkn) RunCypherQuery(_ context.Context, req *interfaces.CypherQueryReq) (*interfaces.CypherQueryResp, error) {
	b.req = req
	if b.err != nil {
		return nil, b.err
	}
	if b.resp != nil {
		return b.resp, nil
	}
	return &interfaces.CypherQueryResp{}, nil
}

func TestRunCypherCarriesTheQueryAcrossUntouched(t *testing.T) {
	bkn := &recordingBkn{}
	service := NewKnCypherServiceWith(bkn)

	query := "MATCH (o:order)-[:rel_order_item_order]->(i:order_item) WHERE o.amount > $floor RETURN o.order_no AS no"
	_, err := service.RunCypher(context.Background(), &RunCypherReq{
		KnID:             "  kn_retail  ",
		Branch:           "  main  ",
		Query:            query,
		Parameters:       map[string]any{"floor": 100},
		ObjectProperties: map[string][]string{"o": {"order_no"}},
		TimeoutSec:       10,
	})
	if err != nil {
		t.Fatalf("RunCypher() error = %v", err)
	}
	if bkn.req == nil {
		t.Fatal("RunCypherQuery() was not called")
	}
	// The identifiers are trimmed because they end up in a URL; the query text
	// is not, because its positions appear in the compiler's error messages.
	if bkn.req.KnID != "kn_retail" || bkn.req.Branch != "main" {
		t.Fatalf("kn_id=%q branch=%q, want them trimmed", bkn.req.KnID, bkn.req.Branch)
	}
	if bkn.req.Query != query {
		t.Fatalf("query = %q, want it passed through unchanged", bkn.req.Query)
	}
	if got, ok := bkn.req.Parameters["floor"]; !ok || got != 100 {
		t.Fatalf("parameters = %v, want floor carried across", bkn.req.Parameters)
	}
	if got := bkn.req.ObjectProperties["o"]; len(got) != 1 || got[0] != "order_no" {
		t.Fatalf("object_properties = %v, want them carried across", bkn.req.ObjectProperties)
	}
	if bkn.req.TimeoutSec != 10 {
		t.Fatalf("timeout_sec = %d, want it carried across", bkn.req.TimeoutSec)
	}
}

func TestRunCypherRefusesIncompleteInput(t *testing.T) {
	tests := []struct {
		name string
		req  *RunCypherReq
		want error
	}{
		{name: "nil request", req: nil, want: ErrKnIDRequired},
		{name: "blank kn id", req: &RunCypherReq{KnID: "   ", Query: "MATCH (o:order) RETURN o.id"}, want: ErrKnIDRequired},
		{name: "blank query", req: &RunCypherReq{KnID: "kn_retail", Query: "  "}, want: ErrQueryRequired},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bkn := &recordingBkn{}
			if _, err := NewKnCypherServiceWith(bkn).RunCypher(context.Background(), test.req); !errors.Is(err, test.want) {
				t.Fatalf("RunCypher() error = %v, want %v", err, test.want)
			}
			if bkn.req != nil {
				t.Fatal("an incomplete request must not reach bkn-backend")
			}
		})
	}
}

func TestRunCypherReturnsTheCompilerRefusalUnwrapped(t *testing.T) {
	refusal := errors.New("line 1:0: OPTIONAL MATCH is not supported")
	service := NewKnCypherServiceWith(&recordingBkn{err: refusal})

	_, err := service.RunCypher(context.Background(), &RunCypherReq{
		KnID:  "kn_retail",
		Query: "OPTIONAL MATCH (o:order) RETURN o.id",
	})
	// The refusal names the construct it refused, and that message is the whole
	// value of it to a caller writing a query, so it must arrive intact.
	if !errors.Is(err, refusal) {
		t.Fatalf("RunCypher() error = %v, want the compiler's own error", err)
	}
}

func TestRunCypherEmitsEvidenceAtEachBoundary(t *testing.T) {
	failures := []struct {
		name      string
		req       *RunCypherReq
		bknError  error
		wantStage string
		wantCode  string
	}{
		{name: "kn id required", req: &RunCypherReq{Query: "MATCH (o:order) RETURN o.id"}, wantStage: "input_validation", wantCode: "RUN_CYPHER_KN_ID_REQUIRED"},
		{name: "query required", req: &RunCypherReq{KnID: "kn_retail"}, wantStage: "input_validation", wantCode: "RUN_CYPHER_QUERY_REQUIRED"},
		{name: "compiler refusal", req: &RunCypherReq{KnID: "kn_retail", Query: "WITH 1 AS x RETURN x"}, bknError: errors.New("WITH is not supported"), wantStage: "cypher_query", wantCode: "RUN_CYPHER_QUERY_FAILED"},
	}

	for _, test := range failures {
		t.Run(test.name, func(t *testing.T) {
			previous := emitRunCypherFailure
			t.Cleanup(func() { emitRunCypherFailure = previous })
			var got bkntrace.RunCypherFailure
			var gotQuery string
			emitRunCypherFailure = func(_ context.Context, _ interfaces.Logger, _, query string, failure bkntrace.RunCypherFailure) string {
				gotQuery = query
				got = failure
				return "event-failure"
			}

			service := NewKnCypherServiceWith(&recordingBkn{err: test.bknError})
			if _, err := service.RunCypher(context.Background(), test.req); err == nil {
				t.Fatal("RunCypher() error = nil, want failure")
			}
			if got.Stage != test.wantStage || got.Code != test.wantCode || got.Summary == "" {
				t.Fatalf("failure=%+v, want stage=%s code=%s and summary", got, test.wantStage, test.wantCode)
			}
			if gotQuery != test.req.Query {
				t.Fatalf("recorded query=%q, want %q", gotQuery, test.req.Query)
			}
		})
	}

	t.Run("success", func(t *testing.T) {
		previous := emitRunCypherEvents
		t.Cleanup(func() { emitRunCypherEvents = previous })
		var gotKnID string
		var gotRows int
		var gotDescriptor string
		emitRunCypherEvents = func(_ context.Context, _ interfaces.Logger, knID, _ string, rowCount int, descriptor json.RawMessage) string {
			gotKnID, gotRows = knID, rowCount
			gotDescriptor = string(descriptor)
			return "event-success"
		}

		bkn := &recordingBkn{resp: &interfaces.CypherQueryResp{
			Columns:         []interfaces.CypherQueryColumn{{Name: "no", Type: "string"}},
			Entries:         []map[string]any{{"no": "A-1"}, {"no": "A-2"}},
			TraceDescriptor: json.RawMessage(`{"version":"semantic-query-descriptor/v1"}`),
		}}
		if _, err := NewKnCypherServiceWith(bkn).RunCypher(context.Background(), &RunCypherReq{
			KnID:  "kn_retail",
			Query: "MATCH (o:order) RETURN o.order_no AS no",
		}); err != nil {
			t.Fatalf("RunCypher() error = %v", err)
		}
		if gotKnID != "kn_retail" || gotRows != 2 || gotDescriptor != `{"version":"semantic-query-descriptor/v1"}` {
			t.Fatalf("evidence kn_id=%q rows=%d, want kn_retail and 2", gotKnID, gotRows)
		}
	})
}

func TestRunCypherClassifiesFailureBoundaries(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantStage string
		wantCode  string
	}{
		{name: "cancelled", err: context.Canceled, wantStage: "interrupted", wantCode: "RUN_CYPHER_INTERRUPTED"},
		{name: "deadline", err: context.DeadlineExceeded, wantStage: "interrupted", wantCode: "RUN_CYPHER_TIMEOUT"},
		{name: "parse", err: &httperrors.HTTPError{BaseError: httperrors.BaseError{ErrorCode: "BknBackend.BadRequest.BknBackend.Cypher.SyntaxError"}}, wantStage: "parse", wantCode: "RUN_CYPHER_PARSE_FAILED"},
		{name: "bind", err: &httperrors.HTTPError{BaseError: httperrors.BaseError{ErrorCode: "BknBackend.BadRequest.BknBackend.Cypher.InvalidQuery"}}, wantStage: "bind", wantCode: "RUN_CYPHER_BIND_FAILED"},
		{name: "compile", err: &httperrors.HTTPError{BaseError: httperrors.BaseError{ErrorCode: "BknBackend.InternalServerError.BknBackend.Cypher.InternalError"}}, wantStage: "compile", wantCode: "RUN_CYPHER_COMPILE_FAILED"},
		{name: "vega", err: &httperrors.HTTPError{BaseError: httperrors.BaseError{ErrorCode: "BknBackend.InternalServerError.BknBackend.Cypher.QueryFailed"}}, wantStage: "vega_execution", wantCode: "RUN_CYPHER_VEGA_FAILED"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyRunCypherFailure(test.err)
			if got.Stage != test.wantStage || got.Code != test.wantCode {
				t.Fatalf("failure = %+v, want stage=%q code=%q", got, test.wantStage, test.wantCode)
			}
		})
	}
}

// explain reaches bkn-backend, and an explained query records neither
// evidence of a read nor a failed one: it reads nothing.
func TestRunCypherExplainsWithoutEvidence(t *testing.T) {
	previousEvents, previousFailure := emitRunCypherEvents, emitRunCypherFailure
	t.Cleanup(func() { emitRunCypherEvents, emitRunCypherFailure = previousEvents, previousFailure })
	emitted := false
	emitRunCypherEvents = func(context.Context, interfaces.Logger, string, string, int, json.RawMessage) string {
		emitted = true
		return ""
	}
	emitRunCypherFailure = func(context.Context, interfaces.Logger, string, string, bkntrace.RunCypherFailure) string {
		emitted = true
		return ""
	}
	for _, failure := range []error{nil, errors.New("refused")} {
		bkn := &recordingBkn{err: failure, resp: &interfaces.CypherQueryResp{Plan: json.RawMessage(`{"shape":"match"}`)}}
		resp, err := NewKnCypherServiceWith(bkn).RunCypher(context.Background(), &RunCypherReq{
			KnID: "kn_retail", Query: "MATCH (o:order) RETURN o.order_no", Explain: true,
		})
		if bkn.req == nil || !bkn.req.Explain {
			t.Fatalf("explain did not reach bkn-backend: %+v", bkn.req)
		}
		if failure == nil && (err != nil || string(resp.Plan) != `{"shape":"match"}`) {
			t.Fatalf("RunCypher() = %+v, %v", resp, err)
		}
		if failure != nil && err == nil {
			t.Fatalf("RunCypher() dropped the refusal")
		}
	}
	if emitted {
		t.Fatal("an explained query emitted run evidence")
	}
}

func TestClassifyRunCypherFailureReadsNestedSourceCode(t *testing.T) {
	err := &httperrors.HTTPError{BaseError: httperrors.BaseError{
		ErrorCode:    "agentRetrieval.BadRequest.CommonExternalServerError",
		ErrorDetails: httperrors.BaseError{ErrorCode: "BknBackend.Cypher.SyntaxError", Description: "invalid query"},
	}}
	failure := classifyRunCypherFailure(err)
	if failure.Stage != "parse" || failure.Code != "RUN_CYPHER_PARSE_FAILED" {
		t.Fatalf("failure = %+v", failure)
	}
}

// A numeric column that is null in some rows, or 0 in all of them, is named,
// so the caller neither reads nothing recorded as 0 nor doubts a true 0; text
// columns and other figures are not.
func TestRunCypherNotesNullFigures(t *testing.T) {
	bkn := &recordingBkn{resp: &interfaces.CypherQueryResp{
		Columns: []interfaces.CypherQueryColumn{
			{Name: "source", Type: "string"}, {Name: "rejected", Type: "decimal"},
			{Name: "n", Type: "integer"}, {Name: "note", Type: "string"},
		},
		Entries: []map[string]any{
			{"source": "inbound", "rejected": 0, "n": 26, "note": nil},
			{"source": "final", "rejected": nil, "n": 1, "note": nil},
		},
	}}
	resp, err := NewKnCypherServiceWith(bkn).RunCypher(context.Background(), &RunCypherReq{
		KnID: "kn_1", Query: "MATCH (i:Inspection) RETURN 'inbound' AS source, sum(i.rejected) AS rejected, count(*) AS n",
	})
	if err != nil {
		t.Fatalf("RunCypher() error = %v", err)
	}
	want := []string{"rejected is null in 1 of 2 rows: nothing was recorded there, which is not 0"}
	if len(resp.Notes) != 1 || resp.Notes[0] != want[0] {
		t.Fatalf("notes = %q, want %q", resp.Notes, want)
	}

	bkn.resp = &interfaces.CypherQueryResp{
		Columns: []interfaces.CypherQueryColumn{{Name: "onhand", Type: "decimal"}, {Name: "n", Type: "integer"}},
		Entries: []map[string]any{{"onhand": 0, "n": 3}, {"onhand": "0.000", "n": 0}},
	}
	resp, err = NewKnCypherServiceWith(bkn).RunCypher(context.Background(), &RunCypherReq{
		KnID: "kn_1", Query: "MATCH (b:Balance) RETURN sum(b.onhand) AS onhand, count(*) AS n",
	})
	want = []string{"onhand is 0 in all 2 rows: that is what the data records, not a failed query"}
	if err != nil || len(resp.Notes) != 1 || resp.Notes[0] != want[0] {
		t.Fatalf("notes = %q, err = %v; want %q", resp.Notes, err, want)
	}

	bkn.resp = &interfaces.CypherQueryResp{
		Columns: []interfaces.CypherQueryColumn{{Name: "n", Type: "integer"}},
		Entries: []map[string]any{{"n": 3}},
	}
	resp, err = NewKnCypherServiceWith(bkn).RunCypher(context.Background(), &RunCypherReq{
		KnID: "kn_1", Query: "MATCH (i:Inspection) RETURN count(*) AS n",
	})
	if err != nil || resp.Notes != nil {
		t.Fatalf("notes = %q, err = %v; want none for a full column", resp.Notes, err)
	}
}
