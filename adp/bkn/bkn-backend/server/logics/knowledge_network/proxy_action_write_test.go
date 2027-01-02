// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knowledge_network

import (
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func assignmentAction(id, objectTypeID string) *interfaces.ActionType {
	return &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{
		ATID: id, ATName: id, ActionType: interfaces.ACTION_TYPE_MODIFY, ObjectTypeID: objectTypeID,
		OperationConfig: &interfaces.ActionOperationConfig{Type: interfaces.ActionOperationObject},
		ActionSource:    interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_ASSIGNMENT},
		Parameters:      []interfaces.Parameter{{Name: "status", Type: "string", ValueFrom: "const", Value: "open"}},
	}}
}

// writeGrants maps the resource of each data_write grant to the action that needs it.
func writeGrants(sources []interfaces.ProxyGrantSourceSpec) map[string]string {
	grants := map[string]string{}
	for _, source := range sources {
		if source.Operation == interfaces.OPERATION_TYPE_DATA_WRITE {
			grants[source.ResourceID] = source.BindingID
		}
	}
	return grants
}

func TestAssignmentIsGrantedWriteOnTheDataItWrites(t *testing.T) {
	registerKeptKind(t)
	class := resourceObjectType("late_order", "kept-late_order")
	class.Kinds = []string{"kept"}
	class.Event = &interfaces.ObjectTypeEvent{Source: "rule", Subject: "order"}
	kn := &interfaces.KN{
		KNID: "kn-1",
		ObjectTypes: []*interfaces.ObjectType{
			resourceObjectType("order", "orders"), resourceObjectType("supplier", "suppliers"), class,
			{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "draft"}},
		},
		ActionTypes: []*interfaces.ActionType{
			assignmentAction("confirm", "order"),
			// An unbound object type has nothing to write to yet, and a missing one is reported
			// where dependencies are checked: neither blocks publishing here.
			assignmentAction("draft-action", "draft"), assignmentAction("missing-action", "missing"),
			// The platform vouches for its own data whoever publishes, so an action never gets
			// to write it.
			assignmentAction("tamper", "late_order"),
		},
	}
	sources, first, err := buildProxyGrantSources(kn)
	if err != nil {
		t.Fatal(err)
	}
	if grants := writeGrants(sources); len(grants) != 1 || grants["orders"] != "confirm" {
		t.Fatalf("write grants %v, want only orders for confirm", grants)
	}

	kn.ActionTypes[0].ObjectTypeID = "supplier"
	sources, second, err := buildProxyGrantSources(kn)
	if err != nil {
		t.Fatal(err)
	}
	if grants := writeGrants(sources); len(grants) != 1 || grants["suppliers"] != "confirm" || first == second {
		t.Fatalf("write grants %v after the action moved to another object type", grants)
	}
}

// A statement and a function returning changes are granted write on every object type they change,
// the function besides the right to run its tool. A tool that writes by itself is granted none.
func TestEveryWrittenObjectTypeIsGranted(t *testing.T) {
	action := func(id string, source interfaces.ActionSource) *interfaces.ActionType {
		at := assignmentAction(id, "order")
		at.ActionSource = source
		at.ImpactContracts = []interfaces.ImpactContractItem{
			{ObjectTypeID: "order", ExpectedOperation: interfaces.ACTION_TYPE_MODIFY},
			{ObjectTypeID: "line", ExpectedOperation: interfaces.ACTION_TYPE_DELETE},
			{ObjectTypeID: "line", ExpectedOperation: interfaces.ACTION_TYPE_ADD},
		}
		return at
	}
	tool := interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_TOOL, BoxID: "b1", ToolID: "t1"}
	edits := tool
	edits.ApplyEdits = true
	for name, tc := range map[string]struct {
		source        interfaces.ActionSource
		writes, tools int
	}{
		"cypher":                     {interfaces.ActionSource{Type: interfaces.ACTION_SOURCE_TYPE_CYPHER, Statement: "..."}, 2, 0},
		"function returning changes": {edits, 2, 1},
		"tool writing by itself":     {tool, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			sources, _, err := buildProxyGrantSources(&interfaces.KN{
				KNID:        "kn-1",
				ObjectTypes: []*interfaces.ObjectType{resourceObjectType("order", "orders"), resourceObjectType("line", "lines")},
				ActionTypes: []*interfaces.ActionType{action("receive", tc.source)},
			})
			if err != nil {
				t.Fatal(err)
			}
			tools := 0
			for _, source := range sources {
				if source.Operation == interfaces.OPERATION_TYPE_EXECUTE {
					tools++
				}
			}
			if grants := writeGrants(sources); len(grants) != tc.writes || tools != tc.tools {
				t.Fatalf("write grants %v, %d tools", grants, tools)
			}
		})
	}
}

// Saving one action goes through the delta, which loads only what changed. The object type it
// writes must be among that, or the grant would be missing until the next full projection.
func TestSavingAnAssignmentGrantsWriteThroughTheDelta(t *testing.T) {
	ctrl := gomock.NewController(t)
	ota := bmock.NewMockObjectTypeAccess(ctrl)
	ata := bmock.NewMockActionTypeAccess(ctrl)
	stored := assignmentAction("confirm", "supplier")
	ata.EXPECT().GetActionTypesByIDs(gomock.Any(), "kn-1", interfaces.MAIN_BRANCH, []string{"confirm"}).
		Return([]*interfaces.ActionType{stored}, nil)
	endpoints := []*interfaces.ObjectType{resourceObjectType("order", "orders"), resourceObjectType("supplier", "suppliers")}
	ota.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn-1", interfaces.MAIN_BRANCH, []string{"order", "supplier"}).
		Return(endpoints, nil)
	old, _, err := buildProxyGrantSources(&interfaces.KN{
		KNID: "kn-1", ObjectTypes: endpoints, ActionTypes: []*interfaces.ActionType{stored},
	})
	if err != nil {
		t.Fatal(err)
	}
	service := &knowledgeNetworkService{ota: ota, ata: ata, kpa: &proxyAccessStub{published: old}}
	plan := &proxyPublishPlan{mapping: &interfaces.KNProxyAccount{
		KNID: "kn-1", SyncStatus: interfaces.KNProxySyncReady,
		PublishedModelVersion: "sha256:base", SyncedModelVersion: "sha256:base",
	}}
	delta, err := service.prepareProxyChildDelta(t.Context(), plan, &interfaces.KN{
		KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		ActionTypes: []*interfaces.ActionType{assignmentAction("confirm", "order")},
	}, interfaces.ImportMode_Overwrite)
	if err != nil || delta == nil {
		t.Fatalf("delta %+v, error %v", delta, err)
	}
	if grants := writeGrants(delta.desired); len(grants) != 1 || grants["orders"] != "confirm" {
		t.Fatalf("write grants %v, want orders", grants)
	}
	if grants := writeGrants(delta.removals); len(grants) != 1 || grants["suppliers"] != "confirm" {
		t.Fatalf("removed write grants %v, want suppliers", grants)
	}
}
