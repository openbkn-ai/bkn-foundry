// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package spellingsource

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

type nopSource struct{}

func (nopSource) Groups(context.Context, Request) ([]Group, error) { return nil, nil }

func TestActiveFollowsTheLicence(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	Register(Provider{Key: "glossary", Capability: "probe", MinEdition: licverify.EditionProfessional, Source: nopSource{}})
	entitlement.Freeze()

	if len(Active()) != 0 {
		t.Fatal("an unlicensed source is active")
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionProfessional))
	if active := Active(); len(active) != 1 || active[0].Key != "glossary" {
		t.Fatalf("a licensed source is not active: %+v", active)
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if len(Active()) != 0 {
		t.Fatal("a revoked licence left the source active")
	}
}

func TestNothingRegisteredMeansNoSource(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	if Active() != nil {
		t.Fatal("an empty socket listed a source")
	}
}

func TestRegisterRejectsAProviderWithoutASource(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	defer func() {
		if recover() == nil {
			t.Fatal("registering a provider without a source did not panic")
		}
	}()
	Register(Provider{Key: "glossary", Capability: "probe", MinEdition: licverify.EditionProfessional})
}
