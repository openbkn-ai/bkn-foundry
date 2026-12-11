// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package auth implements bkn-safe's authentication: a local user store
// (password verified with bcrypt) plus the hydra login/consent/device provider
// that drives the OAuth2 flow and injects the introspect ext claims.
//
// Passwords are validated against bkn-safe's OWN store, not an external user service.
package auth

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// InitialPasswordEnv is the BKN_SAFE_INITIAL_PASSWORD value captured once at
// package init. When set (non-production/test environments, e.g. "111111"), it
// is the fixed initial password for the seeded admin and for users created
// without an explicit password. When empty — the secure default — there is NO
// baked-in platform password: a random one is generated per user instead.
var InitialPasswordEnv = os.Getenv("BKN_SAFE_INITIAL_PASSWORD")

// NewInitialPassword returns the password to assign when none was specified:
// the env override when configured, otherwise a fresh random one (8 chars —
// short-lived by design). A generated password is not recoverable later, so
// the caller must surface it to the operator exactly once (API response or
// startup log). MustChangePassword is always set on such users, forcing a
// change on first login either way.
func NewInitialPassword() string {
	if InitialPasswordEnv != "" {
		return InitialPasswordEnv
	}
	return randBase62(8)
}

// ErrInvalidCredentials is returned when account/password verification fails.
// It is deliberately opaque (no "user not found" vs "wrong password" leak).
var ErrInvalidCredentials = errors.New("invalid account or password")

// ErrManagedLoginDisabled is intentionally wrapped in ErrInvalidCredentials so
// public login responses remain opaque. The distinct sentinel prevents an
// authenticator chain from falling through to LDAP for a protected local proxy
// account that happens to share the same account string.
var ErrManagedLoginDisabled = fmt.Errorf("%w: managed account login disabled", ErrInvalidCredentials)

// ErrUserDisabled is returned when the account exists but is disabled.
var ErrUserDisabled = errors.New("user disabled")

var ErrUserExpired = fmt.Errorf("%w: account expired", ErrUserDisabled)

// ErrAccountAlreadyExists indicates a user creation rejected by the unique
// account constraint, including a concurrent creation of the same account.
var ErrAccountAlreadyExists = errors.New("account already exists")

// ErrMustChangePassword is returned when credentials are valid but the user must
// change their password before the login can be accepted (e.g. the seeded admin
// on first login). The caller should drive the change-password flow.
var ErrMustChangePassword = errors.New("must change password")

// Authenticator verifies credentials. The local implementation checks bcrypt
// hashes; an LDAP-backed implementation (Phase 5) federates to an external
// directory. Both return the resolved local user.
type Authenticator interface {
	Verify(ctx context.Context, account, password string) (*model.User, error)
}

// UserStore is the local (bcrypt) authenticator backed by GORM.
type UserStore struct {
	db *gorm.DB
}

// NewUserStore builds a local user store.
func NewUserStore(db *gorm.DB) *UserStore { return &UserStore{db: db} }

func (s *UserStore) AccountPolicy() identity.AccountPolicy {
	return identity.InstalledAccountPolicy(s.db)
}

func (s *UserStore) InTransaction(ctx context.Context, run func(*UserStore, *gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return run(NewUserStore(tx), tx)
	})
}

// Verify checks account+password against the local store. Returns
// ErrInvalidCredentials on any mismatch and ErrUserDisabled for disabled users.
func (s *UserStore) Verify(ctx context.Context, account, password string) (*model.User, error) {
	var u model.User
	err := s.db.WithContext(ctx).First(&u, "account = ?", account).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	managed, err := managedproxy.IsManaged(ctx, s.db, u.ID)
	if err != nil {
		return nil, err
	}
	if managed {
		return nil, ErrManagedLoginDisabled
	}
	if u.Source != model.SourceLocal || u.PasswordHash == "" {
		// No local password (e.g. an LDAP/app identity) — not a local login.
		return nil, ErrInvalidCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return nil, ErrInvalidCredentials
	}
	if !u.Enabled {
		return nil, ErrUserDisabled
	}
	if err := s.CheckAccountAccess(ctx, u.ID); err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *UserStore) CheckAccountAccess(ctx context.Context, id string) error {
	allowed, err := identity.AccountAccess(s.db.WithContext(ctx), id)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrUserExpired
	}
	return nil
}

// CreateLocalUser creates a local user with a bcrypt-hashed password. The
// password is admin-assigned, so MustChangePassword is forced on: the user must
// change it on first login (same rule as an admin reset).
func (s *UserStore) CreateLocalUser(ctx context.Context, u *model.User, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	u.PasswordHash = string(hash)
	u.Source = model.SourceLocal
	u.MustChangePassword = true
	err = s.db.WithContext(ctx).Create(u).Error
	if err == nil {
		return nil
	}
	// Translate only this operation's error; changing the shared GORM config
	// would also change the errors returned by unrelated stores.
	translated := err
	if translator, ok := s.db.Dialector.(gorm.ErrorTranslator); ok {
		translated = translator.Translate(err)
	}
	if errors.Is(translated, gorm.ErrDuplicatedKey) {
		// A duplicate primary key must not be described as an account conflict.
		// Query after the failed insert so concurrent creates are also covered.
		var existing model.User
		if lookupErr := s.db.WithContext(ctx).Select("id").Where("account = ?", u.Account).First(&existing).Error; lookupErr == nil {
			return ErrAccountAlreadyExists
		}
	}
	return err
}

// UpdateUser patches mutable profile fields of a user (name/email/telephone/
// enabled/account_type — NOT account or password, which have their own paths).
// Returns gorm.ErrRecordNotFound when no row matches.
func (s *UserStore) UpdateUser(ctx context.Context, id string, fields map[string]any) error {
	if err := rejectManagedMutation(ctx, s.db, id); err != nil {
		return err
	}
	var current model.User
	if err := s.db.WithContext(ctx).First(&current, "id = ?", id).Error; err != nil {
		return err
	}
	if current.Source != model.SourceLocal {
		for _, key := range []string{"name", "email", "telephone", "account_type"} {
			if _, present := fields[key]; present {
				return identity.ErrExternalIdentity
			}
		}
	}
	res := s.db.WithContext(ctx).Model(&model.User{}).Where("id = ?", id).Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// DeleteUser removes a user and memberships, invoking companion cleanup in the
// same transaction. Extensions can return an error to roll back the whole delete.
// Casbin role/permission cleanup is the caller's job (it holds the enforcer).
// Returns gorm.ErrRecordNotFound when the user doesn't exist.
func (s *UserStore) DeleteUser(ctx context.Context, id string) error {
	if err := rejectManagedMutation(ctx, s.db, id); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("id = ?", id).Delete(&model.User{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := tx.Where("user_id = ?", id).Delete(&model.UserDepartment{}).Error; err != nil {
			return err
		}
		if err := identity.CleanupUser(tx, id); err != nil {
			return err
		}
		if policy := identity.InstalledAccountPolicy(tx); policy != nil {
			if err := policy.SetDeadline(tx, id, nil); err != nil {
				return err
			}
		}
		return tx.Where("member_id = ?", id).Delete(&model.GroupMember{}).Error
	})
}

// ByID fetches a user by ID (implements UserLookup).
func (s *UserStore) ByID(ctx context.Context, id string) (*model.User, error) {
	var u model.User
	if err := s.db.WithContext(ctx).First(&u, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &u, nil
}

// ByAccount resolves an existing local account for an internal access fact.
// It is never used to alter the public authentication response, which remains
// deliberately opaque for an unknown account and a wrong password.
func (s *UserStore) ByAccount(ctx context.Context, account string) (*model.User, error) {
	var u model.User
	if err := s.db.WithContext(ctx).First(&u, "account = ?", account).Error; err != nil {
		return nil, err
	}
	return &u, nil
}

// ChangePassword is the self-service password change: it re-verifies the
// current (old) password, then sets the new one (which also clears
// MustChangePassword). Returns the same opaque errors as Verify on a bad old
// password / disabled user. Drives the CLI change-password path — no hydra
// challenge, just a credential update.
func (s *UserStore) ChangePassword(ctx context.Context, account, oldPassword, newPassword string) error {
	u, err := s.Verify(ctx, account, oldPassword)
	if err != nil {
		return err
	}
	return s.SetPassword(ctx, u.ID, newPassword)
}

// ResetPassword is the ADMIN reset: it sets a new password AND forces
// MustChangePassword on, so the user must change the admin-assigned password on
// their next login. Contrast SetPassword (self-service / forced-change
// completion), which clears the flag.
func (s *UserStore) ResetPassword(ctx context.Context, userID, password string) error {
	if err := rejectManagedMutation(ctx, s.db, userID); err != nil {
		return err
	}
	var user model.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		return err
	}
	if user.Source != model.SourceLocal {
		return identity.ErrExternalIdentity
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Model(&model.User{}).
		Where("id = ? AND source = ?", userID, model.SourceLocal).
		Updates(map[string]any{"password_hash": string(hash), "must_change_password": true}).Error
}

// SetPassword updates a local user's password and clears MustChangePassword
// (a successful change always satisfies a forced-change requirement).
func (s *UserStore) SetPassword(ctx context.Context, userID, password string) error {
	if err := rejectManagedMutation(ctx, s.db, userID); err != nil {
		return err
	}
	var user model.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		return err
	}
	if user.Source != model.SourceLocal {
		return identity.ErrExternalIdentity
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Model(&model.User{}).
		Where("id = ? AND source = ?", userID, model.SourceLocal).
		Updates(map[string]any{"password_hash": string(hash), "must_change_password": false}).Error
}

func rejectManagedMutation(ctx context.Context, db *gorm.DB, userID string) error {
	managed, err := managedproxy.IsManaged(ctx, db, userID)
	if err != nil {
		return err
	}
	if managed {
		return managedproxy.ErrManagedAccount
	}
	return nil
}
