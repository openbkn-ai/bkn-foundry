// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package app owns the ontology-query process lifecycle. Paid distributions
// can boot the open-core application, assemble private extensions, and only
// then start serving requests.
package app

import (
	"context"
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
	_ "time/tzdata"
	_ "unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel"
	"github.com/openbkn-ai/licverify"
	_ "go.uber.org/automaxprocs"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/agent_operator"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/auth"
	knproxy "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/kn_proxy"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/ontology_manager"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/opensearch"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/vega_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/driveradapters"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
	proxycontext "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/proxy_context"
	"github.com/openbkn-ai/bkn-foundry/comm-go/bkntrace/evidencepublisher"
)

// Options supplies features assembled by the distribution at boot.
type Options struct {
	NewActionLogsService  func(*common.AppSetting) interfaces.ActionLogsService
	RunActionIndexSync    func(context.Context, *common.AppSetting)
	RunActionLogRetention func(*common.AppSetting)
	NewActionTypeService  func(*common.AppSetting) interfaces.ActionTypeService
	NewActionScheduler    func(*common.AppSetting, interfaces.ActionGovernanceGate) interfaces.ActionSchedulerService
}

// Application is a booted ontology-query process that has not started serving yet.
// Extension assembly belongs between Boot and Run.
type Application struct {
	actionOptions           Options
	appSetting              *common.AppSetting
	otelProviders           *otel.Providers
	restHandler             driveradapters.RestHandler
	evidenceRuntime         *evidencepublisher.PublisherRuntime
	evidenceProducer        interface{ Close() error }
	retentionOnly           bool
	refresh                 func(stop <-chan struct{})
	stop                    chan struct{}
	extensionMu             sync.Mutex
	extensionsFrozen        bool
	governanceGateInstalled bool
	routeExtensions         map[string]routeExtension
}

// Setting exposes immutable boot configuration to explicitly assembled extensions.
func (server *Application) Setting() *common.AppSetting {
	return server.appSetting
}

// InstallActionGovernanceGate replaces the action scheduler before routes are
// registered. Paid distributions assemble this between Boot and Run.
func (server *Application) InstallActionGovernanceGate(gate interfaces.ActionGovernanceGate) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return errors.New("ontology-query app: install action governance gate after Run")
	}
	if gate == nil || server.retentionOnly || server.governanceGateInstalled {
		return errors.New("ontology-query app: action governance gate cannot be installed")
	}
	server.restHandler = server.newRestHandler(gate)
	server.governanceGateInstalled = true
	return nil
}

func (server *Application) newRestHandler(gate interfaces.ActionGovernanceGate) driveradapters.RestHandler {
	options := server.actionOptions
	if options.NewActionTypeService == nil || options.NewActionScheduler == nil || options.NewActionLogsService == nil {
		return driveradapters.NewRestHandler(server.appSetting)
	}
	return driveradapters.NewRestHandlerWithActionModeling(server.appSetting,
		options.NewActionTypeService(server.appSetting), options.NewActionScheduler(server.appSetting, gate),
		options.NewActionLogsService(server.appSetting))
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
		return fmt.Errorf("ontology-query app: route extension %q needs a licensed tier, got %q", name, minEdition)
	}
	return server.registerRoutes(name, minEdition, install)
}

func (server *Application) registerRoutes(name string, minEdition licverify.Edition, install func(*gin.Engine)) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return fmt.Errorf("ontology-query app: register routes %q after Run", name)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("ontology-query app: route extension name is required")
	}
	if install == nil {
		return fmt.Errorf("ontology-query app: route extension %q has no installer", name)
	}
	if _, exists := server.routeExtensions[name]; exists {
		return fmt.Errorf("ontology-query app: route extension %q already registered", name)
	}
	server.routeExtensions[name] = routeExtension{name: name, minEdition: minEdition, install: install}
	return nil
}

func (server *Application) freezeRouteExtensions() []routeExtension {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		panic("ontology-query app: Run called more than once")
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
		if server.actionOptions.RunActionLogRetention == nil {
			logger.Info("Skipping action execution log retention because this distribution does not include it")
		} else {
			server.actionOptions.RunActionLogRetention(server.appSetting)
		}
		server.otelProviders.Shutdown(context.Background())
		return
	}
	logger.Info("Server Starting")
	routeExtensions := server.freezeRouteExtensions()
	entitlement.Freeze()
	if caps := entitlement.Assembled(); len(caps) > 0 {
		logger.Infof("Extensions assembled: %+v", caps)
	}
	if server.refresh != nil {
		go server.refresh(server.stop)
	}

	// Create the Gin engines and register APIs.
	handler := server.newHandler(routeExtensions)
	logger.Info("Server Register API Success")

	// Listen for interrupt signals (SIGINT and SIGTERM).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	// Receiving a signal triggers ctx.Done. stop stops receiving registered signals and releases those resources.
	defer stop()
	if run := server.actionOptions.RunActionIndexSync; run != nil {
		syncDone := make(chan struct{})
		go func() { defer close(syncDone); run(ctx, server.appSetting) }()
		defer func() { stop(); <-syncDone }()
	}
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
	if server.evidenceRuntime != nil {
		if _, err := server.evidenceRuntime.Close(ctx); err != nil {
			logger.Warnf("Evidence publisher runtime close failed: %v", err)
		}
	}
	if server.evidenceProducer != nil {
		if err := server.evidenceProducer.Close(); err != nil {
			logger.Warnf("Evidence Kafka producer close failed: %v", err)
		}
	}
	server.otelProviders.Shutdown(ctx)

	logger.Info("Server Exited")
}

// Boot initializes shared infrastructure without opening the HTTP listener.
// Paid entry points may register extensions after Boot returns and before Run.
func Boot(options Options) *Application {

	// Enable pprof.
	// go func() {
	// 	http.ListenAndServe("0.0.0.0:6060", nil)
	// }()

	logger.Info("Server Initializing")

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
		}
	} else {
		logger.Warn("BKN Trace Evidence Kafka publisher is disabled; workload is not 0.2-ready and evidence events will be dropped")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ACTION_EXECUTION_LOG_CLEANUP_ONLY")), "true") {
		return &Application{
			actionOptions:   options,
			appSetting:      appSetting,
			otelProviders:   otelProviders,
			retentionOnly:   true,
			refresh:         refresh,
			stop:            make(chan struct{}),
			routeExtensions: make(map[string]routeExtension),
		}
	}

	logics.SetAuthAccess(auth.NewHydraAuthAccess(appSetting))
	logics.SetAgentOperatorAccess(agent_operator.NewAgentOperatorAccess(appSetting))
	logics.SetModelFactoryAccess(model_factory.NewModelFactoryAccess(appSetting))
	logics.SetOntologyManagerAccess(ontology_manager.NewOntologyManagerAccess(appSetting))
	logics.SetEventRuleAccess(ontology_manager.NewEventRuleAccess(appSetting))
	logics.SetOpenSearchAccess(opensearch.NewOpenSearchAccess(appSetting))
	logics.SetVegaBackendAccess(vega_backend.NewVegaBackendAccess(appSetting))
	logics.SetProxyContextResolver(proxycontext.NewProxyContextResolver(knproxy.NewKnowledgeNetworkProxyAccess(appSetting)))

	server := &Application{
		appSetting:      appSetting,
		otelProviders:   otelProviders,
		actionOptions:   options,
		refresh:         refresh,
		stop:            make(chan struct{}),
		routeExtensions: make(map[string]routeExtension),
	}
	server.restHandler = server.newRestHandler(nil)
	if publisherRuntime != nil {
		server.evidenceRuntime = publisherRuntime.Runtime
		server.evidenceProducer = publisherRuntime.Producer
	}
	return server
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
