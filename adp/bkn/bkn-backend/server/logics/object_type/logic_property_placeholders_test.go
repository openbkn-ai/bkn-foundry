// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// A parameter bound to a property takes that property's type, and an input parameter takes its own;
// date types get a date the planner reads, and a string or untyped one gets a plain date too.
func TestLogicPropertyPlaceholdersFollowTheType(t *testing.T) {
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
		DataProperties: []*interfaces.DataProperty{
			{Name: "created_at", Type: "datetime"},
			{Name: "day", Type: "date"},
			{Name: "qty", Type: "integer"},
		},
	}}
	lp := &interfaces.LogicProperty{Parameters: []interfaces.Parameter{
		{Name: "a", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "created_at"},
		{Name: "b", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "day"},
		{Name: "c", ValueFrom: interfaces.VALUE_FROM_PROPERTY, Value: "qty"},
		{Name: "d", ValueFrom: interfaces.VALUE_FROM_INPUT, Type: "timestamp"},
		{Name: "e", ValueFrom: interfaces.VALUE_FROM_INPUT, Type: "string"},
		{Name: "f", ValueFrom: interfaces.VALUE_FROM_INPUT},
	}}
	got := logicPropertyPlaceholders(objectType, lp)
	want := map[string]any{
		"a": "2000-01-01T00:00:00", "b": "2000-01-01", "c": int64(1),
		"d": "2000-01-01T00:00:00", "e": "2000-01-01", "f": "2000-01-01",
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("placeholder of %s = %v, want %v", name, got[name], value)
		}
	}
}
