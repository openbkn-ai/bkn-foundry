// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
)

// Knowledge-network drafts and versions are Professional. Below that a network
// has no versions to choose between, so the tools leave kn_version and
// draft_revision out of what tools/list and /mcp/info advertise.
func TestKnVersionArgumentsFollowTheLicence(t *testing.T) {
	for _, tc := range []struct {
		edition licverify.Edition
		offered bool
	}{
		{licverify.EditionCommunity, false},
		{licverify.EditionProfessional, true},
	} {
		t.Run(string(tc.edition), func(t *testing.T) {
			withSocket(t, entitlement.FixedGate(tc.edition))
			listed := listVisible(t)
			info, err := BuildMCPInfo("https://example.invalid/mcp")
			if err != nil {
				t.Fatalf("BuildMCPInfo: %v", err)
			}

			networkTools := 0
			for _, tool := range info.Tools {
				properties := schemaProperties(t, tool.InputSchema)
				if _, takesNetwork := properties["kn_id"]; !takesNetwork {
					continue
				}
				networkTools++
				_, version := properties["kn_version"]
				_, revision := properties["draft_revision"]
				if version != tc.offered || revision != tc.offered {
					t.Errorf("%s: kn_version=%v draft_revision=%v, want both %v", tool.Name, version, revision, tc.offered)
				}
				// tools/list (and with it tools/call and the compact profile's
				// argument check) must describe the tool exactly as /mcp/info does.
				if got := string(listed[tool.Name].RawInputSchema); got != string(tool.InputSchema) {
					t.Errorf("%s: tools/list input schema %s, /mcp/info %s", tool.Name, got, tool.InputSchema)
				}
			}
			if networkTools == 0 {
				t.Fatal("no tool takes kn_id")
			}
		})
	}
}

// The compact profile checks arguments against what it advertises, so below
// Professional kn_version is refused like any other undeclared argument.
func TestCompactProfileTakesKnVersionOnlyWhenOffered(t *testing.T) {
	t.Setenv("CONFIG_PROFILE", "../../infra/config")
	arguments := map[string]any{
		"kn_id": "kn_demo", "ot_id": "ot_order", "kn_version": "running", "bkn_context": testContextArgument,
	}

	withSocket(t, entitlement.FixedGate(licverify.EditionCommunity))
	client, ensured, _ := fakeTraceCore(t)
	srv, _ := newMCPServerForProfile(client, "zh-CN", compactProfile)
	refusal := refusalOf(t, callTrustedTool(t, srv, toolKeyQueryObjectInstance, arguments))
	unknown, _ := refusal["unknown"].([]any)
	if refusal["error"] != refusalUnknownArguments || !slices.Equal(unknown, []any{"kn_version"}) {
		t.Fatalf("community refusal = %v", refusal)
	}
	if got := ensured(); len(got) != 0 {
		t.Fatalf("a refused call reached Trace: %v", got)
	}

	withSocket(t, entitlement.FixedGate(licverify.EditionProfessional))
	client, _, _ = fakeTraceCore(t)
	srv, _ = newMCPServerForProfile(client, "zh-CN", compactProfile)
	if text := resultText(callTrustedTool(t, srv, toolKeyQueryObjectInstance, arguments)); strings.Contains(text, refusalUnknownArguments) {
		t.Fatalf("Professional refused kn_version: %s", text)
	}
}

func schemaProperties(t *testing.T, schema json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schema, &parsed); err != nil {
		t.Fatalf("input schema: %v", err)
	}
	return parsed.Properties
}
