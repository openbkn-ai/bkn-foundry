// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package agent_operator

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

var (
	aoAccessOnce sync.Once
	aoAccess     interfaces.AgentOperatorAccess
)

type agentOperatorAccess struct {
	appSetting *common.AppSetting
	httpClient rest.HTTPClient
}

type integrationError struct {
	Code        string      `json:"code"`        // Error code
	Description string      `json:"description"` // Error description
	Detail      interface{} `json:"detail"`      // Error details
	Solution    interface{} `json:"solution"`    // Suggested resolution
	Link        interface{} `json:"link"`        // Error link
}

// platformErrorCodePattern matches the error codes of the execution factory and the shared
// platform errors, such as AgentOperatorIntegration.BadRequest.DebugParamsInvalid.
var platformErrorCodePattern = regexp.MustCompile(`^(AgentOperatorIntegration|Public)(\.[A-Za-z0-9_]+){1,4}$`)

// withPlatformErrorCode names the platform error code of a failed call's body in err, so a
// task shows why a tool was refused. The code is the only part of the body taken: the rest,
// and a code that is not the platform's, may be a tool's own values.
func withPlatformErrorCode(err error, body any) error {
	fields, ok := body.(map[string]any)
	if !ok {
		return err
	}
	for _, key := range []string{"error_code", "code"} {
		if code, ok := fields[key].(string); ok && len(code) <= 128 && platformErrorCodePattern.MatchString(code) {
			return fmt.Errorf("%w (%s)", err, code)
		}
	}
	return err
}

// callFailure is a failed tool or MCP call. It keeps the short text callers already show, and
// under it the failure it came from and whether the dependency could not answer for now
// (interfaces.ErrDependencyUnavailable), for callers that ask with errors.Is or errors.As.
type callFailure struct {
	text        string
	cause       error
	unavailable bool
}

func (e *callFailure) Error() string { return e.text }

func (e *callFailure) Unwrap() []error {
	var errs []error
	if e.cause != nil {
		errs = append(errs, e.cause)
	}
	if e.unavailable {
		errs = append(errs, interfaces.ErrDependencyUnavailable)
	}
	return errs
}

// unavailableStatus reports whether a status says the callee could not answer for now.
func unavailableStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

type executionResult struct {
	StatusCode int            `json:"status_code"`
	Headers    map[string]any `json:"headers"`
	Body       any            `json:"body"`
	Error      string         `json:"error"`
	DurationMs int            `json:"duration_ms"`
}

func NewAgentOperatorAccess(appSetting *common.AppSetting) interfaces.AgentOperatorAccess {
	aoAccessOnce.Do(func() {
		aoAccess = &agentOperatorAccess{
			appSetting: appSetting,
			httpClient: newHTTPClient(appSetting),
		}
	})

	return aoAccess
}

func (aoa *agentOperatorAccess) proxyHeaders(ctx context.Context,
	targetType string, targetID string) (map[string]string, error) {
	proxy, ok := interfaces.TrustedProxyContextFromContext(ctx)
	if !ok || proxy.Proxy.ID == "" || proxy.Proxy.Type != interfaces.ProxyAccountTypeApp ||
		proxy.Caller.ID == "" || proxy.Caller.Type == "" || proxy.ProxyVersion <= 0 {
		return nil, fmt.Errorf("trusted proxy context is missing or incomplete")
	}
	binding := proxy.Binding
	if binding.TargetType != targetType || binding.TargetID != targetID ||
		binding.Operation != interfaces.PermissionOperationExecute || binding.KNID == "" || binding.ChildID == "" ||
		(binding.ChildType != interfaces.PermissionResourceTypeActionType &&
			binding.ChildType != interfaces.PermissionResourceTypeLogicProperty) {
		return nil, fmt.Errorf("action target does not match the trusted published binding")
	}

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME:              interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:         proxy.Caller.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE:       proxy.Caller.Type,
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_ID:   proxy.Proxy.ID,
		interfaces.HTTP_HEADER_PROXY_ACCOUNT_TYPE: proxy.Proxy.Type,
		interfaces.HTTPHeaderBKNKnowledgeID:       binding.KNID,
		interfaces.HTTPHeaderBKNChildType:         binding.ChildType,
		interfaces.HTTPHeaderBKNChildID:           binding.ChildID,
		interfaces.HTTPHeaderBKNProxyVersion:      strconv.FormatInt(proxy.ProxyVersion, 10),
		interfaces.HTTPHeaderBKNTargetType:        binding.TargetType,
		interfaces.HTTPHeaderBKNTargetID:          binding.TargetID,
		interfaces.HTTPHeaderBKNOperation:         binding.Operation,
	}
	if proxy.ExecutionID != "" {
		headers[interfaces.HTTPHeaderBKNExecutionID] = proxy.ExecutionID
	}
	headers = common.MergeTraceHeadersForChildOperation(ctx, headers, "action.proxy.execute", 1)
	addCallerRuntimeCredential(ctx, headers, binding.TargetType)
	return headers, nil
}

// addCallerRuntimeCredential hands Execution Factory the caller's own
// credential beside the proxy identity, for the two targets that act as the
// caller: a Function (it reads BKN as the caller who invoked it) and an OpenAPI
// toolbox, whose tools Execution Factory forwards the credential to only when
// they resolve to a registered business relay (#2972). Execution Factory
// authorizes the execution as the proxy account and keeps the credential off
// every other third-party Tool. An MCP route never receives it at all.
//
// The Conversation travels only beside an Interaction, so the target's reads
// join the Interaction that asked for them. Their parent is the operation the
// caller already registered with the trace core (Context Loader's tool call):
// ontology-query's own child operation ids are never registered, and a read
// declaring one as its parent is rejected as parent_operation_not_found.
func addCallerRuntimeCredential(ctx context.Context, headers map[string]string, targetType string) {
	if targetType != interfaces.ProxyTargetTypeFunction && targetType != interfaces.ProxyTargetTypeToolBox {
		return
	}
	credential, ok := interfaces.CallerRuntimeCredentialFromContext(ctx)
	if !ok {
		return
	}
	headers["Authorization"] = credential.Authorization
	if credential.ConversationID != "" && headers[common.HeaderBKNInteractionID] != "" {
		headers[common.HeaderBKNConversationID] = credential.ConversationID
		headers[common.HeaderBKNParentOperationID] = credential.ParentOperationID
	}
}

func directCallerHeaders(ctx context.Context, operation string) map[string]string {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	return common.MergeTraceHeadersForChildOperation(ctx, map[string]string{
		interfaces.CONTENT_TYPE_NAME:        interfaces.CONTENT_TYPE_JSON,
		interfaces.HTTP_HEADER_ACCOUNT_ID:   account.ID,
		interfaces.HTTP_HEADER_ACCOUNT_TYPE: account.Type,
	}, operation, 1)
}

func (aoa *agentOperatorAccess) GetBoxMetadataType(ctx context.Context, boxID, toolID string) (string, error) {
	boxURL := fmt.Sprintf("%s/%s", aoa.appSetting.ToolBoxUrl, boxID)
	status, data, err := aoa.httpClient.GetNoUnmarshal(ctx, boxURL, nil, nil)
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("load toolbox kind failed: status %d: %w", status, err)
	}
	var box struct {
		MetadataType string `json:"metadata_type"`
		Tools        []struct {
			ToolID string `json:"tool_id"`
		} `json:"tools"`
	}
	if err := jsoncodec.Unmarshal(data, &box); err != nil {
		return "", err
	}
	found := false
	for _, tool := range box.Tools {
		if tool.ToolID == toolID {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("tool %s is not in toolbox %s", toolID, boxID)
	}
	switch box.MetadataType {
	case "openapi":
		return interfaces.ProxyTargetTypeToolBox, nil
	case "function":
		return interfaces.ProxyTargetTypeFunction, nil
	default:
		return "", fmt.Errorf("unsupported toolbox kind")
	}
}

// ExecuteTool executes a tool via tool-box API
// API: POST /tool-box/{box_id}/proxy/{tool_id}
func (aoa *agentOperatorAccess) ExecuteTool(ctx context.Context, boxID string,
	toolID string, execRequest interfaces.ToolExecutionRequest) (any, error) {
	return aoa.executeTool(ctx, boxID, toolID, execRequest,
		directCallerHeaders(ctx, "tool.execute"))
}

func (aoa *agentOperatorAccess) ExecuteToolAsProxy(ctx context.Context, boxID string,
	toolID string, execRequest interfaces.ToolExecutionRequest) (any, error) {
	proxy, ok := interfaces.TrustedProxyContextFromContext(ctx)
	if !ok || (proxy.Binding.TargetType != interfaces.ProxyTargetTypeToolBox && proxy.Binding.TargetType != interfaces.ProxyTargetTypeFunction) {
		return nil, fmt.Errorf("trusted toolbox proxy target is invalid")
	}
	headers, err := aoa.proxyHeaders(ctx, proxy.Binding.TargetType, boxID)
	if err != nil {
		return nil, err
	}
	return aoa.executeTool(ctx, boxID, toolID, execRequest, headers)
}

func (aoa *agentOperatorAccess) executeTool(ctx context.Context, boxID string,
	toolID string, execRequest interfaces.ToolExecutionRequest, headers map[string]string) (any, error) {

	var (
		respCode int
		result   []byte
		err      error
	)

	// http://{host}:{port}/api/agent-operator-integration/internal-v1/tool-box/{box_id}/proxy/{tool_id}
	url := fmt.Sprintf("%s/%s/proxy/%s", aoa.appSetting.ToolBoxUrl, boxID, toolID)

	start := time.Now().UnixMilli()
	respCode, result, err = aoa.httpClient.PostNoUnmarshal(ctx, url, headers, execRequest)
	logger.Debugf("tool execution [%s/%s] finished with status [%d] in %dms",
		boxID, toolID, respCode, time.Now().UnixMilli()-start)

	toolResult := executionResult{}

	if err != nil {
		logger.Errorf("Tool execution request failed for [%s/%s]", boxID, toolID)
		// Nothing answered: the call never reached the tool.
		return toolResult, &callFailure{text: "tool execution request failed", cause: err, unavailable: true}
	}

	if respCode != http.StatusOK {
		var opError integrationError
		if err = jsoncodec.Unmarshal(result, &opError); err != nil {
			logger.Errorf("unmarshal ToolError failed: %v", err)
			return toolResult, err
		}
		httpErr := &httperrors.HTTPError{HTTPCode: respCode,
			BaseError: httperrors.BaseError{
				ErrorCode:    opError.Code,
				Description:  opError.Description,
				ErrorDetails: opError.Detail,
			}}
		logger.Errorf("Tool execution [%s/%s] failed with status [%d] and code [%s]",
			boxID, toolID, httpErr.HTTPCode, httpErr.ErrorCode)
		var body any
		_ = jsoncodec.Unmarshal(result, &body)
		return toolResult, withPlatformErrorCode(&callFailure{
			text:        fmt.Sprintf("proxy tool execution returned status %d", httpErr.HTTPCode),
			unavailable: unavailableStatus(httpErr.HTTPCode),
		}, body)
	}

	if result == nil {
		return toolResult, fmt.Errorf("proxy tool execution returned an empty response")
	}

	if err := jsoncodec.Unmarshal(result, &toolResult); err != nil {
		logger.Errorf("Unmarshal tool execution result failed, %s", err)
		return toolResult, err
	}

	// status_code is considered successful only when it is between 100 and 300.
	if http.StatusContinue <= toolResult.StatusCode &&
		toolResult.StatusCode < http.StatusMultipleChoices {
		return toolResult.Body, nil
	} else {
		return nil, withPlatformErrorCode(&callFailure{
			text:        fmt.Sprintf("execute tool failed with status %d", toolResult.StatusCode),
			unavailable: unavailableStatus(toolResult.StatusCode),
		}, toolResult.Body)
	}
}

// ExecuteMCP executes an MCP-based action through agent-operator-integration
// API: POST /mcp/proxy/{mcp_id}/tool/call
func (aoa *agentOperatorAccess) ExecuteMCP(ctx context.Context, mcpID string,
	toolName string, execRequest interfaces.MCPExecutionRequest) (any, error) {
	return aoa.executeMCP(ctx, mcpID, toolName, execRequest,
		directCallerHeaders(ctx, "mcp.execute"))
}

func (aoa *agentOperatorAccess) ExecuteMCPAsProxy(ctx context.Context, mcpID string,
	toolName string, execRequest interfaces.MCPExecutionRequest) (any, error) {
	headers, err := aoa.proxyHeaders(ctx, interfaces.ProxyTargetTypeMCP, mcpID)
	if err != nil {
		return nil, err
	}
	return aoa.executeMCP(ctx, mcpID, toolName, execRequest, headers)
}

func (aoa *agentOperatorAccess) executeMCP(ctx context.Context, mcpID string,
	toolName string, execRequest interfaces.MCPExecutionRequest, headers map[string]string) (any, error) {

	var (
		respCode int
		result   []byte
		err      error
	)

	// http://{host}:{port}/api/agent-operator-integration/internal-v1/mcp/proxy/{mcp_id}/tool/call
	url := fmt.Sprintf("%s/proxy/%s/tool/call", aoa.appSetting.MCPUrl, mcpID)

	start := time.Now().UnixMilli()
	respCode, result, err = aoa.httpClient.PostNoUnmarshal(ctx, url, headers, execRequest)
	logger.Debugf("MCP execution [%s/%s] finished with status [%d] in %dms",
		mcpID, toolName, respCode, time.Now().UnixMilli()-start)

	mcpResult := mcpCallToolResult{}

	if err != nil {
		logger.Errorf("MCP execution request failed for [%s/%s]", mcpID, toolName)
		return mcpResult, &callFailure{text: "MCP execution request failed", cause: err, unavailable: true}
	}

	if respCode != http.StatusOK {
		var opError integrationError
		if err = jsoncodec.Unmarshal(result, &opError); err != nil {
			logger.Errorf("unmarshal integration error failed: %v\n", err)
			return mcpResult, err
		}
		httpErr := &httperrors.HTTPError{HTTPCode: respCode,
			BaseError: httperrors.BaseError{
				ErrorCode:    opError.Code,
				Description:  opError.Description,
				ErrorDetails: opError.Detail,
			}}
		logger.Errorf("MCP execution [%s/%s] failed with status [%d] and code [%s]",
			mcpID, toolName, httpErr.HTTPCode, httpErr.ErrorCode)
		return mcpResult, &callFailure{
			text:        fmt.Sprintf("proxy MCP execution returned status %d", httpErr.HTTPCode),
			unavailable: unavailableStatus(httpErr.HTTPCode),
		}
	}

	if result == nil {
		return mcpResult, fmt.Errorf("proxy MCP execution returned an empty response")
	}

	if err := jsoncodec.Unmarshal(result, &mcpResult); err != nil {
		logger.Errorf("Unmarshal MCP execution result failed, %s", err)
		return mcpResult, err
	}

	// The MCP protocol uses is_error to express tool-level failures; there is no HTTP status_code.
	if mcpResult.IsError {
		return nil, fmt.Errorf("execute MCP failed")
	}

	return mcpResult.normalize(), nil
}

// mcpCallToolResult matches the response structure of the execution-factory MCP proxy (POST /mcp/proxy/{mcp_id}/tool/call):
// {"content":[{"type":"text","text":"..."}],"is_error":false}
// It differs from the tool-box proxy executionResult{status_code, body} and must not be mixed with it.
type mcpCallToolResult struct {
	StructuredContent map[string]any   `json:"structuredContent,omitempty"`
	Content           []map[string]any `json:"content"`
	IsError           bool             `json:"is_error"`
}

// normalize compacts MCP content blocks into a result that is easier for downstream consumers to handle.
//
// The result is always a JSON object: execution records are stored in the OpenSearch results.result field, which is mapped as object.
// Tool executions return an HTTP body object; returning a bare scalar triggers mapper_parsing_exception and causes
// the whole execution record to fail to write. Likewise, the same field name must keep the same type across executions, so keys are split by content shape:
// - Structured content: return its canonical object directly, matching a JSON text mirror.
// - All text blocks whose concatenated content is a JSON object: return that object directly.
// - All text blocks whose concatenated content is a JSON array: {"items": [...]}
// - Other all-text blocks, including plain text or JSON scalars: {"text": "..."}
// - Blocks containing non-text content, such as images or resources: {"content": [...]}
func (r mcpCallToolResult) normalize() map[string]any {
	if r.StructuredContent != nil {
		return r.StructuredContent
	}
	texts := make([]string, 0, len(r.Content))
	for _, item := range r.Content {
		text, ok := item["text"].(string)
		if !ok || item["type"] != "text" {
			return map[string]any{"content": r.Content}
		}
		texts = append(texts, text)
	}

	if len(texts) == 0 {
		return map[string]any{"content": r.Content}
	}

	joined := strings.Join(texts, "\n")
	var parsed any
	if err := jsoncodec.Unmarshal([]byte(joined), &parsed); err == nil {
		switch v := parsed.(type) {
		case map[string]any:
			return v
		case []any:
			return map[string]any{"items": v}
		}
	}

	return map[string]any{"text": joined}
}
