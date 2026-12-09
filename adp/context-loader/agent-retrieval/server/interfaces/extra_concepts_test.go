// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"strings"
	"testing"
)

func TestLeadingExtraKeysComeBeforeTheCoreFields(t *testing.T) {
	ResetLeadExtraKeysForTest()
	t.Cleanup(ResetLeadExtraKeysForTest)
	resp := SearchSchemaResp{
		ObjectTypes:   []any{map[string]any{"id": "po"}},
		RelationTypes: []any{},
		Extra: ExtraConcepts{
			"rules":        {map[string]any{"id": "R-1"}},
			"terms":        nil,
			"action_types": {map[string]any{"id": "issue"}},
		},
	}

	raw, err := resp.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"object_types":[{"id":"po"}],"relation_types":[],"action_types":[{"id":"issue"}],"rules":[{"id":"R-1"}],"terms":[]}`
	if string(raw) != want {
		t.Fatalf("without leading keys the extras follow the core fields:\n got %s\nwant %s", raw, want)
	}
	if lead := resp.TOONLeadKeys(); len(lead) != 0 {
		t.Fatalf("no key leads yet: %v", lead)
	}

	LeadExtraKey("terms")
	LeadExtraKey("rules")
	raw, err = resp.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want = `{"rules":[{"id":"R-1"}],"terms":[],"object_types":[{"id":"po"}],"relation_types":[],"action_types":[{"id":"issue"}]}`
	if string(raw) != want {
		t.Fatalf("leading keys come first:\n got %s\nwant %s", raw, want)
	}
	if lead := strings.Join(resp.TOONLeadKeys(), ","); lead != "rules,terms" {
		t.Fatalf("TOON lead keys = %q", lead)
	}
}

func TestKnSearchLeadsOnlyWithWrittenKeys(t *testing.T) {
	ResetLeadExtraKeysForTest()
	t.Cleanup(ResetLeadExtraKeysForTest)
	LeadExtraKey("rules")
	resp := KnSearchResp{Extra: ExtraConcepts{"rules": nil, "terms": {"t"}}}
	raw, err := resp.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"rules"`) || !strings.HasSuffix(string(raw), `"terms":["t"]}`) {
		t.Fatalf("kn_search omits an empty leading list: %s", raw)
	}
	if lead := resp.TOONLeadKeys(); len(lead) != 0 {
		t.Fatalf("an omitted key cannot lead: %v", lead)
	}
}
