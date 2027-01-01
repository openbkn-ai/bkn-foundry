// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package app exposes Vega startup as an explicit assembly lifecycle.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "unicode/utf8"

	"github.com/gin-gonic/gin"
	libdb "github.com/openbkn-ai/bkn-foundry/comm-go/db"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common/operationaudit"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/auth"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/bkn_agent"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/build_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/build_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/catalog_health_check_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/connector_type"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/discover_schedule"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/discover_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/kafka"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/model_factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/permission"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/semantic_understanding_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/drivenadapters/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/driveradapters"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/tasknotify"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/worker"
)

// Options configures Boot. The zero value is the community entry point.
type Options struct{}

// App is booted but not yet serving. Enterprise code registers connectors
// between Boot and Run.
type App struct {
	appSetting       *common.AppSetting
	otelProviders    *otel.Providers
	restHandler      driveradapters.RestHandler
	connectorFactory interfaces.ConnectorFactory
	workerManager    *worker.WorkerManager
	refresh          func(stop <-chan struct{})
	stop             chan struct{}
}

// AppSetting returns the configuration instance resolved during Boot.
func (app *App) AppSetting() *common.AppSetting {
	return app.appSetting
}

func (app *App) start() error {
	logger.Info("Server Starting")

	// Create gin.engine and register the API
	engine := gin.New()

	app.restHandler.RegisterPublic(engine)
	logger.Info("Server Register API Success")

	// server observes process signals and starts graceful shutdown when one arrives.
	runCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Initialize the http service
	s := &http.Server{
		Addr:           ":" + strconv.Itoa(app.appSetting.ServerSetting.HttpPort),
		Handler:        engine,
		ReadTimeout:    time.Duration(app.appSetting.ServerSetting.ReadTimeOut) * time.Second,
		WriteTimeout:   time.Duration(app.appSetting.ServerSetting.WriteTimeout) * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	// Start the http service.
	go func() {
		err := s.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			logger.Fatalf("s.ListenAndServe err:%v", err)
		}
	}()

	logger.Infof("Server Started on Port:%d", app.appSetting.ServerSetting.HttpPort)

	<-runCtx.Done()

	app.restHandler.SetReady(false)

	// Set the last processing time of the system
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Stop the http service
	logger.Info("Server Start Shutdown")
	if err := s.Shutdown(ctx); err != nil {
		logger.Errorf("Server Shutdown: %v", err)
	}

	app.workerManager.Stop()
	close(app.stop)

	// Workers have stopped publishing; send what is still queued.
	if logics.NP != nil {
		if err := logics.NP.Shutdown(context.Background()); err != nil {
			logger.Warnf("Notification publisher shutdown: %v", err)
		}
	}

	app.otelProviders.Shutdown(context.Background())

	logger.Info("Server Exited")
	return nil
}

// Boot initializes all core dependencies and assembles built-in local
// connectors, but does not finalize the factory, start workers, or listen for
// HTTP requests.
func Boot(_ Options) (*App, error) {
	if err := common.ValidateServerTimeZone(); err != nil {
		return nil, err
	}
	logger.Info("Server Initializing")

	// Initialize the service configuration
	appSetting := common.NewSetting()
	logger.Info("Server Init Setting Success")

	// Set the error code language
	i18n.SetLang(appSetting.ServerSetting.Language)
	logger.Info("Server Set Language Success")

	// Set the running mode of gin
	gin.SetMode(appSetting.ServerSetting.RunMode)
	logger.Infof("Server RunMode: %s", appSetting.ServerSetting.RunMode)

	logger.Infof("Server Start By Port:%d", appSetting.ServerSetting.HttpPort)

	otelProviders, err := otel.InitOTel(context.Background(), &appSetting.OtelSetting)
	if err != nil {
		return nil, fmt.Errorf("initialize OpenTelemetry provider: %w", err)
	}

	// Initialize the database connection
	db := libdb.NewDB(&appSetting.DBSetting)
	logics.SetDB(db)

	// The Set order is sorted in ascending alphabetical order
	logics.SetAuthAccess(auth.NewHydraAuthAccess(appSetting))
	logics.SetPermissionAccess(permission.NewPermissionAccess(appSetting))
	logics.SetUserMgmtAccess(user_mgmt.NewUserMgmtAccess(appSetting))
	logics.SetProxyAuthorizationAccess(permission.NewProxyAuthorizationAccess())

	logics.SetBuildTaskAccess(build_task.NewBuildTaskAccess(appSetting))
	logics.SetBuildScheduleAccess(build_schedule.NewBuildScheduleAccess(appSetting))
	logics.SetCatalogAccess(catalog.NewCatalogAccess(appSetting))
	logics.SetCatalogHealthCheckScheduleAccess(catalog_health_check_schedule.NewCatalogHealthCheckScheduleAccess(appSetting))
	logics.SetConnectorTypeAccess(connector_type.NewConnectorTypeAccess(appSetting))
	logics.SetDiscoverScheduleAccess(discover_schedule.NewDiscoverScheduleAccess(appSetting))
	logics.SetDiscoverTaskAccess(discover_task.NewDiscoverTaskAccess(appSetting))
	logics.SetKafkaAccess(kafka.NewKafkaAccess(appSetting))
	logics.SetModelFactoryAccess(model_factory.NewModelFactoryAccess(appSetting))
	logics.SetResourceAccess(resource.NewResourceAccess(appSetting))
	logics.SetBknAgentAccess(bkn_agent.NewBknAgentAccess(appSetting))
	logics.SetSemanticUnderstandingTaskAccess(semantic_understanding_task.NewSemanticUnderstandingTaskAccess(appSetting))
	// Notifications are off when BKN_NOTIFY_URL is empty. Set before the
	// worker manager builds the task services that publish.
	if url := os.Getenv("BKN_NOTIFY_URL"); url != "" {
		logics.SetNotifyPublisher(notify.NewPublisher(notify.Config{BaseURL: url, Source: tasknotify.Source}))
	}

	gate, refresh := entitlement.GateWithRunner()
	entitlement.SetGate(gate)

	connectorFactory := factory.NewConnectorFactory(appSetting)
	connectorFactory.RegisterCoreLocalConnectors()

	workerManager := worker.NewWorkerManager(appSetting)

	return &App{
		appSetting:       appSetting,
		otelProviders:    otelProviders,
		refresh:          refresh,
		stop:             make(chan struct{}),
		connectorFactory: connectorFactory,
		workerManager:    workerManager,
	}, nil
}

// Run finalizes connector assembly, then starts workers and the HTTP service.
func (app *App) Run() error {
	app.connectorFactory.Finalize()
	auditTelemetry := operationaudit.NewPublishTelemetry()
	var auditRecorder *operationaudit.KafkaRecorder
	retryAuditConnection := false
	if os.Getenv("VEGA_AUDIT_KAFKA_ENABLED") == "true" {
		auditRecorder = operationaudit.NewKafkaRecorder(nil, os.Getenv("VEGA_AUDIT_ENVIRONMENT"), auditTelemetry)
		auditRuntime, err := operationaudit.NewKafkaRuntimeFromEnv(auditTelemetry)
		if err != nil {
			if errors.Is(err, operationaudit.ErrInvalidKafkaConfiguration) {
				return fmt.Errorf("initialize Vega Audit Kafka publisher: %w", err)
			}
			logger.Warnf("Vega Audit Kafka publisher unavailable at startup; management requests remain fail-open: %v", err)
			retryAuditConnection = true
		} else {
			defer func() { _ = auditRuntime.Close() }()
			auditRecorder.SetPublisher(auditRuntime.Publisher)
		}
	}

	if app.refresh != nil {
		go app.refresh(app.stop)
	}

	logger.Info("VEGA Manager Init Connector Factory Success")

	if err := app.workerManager.Start(context.Background()); err != nil {
		return fmt.Errorf("start background workers: %w", err)
	}
	logger.Info("VEGA Manager Init Background Workers Success")
	var recoveryDone chan struct{}
	if retryAuditConnection {
		recoveryDone = make(chan struct{})
		go func() {
			defer close(recoveryDone)
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			operationaudit.ReconnectPublisher(app.stop, ticker.C, auditRecorder, func() (operationaudit.KafkaPublisher, func(), error) {
				runtime, err := operationaudit.NewKafkaRuntimeFromEnv(auditTelemetry)
				if err != nil {
					return nil, nil, err
				}
				return runtime.Publisher, func() { _ = runtime.Close() }, nil
			})
		}()
	}

	app.restHandler = driveradapters.NewRestHandler(app.appSetting, auditRecorder, auditTelemetry)
	err := app.start()
	if recoveryDone != nil {
		<-recoveryDone
	}
	return err
}
