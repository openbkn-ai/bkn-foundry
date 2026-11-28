// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package bkntrace

import (
	"context"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func resetExtensions(t *testing.T, edition licverify.Edition) {
	t.Helper()
	ResetExtensionsForTest()
	entitlement.SetGateForTest(entitlement.FixedGate(edition))
	t.Cleanup(func() {
		ResetExtensionsForTest()
		entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	})
}

func registerProbeClasses(t *testing.T) {
	t.Helper()
	RegisterRefClass(RefClass{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Type: "probe", Prefix: "probe", Segments: 3, VersionSuffix: true, ConceptKind: "probe_concept"})
	RegisterRefClass(RefClass{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Type: "probe_instance", Prefix: "probe_instance", Segments: 4, KeyMayContainColons: true})
	entitlement.Freeze()
}

func TestExtensionRefClassesFollowTheLicence(t *testing.T) {
	resetExtensions(t, licverify.EditionProfessional)
	registerProbeClasses(t)

	if !trace30CanonicalRefID("probe", "probe:kn:p1") || !trace30CanonicalRefID("probe", "probe:kn:p1:v3") {
		t.Fatal("canonical extension ids rejected")
	}
	if trace30CanonicalRefID("probe", "probe:kn:p1:3") || trace30CanonicalRefID("probe", "probe:kn:p1:v0") || trace30CanonicalRefID("probe", "probe:kn:") {
		t.Fatal("malformed extension ids accepted")
	}
	if !trace30CanonicalRefID("probe_instance", "probe_instance:kn:t:key:with:colons") {
		t.Fatal("colon-bearing key rejected")
	}
	if trace30RefType("probe_concept") != "probe" || trace30RefType("probe") != "probe" {
		t.Fatal("alias or type not resolved")
	}
	refs, apiErr := ParseBusinessRefs([]any{map[string]any{"ref_type": "probe", "ref_id": "probe:kn-1:p1:v2"}}, "kn-1")
	if apiErr != nil || len(refs) != 1 {
		t.Fatalf("declaration refused: %v", apiErr)
	}
	if _, apiErr := ParseBusinessRefs([]any{map[string]any{"ref_type": "probe", "ref_id": "probe:other:p1"}}, "kn-1"); apiErr == nil {
		t.Fatal("a ref of another network was accepted")
	}

	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if trace30CanonicalRefID("probe", "probe:kn:p1") || trace30RefType("probe") != "" {
		t.Fatal("an unlicensed class is still recognised")
	}
	if _, apiErr := ParseBusinessRefs([]any{map[string]any{"ref_type": "probe", "ref_id": "probe:kn-1:p1"}}, "kn-1"); apiErr == nil {
		t.Fatal("an unlicensed class is still accepted in declarations")
	}
}

func TestExtensionConceptEvidenceCountsAndRecords(t *testing.T) {
	resetExtensions(t, licverify.EditionProfessional)
	RegisterConceptEvidence(ConceptEvidence{Capability: "probe", MinEdition: licverify.EditionProfessional, Key: "probe_types",
		Refs: func(knID string, items []any) []map[string]any {
			return ConceptRefs("probe", "probe", knID, items)
		}})
	entitlement.Freeze()
	resp := &interfaces.SearchSchemaResp{ObjectTypes: []any{}, RelationTypes: []any{},
		Extra: interfaces.ExtraConcepts{"probe_types": {map[string]any{"id": "p1"}, map[string]any{"id": "p2"}}}}

	refs := schemaEvidenceRefs("kn-1", resp)
	if len(refs) != 3 || refs[1]["ref_id"] != "probe:kn-1:p1" {
		t.Fatalf("refs = %#v", refs)
	}
	if _, count := extensionConceptEvidence(resp.Extra); count != 2 {
		t.Fatalf("count = %d", count)
	}

	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if refs := schemaEvidenceRefs("kn-1", resp); len(refs) != 1 {
		t.Fatalf("an unlicensed kind is still recorded: %#v", refs)
	}
}

func TestSnapshotExtensionReplacesDefinitionCountAndCompleteness(t *testing.T) {
	resetExtensions(t, licverify.EditionProfessional)
	count, notComplete := 7, false
	RegisterSnapshotExtension("network", SnapshotExtension{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Extend: func(_ context.Context, knID string, _ []string, definition any) (SnapshotExtended, bool) {
			return SnapshotExtended{Definition: map[string]any{"kn": knID, "was": definition}, DefinitionCount: &count, Complete: &notComplete}, true
		}})
	entitlement.Freeze()

	def, n, complete := extendSnapshot(context.Background(), "network", "kn-1", nil, "core", 2, true)
	if n != 7 || complete || def.(map[string]any)["was"] != "core" {
		t.Fatalf("extended = %v %d %v", def, n, complete)
	}
	if def, n, complete := extendSnapshot(context.Background(), "object", "kn-1", nil, "core", 2, true); def != "core" || n != 2 || !complete {
		t.Fatal("another kind was extended")
	}
	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	if def, n, _ := extendSnapshot(context.Background(), "network", "kn-1", nil, "core", 2, true); def != "core" || n != 2 {
		t.Fatal("an unlicensed extension ran")
	}
}

func TestArtifactDirections(t *testing.T) {
	resetExtensions(t, licverify.EditionProfessional)
	if typ, ok := artifactTypeForDirection("input"); typ != "query" || !ok {
		t.Fatal("input")
	}
	if typ, _ := artifactTypeForDirection("error"); typ != "logic_execution" {
		t.Fatal("error")
	}
	if _, ok := artifactTypeForDirection("probe_result"); ok {
		t.Fatal("an unregistered direction is known")
	}
	RegisterArtifactDirection("probe_result", "logic_execution", "probe", licverify.EditionProfessional)
	if typ, ok := artifactTypeForDirection("probe_result"); typ != "logic_execution" || !ok {
		t.Fatal("registered direction")
	}
	if _, _, err := PutDirectionArtifact(context.Background(), "other", []byte(`{}`)); err == nil {
		t.Fatal("an unregistered direction was stored")
	}
}

func TestSnapshotParamsTravelOnTheContext(t *testing.T) {
	if SnapshotParams(context.Background()) != nil {
		t.Fatal("a bare context carries no snapshot params")
	}
	ctx := WithSnapshotParams(context.Background(), map[string]any{"branch": "release"})
	if got := SnapshotParams(ctx)["branch"]; got != "release" {
		t.Fatalf("branch = %v", got)
	}
}
