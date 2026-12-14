// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package spellingsource

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

// ResetForTest empties the socket and reinstalls g as the licence gate,
// unfreezing the assembly registry. Panics outside a test binary.
func ResetForTest(g entitlement.Gate) {
	if !testing.Testing() {
		panic("spellingsource: ResetForTest is test-only and must never run in a production binary")
	}
	providers.ResetForTest()
	entitlement.SetGateForTest(g)
}
