// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/mocks"
)

// executionFactoryServer answers every request with status and body and records the requests.
type executionFactoryServer struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (s *executionFactoryServer) last() *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return nil
	}
	return s.requests[len(s.requests)-1]
}

func newExecutionFactoryServer(t *testing.T, status int, body string) (*operatorIntegrationClient, *executionFactoryServer) {
	t.Helper()
	recorded := &executionFactoryServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorded.mu.Lock()
		recorded.requests = append(recorded.requests, r.Clone(context.Background()))
		recorded.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().WithContext(gomock.Any()).Return(logger).AnyTimes()
	logger.EXPECT().Debugf(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Debugf(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Debugf(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Errorf(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Errorf(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	return &operatorIntegrationClient{
		logger:     logger,
		baseURL:    srv.URL + "/api/agent-operator-integration",
		httpClient: rest.NewHTTPClientWithOptions(rest.HTTPClientOptions{TimeOut: 5}),
	}, recorded
}

const executionFactoryForbidden = `{"code":"AgentOperatorIntegration.Forbidden.CommonOperationForbidden",` +
	`"description":"You have no permission for this operation","solution":"Ask an administrator","link":"none"}`

var proxyAccount = interfaces.AccountIdentity{ID: "proxy-1", Type: interfaces.AccessorTypeApp}

// The tool reads used to turn every Execution Factory refusal into 502 "dependency unavailable". A
// refusal is the caller's answer and keeps its status and downstream code, whoever the read was
// made as; only a 5xx is a dependency failure (#1548).
// callerContext is a public request: the caller's bearer token and identity are both in the
// context, which is exactly what a read made as the proxy must not carry.
func callerContext() context.Context {
	ctx := common.SetAccountAuthContextToCtx(context.Background(), &interfaces.AccountAuthContext{
		AccountID: "user-1", AccountType: interfaces.AccessorTypeUser,
	})
	return common.SetPublicAPIToCtx(common.SetRawTokenToCtx(ctx, "caller-token"), true)
}

func assertReadAsProxy(t *testing.T, request *http.Request, wantPath string) {
	t.Helper()
	if request == nil {
		t.Fatal("no request reached Execution Factory")
	}
	if request.Method != http.MethodGet || request.URL.Path != wantPath {
		t.Fatalf("request = %s %s, want GET %s", request.Method, request.URL.Path, wantPath)
	}
	if got := request.Header.Get(string(interfaces.HeaderXAccountID)); got != "proxy-1" {
		t.Errorf("x-account-id = %q, want the proxy account", got)
	}
	if got := request.Header.Get(string(interfaces.HeaderXAccountType)); got != "app" {
		t.Errorf("x-account-type = %q, want app", got)
	}
	// The caller's credential never rides along with the proxy, and the read is an ordinary
	// caller-scoped read: no managed-execution context is claimed.
	for _, header := range []string{"Authorization", headerBKNCallerID, headerBKNChildType, headerBKNTargetID,
		headerBKNOperation, headerBKNProxyVersion} {
		if got := request.Header.Get(header); got != "" {
			t.Errorf("header %s = %q, want absent", header, got)
		}
	}
}

// Execution Factory answers the full tool record. Everything but the name, description and API
// schemas is dropped before it leaves the adapter: source code, service address, path, global
// parameters and the auth scheme of the spec.
func TestToolDetailAsReadsAsTheAccountAndReturnsOnlyTheDefinition(t *testing.T) {
	client, server := newExecutionFactoryServer(t, http.StatusOK, `{
		"tool_id":"tool-1","name":"send_sms","description":"Send an SMS","status":"enabled",
		"metadata_type":"function","use_rule":"internal rule","global_parameters":{"secret":"g"},
		"create_user":"author-1","extend_info":{"k":"v"},
		"metadata":{"server_url":"http://function-runtime.internal","path":"/run/src-1","method":"POST",
			"function_content":{"code":"def handler(event): return TOP_SECRET_SOURCE"},
			"api_spec":{"parameters":[{"name":"phone","in":"query","required":true}],
				"request_body":{"content":{}},"responses":[{"status_code":"200"}],
				"components":{"schemas":{"Order":{"type":"object"}}},
				"security":[{"internal_key":[]}],"callbacks":{"cb":{}}}}}`)

	resp, err := client.GetToolDetailAs(callerContext(), proxyAccount,
		&interfaces.GetToolDetailRequest{BoxID: "box-1", ToolID: "tool-1"})
	if err != nil {
		t.Fatal(err)
	}
	assertReadAsProxy(t, server.last(), "/api/agent-operator-integration/internal-v1/caller/tool-box/box-1/tool/tool-1")

	if resp.ToolID != "tool-1" || resp.Name != "send_sms" || resp.Description != "Send an SMS" {
		t.Fatalf("identity = %+v", resp)
	}
	params, _ := resp.Metadata.APISpec["parameters"].([]any)
	if len(params) != 1 || resp.Metadata.APISpec["request_body"] == nil ||
		resp.Metadata.APISpec["responses"] == nil || resp.Metadata.APISpec["components"] == nil {
		t.Fatalf("api_spec = %v", resp.Metadata.APISpec)
	}
	encoded, _ := json.Marshal(resp)
	for _, leaked := range []string{"TOP_SECRET_SOURCE", "function-runtime.internal", "/run/src-1", "internal_key",
		"internal rule", "author-1", `"secret"`, `"cb"`, "enabled"} {
		if strings.Contains(string(encoded), leaked) {
			t.Errorf("definition carries %q: %s", leaked, encoded)
		}
	}
}

// An incomplete account is refused before any request: the read never falls back to the context's
// account, which here is the caller the direct read just failed for.
// The execute helpers stay capability-only: the action-type binding Context Loader resolves to read
// a definition cannot run a tool through it.
