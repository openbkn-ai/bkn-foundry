// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/auth"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/seed"
)

// UserSessionRevoker removes a subject's OAuth grants and login sessions.
type UserSessionRevoker interface {
	RevokeUserSessions(context.Context, string) error
}

// registerUserAdmin mounts the user-write surface bkn-safe needs to own
// identities: create/update/delete a local user and set a password. Role
// assignment is the authz role-binding endpoint; department membership can be
// set inline (department_ids) or via the department member endpoints. The
// enforcer is used to purge an accessor's casbin bindings/grants on delete; the
// directory service applies department_ids. Mounted under the admin group
// (RequireAdmin) — these are privileged, token-gated operations.
func registerUserAdmin(g *gin.RouterGroup, users *auth.UserStore, e *authz.Enforcer, dir *directory.Service, sessions UserSessionRevoker) {
	// POST /users — create a local (password) user, optionally placing it in
	// departments (department_ids). -> { id }
	g.POST("/users", RequirePermission(e, "admin-user", "create"), func(c *gin.Context) {
		var req struct {
			ID            string          `json:"id"`
			Account       string          `json:"account" binding:"required"`
			Name          string          `json:"name"`
			Email         string          `json:"email"`
			Telephone     string          `json:"telephone"`
			Password      string          `json:"password"` // optional: omitted → generated, returned once as initial_password
			AccountType   string          `json:"account_type"`
			DepartmentIDs []string        `json:"department_ids"` // optional: initial department membership
			ValidityDays  json.RawMessage `json:"validity_days"`
			ExpiresAt     json.RawMessage `json:"expires_at"`
		}
		if !bind(c, &req) {
			return
		}
		// A failed create has no persisted resource ID. Keep the submitted account
		// as the attempted business target so the operation audit remains
		// diagnosable and satisfies the strict public projection contract. A
		// successful create replaces it with the authoritative generated ID below.
		targetName := strings.TrimSpace(req.Name)
		if targetName == "" {
			targetName = req.Account
		}
		setAuditOperation(c, "create", req.Account, targetName)
		ctx := c.Request.Context()
		policy := users.AccountPolicy()
		_, deadline, ok := parseUserDeadline(c, policy, req.ValidityDays, req.ExpiresAt)
		if !ok {
			return
		}
		// Validate departments BEFORE creating the user, so an unknown id fails
		// the request without leaving an orphaned user behind.
		if err := dir.DepartmentsExist(ctx, req.DepartmentIDs); errors.Is(err, directory.ErrUnknownDepartment) {
			replyPublicError(c, http.StatusBadRequest)
			return
		} else if err != nil {
			serverError(c, err)
			return
		}
		if req.ID == "" {
			req.ID = auth.NewID()
		}
		// No password given → generate a per-user initial password (or the
		// BKN_SAFE_INITIAL_PASSWORD override) and echo it back ONCE in the
		// response — it is stored hashed and cannot be recovered later. The user
		// is forced to change it on first login (CreateLocalUser sets the flag).
		initialPassword := ""
		if req.Password == "" {
			initialPassword = auth.NewInitialPassword()
			req.Password = initialPassword
		}
		at := model.AccountType(req.AccountType)
		if at == "" {
			at = model.AccountTypeOther
		}
		u := &model.User{
			ID: req.ID, Account: req.Account, Name: req.Name, Email: req.Email,
			Telephone: req.Telephone, Enabled: true, AccountType: at,
		}
		create := func() error {
			if deadline == nil {
				return users.CreateLocalUser(ctx, u, req.Password)
			}
			if u.ID == seed.AdminUserID || u.AccountType == model.AccountTypeApp {
				return identity.ErrExternalIdentity
			}
			return users.InTransaction(ctx, func(store *auth.UserStore, tx *gorm.DB) error {
				if err := store.CreateLocalUser(ctx, u, req.Password); err != nil {
					return err
				}
				return policy.SetDeadline(tx, u.ID, deadline)
			})
		}
		if err := create(); err != nil {
			if errors.Is(err, identity.ErrExternalIdentity) {
				replyPublicError(c, http.StatusForbidden)
				return
			}
			if errors.Is(err, auth.ErrAccountAlreadyExists) {
				replyPublicErrorDetails(c, http.StatusConflict, gin.H{"reason": "account_already_exists"})
				return
			}
			serverError(c, err)
			return
		}
		if len(req.DepartmentIDs) > 0 {
			if err := dir.SetUserDepartments(ctx, u.ID, req.DepartmentIDs); err != nil {
				serverError(c, err)
				return
			}
		}
		setAuditOperation(c, "create", u.ID, targetName)
		resp := gin.H{"id": u.ID}
		if initialPassword != "" {
			resp["initial_password"] = initialPassword
		}
		c.JSON(http.StatusCreated, resp)
	})

	// PUT /users/:id/password — admin reset: sets the password and forces the
	// user to change it on next login (MustChangePassword=true).
	g.PUT("/users/:id/password", RequirePermission(e, "admin-user", "reset-password"), func(c *gin.Context) {
		var req struct {
			Password string `json:"password" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		if err := users.ResetPassword(c.Request.Context(), c.Param("id"), req.Password); errors.Is(err, managedproxy.ErrManagedAccount) || errors.Is(err, identity.ErrExternalIdentity) {
			replyPublicError(c, http.StatusForbidden)
			return
		} else if errors.Is(err, gorm.ErrRecordNotFound) {
			replyPublicError(c, http.StatusNotFound)
			return
		} else if err != nil {
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	// PUT /users/:id — update mutable profile fields and/or department membership.
	// Only the keys present in the body are changed (account and password are not
	// editable here). A bool "enabled" is always applied when present, so this
	// doubles as the enable/disable path. "department_ids", when present, REPLACES
	// the user's full department set (an empty array clears it); omit the key to
	// leave memberships untouched.
	g.PUT("/users/:id", func(c *gin.Context) {
		var req struct {
			Name          *string         `json:"name"`
			Email         *string         `json:"email"`
			Telephone     *string         `json:"telephone"`
			Enabled       *bool           `json:"enabled"`
			AccountType   *string         `json:"account_type"`
			DepartmentIDs *[]string       `json:"department_ids"`
			ValidityDays  json.RawMessage `json:"validity_days"`
			ExpiresAt     json.RawMessage `json:"expires_at"`
		}
		if !bind(c, &req) {
			return
		}
		requiredOp := adminUserUpdatePermissionOp(req.Name, req.Email, req.Telephone, req.Enabled, req.AccountType, req.DepartmentIDs)
		if !authorizePermission(c, e, "admin-user", requiredOp) {
			return
		}
		policy := users.AccountPolicy()
		changeDeadline, deadline, ok := parseUserDeadline(c, policy, req.ValidityDays, req.ExpiresAt)
		if !ok {
			return
		}
		if changeDeadline && requiredOp != "edit" && !authorizePermission(c, e, "admin-user", "edit") {
			return
		}
		if changeDeadline && req.Enabled != nil && requiredOp != "toggle" && !authorizePermission(c, e, "admin-user", "toggle") {
			return
		}
		ctx := c.Request.Context()
		id := c.Param("id")
		// Defense in depth: the built-in admin is the only guaranteed super-admin;
		// refuse to disable it (other edits like rename are fine). The frontend
		// hides the control, but the API must not rely on that.
		if id == seed.AdminUserID && req.Enabled != nil && !*req.Enabled {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		fields := map[string]any{}
		if req.Name != nil {
			fields["name"] = *req.Name
		}
		if req.Email != nil {
			fields["email"] = *req.Email
		}
		if req.Telephone != nil {
			fields["telephone"] = *req.Telephone
		}
		if req.Enabled != nil {
			fields["enabled"] = *req.Enabled
		}
		if req.AccountType != nil {
			fields["account_type"] = *req.AccountType
		}
		if len(fields) == 0 && req.DepartmentIDs == nil && !changeDeadline {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		// Validate departments up-front so a bad id fails before any write lands.
		if req.DepartmentIDs != nil {
			if err := dir.DepartmentsExist(ctx, *req.DepartmentIDs); errors.Is(err, directory.ErrUnknownDepartment) {
				replyPublicError(c, http.StatusBadRequest)
				return
			} else if err != nil {
				serverError(c, err)
				return
			}
		}
		if req.Enabled != nil {
			user, err := users.ByID(ctx, id)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				replyPublicError(c, http.StatusNotFound)
				return
			}
			if err != nil {
				serverError(c, err)
				return
			}
			if user.Enabled == *req.Enabled && len(fields) == 1 && req.DepartmentIDs == nil && !changeDeadline {
				// A cleanup retry does not create a second account-state fact.
				suppressAuditOperation(c)
			}
			// A failed earlier disable may have left tokens upstream. Do not
			// re-enable the account until those sessions have been removed.
			if *req.Enabled && !user.Enabled && !revokeUserSessions(c, sessions, id) {
				return
			}
		}
		if len(fields) > 0 || changeDeadline {
			update := func() error {
				if !changeDeadline {
					return users.UpdateUser(ctx, id, fields)
				}
				return users.InTransaction(ctx, func(store *auth.UserStore, tx *gorm.DB) error {
					var current model.User
					// Serialize renewal with the expiry worker on this user row.
					// Both paths lock users first, then read the expiry and revoke
					// sessions. Holding the lock until commit prevents a worker
					// with a stale expiry from revoking a newly renewed session.
					// Hydra calls have bounded timeouts in RevokeUserSessions.
					if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, "id = ?", id).Error; err != nil {
						return err
					}
					if id == seed.AdminUserID || current.Source != model.SourceLocal || current.AccountType == model.AccountTypeApp || (req.AccountType != nil && *req.AccountType == string(model.AccountTypeApp)) {
						return identity.ErrExternalIdentity
					}
					managed, err := managedproxy.IsManaged(ctx, tx, id)
					if err != nil {
						return err
					}
					if managed {
						return managedproxy.ErrManagedAccount
					}
					old, err := policy.Deadline(tx, id)
					if err != nil {
						return err
					}
					if old != nil && !time.Now().Before(*old) {
						if sessions == nil || sessions.RevokeUserSessions(ctx, id) != nil {
							return errExpirySessionRevocation
						}
					}
					if len(fields) > 0 {
						if err := store.UpdateUser(ctx, id, fields); err != nil {
							return err
						}
					}
					return policy.SetDeadline(tx, id, deadline)
				})
			}
			err := update()
			if errors.Is(err, errExpirySessionRevocation) {
				replyPublicError(c, http.StatusServiceUnavailable)
				return
			}
			if errors.Is(err, managedproxy.ErrManagedAccount) || errors.Is(err, identity.ErrExternalIdentity) {
				replyPublicError(c, http.StatusForbidden)
				return
			}
			if errors.Is(err, gorm.ErrRecordNotFound) {
				replyPublicError(c, http.StatusNotFound)
				return
			}
			if err != nil {
				serverError(c, err)
				return
			}
		}
		if req.DepartmentIDs != nil {
			err := dir.SetUserDepartments(ctx, id, *req.DepartmentIDs)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				replyPublicError(c, http.StatusNotFound)
				return
			}
			if err != nil {
				serverError(c, err)
				return
			}
		}
		if req.Enabled != nil && !*req.Enabled {
			// The directory change is committed even if upstream cleanup fails.
			// Retrying enabled=false retries cleanup without restoring access.
			c.Set(ctxAuditCommittedStatus, http.StatusNoContent)
			if !revokeUserSessions(c, sessions, id) {
				return
			}
		}
		c.Status(http.StatusNoContent)
	})

	// DELETE /users/:id — remove the user, its directory memberships, and all of
	// its casbin role bindings / direct grants.
	g.DELETE("/users/:id", RequirePermission(e, "admin-user", "delete"), func(c *gin.Context) {
		id := c.Param("id")
		// Defense in depth: never delete the built-in admin (deleting the only
		// super-admin locks everyone out). The frontend hides the control too.
		if id == seed.AdminUserID {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		err := users.DeleteUser(c.Request.Context(), id)
		if errors.Is(err, managedproxy.ErrManagedAccount) || errors.Is(err, identity.ErrExternalIdentity) {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			replyPublicError(c, http.StatusNotFound)
			return
		}
		if err != nil {
			serverError(c, err)
			return
		}
		if e != nil {
			if err := e.RemoveAccessor(id); err != nil {
				serverError(c, err)
				return
			}
		}
		c.Status(http.StatusNoContent)
	})
}

var errExpirySessionRevocation = errors.New("expired account session revocation failed")

func parseUserDeadline(c *gin.Context, policy identity.AccountPolicy, days, expiresAt json.RawMessage) (bool, *time.Time, bool) {
	if len(days) == 0 && len(expiresAt) == 0 {
		return false, nil, true
	}
	if policy == nil {
		replyPublicError(c, http.StatusBadRequest)
		return false, nil, false
	}
	if !policy.CanManage() {
		replyPublicError(c, http.StatusForbidden)
		return false, nil, false
	}
	changed, deadline, err := policy.ParseDeadline(days, expiresAt, time.Now())
	if err != nil {
		replyPublicError(c, http.StatusBadRequest)
		return false, nil, false
	}
	return changed, deadline, true
}

func revokeUserSessions(c *gin.Context, sessions UserSessionRevoker, id string) bool {
	var err error
	if sessions == nil {
		err = errors.New("user session revoker is not configured")
	} else {
		err = sessions.RevokeUserSessions(c.Request.Context(), id)
	}
	if err != nil {
		slog.Error("user session revocation failed", "user_id", id, "error", err)
		replyPublicErrorDetails(c, http.StatusServiceUnavailable, gin.H{
			"reason": "session_revocation_failed", "account_enabled": false,
		})
		return false
	}
	return true
}

// registerSelfServiceAuth mounts the self-service (no-admin) credential
// endpoints. change-password lets a user (e.g. the CLI, on detecting the
// initial password) change their own password by proving the old one — no
// hydra challenge, distinct from the admin reset above.
func registerSelfServiceAuth(r *gin.Engine, users *auth.UserStore) {
	// POST /api/safe/v1/auth/change-password — verify old password, set new.
	r.POST("/api/safe/v1/auth/change-password", func(c *gin.Context) {
		var req struct {
			Account     string `json:"account" binding:"required"`
			OldPassword string `json:"old_password" binding:"required"`
			NewPassword string `json:"new_password" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		// Password-strength rules are intentionally not enforced yet; only
		// reject a no-op change (new == old).
		if req.NewPassword == req.OldPassword {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		err := users.ChangePassword(c.Request.Context(), req.Account, req.OldPassword, req.NewPassword)
		if err != nil {
			if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrUserDisabled) {
				replyPublicError(c, http.StatusUnauthorized)
				return
			}
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
}

func adminUserUpdatePermissionOp(name, email, telephone *string, enabled *bool, accountType *string, departmentIDs *[]string) string {
	if enabled != nil && name == nil && email == nil && telephone == nil && accountType == nil && departmentIDs == nil {
		return "toggle"
	}
	return "edit"
}
