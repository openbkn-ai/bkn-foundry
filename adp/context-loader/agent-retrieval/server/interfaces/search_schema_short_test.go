// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestShortSearchSchemaWritesConceptsLikeACompactAnswer(t *testing.T) {
	var answer map[string]any
	if err := json.Unmarshal([]byte(`{
		"object_types": [
			{"concept_id":"ot-1","concept_name":"Purchase Order","concept_type":"object_type","comment":"一张订单",
			 "data_source":{"type":"resource","id":"res"},"primary_keys":["id"],"data_properties_total":4,
			 "effective_permissions":{"salary":"masked","card":"schema"},
			 "data_properties":[
				{"name":"id","type":"integer","indexed":true},
				{"name":"salary","type":"decimal","filterable":true},
				{"name":"card","type":"string","filterable":false},
				{"name":"state","type":"integer","comment":"状态","enum":[{"value":1,"display":"开"},{"value":2,"display":"关","deprecated":true}]}]},
			{"concept_id":"ot-2","concept_name":"供应商"},
			{"concept_id":"ot-3","concept_name":"明细"},
			{"concept_id":"ot-4","concept_name":"明细"}],
		"relation_types": [
			{"concept_id":"rt-1","concept_name":"供应","concept_type":"relation_type","source_object_type_id":"ot-2","target_object_type_id":"ot-1",
			 "cardinality":"one_to_many","comment":"谁供的\n货","data_properties":[{"name":"since","type":"date"}],"fallback_for":"rt-9"},
			{"concept_id":"rt-2","concept_name":"包含","source_object_type_id":"ot-1","target_object_type_id":"ot-3"},
			{"concept_id":"rt-3","concept_name":"归属","source_object_type_id":"ot-1","target_object_type_id":"ot-elsewhere"}],
		"rules": [{"id":"r-1"}], "notice": "n"}`), &answer); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"object_types": []any{
			map[string]any{"concept_id": "ot-1", "concept_name": "Purchase Order", "concept_type": "object_type", "comment": "一张订单",
				"properties": "id*:integer (indexed), salary:decimal (masked), card:string (value hidden, not filterable), " +
					"state:integer (comment: 状态, enum: 1=开 | 2=关 deprecated)"},
			map[string]any{"concept_id": "ot-2", "concept_name": "供应商"},
			map[string]any{"concept_id": "ot-3", "concept_name": "明细"},
			map[string]any{"concept_id": "ot-4", "concept_name": "明细"},
		},
		"relation_types": []any{
			"供应商-[供应]->`Purchase Order` (one_to_many, properties: since:date, fallback_for: rt-9) 谁供的 货",
			"`Purchase Order`-[包含]->`ot-3`",
			"`Purchase Order`-[归属]->`ot-elsewhere`",
		},
		"rules": []any{map[string]any{"id": "r-1"}}, "notice": "n",
	}
	before, _ := json.Marshal(answer)
	if got := ShortSearchSchema(answer); !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("short answer:\n%s", g)
	}
	if after, _ := json.Marshal(answer); string(after) != string(before) {
		t.Fatal("the structured answer was changed")
	}
}

func TestShortSearchSchemaKeepsAnEmptyAnswer(t *testing.T) {
	got := ShortSearchSchema(map[string]any{"object_types": []any{}, "message": "none"})
	if want := (map[string]any{"object_types": []any{}, "message": "none"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestShortSearchSchemaWritesTheDisplayNamesItIsGiven(t *testing.T) {
	answer := map[string]any{"object_types": []any{map[string]any{"concept_id": "ot-1", "concept_name": "客户欠交", "status": "no_data",
		"primary_keys": []any{"id"}, "data_properties": []any{
			map[string]any{"name": "id", "type": "string", "display_name": "ID"},
			map[string]any{"name": "qty", "type": "decimal", "display_name": "欠交数量", "comment": "订单数量减已交数量"}}}}}
	want := []any{map[string]any{"concept_id": "ot-1", "concept_name": "客户欠交", "status": "no_data",
		"properties": "id*:string, qty:decimal 欠交数量 (comment: 订单数量减已交数量)"}}
	if got := ShortSearchSchema(answer)["object_types"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("object types = %v", got)
	}
}
