// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func compactFixture() *KnowledgeNetworkDetail {
	no := false
	return &KnowledgeNetworkDetail{
		ID: "kn-1", Name: "采购", Comment: "金额口径为含税",
		ConceptGroups: []*ConceptGroup{{ID: "cg-1", Name: "采购", Comment: "订单与供应商", ObjectTypeIDs: []string{"ot-order"}}},
		ObjectTypes: []*ObjectType{
			{
				ID: "ot-order", Name: "Purchase Order", Tags: []string{"core"}, Comment: "一张采购订单", ModuleType: "object_type",
				DataSource: &ResourceInfo{Type: "resource", ID: "res"}, PrimaryKeys: []string{"order_id"},
				DataProperties: []*DataProperty{
					{Name: "order_id", DisplayName: "Order ID", Type: "integer", Comment: "主键"},
					{Name: "p_b280", DisplayName: "发生率\n阈值", Type: "decimal"},
					{Name: "salary", Type: "decimal"},
					{Name: "id-card", Type: "string", Filterable: &no},
				},
				LogicProperties:      []*LogicPropertyDef{{Name: "total", Type: LogicPropertyTypeCypher}},
				EffectivePermissions: map[string]PropertyAccessLevel{"order_id": PropertyAccessFull, "p_b280": PropertyAccessFull, "salary": PropertyAccessMasked, "id-card": PropertyAccessSchema},
			},
			{ID: "ot-supplier", Name: "供应商", DataProperties: []*DataProperty{{Name: "code", Type: "string"}}},
			{ID: "ot-item-a", Name: "明细", DataProperties: []*DataProperty{{Name: "qty", Type: "integer"}}},
			{ID: "ot-item-b", Name: "明细", Status: ObjectTypeStatusDangling, DanglingReason: &DanglingReason{Kind: DanglingKindResourceNotFound, ResourceID: "res-gone"}},
		},
		RelationTypes: []*RelationType{
			{ID: "rt-1", Name: "供应", SourceObjectTypeID: "ot-supplier", TargetObjectTypeID: "ot-order", MappingRules: []any{"x"}},
			{ID: "rt-2", Name: "包含", SourceObjectTypeID: "ot-order", TargetObjectTypeID: "ot-item-a"},
			{ID: "rt-3", Name: "包含", SourceObjectTypeID: "ot-order", TargetObjectTypeID: "ot-item-b"},
			{ID: "rt-4", Name: "审批", SourceObjectTypeID: "ot-order", TargetObjectTypeID: "ot-supplier"},
			{ID: "rt-5", Name: "审批", SourceObjectTypeID: "ot-order", TargetObjectTypeID: "ot-supplier"},
			{ID: "rt-6", Name: "旧供应", SourceObjectTypeID: "ot-supplier", TargetObjectTypeID: "ot-order", Lifecycle: &Lifecycle{Status: LifecycleDeprecated, ReplacedBy: "rt-1"}},
			{ID: "rt-7", Name: "推断供应", SourceObjectTypeID: "ot-supplier", TargetObjectTypeID: "ot-order", Importance: RelationImportanceSecondary, FallbackFor: "rt-1"},
			{ID: "rt-8", Name: "归属", SourceObjectTypeID: "ot-order", TargetObjectTypeID: "ot-gone"},
		},
	}
}

func marshalled(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCompactWritesTheWholeModel(t *testing.T) {
	d := compactFixture()
	d.Slim(DetailLevelCompact)
	got := marshalled(t, d)
	want := map[string]any{
		"id": "kn-1", "name": "采购", "comment": "金额口径为含税", "schema_complete": true,
		"concept_groups": []any{map[string]any{"id": "cg-1", "name": "采购", "comment": "订单与供应商"}},
		"object_types": []any{
			map[string]any{
				"id": "ot-order", "name": "Purchase Order", "tags": []any{"core"},
				"properties":           "order_id*:integer, p_b280:decimal 发生率 阈值, salary:decimal (masked), `id-card`:string (value hidden, not filterable)",
				"logic_property_names": []any{"total"},
			},
			map[string]any{"id": "ot-supplier", "name": "供应商", "properties": "code:string"},
			map[string]any{"id": "ot-item-a", "name": "明细", "properties": "qty:integer"},
			map[string]any{
				"id": "ot-item-b", "name": "明细", "status": "dangling",
				"dangling_reason": map[string]any{"kind": "resource_not_found", "resource_id": "res-gone"},
			},
		},
		"relation_types": []any{
			"供应商-[供应]->`Purchase Order`",
			// Two object types share the name, so the ends are told apart by id.
			"`Purchase Order`-[包含]->`ot-item-a`",
			"`Purchase Order`-[包含]->`ot-item-b`",
			// Two relations share the name and both ends, so a query has to name the id.
			"`Purchase Order`-[`rt-4`]->供应商",
			"`Purchase Order`-[`rt-5`]->供应商",
			"供应商-[旧供应]->`Purchase Order` (deprecated, replaced by 供应)",
			"供应商-[推断供应]->`Purchase Order` (fallback for 供应)",
			"`Purchase Order`-[归属]->`ot-gone`",
		},
	}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("compact answer:\n%s", g)
	}
}

func TestCompactOfAnEmptyNetworkCarriesEmptyArrays(t *testing.T) {
	d := &KnowledgeNetworkDetail{ID: "kn-1"}
	d.Slim(DetailLevelCompact)
	got := marshalled(t, d)
	for _, key := range []string{"concept_groups", "object_types", "relation_types"} {
		if list, ok := got[key].([]any); !ok || len(list) != 0 {
			t.Errorf("%s = %v, want an empty array", key, got[key])
		}
	}
}

// Past the limit a compact answer goes to the shell, counts its concepts there, and no
// longer says it is complete.
func TestCompactPastTheLimitIsTheNavigationShell(t *testing.T) {
	d := compactFixture()
	d.Slim(DetailLevelCompact)
	var steps []KnDetailReduction
	notice := func(r KnDetailReduction) string {
		steps = append(steps, r)
		key, _ := d.KnDetailNotice(r, DetailLevelCompact, "main")
		return key
	}
	size := func(d *KnowledgeNetworkDetail) (int, error) {
		raw, err := json.Marshal(d)
		return len(raw), err
	}
	whole, _ := size(d)

	if r, err := d.FitWithin(whole*2, notice, size); err != nil || r != KnDetailReductionNone {
		t.Fatalf("reduction = %q, %v, want none", r, err)
	}
	if d.Notice != "KnDetailCompact" {
		t.Fatalf("notice = %q, want the compact one", d.Notice)
	}

	steps = nil
	if r, err := d.FitWithin(whole/2, notice, size); err != nil || r != KnDetailReductionShell {
		t.Fatalf("reduction = %q, %v, want the shell", r, err)
	}
	if want := []KnDetailReduction{KnDetailReductionNone, KnDetailReductionShell}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("notices = %v, want no outline between them", steps)
	}
	got := marshalled(t, d)
	if _, complete := got["schema_complete"]; complete || got["object_types"] != nil || got["relation_types"] != nil {
		t.Fatalf("want the navigation shell, got %v", got)
	}
	if got["object_type_count"] != float64(4) || got["relation_type_count"] != float64(8) || got["notice"] != "KnDetailNavigationShell" {
		t.Fatalf("shell counts or notice wrong: %v", got)
	}
}

func TestCompactLeavesAShellAsItIs(t *testing.T) {
	d := compactFixture()
	d.ReduceToNavigationShell()
	d.Slim(DetailLevelCompact)
	if got := marshalled(t, d); got["schema_complete"] != nil || got["object_types"] != nil {
		t.Fatalf("a network past the count caps has no compact form, got %v", got)
	}
}

func TestCypherName(t *testing.T) {
	for name, want := range map[string]string{
		"People": "People", "采购订单": "采购订单", "_x1": "_x1", "1st": "`1st`",
		"City关联suppliers（Delivery City）": "`City关联suppliers（Delivery City）`", "a`b": "`a``b`",
	} {
		if got := cypherName(name); got != want {
			t.Errorf("cypherName(%q) = %s, want %s", name, got, want)
		}
	}
	if strings.Contains(cypherName(""), "`") {
		t.Errorf("an empty name has nothing to quote")
	}
}

// Cypher refuses a label that is one type's name and another's id, so such a type is
// written by its id.
func TestCompactWritesTheIDWhereANameIsAnotherTypesID(t *testing.T) {
	d := &KnowledgeNetworkDetail{
		ObjectTypes: []*ObjectType{{ID: "order", Name: "Sales Order"}, {ID: "ot_2", Name: "order"}, {ID: "same", Name: "same"}},
		RelationTypes: []*RelationType{
			{ID: "has", Name: "contains", SourceObjectTypeID: "order", TargetObjectTypeID: "ot_2"},
			{ID: "rt_2", Name: "has", SourceObjectTypeID: "ot_2", TargetObjectTypeID: "same"},
		},
	}
	d.Slim(DetailLevelCompact)
	want := []any{"`Sales Order`-[contains]->ot_2", "ot_2-[rt_2]->same"}
	if got := marshalled(t, d)["relation_types"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("relation types = %v, want %v", got, want)
	}
}

// A relation may name its successor before it is deprecated.
func TestCompactNotesAnActiveRelationsSuccessorWithoutAStatus(t *testing.T) {
	for _, status := range []string{"", LifecycleActive} {
		d := &KnowledgeNetworkDetail{RelationTypes: []*RelationType{{
			ID: "rt_1", Name: "r", SourceObjectTypeID: "a", TargetObjectTypeID: "b", Lifecycle: &Lifecycle{Status: status, ReplacedBy: "rt_2"},
		}}}
		d.Slim(DetailLevelCompact)
		if got := marshalled(t, d)["relation_types"]; !reflect.DeepEqual(got, []any{"a-[r]->b (replaced by rt_2)"}) {
			t.Errorf("status %q: relation types = %v", status, got)
		}
	}
}

func noDataFixture() *KnowledgeNetworkDetail {
	return &KnowledgeNetworkDetail{ID: "kn-1", ObjectTypes: []*ObjectType{{
		ID: "ot-backlog", Name: "客户欠交", Comment: "下单未交的数量", Status: ObjectTypeStatusNoData, PrimaryKeys: []string{"id"},
		DataProperties: []*DataProperty{
			{Name: "id", Type: "string"},
			{Name: "qty", DisplayName: "欠交数量", Type: "decimal", Comment: "订单数量减\n已交数量"},
		},
	}}}
}

// Without data the definitions are the whole answer, so compact keeps what they say.
func TestCompactKeepsTheCommentsOfAnObjectTypeWithoutData(t *testing.T) {
	d := noDataFixture()
	d.Slim(DetailLevelCompact)
	want := []any{map[string]any{"id": "ot-backlog", "name": "客户欠交", "comment": "下单未交的数量", "status": "no_data",
		"properties": "id*:string, qty:decimal 欠交数量 (comment: 订单数量减 已交数量)"}}
	if got := marshalled(t, d)["object_types"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("object types = %v", got)
	}
}

// The comments go before the structure does.
func TestCompactPastTheLimitDropsTheCommentsFirst(t *testing.T) {
	d := noDataFixture()
	d.ObjectTypes[0].Comment = strings.Repeat("长", 400)
	d.Slim(DetailLevelCompact)
	r, err := d.FitWithin(400, noticeNamed, jsonSize)
	if err != nil || r != KnDetailReductionNone {
		t.Fatalf("reduction = %q, %v, want none", r, err)
	}
	got := marshalled(t, d)
	want := []any{map[string]any{"id": "ot-backlog", "name": "客户欠交", "status": "no_data",
		"properties": "id*:string, qty:decimal 欠交数量"}}
	if got["schema_complete"] != true || !reflect.DeepEqual(got["object_types"], want) {
		t.Fatalf("want the whole model without comments, got %v", got)
	}
}

// The mark outlives the mapping rules it was read from, at every level of the answer.
func TestEveryDetailLevelKeepsTheUnmappedMark(t *testing.T) {
	fixture := func() *KnowledgeNetworkDetail {
		return &KnowledgeNetworkDetail{RelationTypes: []*RelationType{{ID: "rt_1", Name: "r", Type: "direct",
			SourceObjectTypeID: "a", TargetObjectTypeID: "b", Status: RelationTypeStatusNoMapping}}}
	}
	d := fixture()
	d.Slim(DetailLevelCompact)
	if got := marshalled(t, d)["relation_types"]; !reflect.DeepEqual(got, []any{"a-[r]->b (status: no_mapping)"}) {
		t.Errorf("compact: relation types = %v", got)
	}
	for name, reduce := range map[string]func(*KnowledgeNetworkDetail){
		"summary": func(d *KnowledgeNetworkDetail) { d.Slim(DetailLevelSummary) },
		"full":    func(d *KnowledgeNetworkDetail) { d.Slim(DetailLevelFull) },
		"outline": func(d *KnowledgeNetworkDetail) { d.ReduceToOutline() },
		"index":   func(d *KnowledgeNetworkDetail) { ReduceToRelationTypeIndex(d.RelationTypes) },
	} {
		d := fixture()
		reduce(d)
		if got := marshalled(t, d)["relation_types"].([]any)[0].(map[string]any)["status"]; got != "no_mapping" {
			t.Errorf("%s: status = %v", name, got)
		}
	}
}
