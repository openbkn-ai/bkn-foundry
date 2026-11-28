// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package listener

import (
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func nop(interfaces.Logger) http.Handler { return http.NotFoundHandler() }

func TestRegisterAndList(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	if len(Registered()) != 0 {
		t.Fatal("a fresh socket must be empty")
	}
	Register(Spec{Capability: "probe", MinEdition: licverify.EditionProfessional, Name: "zeta", Handler: nop})
	Register(Spec{Capability: "probe", MinEdition: licverify.EditionProfessional, Name: "alpha", Handler: nop})
	got := Registered()
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("listeners: %+v", got)
	}
}

func TestRegisterRejectsBadSpecs(t *testing.T) {
	for name, s := range map[string]Spec{
		"no name":    {Capability: "p", MinEdition: licverify.EditionProfessional, Handler: nop},
		"upper case": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "Sandbox", Handler: nop},
		"too long":   {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "abcdefghijkl", Handler: nop},
		"no handler": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "ok"},
		"underscore": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "a_b", Handler: nop},
	} {
		func() {
			ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: Register did not panic", name)
				}
			}()
			Register(s)
		}()
	}
}
