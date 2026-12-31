// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"database/sql"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
)

func (r *restHandler) publishKNChildMutation(ctx context.Context, changes *interfaces.KN, mergeMode string,
	mutate func(context.Context, *sql.Tx) error) error {
	if r.knProxyPublisher == nil {
		return mutate(ctx, nil)
	}
	return r.knProxyPublisher.PublishKNChildMutation(ctx, changes, mergeMode, mutate)
}

func (r *restHandler) publishKNCapabilityMutation(ctx context.Context, knID, branch string,
	removedBindingIDs []string,
	mutate func(context.Context, *sql.Tx) (*interfaces.KNCapabilityMutationResult, error),
) (*interfaces.KNCapabilityMutationResult, error) {
	if r.knProxyPublisher == nil {
		return mutate(ctx, nil)
	}
	return r.knProxyPublisher.PublishKNCapabilityMutation(ctx, knID, branch, removedBindingIDs, mutate)
}

func (r *restHandler) createConceptGroup(ctx context.Context, conceptGroup *interfaces.ConceptGroup,
	mode string, strictMode bool) (id string, err error) {
	if len(conceptGroup.ObjectTypes) == 0 && len(conceptGroup.RelationTypes) == 0 && len(conceptGroup.ActionTypes) == 0 {
		return r.cgs.CreateConceptGroup(ctx, nil, conceptGroup, mode, strictMode)
	}
	changes := &interfaces.KN{
		KNID: conceptGroup.KNID, Branch: conceptGroup.Branch,
		ObjectTypes: conceptGroup.ObjectTypes, RelationTypes: conceptGroup.RelationTypes, ActionTypes: conceptGroup.ActionTypes,
	}
	err = r.publishKNChildMutation(ctx, changes, mode, func(mutationCtx context.Context, tx *sql.Tx) error {
		id, err = r.cgs.CreateConceptGroup(mutationCtx, tx, conceptGroup, mode, strictMode)
		return err
	})
	return id, err
}

func (r *restHandler) createObjectTypes(ctx context.Context, knID, branch string,
	entries []*interfaces.ObjectType, mode string, strictMode bool) (ids []string, err error) {
	if slices.ContainsFunc(entries, object_type.WantsNewDataset) {
		finish, err := r.ots.CreateNewDatasets(ctx, entries, mode)
		if err != nil {
			return nil, err
		}
		ids, err = r.publishObjectTypes(ctx, knID, branch, entries, mode, strictMode)
		return ids, finish(err)
	}
	return r.publishObjectTypes(ctx, knID, branch, entries, mode, strictMode)
}

func (r *restHandler) publishObjectTypes(ctx context.Context, knID, branch string,
	entries []*interfaces.ObjectType, mode string, strictMode bool) (ids []string, err error) {
	changes := &interfaces.KN{KNID: knID, Branch: branch, ObjectTypes: entries}
	err = r.publishKNChildMutation(ctx, changes, mode, func(mutationCtx context.Context, tx *sql.Tx) error {
		ids, err = r.ots.CreateObjectTypes(mutationCtx, tx, entries, mode, true, strictMode)
		return err
	})
	return ids, err
}

func (r *restHandler) updateObjectType(ctx context.Context, objectType *interfaces.ObjectType,
	strictMode bool) error {
	entries := []*interfaces.ObjectType{objectType}
	finish := func(err error) error { return err }
	if object_type.WantsNewDataset(objectType) {
		var err error
		if finish, err = r.ots.CreateNewDatasets(ctx, entries, interfaces.ImportMode_Overwrite); err != nil {
			return err
		}
	}
	changes := &interfaces.KN{KNID: objectType.KNID, Branch: objectType.Branch, ObjectTypes: entries}
	return finish(r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.ots.UpdateObjectType(mutationCtx, tx, objectType, strictMode)
	}))
}

func (r *restHandler) deleteObjectTypes(ctx context.Context, knID, branch string, ids []string) error {
	// Unbound overwrite entries are projection tombstones: they remove the
	// deleted bindings from the preflight candidate without becoming persisted
	// rows, because the mutation callback still performs the actual deletion.
	entries := make([]*interfaces.ObjectType, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, &interfaces.ObjectType{ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: id}})
	}
	changes := &interfaces.KN{KNID: knID, Branch: branch, ObjectTypes: entries}
	return r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.ots.DeleteObjectTypesByIDs(mutationCtx, tx, knID, branch, ids)
	})
}

func (r *restHandler) createRelationTypes(ctx context.Context, knID, branch string,
	entries []*interfaces.RelationType, mode string, strictMode bool) (ids []string, err error) {
	changes := &interfaces.KN{KNID: knID, Branch: branch, RelationTypes: entries}
	err = r.publishKNChildMutation(ctx, changes, mode, func(mutationCtx context.Context, tx *sql.Tx) error {
		ids, err = r.rts.CreateRelationTypes(mutationCtx, tx, entries, mode, strictMode)
		return err
	})
	return ids, err
}

func (r *restHandler) updateRelationType(ctx context.Context, relationType *interfaces.RelationType,
	strictMode bool) error {
	changes := &interfaces.KN{
		KNID: relationType.KNID, Branch: relationType.Branch, RelationTypes: []*interfaces.RelationType{relationType},
	}
	return r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.rts.UpdateRelationType(mutationCtx, tx, relationType, strictMode)
	})
}

func (r *restHandler) deleteRelationTypes(ctx context.Context, knID, branch string, ids []string) error {
	entries := make([]*interfaces.RelationType, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, &interfaces.RelationType{RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{RTID: id}})
	}
	changes := &interfaces.KN{KNID: knID, Branch: branch, RelationTypes: entries}
	return r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.rts.DeleteRelationTypesByIDs(mutationCtx, tx, knID, branch, ids)
	})
}

func (r *restHandler) createActionTypes(ctx context.Context, knID, branch string,
	entries []*interfaces.ActionType, mode string, strictMode bool) (ids []string, err error) {
	changes := &interfaces.KN{KNID: knID, Branch: branch, ActionTypes: entries}
	err = r.publishKNChildMutation(ctx, changes, mode, func(mutationCtx context.Context, tx *sql.Tx) error {
		ids, err = r.ats.CreateActionTypes(mutationCtx, tx, entries, mode, strictMode)
		return err
	})
	actionTypesSaved(ctx, knID, branch, err)
	return ids, err
}

// actionTypesSaved tells the operation categories of action types that main changed.
func actionTypesSaved(ctx context.Context, knID, branch string, err error) {
	if err == nil && branch == interfaces.MAIN_BRANCH {
		logics.MainChanged(ctx, knID)
	}
}

func (r *restHandler) updateActionType(ctx context.Context, actionType *interfaces.ActionType,
	strictMode bool) error {
	changes := &interfaces.KN{
		KNID: actionType.KNID, Branch: actionType.Branch, ActionTypes: []*interfaces.ActionType{actionType},
	}
	err := r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.ats.UpdateActionType(mutationCtx, tx, actionType, strictMode)
	})
	actionTypesSaved(ctx, actionType.KNID, actionType.Branch, err)
	return err
}

func (r *restHandler) deleteActionTypes(ctx context.Context, knID, branch string, ids []string) (err error) {
	entries := make([]*interfaces.ActionType, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, &interfaces.ActionType{ActionTypeWithKeyField: interfaces.ActionTypeWithKeyField{ATID: id}})
	}
	changes := &interfaces.KN{KNID: knID, Branch: branch, ActionTypes: entries}
	defer func() { actionTypesSaved(ctx, knID, branch, err) }()
	return r.publishKNChildMutation(ctx, changes, interfaces.ImportMode_Overwrite, func(mutationCtx context.Context, tx *sql.Tx) error {
		return r.ats.DeleteActionTypesByIDs(mutationCtx, tx, knID, branch, ids)
	})
}
