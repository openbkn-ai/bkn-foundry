// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package condition

import (
	"encoding/json"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

func TestCondCfgMarshalPreservesExplicitValues(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{name: "absent"},
		{name: "empty string", value: "", want: `""`},
		{name: "empty array", value: []any{}, want: `[]`},
		{name: "empty object", value: map[string]any{}, want: `{}`},
		{name: "zero", value: 0, want: `0`},
		{name: "precise number", value: json.Number("9007199254740993"), want: `9007199254740993`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			condition := &CondCfg{Name: "name", Operation: "==", Value: tc.value}
			data, err := jsoncodec.Marshal(condition)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := jsoncodec.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["value"]); got != tc.want {
				t.Fatalf("value = %q, want %q (JSON: %s)", got, tc.want, data)
			}
		})
	}
}

func TestNeedsLocalIndex(t *testing.T) {
	leaf := func(operation string) *CondCfg { return &CondCfg{Name: "name", Operation: operation, Value: "x"} }
	for _, tc := range []struct {
		name      string
		condition *CondCfg
		want      bool
	}{
		{name: "no condition"},
		{name: "equality", condition: leaf(OperationEq)},
		{name: "like", condition: leaf(OperationLike)},
		{name: "match", condition: leaf(OperationMatch), want: true},
		{name: "match phrase", condition: leaf(OperationMatchPhrase), want: true},
		{name: "multi match", condition: leaf(OperationMultiMatch), want: true},
		{name: "knn", condition: leaf(OperationKNN), want: true},
		{name: "knn vector", condition: leaf(OperationKNNVector), want: true},
		{name: "exact conditions nested", condition: &CondCfg{Operation: OperationAnd, SubConds: []*CondCfg{
			leaf(OperationEq), {Operation: OperationOr, SubConds: []*CondCfg{leaf(OperationIn), nil}}}}},
		{name: "match nested two levels down", condition: &CondCfg{Operation: OperationAnd, SubConds: []*CondCfg{
			leaf(OperationEq), {Operation: OperationOr, SubConds: []*CondCfg{leaf(OperationIn), leaf(OperationMatch)}}}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.condition.NeedsLocalIndex(); got != tc.want {
				t.Fatalf("NeedsLocalIndex() = %v, want %v", got, tc.want)
			}
		})
	}
}
