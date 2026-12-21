// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// Regression for openbkn-ai/bkn-studio#219: ActionType trigger condition must
// serialize/deserialize as "condition" (OpenAPI / Studio), not "cond".
func TestActionTypeConditionJSONFieldName(t *testing.T) {
	at := ActionTypeWithKeyField{
		ATID:         "at1",
		ATName:       "demo",
		ActionType:   ACTION_TYPE_MODIFY,
		ObjectTypeID: "ot1",
		Condition: &ActionCondCfg{
			Field:     "status",
			Operation: "eq",
		},
	}

	raw, err := json.Marshal(at)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, `"cond"`) {
		t.Fatalf("marshaled JSON still uses legacy key cond: %s", s)
	}
	if !strings.Contains(s, `"condition"`) {
		t.Fatalf("marshaled JSON missing condition key: %s", s)
	}

	payload := `{"id":"at1","name":"demo","action_type":"modify","object_type_id":"ot1","condition":{"field":"status","operation":"eq","value":"open","value_from":"const"}}`
	var decoded ActionTypeWithKeyField
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("unmarshal condition: %v", err)
	}
	if decoded.Condition == nil {
		t.Fatal("expected Condition to be bound from condition key")
	}
	if decoded.Condition.Field != "status" || decoded.Condition.Operation != "eq" {
		t.Fatalf("unexpected condition: %+v", decoded.Condition)
	}
}

func TestActionParameterKeepsAnExplicitEmptyValueInJSONV2(t *testing.T) {
	raw, err := jsoncodec.Marshal(Parameter{Name: "status", Type: "string", Value: ""})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]jsontext.Value
	if err := jsoncodec.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["value"]) != `""` {
		t.Errorf("value = %s, want an explicit empty string", fields["value"])
	}
	if _, ok := fields["required"]; ok {
		t.Errorf("required must be omitted when false, got %s", fields["required"])
	}
}

// Regression for openbkn-ai/openbkn-ee#1886: a constant of a recognition target keeps an empty
// list or an empty string through a save and read-back, and only a missing value stays missing.
func TestActionTargetParameterKeepsAnExplicitEmptyValueInJSONV2(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"empty list", []any{}, `[]`},
		{"empty string", "", `""`},
		{"false", false, `false`},
		{"zero", 0, `0`},
		{"list", []any{"a"}, `["a"]`},
		{"missing", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config := ActionOperationConfig{Type: ActionOperationEvent, Targets: &ActionEventTargets{Cypher: &ActionCypherTargets{
				Query:      "MATCH (o:order) WHERE o.order_id IN $ids RETURN o.order_id AS key",
				Parameters: map[string]ActionTargetParameter{"ids": {ValueFrom: "const", Value: c.value}},
			}}}
			raw, err := jsoncodec.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			var restored ActionOperationConfig
			if err := jsoncodec.Unmarshal(raw, &restored); err != nil {
				t.Fatal(err)
			}
			var fields map[string]jsontext.Value
			parameter, err := jsoncodec.Marshal(restored.Targets.Cypher.Parameters["ids"])
			if err != nil {
				t.Fatal(err)
			}
			if err := jsoncodec.Unmarshal(parameter, &fields); err != nil {
				t.Fatal(err)
			}
			if got, ok := fields["value"]; c.want == "" && ok {
				t.Errorf("value = %s, want it omitted", got)
			} else if c.want != "" && string(got) != c.want {
				t.Errorf("value = %q after a read-back of %s, want %s", got, raw, c.want)
			}
		})
	}
}
