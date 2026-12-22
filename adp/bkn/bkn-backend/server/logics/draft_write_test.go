// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package logics

import (
	"context"
	"database/sql"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

type draftGuardAccess struct {
	interfaces.KNVersionAccess
	state interfaces.KNVersionState
}

func (a *draftGuardAccess) LockNetwork(context.Context, *sql.Tx, string, bool) (bool, error) {
	return true, nil
}

func (a *draftGuardAccess) GetState(context.Context, *sql.Tx, string, bool) (*interfaces.KNVersionState, error) {
	return &a.state, nil
}

func (a *draftGuardAccess) MarkDraftWritten(_ context.Context, _ *sql.Tx, _ string, expected *int64) (int64, bool, error) {
	if expected != nil && *expected != a.state.DraftRevision {
		return a.state.DraftRevision, false, nil
	}
	a.state.DraftRevision++
	a.state.DraftModified = true
	return a.state.DraftRevision, true, nil
}

func TestMetadataWritePreservesDraftRevision(t *testing.T) {
	previous := KNVA
	t.Cleanup(func() { KNVA = previous })
	a := &draftGuardAccess{state: interfaces.KNVersionState{DraftRevision: 18, RunningVersion: 1, DraftBaseVersion: 1}}
	KNVA = a
	tx := &sql.Tx{}
	ctx := t.Context()
	if err := GuardNetworkMetadataWrite(ctx, tx, "kn", interfaces.DRAFT_BRANCH); err != nil ||
		a.state.DraftRevision != 18 || a.state.DraftModified {
		t.Fatalf("metadata write changed the draft: %+v, %v", a.state, err)
	}
	if err := GuardDefinitionWrite(ctx, tx, "kn", interfaces.DRAFT_BRANCH, true); err != nil ||
		a.state.DraftRevision != 19 || !a.state.DraftModified {
		t.Fatalf("definition write did not change the draft: %+v, %v", a.state, err)
	}
	expected := int64(18)
	stale, _ := WithDraftWrite(ctx, &expected)
	if err := GuardNetworkMetadataWrite(stale, tx, "kn", interfaces.DRAFT_BRANCH); err == nil {
		t.Fatal("metadata write accepted an explicit stale precondition")
	}
}
