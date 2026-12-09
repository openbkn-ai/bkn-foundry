// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package conceptkind

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

type nopSchema struct{}

func (nopSchema) Resolve(context.Context, SchemaRequest) ([]any, error) { return nil, nil }

func TestActiveFollowsTheLicence(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	Register(Kind{Capability: "probe", MinEdition: licverify.EditionProfessional, Key: "probes", ScopeFlag: "include_probes", Schema: nopSchema{}})
	entitlement.Freeze()

	if len(Active()) != 0 {
		t.Fatal("an unlicensed kind is active")
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	active := Active()
	if len(active) != 1 || active[0].Key != "probes" {
		t.Fatalf("a licensed kind is not active: %+v", active)
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if len(Active()) != 0 {
		t.Fatal("a revoked licence left the kind active")
	}
}

func TestEnabledReadsTheScopeFlag(t *testing.T) {
	k := Kind{ScopeFlag: "include_probes"}
	if !k.Enabled(nil) || !k.Enabled(map[string]bool{"include_other": false}) {
		t.Fatal("a kind is on unless its own flag switches it off")
	}
	if k.Enabled(map[string]bool{"include_probes": false}) {
		t.Fatal("the flag did not switch the kind off")
	}
	if !(Kind{}).Enabled(map[string]bool{"include_probes": false}) {
		t.Fatal("a kind without a flag cannot be switched off")
	}
}

func TestRegisterRejectsAKindWithNothingToDo(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	defer func() {
		if recover() == nil {
			t.Fatal("registering a kind with no provider did not panic")
		}
	}()
	Register(Kind{Capability: "probe", MinEdition: licverify.EditionProfessional, Key: "probes"})
}

func TestRegisterLeadsTheKeyOfALeadingKind(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	Register(Kind{Capability: "probe", MinEdition: licverify.EditionProfessional, Key: "notes", Lead: true, Schema: nopSchema{}})
	Register(Kind{Capability: "probe", MinEdition: licverify.EditionProfessional, Key: "probes", Schema: nopSchema{}})

	resp := interfaces.SearchSchemaResp{Extra: interfaces.ExtraConcepts{"notes": {"n"}, "probes": {"p"}}}
	if lead := resp.TOONLeadKeys(); len(lead) != 1 || lead[0] != "notes" {
		t.Fatalf("lead keys = %v", lead)
	}
}
