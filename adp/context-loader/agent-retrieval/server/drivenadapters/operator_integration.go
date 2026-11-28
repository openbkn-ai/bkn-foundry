// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/rest"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/utils"
)

type operatorIntegrationClient struct {
	logger     interfaces.Logger
	baseURL    string
	httpClient interfaces.HTTPClient
}

var (
	operatorIntegrationOnce sync.Once
	operatorIntegration     interfaces.DrivenOperatorIntegration
)

const (
	// Caller-facing resource reads and calls use Execution Factory's public
	// authorization face when an original bearer token is available. Internal
	// callers use the caller-scoped private face, where trusted account headers
	// drive the same authorization checks.
	getToolDetailURI          = "/v1/tool-box/%s/tool/%s"
	getToolDetailInternalURI  = "/internal-v1/caller/tool-box/%s/tool/%s"
	getMCPToolListURI         = "/v1/mcp/proxy/%s/tools"
	getMCPToolListInternalURI = "/internal-v1/caller/mcp/proxy/%s/tools"
	callMCPToolURI            = "/v1/mcp/proxy/%s/tool/call"
	callMCPToolInternalURI    = "/internal-v1/caller/mcp/proxy/%s/tool/call"
	callMCPToolManagedURI     = "/internal-v1/mcp/proxy/%s/tool/call"
)

const (
	headerBKNCallerID     = "x-bkn-caller-id"
	headerBKNCallerType   = "x-bkn-caller-type"
	headerBKNKnowledgeID  = "x-bkn-kn-id"
	headerBKNChildType    = "x-bkn-child-type"
	headerBKNChildID      = "x-bkn-child-id"
	headerBKNProxyVersion = "x-bkn-proxy-version"
	headerBKNTargetType   = "x-bkn-target-type"
	headerBKNTargetID     = "x-bkn-target-id"
	headerBKNOperation    = "x-bkn-operation"
)

// NewOperatorIntegrationClient creates an OperatorIntegration client.
func NewOperatorIntegrationClient() interfaces.DrivenOperatorIntegration {
	operatorIntegrationOnce.Do(func() {
		configLoader := config.NewConfigLoader()
		operatorIntegration = &operatorIntegrationClient{
			logger:     configLoader.GetLogger(),
			baseURL:    configLoader.OperatorIntegration.BuildURL("/api/agent-operator-integration"),
			httpClient: rest.NewHTTPClient(),
		}
	})
	return operatorIntegration
}

// GetToolDetail retrieves tool details.
func (o *operatorIntegrationClient) GetToolDetail(ctx context.Context, req *interfaces.GetToolDetailRequest) (resp *interfaces.GetToolDetailResponse, err error) {
	uri := fmt.Sprintf(capabilityURI(ctx, getToolDetailURI, getToolDetailInternalURI), req.BoxID, req.ToolID)
	url := fmt.Sprintf("%s%s", o.baseURL, uri)

	// Request logging is intentionally performed before the downstream call.
	o.logger.WithContext(ctx).Debugf("[OperatorIntegration#GetToolDetail] URL: %s", url)

	header, err := o.capabilityAuthorizationHeader(ctx, "operator.tool.get")
	if err != nil {
		return nil, err
	}
	return o.readToolDetail(ctx, "GetToolDetail", url, header)
}

// readToolDetail reads one tool from Execution Factory under the given headers.
func (o *operatorIntegrationClient) readToolDetail(ctx context.Context, operation, url string,
	header map[string]string) (*interfaces.GetToolDetailResponse, error) {
	code, respBody, err := o.httpClient.Get(ctx, url, nil, header)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("[OperatorIntegration#%s] Request failed, err: %v", operation, err)
		return nil, classifyToolReadError(ctx, code, err, "ToolDetailRequestFailed")
	}

	resp := &interfaces.GetToolDetailResponse{}
	resultByt := utils.ObjectToByte(respBody)
	err = jsoncodec.Unmarshal(resultByt, resp)
	if err != nil {
		o.logger.WithContext(ctx).Errorf("[OperatorIntegration#%s] Unmarshal failed, body: %s, err: %v",
			operation, string(resultByt), err)
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.ToolDetailResponseInvalid", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, infraErr.DefaultHTTPError(ctx, http.StatusInternalServerError, localizedText)
	}

	// Response logging is intentionally performed after a successful decode.
	o.logger.WithContext(ctx).Debugf("[OperatorIntegration#%s] Tool: %s, Name: %s", operation, resp.ToolID, resp.Name)

	return resp, nil
}

// mcpServerDetailURI reads one MCP Server, including its publication state.
const mcpServerDetailURI = "/internal-v1/mcp/%s"

// toolBoxDetailURI reads one tool box, including its publication state.
const toolBoxDetailURI = "/internal-v1/tool-box/%s"

// toolBoxToolsURI lists the tools of one box; status=enabled narrows to the callable ones.
const toolBoxToolsURI = "/internal-v1/tool-box/%s/tools/list"

// An MCP Server's tools are callable in two states: published, and editing — a published server
// with a draft beside it, still served from its release. The tool box's lifecycle reuses the first.
const (
	mcpServerStatusPublished = "published"
	mcpServerStatusEditing   = "editing"
)
