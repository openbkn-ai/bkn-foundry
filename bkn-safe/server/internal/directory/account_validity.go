// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package directory

import (
	"context"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
)

type AccountValidity struct {
	ExpiresAt *time.Time `json:"expires_at"`
	Status    string     `json:"status"`
}

func describeValidity(enabled bool, deadline, now time.Time) *AccountValidity {
	v := &AccountValidity{Status: "enabled"}
	if !deadline.IsZero() {
		v.ExpiresAt = &deadline
		if !now.Before(deadline) {
			v.Status = "expired"
		}
	}
	if !enabled {
		v.Status = "disabled"
	}
	return v
}

func (s *Service) AdminUserValidity(ctx context.Context, user *UserDetail) error {
	policy := identity.InstalledAccountPolicy(s.db)
	if policy == nil {
		return nil
	}
	deadlines, err := policy.Deadlines(s.db.WithContext(ctx), []string{user.ID})
	if err == nil {
		user.AccountValidity = describeValidity(user.Enabled, deadlines[user.ID], time.Now())
	}
	return err
}

func (s *Service) AdminUsersValidity(ctx context.Context, users []UserSummary) error {
	policy := identity.InstalledAccountPolicy(s.db)
	if policy == nil || len(users) == 0 {
		return nil
	}
	ids := make([]string, len(users))
	for i, user := range users {
		ids[i] = user.ID
	}
	deadlines, err := policy.Deadlines(s.db.WithContext(ctx), ids)
	if err != nil {
		return err
	}
	now := time.Now()
	for i, user := range users {
		users[i].AccountValidity = describeValidity(user.Enabled, deadlines[user.ID], now)
	}
	return nil
}
