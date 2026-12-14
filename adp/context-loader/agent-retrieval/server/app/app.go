// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package app is context-loader's bootstrap, split out of package main so a
// second entry point can reuse it. The community binary (server/main.go) and
// the enterprise binary in openbkn-ee run the same startup code; they differ
// only in what happens between Boot and Run.
//
//	// community
//	a, _ := app.Boot(app.Options{})
//	a.Run()
//
//	// enterprise
//	a, _ := app.Boot(app.Options{})
//	eetools.Setup()   // registers everything it has; what may run is per call
//	a.Run()
//
// Boot installs the licence gate; Run freezes the assembly registry and then
// serves. Everything an extension needs in order to assemble itself exists
// between the two calls, and nothing can register once requests start flowing.
//
// The split is not cosmetic. Before it, mcp.NewMCPHandler() ran inside the
// struct literal in NewRestPublicHandler, which main called directly — the tool
// surface was fixed before any second entry point could get a word in.
//
// Design: bkn-docs docs/shared/licensing/ee-design.md §5.1.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/driveradapters"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/listener"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/restroute"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/notification"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

// Options configures Boot. The zero value is what the community entry point
// uses; it exists so adding an option later does not break either call site.
type Options struct{}

// App is a booted, not-yet-serving context-loader.
type App struct {
	config *config.Config
	// refresh keeps the licence snapshot current. Nil when this deployment has
	// no licence hub configured, which is every community deployment.
	refresh  func(stop <-chan struct{})
	stop     chan struct{}
	evidence *bkntrace.EvidencePublisherRuntime
}

// Server Service
type Server struct {
	// Health check
	httpHealthHandler  interfaces.HTTPRouterInterface
	restPublicHandler  interfaces.HTTPRouterInterface
	restPrivateHandler interfaces.HTTPRouterInterface
	config             *config.Config
	// extras are the extra listeners (extension/listener) that have a port.
	extras  []extraListener
	servers []*http.Server
}

// extraListener is a registered extra listener with the port the deployment gave it.
type extraListener struct {
	spec listener.Spec
	port int
}

// Boot brings up configuration and installs the licence gate. It builds no
// handlers and listens on nothing — that is Run's job, and the gap between the
// two is where extensions register.
//
// A deployment with no licence hub gets the deny-everything gate and carries
// on: community deployments never configure one, so this is a normal steady
// state rather than a misconfiguration to fail on.
func Boot(opts Options) (*App, error) {
	cfg := config.NewConfigLoader()
	var evidence *bkntrace.EvidencePublisherRuntime
	if strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_TRACE_EVIDENCE_PUBLISHER_ENABLED")), "true") {
		runtime, err := bkntrace.NewEvidencePublisherRuntime()
		if err != nil {
			return nil, err
		}
		bkntrace.SetEvidencePublisher(runtime.Runtime)
		evidence = runtime
	}
	// Set error code language
	common.SetLang(cfg.Project.Language)

	gate, refresh := entitlement.GateWithRunner()
	entitlement.SetGate(gate)

	return &App{config: cfg, refresh: refresh, stop: make(chan struct{}), evidence: evidence}, nil
}

// Run freezes the assembly registry, builds the handlers and serves. It does
// not return under normal operation.
//
// Freezing comes first, before any handler is built, because that is when the
// MCP tool catalogue and the route tree are materialised. A tool registered
// afterwards would be invisible to tools/list while still being callable, and
// two callers would disagree about what this server can do.
//
// Freezing lives here rather than in a socket package on purpose: it closes the
// whole registry, so a second socket calling its own Freeze would be the second
// call — and the second call is a bug.
//
// What it does NOT freeze is what may run. That is re-read from the licence on
// every call, so a certificate installed after startup takes effect without a
// restart.
func (a *App) Run() error {
	endpoint := strings.TrimSpace(os.Getenv("CONTEXT_LOADER_EXTENSION_MANIFEST_URL"))
	manifest := []byte(os.Getenv("CONTEXT_LOADER_EXTENSION_MANIFEST_JSON"))
	if endpoint != "" || len(manifest) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		tools, err := mcptool.LoadConfiguredHTTPProvider(ctx, endpoint, manifest, nil)
		cancel()
		if err != nil {
			return err
		}
		for _, tool := range tools {
			mcptool.Register(tool)
		}
	}
	entitlement.Freeze()
	extras, err := planExtraListeners(listener.Registered(), a.config.ExtraListeners, a.config.Project.Port)
	if err != nil {
		return err
	}
	if caps := entitlement.Assembled(); len(caps) > 0 {
		a.config.Logger.Infof("extensions assembled: %+v", caps)
	}
	if a.refresh != nil {
		go a.refresh(a.stop)
	}

	s := &Server{
		config:             a.config,
		httpHealthHandler:  driveradapters.NewHTTPHealthHandler(),
		restPublicHandler:  driveradapters.NewRestPublicHandler(a.config.Logger),
		restPrivateHandler: driveradapters.NewRestPrivateHandler(a.config.Logger),
		extras:             extras,
	}
	s.config.Logger.Info("start agent-retrieval server")
	if a.config.OTelProviders != nil {
		defer a.config.OTelProviders.Shutdown(context.Background())
	}
	defer s.config.Logger.Info("stop agent-retrieval server")
	s.Start()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if a.evidence != nil {
		go func() { _ = a.evidence.Runtime.Run(ctx) }()
	}
	var flushStop chan struct{}
	var flushDone chan struct{}
	if a.evidence != nil {
		flushStop = make(chan struct{})
		flushDone = make(chan struct{})
		go func() {
			defer close(flushDone)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
					result := a.evidence.Runtime.Flush(flushCtx)
					flushCancel()
					if result.Dropped > 0 {
						a.config.Logger.Warnf("BKN Trace Kafka evidence flush dropped %d records", result.Dropped)
					}
				case <-flushStop:
					return
				}
			}
		}()
	}
	<-ctx.Done()
	close(a.stop)
	s.shutdown(5 * time.Second)
	// The listeners are closed, so nothing publishes any more; send what is
	// still queued.
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := notification.Shutdown(notifyCtx); err != nil {
		a.config.Logger.Warnf("bkn-notify publisher shutdown: %v", err)
	}
	notifyCancel()
	if flushStop != nil {
		// Do not cancel an in-flight Flush: comm-go detaches the current batch
		// before sending it, so cancellation would drop its unsent tail and the
		// final shutdown drain could not recover those records.
		close(flushStop)
		periodicFlushStopped := false
		select {
		case <-flushDone:
			periodicFlushStopped = true
		case <-time.After(10 * time.Second):
			a.config.Logger.Warnf("BKN Trace Kafka evidence periodic flush did not stop before shutdown deadline")
		}
		if periodicFlushStopped {
			flushCtx, flushCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if result := a.evidence.Runtime.Flush(flushCtx); result.Dropped > 0 {
				a.config.Logger.Warnf("BKN Trace Kafka evidence shutdown flush dropped %d records", result.Dropped)
			}
			result, closeErr := a.evidence.Runtime.Close(flushCtx)
			if closeErr != nil {
				a.config.Logger.Warnf("BKN Trace Evidence publisher close: %v", closeErr)
			}
			if result.Dropped > 0 {
				a.config.Logger.Warnf("BKN Trace Kafka evidence shutdown close dropped %d records", result.Dropped)
			}
			flushCancel()
			_ = a.evidence.Producer.Close()
		}
	}
	return nil
}

// Start starts the server
func (s *Server) Start() {
	gin.SetMode(gin.ReleaseMode)

	s.listen(s.platformHandler(), s.config.Project.Port, "platform")
	for _, x := range s.extras {
		s.listen(x.spec.Serve(s.config.Logger), x.port, x.spec.Name)
	}
}

// planExtraListeners pairs each registered extra listener with its configured
// port. A listener without a port is left off; a port that is out of range or
// that collides with the main port or another listener is a configuration
// error, since a second listener that silently failed to bind would leave its
// callers with nothing to reach.
func planExtraListeners(
	registered []listener.Spec, cfg map[string]config.ExtraListenerConfig, mainPort int,
) ([]extraListener, error) {
	var out []extraListener
	used := map[int]string{mainPort: "project.port"}
	for _, spec := range registered {
		port := cfg[spec.Name].Port
		if port == 0 {
			continue
		}
		key := "extra_listeners." + spec.Name + ".port"
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("%s must be between 1 and 65535", key)
		}
		if other, taken := used[port]; taken {
			return nil, fmt.Errorf("%s must differ from %s", key, other)
		}
		used[port] = key
		out = append(out, extraListener{spec: spec, port: port})
	}
	return out, nil
}

// platformHandler serves the platform router for the licence in force: a
// request the licence does not cover goes to a router the edition's routes were
// never mounted on (see restroute.Handler). A community binary registers no
// such route, and it is platformEngine itself.
func (s *Server) platformHandler() http.Handler {
	return restroute.Handler(func() http.Handler { return s.platformEngine() })
}

// platformEngine serves both the public authenticated API and the trusted
// in-cluster API.
func (s *Server) platformEngine() *gin.Engine {
	engine := s.baseEngine()

	routerInternalGroup := engine.Group("/api/agent-retrieval/in/v1")
	routerInternalGroup.Use(gin.Recovery())
	s.restPrivateHandler.RegisterRouter(routerInternalGroup)

	s.registerPublicRoutes(engine)
	return engine
}

func (s *Server) baseEngine() *gin.Engine {
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.UseRawPath = true
	routerHealth := engine.Group("/health")
	s.httpHealthHandler.RegisterRouter(routerHealth)
	return engine
}

func (s *Server) registerPublicRoutes(engine *gin.Engine) {
	routerGroup := engine.Group("/api/agent-retrieval/v1")
	routerGroup.Use(gin.Recovery())
	s.restPublicHandler.RegisterRouter(routerGroup)
}

func (s *Server) listen(handler http.Handler, port int, surface string) {
	srv := &http.Server{Addr: fmt.Sprintf("%s:%d", s.config.Project.Host, port), Handler: handler}
	s.servers = append(s.servers, srv)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.config.Logger.Errorf("start %s server failed, error: %v", surface, err)
		}
	}()
}

// shutdown stops every listener, letting requests in flight finish.
func (s *Server) shutdown(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil {
			s.config.Logger.Warnf("shutdown %s: %v", srv.Addr, err)
		}
	}
}
