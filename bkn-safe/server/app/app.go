// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package app is bkn-safe's bootstrap, split out of package main so that a
// second entry point can reuse it. The community binary (bkn-safe/server) and
// the enterprise binary (openbkn-ee bkn-safe/cmd/bkn-safe-ee) run
// byte-identical startup logic; they differ only in what happens between Boot
// and Run.
//
//	// community
//	a, err := app.Boot(app.Options{})
//	a.Run()
//
//	// enterprise
//	a, err := app.Boot(app.Options{})
//	eepermobject.Setup(a.DB())   // registers only if the license says so
//	a.Run()
//
// Boot installs the license gate; Run freezes the extension registry and
// serves. Everything an extension needs to assemble itself therefore exists
// between the two calls, and nothing can register once requests start flowing.
//
// Design: license-server docs/design/open-core-gating.md §2.5.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/config"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/adminwrite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/authzseed"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/federation"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/accesslog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/audit"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/auth"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authzgate"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/decisionlog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/httpapi"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/license"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/oauthorigin"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/permissionrequest"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/seed"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
)

// Options configures Boot. The zero value is what the community entry point
// uses.
type Options struct {
	// ConfigPath is an explicit YAML config file. Empty means the usual
	// resolution order (defaults, then SAFE_CONFIG).
	ConfigPath string
}

// App is a booted, not-yet-serving bkn-safe.
type App struct {
	cfg          *config.Config
	db           *gorm.DB
	enforcer     *authz.Enforcer
	deps         httpapi.Deps
	licSvc       *license.Service
	auditRuntime *audit.KafkaRuntime
	// notifier publishes in-app notifications; nil while BKN_NOTIFY_URL is
	// empty.
	notifier notify.Publisher
	// freshAuthorizationStore is captured before AutoMigrate creates the
	// Casbin/marker schema. An old but empty store must still run the explicit
	// offline migration and therefore is never inferred as fresh later.
	freshAuthorizationStore bool
	started                 bool
}

// Boot brings up config, database, authz, the license hub, and the license
// gate — everything except the extension freeze and the listener.
//
// Licensing never blocks the auth service: if the license hub cannot start
// (typically no resolvable instance fingerprint), bkn-safe runs without the
// license surface and every paid feature stays off. Community capability is
// unaffected, because it is not gated.
func Boot(opts Options) (*App, error) {
	cfg, err := config.LoadWithOptions(config.LoadOptions{ConfigPath: opts.ConfigPath})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if path := opts.ConfigPath; path != "" {
		slog.Info("config loaded", "file", path)
	} else if path := os.Getenv("SAFE_CONFIG"); path != "" {
		slog.Info("config loaded", "file", path)
	}

	db, err := database.Open(cfg.DB)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	freshAuthorizationStore := authzgate.IsFreshAuthorizationStore(db)
	if err := database.Migrate(db); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	enforcer, err := authz.New(db)
	if err != nil {
		return nil, fmt.Errorf("init authz: %w", err)
	}
	auditRuntime := audit.NewKafkaRuntimeFromEnv(os.Getenv)
	// Run the normal_user withdrawal independently of seed_on_start. This is an
	// upgrade migration for bkn-safe-owned data, whereas seed_on_start only
	// controls whether the current catalog and role matrix are reconciled.
	if err := seed.ReconcileWithdrawnNormalUserRole(db, enforcer); err != nil {
		return nil, fmt.Errorf("reconcile withdrawn normal user role: %w", err)
	}

	if err := seed.ReconcileRetiredBusinessProvenanceOwner(db, enforcer); err != nil {
		return nil, fmt.Errorf("retire business provenance owner: %w", err)
	}

	// Extensions contribute their authorization vocabulary before the seed
	// reads it; nothing registers one after this point.
	authzseed.Seal()

	if cfg.SeedOnStart {
		if err := seed.ApplyWithAudit(db, enforcer, auditRuntime.Recorder); err != nil {
			return nil, fmt.Errorf("seed: %w", err)
		}
		slog.Info("seed applied (roles + catalog + grants)")
	}

	// Seed-disabled startup loads the persisted registry without seed writes.
	// Seed-enabled startup already published the same snapshot before grants.
	if err := enforcer.InitializeRegistry(context.Background()); err != nil {
		return nil, fmt.Errorf("init authorization registry: %w", err)
	}

	userStore := auth.NewUserStore(db)
	hydraAdmin := auth.NewHydraAdmin(cfg.Hydra.AdminURL)
	oauthAccessOrigins, err := oauthorigin.New(db, hydraAdmin, cfg.OAuth.StudioBaselineRedirectURIs)
	if err != nil {
		return nil, fmt.Errorf("init OAuth access origins: %w", err)
	}

	// Authenticator: local bcrypt store, plus LDAP federation when configured
	// (local first, then LDAP).
	var authenticator auth.Authenticator = userStore
	if cfg.LDAP.Enabled() {
		authenticator = auth.NewChain(userStore, auth.NewLDAPAuthenticator(cfg.LDAP, db))
		slog.Info("LDAP federation enabled", "url", cfg.LDAP.URL)
	}
	provider := auth.NewProvider(authenticator, hydraAdmin, userStore)
	dir := directory.New(db)
	accessLogRecorder := accesslog.NewKafkaRecorder(
		auditRuntime.Publisher(),
		os.Getenv("BKN_AUDIT_ENVIRONMENT"),
		func(outcome string) { auditRuntime.Telemetry.ObserveForSource("bkn-safe-access", outcome) },
	)
	decisionRecorder := decisionlog.NewKafkaRecorder(
		auditRuntime.Publisher(),
		os.Getenv("BKN_AUDIT_ENVIRONMENT"),
		func(outcome string) { auditRuntime.Telemetry.ObserveForSource("bkn-safe-security", outcome) },
	)
	authorizationResources, err := httpapi.NewAuthorizationResourceCatalog(cfg.Upstreams.BKNBackend, cfg.Upstreams.BKNAgent, cfg.Upstreams.VegaBackend)
	if err != nil {
		return nil, fmt.Errorf("authorization resource catalog: %w", err)
	}
	permissionRequestResources, err := permissionrequest.NewHTTPResourceLivenessResolver(cfg.Upstreams.BKNBackend, cfg.Upstreams.VegaBackend)
	if err != nil {
		return nil, fmt.Errorf("permission request resource resolver: %w", err)
	}
	rowFilterPublishedObjectTypes, err := httpapi.NewRowFilterPublishedObjectTypeResolver(cfg.Upstreams.OntologyQuery, cfg.Upstreams.BKNBackend)
	if err != nil {
		return nil, fmt.Errorf("row-filter published object type resolver: %w", err)
	}

	// Cluster license hub: hold the one .lic, be the only egress to the
	// license-server, distribute to modules.
	licSvc, err := license.New(db, cfg.License, auditRuntime.Recorder)
	if err != nil {
		slog.Error("license hub disabled", "err", err)
		licSvc = nil
	} else {
		go licSvc.Run(context.Background())
		slog.Info("license hub enabled", "instance_fp", licSvc.Fingerprint(), "server_url", cfg.License.ServerURL)
	}

	// The gate has to be in place before any extension consults the licence.
	// With no license hub the package keeps its zero value: community, not
	// licensed — which is also the right answer, so there is nothing to install.
	//
	// bkn-safe is the cluster's licence holder, not a consumer: it reads its own
	// verified snapshot instead of fetching one from a hub (ee-design.md §4.1).
	// A consequence worth knowing before debugging: -tags ee_dev and
	// OPENBKN_EDITION do NOT affect this service. Its tier comes from a real
	// certificate or, in tests, from entitlement.SetGateForTest.
	if licSvc != nil {
		entitlement.SetGate(license.Gate(licSvc))
	}

	var notifier notify.Publisher
	if url := os.Getenv("BKN_NOTIFY_URL"); url != "" {
		notifier = notify.NewPublisher(notify.Config{BaseURL: url, Source: permissionrequest.NotifySource, Logger: slogWarner{}})
	}

	return &App{
		cfg:                     cfg,
		db:                      db,
		enforcer:                enforcer,
		licSvc:                  licSvc,
		auditRuntime:            auditRuntime,
		notifier:                notifier,
		freshAuthorizationStore: freshAuthorizationStore,
		deps: httpapi.Deps{
			Enforcer:                      enforcer,
			DB:                            db,
			Provider:                      provider,
			Hydra:                         hydraAdmin,
			StudioLogout:                  auth.NewStudioLogout(hydraAdmin, cfg.Hydra.PublicURL),
			TokenHookKey:                  os.Getenv("SAFE_SSO_HOOK_KEY"),
			HydraBrowserPublicURL:         cfg.Hydra.BrowserPublicURL,
			Directory:                     dir,
			Users:                         userStore,
			Audit:                         auditRuntime.Recorder,
			AuditTelemetry:                auditRuntime.Telemetry,
			AccessLog:                     accessLogRecorder,
			Decisions:                     decisionRecorder,
			OAuthAccessOrigins:            oauthAccessOrigins,
			OAuthDynamicRegistration:      dynamicRegistration(cfg, hydraAdmin),
			License:                       licSvc,
			AuthorizationResources:        authorizationResources,
			PermissionRequestResources:    permissionRequestResources,
			RowFilterPublishedObjectTypes: rowFilterPublishedObjectTypes,
			Notifier:                      notifier,
		},
	}, nil
}

// DB is the shared database handle. An enterprise extension stores its own
// tables here — subject to the migration discipline that keeps the upgrade
// path intact: ee migrations only add tables and columns, and never alter or
// drop anything core owns (open-core-gating §2.6 constraint 1, enforced by CI).
func (a *App) DB() *gorm.DB { return a.db }

// DirectoryRoleTransaction commits membership changes for identity-managed custom roles.
func (a *App) DirectoryRoleTransaction(ctx context.Context, apply func(*gorm.DB, func(string, string) (bool, error), func(string, string) error, func(string, string) error) error) error {
	return a.enforcer.Transaction(ctx, func(tx *authz.PolicyTransaction) error {
		db := tx.DB()
		managedMutation := func(mutate func(string, string) error) func(string, string) error {
			return func(accessorID, roleID string) error {
				var role model.Role
				if err := db.Select("source").First(&role, "id = ?", roleID).Error; err != nil {
					return err
				}
				if role.Source != model.RoleSourceCustom {
					return adminwrite.ErrImmutable
				}
				managed, err := identity.ManagedRoles(db, []string{roleID})
				if err != nil {
					return err
				}
				if !managed[roleID] {
					return adminwrite.ErrImmutable
				}
				return mutate(accessorID, roleID)
			}
		}
		return apply(db, tx.HasDirectRole, managedMutation(tx.AssignRole), managedMutation(tx.RemoveRole))
	})
}

// RegisterIdentityProvider installs a private identity implementation before Run.
// The extension initializes only its own tables using Runtime.DB.
func (a *App) RegisterIdentityProvider(factory func(federation.Runtime) (*federation.Extension, error)) error {
	if a.started || a.deps.IdentityProvider != nil {
		return fmt.Errorf("identity provider already registered or app started")
	}
	extension, err := factory(federation.Runtime{DB: a.db, Hydra: a.deps.Hydra,
		HydraAdminURL: a.cfg.Hydra.AdminURL, HydraPublicURL: a.cfg.Hydra.PublicURL, BrowserPublicURL: a.cfg.Hydra.BrowserPublicURL, Redirect: func(c *gin.Context, target string) {
			httpapi.RedirectIdentityContinuation(c, target, a.cfg.Hydra.BrowserPublicURL)
		}})
	if err != nil {
		return err
	}
	if extension == nil {
		return fmt.Errorf("identity provider factory returned nil")
	}
	a.deps.IdentityProvider = extension
	return nil
}

// Addr is the configured listen address.
func (a *App) Addr() string { return a.cfg.HTTPAddr }

// Run closes the extension registry and serves until the listener fails or
// SIGTERM or an interrupt arrives; then it lets the requests in flight
// finish and returns nil, so the audit runtime and the notification queue
// are flushed. Registering an extension after this point panics, by design.
func (a *App) Run() error {
	a.started = true
	// Enterprise Setup calls happen between Boot and Run. Checking here lets a
	// fresh Enterprise install record present_empty after its private table has
	// been created, while an upgraded store still needs the offline marker before
	// any listener can accept traffic.
	if err := a.ensureAuthorizationMigrationReady(context.Background()); err != nil {
		return fmt.Errorf("authorization migration gate: %w", err)
	}
	entitlement.Freeze()
	slog.Info("extensions assembled", "assembled", entitlement.Assembled())

	// Background work lives for as long as the listener.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer a.auditRuntime.Close()
	if a.notifier != nil {
		defer func() {
			if err := a.notifier.Shutdown(context.Background()); err != nil {
				slog.Warn("notification publisher shutdown", "error", err)
			}
		}()
	}
	go a.enforcer.RunPolicyRefresh(ctx, a.cfg.Authz.PolicyRefreshInterval)
	go a.deps.OAuthAccessOrigins.Run(ctx, a.cfg.OAuth.ReconcileInterval)
	if worker, ok := a.db.Plugins["account-access-policy"].(interface {
		Run(context.Context, *gorm.DB, func(context.Context, string) error)
	}); ok && a.deps.Hydra != nil {
		go worker.Run(ctx, a.db, a.deps.Hydra.RevokeUserSessions)
	}

	r := httpapi.New(a.deps)
	ln, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		return err
	}
	stop, release := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer release()
	slog.Info("bkn-safe listening", "addr", a.cfg.HTTPAddr)
	return serve(stop, &http.Server{Handler: r.Handler(), ReadHeaderTimeout: readHeaderTimeout}, ln)
}

const (
	// shutdownTimeout bounds the wait for requests in flight after a stop
	// signal; Kubernetes kills the Pod 30 seconds after SIGTERM, and the
	// audit and notification flushes come after this wait.
	shutdownTimeout = 10 * time.Second
	// readHeaderTimeout drops a client that never finishes its headers.
	readHeaderTimeout = 30 * time.Second
)

// serve runs srv on ln until it fails or stop ends. After a stop it closes
// the listener, waits up to shutdownTimeout for the requests in flight, and
// returns nil: a stop is a clean exit.
func serve(stop context.Context, srv *http.Server, ln net.Listener) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-stop.Done():
	}
	slog.Info("bkn-safe shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

func (a *App) ensureAuthorizationMigrationReady(ctx context.Context) error {
	if err := authzgate.SeedFreshInstallMarker(ctx, a.db, a.freshAuthorizationStore); err != nil {
		return err
	}
	return authzgate.VerifyCurrentMarker(ctx, a.db)
}

// dynamicRegistration is the MCP client sign-in surface, nil when disabled.
func dynamicRegistration(cfg *config.Config, hydraAdmin *auth.HydraAdmin) *httpapi.OAuthDynamicRegistration {
	reg := cfg.OAuth.DynamicRegistration
	if !reg.Enabled {
		return nil
	}
	return &httpapi.OAuthDynamicRegistration{
		Registrar:              hydraAdmin,
		HydraPublicURL:         cfg.Hydra.PublicURL,
		AllowedRedirectOrigins: reg.AllowedRedirectOrigins,
		RatePerMinute:          reg.RatePerMinute,
	}
}

// slogWarner sends the notify client's dropped-request summaries to slog.
type slogWarner struct{}

func (slogWarner) Warnf(template string, args ...interface{}) {
	slog.Warn(fmt.Sprintf(template, args...))
}
