// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"
)

var ErrDecisionChanged = errors.New("authorization changed during decision")

// ReadDecisionSnapshot shares a repeatable-read transaction with the policy
// resolver and uses the live Casbin graph only while its write revision remains
// stable. A policy writer may commit concurrently, but such a decision is
// discarded. Readers do not contend for the policy write slot.
func (en *Enforcer) ReadDecisionSnapshot(ctx context.Context, fn func(*Enforcer, *gorm.DB) error) error {
	// A short, bounded retry absorbs ordinary policy-write races without ever
	// returning a decision computed across two revisions.
	for attempt := 0; ; attempt++ {
		err := en.readDecisionSnapshot(ctx, fn)
		if !errors.Is(err, ErrDecisionChanged) || attempt == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
}

func (en *Enforcer) readDecisionSnapshot(ctx context.Context, fn func(*Enforcer, *gorm.DB) error) error {
	revision := en.decisionRevision.Load()
	edition := entitlement.Current()
	if revision%2 != 0 {
		return ErrDecisionChanged
	}
	err := en.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		snapshot := &Enforcer{e: en.e, db: tx, registry: en.Registry().withDB(tx), snapshotEdition: edition}
		return fn(snapshot, tx)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	if en.decisionRevision.Load() != revision || entitlement.Current() != edition {
		return ErrDecisionChanged
	}
	return nil
}

// DecisionEdition returns the edition pinned to a combined authorization read.
func (en *Enforcer) DecisionEdition() licverify.Edition {
	if en.snapshotEdition != "" {
		return en.snapshotEdition
	}
	return entitlement.Current()
}
