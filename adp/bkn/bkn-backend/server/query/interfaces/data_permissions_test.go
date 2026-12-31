// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"testing"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
)

func TestDataPolicyModelVersionTracksMappingNotIndexProgress(t *testing.T) {
	object := ObjectType{
		ObjectTypeWithKeyField: ObjectTypeWithKeyField{
			OTID: "customer", DataSource: &ResourceInfo{Type: "resource", ID: "table-a"},
			DataProperties: []cond.DataProperty{{Name: "department", Type: "keyword", MappedField: cond.Field{Name: "dept_id", Type: "keyword"}}},
		},
		CreateTime: 1,
		Status:     &ObjectTypeStatus{DocCount: 3},
	}
	first, err := DataPolicyModelVersionForToken("v1", object)
	if err != nil {
		t.Fatal(err)
	}
	object.Status.DocCount = 500
	same, err := DataPolicyModelVersionForToken("v1", object)
	if err != nil || same != first {
		t.Fatalf("index progress invalidated model: %s %v", same, err)
	}
	object.DataProperties[0].MappedField.Name = "department_code"
	changed, err := DataPolicyModelVersionForToken("v1", object)
	if err != nil || changed == first {
		t.Fatalf("underlying mapping was not bound: %s %v", changed, err)
	}
	object.DataProperties[0].MappedField.Name = "dept_id"
	object.CreateTime = 2
	recreated, err := DataPolicyModelVersionForToken("v1", object)
	if err != nil || recreated == first {
		t.Fatalf("recreated object retained old fingerprint: %s %v", recreated, err)
	}
	pin, err := NewKNVersionPin("1", "")
	if err != nil {
		t.Fatal(err)
	}
	pin.ObserveRunning("2")
	if err := pin.Observe("1", ""); err != nil {
		t.Fatal(err)
	}
	history, err := DataPolicyModelVersion(WithKNVersionPin(context.Background(), pin), object)
	if err != nil || history != "" {
		t.Fatalf("historical model accepted: %s %v", history, err)
	}
}
