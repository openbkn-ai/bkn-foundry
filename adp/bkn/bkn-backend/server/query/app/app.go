// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package app assembles the query side of bkn-backend: the ontology-query
// routes and the services behind them. bkn-backend's own app package boots the
// process, owns the HTTP server and the shared runtimes, and mounts this
// assembly next to its own routes. Paid distributions reach it through
// bkn-backend's Application.Query between Boot and Run.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/licverify"

	bkninterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/agent_operator"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/auth"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/bkn_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/opensearch"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/vega_backend"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/driveradapters"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
	proxycontext "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/proxy_context"
)

// RoutePrefix is the path prefix of every query route. bkn-backend sends the
// requests under it to the query handler and every other request to its own.
const RoutePrefix = "/api/ontology-query/"

// Options supplies the query features assembled by the distribution at boot.
type Options struct {
	NewActionLogsService  func(*common.AppSetting) interfaces.ActionLogsService
	RunActionIndexSync    func(context.Context, *common.AppSetting)
	RunActionLogRetention func(*common.AppSetting)
	NewActionTypeService  func(*common.AppSetting) interfaces.ActionTypeService
	NewActionScheduler    func(*common.AppSetting, interfaces.ActionGovernanceGate) interfaces.ActionSchedulerService
}

// Application is the assembled query side of a bkn-backend process.
// Extension assembly belongs between Assemble and Handler.
type Application struct {
	actionOptions           Options
	appSetting              *common.AppSetting
	modeling                *bkn_backend.Access
	restHandler             driveradapters.RestHandler
	extensionMu             sync.Mutex
	extensionsFrozen        bool
	governanceGateInstalled bool
	routeExtensions         map[string]routeExtension
}

// Setting exposes immutable boot configuration to explicitly assembled extensions.
func (server *Application) Setting() *common.AppSetting {
	return server.appSetting
}

// Modeling is the in-process access to bkn-backend's definitions, where paid
// distributions install the readers only they assemble.
func (server *Application) Modeling() *bkn_backend.Access {
	return server.modeling
}

// Actions does in process what the internal action routes do, for the modeling side's own
// callers. It answers with the handler assembled when the call is made, so a governance gate
// installed later still applies.
func (server *Application) Actions() driveradapters.ActionCalls {
	return actionCalls{server}
}

type actionCalls struct{ server *Application }

func (a actionCalls) CheckActionExecution(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) error {
	return a.server.restHandler.CheckActionExecution(ctx, account, req)
}

func (a actionCalls) ExecuteAction(ctx context.Context, account interfaces.AccountInfo, req *interfaces.ActionExecutionRequest) (*interfaces.ActionExecutionResponse, error) {
	return a.server.restHandler.ExecuteAction(ctx, account, req)
}

func (a actionCalls) TrialAction(ctx context.Context, account interfaces.AccountInfo, knID, branch string, action *interfaces.ActionType) (*interfaces.ActionTrialResponse, error) {
	return a.server.restHandler.TrialAction(ctx, account, knID, branch, action)
}

// InstallActionGovernanceGate replaces the action scheduler before routes are
// registered. Paid distributions assemble this between Boot and Run.
func (server *Application) InstallActionGovernanceGate(gate interfaces.ActionGovernanceGate) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return errors.New("query app: install action governance gate after Run")
	}
	if gate == nil || server.governanceGateInstalled {
		return errors.New("query app: action governance gate cannot be installed")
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

// RegisterRoutes adds one explicitly named query route extension that every
// licence tier serves. Registration is only valid after Boot and before Run;
// duplicate names are rejected so a paid binary cannot silently replace
// another capability's surface.
func (server *Application) RegisterRoutes(name string, install func(*gin.Engine)) error {
	return server.registerRoutes(name, licverify.EditionCommunity, install)
}

// RegisterLicensedRoutes adds one explicitly named query route extension that
// only a licence of minEdition or above serves. Below it the routes are not
// mounted at all, so every path variant answers like a binary without them.
// The licence is read per request, so a certificate imported later takes
// effect without a restart. The same registration rules as RegisterRoutes apply.
func (server *Application) RegisterLicensedRoutes(name string, minEdition licverify.Edition, install func(*gin.Engine)) error {
	if !minEdition.AtLeast(licverify.EditionProfessional) {
		return fmt.Errorf("query app: route extension %q needs a licensed tier, got %q", name, minEdition)
	}
	return server.registerRoutes(name, minEdition, install)
}

func (server *Application) registerRoutes(name string, minEdition licverify.Edition, install func(*gin.Engine)) error {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		return fmt.Errorf("query app: register routes %q after Run", name)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("query app: route extension name is required")
	}
	if install == nil {
		return fmt.Errorf("query app: route extension %q has no installer", name)
	}
	if _, exists := server.routeExtensions[name]; exists {
		return fmt.Errorf("query app: route extension %q already registered", name)
	}
	server.routeExtensions[name] = routeExtension{name: name, minEdition: minEdition, install: install}
	return nil
}

func (server *Application) freezeRouteExtensions() []routeExtension {
	server.extensionMu.Lock()
	defer server.extensionMu.Unlock()
	if server.extensionsFrozen {
		panic("query app: Run called more than once")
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

// Handler freezes the assembled extensions and returns the handler of the
// query routes. It is called once, when bkn-backend starts serving.
func (server *Application) Handler() http.Handler {
	return server.newHandler(server.freezeRouteExtensions())
}

// StartBackground starts the query-side background tasks. The returned
// channel closes once they have stopped after ctx ends.
func (server *Application) StartBackground(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	run := server.actionOptions.RunActionIndexSync
	if run == nil {
		close(done)
		return done
	}
	go func() { defer close(done); run(ctx, server.appSetting) }()
	return done
}

// RunActionLogRetention runs one action execution log cleanup and returns. It
// serves the cleanup-only process the retention CronJob starts.
func RunActionLogRetention(options Options) {
	if options.RunActionLogRetention == nil {
		logger.Info("Skipping action execution log retention because this distribution does not include it")
		return
	}
	options.RunActionLogRetention(common.NewSetting())
}

// Assemble wires the query services. bkn-backend has already initialized the
// shared runtimes (logging, OpenTelemetry, entitlement and evidence); modeling
// reads its definitions in process and vega is its Vega client.
func Assemble(options Options, modeling *bkn_backend.Access, vega bkninterfaces.VegaBackendAccess) *Application {
	appSetting := common.NewSetting()

	logics.SetAuthAccess(auth.NewHydraAuthAccess(appSetting))
	logics.SetAgentOperatorAccess(agent_operator.NewAgentOperatorAccess(appSetting))
	logics.SetModelFactoryAccess(model_factory.NewModelFactoryAccess(appSetting))
	logics.SetOntologyManagerAccess(modeling)
	logics.SetEventRuleAccess(modeling)
	logics.SetOpenSearchAccess(opensearch.NewOpenSearchAccess(appSetting))
	logics.SetVegaBackendAccess(vega_backend.NewVegaBackendAccess(vega))
	logics.SetProxyContextResolver(proxycontext.NewProxyContextResolver(modeling))

	server := &Application{
		appSetting:      appSetting,
		actionOptions:   options,
		modeling:        modeling,
		routeExtensions: make(map[string]routeExtension),
	}
	server.restHandler = server.newRestHandler(nil)
	return server
}
