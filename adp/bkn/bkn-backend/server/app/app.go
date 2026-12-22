// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package app owns the bkn-backend process lifecycle. Paid distributions can
// boot the open-core application, assemble private extensions, and only then
// start serving requests.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"

	// _ "net/http/pprof"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/bkntrace/evidencepublisher"
	libdb "github.com/openbkn-ai/bkn-foundry/comm-go/db"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel"
	"github.com/openbkn-ai/licverify"
	_ "go.uber.org/automaxprocs"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/operationaudit"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/action_schedule"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/action_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/agent_operator"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/auth"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/capability_binding"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/concept_group"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/kn_proxy"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/kn_version"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/knowledge_base"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/knowledge_network"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/object_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/opensearch"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/redis_client"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/relation_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/risk_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/value_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/vega_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/driveradapters"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	knlogic "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/knowledge_network"
	permission_service "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/resultcache"
	vega_backend_service "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
	queryapp "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/app"
	querytrace "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/bkn_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/worker"
)

// Options supplies the features a distribution assembles at boot.
type Options struct {
	NewActionTypeService        func(*common.AppSetting) interfaces.ActionTypeService
	NewCapabilityBindingService func(*common.AppSetting) interfaces.CapabilityBindingService
	NewKNVersionService         func(*common.AppSetting, interfaces.KNMainPublisher) interfaces.KNVersionService
	// Query supplies the features of the query routes.
	Query queryapp.Options
}

// cleanupOnlyEnv makes the process run one action execution log cleanup and exit. The
// retention CronJob starts the image this way.
const cleanupOnlyEnv = "ACTION_EXECUTION_LOG_CLEANUP_ONLY"

// Application is a booted bkn-backend process that has not started serving yet.
// Extension assembly belongs between Boot and Run.
type Application struct {
	appSetting       *common.AppSetting
	roles            roles
	query            *queryapp.Application
	queryOptions     queryapp.Options
	retentionOnly    bool
	db               *sql.DB
	otelProviders    *otel.Providers
	restHandler      driveradapters.RestHandler
	conceptSyncer    *worker.ConceptSyncer
	proxySyncWorker  *worker.ProxySyncWorker
	evidenceRuntime  *evidencepublisher.PublisherRuntime
	evidenceProducer interface{ Close() error }
	auditRuntime     *operationaudit.KafkaRuntime
	auditRecorder    *operationaudit.KafkaRecorder
	auditRecovery    bool
	auditTelemetry   *operationaudit.PublishTelemetry
	refresh          func(stop <-chan struct{})
	stop             chan struct{}
	extensionMu      sync.Mutex
	extensionsFrozen bool
	routeExtensions  map[string]routeExtension
	workerExtensions map[string]func(context.Context) error
}

// Setting exposes immutable boot configuration to explicitly assembled extensions.
func (server *Application) Setting() *common.AppSetting {
	return server.appSetting
}

// Query is the query side of the process, where distributions assemble the query
// features between Boot and Run.
func (server *Application) Query() *queryapp.Application {
	return server.query
}

// DB exposes the shared database connection to persistence adapters assembled by extensions.
func (server *Application) DB() *sql.DB {
	return server.db
}

// RegisterRoutes adds one explicitly named route extension that every licence
// tier serves. Registration is only valid after Boot and before Run; duplicate
// names are rejected so a paid binary cannot silently replace another
// capability's surface.
func (server *Application) RegisterRoutes(name string, install func(*gin.Engine)) error {
	return server.registerRoutes(name, licverify.EditionCommunity, install)
}

// RegisterLicensedRoutes adds one explicitly named route extension that only a
// licence of minEdition or above serves. Below it the routes are not mounted at
// all, so every path variant answers like a binary without them. The licence
// is read per request, so a certificate imported later takes effect without a
// restart. The same registration rules as RegisterRoutes apply.
func (server *Application) RegisterLicensedRoutes(name string, minEdition licverify.Edition, install func(*gin.Engine)) error {
	if !minEdition.AtLeast(licverify.EditionProfessional) {
		return fmt.Errorf("bkn-backend app: route extension %q needs a licensed tier, got %q", name, minEdition)
	}
	return server.registerRoutes(name, minEdition, install)
}

func (server *Application) registerRoutes(name string, minEdition licverify.Edition, install func(*gin.Engine)) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return fmt.Errorf("bkn-backend app: register routes %q after Run", name)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("bkn-backend app: route extension name is required")
	}
	if install == nil {
		return fmt.Errorf("bkn-backend app: route extension %q has no installer", name)
	}
	if _, exists := server.routeExtensions[name]; exists {
		return fmt.Errorf("bkn-backend app: route extension %q already registered", name)
	}
	server.routeExtensions[name] = routeExtension{name: name, minEdition: minEdition, install: install}
	return nil
}

// RegisterWorker adds one background worker to the application lifecycle.
// The worker blocks until ctx is canceled and must stop within the shutdown deadline.
// Registration is only valid after Boot and before Run.
func (server *Application) RegisterWorker(name string, run func(context.Context) error) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return fmt.Errorf("bkn-backend app: register worker %q after Run", name)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("bkn-backend app: worker extension name is required")
	}
	if run == nil {
		return fmt.Errorf("bkn-backend app: worker extension %q has no runner", name)
	}
	if server.workerExtensions == nil {
		server.workerExtensions = make(map[string]func(context.Context) error)
	}
	if _, exists := server.workerExtensions[name]; exists {
		return fmt.Errorf("bkn-backend app: worker extension %q already registered", name)
	}
	server.workerExtensions[name] = run
	return nil
}

type workerExtension struct {
	name string
	run  func(context.Context) error
}

func (server *Application) frozenWorkerExtensions() []workerExtension {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	names := make([]string, 0, len(server.workerExtensions))
	for name := range server.workerExtensions {
		names = append(names, name)
	}
	sort.Strings(names)
	workers := make([]workerExtension, 0, len(names))
	for _, name := range names {
		workers = append(workers, workerExtension{name: name, run: server.workerExtensions[name]})
	}
	return workers
}

func startWorkerExtensions(ctx context.Context, workers []workerExtension) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		var running sync.WaitGroup
		for _, extension := range workers {
			running.Add(1)
			go func() {
				defer running.Done()
				err := extension.run(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					logger.Errorf("Worker extension %q stopped: %s", extension.name, common.SafeErrorSummary(err))
				} else {
					logger.Warnf("Worker extension %q stopped before shutdown", extension.name)
				}
			}()
		}
		running.Wait()
	}()
	return done
}

func (server *Application) freezeRouteExtensions() []routeExtension {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		panic("bkn-backend app: Run called more than once")
	}
	server.extensionsFrozen = true
	names := make([]string, 0, len(server.routeExtensions))
	for name := range server.routeExtensions {
		names = append(names, name)
	}
	sort.Strings(names)
	extensions := make([]routeExtension, 0, len(names))
	for _, name := range names {
		extensions = append(extensions, server.routeExtensions[name])
	}
	return extensions
}

// Run freezes the assembled process shape and serves until shutdown.
func (server *Application) Run() {
	if server.retentionOnly {
		queryapp.RunActionLogRetention(server.queryOptions)
		server.otelProviders.Shutdown(context.Background())
		return
	}
	logger.Infof("Server Starting with roles %s", server.roles)
	// Recovery stays alive until all mutation producers have drained.
	auditStop, auditDone := make(chan struct{}), make(chan struct{})
	if server.auditRecovery {
		go func() {
			defer close(auditDone)
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			operationaudit.ReconnectPublisher(auditStop, ticker.C, server.auditRecorder, func() (operationaudit.KafkaPublisher, func(), error) {
				runtime, err := operationaudit.NewKafkaRuntimeFromEnv(server.auditTelemetry)
				if err != nil {
					return nil, nil, err
				}
				return runtime.Publisher, func() {
					if err := runtime.Close(); err != nil {
						logger.Warn("Recovered Audit Kafka producer close failed")
					}
				}, nil
			})
		}()
	} else {
		close(auditDone)
	}
	routeExtensions := server.freezeRouteExtensions()
	workerExtensions := server.frozenWorkerExtensions()
	entitlement.Freeze()
	if caps := entitlement.Assembled(); len(caps) > 0 {
		logger.Infof("Extensions assembled: %+v", caps)
	}
	if server.refresh != nil {
		go server.refresh(server.stop)
	}

	vbs := vega_backend_service.NewVegaBackendService(server.appSetting, logics.VBA)
	err := logics.Init(context.Background(), server.appSetting, vbs)
	if err != nil {
		panic(err)
	}

	// Create the Gin engines and register APIs.
	handler := routeByRole(server.roles, server.newHandler(routeExtensions), server.query.Handler())
	logger.Info("Server Register API Success")

	extensionCtx, stopExtensions := context.WithCancel(context.Background())
	extensionsDone := closedChannel()
	queryDone := closedChannel()
	if server.roles.bkn {
		go server.conceptSyncer.Start()
		server.proxySyncWorker.Start()
		extensionsDone = startWorkerExtensions(extensionCtx, workerExtensions)
	}
	if server.roles.query {
		queryDone = server.query.StartBackground(extensionCtx)
	}

	// Listen for interrupt signals (SIGINT and SIGTERM).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	// Receiving a signal triggers ctx.Done. stop stops receiving registered signals and releases those resources.
	defer stop()
	var runtimeDone <-chan error
	var flusher evidenceFlusher
	if server.evidenceRuntime != nil {
		flusher = server.evidenceRuntime
		done := make(chan error, 1)
		runtimeDone = done
		go func() { done <- server.evidenceRuntime.Run(ctx) }()
	}
	flushDone := startEvidenceFlushLoop(ctx, flusher, time.Second)

	// Initialize the HTTP service.
	s := &http.Server{
		Addr:           ":" + strconv.Itoa(server.appSetting.ServerSetting.HttpPort),
		Handler:        handler,
		ReadTimeout:    server.appSetting.ServerSetting.ReadTimeOut * time.Second,
		WriteTimeout:   server.appSetting.ServerSetting.WriteTimeout * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	// Start the HTTP service.
	go func() {
		err := s.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			logger.Fatalf("s.ListenAndServe err:%v", err)
		}
	}()

	logger.Infof("Server Started on Port:%d", server.appSetting.ServerSetting.HttpPort)

	<-ctx.Done()
	close(server.stop)

	// Set the system's last processed time.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	<-flushDone
	if runtimeDone != nil {
		<-runtimeDone
	}

	// Stop the HTTP service.
	logger.Info("Server Start Shutdown")
	if err := s.Shutdown(ctx); err != nil {
		logger.Fatalf("Server Shutdown:%v", err)
	}
	stopExtensions()
	select {
	case <-extensionsDone:
	case <-ctx.Done():
		logger.Warn("Worker extensions did not stop before the shutdown deadline")
	}
	select {
	case <-queryDone:
	case <-ctx.Done():
		logger.Warn("Query background tasks did not stop before the shutdown deadline")
	}
	// Stop accepting mutations and let in-flight handlers finish before the
	// outbox workers are canceled. Otherwise a request can enqueue work after
	// every local worker has already exited.
	if server.roles.bkn {
		server.proxySyncWorker.Stop()
	}
	if server.evidenceRuntime != nil {
		if _, err := server.evidenceRuntime.Close(ctx); err != nil {
			logger.Warnf("Evidence publisher runtime close failed: %v", err)
		}
	}
	if server.evidenceProducer != nil {
		if err := bkntrace.CloseEvidenceProducer(server.evidenceProducer); err != nil {
			logger.Warnf("Evidence Kafka producer close failed: %v", err)
		}
	}
	close(auditStop)
	<-auditDone
	if err := server.auditRuntime.Close(); err != nil {
		logger.Warnf("Audit Kafka producer close failed: %v", err)
	}

	server.otelProviders.Shutdown(ctx)

	logger.Info("Server Exited")
}

func closedChannel() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

type evidenceFlusher interface {
	Flush(context.Context) evidencepublisher.DrainResult
}

func startEvidenceFlushLoop(ctx context.Context, publisher evidenceFlusher, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if publisher == nil {
		close(done)
		return done
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(done)
		for {
			select {
			case <-ticker.C:
				publisher.Flush(context.Background())
			case <-ctx.Done():
				return
			}
		}
	}()
	return done
}

// Boot initializes shared infrastructure without opening the HTTP listener.
// Paid entry points may register extensions after Boot returns and before Run.
func Boot(options Options) *Application {

	// Enable pprof.
	// go func() {
	// 	http.ListenAndServe("0.0.0.0:6060", nil)
	// }()

	logger.Info("Server Initializing")

	serverRoles, err := parseRoles(os.Getenv(rolesEnv))
	if err != nil {
		logger.Fatalf("Invalid roles: %v", err)
	}

	// Initialize service configuration.
	appSetting := common.NewSetting()
	logger.Info("Server Init Setting Success")

	// Configure error-code locales.
	i18n.SetLang(appSetting.ServerSetting.Language)
	logger.Info("Server Set Language Success")

	// Configure Gin run mode.
	gin.SetMode(appSetting.ServerSetting.RunMode)
	logger.Infof("Server RunMode: %s", appSetting.ServerSetting.RunMode)

	logger.Infof("Server Start By Port:%d", appSetting.ServerSetting.HttpPort)

	otelProviders, err := otel.InitOTel(context.Background(), &appSetting.OtelSetting)
	if err != nil {
		logger.Fatalf("Failed to initialize OpenTelemetry provider: %v", err)
	}

	gate, refresh := entitlement.GateWithRunner()
	entitlement.SetGate(gate)
	if strings.EqualFold(strings.TrimSpace(os.Getenv(cleanupOnlyEnv)), "true") {
		return &Application{appSetting: appSetting, otelProviders: otelProviders,
			queryOptions: options.Query, retentionOnly: true}
	}

	// Initialize the database connection.
	db := libdb.NewDB(&appSetting.DBSetting)
	logics.SetDB(db)
	var publisherRuntime *bkntrace.EvidencePublisherRuntime
	if strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_TRACE_EVIDENCE_PUBLISHER_ENABLED")), "true") {
		publisherRuntime, err = bkntrace.NewEvidencePublisherRuntime()
		if err != nil {
			if errors.Is(err, bkntrace.ErrInvalidEvidencePublisherConfiguration) {
				logger.Fatalf("Failed to initialize enabled Evidence Kafka publisher: %v", err)
				return nil
			}
			logger.Warnf("Evidence Kafka publisher unavailable; evidence will be dropped until Kafka recovers: %v", err)
		} else {
			bkntrace.SetEvidencePublisher(publisherRuntime.Runtime)
			// The query routes publish to the same stream; their events keep their producer module.
			querytrace.SetEvidencePublisher(publisherRuntime.Runtime)
		}
	} else {
		logger.Warn("BKN Trace Evidence Kafka publisher is disabled; workload is not 0.2-ready and evidence events will be dropped")
	}

	auditTelemetry := operationaudit.NewPublishTelemetry()
	var auditRuntime *operationaudit.KafkaRuntime
	if strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_AUDIT_KAFKA_ENABLED")), "true") {
		auditRuntime, err = operationaudit.NewKafkaRuntimeFromEnv(auditTelemetry)
		if err != nil {
			if errors.Is(err, operationaudit.ErrInvalidKafkaConfiguration) {
				logger.Fatalf("Audit Kafka publisher enabled but invalid: %v", err)
			}
			logger.Warnf("Audit Kafka publisher unavailable; audit coverage_gap: %v", err)
		}
	} else {
		logger.Warn("Audit Kafka publisher is disabled; management Audit coverage_gap")
	}

	// Authentication, authorization, and managed-proxy enforcement are mandatory.
	bknSafeURL, err := common.NormalizeBknSafeURL(os.Getenv("BKN_SAFE_URL"))
	if err != nil {
		logger.Fatalf("Invalid bkn-safe configuration: %v", err)
	}
	logics.SetAuthAccess(auth.NewHydraAuthAccess(appSetting))
	logics.SetPermissionAccess(permission.NewPermissionAccess(bknSafeURL))
	logics.SetManagedProxyAccess(kn_proxy.NewManagedProxyAccess(bknSafeURL))
	logics.SetUserMgmtAccess(user_mgmt.NewUserMgmtAccess(bknSafeURL))
	logics.SetActionScheduleAccess(action_schedule.NewActionScheduleAccess(appSetting))
	logics.SetAgentOperatorAccess(agent_operator.NewAgentOperatorAccess(appSetting))
	// Optional: only Enterprise deployments run kb-api. Without it, mounting a knowledge base is refused.
	kbAPIURL, err := common.NormalizeKBAPIURL(os.Getenv("KB_API_URL"))
	if err != nil {
		logger.Fatalf("Invalid kb-api configuration: %v", err)
	}
	logics.SetKnowledgeBaseAccess(knowledge_base.NewKnowledgeBaseAccess(kbAPIURL))
	logics.SetActionTypeAccess(action_type.NewActionTypeAccess(appSetting))
	logics.SetConceptGroupAccess(concept_group.NewConceptGroupAccess(appSetting))
	logics.SetKNAccess(knowledge_network.NewKNAccess(appSetting))
	// A child's policy is shared by every branch; it goes only when no branch defines the child.
	if presence, ok := logics.KNA.(interfaces.KNChildPresence); ok {
		permission_service.SetKNChildPresence(presence)
	}
	logics.SetKNVersionAccess(kn_version.NewKNVersionAccess(appSetting),
		permission_service.TrackBranchChildren(kn_version.NewBranchCopier(appSetting)))
	logics.SetKNProxyAccess(kn_proxy.NewAccess(db))
	proxyOutboxAccess := kn_proxy.NewOutboxAccess(db)
	if appSetting.ServerSetting.ProxySyncWorkerEnabled {
		logics.SetKNProxyOutboxAccess(proxyOutboxAccess)
	} else {
		// A disabled consumer must not leave producers accepting writes into an
		// undrained queue. A nil outbox keeps the existing synchronous publication
		// path active during a stopped upgrade or an operator kill switch.
		logics.SetKNProxyOutboxAccess(nil)
	}
	logics.SetCapabilityBindingAccess(capability_binding.NewCapabilityBindingAccess(appSetting))
	logics.SetModelFactoryAccess(model_factory.NewModelFactoryAccess(appSetting))
	logics.SetOpenSearchAccess(opensearch.NewOpenSearchAccess(appSetting))
	logics.SetObjectTypeAccess(object_type.NewObjectTypeAccess(appSetting))
	logics.SetRelationTypeAccess(relation_type.NewRelationTypeAccess(appSetting))
	logics.SetRiskTypeAccess(risk_type.NewRiskTypeAccess(appSetting))
	logics.SetValueTypeAccess(value_type.NewValueTypeAccess(appSetting))
	logics.SetVegaBackendAccess(vega_backend.NewVegaBackendAccess(appSetting))
	if appSetting.RedisSetting != nil {
		if rdb, err := redis_client.New(appSetting.RedisSetting); err != nil {
			logger.Errorf("The result cache stays off, its Redis is misconfigured: %v", err)
		} else {
			logics.SetResultCache(resultcache.New(rdb, func() common.ResultCacheSetting {
				return appSetting.ServerSetting.ResultCache
			}))
		}
	}

	if options.NewActionTypeService != nil {
		logics.ATS = options.NewActionTypeService(appSetting)
	}
	if options.NewCapabilityBindingService != nil {
		logics.CBS = options.NewCapabilityBindingService(appSetting)
	}
	if options.NewKNVersionService != nil {
		logics.SetKNVersionService(options.NewKNVersionService(appSetting, knlogic.NewKNService(appSetting)))
	}

	// Create and start the service.
	auditRecorder := operationaudit.NewKafkaRecorder(nil, os.Getenv("BKN_AUDIT_ENVIRONMENT"), auditTelemetry)
	if auditRuntime != nil {
		auditRecorder = operationaudit.NewKafkaRecorder(auditRuntime.Publisher, os.Getenv("BKN_AUDIT_ENVIRONMENT"), auditTelemetry)
	}
	server := &Application{
		appSetting:       appSetting,
		roles:            serverRoles,
		query:            queryapp.Assemble(options.Query, bkn_backend.New(appSetting), logics.VBA),
		queryOptions:     options.Query,
		db:               db,
		otelProviders:    otelProviders,
		restHandler:      driveradapters.NewRestHandler(appSetting, auditRecorder),
		auditRuntime:     auditRuntime,
		auditRecorder:    auditRecorder,
		auditRecovery:    auditRuntime == nil && strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_AUDIT_KAFKA_ENABLED")), "true"),
		auditTelemetry:   auditTelemetry,
		refresh:          refresh,
		stop:             make(chan struct{}),
		routeExtensions:  make(map[string]routeExtension),
		workerExtensions: make(map[string]func(context.Context) error),
		conceptSyncer:    worker.NewConceptSyncer(appSetting),
		proxySyncWorker: worker.NewProxySyncWorker(appSetting, proxyOutboxAccess, logics.MPA,
			permission_service.NewPermissionService(appSetting)),
	}
	if publisherRuntime != nil {
		server.evidenceRuntime = publisherRuntime.Runtime
		server.evidenceProducer = publisherRuntime.Producer
	}
	return server
}
