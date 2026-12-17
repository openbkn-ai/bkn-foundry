// Copyright openbkn.ai
//
// Licensed under the OpenBKN License.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/spellingsource"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/licverify"
)

// A question that names a term by another spelling recalls object types by the term's standard
// name too (#3011): measured on the joint evaluation, "PO 里还有哪些没到货" selected no purchase
// order type, and a bare "PO" selected no object type at all.

func TestConceptRecallQuery(t *testing.T) {
	group := func(matched, standard string) spellingsource.Group {
		return spellingsource.Group{Matched: matched, Standard: standard}
	}
	tests := []struct {
		name   string
		query  string
		groups []spellingsource.Group
		want   string
	}{
		{"no lookup leaves the question", "PO 的状态", nil, "PO 的状态"},
		{"an alias adds the standard name", "PO 的状态", []spellingsource.Group{group("PO", "采购订单")}, "PO 的状态 采购订单"},
		{"a bare alias adds the standard name", "PO", []spellingsource.Group{group("PO", "采购订单")}, "PO 采购订单"},
		{"the standard name asked as is", "采购订单的状态", []spellingsource.Group{group("采购订单", "采购订单")}, "采购订单的状态"},
		{"a standard name the question also holds", "PO 也就是采购订单", []spellingsource.Group{group("PO", "采购订单")}, "PO 也就是采购订单"},
		{"held ignoring case and spaces", "status of purchase  order PO", []spellingsource.Group{group("PO", "Purchase Order")}, "status of purchase  order PO"},
		{"two terms add both, in order", "PO 和 RMA", []spellingsource.Group{group("PO", "采购订单"), group("RMA", "退货授权")}, "PO 和 RMA 采购订单 退货授权"},
		{"a standard name two terms share is added once", "PO 和采购单", []spellingsource.Group{group("PO", "采购订单"), group("采购单", "采购订单")}, "PO 和采购单 采购订单"},
		{"a term without a standard name adds nothing", "PO 的状态", []spellingsource.Group{group("PO", " ")}, "PO 的状态"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lk *spellingLookup
			if tt.groups != nil {
				lk = &spellingLookup{groups: tt.groups}
			}
			if got := conceptRecallQuery(tt.query, lk); got != tt.want {
				t.Fatalf("conceptRecallQuery(%q) = %q, want %q", tt.query, got, tt.want)
			}
		})
	}
}

// A lookup belongs to the request it was made for: a search sharing the context with another
// question does not inherit its terms.
func TestSpellingLookupFor_OnlyTheRequestItWasMadeFor(t *testing.T) {
	lk := &spellingLookup{knID: "kn1", query: "PO 的状态"}
	ctx := withSpellingLookup(context.Background(), lk)
	if got := spellingLookupFor(ctx, &interfaces.KnSearchLocalRequest{KnID: "kn1", Query: "PO 的状态"}); got != lk {
		t.Fatalf("expected the request's own lookup, got %+v", got)
	}
	for _, req := range []*interfaces.KnSearchLocalRequest{
		{KnID: "kn1", Query: "供应商"},
		{KnID: "kn2", Query: "PO 的状态"},
	} {
		if got := spellingLookupFor(ctx, req); got != nil {
			t.Fatalf("request %+v took another request's lookup", req)
		}
	}
	if withSpellingLookup(context.Background(), nil).Value(spellingLookupKey{}) != nil {
		t.Fatal("a nil lookup must not be stored")
	}
}

// conceptSearch runs a whole search against the mock network and reports what concept recall
// and the reranker were asked.
type conceptSearch struct {
	backend       *mockBknBackend
	resp          *interfaces.KnSearchLocalResponse
	rerankQueries []string
}

func runConceptSearch(t *testing.T, req *interfaces.KnSearchLocalRequest) *conceptSearch {
	t.Helper()
	backend := &mockBknBackend{networkDetail: createMockNetworkDetail(3, 3, 1)}
	var mu sync.Mutex
	run := &conceptSearch{backend: backend}
	rerank := &mockRerankClient{rerankFunc: func(query string, documents []string, _ string) (*interfaces.RerankResp, error) {
		mu.Lock()
		run.rerankQueries = append(run.rerankQueries, query)
		mu.Unlock()
		resp := &interfaces.RerankResp{}
		for i := range documents {
			resp.Results = append(resp.Results, interfaces.RerankResult{Index: i, RelevanceScore: 0.5})
		}
		return resp, nil
	}}
	svc := &localSearchImpl{
		logger:        &mockLogger{},
		bknBackend:    backend,
		ontologyQuery: &mockOntologyQuery{instancesFunc: poRecall},
		authorizer:    allowAllQueryCandidateAuthorizer{},
		rerankClient:  rerank,
	}
	resp, err := svc.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	run.resp = resp
	return run
}

// recalledWith returns the text a concept search sent, after checking both channels carry it.
func recalledWith(t *testing.T, req *interfaces.QueryConceptsReq) string {
	t.Helper()
	if req == nil || req.Cond == nil || len(req.Cond.SubConditions) != 2 {
		t.Fatalf("unexpected concept search %+v", req)
	}
	knn, _ := req.Cond.SubConditions[0].Value.(string)
	match, _ := req.Cond.SubConditions[1].Value.(string)
	if knn != match {
		t.Fatalf("knn searched %q but match searched %q", knn, match)
	}
	return knn
}

func assertConceptRecall(t *testing.T, run *conceptSearch, want string) {
	t.Helper()
	if got := recalledWith(t, run.backend.objectTypesReq); got != want {
		t.Fatalf("object types recalled with %q, want %q", got, want)
	}
	if got := recalledWith(t, run.backend.relationTypesReq); got != want {
		t.Fatalf("relation types recalled with %q, want %q", got, want)
	}
}

func TestSearch_AliasRecallsObjectTypesByStandardName(t *testing.T) {
	src := poSource()
	withSpellingSource(t, licverify.EditionProfessional, src)

	run := runConceptSearch(t, &interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery, EnableRerank: true})

	assertConceptRecall(t, run, poQuery+" 采购订单")
	reranked := false
	for _, q := range run.rerankQueries {
		if q == poQuery+" 采购订单" {
			reranked = true
		}
	}
	if !reranked {
		t.Fatalf("concept ranking did not read the standard name; rerank queries %q", run.rerankQueries)
	}
	// One lookup serves the whole search: instance recall expands with the answer concept
	// recall used, instead of asking the source again.
	if len(src.asked) != 1 {
		t.Fatalf("the spelling source was asked %d times, want once", len(src.asked))
	}
	if run.resp.Expansion == nil || len(run.resp.Expansion.Groups) != 1 {
		t.Fatalf("instance recall lost the expansion: %+v", run.resp.Expansion)
	}
}

func TestSearch_ConceptRecallAsAskedWithoutAnAlias(t *testing.T) {
	standard := &fakeSpellingSource{groups: []spellingsource.Group{
		{Matched: "采购订单", Standard: "采购订单", Spellings: []string{"PO", "采购单"}},
	}}
	noTerm := &fakeSpellingSource{}
	failing := &fakeSpellingSource{err: errors.New("glossary down")}
	offConfig := &interfaces.KnSearchRetrievalConfig{
		SemanticInstanceRetrieval: &interfaces.KnSearchSemanticInstanceRetrievalConfig{SpellingExpansion: boolPtr(false)},
	}

	tests := []struct {
		name      string
		edition   licverify.Edition
		src       *fakeSpellingSource
		req       *interfaces.KnSearchLocalRequest
		wantAsked int
	}{
		{"the standard name", licverify.EditionProfessional, standard,
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: "采购订单的状态"}, 1},
		{"no term in the question", licverify.EditionProfessional, noTerm,
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery}, 1},
		{"a source that failed", licverify.EditionProfessional, failing,
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery}, 1},
		{"search_schema", licverify.EditionProfessional, poSource(),
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery, OnlySchema: true}, 0},
		{"spelling_expansion=false", licverify.EditionProfessional, poSource(),
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery, RetrievalConfig: offConfig}, 0},
		{"a licence without the source", licverify.EditionCommunity, poSource(),
			&interfaces.KnSearchLocalRequest{KnID: "kn1", Query: poQuery}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withSpellingSource(t, tt.edition, tt.src)
			run := runConceptSearch(t, tt.req)
			assertConceptRecall(t, run, tt.req.Query)
			if len(tt.src.asked) != tt.wantAsked {
				t.Fatalf("the spelling source was asked %d times, want %d", len(tt.src.asked), tt.wantAsked)
			}
		})
	}
}
