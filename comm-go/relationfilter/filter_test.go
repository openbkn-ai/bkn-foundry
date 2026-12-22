// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package relationfilter

import (
	"reflect"
	"testing"
)

func TestNormalize(t *testing.T) {
	input := Filter{TargetResourceID: "customer", Stages: []Stage{{ResourceID: "department", FilterField: "dept", OutputField: "customer"}}, InputType: "integer", Values: []string{"2", "1", "2"}}
	got, err := Normalize(input)
	if err != nil || !reflect.DeepEqual(got.Values, []string{"1", "2"}) || len(input.Values) != 3 {
		t.Fatalf("unexpected canonical filter: %+v, %v", got, err)
	}
	input.Values = []string{"01"}
	if _, err := Normalize(input); err == nil {
		t.Fatal("noncanonical integer must be rejected")
	}
	input.Values = []string{"1"}
	input.Stages[0].ResourceID = "x}} JOIN {{other"
	if _, err := Normalize(input); err == nil {
		t.Fatal("malformed resource identifier must be rejected")
	}
}
