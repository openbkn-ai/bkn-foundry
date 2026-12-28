// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package app

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/adminwrite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
)

func TestDirectoryRoleTransactionRestrictsMembershipChanges(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	enforcer, err := authz.New(db)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{enforcer: enforcer}
	if err := db.Create([]model.Role{
		{ID: "managed", Name: "Managed", Source: model.RoleSourceCustom},
		{ID: "manual", Name: "Manual", Source: model.RoleSourceCustom},
		{ID: "system", Name: "System", Source: model.RoleSourceSystem},
		{ID: "business", Name: "Business", Source: model.RoleSourceBusiness},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := identity.RegisterCleanup(db, identity.Cleanup{
		ManagedRoles: func(*gorm.DB, []string) (map[string]bool, error) {
			return map[string]bool{"managed": true, "system": true, "business": true, "missing": true}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   string
		want error
	}{
		{"managed", nil},
		{"manual", adminwrite.ErrImmutable},
		{"system", adminwrite.ErrImmutable},
		{"business", adminwrite.ErrImmutable},
		{"missing", gorm.ErrRecordNotFound},
	} {
		t.Run(tc.id, func(t *testing.T) {
			const user = "directory-user"
			for _, removing := range []bool{false, true} {
				err := a.DirectoryRoleTransaction(t.Context(), func(_ *gorm.DB, _ func(string, string) (bool, error), assign, remove func(string, string) error) error {
					if removing {
						return remove(user, tc.id)
					}
					return assign(user, tc.id)
				})
				if !errors.Is(err, tc.want) {
					t.Fatalf("removing=%v: got %v, want %v", removing, err, tc.want)
				}
				members, err := enforcer.RoleMembers(tc.id)
				if err != nil || (len(members) != 0) != (tc.want == nil && !removing) {
					t.Fatalf("removing=%v: members=%v, err=%v", removing, members, err)
				}
			}
		})
	}
}
