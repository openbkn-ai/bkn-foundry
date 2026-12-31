// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

type knProxyMutationPublisherStub struct {
	calls     int
	changes   *interfaces.KN
	mergeMode string
}

func (s *knProxyMutationPublisherStub) PublishKNChildMutation(ctx context.Context, changes *interfaces.KN,
	mergeMode string, mutate func(context.Context, *sql.Tx) error) error {
	s.calls++
	s.changes = changes
	s.mergeMode = mergeMode
	return mutate(ctx, nil)
}

func (s *knProxyMutationPublisherStub) PublishKNCapabilityMutation(ctx context.Context, _, _ string,
	_ []string, mutate func(context.Context, *sql.Tx) (*interfaces.KNCapabilityMutationResult, error),
) (*interfaces.KNCapabilityMutationResult, error) {
	s.calls++
	return mutate(ctx, nil)
}

func assertProxyMutation(t *testing.T, publisher *knProxyMutationPublisherStub, mergeMode string,
	assertChanges func(*interfaces.KN)) {
	t.Helper()
	if publisher.calls != 1 {
		t.Fatalf("proxy publisher calls = %d, want 1", publisher.calls)
	}
	if publisher.mergeMode != mergeMode {
		t.Fatalf("proxy merge mode = %q, want %q", publisher.mergeMode, mergeMode)
	}
	if publisher.changes == nil {
		t.Fatal("proxy mutation changes are nil")
	}
	if publisher.changes.KNID != "kn-1" || publisher.changes.Branch != interfaces.MAIN_BRANCH {
		t.Fatalf("proxy mutation identity = %q/%q", publisher.changes.KNID, publisher.changes.Branch)
	}
	assertChanges(publisher.changes)
}

func TestConceptGroupImportWithBindingsUsesKNProxyPublisher(t *testing.T) {
	objectType := &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-1"}}
	relationType := &interfaces.RelationType{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: "rt-1"}}
	actionType := &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "at-1", OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"}}}
	conceptGroup := &interfaces.ConceptGroup{
		CGID: "cg-1", KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
		ObjectTypes: []*interfaces.ObjectType{objectType}, RelationTypes: []*interfaces.RelationType{relationType},
		ActionTypes: []*interfaces.ActionType{actionType},
	}
	ctrl := gomock.NewController(t)
	service := bmock.NewMockConceptGroupService(ctrl)
	publisher := &knProxyMutationPublisherStub{}
	service.EXPECT().CreateConceptGroup(gomock.Any(), nil, conceptGroup,
		interfaces.ImportMode_Overwrite, true).Return("cg-1", nil)
	handler := &restHandler{cgs: service, knProxyPublisher: publisher}

	id, err := handler.createConceptGroup(t.Context(), conceptGroup, interfaces.ImportMode_Overwrite, true)
	if err != nil || id != "cg-1" {
		t.Fatalf("createConceptGroup() = %q, %v", id, err)
	}
	assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
		if len(changes.ObjectTypes) != 1 || changes.ObjectTypes[0] != objectType ||
			len(changes.RelationTypes) != 1 || changes.RelationTypes[0] != relationType ||
			len(changes.ActionTypes) != 1 || changes.ActionTypes[0] != actionType {
			t.Fatalf("concept group proxy changes = %#v", changes)
		}
	})
}

func TestEmptyConceptGroupImportSkipsKNProxyPublisher(t *testing.T) {
	conceptGroup := &interfaces.ConceptGroup{CGID: "cg-1", KNID: "kn-1", Branch: interfaces.MAIN_BRANCH}
	ctrl := gomock.NewController(t)
	service := bmock.NewMockConceptGroupService(ctrl)
	publisher := &knProxyMutationPublisherStub{}
	service.EXPECT().CreateConceptGroup(gomock.Any(), nil, conceptGroup,
		interfaces.ImportMode_Normal, true).Return("cg-1", nil)
	handler := &restHandler{cgs: service, knProxyPublisher: publisher}

	id, err := handler.createConceptGroup(t.Context(), conceptGroup, interfaces.ImportMode_Normal, true)
	if err != nil || id != "cg-1" {
		t.Fatalf("createConceptGroup() = %q, %v", id, err)
	}
	if publisher.calls != 0 {
		t.Fatalf("proxy publisher calls = %d, want 0", publisher.calls)
	}
}

func TestObjectTypeWritesUseKNProxyPublisher(t *testing.T) {
	objectType := &interfaces.ObjectType{
		ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "ot-1"},
		KNID:                   "kn-1", Branch: interfaces.MAIN_BRANCH,
	}

	t.Run("create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockObjectTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().CreateObjectTypes(gomock.Any(), nil, []*interfaces.ObjectType{objectType},
			interfaces.ImportMode_Ignore, true, true).Return([]string{"ot-1"}, nil)
		handler := &restHandler{ots: service, knProxyPublisher: publisher}

		ids, err := handler.createObjectTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH,
			[]*interfaces.ObjectType{objectType}, interfaces.ImportMode_Ignore, true)
		if err != nil || len(ids) != 1 || ids[0] != "ot-1" {
			t.Fatalf("createObjectTypes() = %#v, %v", ids, err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Ignore, func(changes *interfaces.KN) {
			if len(changes.ObjectTypes) != 1 || changes.ObjectTypes[0] != objectType {
				t.Fatalf("object type changes = %#v", changes.ObjectTypes)
			}
		})
	})

	t.Run("update", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockObjectTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().UpdateObjectType(gomock.Any(), nil, objectType, true).Return(nil)
		handler := &restHandler{ots: service, knProxyPublisher: publisher}

		if err := handler.updateObjectType(t.Context(), objectType, true); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.ObjectTypes) != 1 || changes.ObjectTypes[0] != objectType {
				t.Fatalf("object type changes = %#v", changes.ObjectTypes)
			}
		})
	})

	t.Run("delete", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockObjectTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().DeleteObjectTypesByIDs(gomock.Any(), nil, "kn-1", interfaces.MAIN_BRANCH,
			[]string{"ot-1"}).Return(nil)
		handler := &restHandler{ots: service, knProxyPublisher: publisher}

		if err := handler.deleteObjectTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH, []string{"ot-1"}); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.ObjectTypes) != 1 || changes.ObjectTypes[0].OTID != "ot-1" ||
				changes.ObjectTypes[0].DataSource != nil {
				t.Fatalf("delete object type changes = %#v", changes.ObjectTypes)
			}
		})
	})
}

// The Dataset an object type asks for exists before the publisher checks the proxy's grants on it,
// and the result of the publication decides whether it stays.
func TestObjectTypeWritesMakeTheirDatasetsFirst(t *testing.T) {
	saveErr := errors.New("save failed")
	finished := errors.New("save failed, Dataset removed")
	for name, write := range map[string]func(*restHandler, *interfaces.ObjectType) error{
		"create": func(handler *restHandler, objectType *interfaces.ObjectType) error {
			_, err := handler.createObjectTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH,
				[]*interfaces.ObjectType{objectType}, interfaces.ImportMode_Overwrite, true)
			return err
		},
		"update": func(handler *restHandler, objectType *interfaces.ObjectType) error {
			return handler.updateObjectType(t.Context(), objectType, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			objectType := &interfaces.ObjectType{
				ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{
					OTID: "ot-1", DataSource: &interfaces.ResourceInfo{Type: "resource", CatalogID: "cat-1"},
				},
				KNID: "kn-1", Branch: interfaces.MAIN_BRANCH,
			}
			service := bmock.NewMockObjectTypeService(gomock.NewController(t))
			publisher := &knProxyMutationPublisherStub{}
			service.EXPECT().CreateNewDatasets(gomock.Any(), []*interfaces.ObjectType{objectType}, interfaces.ImportMode_Overwrite).
				DoAndReturn(func(context.Context, []*interfaces.ObjectType, string) (func(error) error, error) {
					if publisher.calls != 0 {
						t.Error("the Dataset is made after the publication began")
					}
					return func(err error) error {
						if !errors.Is(err, saveErr) {
							t.Errorf("finish got %v, want the save's error", err)
						}
						return finished
					}, nil
				})
			service.EXPECT().CreateObjectTypes(gomock.Any(), nil, gomock.Any(), gomock.Any(), true, true).Return(nil, saveErr).MaxTimes(1)
			service.EXPECT().UpdateObjectType(gomock.Any(), nil, objectType, true).Return(saveErr).MaxTimes(1)

			if err := write(&restHandler{ots: service, knProxyPublisher: publisher}, objectType); !errors.Is(err, finished) {
				t.Errorf("err = %v, want what finish returned", err)
			}
		})
	}
}

func TestRelationTypeWritesUseKNProxyPublisher(t *testing.T) {
	relationType := &interfaces.RelationType{
		RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: "rt-1"},
		KNID:                     "kn-1", Branch: interfaces.MAIN_BRANCH,
	}

	t.Run("create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockRelationTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().CreateRelationTypes(gomock.Any(), nil, []*interfaces.RelationType{relationType},
			interfaces.ImportMode_Ignore, true).Return([]string{"rt-1"}, nil)
		handler := &restHandler{rts: service, knProxyPublisher: publisher}

		ids, err := handler.createRelationTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH,
			[]*interfaces.RelationType{relationType}, interfaces.ImportMode_Ignore, true)
		if err != nil || len(ids) != 1 || ids[0] != "rt-1" {
			t.Fatalf("createRelationTypes() = %#v, %v", ids, err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Ignore, func(changes *interfaces.KN) {
			if len(changes.RelationTypes) != 1 || changes.RelationTypes[0] != relationType {
				t.Fatalf("relation type changes = %#v", changes.RelationTypes)
			}
		})
	})

	t.Run("update", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockRelationTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().UpdateRelationType(gomock.Any(), nil, relationType, true).Return(nil)
		handler := &restHandler{rts: service, knProxyPublisher: publisher}

		if err := handler.updateRelationType(t.Context(), relationType, true); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.RelationTypes) != 1 || changes.RelationTypes[0] != relationType {
				t.Fatalf("relation type changes = %#v", changes.RelationTypes)
			}
		})
	})

	t.Run("delete", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockRelationTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().DeleteRelationTypesByIDs(gomock.Any(), nil, "kn-1", interfaces.MAIN_BRANCH,
			[]string{"rt-1"}).Return(nil)
		handler := &restHandler{rts: service, knProxyPublisher: publisher}

		if err := handler.deleteRelationTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH, []string{"rt-1"}); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.RelationTypes) != 1 || changes.RelationTypes[0].RTID != "rt-1" {
				t.Fatalf("delete relation type changes = %#v", changes.RelationTypes)
			}
		})
	})
}

func TestActionTypeWritesUseKNProxyPublisher(t *testing.T) {
	actionType := &interfaces.ActionType{
		ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: "at-1", OperationConfig: &interfaces.ActionOperationConfig{Type: "tool"}},
		KNID:                   "kn-1", Branch: interfaces.MAIN_BRANCH,
	}

	t.Run("create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockActionTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().CreateActionTypes(gomock.Any(), nil, []*interfaces.ActionType{actionType},
			interfaces.ImportMode_Ignore, true).Return([]string{"at-1"}, nil)
		handler := &restHandler{ats: service, knProxyPublisher: publisher}

		ids, err := handler.createActionTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH,
			[]*interfaces.ActionType{actionType}, interfaces.ImportMode_Ignore, true)
		if err != nil || len(ids) != 1 || ids[0] != "at-1" {
			t.Fatalf("createActionTypes() = %#v, %v", ids, err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Ignore, func(changes *interfaces.KN) {
			if len(changes.ActionTypes) != 1 || changes.ActionTypes[0] != actionType {
				t.Fatalf("action type changes = %#v", changes.ActionTypes)
			}
		})
	})

	t.Run("update", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockActionTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().UpdateActionType(gomock.Any(), nil, actionType, true).Return(nil)
		handler := &restHandler{ats: service, knProxyPublisher: publisher}

		if err := handler.updateActionType(t.Context(), actionType, true); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.ActionTypes) != 1 || changes.ActionTypes[0] != actionType {
				t.Fatalf("action type changes = %#v", changes.ActionTypes)
			}
		})
	})

	t.Run("delete", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		service := bmock.NewMockActionTypeService(ctrl)
		publisher := &knProxyMutationPublisherStub{}
		service.EXPECT().DeleteActionTypesByIDs(gomock.Any(), nil, "kn-1", interfaces.MAIN_BRANCH,
			[]string{"at-1"}).Return(nil)
		handler := &restHandler{ats: service, knProxyPublisher: publisher}

		if err := handler.deleteActionTypes(t.Context(), "kn-1", interfaces.MAIN_BRANCH, []string{"at-1"}); err != nil {
			t.Fatal(err)
		}
		assertProxyMutation(t, publisher, interfaces.ImportMode_Overwrite, func(changes *interfaces.KN) {
			if len(changes.ActionTypes) != 1 || changes.ActionTypes[0].ATID != "at-1" ||
				changes.ActionTypes[0].ActionSource.Type != "" {
				t.Fatalf("delete action type changes = %#v", changes.ActionTypes)
			}
		})
	})
}
