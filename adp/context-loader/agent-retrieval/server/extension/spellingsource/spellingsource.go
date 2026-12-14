// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package spellingsource is the socket extension code plugs a synonym source
// into instance recall (search_instance and kn_search). A source is asked, once
// per request, which terms a question mentions and how else each of them is
// written; instance recall then issues one full-text query per spelling and
// fuses the answers with the question's own channels.
//
// The core owns how spellings are chosen, queried and fused; a source only says
// which groups of spellings mean the same thing. With no source registered, or
// none the licence in force covers, instance recall sends exactly the queries
// it sent before the socket existed.
//
// Nothing here consults the licence at registration time; Active lists, on
// every call, only the sources the licence in force covers, so a binary that is
// linked with an extension but not licensed behaves like one without it.
package spellingsource

import (
	"context"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// Request is what a source is asked.
type Request struct {
	KnID  string
	Query string
}

// Group is one term the question mentions.
type Group struct {
	// Matched is the spelling found in the question.
	Matched string
	// Standard is the term's standard name; it may equal Matched.
	Standard string
	// Spellings are the term's other spellings, in the order the source ranks
	// them. They may repeat Matched or Standard; the core removes duplicates.
	Spellings []string
}

// Source finds the terms a question mentions. An error means the source could
// not answer; the request then goes on without expansion.
type Source interface {
	Groups(ctx context.Context, req Request) ([]Group, error)
}

// Provider is one registered source.
type Provider struct {
	// Key names the source in logs and in the registry.
	Key        string
	Capability string
	MinEdition licverify.Edition
	Source     Source
}

// Allowed reports whether the licence in force covers the source right now.
func (p Provider) Allowed() bool { return entitlement.AtLeast(p.MinEdition) }

var providers = socket.New[Provider]("spellingsource")

// Register adds a source. Assembly time only.
func Register(p Provider) {
	if strings.TrimSpace(p.Key) == "" || p.Source == nil {
		panic("spellingsource: Register needs a Key and a Source")
	}
	providers.Add(p.Key, p.Capability, p.MinEdition, p)
}

// Active lists the registered sources the licence covers, ordered by key.
func Active() []Provider {
	all := providers.All()
	if len(all) == 0 {
		return nil
	}
	out := make([]Provider, 0, len(all))
	for _, p := range all {
		if p.Allowed() {
			out = append(out, p)
		}
	}
	return out
}
