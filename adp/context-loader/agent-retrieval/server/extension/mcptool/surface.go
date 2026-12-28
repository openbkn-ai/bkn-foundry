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
// effective locale and returns the complete text, except CompactEdits.
type Instructions struct {
	Capability string
	MinEdition licverify.Edition

	Full            func(locale string) string
	Compact         func(locale string) string
	UnknownToolHint func(locale string) string
	// CompactEdits returns the short wording of one tool on the compact
	// profile, by the path it replaces: "description", or a path under
	// input_schema; nil removes the value. It adds to the core's own edits and
	// wins over them, and covers the tools and parameters the core does not
	// know.
	CompactEdits func(locale, tool string) map[string]any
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

// InfoExtension adds top-level fields to the GET /mcp/info document while the
// licence covers MinEdition. Fields receives the endpoint and the effective
// locale the document describes and returns the fields to add; it must not
// build the info document itself (use the base builder for that), since the
// extension runs inside it.
type InfoExtension struct {
	Capability string
	MinEdition licverify.Edition

	Fields func(endpoint, locale string) map[string]any
}

// Allowed reports whether the licence in force covers the extension.
func (i InfoExtension) Allowed() bool { return entitlement.AtLeast(i.MinEdition) }

var infoExtension = socket.New[InfoExtension]("mcptool info")

// SetInfoExtension registers the info extension. There is one slot.
func SetInfoExtension(i InfoExtension) {
	if i.Capability == "" || i.Fields == nil {
		panic("mcptool: SetInfoExtension needs a Capability and Fields")
	}
	infoExtension.Add("info", i.Capability, i.MinEdition, i)
}

// InfoExtensionFields returns the extra /mcp/info fields, nil when there is no
// extension or the licence does not cover it.
func InfoExtensionFields(endpoint, locale string) map[string]any {
	e, ok := infoExtension.Get("info")
	if !ok || !e.Allowed() {
		return nil
	}
	return e.Fields(endpoint, locale)
}
