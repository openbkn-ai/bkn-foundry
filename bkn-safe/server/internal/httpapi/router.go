// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package httpapi wires bkn-safe's HTTP surface: health, the authz API, the
// user-directory API, and the hydra login/consent/device provider pages.
package httpapi

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/adminwrite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/federation"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permobject"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/accesslog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/audit"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/auth"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/buildgrant"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/decisionlog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/executiongrant"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/license"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/oauthorigin"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/permissionrequest"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/proxygrant"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/locale"
)

// Deps are the collaborators the HTTP layer needs.
type Deps struct {
	Enforcer         *authz.Enforcer
	DB               *gorm.DB
	Provider         *auth.Provider
	IdentityProvider *federation.Extension
	TokenHookKey     string
	Hydra            *auth.HydraAdmin
	// SessionRevoker terminates all OAuth sessions on account disable/enable.
	// Production defaults to Hydra; tests can inject a recorder.
	SessionRevoker UserSessionRevoker
	StudioLogout   StudioSessionLogout
	// HydraBrowserPublicURL is the canonical external Hydra origin. Redirects
	// back to it are emitted as relative URLs so alternate ingress hosts work.
	HydraBrowserPublicURL string
	Directory             *directory.Service
	Users                 *auth.UserStore
	// Audit records committed administration operations. Production injects the
	// Kafka recorder; historical local Audit HTTP reads are absent.
	Audit          AuditRecorder
	AuditTelemetry *audit.PublishTelemetry
	// AccessLog publishes login/logout facts. Production injects the Kafka
	// recorder; local access-log reads are intentionally absent.
	AccessLog accesslog.Recorder
	// Decisions publishes authorization decisions; historical local reads are absent.
	Decisions decisionlog.Recorder
	// TokenVerifier validates admin-API bearer tokens. Defaults to Hydra when
	// nil (production); tests inject a stub.
	TokenVerifier TokenVerifier
	// ClientAdmin manages login clients' redirect_uris (admin API). Defaults to
	// Hydra when nil (production); tests inject a stub.
	ClientAdmin ClientManager
	// OAuthAccessOrigins persists and reconciles BKN Studio browser origins.
	OAuthAccessOrigins *oauthorigin.Service
	// ConnectedClients lists and revokes self-registered OAuth clients. Defaults
	// to Hydra when nil (production); tests inject a stub.
	ConnectedClients ConnectedClientManager
	// OAuthDynamicRegistration, when set, lets MCP clients discover the sign-in
	// flow and register themselves (see oauthregister.go). Nil leaves it off.
	OAuthDynamicRegistration *OAuthDynamicRegistration
	// License is the cluster license hub. When nil, the license admin and
	// internal distribution endpoints are not mounted.
	License *license.Service
	// AuthorizationResources is the provider registry for the admin resource
	// picker. Its downstream paths are fixed in code; only base URLs are config.
	AuthorizationResources AuthorizationResourceCatalog
	// PermissionRequestResources resolves whether an approval target still
	// exists at its owning service. It is used before creation and decisions.
	PermissionRequestResources permissionrequest.ResourceLivenessResolver
	// RowFilterPublishedObjectTypes validates one published object type and its
	// exact-filterable data properties through ontology-query. A nil resolver
	// keeps the EE management route closed rather than accepting unsafe writes.
	RowFilterPublishedObjectTypes RowFilterPublishedObjectTypeResolver
	// Notifier publishes in-app notifications for permission requests; nil
	// leaves them off.
	Notifier notify.Publisher
}

// New builds the gin engine with all routes mounted.
type AuditRecorder interface {
	auditBatchRecorder
}

func New(deps Deps) *gin.Engine {
	locale.Register()

	r := gin.New()
	r.Use(requestLogMiddleware())
	r.Use(gin.CustomRecovery(func(c *gin.Context, _ any) {
		if strings.HasPrefix(c.Request.URL.Path, "/health/") {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		abortInternalError(c)
	}))
	r.Use(requestIDMiddleware())
	if paths, ok := deps.RowFilterPublishedObjectTypes.(datapolicy.RelationPathResolver); ok {
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(datapolicy.WithRelationPaths(c.Request.Context(), paths))
			c.Next()
		})
	}
	r.Use(rest.LanguageMiddleware())
	recorder := deps.Audit
	if deps.Decisions != nil {
		r.Use(withDecisionLog(deps.Decisions))
	}
	r.GET("/health/ready", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	r.GET("/health/alive", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	if deps.AuditTelemetry != nil {
		r.GET("/metrics", gin.WrapH(deps.AuditTelemetry))
		// Aggregate instance health only; ClusterIP trust boundary, like /metrics.
		r.GET("/internal/audit/publish-status", gin.WrapF(deps.AuditTelemetry.ServeStatusHTTP))
	}

	// Internal authz API (service-to-service, ClusterIP, unauthenticated). The
	// local intermediate mode relies on the platform network boundary (#333),
	// never on a caller-supplied service-name header. Callers resolve the end-user
	// identity at their own boundary and pass accessor_id.
	registerAuthz(r, deps.Enforcer, deps.DB, deps.Directory)

	// AppKey (user-issued API key) store. Verification is internal, tokenless and
	// ClusterIP-only (same trust face as /authz) — the Context Loader MCP/REST
	// gateway calls /api/safe/v1/api-keys/introspect to resolve a key to its
	// owner. Self-service issue/list/revoke is mounted on /me, admin oversight on
	// /admin (both token-gated, below).
	var apiKeys *auth.APIKeyStore
	var permissionRequests *permissionrequest.Service
	if deps.DB != nil {
		apiKeys = auth.NewAPIKeyStore(deps.DB)
		registerAPIKeyVerify(r, apiKeys)
		registerManagedProxyAccounts(r, managedproxy.New(deps.DB))
		if deps.Enforcer != nil {
			registerProxyGrantSources(r, proxygrant.New(deps.DB, deps.Enforcer))
			registerBuildGrants(r, buildgrant.New(deps.DB, deps.Enforcer))
			registerExecutionGrants(r, executiongrant.New(deps.DB, deps.Enforcer))
			permissionRequests = permissionrequest.New(deps.DB, deps.Enforcer, deps.PermissionRequestResources)
			if deps.Notifier != nil {
				permissionRequests.SetNotifier(deps.Notifier)
			}
		}
	}

	// hydra login/consent/device provider pages.
	if deps.Provider != nil && deps.Hydra != nil {
		registerAuth(r, deps.Provider, deps.Hydra, deps.AccessLog, deps.HydraBrowserPublicURL, deps.IdentityProvider)
	}
	registerTokenHook(r, deps.TokenHookKey, deps.IdentityProvider)
	if deps.IdentityProvider != nil && deps.IdentityProvider.Mount != nil {
		deps.IdentityProvider.Mount(r)
	}
	// MCP sign-in: discovery documents and self-registration, unauthenticated
	// by design — a client registers before anyone has signed in.
	if reg := deps.OAuthDynamicRegistration; reg != nil && reg.Registrar != nil {
		registerOAuthDynamicRegistration(r, *reg)
	}

	// Internal user-directory reads (name resolution, batch lookups) — ClusterIP.
	if deps.Directory != nil {
		registerDirectory(r, deps.Directory)
		registerUserContacts(r, deps.Directory)
	}
	// Self-service change-password (browser/CLI-facing, own credential proof).
	if deps.Users != nil {
		registerSelfServiceAuth(r, deps.Users)
	}
	// The revoker authenticates live access/refresh credentials itself, allowing
	// retries after the first attempt already invalidated the bearer token.
	registerLogout(r.Group("/api/safe/v1/me", rest.PrivateNoCacheMiddleware()),
		deps.StudioLogout, deps.AccessLog, deps.Directory, deps.Users)

	// Admin API under /api/safe/v1/admin — token-gated (RequireAdmin: verify
	// bearer token + casbin super-admin check) and the ONLY mutating surface
	// exposed via the gateway. user/dept/role CRUD, role-bindings, admin reads.
	verifier := deps.TokenVerifier
	if verifier == nil && deps.Hydra != nil {
		verifier = deps.Hydra
	}
	// Coalesce concurrent self-service introspections without retaining results.
	// A positive TTL would let a revoked token work again after re-enabling its
	// account. Administration keeps the raw verifier as before.
	meVerifier := verifier
	if meVerifier != nil {
		meVerifier = newCachingVerifier(meVerifier, 0)
	}
	if deps.Enforcer != nil && verifier != nil && deps.Users != nil && deps.Directory != nil {
		authzExplain := r.Group("/api/safe/v1/authz", rest.PrivateNoCacheMiddleware(),
			RequireUser(verifier), RequireActiveAccount(deps.DB))
		if recorder != nil {
			authzExplain.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		registerAuthzExplain(authzExplain, deps.Enforcer, deps.DB)

		admin := r.Group("/api/safe/v1/admin", rest.PrivateNoCacheMiddleware(), RequireAdmin(verifier, deps.Enforcer), RequireActiveAccount(deps.DB))
		// Audit every mutating admin request. Use() must precede the route
		// registrations below: gin snapshots the group's handler chain at
		// register time. The middleware sits after RequireAdmin, so it only runs
		// for authenticated callers (failed-auth 401/403 are not audited).
		if recorder != nil {
			admin.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		sessionRevoker := deps.SessionRevoker
		if sessionRevoker == nil && deps.Hydra != nil {
			sessionRevoker = deps.Hydra
		}
		registerUserAdmin(admin, deps.Users, deps.Enforcer, deps.Directory, sessionRevoker)
		registerAdminReads(admin, deps.Directory, deps.Enforcer)
		// Directory reads an object owner needs to name a grantee. Same prefix,
		// weaker door: RequireAdminOrResourceOwner in place of RequireAdmin. Kept
		// off the `admin` group because gin fixes a group's handler chain at
		// register time — the relaxation has to be its own group or it would be
		// no relaxation at all.
		ownerDirectory := r.Group("/api/safe/v1/admin", rest.PrivateNoCacheMiddleware(),
			RequireAdminOrResourceOwner(verifier, deps.Enforcer), RequireActiveAccount(deps.DB))
		if recorder != nil {
			ownerDirectory.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		registerOwnerVisibleDirectoryReads(ownerDirectory, deps.Directory, deps.Enforcer)
		registerDeptAdmin(admin, deps.Directory, deps.Enforcer)
		registerRoleBindings(admin, deps.Enforcer, deps.DB)
		registerRoles(admin, deps.Enforcer, deps.DB)
		registerObjectGrants(admin, deps.Enforcer, deps.DB, deps.Directory, deps.AuthorizationResources, permissionRequests)
		registerEffectiveFieldPermissions(admin, deps.Enforcer, deps.DB, deps.RowFilterPublishedObjectTypes)
		if permissionRequests != nil {
			registerAdminPermissionRequests(admin, permissionRequests, deps.Enforcer)
		}
		if deps.AuthorizationResources != nil {
			registerAuthorizationResources(admin, deps.AuthorizationResources)
		}
		if permobject.ManagementRegistered() {
			enterpriseObjectGrants := r.Group("/api/safe/v1/admin", permobject.ManagementGate(),
				rest.PrivateNoCacheMiddleware(), RequireUser(verifier), RequireActiveAccount(deps.DB))
			if recorder != nil {
				enterpriseObjectGrants.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
			}
			registerEnterpriseObjectGrants(enterpriseObjectGrants, deps.Enforcer, deps.DB, deps.Directory, deps.AuthorizationResources)
		}
		// rbac_basic write routes (custom role create/update/delete + role
		// permission grant/revoke) are mounted by the enterprise build through
		// the adminwrite socket. In a community binary no mounter was registered,
		// so Mount is a no-op and those endpoints stay absent (404). The guarded
		// operations live in newAdminWriteServices; ee owns only the HTTP shape.
		// The licence gate goes in FRONT of RequireAdmin, on its own group at the
		// same prefix. Adding it to `admin` would put it behind authentication,
		// and then an unauthenticated probe would get 401 from an enterprise
		// binary where a community one answers 404 — the paid surface would be
		// identifiable without any credential at all. Audit sits after the gate
		// for the same reason: a hidden route must not produce a record shaped
		// differently from a route that does not exist.
		gatedAdmin := r.Group("/api/safe/v1/admin", rest.PrivateNoCacheMiddleware(), adminwrite.Gate(), RequireAdmin(verifier, deps.Enforcer), RequireActiveAccount(deps.DB))
		if recorder != nil {
			gatedAdmin.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		if adminwrite.Mount(gatedAdmin, newAdminWriteServices(deps.Enforcer, deps.DB)) {
			slog.Info("rbac_basic admin write routes mounted (enterprise build)")
		}
		// Property-grant management deliberately does not reuse gatedAdmin:
		// callers holding authorize on this concrete object type may manage user
		// restrictions without being platform administrators. The Enterprise
		// gate still runs first, before authentication, so an unavailable paid
		// surface is indistinguishable from Community's unmounted route.
		propertyGrantAdmin := r.Group("/api/safe/v1/admin", permdata.ManagementGate(),
			rest.PrivateNoCacheMiddleware(), RequireUser(verifier), RequireActiveAccount(deps.DB))
		if recorder != nil {
			propertyGrantAdmin.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		if permdata.MountManagement(propertyGrantAdmin, newPropertyGrantManagementServices(deps.Enforcer, deps.DB, deps.RowFilterPublishedObjectTypes), func(c *gin.Context) (string, bool) {
			operatorID := c.GetString(ctxAccessorID)
			return operatorID, operatorID != ""
		}, func(c *gin.Context, result permdata.ManagementAuditResult) {
			setScopedManagementAuditOperation(c, deps.AuthorizationResources, deps.DB, deps.Directory,
				result.Action, "property-grant", "property grants", result.SubjectType, result.SubjectID, result.ObjectTypeRef)
		}) {
			slog.Info("property-grant management routes mounted (enterprise build)")
		}
		if deps.RowFilterPublishedObjectTypes != nil {
			rowFilterAdmin := r.Group("/api/safe/v1/admin", rowfilter.ManagementGate(),
				rest.PrivateNoCacheMiddleware(), RequireUser(verifier), RequireActiveAccount(deps.DB))
			if recorder != nil {
				rowFilterAdmin.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
			}
			if rowfilter.MountManagement(rowFilterAdmin, newRowFilterManagementServices(
				deps.Enforcer, deps.DB, deps.Directory, deps.RowFilterPublishedObjectTypes,
			), func(c *gin.Context) (string, bool) {
				operatorID := c.GetString(ctxAccessorID)
				return operatorID, operatorID != ""
			}, func(c *gin.Context, result rowfilter.ManagementAuditResult) {
				setScopedManagementAuditOperation(c, deps.AuthorizationResources, deps.DB, deps.Directory,
					result.Action, "row-filter-policy", "row filter policy", result.SubjectType, result.SubjectID, result.ObjectTypeRef)
			}) {
				slog.Info("row-filter management routes mounted (enterprise build)")
			}
		}
		dataPermissionAdmin := r.Group("/api/safe/v1/admin", dataPermissionManagementGate, rest.PrivateNoCacheMiddleware(), RequireUser(verifier), RequireActiveAccount(deps.DB))
		if recorder != nil {
			dataPermissionAdmin.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		registerDataPermissionManagement(dataPermissionAdmin, deps.Enforcer, deps.DB, deps.RowFilterPublishedObjectTypes)
		// Global AppKey oversight: list/revoke any user's keys.
		if apiKeys != nil {
			registerAdminAPIKeys(admin, apiKeys, deps.Enforcer)
		}
		// Login-client redirect-uri management. Falls back to Hydra in production;
		// only mounted when a manager is available.
		clientMgr := deps.ClientAdmin
		if clientMgr == nil && deps.Hydra != nil {
			clientMgr = deps.Hydra
		}
		if clientMgr != nil {
			var studioOrigins StudioOriginManager
			if deps.OAuthAccessOrigins != nil {
				studioOrigins = deps.OAuthAccessOrigins
			}
			registerClientAdmin(admin, clientMgr, studioOrigins, deps.Enforcer)
		}
		if deps.OAuthAccessOrigins != nil {
			registerOAuthAccessOriginAdmin(admin, deps.OAuthAccessOrigins, deps.Enforcer)
		}
		if connected := connectedClientManager(deps); connected != nil {
			registerAdminConnectedClients(admin, connected, deps.Enforcer)
		}
		// Cluster license hub management (import/activate/remove + detail).
		if deps.License != nil {
			registerLicenseAdmin(admin, deps.License, deps.Enforcer)
		}
	}

	// In-cluster license distribution. The WHOLE /internal/license group is a
	// tokenless service surface — /current, /status, /capabilities alike — the
	// same trust face as /authz and /api-keys/introspect above. Anything added to
	// this group inherits that: if a route would not be safe to answer for any
	// pod in the cluster, it does not belong here.
	//
	// Tokenless is a property of the surface, not a shortcut. Modules pull the
	// signed text and verify it locally against a key compiled into their own
	// binary, so the group hands out evidence, not verdicts — withholding it can
	// deny a licence, serving it cannot manufacture one, and a leaked certificate
	// confers no power to forge one. The boundary is ClusterIP plus the chart's
	// networkPolicy, not a bearer token. The alternative was a per-service
	// credential with no defined issuer, rotation story, or revocation signal —
	// an unanswered question that blocked every service needing to read a licence.
	if deps.License != nil {
		registerLicenseInternal(r, deps.License)
	}

	// Self-service reads under /api/safe/v1/me — token-gated (RequireUser:
	// authn only), gateway-exposed. The caller reads its own permission list.
	if deps.Enforcer != nil && verifier != nil && deps.Directory != nil {
		// Read-only /me (GET "" + GET /permissions): the login burst fires these
		// two in parallel, so they share in-flight introspection only.
		meReads := r.Group("/api/safe/v1/me", rest.PrivateNoCacheMiddleware(), RequireUser(meVerifier), requireActiveSession(deps.DB))
		registerMeReads(meReads, deps.Enforcer, deps.DB, deps.Directory)
		registerMeAuthorizationRegistry(meReads, deps.Enforcer.Registry())
		mountIdentityMe(meReads, deps.IdentityProvider)

		// What this deployment can do, for the frontend's menu. Authn only:
		// it describes the cluster, not the caller. Enforcement stays at each
		// gated call site (open-core-gating §2.5).
		caps := r.Group("/api/safe/v1", rest.PrivateNoCacheMiddleware(), RequireUser(meVerifier), requireActiveSession(deps.DB))
		registerCapabilities(caps, deps.License)
		registerPeople(caps, deps.Directory)

		// Mutating /me (profile PUT, AppKey issue/revoke, object-grant delegation)
		// uses the RAW verifier so a revoked/logged-out token cannot write within
		// the read cache's TTL window. The local account check separately makes an
		// administrator disable effective immediately even while Hydra still
		// considers an already-issued token active.
		meWrites := r.Group("/api/safe/v1/me", rest.PrivateNoCacheMiddleware(),
			RequireUser(verifier), RequireActiveAccount(deps.DB))
		permissionRequestWrites := r.Group("/api/safe/v1", rest.PrivateNoCacheMiddleware(),
			RequireUser(verifier), RequireActiveAccount(deps.DB))
		if recorder != nil {
			meWrites.Use(auditMiddleware(recorder, deps.Directory, deps.DB))
		}
		registerMeProfile(meWrites, deps.Users)
		// Object-grant delegation: sharing an object you own is a write, so it
		// belongs on the raw-verifier group with the rest of the mutating /me
		// surface — and it must be audited like any other authorization change.
		registerMeObjectGrants(meWrites, deps.Enforcer, deps.DB, deps.Directory, deps.AuthorizationResources, permissionRequests)
		// Clients the caller connected by signing in from an MCP agent.
		if connected := connectedClientManager(deps); connected != nil {
			registerMeConnectedClients(meWrites, connected)
		}
		// Self-service AppKey management (issue/list/revoke own keys).
		if apiKeys != nil {
			registerMeAPIKeys(meWrites, apiKeys)
		}
		if permissionRequests != nil {
			registerPermissionRequests(meWrites, permissionRequests)
			registerPublicPermissionRequests(permissionRequestWrites, permissionRequests)
		}
	}

	return r
}

func connectedClientManager(deps Deps) ConnectedClientManager {
	if deps.ConnectedClients != nil {
		return deps.ConnectedClients
	}
	if deps.Hydra != nil {
		return deps.Hydra
	}
	return nil
}
