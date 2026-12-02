// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"errors"
)

const (
	PARAMETER_HEADER = "header"
	PARAMETER_BODY   = "body"
	PARAMETER_QUERY  = "query"
	PARAMETER_PATH   = "path"
)

// ToolExecutionRequest represents the request to execute a tool via tool-box API
type ToolExecutionRequest struct {
	Header  map[string]any `json:"header,omitempty"`
	Body    map[string]any `json:"body,omitempty"`
	Query   map[string]any `json:"query,omitempty"`
	Path    map[string]any `json:"path,omitempty"`
	Timeout int64          `json:"timeout,omitempty"` // Timeout in seconds.
}

// ErrDependencyUnavailable is under a failed tool or MCP call that says nothing about the call
// itself: the execution factory or the tool could not be reached, timed out, or answered 502, 503
// or 504. The same call may succeed a moment later.
var ErrDependencyUnavailable = errors.New("dependency unavailable for now")

//go:generate mockgen -source ../interfaces/agent_operator_access.go -destination ../interfaces/mock/mock_agent_operator_access.go
type AgentOperatorAccess interface {
	// GetBoxMetadataType resolves a tool's owning box kind from execution factory data.
	GetBoxMetadataType(ctx context.Context, boxID, toolID string) (string, error)
	// ExecuteTool executes a non-Action tool call as the direct caller.
	// API: POST /tool-box/{box_id}/proxy/{tool_id}
	ExecuteTool(ctx context.Context, boxID string, toolID string, execRequest ToolExecutionRequest) (any, error)
	// ExecuteMCP executes a non-Action MCP call as the direct caller.
	// API: POST /mcp/proxy/{mcp_id}/tool/call
	ExecuteMCP(ctx context.Context, mcpID string, toolName string, execRequest MCPExecutionRequest) (any, error)
	// ExecuteToolAsProxy executes a tool call with the trusted KN proxy context.
	ExecuteToolAsProxy(ctx context.Context, boxID string, toolID string, execRequest ToolExecutionRequest) (any, error)
	// ExecuteMCPAsProxy executes an Action MCP call with the trusted KN proxy context.
	ExecuteMCPAsProxy(ctx context.Context, mcpID string, toolName string, execRequest MCPExecutionRequest) (any, error)
}
