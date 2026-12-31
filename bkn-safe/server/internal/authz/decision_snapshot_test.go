// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestReadDecisionSnapshotRetriesOnlyChangedRevisions(t *testing.T) {
	en := newTestEnforcer(t)
	attempts := 0
	err := en.ReadDecisionSnapshot(t.Context(), func(_ *Enforcer, _ *gorm.DB) error {
		attempts++
		if attempts == 1 {
			en.decisionRevision.Add(2)
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("retry: attempts=%d err=%v", attempts, err)
	}
	attempts = 0
	err = en.ReadDecisionSnapshot(t.Context(), func(_ *Enforcer, _ *gorm.DB) error {
		attempts++
		en.decisionRevision.Add(2)
		return nil
	})
	if !errors.Is(err, ErrDecisionChanged) || attempts != 3 {
		t.Fatalf("bounded retry: attempts=%d err=%v", attempts, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	en.decisionRevision.Add(1)
	defer en.decisionRevision.Add(1)
	err = en.ReadDecisionSnapshot(ctx, func(_ *Enforcer, _ *gorm.DB) error {
		t.Fatal("invoked resolver during an active policy write")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled retry: %v", err)
	}
}
