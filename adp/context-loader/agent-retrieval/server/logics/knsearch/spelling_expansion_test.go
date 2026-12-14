// Copyright openbkn.ai
//
// Licensed under the OpenBKN License.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/spellingsource"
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

// A connector that refuses match_phrase still gets the spelling, as match.
func TestSpellingExpansion_PhraseRefusedRetriesWithMatch(t *testing.T) {
	withSpellingSource(t, licverify.EditionProfessional, poSource())
	refusing := func(req *interfaces.QueryObjectInstancesReq) (*interfaces.QueryObjectInstancesResp, error) {
		if _, op := spellingOf(req.Cond, poQuery); op == interfaces.KnOperationTypeMatchPhrase {
			return nil, errors.New("unsupported operation match_phrase")
		}
		return poRecall(req)
	}
	result, mockQuery := runRecall(t, refusing, nil)
	if result.Expansion.ExtraQueries != 16 || result.Expansion.FailedQueries != 0 {
		t.Fatalf("expected 8 refused + 8 retried queries and no failure, got %+v", result.Expansion)
	}
	if mockQuery.calls() != 4+16 {
		t.Fatalf("expected 20 queries, got %d", mockQuery.calls())
	}
	if !containsName(result.Nodes, "ot_a-采购单") {
		t.Fatalf("the retried spelling found nothing: %v", nodeNames(result.Nodes))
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
	if !containsName(result.Nodes, "ot_a-match") {
		t.Fatalf("a failed spelling lost the question's own rows: %v", nodeNames(result.Nodes))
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
	// "both" is first for knn; its best full-text rank is 2nd (rank 1): 1.0 + 61/62.
	want := map[string]float64{"text": 1.0, "spelled": 1.0, "both": 1.0 + 61.0/62.0}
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
