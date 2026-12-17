// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/spellingsource"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/locale"
)

// Expansion by spellings (#3011).
//
// A question that writes a term one way should also find the rows that write it another way: PO
// and 采购订单, MRI and 磁共振. A registered spelling source says which terms the question mentions
// and how else each is written. Instance recall then sends, for every object type with a full-text
// field, one more query per spelling, whose value is that spelling alone - never several spellings
// joined into one query, which measured worse (recall 0.867 against 1.0 for one query each). The
// spelling queries and the question's own full-text query are fused as one channel, so expanding a
// question never lets one object type outscore the others by the number of queries it received.
//
// Instance recall only searches the object types concept recall chose, and concept recall reads
// the question's words: a question that says PO, or only PO, chose no purchase order type and the
// spellings had nowhere to go. So a search that recalls instances looks the terms up first, and
// concept recall also searches the standard name of each term the question spells otherwise
// (conceptRecallQuery). The same lookup then plans the spellings; it is made once per search.
//
// Without a source, with expansion switched off, with enable_rrf_fusion=false, or when the question
// mentions no term, nothing here runs and recall sends the queries it always sent.
//
// Expansion must not cost a question asked with the standard name what it found before: a spelling
// channel ranks one place below the question's own full-text channel, and every object type keeps
// at least half of its rows for what the question's own queries found (keepOriginalShare). The
// spelling queries of a request share one deadline; what has not answered by then is left out.

const (
	defaultMaxSpellings             = 10
	defaultMaxSpellingsPerGroup     = 5
	defaultSpellingQueryConcurrency = 8
	defaultSpellingLookupTimeout    = time.Second
	defaultSpellingQueryBudget      = 3 * time.Second

	// channelSpellingPrefix names a spelling channel, followed by the spelling's position.
	channelSpellingPrefix = "spelling:"

	// spellingRankOffset moves every row of a spelling channel down this many places before fusion,
	// so a spelling's first row ranks with the question's own second row instead of tying its first.
	spellingRankOffset = 1
)

// spellingPlan is the expansion of one request: the spellings to search and what it cost.
// It is shared by every object type of the request.
type spellingPlan struct {
	spellings []string
	groups    []*interfaces.KnSearchSpellingGroup
	omitted   int
	operation interfaces.KnOperationType
	// rerankHint is appended to the question the reranker reads, so that a row written with
	// another spelling is not judged unrelated for not sharing the question's words.
	rerankHint string
	lookup     time.Duration

	// slots bounds the spelling queries of the request, across object types.
	slots chan struct{}
	// deadline ends every spelling query of the request; the zero time sets none.
	deadline time.Time

	queries    atomic.Int64
	failed     atomic.Int64
	unfinished atomic.Int64

	// failedSet holds the spellings with a query that failed, on any object type.
	failedMu  sync.Mutex
	failedSet map[string]bool

	// fallback holds the object types whose connector refused the operation: their remaining
	// spelling queries use match.
	fallbackMu    sync.Mutex
	fallback      map[string]bool
	fallbackOrder []string
}

// normalizeSpellingOperation accepts the two full-text operators a spelling channel may use.
func normalizeSpellingOperation(op string) string {
	switch interfaces.KnOperationType(strings.ToLower(strings.TrimSpace(op))) {
	case interfaces.KnOperationTypeMatchPhrase:
		return string(interfaces.KnOperationTypeMatchPhrase)
	case interfaces.KnOperationTypeMatch:
		return string(interfaces.KnOperationTypeMatch)
	default:
		return ""
	}
}

// spellingLookup is what the spelling sources said about one question. A search looks the
// question up once and uses the answer twice: concept recall searches the standard names of the
// terms it mentions, and instance recall searches all their spellings.
type spellingLookup struct {
	knID   string
	query  string
	groups []spellingsource.Group
	took   time.Duration
}

type spellingLookupKey struct{}

// withSpellingLookup carries a lookup to the steps of the search that asked for it.
func withSpellingLookup(ctx context.Context, lk *spellingLookup) context.Context {
	if lk == nil {
		return ctx
	}
	return context.WithValue(ctx, spellingLookupKey{}, lk)
}

// spellingLookupFor returns the lookup made for this request, or nil. A lookup made for another
// question - an outer search sharing the context - is not this request's.
func spellingLookupFor(ctx context.Context, req *interfaces.KnSearchLocalRequest) *spellingLookup {
	lk, _ := ctx.Value(spellingLookupKey{}).(*spellingLookup)
	if lk == nil || req == nil || lk.knID != req.KnID || lk.query != req.Query {
		return nil
	}
	return lk
}

// spellingExpansionOn reports whether a request may be expanded at all.
func spellingExpansionOn(req *interfaces.KnSearchLocalRequest, config *interfaces.KnSearchSemanticInstanceRetrievalConfig) bool {
	if config == nil || !boolValue(config.SpellingExpansion) || !boolValue(config.EnableRRFFusion) {
		// The single-query escape hatch has no channels to fuse a spelling query with.
		return false
	}
	return len(spellingsource.Active()) > 0 && strings.TrimSpace(req.Query) != ""
}

// lookupSpellings asks the spelling sources which terms the question mentions. It returns nil
// when expansion cannot run for the request; a source that fails is left out, not fatal.
func (s *localSearchImpl) lookupSpellings(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	config *interfaces.KnSearchSemanticInstanceRetrievalConfig,
) *spellingLookup {
	if !spellingExpansionOn(req, config) {
		return nil
	}
	started := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, s.spellingLookupTimeout())
	defer cancel()
	var groups []spellingsource.Group
	for _, p := range spellingsource.Active() {
		found, err := p.Source.Groups(lookupCtx, spellingsource.Request{KnID: req.KnID, Query: req.Query})
		if err != nil {
			s.logger.WithContext(ctx).Warnf("[SpellingExpansion] source %s unavailable, not expanding with it: %v", p.Key, err)
			continue
		}
		groups = append(groups, found...)
	}
	return &spellingLookup{knID: req.KnID, query: req.Query, groups: groups, took: time.Since(started)}
}

// conceptRecallQuery is the question concept recall searches with. A question that names a term
// by another spelling (PO for 采购订单) finds the object type only when the type's name or comment
// happens to use that spelling, so the standard name of each such term is added to the question.
// A question that already holds every standard name is searched exactly as asked.
func conceptRecallQuery(query string, lk *spellingLookup) string {
	if lk == nil {
		return query
	}
	asked := spellingKey(query)
	seen := map[string]bool{}
	var standards []string
	for _, g := range lk.groups {
		standard := strings.TrimSpace(g.Standard)
		key := spellingKey(standard)
		if key == "" || seen[key] || strings.Contains(asked, key) {
			continue
		}
		seen[key] = true
		standards = append(standards, standard)
	}
	if len(standards) == 0 {
		return query
	}
	return query + " " + strings.Join(standards, " ")
}

// planSpellings chooses the spellings to search, from the lookup the search already made or, for
// a caller that made none, from its own. It returns nil when there is nothing to expand: no
// source, expansion off, no object type a spelling query could reach, a source that failed, or no
// term in the question.
func (s *localSearchImpl) planSpellings(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	objectTypes []*interfaces.KnSearchObjectType,
	config *interfaces.KnSearchSemanticInstanceRetrievalConfig,
) *spellingPlan {
	if !spellingExpansionOn(req, config) || !anyMatchField(objectTypes) {
		return nil
	}
	lk := spellingLookupFor(ctx, req)
	if lk == nil {
		lk = s.lookupSpellings(ctx, req, config)
	}
	if lk == nil {
		return nil
	}
	groups, lookup := lk.groups, lk.took

	perGroup := config.MaxSpellingsPerGroup
	if perGroup <= 0 {
		perGroup = defaultMaxSpellingsPerGroup
	}
	total := config.MaxSpellings
	if total <= 0 {
		total = defaultMaxSpellings
	}
	spellings, chosen, omitted := selectSpellings(groups, perGroup, total)
	if len(spellings) == 0 {
		return nil
	}
	concurrency := config.SpellingQueryConcurrency
	if concurrency <= 0 {
		concurrency = defaultSpellingQueryConcurrency
	}
	op := interfaces.KnOperationType(normalizeSpellingOperation(config.SpellingMatchOperation))
	if op == "" {
		op = interfaces.KnOperationTypeMatchPhrase
	}
	plan := &spellingPlan{
		spellings:  spellings,
		groups:     chosen,
		omitted:    omitted,
		operation:  op,
		rerankHint: rerankHint(req.Query, chosen),
		lookup:     lookup,
		slots:      make(chan struct{}, concurrency),
	}
	budget := s.spellingQueryBudget()
	if budget > 0 {
		plan.deadline = time.Now().Add(budget)
	}
	s.logger.WithContext(ctx).Infof(
		"[SpellingExpansion] kn_id=%s spellings=%q omitted=%d operation=%s lookup_ms=%d budget_ms=%d",
		req.KnID, spellings, omitted, op, lookup.Milliseconds(), budget.Milliseconds())
	return plan
}

// spellingLookupTimeout bounds the spelling sources' answer. It is short and its own: the
// lookup runs before any object type is queried, so every instance search waits for it.
func (s *localSearchImpl) spellingLookupTimeout() time.Duration {
	if s.config != nil && s.config.InstanceSearchConfig.SpellingLookupTimeoutMS > 0 {
		return time.Duration(s.config.InstanceSearchConfig.SpellingLookupTimeoutMS) * time.Millisecond
	}
	return defaultSpellingLookupTimeout
}

// spellingQueryBudget is how long the spelling queries of one request may take together, from the
// moment they are planned. A negative setting turns the bound off.
func (s *localSearchImpl) spellingQueryBudget() time.Duration {
	if s.config != nil {
		switch ms := s.config.InstanceSearchConfig.SpellingQueryBudgetMS; {
		case ms > 0:
			return time.Duration(ms) * time.Millisecond
		case ms < 0:
			return 0
		}
	}
	return defaultSpellingQueryBudget
}

// anyMatchField reports whether some object type has a full-text field a spelling query can use.
func anyMatchField(objectTypes []*interfaces.KnSearchObjectType) bool {
	for _, objType := range objectTypes {
		for _, f := range findSemanticSearchableFields(objType) {
			if f.HasMatch {
				return true
			}
		}
	}
	return false
}

// selectSpellings chooses which spellings to search, and lists them per term for the answer.
//
// Each term offers its standard name, then the spelling the question used, then its other
// spellings. The spelling the question used gets its own query because a short spelling inside a
// whole sentence is outweighed by the sentence's other words (measured in #2961: MRI recalled 0.4,
// RMA 0.8, BOM 0.5 from the sentence alone).
//
// Terms take turns: every term's standard name, then every term's question spelling, then the
// rest in rank order. Taken term by term, the first term of a question with three terms could use
// up the whole budget. A spelling of one character is never searched - as a phrase it matches any
// value holding that character - and a spelling two terms share is searched once.
func selectSpellings(groups []spellingsource.Group, perGroup, total int) ([]string, []*interfaces.KnSearchSpellingGroup, int) {
	type candidateList struct {
		group      *interfaces.KnSearchSpellingGroup
		candidates []string
	}
	lists := make([]*candidateList, 0, len(groups))
	for _, g := range groups {
		standard := strings.TrimSpace(g.Standard)
		matched := strings.TrimSpace(g.Matched)
		if standard == "" {
			standard = matched
		}
		if standard == "" {
			continue
		}
		seen := map[string]bool{}
		var candidates []string
		for _, sp := range append([]string{standard, matched}, g.Spellings...) {
			sp = strings.TrimSpace(sp)
			key := spellingKey(sp)
			if key == "" || seen[key] || utf8.RuneCountInString(sp) < 2 {
				continue
			}
			seen[key] = true
			candidates = append(candidates, sp)
		}
		if len(candidates) == 0 {
			continue
		}
		lists = append(lists, &candidateList{
			group:      &interfaces.KnSearchSpellingGroup{Matched: matched, Standard: standard},
			candidates: candidates,
		})
	}

	var spellings []string
	queried := map[string]bool{}
	omitted := 0
	for pos := 0; ; pos++ {
		more := false
		for _, l := range lists {
			if pos >= len(l.candidates) {
				continue
			}
			more = true
			sp := l.candidates[pos]
			key := spellingKey(sp)
			switch {
			case len(l.group.Spellings) >= perGroup:
				omitted++
			case queried[key]:
				// Another term already searches it; it still belongs to this one.
				l.group.Spellings = append(l.group.Spellings, sp)
			case len(spellings) >= total:
				omitted++
			default:
				queried[key] = true
				spellings = append(spellings, sp)
				l.group.Spellings = append(l.group.Spellings, sp)
			}
		}
		if !more {
			break
		}
	}

	chosen := make([]*interfaces.KnSearchSpellingGroup, 0, len(lists))
	for _, l := range lists {
		if len(l.group.Spellings) > 0 {
			chosen = append(chosen, l.group)
		}
	}
	return spellings, chosen, omitted
}

// spellingKey compares spellings ignoring case and runs of white space.
func spellingKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// rerankHint writes the terms of an expansion as the reranker should read them: (PO 又称 采购订单、
// 采购单), or (PO, also called Purchase Order) for a question without Chinese.
func rerankHint(query string, groups []*interfaces.KnSearchSpellingGroup) string {
	words := locale.SpellingHintEnUS
	if containsHan(query) {
		words = locale.SpellingHintZhCN
	}
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		others := make([]string, 0, len(g.Spellings))
		for _, sp := range g.Spellings {
			if spellingKey(sp) != spellingKey(g.Matched) {
				others = append(others, sp)
			}
		}
		if len(others) == 0 || g.Matched == "" {
			continue
		}
		parts = append(parts, g.Matched+words.AlsoCalled+strings.Join(others, words.BetweenNames))
	}
	if len(parts) == 0 {
		return ""
	}
	return words.Open + strings.Join(parts, words.BetweenEntries) + words.Close
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// rerankQuery is the question as the reranker reads it.
func (p *spellingPlan) rerankQuery(query string) string {
	if p == nil || p.rerankHint == "" {
		return query
	}
	return query + p.rerankHint
}

// fallbackTexts are the texts the local fallback scorer compares a row with: the question, and the
// spellings searched for it, so that a row a spelling found does not score 0 for not containing
// the question.
func (p *spellingPlan) fallbackTexts() []string {
	if p == nil {
		return nil
	}
	return p.spellings
}

// channels adds one spelling channel per spelling for an object type.
func (p *spellingPlan) channels(searchable []searchableField, config *interfaces.KnSearchSemanticInstanceRetrievalConfig) []retrievalChannel {
	if p == nil {
		return nil
	}
	out := make([]retrievalChannel, 0, len(p.spellings))
	for i, sp := range p.spellings {
		cond := buildTextCondition(sp, searchable, config, p.operation)
		if cond == nil {
			// No full-text field: no spelling channel reaches this object type.
			return nil
		}
		out = append(out, retrievalChannel{
			name:     fmt.Sprintf("%s%d", channelSpellingPrefix, i),
			cond:     cond,
			spelling: sp,
		})
	}
	return out
}

// report is the expansion as the answer carries it.
func (p *spellingPlan) report(elapsed time.Duration) *interfaces.KnSearchSpellingExpansion {
	if p == nil {
		return nil
	}
	return &interfaces.KnSearchSpellingExpansion{
		Groups:              p.groups,
		Operation:           string(p.operation),
		OmittedSpellings:    p.omitted,
		ExtraQueries:        int(p.queries.Load()),
		FailedQueries:       int(p.failed.Load()),
		FailedSpellings:     p.failedSpellings(),
		UnfinishedQueries:   int(p.unfinished.Load()),
		FallbackObjectTypes: p.fallbackObjectTypes(),
		LookupMs:            p.lookup.Milliseconds(),
		ElapsedMs:           elapsed.Milliseconds(),
	}
}

// fetchSpellingChannel runs one spelling query within the request's bound and deadline.
//
// When the connector refuses match_phrase for an object type (a 400-class answer: the operator is
// not supported, or not in this combination), the query is repeated once with match rather than
// losing the spelling there, and the object type's later spelling queries use match directly. Any
// other failure is not retried. A query cut off by the deadline, or by the request ending, counts as
// unfinished rather than failed, and is not retried either.
func (s *localSearchImpl) fetchSpellingChannel(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	objType *interfaces.KnSearchObjectType,
	config *interfaces.KnSearchSemanticInstanceRetrievalConfig,
	searchable []searchableField,
	plan *spellingPlan,
	ch retrievalChannel,
) channelOutcome {
	if !plan.deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, plan.deadline)
		defer cancel()
	}
	select {
	case plan.slots <- struct{}{}:
	case <-ctx.Done():
		plan.unfinished.Add(1)
		return channelOutcome{name: ch.name, spelling: ch.spelling, err: ctx.Err()}
	}
	defer func() { <-plan.slots }()

	op := plan.operation
	if plan.fellBack(objType.ConceptID) {
		op = interfaces.KnOperationTypeMatch
		ch.cond = buildTextCondition(ch.spelling, searchable, config, op)
	}
	plan.queries.Add(1)
	out := s.fetchChannel(ctx, req, objType, config, ch)
	if out.err != nil && ctx.Err() == nil && op == interfaces.KnOperationTypeMatchPhrase && operationRefused(out.err) {
		s.logger.WithContext(ctx).Warnf("[SpellingExpansion] %s refused on %s, its spelling queries use match: %v",
			op, objType.ConceptID, out.err)
		plan.fallBack(objType.ConceptID)
		retry := ch
		retry.cond = buildTextCondition(ch.spelling, searchable, config, interfaces.KnOperationTypeMatch)
		plan.queries.Add(1)
		out = s.fetchChannel(ctx, req, objType, config, retry)
	}
	switch {
	case out.err == nil:
	case ctx.Err() != nil:
		plan.unfinished.Add(1)
	default:
		plan.fail(ch.spelling)
	}
	return out
}

// fail counts one failed query of a spelling.
func (p *spellingPlan) fail(spelling string) {
	p.failed.Add(1)
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	if p.failedSet == nil {
		p.failedSet = map[string]bool{}
	}
	p.failedSet[spelling] = true
}

// failedSpellings lists the spellings with a failed query, in the order they were chosen.
func (p *spellingPlan) failedSpellings() []string {
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	var out []string
	for _, sp := range p.spellings {
		if p.failedSet[sp] {
			out = append(out, sp)
		}
	}
	return out
}

// endsRequest reports a channel failure that fails the whole request rather than losing that
// channel: an authorization failure. A spelling query answered 503 is not one - it is an extra
// query, and the answer stands without it. The question's own queries keep 503 as such a failure.
func endsRequest(o channelOutcome) bool {
	if !isAuthorizationError(o.err) {
		return false
	}
	status, _ := infraErr.HTTPStatus(o.err)
	return o.spelling == "" || status != http.StatusServiceUnavailable
}

// operationRefused reports a downstream answer that rejects the query itself - 400 or 422, or 501
// for an operator the connector does not implement - as opposed to a failure of the service, of
// permission, or of time.
func operationRefused(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	status, ok := infraErr.HTTPStatus(err)
	if !ok {
		return false
	}
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

// fellBack reports whether an object type's spelling queries use match after a refusal.
func (p *spellingPlan) fellBack(objectTypeID string) bool {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	return p.fallback[objectTypeID]
}

func (p *spellingPlan) fallBack(objectTypeID string) {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	if p.fallback[objectTypeID] {
		return
	}
	if p.fallback == nil {
		p.fallback = map[string]bool{}
	}
	p.fallback[objectTypeID] = true
	p.fallbackOrder = append(p.fallbackOrder, objectTypeID)
}

func (p *spellingPlan) fallbackObjectTypes() []string {
	p.fallbackMu.Lock()
	defer p.fallbackMu.Unlock()
	if len(p.fallbackOrder) == 0 {
		return nil
	}
	out := append([]string(nil), p.fallbackOrder...)
	sort.Strings(out)
	return out
}

// isSpellingChannel reports whether a channel searches a spelling.
func isSpellingChannel(name string) bool {
	return strings.HasPrefix(name, channelSpellingPrefix)
}

// fusionGroup is the channel a channel's ranks are fused under: the spelling channels count as the
// question's full-text channel.
func fusionGroup(name string) string {
	if isSpellingChannel(name) {
		return channelMatch
	}
	return name
}

// fuseByRRFGrouped is fuseByRRF with the spelling channels folded into the full-text channel.
//
// Summing every channel would reward an object type for the number of spellings it was queried
// with: a row first for three spellings would score 3.0 where the best row of an unexpanded object
// type scores 1.0, and the global ratio filter would then drop the unexpanded object types. So a
// row scores once per fusion group, at the best rank it reached in any channel of the group. A
// spelling channel's rows count spellingRankOffset places lower than they came: the question's own
// first row stays first, and the spellings' first rows interleave just below it, much as taking
// turns would. The anchors are unchanged: 1.0 for first in one group, 2.0 for first in both.
//
// A row only a spelling channel found carries no recall score: that BM25 answered another query
// and says nothing next to the question's own scores, so it must not win a tie against them.
//
// With no spelling channel each group holds one channel and the score is fuseByRRF's.
func fuseByRRFGrouped(outcomes []channelOutcome, k int, weights map[string]float64) []*interfaces.KnSearchNode {
	if len(outcomes) == 0 {
		return nil
	}
	if k <= 0 {
		k = 60
	}

	type entry struct {
		node   *interfaces.KnSearchNode
		best   map[string]int
		groups []string
	}
	byKey := make(map[string]*entry)
	order := make([]string, 0)

	for _, o := range outcomes {
		group := fusionGroup(o.name)
		spelling := isSpellingChannel(o.name)
		offset := 0
		if spelling {
			offset = spellingRankOffset
		}
		for pos, node := range o.nodes {
			rank := pos + offset
			key := instanceKey(node)
			if key == "" {
				key = fmt.Sprintf("%s|anon:%s:%d", node.ObjectTypeID, o.name, pos)
			}
			e, ok := byKey[key]
			switch {
			case !ok:
				e = &entry{node: node, best: map[string]int{}}
				byKey[key] = e
				order = append(order, key)
				if spelling {
					node.RecallScore = 0
				}
			case !spelling && node.RecallScore > e.node.RecallScore:
				e.node.RecallScore = node.RecallScore
			}
			e.node.BM25Score = higherChannelScore(e.node.BM25Score, node.BM25Score)
			e.node.KnnScore = higherChannelScore(e.node.KnnScore, node.KnnScore)
			if best, seen := e.best[group]; !seen {
				e.best[group] = rank
				e.groups = append(e.groups, group)
			} else if rank < best {
				e.best[group] = rank
			}
		}
	}

	fused := make([]*interfaces.KnSearchNode, 0, len(order))
	norm := 2 * float64(k+1)
	for _, key := range order {
		e := byKey[key]
		score := 0.0
		for _, group := range e.groups {
			score += weightOf(weights, group) / float64(k+e.best[group]+1)
		}
		e.node.Score = score * norm
		fused = append(fused, e.node)
	}
	return fused
}

// stampMatchedSpellings records on each row which spellings' queries found it.
func stampMatchedSpellings(outcomes []channelOutcome, nodes []*interfaces.KnSearchNode, order []string) {
	byKey := map[string]map[string]bool{}
	byNode := map[*interfaces.KnSearchNode]map[string]bool{}
	add := func(m map[string]bool, sp string) map[string]bool {
		if m == nil {
			m = map[string]bool{}
		}
		m[sp] = true
		return m
	}
	for _, o := range outcomes {
		if o.spelling == "" {
			continue
		}
		for _, node := range o.nodes {
			if key := instanceKey(node); key != "" {
				byKey[key] = add(byKey[key], o.spelling)
			} else {
				byNode[node] = add(byNode[node], o.spelling)
			}
		}
	}
	if len(byKey) == 0 && len(byNode) == 0 {
		return
	}
	for _, node := range nodes {
		found := byNode[node]
		if key := instanceKey(node); key != "" {
			found = byKey[key]
		}
		if len(found) == 0 {
			continue
		}
		list := make([]string, 0, len(found))
		for _, sp := range order {
			if found[sp] {
				list = append(list, sp)
			}
		}
		node.MatchedSpellings = list
	}
}

// originalRows tells the rows the question's own queries found - knn or full text, whether or not a
// spelling query found them too - from those only a spelling query found.
func originalRows(outcomes []channelOutcome) func(*interfaces.KnSearchNode) bool {
	byKey := map[string]bool{}
	byNode := map[*interfaces.KnSearchNode]bool{}
	for _, o := range outcomes {
		if isSpellingChannel(o.name) {
			continue
		}
		for _, node := range o.nodes {
			if key := instanceKey(node); key != "" {
				byKey[key] = true
			} else {
				byNode[node] = true
			}
		}
	}
	return func(node *interfaces.KnSearchNode) bool {
		if key := instanceKey(node); key != "" {
			return byKey[key]
		}
		return byNode[node]
	}
}

// keepOriginalShare cuts an expanded object type's sorted rows to limit, keeping at least
// ceil(limit/2) of them - or every one, when there are fewer - for rows the question's own queries
// found. Without it, ten spelling channels each placing a first row just below the question's first
// would push the question's own second to fifth rows out of a limit of 5: a question asked with the
// standard name would lose rows it found before expansion. Order is kept; only spelling-only rows
// past their share are skipped.
func keepOriginalShare(nodes []*interfaces.KnSearchNode, limit int, original func(*interfaces.KnSearchNode) bool) []*interfaces.KnSearchNode {
	if limit <= 0 || len(nodes) <= limit {
		return nodes
	}
	originals := 0
	for _, n := range nodes {
		if original(n) {
			originals++
		}
	}
	reserved := min((limit+1)/2, originals)
	others := limit - reserved
	kept := make([]*interfaces.KnSearchNode, 0, limit)
	for _, n := range nodes {
		if len(kept) == limit {
			break
		}
		if !original(n) {
			if others == 0 {
				continue
			}
			others--
		}
		kept = append(kept, n)
	}
	return kept
}
