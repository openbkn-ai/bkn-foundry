// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"slices"
	"testing"
)

func objectTypeIDs(d *KnowledgeNetworkDetail) []string {
	ids := make([]string, 0, len(d.ObjectTypes))
	for _, o := range d.ObjectTypes {
		ids = append(ids, o.ID)
	}
	return ids
}

func TestNarrowToKeepsWhatTheScopeNames(t *testing.T) {
	for name, tc := range map[string]struct {
		scope     KnDetailScope
		want      []string
		relations int
		notFound  []string
		matched   bool
	}{
		"no scope":           {KnDetailScope{}, []string{"ot-order", "ot-supplier", "ot-item-a", "ot-item-b"}, 8, nil, true},
		"group by id":        {KnDetailScope{ConceptGroups: []string{"cg-1"}}, []string{"ot-order"}, 8, nil, true},
		"group by name":      {KnDetailScope{ConceptGroups: []string{" 采购 "}}, []string{"ot-order"}, 8, nil, true},
		"type by id":         {KnDetailScope{ObjectTypes: []string{"ot-supplier"}}, []string{"ot-supplier"}, 5, nil, true},
		"name in backticks":  {KnDetailScope{ObjectTypes: []string{"`purchase order`"}}, []string{"ot-order"}, 8, nil, true},
		"shared name":        {KnDetailScope{ObjectTypes: []string{"明细"}}, []string{"ot-item-a", "ot-item-b"}, 2, nil, true},
		"both, once each":    {KnDetailScope{[]string{"cg-1"}, []string{"ot-order", "供应商"}}, []string{"ot-order", "ot-supplier"}, 8, nil, true},
		"partly unknown":     {KnDetailScope{[]string{"cg-9"}, []string{"供应商", "库存"}}, []string{"ot-supplier"}, 5, []string{"cg-9", "库存"}, true},
		"unknown":            {KnDetailScope{ObjectTypes: []string{"库存"}}, []string{}, 0, []string{"库存"}, false},
		"empty string":       {KnDetailScope{ObjectTypes: []string{""}}, []string{}, 0, []string{""}, false},
		"group with no type": {KnDetailScope{ConceptGroups: []string{"cg-2"}}, []string{}, 0, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := compactFixture()
			d.ConceptGroups = append(d.ConceptGroups, &ConceptGroup{ID: "cg-2", Name: "空组"})
			if got := d.NarrowTo(tc.scope); got != tc.matched {
				t.Fatalf("matched = %v, want %v", got, tc.matched)
			}
			if got := objectTypeIDs(d); !slices.Equal(got, tc.want) {
				t.Errorf("object types = %v, want %v", got, tc.want)
			}
			if len(d.RelationTypes) != tc.relations {
				t.Errorf("%d relation types, want %d", len(d.RelationTypes), tc.relations)
			}
			if !slices.Equal(d.NotFound, tc.notFound) {
				t.Errorf("not found = %v, want %v", d.NotFound, tc.notFound)
			}
		})
	}
}

// A relation leads out of the scope by name, and a name is written only when it is enough
// for a query on the whole network, not just among the object types that were kept.
func TestScopedCompactNamesTheFarEndAsTheWholeNetworkDoes(t *testing.T) {
	d := compactFixture()
	d.NarrowTo(KnDetailScope{ObjectTypes: []string{"ot-item-a"}})
	d.Slim(DetailLevelCompact)
	relations, _ := marshalled(t, d)["relation_types"].([]any)
	if want := []any{"`Purchase Order`-[包含]->`ot-item-a`"}; !slices.Equal(relations, want) {
		t.Fatalf("relations = %v, want %v: two items share a name, so this one goes by id", relations, want)
	}
}

// The far end of a relation is copied back as the compact answer wrote it, backticks and all.
func TestScopeTakesWhatACompactAnswerWrites(t *testing.T) {
	for _, tc := range []struct{ wanted, id, name string }{
		{"`ot-item-a`", "ot-item-a", "物料"},
		{"`Purchase Order`", "ot-po", "Purchase Order"},
		{"`odd``name`", "ot-odd", "odd`name"},
		{"odd`name", "ot-odd", "odd`name"},
	} {
		if !namesConcept(tc.wanted, tc.id, tc.name) {
			t.Errorf("%q does not name %s / %s", tc.wanted, tc.id, tc.name)
		}
	}
	if namesConcept("``", "ot-item-a", "") {
		t.Error("empty backticks name an object type without a name")
	}
}

func TestShellNamesTheObjectTypesNoGroupLeadsTo(t *testing.T) {
	d := compactFixture()
	if got, want := d.shellObjectTypeNames(), []string{"供应商", "ot-item-a", "ot-item-b"}; !slices.Equal(got, want) {
		t.Errorf("with a group: %v, want %v", got, want)
	}
	d.ConceptGroups = nil
	if got := d.shellObjectTypeNames(); len(got) != 4 || got[0] != "Purchase Order" {
		t.Errorf("without groups: %v, want all four", got)
	}
}
