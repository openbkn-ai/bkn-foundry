// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcptool

import (
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// Instructions replaces the server instructions and the gateway's recovery hint
// while the licence covers MinEdition. Community serves the neutral text; the
// enterprise line serves its own routing guidance. Each function receives the
// effective locale and returns the complete text.
type Instructions struct {
	Capability string
	MinEdition licverify.Edition

	Full            func(locale string) string
	Compact         func(locale string) string
	UnknownToolHint func(locale string) string
}

// Allowed reports whether the licence in force covers the replacement.
func (i Instructions) Allowed() bool { return entitlement.AtLeast(i.MinEdition) }

var instructions = socket.New[Instructions]("mcptool instructions")

// SetInstructions registers the replacement. There is one slot: a second call
// is a duplicate registration and panics like any other socket.
func SetInstructions(i Instructions) {
	if i.Capability == "" {
		panic("mcptool: SetInstructions without a Capability")
	}
	instructions.Add("instructions", i.Capability, i.MinEdition, i)
}

// InstructionsOverride returns the registered replacement, if any.
func InstructionsOverride() (Instructions, bool) { return instructions.Get("instructions") }
