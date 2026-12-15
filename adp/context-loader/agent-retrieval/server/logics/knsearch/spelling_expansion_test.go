// Copyright openbkn.ai
//
// Licensed under the OpenBKN License.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/spellingsource"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

// --- scaffolding ---

type fakeSpellingSource struct {
	groups []spellingsource.Group
	err    error
	asked  []spellingsource.Request
}

func (f *fakeSpellingSource) Groups(_ context.Context, req spellingsource.Request) ([]spellingsource.Group, error) {
	f.asked = append(f.asked, req)
	return f.groups, f.err
}

// withSpellingSource plugs src into the socket under the given licence for the length of a test.
func withSpellingSource(t *testing.T, edition licverify.Edition, src spellingsource.Source) {
	t.Helper()
	spellingsource.ResetForTest(entitlement.FixedGate(edition))
	t.Cleanup(func() { spellingsource.ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	if src != nil {
		spellingsource.Register(spellingsource.Provider{
			Key: "glossary", Capability: "probe", MinEdition: licverify.EditionProfessional, Source: src,
		})
	}
	entitlement.Freeze()
}

// spellingOf returns the spelling a condition searches, or "" for the question's own channels.
func spellingOf(cond *interfaces.KnCondition, query string) (string, interfaces.KnOperationType) {
	if cond == nil || len(cond.SubConditions) == 0 {
		return "", ""
	}
	sub := cond.SubConditions[0]
	if sub.Operation == interfaces.KnOperationTypeKnn {
		return "", ""
	}
	if v, _ := sub.Value.(string); v != query {
		return v, sub.Operation
	}
	return "", ""
}

// condSignature lists the conditions a recall sent, order-free, so two recalls can be compared.
func condSignature(conds []*interfaces.KnCondition) []string {
	out := make([]string, 0, len(conds))
	for _, c := range conds {
		parts := []string{}
		for _, sub := range c.SubConditions {
			parts = append(parts, sub.Field+"|"+string(sub.Operation)+"|"+toString(sub.Value))
		}
		out = append(out, strings.Join(parts, ";"))
	}
	sort.Strings(out)
	return out
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

const poQuery = "PO 的状态"

func poSource() *fakeSpellingSource {
	return &fakeSpellingSource{groups: []spellingsource.Group{
		{Matched: "PO", Standard: "采购订单", Spellings: []string{"采购单", "Purchase Order"}},
	}}
}

// poRecall answers each channel with its own row, so which channel found a row can be read off it.
func poRecall(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
	if condChannel(req.Cond) == channelKnn {
		return rowsToResp([]map[string]any{instanceRow(req.OtID+"-knn", 0.8)}), nil
	}
	if sp, _ := spellingOf(req.Cond, poQuery); sp != "" {
		return rowsToResp([]map[string]any{instanceRow(req.OtID+"-"+sp, 9)}), nil
	}
	return rowsToResp([]map[string]any{instanceRow(req.OtID+"-match", 10)}), nil
}

func runRecall(t *testing.T, fn func(*interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error),
	config *interfaces.KnSearchRetrievalConfig, svcOpts ...func(*localSearchImpl),
) (*interfaces.KnSearchSemanticInstanceResult, *mockOntologyQuery) {
	t.Helper()
	mockQuery := &mockOntologyQuery{instancesFunc: fn}
	svc := &localSearchImpl{logger: &mockLogger{}, ontologyQuery: mockQuery, authorizer: allowAllQueryCandidateAuthorizer{}}
	for _, opt := range svcOpts {
		opt(svc)
	}
	if config == nil {
		config = DefaultRetrievalConfig()
	}
	result, err := svc.semanticInstanceRetrieval(context.Background(),
		&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery},
		orderTestObjectTypes("ot_a", "ot_b"), config)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return result, mockQuery
}

func assertNoExpansion(t *testing.T, result *interfaces.KnSearchSemanticInstanceResult) {
	t.Helper()
	if result.Expansion != nil {
		t.Fatalf("expected no expansion, got %+v", result.Expansion)
	}
	for _, n := range result.Nodes {
		if len(n.MatchedSpellings) > 0 {
			t.Fatalf("row %s carries matched_spellings %v without an expansion", n.InstanceName, n.MatchedSpellings)
		}
	}
}

// --- the request without a source is the request before the change ---

// Without a source, the queries are exactly those sent with expansion switched off (the code path
// that predates the socket), and the answer carries no new field.
func TestSpellingExpansion_NoSourceSendsTheSameQueries(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, nil)

	off := DefaultRetrievalConfig()
	off.SemanticInstanceRetrieval.SpellingExpansion = boolPtr(false)
	baseline, baseQuery := runRecall(t, poRecall, off)
	result, mockQuery := runRecall(t, poRecall, nil)

	if mockQuery.calls() != baseQuery.calls() {
		t.Fatalf("expected %d queries, got %d", baseQuery.calls(), mockQuery.calls())
	}
	if got, want := condSignature(mockQuery.conds), condSignature(baseQuery.conds); !reflect.DeepEqual(got, want) {
		t.Fatalf("queries differ without a source:\n got %v\nwant %v", got, want)
	}
	assertNoExpansion(t, result)
	if !reflect.DeepEqual(nodeNames(result.Nodes), nodeNames(baseline.Nodes)) {
		t.Fatalf("rows differ without a source: %v vs %v", nodeNames(result.Nodes), nodeNames(baseline.Nodes))
	}
}

// A source the licence does not cover is no source.
func TestSpellingExpansion_UnlicensedSourceIsIgnored(t *testing.T) {
	src := poSource()
	withSpellingSource(t, licverify.EditionCommunity, src)

	result, mockQuery := runRecall(t, poRecall, nil)
	if len(src.asked) != 0 {
		t.Fatalf("an unlicensed source was asked: %+v", src.asked)
	}
	if mockQuery.calls() != 4 {
		t.Fatalf("expected knn+match for two object types, got %d queries", mockQuery.calls())
	}
	assertNoExpansion(t, result)
}

// A source that fails, or finds no term, leaves the request as it was.
func TestSpellingExpansion_SourceErrorOrNoTermLeavesRequestAlone(t *testing.T) {
	for name, src := range map[string]*fakeSpellingSource{
		"error":   {err: errors.New("bkn-backend unavailable")},
		"no term": {},
	} {
		t.Run(name, func(t *testing.T) {
			withSpellingSource(t, licverify.EditionProfessional, src)
			result, mockQuery := runRecall(t, poRecall, nil)
			if len(src.asked) != 1 {
				t.Fatalf("expected the source asked once per request, got %d", len(src.asked))
			}
			if mockQuery.calls() != 4 {
				t.Fatalf("expected 4 queries, got %d", mockQuery.calls())
			}
			assertNoExpansion(t, result)
		})
	}
}

// --- with a source ---

func TestSpellingExpansion_QueriesEverySpellingAsAPhrase(t *testing.T) {
	src := poSource()
	withSpellingSource(t, licverify.EditionProfessional, src)

	result, mockQuery := runRecall(t, poRecall, nil)

	if len(src.asked) != 1 || src.asked[0].KnID != "kn1" || src.asked[0].Query != poQuery {
		t.Fatalf("expected one lookup for the request, got %+v", src.asked)
	}
	perType := map[string]int{}
	for _, c := range mockQuery.conds {
		sp, op := spellingOf(c, poQuery)
		if sp == "" {
			continue
		}
		if op != interfaces.KnOperationTypeMatchPhrase {
			t.Fatalf("spelling %q sent with %s, want match_phrase", sp, op)
		}
		if len(c.SubConditions) != 1 || c.SubConditions[0].Value != sp {
			t.Fatalf("a spelling query must carry its spelling alone, got %+v", c.SubConditions)
		}
		perType[sp]++
	}
	want := map[string]int{"采购订单": 2, "PO": 2, "采购单": 2, "Purchase Order": 2}
	if !reflect.DeepEqual(perType, want) {
		t.Fatalf("spelling queries per spelling: got %v, want %v", perType, want)
	}
	if mockQuery.calls() != 4+8 {
		t.Fatalf("expected 4 own + 8 spelling queries, got %d", mockQuery.calls())
	}

	exp := result.Expansion
	if exp == nil {
		t.Fatal("expected the answer to report the expansion")
	}
	if exp.Operation != "match_phrase" || exp.ExtraQueries != 8 || exp.FailedQueries != 0 {
		t.Fatalf("unexpected expansion report: %+v", exp)
	}
	if len(exp.Groups) != 1 || exp.Groups[0].Standard != "采购订单" || exp.Groups[0].Matched != "PO" {
		t.Fatalf("unexpected groups: %+v", exp.Groups)
	}
	if got := exp.Groups[0].Spellings; !reflect.DeepEqual(got, []string{"采购订单", "PO", "采购单", "Purchase Order"}) {
		t.Fatalf("unexpected spellings: %v", got)
	}

	found := map[string][]string{}
	for _, n := range result.Nodes {
		found[n.InstanceName] = n.MatchedSpellings
	}
	if got := found["ot_a-采购单"]; !reflect.DeepEqual(got, []string{"采购单"}) {
		t.Fatalf("row found by 采购单 should say so, got %v (rows %v)", got, nodeNames(result.Nodes))
	}
	if got := found["ot_a-match"]; len(got) != 0 {
		t.Fatalf("row found only by the question should list no spelling, got %v", got)
	}
}

// Expanding one object type must not lift it above another: the spelling channels count as the
// question's full-text channel, so the best a row reaches is still 2.0.
func TestSpellingExpansion_ScoresKeepTheirAnchors(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	// Every channel returns the same row first.
	same := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		return rowsToResp([]map[string]any{instanceRow(req.OtID+"-1", 5)}), nil
	}
	result, _ := runRecall(t, same, nil)
	for _, n := range result.Nodes {
		if math.Abs(n.Score-2.0) > 1e-9 {
			t.Fatalf("row %s scored %v, want the 2.0 anchor", n.InstanceName, n.Score)
		}
		if n.BM25Score != nil && *n.BM25Score != 5 {
			t.Fatalf("bm25_score must stay the question's own, got %v", *n.BM25Score)
		}
	}
}

func TestSpellingExpansion_RequestCanSwitchItOffOrUseMatch(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())

	off := DefaultRetrievalConfig()
	off.SemanticInstanceRetrieval.SpellingExpansion = boolPtr(false)
	result, mockQuery := runRecall(t, poRecall, off)
	if mockQuery.calls() != 4 {
		t.Fatalf("spelling_expansion=false still sent %d queries", mockQuery.calls())
	}
	assertNoExpansion(t, result)

	noRRF := DefaultRetrievalConfig()
	noRRF.SemanticInstanceRetrieval.EnableRRFFusion = boolPtr(false)
	result, _ = runRecall(t, poRecall, noRRF)
	assertNoExpansion(t, result)

	match := DefaultRetrievalConfig()
	match.SemanticInstanceRetrieval.SpellingMatchOperation = "match"
	result, mockQuery = runRecall(t, poRecall, match)
	for _, c := range mockQuery.conds {
		if sp, op := spellingOf(c, poQuery); sp != "" && op != interfaces.KnOperationTypeMatch {
			t.Fatalf("spelling %q sent with %s, want match", sp, op)
		}
	}
	if result.Expansion == nil || result.Expansion.Operation != "match" {
		t.Fatalf("expected the report to name match, got %+v", result.Expansion)
	}
}

func TestSpellingExpansion_CapsTheRequest(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	config := DefaultRetrievalConfig()
	config.SemanticInstanceRetrieval.MaxSpellings = 2
	result, mockQuery := runRecall(t, poRecall, config)
	if mockQuery.calls() != 4+2*2 {
		t.Fatalf("expected 2 spellings per object type, got %d queries", mockQuery.calls())
	}
	if result.Expansion.OmittedSpellings != 2 {
		t.Fatalf("expected 2 omitted spellings, got %d", result.Expansion.OmittedSpellings)
	}
}

// A connector that refuses match_phrase (400) still gets the spelling, as match. The refusal is
// remembered per object type: with one query at a time, only the first spelling of each object type
// is refused and retried, the other three go out as match directly.
func TestSpellingExpansion_PhraseRefusedRetriesWithMatch(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	refusing := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if _, op := spellingOf(req.Cond, poQuery); op == interfaces.KnOperationTypeMatchPhrase && req.OtID == "ot_a" {
			return nil, fmt.Errorf("query instances failed: %w",
				infraErr.DefaultHTTPError(context.Background(), http.StatusBadRequest, "match_phrase is not supported"))
		}
		return poRecall(req)
	}
	cfg := DefaultRetrievalConfig()
	cfg.SemanticInstanceRetrieval.SpellingQueryConcurrency = 1
	result, mockQuery := runRecall(t, refusing, cfg)
	// ot_a: 1 refused + 1 retried + 3 as match; ot_b: 4 as match_phrase.
	if result.Expansion.ExtraQueries != 9 || result.Expansion.FailedQueries != 0 {
		t.Fatalf("expected 9 queries and no failure, got %+v", result.Expansion)
	}
	if mockQuery.calls() != 4+9 {
		t.Fatalf("expected 13 queries, got %d", mockQuery.calls())
	}
	if !reflect.DeepEqual(result.Expansion.FallbackObjectTypes, []string{"ot_a"}) {
		t.Fatalf("expected the report to name ot_a as fallen back, got %v", result.Expansion.FallbackObjectTypes)
	}
	if result.Expansion.Operation != string(interfaces.KnOperationTypeMatchPhrase) {
		t.Fatalf("the operation asked for stays the report's, got %s", result.Expansion.Operation)
	}
	if !containsName(result.Nodes, "ot_a-采购单") {
		t.Fatalf("the retried spelling found nothing: %v", nodeNames(result.Nodes))
	}
}

// Only a refusal of the query is retried with match: a server error, a transport error or a
// timeout is not, and nothing falls back. (401 and 403 end the request; 503 has its own test.)
func TestSpellingExpansion_OtherFailuresAreNotRetried(t *testing.T) {
	cases := map[string]error{
		"500":       infraErr.DefaultHTTPError(context.Background(), http.StatusInternalServerError, "boom"),
		"504":       infraErr.DefaultHTTPError(context.Background(), http.StatusGatewayTimeout, "slow"),
		"transport": errors.New("connection reset"),
		"deadline":  fmt.Errorf("query instances failed: %w", context.DeadlineExceeded),
		"canceled":  fmt.Errorf("query instances failed: %w", context.Canceled),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			withSpellingSource(t, licverify.EditionProfessional, poSource())
			failing := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
				if sp, _ := spellingOf(req.Cond, poQuery); sp == "采购单" {
					return nil, fmt.Errorf("query instances failed: %w", failure)
				}
				return poRecall(req)
			}
			result, mockQuery := runRecall(t, failing, nil)
			if mockQuery.calls() != 4+8 {
				t.Fatalf("expected no retry, got %d queries", mockQuery.calls())
			}
			if result.Expansion.FailedQueries != 2 || len(result.Expansion.FallbackObjectTypes) != 0 {
				t.Fatalf("expected 2 failed queries and no fallback, got %+v", result.Expansion)
			}
		})
	}
}

func TestOperationRefused(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{infraErr.DefaultHTTPError(ctx, http.StatusBadRequest, "x"), true},
		{infraErr.DefaultHTTPError(ctx, http.StatusUnprocessableEntity, "x"), true},
		{infraErr.DefaultHTTPError(ctx, http.StatusNotImplemented, "x"), true},
		{fmt.Errorf("wrapped: %w", infraErr.DefaultHTTPError(ctx, http.StatusBadRequest, "x")), true},
		{infraErr.DefaultHTTPError(ctx, http.StatusForbidden, "x"), false},
		{infraErr.DefaultHTTPError(ctx, http.StatusNotFound, "x"), false},
		{infraErr.DefaultHTTPError(ctx, http.StatusGatewayTimeout, "x"), false},
		{errors.New("unsupported operation match_phrase"), false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := operationRefused(tc.err); got != tc.want {
			t.Errorf("operationRefused(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// ctxOntologyQuery answers with the caller's context in hand, to test deadlines.
type ctxOntologyQuery struct {
	*mockOntologyQuery
	fn func(context.Context, *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error)
}

func (c *ctxOntologyQuery) QueryObjectInstances(ctx context.Context, req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
	_, _ = c.mockOntologyQuery.QueryObjectInstances(ctx, req)
	return c.fn(ctx, req)
}

// The spelling queries of a request share one deadline: at it, the ones still running are cancelled,
// counted as unfinished (not failed, not retried), and the rows that came back are used.
func TestSpellingExpansion_SharedDeadlineUsesWhatCameBack(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	slow := func(ctx context.Context, req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if sp, _ := spellingOf(req.Cond, poQuery); sp == "采购单" {
			<-ctx.Done()
			return nil, fmt.Errorf("query instances failed: %w", ctx.Err())
		}
		return poRecall(req)
	}
	query := &ctxOntologyQuery{mockOntologyQuery: &mockOntologyQuery{}, fn: slow}
	svc := &localSearchImpl{
		logger: &mockLogger{}, ontologyQuery: query, authorizer: allowAllQueryCandidateAuthorizer{},
		config: &config.Config{InstanceSearchConfig: config.KnInstanceSearchConfig{SpellingQueryBudgetMS: 50}},
	}
	started := time.Now()
	result, err := svc.semanticInstanceRetrieval(context.Background(),
		&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery},
		orderTestObjectTypes("ot_a", "ot_b"), DefaultRetrievalConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("the deadline did not end the slow queries: %v", elapsed)
	}
	if result.Expansion.UnfinishedQueries != 2 || result.Expansion.FailedQueries != 0 {
		t.Fatalf("expected 2 unfinished and no failed queries, got %+v", result.Expansion)
	}
	if query.calls() != 4+8 {
		t.Fatalf("an unfinished query must not be retried, got %d queries", query.calls())
	}
	for _, want := range []string{"ot_a-match", "ot_a-PO", "ot_b-采购订单"} {
		if !containsName(result.Nodes, want) {
			t.Fatalf("lost %s, which came back in time: %v", want, nodeNames(result.Nodes))
		}
	}
}

// A slow glossary is given its own short timeout, and the question then goes out unexpanded.
func TestSpellingExpansion_LookupHasItsOwnTimeout(t *testing.T) {
	src := &blockingSpellingSource{}
	withSpellingSource(t, licverify.EditionProfessional, src)
	started := time.Now()
	result, mockQuery := runRecall(t, poRecall, nil, func(s *localSearchImpl) {
		s.config = &config.Config{
			ConceptSearchConfig:  config.KnConceptSearchConfig{SchemaReadTimeoutMS: 60_000},
			InstanceSearchConfig: config.KnInstanceSearchConfig{SpellingLookupTimeoutMS: 30},
		}
	})
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("the lookup waited for the schema read timeout: %v", elapsed)
	}
	if !src.cancelled {
		t.Fatal("the source's context was not ended by the lookup timeout")
	}
	assertNoExpansion(t, result)
	if mockQuery.calls() != 4 {
		t.Fatalf("expected the unexpanded 4 queries, got %d", mockQuery.calls())
	}
}

type blockingSpellingSource struct{ cancelled bool }

func (b *blockingSpellingSource) Groups(ctx context.Context, _ spellingsource.Request) ([]spellingsource.Group, error) {
	<-ctx.Done()
	b.cancelled = true
	return nil, ctx.Err()
}

func TestSpellingTimeoutsDefaults(t *testing.T) {
	none := &localSearchImpl{}
	if none.spellingLookupTimeout() != defaultSpellingLookupTimeout || none.spellingQueryBudget() != defaultSpellingQueryBudget {
		t.Fatal("without config the defaults apply")
	}
	off := &localSearchImpl{config: &config.Config{InstanceSearchConfig: config.KnInstanceSearchConfig{SpellingQueryBudgetMS: -1}}}
	if off.spellingQueryBudget() != 0 {
		t.Fatal("a negative budget turns the bound off")
	}
}

// A question asked with the standard name must keep what it found before expansion. Here the
// question's own full-text query finds m1..m5 and each of the four spellings finds a row of its
// own first; before the fix those four tied with m1 and pushed m2..m5 out of a limit of 5.
func TestSpellingExpansion_KeepsTheQuestionsOwnRows(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	recall := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if condChannel(req.Cond) == channelKnn {
			return rowsToResp(nil), nil
		}
		if sp, _ := spellingOf(req.Cond, poQuery); sp != "" {
			return rowsToResp([]map[string]any{instanceRow(req.OtID+"-s-"+sp, 30)}), nil
		}
		rows := make([]map[string]any, 0, 5)
		for i := 1; i <= 5; i++ {
			rows = append(rows, instanceRow(fmt.Sprintf("%s-m%d", req.OtID, i), float64(20-i)))
		}
		return rowsToResp(rows), nil
	}
	result, _ := runRecall(t, recall, nil)
	for _, ot := range []string{"ot_a", "ot_b"} {
		own, spelled := 0, 0
		for _, n := range result.Nodes {
			if n.ObjectTypeID != ot {
				continue
			}
			if strings.Contains(n.InstanceName, "-m") {
				own++
			} else {
				spelled++
			}
		}
		if own+spelled != 5 || own < 3 {
			t.Fatalf("%s: kept %d own and %d spelling-only rows, want at least 3 of 5 own: %v",
				ot, own, spelled, nodeNames(result.Nodes))
		}
		for _, want := range []string{ot + "-m1", ot + "-m2", ot + "-m3"} {
			if !containsName(result.Nodes, want) {
				t.Fatalf("lost %s: %v", want, nodeNames(result.Nodes))
			}
		}
	}
	// The question's own first row stays first of its object type.
	if result.Nodes[0].InstanceName != "ot_a-m1" {
		t.Fatalf("expected ot_a-m1 first, got %v", nodeNames(result.Nodes))
	}
}

func TestKeepOriginalShare(t *testing.T) {
	isOwn := func(n *interfaces.KnSearchNode) bool { return strings.HasPrefix(n.InstanceName, "o") }
	cases := []struct {
		in    []string
		limit int
		want  []string
	}{
		// Spelling-only rows on top: half of 5, rounded up, stays the question's own.
		{[]string{"s1", "s2", "s3", "s4", "o1", "o2", "o3", "o4"}, 5, []string{"s1", "s2", "o1", "o2", "o3"}},
		// Fewer own rows than the share: all of them, and spellings fill the rest.
		{[]string{"s1", "s2", "s3", "s4", "s5", "o1"}, 5, []string{"s1", "s2", "s3", "s4", "o1"}},
		// No own row at all: spellings fill the limit.
		{[]string{"s1", "s2", "s3", "s4", "s5", "s6"}, 5, []string{"s1", "s2", "s3", "s4", "s5"}},
		// Own rows already on top: a plain cut.
		{[]string{"o1", "s1", "o2", "s2", "o3", "s3"}, 4, []string{"o1", "s1", "o2", "s2"}},
		// Within the limit: untouched.
		{[]string{"s1", "o1"}, 5, []string{"s1", "o1"}},
		// Limit 1: the question's own best row.
		{[]string{"s1", "o1"}, 1, []string{"o1"}},
	}
	for _, tc := range cases {
		got := nodeNames(keepOriginalShare(fusionNodes(tc.in...), tc.limit, isOwn))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("keepOriginalShare(%v, %d) = %v, want %v", tc.in, tc.limit, got, tc.want)
		}
	}
}

func TestOriginalRows(t *testing.T) {
	anonOwn := &interfaces.KnSearchNode{ObjectTypeID: "ot", InstanceName: "anon-own"}
	anonSpelled := &interfaces.KnSearchNode{ObjectTypeID: "ot", InstanceName: "anon-spelled"}
	both := fusionNodes("both")
	outcomes := []channelOutcome{
		{name: channelKnn, nodes: append(fusionNodes("k"), anonOwn)},
		{name: channelMatch, nodes: append(fusionNodes("m"), both...)},
		{name: channelSpellingPrefix + "0", spelling: "PO", nodes: append(fusionNodes("s", "both"), anonSpelled)},
	}
	own := originalRows(outcomes)
	for _, n := range append(fusionNodes("k", "m", "both"), anonOwn) {
		if !own(n) {
			t.Errorf("%s was found by the question's own query", n.InstanceName)
		}
	}
	for _, n := range append(fusionNodes("s"), anonSpelled) {
		if own(n) {
			t.Errorf("%s was found by a spelling only", n.InstanceName)
		}
	}
}

func TestSpellingExpansion_FailedSpellingIsCountedNotFatal(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	failing := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if sp, _ := spellingOf(req.Cond, poQuery); sp == "采购单" {
			return nil, errors.New("timeout")
		}
		return poRecall(req)
	}
	result, _ := runRecall(t, failing, nil)
	if result.Expansion.FailedQueries != 2 {
		t.Fatalf("expected 采购单 to fail on both object types, got %+v", result.Expansion)
	}
	if !reflect.DeepEqual(result.Expansion.FailedSpellings, []string{"采购单"}) {
		t.Fatalf("expected the report to name 采购单, got %v", result.Expansion.FailedSpellings)
	}
	if !containsName(result.Nodes, "ot_a-match") {
		t.Fatalf("a failed spelling lost the question's own rows: %v", nodeNames(result.Nodes))
	}
}

// A spelling query answered 503 loses that spelling on that object type only.
func TestSpellingExpansion_UnavailableSpellingIsNotFatal(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	unavailable := infraErr.DefaultHTTPError(context.Background(), http.StatusServiceUnavailable, "busy")
	failing := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if sp, _ := spellingOf(req.Cond, poQuery); sp == "采购单" && req.OtID == "ot_a" {
			return nil, unavailable
		}
		return poRecall(req)
	}
	result, mockQuery := runRecall(t, failing, nil)
	if mockQuery.calls() != 4+8 {
		t.Fatalf("expected no retry, got %d queries", mockQuery.calls())
	}
	if result.Expansion.FailedQueries != 1 || !reflect.DeepEqual(result.Expansion.FailedSpellings, []string{"采购单"}) {
		t.Fatalf("expected one failed query of 采购单, got %+v", result.Expansion)
	}
	for _, want := range []string{"ot_a-match", "ot_a-PO", "ot_b-采购单"} {
		if !containsName(result.Nodes, want) {
			t.Fatalf("lost %s: %v", want, nodeNames(result.Nodes))
		}
	}
}

// What still ends the request: 503 on the question's own query, and 401 or 403 on any query.
func TestSpellingExpansion_FailuresThatStillEndTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		spelling string // "" fails the question's own queries
	}{
		{"own query 503", http.StatusServiceUnavailable, ""},
		{"spelling 401", http.StatusUnauthorized, "采购单"},
		{"spelling 403", http.StatusForbidden, "采购单"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSpellingSource(t, licverify.EditionProfessional, poSource())
			failure := infraErr.DefaultHTTPError(context.Background(), tc.status, "no")
			svc := &localSearchImpl{
				logger: &mockLogger{}, authorizer: allowAllQueryCandidateAuthorizer{},
				ontologyQuery: &mockOntologyQuery{
					instancesFunc: func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
						if sp, _ := spellingOf(req.Cond, poQuery); sp == tc.spelling {
							return nil, failure
						}
						return poRecall(req)
					},
				},
			}
			_, err := svc.semanticInstanceRetrieval(context.Background(),
				&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery},
				orderTestObjectTypes("ot_a", "ot_b"), DefaultRetrievalConfig())
			if status, _ := infraErr.HTTPStatus(err); status != tc.status {
				t.Fatalf("expected the request to fail with %d, got %v", tc.status, err)
			}
		})
	}
}

func TestSpellingExpansion_RerankReadsTheSpellings(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	rerank := &mockRerankClient{rerankError: errors.New("down")}
	config := DefaultRetrievalConfig()
	config.SemanticInstanceRetrieval.InstanceRerankMode = InstanceRerankModeOn
	runRecall(t, poRecall, config, func(s *localSearchImpl) { s.rerankClient = rerank })
	if rerank.callCount() == 0 {
		t.Fatal("the reranker was not called")
	}
	want := poQuery + "（PO 又称 采购订单、采购单、Purchase Order）"
	if rerank.lastQuery != want {
		t.Fatalf("rerank query: got %q, want %q", rerank.lastQuery, want)
	}
}

// --- units ---

func TestSelectSpellings(t *testing.T) {
	g := func(matched, standard string, others ...string) spellingsource.Group {
		return spellingsource.Group{Matched: matched, Standard: standard, Spellings: others}
	}
	cases := []struct {
		name          string
		groups        []spellingsource.Group
		perGroup      int
		total         int
		wantSpellings []string
		wantGroups    map[string][]string
		wantOmitted   int
	}{
		{
			name:          "standard, then the question's spelling, then the others; duplicates ignoring case and spaces",
			groups:        []spellingsource.Group{g("po", "采购订单", "PO", " 采购单 ", "Purchase Order", "purchase  order")},
			perGroup:      5,
			total:         10,
			wantSpellings: []string{"采购订单", "po", "采购单", "Purchase Order"},
			wantGroups:    map[string][]string{"采购订单": {"采购订单", "po", "采购单", "Purchase Order"}},
		},
		{
			name:          "terms take turns",
			groups:        []spellingsource.Group{g("A1", "AA", "A2", "A3"), g("B1", "BB", "B2")},
			perGroup:      5,
			total:         5,
			wantSpellings: []string{"AA", "BB", "A1", "B1", "A2"},
			wantGroups:    map[string][]string{"AA": {"AA", "A1", "A2"}, "BB": {"BB", "B1"}},
			wantOmitted:   2,
		},
		{
			name:          "per-term cap",
			groups:        []spellingsource.Group{g("A1", "AA", "A2", "A3", "A4")},
			perGroup:      2,
			total:         10,
			wantSpellings: []string{"AA", "A1"},
			wantGroups:    map[string][]string{"AA": {"AA", "A1"}},
			wantOmitted:   3,
		},
		{
			name:          "one-character spellings are never searched",
			groups:        []spellingsource.Group{g("钢", "钢材", "钢", "S")},
			perGroup:      5,
			total:         10,
			wantSpellings: []string{"钢材"},
			wantGroups:    map[string][]string{"钢材": {"钢材"}},
		},
		{
			name:          "a spelling two terms share is searched once and listed on both",
			groups:        []spellingsource.Group{g("CT", "计算机断层", "CT扫描"), g("CT扫描", "CT检查", "CT扫描")},
			perGroup:      5,
			total:         10,
			wantSpellings: []string{"计算机断层", "CT检查", "CT", "CT扫描"},
			wantGroups:    map[string][]string{"计算机断层": {"计算机断层", "CT", "CT扫描"}, "CT检查": {"CT检查", "CT扫描"}},
		},
		{
			name:          "a term with nothing searchable is dropped",
			groups:        []spellingsource.Group{g("", ""), g("X", "Y")},
			perGroup:      5,
			total:         10,
			wantSpellings: nil,
			wantGroups:    map[string][]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spellings, groups, omitted := selectSpellings(tc.groups, tc.perGroup, tc.total)
			if !reflect.DeepEqual(spellings, tc.wantSpellings) {
				t.Fatalf("spellings: got %q, want %q", spellings, tc.wantSpellings)
			}
			got := map[string][]string{}
			for _, gr := range groups {
				got[gr.Standard] = gr.Spellings
			}
			if !reflect.DeepEqual(got, tc.wantGroups) {
				t.Fatalf("groups: got %v, want %v", got, tc.wantGroups)
			}
			if omitted != tc.wantOmitted {
				t.Fatalf("omitted: got %d, want %d", omitted, tc.wantOmitted)
			}
		})
	}
}

func TestRerankHint(t *testing.T) {
	groups := []*interfaces.KnSearchSpellingGroup{
		{Matched: "PO", Standard: "采购订单", Spellings: []string{"采购订单", "PO", "采购单"}},
		{Matched: "BOM", Standard: "BOM", Spellings: []string{"BOM"}},
	}
	if got := rerankHint("PO 的状态", groups); got != "（PO 又称 采购订单、采购单）" {
		t.Fatalf("chinese hint: %q", got)
	}
	if got := rerankHint("PO status", groups); got != " (PO, also called 采购订单, 采购单)" {
		t.Fatalf("english hint: %q", got)
	}
	if got := rerankHint("BOM", groups[1:]); got != "" {
		t.Fatalf("a term with no other spelling needs no hint, got %q", got)
	}
	var nilPlan *spellingPlan
	if nilPlan.rerankQuery("q") != "q" || nilPlan.fallbackTexts() != nil || nilPlan.report(0) != nil {
		t.Fatal("a nil plan must change nothing")
	}
}

func fusionNodes(names ...string) []*interfaces.KnSearchNode {
	out := make([]*interfaces.KnSearchNode, 0, len(names))
	for _, n := range names {
		out = append(out, &interfaces.KnSearchNode{
			ObjectTypeID: "ot", InstanceName: n, UniqueIdentities: map[string]any{"id": n},
		})
	}
	return out
}

func scoresByName(nodes []*interfaces.KnSearchNode) map[string]float64 {
	out := map[string]float64{}
	for _, n := range nodes {
		out[n.InstanceName] = n.Score
	}
	return out
}

func TestFuseByRRFGrouped_WithoutSpellingsEqualsFuseByRRF(t *testing.T) {
	build := func() []channelOutcome {
		return []channelOutcome{
			{name: channelKnn, nodes: fusionNodes("a", "b", "c"), scored: true},
			{name: channelMatch, nodes: fusionNodes("c", "d", "a"), scored: true},
		}
	}
	weights := map[string]float64{channelKnn: 0.5, channelMatch: 0.5}
	want := scoresByName(fuseByRRF(build(), 60, weights))
	got := scoresByName(fuseByRRFGrouped(build(), 60, weights))
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if math.Abs(got[k]-v) > 1e-12 {
			t.Fatalf("score of %s: got %v, want %v", k, got[k], v)
		}
	}
}

func TestFuseByRRFGrouped_SpellingsDoNotStack(t *testing.T) {
	outcomes := []channelOutcome{
		{name: channelKnn, nodes: fusionNodes("both"), scored: true},
		{name: channelMatch, nodes: fusionNodes("text", "both"), scored: true},
		{name: channelSpellingPrefix + "0", spelling: "采购单", nodes: fusionNodes("text", "spelled", "both"), scored: true},
		{name: channelSpellingPrefix + "1", spelling: "PO", nodes: fusionNodes("spelled", "text"), scored: true},
	}
	got := scoresByName(fuseByRRFGrouped(outcomes, 60, map[string]float64{channelKnn: 0.5, channelMatch: 0.5}))
	// A spelling channel counts one place lower. "text" is first for the question: 1.0. "spelled" is
	// at best first of a spelling channel, which counts as second: 61/62. "both" is first for knn and
	// second for the question's full text: 1.0 + 61/62.
	want := map[string]float64{"text": 1.0, "spelled": 61.0 / 62.0, "both": 1.0 + 61.0/62.0}
	for k, v := range want {
		if math.Abs(got[k]-v) > 1e-12 {
			t.Fatalf("score of %s: got %v, want %v (all %v)", k, got[k], v, got)
		}
	}
}

func TestStampMatchedSpellings(t *testing.T) {
	anon := &interfaces.KnSearchNode{ObjectTypeID: "ot", InstanceName: "anon"}
	spelled := fusionNodes("x")[0]
	outcomes := []channelOutcome{
		{name: channelMatch, nodes: fusionNodes("x", "y")},
		{name: channelSpellingPrefix + "1", spelling: "PO", nodes: []*interfaces.KnSearchNode{spelled, anon}},
		{name: channelSpellingPrefix + "0", spelling: "采购单", nodes: fusionNodes("x")},
	}
	final := append(fusionNodes("x", "y"), anon)
	stampMatchedSpellings(outcomes, final, []string{"采购单", "PO"})
	if got := final[0].MatchedSpellings; !reflect.DeepEqual(got, []string{"采购单", "PO"}) {
		t.Fatalf("x: got %v, want the spellings in search order", got)
	}
	if final[1].MatchedSpellings != nil {
		t.Fatalf("y was found by no spelling, got %v", final[1].MatchedSpellings)
	}
	if got := final[2].MatchedSpellings; !reflect.DeepEqual(got, []string{"PO"}) {
		t.Fatalf("anonymous row: got %v", got)
	}
}

// The local fallback scorer counts a row that contains a spelling, not only one containing the question.
func TestScoreNodes_CountsSpellings(t *testing.T) {
	svc := &localSearchImpl{logger: &mockLogger{}}
	config := DefaultSemanticInstanceRetrievalConfig()
	node := &interfaces.KnSearchNode{InstanceName: "采购单-2026-001"}
	svc.scoreNodes("PO 的状态", []*interfaces.KnSearchNode{node}, nil, config)
	without := node.Score
	node.Score = 0
	svc.scoreNodes("PO 的状态", []*interfaces.KnSearchNode{node}, nil, config, "采购单")
	if node.Score <= without {
		t.Fatalf("a row containing a spelling should score above %v, got %v", without, node.Score)
	}
}

// --- helpers ---

func nodeNames(nodes []*interfaces.KnSearchNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.InstanceName)
	}
	return out
}

func containsName(nodes []*interfaces.KnSearchNode, name string) bool {
	for _, n := range nodes {
		if n.InstanceName == name {
			return true
		}
	}
	return false
}

// A row only a spelling found has no recall score to win a tie with; one the question found too
// keeps the question's.
func TestFuseByRRFGrouped_SpellingOnlyRowHasNoRecallScore(t *testing.T) {
	withScore := func(name string, score float64) *interfaces.KnSearchNode {
		n := fusionNodes(name)[0]
		n.RecallScore = score
		return n
	}
	outcomes := []channelOutcome{
		{name: channelMatch, nodes: []*interfaces.KnSearchNode{withScore("both", 3)}, scored: true},
		{name: channelSpellingPrefix + "0", spelling: "PO", nodes: []*interfaces.KnSearchNode{withScore("spelled", 40), withScore("both", 50)}, scored: true},
	}
	byName := map[string]*interfaces.KnSearchNode{}
	for _, n := range fuseByRRFGrouped(outcomes, 60, nil) {
		byName[n.InstanceName] = n
	}
	if byName["spelled"].RecallScore != 0 {
		t.Fatalf("spelling-only row kept recall score %v", byName["spelled"].RecallScore)
	}
	if byName["both"].RecallScore != 3 {
		t.Fatalf("row the question found must keep its own recall score, got %v", byName["both"].RecallScore)
	}
}
