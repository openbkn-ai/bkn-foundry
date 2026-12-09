// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package conceptkind

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// ResetForTest empties the socket and reinstalls g as the licence gate,
// unfreezing the assembly registry. Panics outside a test binary.
func ResetForTest(g entitlement.Gate) {
	if !testing.Testing() {
		panic("conceptkind: ResetForTest is test-only and must never run in a production binary")
	}
	kinds.ResetForTest()
	interfaces.ResetLeadExtraKeysForTest()
	entitlement.SetGateForTest(g)
}
