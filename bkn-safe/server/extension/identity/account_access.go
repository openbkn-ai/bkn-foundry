// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package identity

import (
	"encoding/json"
	"github.com/openbkn-ai/licverify"
	"time"

	"gorm.io/gorm"
)

type AccountPolicy interface {
	AllowsAccount(*gorm.DB, string) (bool, error)
	CanManage() bool
	ParseDeadline(json.RawMessage, json.RawMessage, time.Time) (bool, *time.Time, error)
	Deadline(*gorm.DB, string) (*time.Time, error)
	Deadlines(*gorm.DB, []string) (map[string]time.Time, error)
	SetDeadline(*gorm.DB, string, *time.Time) error
}

func InstalledAccountPolicy(db *gorm.DB) AccountPolicy {
	policy, _ := db.Plugins["account-access-policy"].(AccountPolicy)
	return policy
}

// AccountAccess applies the optional deployment-specific account policy.
// Install the policy as a GORM plugin named "account-access-policy".
func AccountAccess(db *gorm.DB, userID string) (bool, error) {
	policy := InstalledAccountPolicy(db)
	if policy == nil {
		return true, nil
	}
	return policy.AllowsAccount(db, userID)
}

// AccountAccessAtEdition lets a combined authorization decision use the same
// licence snapshot for account validity and policy evaluation.
func AccountAccessAtEdition(db *gorm.DB, userID string, edition licverify.Edition) (bool, error) {
	policy := InstalledAccountPolicy(db)
	if policy == nil {
		return true, nil
	}
	if pinned, ok := policy.(interface {
		AllowsAccountAtEdition(*gorm.DB, string, licverify.Edition) (bool, error)
	}); ok {
		return pinned.AllowsAccountAtEdition(db, userID, edition)
	}
	return policy.AllowsAccount(db, userID)
}
