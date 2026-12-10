// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"reflect"
	"testing"
)

func TestNormalizeFieldNames(t *testing.T) {
	got := NormalizeFieldNames([]string{" amount ", "", "amount", "owner", "  "})
	if want := []string{"amount", "owner"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeFieldNames = %v, want %v", got, want)
	}
}

func TestSelectObjectTypeFields(t *testing.T) {
	order := &ObjectType{
		ID:          "ot_order",
		PrimaryKeys: []string{"id"},
		DataProperties: []*DataProperty{
			{Name: "id"}, {Name: "amount"}, {Name: "status"}, nil, {Name: "owner"},
		},
		LogicProperties: []*LogicPropertyDef{{Name: "overdue_days"}, {Name: "risk"}},
		EffectivePermissions: map[string]PropertyAccessLevel{
			"id": PropertyAccessFull, "amount": PropertyAccessMasked, "status": PropertyAccessFull,
			"owner": PropertyAccessFull, "overdue_days": PropertyAccessFull,
		},
	}
	customer := &ObjectType{ID: "ot_customer", DataProperties: []*DataProperty{{Name: "amount"}}}

	missing := SelectObjectTypeFields([]*ObjectType{order, nil, customer}, []string{"amount", "overdue_days", "secret"})

	var names []string
	for _, property := range order.DataProperties {
		names = append(names, property.Name)
	}
	if !reflect.DeepEqual(names, []string{"amount"}) {
		t.Fatalf("data properties = %v, want [amount]", names)
	}
	if len(order.LogicProperties) != 1 || order.LogicProperties[0].Name != "overdue_days" {
		t.Fatalf("logic properties = %+v, want [overdue_days]", order.LogicProperties)
	}
	if want := map[string]PropertyAccessLevel{"amount": PropertyAccessMasked, "overdue_days": PropertyAccessFull}; !reflect.DeepEqual(order.EffectivePermissions, want) {
		t.Fatalf("effective permissions = %v, want %v", order.EffectivePermissions, want)
	}
	if !reflect.DeepEqual(order.PrimaryKeys, []string{"id"}) {
		t.Fatalf("primary keys changed: %v", order.PrimaryKeys)
	}
	wantMissing := []MissingField{
		{ObjectTypeID: "ot_order", Name: "secret"},
		{ObjectTypeID: "ot_customer", Name: "overdue_days"},
		{ObjectTypeID: "ot_customer", Name: "secret"},
	}
	if !reflect.DeepEqual(missing, wantMissing) {
		t.Fatalf("missing = %+v, want %+v", missing, wantMissing)
	}
}
