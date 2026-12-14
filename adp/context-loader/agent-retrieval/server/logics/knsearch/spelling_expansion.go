// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knsearch

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/spellingsource"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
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
// Without a source, with expansion switched off, or when the question mentions no term, nothing
// here runs and recall sends the queries it always sent.

const (
	defaultMaxSpellings             = 10
	defaultMaxSpellingsPerGroup     = 5
	defaultSpellingQueryConcurrency = 8

	// channelSpellingPrefix names a spelling channel, followed by the spelling's position.
	channelSpellingPrefix = "spelling:"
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
	slots   chan struct{}
	queries atomic.Int64
	failed  atomic.Int64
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

// planSpellings asks the spelling sources which terms the question mentions and chooses the
// spellings to search. It returns nil when there is nothing to expand: no source, expansion off,
// no object type a spelling query could reach, a source that failed, or no term in the question.
func (s *localSearchImpl) planSpellings(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	objectTypes []*interfaces.KnSearchObjectType,
	config *interfaces.KnSearchSemanticInstanceRetrievalConfig,
) *spellingPlan {
	if config == nil || !boolValue(config.SpellingExpansion) || !boolValue(config.EnableRRFFusion) {
		// The single-query escape hatch has no channels to fuse a spelling query with.
		return nil
	}
	providers := spellingsource.Active()
	if len(providers) == 0 || strings.TrimSpace(req.Query) == "" {
		return nil
	}
	if !anyMatchField(objectTypes) {
		return nil
	}

	started := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, s.schemaReadTimeout())
	defer cancel()
	var groups []spellingsource.Group
	for _, p := range providers {
		found, err := p.Source.Groups(lookupCtx, spellingsource.Request{KnID: req.KnID, Query: req.Query})
		if err != nil {
			s.logger.WithContext(ctx).Warnf("[SpellingExpansion] source %s unavailable, not expanding with it: %v", p.Key, err)
			continue
		}
		groups = append(groups, found...)
	}
	lookup := time.Since(started)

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
	s.logger.WithContext(ctx).Infof(
		"[SpellingExpansion] kn_id=%s spellings=%q omitted=%d operation=%s lookup_ms=%d",
		req.KnID, spellings, omitted, op, lookup.Milliseconds())
	return plan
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
	chinese := containsHan(query)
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
		if chinese {
			parts = append(parts, g.Matched+" 又称 "+strings.Join(others, "、"))
		} else {
			parts = append(parts, g.Matched+", also called "+strings.Join(others, ", "))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	if chinese {
		return "（" + strings.Join(parts, "；") + "）"
	}
	return " (" + strings.Join(parts, "; ") + ")"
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
		Groups:           p.groups,
		Operation:        string(p.operation),
		OmittedSpellings: p.omitted,
		ExtraQueries:     int(p.queries.Load()),
		FailedQueries:    int(p.failed.Load()),
		LookupMs:         p.lookup.Milliseconds(),
		ElapsedMs:        elapsed.Milliseconds(),
	}
}

// fetchSpellingChannel runs one spelling query within the request's bound. When match_phrase is
// refused (a connector may accept it only once per condition), the query is repeated once with
// match rather than losing the spelling for the object type.
func (s *localSearchImpl) fetchSpellingChannel(
	ctx context.Context,
	req *interfaces.KnSearchLocalRequest,
	objType *interfaces.KnSearchObjectType,
	config *interfaces.KnSearchSemanticInstanceRetrievalConfig,
	searchable []searchableField,
	plan *spellingPlan,
	ch retrievalChannel,
) channelOutcome {
	select {
	case plan.slots <- struct{}{}:
	case <-ctx.Done():
		return channelOutcome{name: ch.name, spelling: ch.spelling, err: ctx.Err()}
	}
	defer func() { <-plan.slots }()

	plan.queries.Add(1)
	out := s.fetchChannel(ctx, req, objType, config, ch)
	if out.err != nil && !isAuthorizationError(out.err) && plan.operation == interfaces.KnOperationTypeMatchPhrase {
		s.logger.WithContext(ctx).Warnf("[SpellingExpansion] %s refused for %s on %s, retrying with match: %v",
			plan.operation, ch.spelling, objType.ConceptID, out.err)
		retry := ch
		retry.cond = buildTextCondition(ch.spelling, searchable, config, interfaces.KnOperationTypeMatch)
		plan.queries.Add(1)
		out = s.fetchChannel(ctx, req, objType, config, retry)
	}
	if out.err != nil {
		plan.failed.Add(1)
	}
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
// row scores once per fusion group, at the best rank it reached in any channel of the group. The
// top of each spelling channel ties at the top of the full-text group, which interleaves the
// spellings much as taking turns would. The anchors are unchanged: 1.0 for first in one group, 2.0
// for first in both.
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
		for rank, node := range o.nodes {
			key := instanceKey(node)
			if key == "" {
				key = fmt.Sprintf("%s|anon:%s:%d", node.ObjectTypeID, o.name, rank)
			}
			e, ok := byKey[key]
			if !ok {
				e = &entry{node: node, best: map[string]int{}}
				byKey[key] = e
				order = append(order, key)
			} else if node.RecallScore > e.node.RecallScore && !isSpellingChannel(o.name) {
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
