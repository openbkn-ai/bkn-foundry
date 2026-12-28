// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/adminwrite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/finegrained"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/accesslog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/audit"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/auth"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/decisionlog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

// stubVerifier maps a bearer token straight to its subject: the token string IS
// the accessor id. The literal token "bad" is treated as invalid/inactive.
type stubVerifier struct{}

func (stubVerifier) VerifyToken(_ context.Context, token string) (string, error) {
	if token == "" || token == "bad" {
		return "", errors.New("inactive")
	}
	return token, nil
}

const adminSub = "admin-1" // seeded as super-admin in newAdminServer

type discardAccessRecorder struct{}

func (discardAccessRecorder) Record(context.Context, accesslog.Entry) error { return nil }

type testAuthorizationResourceCatalog struct{}

func (testAuthorizationResourceCatalog) List(context.Context, string, AuthorizationResourceQuery) (AuthorizationResourceList, error) {
	return AuthorizationResourceList{}, nil
}

func (testAuthorizationResourceCatalog) Resolve(_ context.Context, resourceType, resourceID string) (AuthorizationResource, error) {
	return AuthorizationResource{ID: resourceID, Name: "Test " + resourceType + " " + resourceID}, nil
}

type collectedDecisions struct {
	mu   sync.Mutex
	rows []decisionlog.Entry
}

func (c *collectedDecisions) Record(entry decisionlog.Entry) {
	c.mu.Lock()
	c.rows = append(c.rows, entry)
	c.mu.Unlock()
}

func (c *collectedDecisions) Snapshot() []decisionlog.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]decisionlog.Entry(nil), c.rows...)
}

// newAdminServer builds a full server with the admin API mounted: a stub token
// verifier (token==subject) and adminSub seeded as super-admin (wildcard grant)
// so RequireAdmin passes for Bearer adminSub.
func newAdminServer(t *testing.T, sessions ...UserSessionRevoker) (*gin.Engine, *authz.Enforcer, *gorm.DB, *auth.UserStore) {
	r, e, db, users, _ := newAdminServerWithDecisions(t, sessions...)
	return r, e, db, users
}

func newAdminServerWithDecisions(t *testing.T, sessions ...UserSessionRevoker) (*gin.Engine, *authz.Enforcer, *gorm.DB, *auth.UserStore, *collectedDecisions) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e, err := authz.New(db)
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	if err := e.Grant(adminSub, "*", "*"); err != nil { // make adminSub a super-admin
		t.Fatalf("grant super-admin: %v", err)
	}
	users := auth.NewUserStore(db)
	if err := db.Create(&model.User{ID: adminSub, Account: adminSub, Enabled: true}).Error; err != nil {
		t.Fatalf("create admin account: %v", err)
	}
	// Mount the rbac_basic write routes for the test. In production only the
	// enterprise build registers a mounter; a community deployment registers
	// none and the routes 404. These tests are about the RBAC + guarded-service
	// chain, so they register the routes and put the tier in force — the
	// entitlement layer has its own tests in extension/adminwrite.
	adminwrite.ResetForTest()
	finegrained.ResetForTest()
	entitlement.SetGateForTest(entitlement.GateFunc(func() entitlement.Snapshot {
		return entitlement.Snapshot{Licensed: true, Edition: licverify.EditionProfessional}
	}))
	adminwrite.RegisterMounter(licverify.EditionProfessional, adminwrite.Routes)
	finegrained.Register(licverify.EditionProfessional)
	decisions := &collectedDecisions{}
	var sessionRevoker UserSessionRevoker = sessionRevokerFunc(func(context.Context, string) error { return nil })
	if len(sessions) > 0 {
		sessionRevoker = sessions[0]
	}
	r := New(Deps{
		Enforcer: e, DB: db, Directory: directory.New(db), Users: users,
		Audit:                  audit.New(db),
		AccessLog:              discardAccessRecorder{},
		Decisions:              decisions,
		TokenVerifier:          stubVerifier{},
		SessionRevoker:         sessionRevoker,
		AuthorizationResources: testAuthorizationResourceCatalog{},
	})
	return r, e, db, users, decisions
}

// adminReq issues a request authenticated as the seeded super-admin.
func adminReq(t *testing.T, r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return tokReq(t, r, method, path, body, adminSub)
}

// tokReq issues a request with an explicit bearer token ("" = no header).
func tokReq(t *testing.T, r *gin.Engine, method, path string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestAdminAuthGate(t *testing.T) {
	r, _, _, _ := newAdminServer(t)
	const path = "/api/safe/v1/admin/roles"

	// no token -> 401
	if w := tokReq(t, r, http.MethodGet, path, nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: want 401, got %d", w.Code)
	}
	// invalid token -> 401
	if w := tokReq(t, r, http.MethodGet, path, nil, "bad"); w.Code != http.StatusUnauthorized {
		t.Errorf("bad token: want 401, got %d", w.Code)
	}
	// valid token, non-admin subject -> 403
	if w := tokReq(t, r, http.MethodGet, path, nil, "random-user"); w.Code != http.StatusForbidden {
		t.Errorf("non-admin: want 403, got %d", w.Code)
	}
	// valid super-admin -> 200
	if w := adminReq(t, r, http.MethodGet, path, nil); w.Code != http.StatusOK {
		t.Errorf("admin: want 200, got %d (%s)", w.Code, w.Body.String())
	}
}

func grantAdminSurface(t *testing.T, e *authz.Enforcer, roleID string) {
	t.Helper()
	if err := e.Grant(roleID, "safe_admin:console", "manage"); err != nil {
		t.Fatalf("grant admin surface: %v", err)
	}
}

func grantRoleOps(t *testing.T, e *authz.Enforcer, roleID, resourceType string, ops ...string) {
	t.Helper()
	for _, op := range ops {
		if err := e.Grant(roleID, resourceType+":*", op); err != nil {
			t.Fatalf("grant %s:%s to %s: %v", resourceType, op, roleID, err)
		}
	}
}

func bindRole(t *testing.T, e *authz.Enforcer, accessorID, roleID string) {
	t.Helper()
	if err := e.AssignRole(accessorID, roleID); err != nil {
		t.Fatalf("bind role: %v", err)
	}
}

func TestThreeAdminRolesUseEndpointLevelPermissions(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()

	const (
		adminRole    = "role-admin"
		securityRole = "role-security"
		auditRole    = "role-audit"
		adminUser    = "u-admin-role"
		securityUser = "u-security-role"
		auditUser    = "u-audit-role"
	)
	for _, roleID := range []string{adminRole, securityRole, auditRole} {
		grantAdminSurface(t, e, roleID)
	}
	grantRoleOps(t, e, adminRole, "admin-user", "view", "create", "edit", "delete", "toggle", "reset-password")
	grantRoleOps(t, e, adminRole, "admin-dept", "view", "create", "edit", "delete", "members")
	grantRoleOps(t, e, securityRole, "admin-user", "view", "toggle", "reset-password")
	grantRoleOps(t, e, securityRole, "admin-role", "view", "create", "edit", "delete", "members", "permissions")
	grantRoleOps(t, e, securityRole, "admin-authz", "view", "grant", "revoke")
	grantRoleOps(t, e, auditRole, "admin-user", "view")
	grantRoleOps(t, e, auditRole, "admin-role", "view")
	grantRoleOps(t, e, auditRole, "admin-authz", "view")
	grantRoleOps(t, e, auditRole, "admin-audit", "view")
	grantRoleOps(t, e, adminRole, "admin-audit", "view")

	for _, userID := range []string{adminUser, securityUser, auditUser, "target-user", "grant-target-user"} {
		if err := users.CreateLocalUser(ctx, &model.User{ID: userID, Account: userID, Name: userID, Enabled: true}, "pw-init0"); err != nil {
			t.Fatalf("create user %s: %v", userID, err)
		}
	}
	if err := db.Create(&model.Role{ID: "target-role", Name: "target-role", Source: model.RoleSourceCustom}).Error; err != nil {
		t.Fatalf("create target role: %v", err)
	}
	bindRole(t, e, adminUser, adminRole)
	bindRole(t, e, securityUser, securityRole)
	bindRole(t, e, auditUser, auditRole)

	createUser := func(account string) gin.H {
		return gin.H{"account": account, "name": account, "password": "pw-init0"}
	}
	createRole := func(name string) gin.H {
		return gin.H{"id": name, "name": name}
	}
	bindTarget := gin.H{"accessor_id": "target-user", "role_id": "target-role"}
	// Authorization-management payloads: an object grant on a concrete catalog
	// instance, and a role-permission grant over the whole catalog type.
	seedCatalogOps(t, db, "catalog", "view_detail")
	grantObject := gin.H{
		"accessor_id": "grant-target-user",
		"resource":    gin.H{"type": "catalog", "id": "c1"},
		"operations":  []string{"view_detail"},
	}
	revokeObject := gin.H{"grant_id": "unknown-grant"}
	rolePermission := gin.H{"resource": gin.H{"type": "catalog", "id": "*"}, "operations": []string{"view_detail"}}
	const (
		rolePermsPath = "/api/safe/v1/admin/roles/target-role/permissions"
		policiesPath  = "/api/safe/v1/admin/policies?resource_type=catalog&resource_id=c1"
	)

	cases := []struct {
		name, token, method, path string
		body                      any
		want                      int
	}{
		{"admin creates user", adminUser, http.MethodPost, "/api/safe/v1/admin/users", createUser("admin-created"), http.StatusCreated},
		{"admin cannot create role", adminUser, http.MethodPost, "/api/safe/v1/admin/roles", createRole("admin-role-created"), http.StatusForbidden},
		{"admin cannot bind role", adminUser, http.MethodPost, "/api/safe/v1/admin/role-bindings", bindTarget, http.StatusForbidden},
		{"old audit query retired for admin", adminUser, http.MethodGet, "/api/safe/v1/admin/audit-logs", nil, http.StatusNotFound},
		{"security cannot create user", securityUser, http.MethodPost, "/api/safe/v1/admin/users", createUser("security-created-user"), http.StatusForbidden},
		{"security toggles user", securityUser, http.MethodPut, "/api/safe/v1/admin/users/target-user", gin.H{"enabled": false}, http.StatusNoContent},
		{"security cannot edit user profile", securityUser, http.MethodPut, "/api/safe/v1/admin/users/target-user", gin.H{"name": "changed"}, http.StatusForbidden},
		{"security creates role", securityUser, http.MethodPost, "/api/safe/v1/admin/roles", createRole("security-role-created"), http.StatusCreated},
		{"security binds role", securityUser, http.MethodPost, "/api/safe/v1/admin/role-bindings", bindTarget, http.StatusNoContent},
		{"old audit query retired for security", securityUser, http.MethodGet, "/api/safe/v1/admin/audit-logs", nil, http.StatusNotFound},
		{"audit cannot create user", auditUser, http.MethodPost, "/api/safe/v1/admin/users", createUser("audit-created-user"), http.StatusForbidden},
		{"audit cannot create role", auditUser, http.MethodPost, "/api/safe/v1/admin/roles", createRole("audit-role-created"), http.StatusForbidden},
		{"audit cannot bind role", auditUser, http.MethodPost, "/api/safe/v1/admin/role-bindings", bindTarget, http.StatusForbidden},
		{"old audit query retired for auditor", auditUser, http.MethodGet, "/api/safe/v1/admin/audit-logs", nil, http.StatusNotFound},

		// Authorization management: security owns the writes, audit reviews them,
		// admin (system operations) holds neither.
		{"admin cannot grant object", adminUser, http.MethodPost, objectGrantsPath, grantObject, http.StatusForbidden},
		{"admin cannot revoke object", adminUser, http.MethodDelete, objectGrantsPath, revokeObject, http.StatusForbidden},
		{"admin cannot configure role permissions", adminUser, http.MethodPost, rolePermsPath, rolePermission, http.StatusForbidden},
		{"admin cannot review policies", adminUser, http.MethodGet, policiesPath, nil, http.StatusForbidden},
		{"security grants object", securityUser, http.MethodPost, objectGrantsPath, grantObject, http.StatusNoContent},
		{"security reviews policies", securityUser, http.MethodGet, policiesPath, nil, http.StatusOK},
		{"security configures role permissions", securityUser, http.MethodPost, rolePermsPath, rolePermission, http.StatusNoContent},
		{"security revokes role permissions", securityUser, http.MethodDelete, rolePermsPath, rolePermission, http.StatusNoContent},
		{"security revokes object", securityUser, http.MethodDelete, objectGrantsPath, revokeObject, http.StatusNoContent},
		{"audit reviews policies", auditUser, http.MethodGet, policiesPath, nil, http.StatusOK},
		{"audit reads role permissions", auditUser, http.MethodGet, rolePermsPath, nil, http.StatusOK},
		{"audit cannot grant object", auditUser, http.MethodPost, objectGrantsPath, grantObject, http.StatusForbidden},
		{"audit cannot revoke object", auditUser, http.MethodDelete, objectGrantsPath, revokeObject, http.StatusForbidden},
		{"audit cannot configure role permissions", auditUser, http.MethodPost, rolePermsPath, rolePermission, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if w := tokReq(t, r, c.method, c.path, c.body, c.token); w.Code != c.want {
				t.Fatalf("want %d, got %d: %s", c.want, w.Code, w.Body.String())
			}
		})
	}
}

func TestThreeAdminRoleBindingsAreMutuallyExclusive(t *testing.T) {
	r, _, _, users := newAdminServer(t)
	ctx := t.Context()
	const accessorID = "three-admin-target"
	if err := users.CreateLocalUser(ctx, &model.User{ID: accessorID, Account: accessorID, Name: accessorID, Enabled: true}, "pw-init0"); err != nil {
		t.Fatalf("create user: %v", err)
	}
	for _, roleID := range threeAdminRoleIDs {
		if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles", gin.H{
			"id": roleID, "name": roleID,
		}); w.Code != http.StatusCreated {
			t.Fatalf("create role %s: want 201, got %d: %s", roleID, w.Code, w.Body.String())
		}
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
		"accessor_id": accessorID,
		"role_id":     threeAdminRoleIDs[0],
	}); w.Code != http.StatusNoContent {
		t.Fatalf("bind first three-admin role: want 204, got %d: %s", w.Code, w.Body.String())
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
		"accessor_id": accessorID,
		"role_id":     threeAdminRoleIDs[1],
	}); w.Code != http.StatusConflict {
		t.Fatalf("bind second three-admin role: want 409, got %d: %s", w.Code, w.Body.String())
	}
}

// TestRoleBindingEscalationGuards covers the three ways a role-manager (the
// `security` admin holds admin-role:members) could previously promote itself to
// platform administrator without any other administrator's involvement:
// binding super_admin, binding a system role to itself, and — via the two
// sibling routes — minting a wildcard policy or grabbing safe_admin directly.
func TestRoleBindingEscalationGuards(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	seedCatalogOps(t, db, "agent", "use")
	ctx := t.Context()

	const (
		securityUser   = "u-security-esc"
		securityRole   = "role-security-esc"
		superRoleID    = "role-super-esc"
		businessRoleID = "role-business-esc"
		victim         = "u-victim-esc"
	)
	for _, id := range []string{securityUser, victim} {
		if err := users.CreateLocalUser(ctx, &model.User{ID: id, Account: id, Name: id, Enabled: true}, "pw-init0"); err != nil {
			t.Fatalf("create user %s: %v", id, err)
		}
	}
	// The seeded super_admin role is identified by NAME, so the row must carry it.
	if err := db.Create(&model.Role{ID: superRoleID, Name: superAdminRoleName, Source: model.RoleSourceSystem}).Error; err != nil {
		t.Fatalf("create super role: %v", err)
	}
	if err := db.Create(&model.Role{ID: businessRoleID, Name: "builder", Source: model.RoleSourceBusiness}).Error; err != nil {
		t.Fatalf("create business role: %v", err)
	}
	if err := e.Grant(superRoleID, "*", "*"); err != nil {
		t.Fatalf("grant super role: %v", err)
	}
	// security: may administer (safe_admin) and may manage role membership and
	// authorization — exactly the seeded grant set.
	grantRoleOps(t, e, securityRole, "safe_admin", "manage")
	grantRoleOps(t, e, securityRole, "admin-role", "members")
	grantRoleOps(t, e, securityRole, "admin-authz", "grant")
	bindRole(t, e, securityUser, securityRole)

	// super_admin is a seed-fixed singleton: no caller may add a holder, and a
	// holder may not appoint a successor either — there is no succession through
	// this API at all.
	t.Run("role-manager cannot bind super_admin", func(t *testing.T) {
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
			"accessor_id": victim, "role_id": superRoleID,
		}, securityUser); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("super_admin cannot appoint another super_admin", func(t *testing.T) {
		if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
			"accessor_id": victim, "role_id": superRoleID,
		}); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("super_admin binding cannot be removed either", func(t *testing.T) {
		if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/role-bindings", gin.H{
			"accessor_id": adminSub, "role_id": superRoleID,
		}); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("cannot self-bind a system role", func(t *testing.T) {
		sysRole := "role-system-esc"
		if err := db.Create(&model.Role{ID: sysRole, Name: "ops", Source: model.RoleSourceSystem}).Error; err != nil {
			t.Fatal(err)
		}
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
			"accessor_id": securityUser, "role_id": sysRole,
		}, securityUser); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})

	// Ordinary role assignment — including to oneself — must keep working.
	t.Run("self-binding a business role still allowed", func(t *testing.T) {
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings", gin.H{
			"accessor_id": securityUser, "role_id": businessRoleID,
		}, securityUser); w.Code != http.StatusNoContent {
			t.Fatalf("want 204, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("custom role cannot be granted a wildcard type or operation", func(t *testing.T) {
		if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles", gin.H{
			"id": "role-custom-esc", "name": "custom-esc",
		}); w.Code != http.StatusCreated {
			t.Fatalf("create custom role: %d %s", w.Code, w.Body.String())
		}
		for _, body := range []gin.H{
			{"resource": gin.H{"type": "*", "id": "*"}, "operations": []string{"view_detail"}},
			{"resource": gin.H{"type": "agent", "id": "*"}, "operations": []string{"*"}},
		} {
			if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles/role-custom-esc/permissions", body, securityUser); w.Code != http.StatusBadRequest {
				t.Fatalf("want 400 for %v, got %d: %s", body, w.Code, w.Body.String())
			}
		}
		// Whole-type grants (concrete type, id "*") remain the documented use.
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles/role-custom-esc/permissions", gin.H{
			"resource": gin.H{"type": "agent", "id": "*"}, "operations": []string{"use"},
		}, securityUser); w.Code != http.StatusNoContent {
			t.Fatalf("whole-type grant should still work: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("admin console cannot be granted to a custom role either", func(t *testing.T) {
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles/role-custom-esc/permissions", gin.H{
			"resource": gin.H{"type": adminConsoleResourceType, "id": "console"}, "operations": []string{"manage"},
		}, securityUser); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("admin console cannot be object-granted", func(t *testing.T) {
		if w := tokReq(t, r, http.MethodPost, "/api/safe/v1/admin/object-grants", gin.H{
			"accessor_id": securityUser,
			"resource":    gin.H{"type": adminConsoleResourceType, "id": "console"},
			"operations":  []string{"manage"},
		}, securityUser); w.Code != http.StatusForbidden {
			t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
		}
	})
}

func TestUserUpdateAndDelete(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	ctx := t.Context()
	u := &model.User{ID: "u-1", Account: "bob", Name: "Bob", Enabled: true}
	if err := users.CreateLocalUser(ctx, u, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	_ = e.AssignRole("u-1", "role-x")
	_ = e.GrantObjectPermission("u-1", "agent", "a1", "use")

	w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1",
		map[string]any{"name": "Bobby", "enabled": false})
	if w.Code != http.StatusNoContent {
		t.Fatalf("update: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	var got model.User
	db.First(&got, "id = ?", "u-1")
	if got.Name != "Bobby" || got.Enabled {
		t.Errorf("update not applied: %+v", got)
	}

	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/ghost", map[string]any{"name": "x"}); w.Code != http.StatusNotFound {
		t.Errorf("update ghost: want 404, got %d", w.Code)
	}

	w = adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/users/u-1", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	var n int64
	db.Model(&model.User{}).Where("id = ?", "u-1").Count(&n)
	if n != 0 {
		t.Error("user row not deleted")
	}
	roles, _ := e.RolesForAccessor("u-1")
	if len(roles) != 0 {
		t.Errorf("role binding not purged: %v", roles)
	}
	if ok, _ := e.Check("u-1", "agent", "a1", "use"); ok {
		t.Error("direct grant not purged")
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/users/u-1", nil); w.Code != http.StatusNotFound {
		t.Errorf("delete twice: want 404, got %d", w.Code)
	}
}

func TestDepartmentCRUD(t *testing.T) {
	r, _, db, _ := newAdminServer(t)

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments",
		map[string]any{"id": "d-root", "name": "Root"}); w.Code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%s)", w.Code, w.Body.String())
	}
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments",
		map[string]any{"id": "d-child", "name": "Child", "parent_id": "d-root"}); w.Code != http.StatusCreated {
		t.Fatalf("create child: %d", w.Code)
	}

	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/departments/d-child",
		map[string]any{"name": "Kid"}); w.Code != http.StatusNoContent {
		t.Fatalf("update: %d", w.Code)
	}
	var d model.Department
	db.First(&d, "id = ?", "d-child")
	if d.Name != "Kid" {
		t.Errorf("rename not applied: %q", d.Name)
	}

	// delete non-empty root -> 409
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-root", nil); w.Code != http.StatusConflict {
		t.Errorf("delete non-empty: want 409, got %d", w.Code)
	}
	// delete empty child -> 204, then empty root -> 204
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-child", nil); w.Code != http.StatusNoContent {
		t.Errorf("delete child: want 204, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-root", nil); w.Code != http.StatusNoContent {
		t.Errorf("delete root: want 204, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/ghost", nil); w.Code != http.StatusNotFound {
		t.Errorf("delete ghost: want 404, got %d", w.Code)
	}

	// member guard
	db.Create(&model.Department{ID: "d-hr", Name: "HR"})
	db.Create(&model.UserDepartment{UserID: "u-x", DepartmentID: "d-hr"})
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-hr", nil); w.Code != http.StatusConflict {
		t.Errorf("delete dept-with-member: want 409, got %d", w.Code)
	}
}

// A MySQL UPDATE that assigns the current values reports zero affected rows.
// Saving a freshly created department without edits must therefore succeed,
// rather than treating the zero count as a missing department.
func TestDepartmentCreateThenSaveWithoutChanges(t *testing.T) {
	r, _, _, _ := newAdminServer(t)

	create := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments",
		map[string]any{"name": "No-op", "type": "dept"})
	if create.Code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%s)", create.Code, create.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.ID == "" {
		t.Fatal("create response did not return the generated department id")
	}

	save := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/departments/"+created.ID,
		map[string]any{
			"name": "No-op", "parent_id": "", "type": "dept",
			"manager_id": "", "code": "", "email": "", "remark": "",
		})
	if save.Code != http.StatusNoContent {
		t.Fatalf("save without changes: want 204, got %d (%s)", save.Code, save.Body.String())
	}
}

func TestRoleCRUDAndBuiltInProtection(t *testing.T) {
	r, e, db, _ := newAdminServer(t)
	seedCatalogOps(t, db, "audit", "list")
	db.Create(&model.Role{ID: "sys-1", Name: "超级管理员", Source: model.RoleSourceSystem})

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles",
		map[string]any{"id": "c-1", "name": "Auditors", "description": "read logs"}); w.Code != http.StatusCreated {
		t.Fatalf("create role: %d (%s)", w.Code, w.Body.String())
	}

	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/roles", nil)
	var list struct {
		Roles []struct {
			ID        string `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"roles"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Roles) != 2 {
		t.Fatalf("list: want 2 roles, got %d", len(list.Roles))
	}
	if list.Roles[0].CreatedAt == "" || list.Roles[1].CreatedAt == "" {
		t.Fatalf("list role created_at should be returned: %+v", list.Roles)
	}

	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/roles/c-1", map[string]any{"name": "Audit Team"}); w.Code != http.StatusNoContent {
		t.Errorf("update custom: want 204, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/roles/sys-1", map[string]any{"name": "hax"}); w.Code != http.StatusForbidden {
		t.Errorf("update built-in: want 403, got %d", w.Code)
	}
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/roles/sys-1", nil); w.Code != http.StatusForbidden {
		t.Errorf("delete built-in: want 403, got %d", w.Code)
	}

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/roles/c-1/permissions",
		map[string]any{"resource": map[string]string{"type": "audit", "id": "*"}, "operations": []string{"list"}}); w.Code != http.StatusNoContent {
		t.Fatalf("grant role perm: %d (%s)", w.Code, w.Body.String())
	}
	_ = e.AssignRole("u-9", "c-1")
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/roles/c-1", nil)
	var detail struct {
		CreatedAt   string   `json:"created_at"`
		Members     []string `json:"members"`
		Permissions []struct {
			Resource map[string]string `json:"resource"`
		} `json:"permissions"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	if detail.CreatedAt == "" {
		t.Error("detail role created_at should be returned")
	}
	if len(detail.Members) != 1 || detail.Members[0] != "u-9" {
		t.Errorf("members = %v", detail.Members)
	}
	if len(detail.Permissions) != 1 || detail.Permissions[0].Resource["type"] != "audit" {
		t.Errorf("permissions = %v", detail.Permissions)
	}

	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/roles/c-1", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete custom: %d", w.Code)
	}
	if members, _ := e.RoleMembers("c-1"); len(members) != 0 {
		t.Errorf("role binding not purged on delete: %v", members)
	}
	if w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/roles/ghost", nil); w.Code != http.StatusNotFound {
		t.Errorf("get ghost role: want 404, got %d", w.Code)
	}
}

func TestRoleIdentifierConflictReturnsExistingRoleID(t *testing.T) {
	r, _, _, _ := newAdminServer(t)
	const path = "/api/safe/v1/admin/roles"
	if w := adminReq(t, r, http.MethodPost, path, map[string]any{"id": "same-first", "name": " Same "}); w.Code != http.StatusCreated {
		t.Fatalf("create first role: %d (%s)", w.Code, w.Body.String())
	}
	w := adminReq(t, r, http.MethodPost, path, map[string]any{"id": "same-second", "name": "same"})
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate create: want 409, got %d (%s)", w.Code, w.Body.String())
	}
	var body struct {
		ErrorCode    string         `json:"error_code"`
		ErrorDetails map[string]any `json:"error_details"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	if body.ErrorCode != "RESOURCE_EXISTED" {
		t.Errorf("error code = %q, want RESOURCE_EXISTED", body.ErrorCode)
	}
	if body.ErrorDetails["existing_id"] != "same-first" {
		t.Errorf("existing_id = %v, want same-first", body.ErrorDetails["existing_id"])
	}
	if w := adminReq(t, r, http.MethodPut, path+"/same-second", map[string]any{"name": "other"}); w.Code != http.StatusNotFound {
		t.Fatalf("unexpected duplicate role exists before rename check: %d (%s)", w.Code, w.Body.String())
	}
	if w := adminReq(t, r, http.MethodPost, path, map[string]any{"id": "other", "name": "other"}); w.Code != http.StatusCreated {
		t.Fatalf("create second role: %d (%s)", w.Code, w.Body.String())
	}
	if w := adminReq(t, r, http.MethodPut, path+"/other", map[string]any{"name": " SAME "}); w.Code != http.StatusConflict {
		t.Errorf("duplicate rename: want 409, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestUserListSearchAndFindByAccount(t *testing.T) {
	r, _, _, users := newAdminServer(t)
	ctx := t.Context()
	for _, u := range []*model.User{
		{ID: "u-a", Account: "alice", Name: "Alice", Enabled: true},
		{ID: "u-b", Account: "bob", Name: "Bobby", Enabled: true},
		{ID: "u-c", Account: "carol", Name: "Alicia", Enabled: true},
	} {
		if err := users.CreateLocalUser(ctx, u, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}

	// list all
	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users", nil)
	var list struct {
		Users []directory.UserSummary `json:"users"`
		Total int                     `json:"total"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if list.Total != 4 || len(list.Users) != 4 {
		t.Fatalf("list all: total=%d len=%d", list.Total, len(list.Users))
	}

	// search "ali" matches alice(account) + Alicia(name)
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users?search=ali", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if list.Total != 2 {
		t.Errorf("search ali: want 2, got %d", list.Total)
	}

	// exact account lookup
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users?account=bob", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Users) != 1 || list.Users[0].ID != "u-b" {
		t.Errorf("account=bob: %v", list.Users)
	}

	// account miss -> empty, not 404
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users?account=ghost", nil)
	if w.Code != http.StatusOK {
		t.Errorf("account miss: want 200, got %d", w.Code)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Users) != 0 {
		t.Errorf("account miss: want empty, got %v", list.Users)
	}
}

func TestUserListExcludeAppAccounts(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	for _, user := range []model.User{
		{ID: "storage", Account: "team-app", Enabled: true, AccountType: model.AccountTypeApp},
		{ID: "member", Account: "team-member", Enabled: true, AccountType: model.AccountTypeOther},
	} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		total int
		first string
	}{
		{"search=team&limit=1", 2, "storage"},
		{"search=team&limit=1&exclude_app_accounts=true", 1, "member"},
		{"account=team-app", 1, "storage"},
		{"account=team-app&exclude_app_accounts=true", 0, ""},
	} {
		w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users?"+tc.query, nil)
		var list struct {
			Users []directory.UserSummary `json:"users"`
			Total int                     `json:"total"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil {
			t.Fatalf("%s: %d %s", tc.query, w.Code, w.Body.String())
		}
		if list.Total != tc.total || (tc.first == "" && len(list.Users) != 0) ||
			(tc.first != "" && (len(list.Users) != 1 || list.Users[0].ID != tc.first)) {
			t.Errorf("%s: unexpected result %+v", tc.query, list)
		}
	}
}

func TestDepartmentDetailAndMembers(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	db.Create(&model.Department{ID: "d-eng", Name: "Engineering"})
	db.Create(&model.Department{ID: "d-eng-be", Name: "Backend", ParentID: "d-eng"})
	db.Create(&model.User{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true})
	db.Create(&model.User{ID: "u-2", Account: "bob", Name: "Bob", Enabled: true})
	db.Create(&model.UserDepartment{UserID: "u-1", DepartmentID: "d-eng"})
	db.Create(&model.UserDepartment{UserID: "u-2", DepartmentID: "d-eng"})

	// single detail
	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments/d-eng", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("dept detail: %d", w.Code)
	}
	var d model.Department
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	if d.Name != "Engineering" {
		t.Errorf("dept detail name = %q", d.Name)
	}
	if w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments/ghost", nil); w.Code != http.StatusNotFound {
		t.Errorf("dept detail ghost: want 404, got %d", w.Code)
	}

	// flat list (no parent_id) -> both depts
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments", nil)
	var flat struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &flat)
	if flat.Total != 2 {
		t.Errorf("flat list total = %d, want 2", flat.Total)
	}

	// scoped (parent_id=d-eng) -> only the child
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments?parent_id=d-eng", nil)
	var scoped struct {
		Departments []model.Department `json:"departments"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &scoped)
	if len(scoped.Departments) != 1 || scoped.Departments[0].ID != "d-eng-be" {
		t.Errorf("scoped children = %v", scoped.Departments)
	}

	// members
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments/d-eng/members", nil)
	var mem struct {
		Users []directory.UserSummary `json:"users"`
		Total int                     `json:"total"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &mem)
	if mem.Total != 2 {
		t.Errorf("dept members total = %d, want 2", mem.Total)
	}
}

func TestRoleBindingsListAndUnbind(t *testing.T) {
	r, e, db, _ := newAdminServer(t)
	db.Create(&model.User{ID: "u-1", Account: "u1", Name: "U1", Enabled: true})
	db.Create(&model.Role{ID: "r-a", Name: "RoleA", Source: model.RoleSourceCustom})

	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings",
		map[string]any{"accessor_id": "u-1", "role_id": "r-a"}); w.Code != http.StatusNoContent {
		t.Fatalf("bind: %d", w.Code)
	}
	_ = e.AssignRole("u-1", "r-b")

	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/role-bindings?accessor_id=u-1", nil)
	var resp struct {
		RoleIDs []string `json:"role_ids"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if len(resp.RoleIDs) != 2 {
		t.Fatalf("role_ids = %v", resp.RoleIDs)
	}

	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/role-bindings",
		map[string]any{"accessor_id": "u-1", "role_id": "r-a"}); w.Code != http.StatusNoContent {
		t.Fatalf("unbind: %d", w.Code)
	}
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/role-bindings?accessor_id=u-1", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if len(resp.RoleIDs) != 1 || resp.RoleIDs[0] != "r-b" {
		t.Errorf("after unbind role_ids = %v", resp.RoleIDs)
	}

	if w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/role-bindings", nil); w.Code != http.StatusBadRequest {
		t.Errorf("missing accessor_id: want 400, got %d", w.Code)
	}
}

// Binding must reference an existing accessor (user/department/group) and an
// existing role — a typo'd accessor (e.g. an account NAME instead of its ID)
// must fail loudly, not 204 into a grant that never matches at enforce time.
func TestRoleBindingValidatesAccessorAndRole(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	db.Create(&model.User{ID: "u-real", Account: "real", Name: "Real", Enabled: true})
	db.Create(&model.Role{ID: "r-real", Name: "RoleReal", Source: model.RoleSourceCustom})

	// account name passed where the user ID belongs -> 400
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings",
		map[string]any{"accessor_id": "real", "role_id": "r-real"}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown accessor: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	// unknown role -> 400
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings",
		map[string]any{"accessor_id": "u-real", "role_id": "r-ghost"}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown role: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	// both valid -> 204
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings",
		map[string]any{"accessor_id": "u-real", "role_id": "r-real"}); w.Code != http.StatusNoContent {
		t.Errorf("valid bind: want 204, got %d (%s)", w.Code, w.Body.String())
	}

	// department and group accessors are also valid binding subjects
	db.Create(&model.Department{ID: "d-1", Name: "Dept"})
	db.Create(&model.Group{ID: "g-1", Name: "Group"})
	for _, id := range []string{"d-1", "g-1"} {
		if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/role-bindings",
			map[string]any{"accessor_id": id, "role_id": "r-real"}); w.Code != http.StatusNoContent {
			t.Errorf("bind %s: want 204, got %d (%s)", id, w.Code, w.Body.String())
		}
	}
}

func TestDepartmentMembershipWrite(t *testing.T) {
	r, _, db, users := newAdminServer(t)
	ctx := t.Context()
	db.Create(&model.Department{ID: "d-eng", Name: "Engineering"})
	for _, u := range []*model.User{
		{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true},
		{ID: "u-2", Account: "bob", Name: "Bob", Enabled: true},
	} {
		if err := users.CreateLocalUser(ctx, u, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}

	// assign two members
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments/d-eng/members",
		map[string]any{"user_ids": []string{"u-1", "u-2"}}); w.Code != http.StatusNoContent {
		t.Fatalf("add members: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	// idempotent re-add -> still 204, no duplicate row
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments/d-eng/members",
		map[string]any{"user_ids": []string{"u-1"}}); w.Code != http.StatusNoContent {
		t.Fatalf("re-add: want 204, got %d", w.Code)
	}
	var n int64
	db.Model(&model.UserDepartment{}).Where("department_id = ?", "d-eng").Count(&n)
	if n != 2 {
		t.Fatalf("membership rows = %d, want 2 (idempotent)", n)
	}

	// GET members reflects the writes
	w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments/d-eng/members", nil)
	var mem struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &mem)
	if mem.Total != 2 {
		t.Errorf("members total = %d, want 2", mem.Total)
	}

	// user detail shows the department
	w = adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/users/u-1", nil)
	var detail struct {
		Departments []string `json:"departments"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	if len(detail.Departments) != 1 || detail.Departments[0] != "d-eng" {
		t.Errorf("user departments = %v", detail.Departments)
	}

	// unknown user -> 400 (nothing written)
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments/d-eng/members",
		map[string]any{"user_ids": []string{"ghost"}}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown user: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	// unknown department -> 404
	if w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments/ghost/members",
		map[string]any{"user_ids": []string{"u-1"}}); w.Code != http.StatusNotFound {
		t.Errorf("unknown dept: want 404, got %d", w.Code)
	}

	// remove one member (idempotent: a non-member id is ignored)
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-eng/members",
		map[string]any{"user_ids": []string{"u-1", "never-was"}}); w.Code != http.StatusNoContent {
		t.Fatalf("remove member: want 204, got %d", w.Code)
	}
	db.Model(&model.UserDepartment{}).Where("department_id = ?", "d-eng").Count(&n)
	if n != 1 {
		t.Errorf("after remove rows = %d, want 1", n)
	}

	// still one member -> department delete remains blocked (409)
	if w := adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-eng", nil); w.Code != http.StatusConflict {
		t.Errorf("delete dept with member: want 409, got %d", w.Code)
	}
}

func TestAuditTrail(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	if err := db.Model(&model.User{}).Where("id = ?", adminSub).Updates(map[string]any{
		"account": "admin", "name": "Administrator",
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Three committed mutations: create dept (POST, no :id), rename it (PUT,
	// :id), and delete it. A missing-user delete is a 404, not a business fact.
	adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments",
		map[string]any{"id": "d-1", "name": "Root"})
	adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/departments/d-1",
		map[string]any{"name": "Renamed"})
	adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/departments/d-1", nil)
	adminReq(t, r, http.MethodDelete, "/api/safe/v1/admin/users/ghost", nil)
	// a GET must NOT be audited (no feedback loop on the read path)
	adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/departments", nil)

	var total int64
	db.Model(&model.AuditLog{}).Count(&total)
	if total != 3 {
		t.Fatalf("audit rows = %d, want 3 (GET and failed delete excluded)", total)
	}

	store := audit.New(db)
	// The retired HTTP adapter stays absent; historical rows remain readable
	// directly for migration/verification without creating a second query API.
	if w := adminReq(t, r, http.MethodGet, "/api/safe/v1/admin/audit-logs", nil); w.Code != http.StatusNotFound {
		t.Fatalf("retired audit query = %d, want 404", w.Code)
	}
	users, count, err := store.List(t.Context(), audit.Filter{Resource: "users"})
	if err != nil || count != 0 || len(users) != 0 {
		t.Fatalf("failed user delete created audit facts: total=%d len=%d err=%v", count, len(users), err)
	}

	depts, count, err := store.List(t.Context(), audit.Filter{Resource: "departments"})
	if err != nil || count != 3 {
		t.Errorf("resource=departments: total=%d, err=%v, want 3", count, err)
	}
	var deleteDept *model.AuditLog
	for i := range depts {
		if depts[i].Method == http.MethodDelete {
			deleteDept = &depts[i]
			break
		}
	}
	if deleteDept == nil || deleteDept.TargetName != "Renamed" {
		t.Errorf("delete department target snapshot = %+v, want target_name Renamed", deleteDept)
	}
	var createDept *model.AuditLog
	for i := range depts {
		if depts[i].Method == http.MethodPost {
			createDept = &depts[i]
			break
		}
	}
	if createDept == nil || createDept.TargetID != "d-1" || createDept.TargetName != "Root" {
		t.Errorf("create department target snapshot = %+v, want d-1/Root", createDept)
	}

	failed, count, err := store.List(t.Context(), audit.Filter{FailedOnly: true})
	if err != nil || count != 0 || len(failed) != 0 {
		t.Errorf("failed_only must stay empty: total=%d logs=%+v err=%v", count, failed, err)
	}
}

func TestRoleManagementSuccessPersistsAuditBeforeChainAppend(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	const (
		securityUser = "role-audited-security-user"
		securityRole = "role-audited-security-role"
		memberUser   = "role-audited-member"
		roleID       = "role-audited-custom"
	)
	for _, userID := range []string{securityUser, memberUser} {
		if err := users.CreateLocalUser(t.Context(), &model.User{ID: userID, Account: userID, Name: userID, Enabled: true}, "pw-init0"); err != nil {
			t.Fatal(err)
		}
	}
	grantAdminSurface(t, e, securityRole)
	grantRoleOps(t, e, securityRole, "admin-role", "create", "edit", "delete", "members", "permissions")
	bindRole(t, e, securityUser, securityRole)
	seedCatalogOps(t, db, "catalog", "view_detail")

	request := func(requestID, method, path string, body any, want int) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+securityUser)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-request-id", requestID)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		var logs []model.AuditLog
		if err := db.Where("request_id = ?", requestID).Find(&logs).Error; err != nil {
			t.Fatal(err)
		}
		if len(logs) != 1 {
			t.Fatalf("request %q audit rows = %d, want 1: %+v", requestID, len(logs), logs)
		}
		if logs[0].ActorID != securityUser || logs[0].ChainState != model.AuditChainStatePending || logs[0].Seq != nil {
			t.Fatalf("request %q audit event = %+v, want pending event by %q", requestID, logs[0], securityUser)
		}
	}

	request("role-create", http.MethodPost, "/api/safe/v1/admin/roles", gin.H{"id": roleID, "name": "Initial role"}, http.StatusCreated)
	request("role-update", http.MethodPut, "/api/safe/v1/admin/roles/"+roleID, gin.H{"name": "Renamed role"}, http.StatusNoContent)
	permission := gin.H{"resource": gin.H{"type": "catalog", "id": "*"}, "operations": []string{"view_detail"}}
	request("role-grant", http.MethodPost, "/api/safe/v1/admin/roles/"+roleID+"/permissions", permission, http.StatusNoContent)
	request("role-revoke", http.MethodDelete, "/api/safe/v1/admin/roles/"+roleID+"/permissions", permission, http.StatusNoContent)
	binding := gin.H{"accessor_id": memberUser, "role_id": roleID}
	request("role-bind", http.MethodPost, "/api/safe/v1/admin/role-bindings", binding, http.StatusNoContent)
	request("role-unbind", http.MethodDelete, "/api/safe/v1/admin/role-bindings", binding, http.StatusNoContent)
	for _, requestID := range []string{"role-bind", "role-unbind"} {
		var bindingAudit model.AuditLog
		if err := db.Where("request_id = ?", requestID).First(&bindingAudit).Error; err != nil {
			t.Fatal(err)
		}
		if want := roleBindingTargetID(memberUser, roleID); bindingAudit.TargetID != want {
			t.Fatalf("%s target_id = %q, want binding %q", requestID, bindingAudit.TargetID, want)
		}
		if !strings.Contains(bindingAudit.TargetName, memberUser) || !strings.Contains(bindingAudit.TargetName, "Renamed role") {
			t.Fatalf("%s target_name = %q, want accessor and role snapshots", requestID, bindingAudit.TargetName)
		}
	}
	request("role-delete", http.MethodDelete, "/api/safe/v1/admin/roles/"+roleID, nil, http.StatusNoContent)

	var failureBody bytes.Buffer
	_ = json.NewEncoder(&failureBody).Encode(gin.H{"name": "after-delete"})
	failureReq := httptest.NewRequest(http.MethodPut, "/api/safe/v1/admin/roles/"+roleID, &failureBody)
	failureReq.Header.Set("Authorization", "Bearer "+securityUser)
	failureReq.Header.Set("Content-Type", "application/json")
	failureReq.Header.Set("x-request-id", "role-update-missing")
	failureResponse := httptest.NewRecorder()
	r.ServeHTTP(failureResponse, failureReq)
	if failureResponse.Code != http.StatusNotFound {
		t.Fatalf("missing role update = %d, want 404: %s", failureResponse.Code, failureResponse.Body.String())
	}
	var failedLogs []model.AuditLog
	if err := db.Where("request_id = ?", "role-update-missing").Find(&failedLogs).Error; err != nil {
		t.Fatal(err)
	}
	if len(failedLogs) != 0 {
		t.Fatalf("missing role update created audit facts: %+v", failedLogs)
	}
}

func TestRolePermissionBatchAuditsOneRequestOutcome(t *testing.T) {
	r, e, db, users := newAdminServer(t)
	const (
		securityUser = "batch-audit-security-user"
		securityRole = "batch-audit-security-role"
		roleID       = "batch-audit-role"
	)
	if err := users.CreateLocalUser(t.Context(), &model.User{ID: securityUser, Account: securityUser, Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Role{ID: roleID, Name: roleID, Source: model.RoleSourceCustom}).Error; err != nil {
		t.Fatal(err)
	}
	grantAdminSurface(t, e, securityRole)
	grantRoleOps(t, e, securityRole, "admin-role", "permissions")
	bindRole(t, e, securityUser, securityRole)
	seedCatalogOps(t, db, "catalog", "view_detail", "resource_manage")
	notGrantable := false
	if err := db.Create(&model.Operation{
		ResourceTypeID: "catalog", ID: "not-grantable", Name: "Not grantable", Grantable: &notGrantable,
	}).Error; err != nil {
		t.Fatal(err)
	}

	request := func(requestID string, operations []string, want int, wantAudit bool) {
		t.Helper()
		body, err := json.Marshal(gin.H{
			"resource":   gin.H{"type": "catalog", "id": "*"},
			"operations": operations,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/safe/v1/admin/roles/"+roleID+"/permissions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+securityUser)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-request-id", requestID)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("operations %v = %d, want %d: %s", operations, w.Code, want, w.Body.String())
		}
		var logs []model.AuditLog
		if err := db.Where("request_id = ?", requestID).Find(&logs).Error; err != nil {
			t.Fatal(err)
		}
		if wantAudit {
			if len(logs) != 1 || logs[0].Status != want {
				t.Fatalf("request %q audit logs = %+v, want exactly one status %d", requestID, logs, want)
			}
		} else if len(logs) != 0 {
			t.Fatalf("failed request %q created audit facts: %+v", requestID, logs)
		}
	}

	request("role-permission-batch-success", []string{"view_detail", "resource_manage"}, http.StatusNoContent, true)
	request("role-permission-batch-invalid", []string{"view_detail", "not-grantable"}, http.StatusBadRequest, false)
	grants, err := e.RolePermissions(roleID)
	if err != nil {
		t.Fatal(err)
	}
	for _, grant := range grants {
		for _, operation := range grant.Operations {
			if operation == "not-grantable" {
				t.Fatalf("invalid operation was partially committed: %+v", grants)
			}
		}
	}
}

func TestAuditTrailReplacesOversizedRequestID(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	body := bytes.NewBufferString(`{"id":"d-request-id","name":"Request ID"}`)
	request := httptest.NewRequest(http.MethodPost, "/api/safe/v1/admin/departments", body)
	request.Header.Set("Authorization", "Bearer "+adminSub)
	request.Header.Set("Content-Type", "application/json")
	untrustedRequestID := strings.Repeat("x", 129)
	request.Header.Set("x-request-id", untrustedRequestID)
	response := httptest.NewRecorder()

	r.ServeHTTP(response, request)

	if response.Code != http.StatusCreated {
		t.Fatalf("create department: want 201, got %d (%s)", response.Code, response.Body.String())
	}
	var record model.AuditLog
	if err := db.Order("created_at DESC").First(&record).Error; err != nil {
		t.Fatal(err)
	}
	if record.RequestID == untrustedRequestID || record.RequestID == "" || len(record.RequestID) > 128 {
		t.Fatalf("unsafe request ID reached audit storage: %q", record.RequestID)
	}
	if response.Header().Get("x-request-id") != record.RequestID {
		t.Fatalf("response and audit request IDs differ: response=%q audit=%q", response.Header().Get("x-request-id"), record.RequestID)
	}
}

func TestUserDepartmentInlineSet(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	db.Create(&model.Department{ID: "d-1", Name: "D1"})
	db.Create(&model.Department{ID: "d-2", Name: "D2"})

	// create with department_ids
	w := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/users",
		map[string]any{"id": "u-1", "account": "alice", "name": "Alice",
			"department_ids": []string{"d-1", "d-2"}})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%s)", w.Code, w.Body.String())
	}
	var n int64
	db.Model(&model.UserDepartment{}).Where("user_id = ?", "u-1").Count(&n)
	if n != 2 {
		t.Fatalf("memberships after create = %d, want 2", n)
	}

	// create with an unknown dept -> 400 and NO orphan user
	w = adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/users",
		map[string]any{"id": "u-bad", "account": "bad", "department_ids": []string{"ghost"}})
	if w.Code != http.StatusBadRequest {
		t.Errorf("create bad dept: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	db.Model(&model.User{}).Where("id = ?", "u-bad").Count(&n)
	if n != 0 {
		t.Errorf("orphan user created on bad dept: %d", n)
	}

	// update REPLACES the set: u-1 -> only d-2
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1",
		map[string]any{"department_ids": []string{"d-2"}}); w.Code != http.StatusNoContent {
		t.Fatalf("replace depts: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	var got []model.UserDepartment
	db.Where("user_id = ?", "u-1").Find(&got)
	if len(got) != 1 || got[0].DepartmentID != "d-2" {
		t.Errorf("after replace = %v", got)
	}

	// empty array CLEARS memberships
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1",
		map[string]any{"department_ids": []string{}}); w.Code != http.StatusNoContent {
		t.Fatalf("clear depts: want 204, got %d", w.Code)
	}
	db.Model(&model.UserDepartment{}).Where("user_id = ?", "u-1").Count(&n)
	if n != 0 {
		t.Errorf("memberships after clear = %d, want 0", n)
	}

	// profile-only update (no department_ids key) is still accepted
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1",
		map[string]any{"name": "Alicia"}); w.Code != http.StatusNoContent {
		t.Errorf("profile-only update: want 204, got %d", w.Code)
	}

	// update with an unknown dept -> 400, prior set left untouched
	db.Create(&model.UserDepartment{UserID: "u-1", DepartmentID: "d-1"})
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1",
		map[string]any{"department_ids": []string{"d-1", "ghost"}}); w.Code != http.StatusBadRequest {
		t.Errorf("update bad dept: want 400, got %d", w.Code)
	}
	db.Model(&model.UserDepartment{}).Where("user_id = ?", "u-1").Count(&n)
	if n != 1 {
		t.Errorf("memberships after failed update = %d, want 1 (unchanged)", n)
	}

	// department_ids-only update on an unknown user -> 404
	if w := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/ghost",
		map[string]any{"department_ids": []string{"d-1"}}); w.Code != http.StatusNotFound {
		t.Errorf("depts update ghost user: want 404, got %d", w.Code)
	}
}

func TestAuditDetailCapture(t *testing.T) {
	r, _, db, users := newAdminServer(t)
	if err := users.CreateLocalUser(t.Context(), &model.User{ID: "u-1", Account: "alice", Name: "Alice", Enabled: true}, "pw-init0"); err != nil {
		t.Fatal(err)
	}

	// a create carries its body into Detail (so "新建部门" shows the name)
	adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/departments",
		map[string]any{"id": "d-1", "name": "研发部"})
	// a password reset must be recorded with the password MASKED
	adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/u-1/password",
		map[string]any{"password": "s3cr3t-should-not-appear"})

	detailFor := func(action string) string {
		rows, total, err := audit.New(db).List(t.Context(), audit.Filter{Action: action})
		if err != nil || total != 1 || len(rows) != 1 {
			t.Fatalf("action=%s: want 1 historical row, got %d (total=%d, err=%v)", action, len(rows), total, err)
		}
		return rows[0].Detail
	}

	if d := detailFor("create"); !strings.Contains(d, "研发部") {
		t.Errorf("create-dept detail missing name: %q", d)
	}
	pw := detailFor("reset_password")
	if strings.Contains(pw, "s3cr3t-should-not-appear") {
		t.Fatalf("password leaked into audit detail: %q", pw)
	}
	if !strings.Contains(pw, "***") {
		t.Errorf("password not masked in audit detail: %q", pw)
	}

	// sanity: the password is also not anywhere in the raw stored column
	var n int64
	db.Model(&model.AuditLog{}).Where("detail LIKE ?", "%s3cr3t%").Count(&n)
	if n != 0 {
		t.Errorf("password substring found in %d audit rows", n)
	}
}
