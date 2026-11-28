// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
)

func TestInfoExtensionAddsFieldsWhileLicensed(t *testing.T) {
	mcptool.ResetForTest(entitlement.FixedGate(licverify.EditionProfessional))
	t.Cleanup(func() { mcptool.ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	mcptool.SetInfoExtension(mcptool.InfoExtension{Capability: "probe", MinEdition: licverify.EditionProfessional,
		Fields: func(endpoint, locale string) map[string]any {
			return map[string]any{"probe_version": endpoint + "|" + locale}
		}})
	entitlement.Freeze()

	info, err := BuildMCPInfoForLocale("http://x/mcp", "en-US")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid JSON %s: %v", raw, err)
	}
	if body["probe_version"] != "http://x/mcp|en-US" || body["service"] != serverName {
		t.Fatalf("body = %s", raw)
	}

	// The base document, which an extension builds its field from, carries none.
	base, err := BuildBaseMCPInfoForLocale("http://x/mcp", "en-US")
	if err != nil || len(base.Extensions) != 0 {
		t.Fatalf("base = %+v err=%v", base, err)
	}

	entitlement.SetGateForTest(entitlement.FixedGate(licverify.EditionCommunity))
	info, _ = BuildMCPInfoForLocale("http://x/mcp", "en-US")
	if len(info.Extensions) != 0 {
		t.Fatal("an unlicensed extension added fields")
	}
	plain, _ := json.Marshal(info)
	if json.Valid(plain) && string(plain) == "" {
		t.Fatal("empty")
	}
}
