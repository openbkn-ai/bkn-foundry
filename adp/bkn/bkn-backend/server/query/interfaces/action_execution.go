// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "fmt"

// Action execution status constants
const (
	ExecutionStatusPending   = "pending"
	ExecutionStatusRunning   = "running"
	ExecutionStatusCompleted = "completed"
	ExecutionStatusFailed    = "failed"
	ExecutionStatusCancelled = "cancelled"
)

// Object execution status constants
const (
	ObjectStatusPending   = "pending"
	ObjectStatusSuccess   = "success"
	ObjectStatusFailed    = "failed"
	ObjectStatusCancelled = "cancelled"
)

// Trigger type constants
const (
	TriggerTypeManual    = "manual"
	TriggerTypeScheduled = "scheduled"
	// TriggerTypeAgent marks an execution an Agent started through the Context Loader.
	TriggerTypeAgent = "agent"
	// TriggerTypeEvent marks an execution the platform started to handle an event: the handling
	// action of the event's class, run on the event's object. Only the internal route takes it.
	TriggerTypeEvent = "event"
)

// Execution mode constants.
//
// ExecutionModeOnce means the action parameters do not depend on any instance property,
// so all matched instances share one identical parameter set and the tool is invoked once.
// ExecutionModePerInstance means at least one parameter reads an instance property, so the
// tool is invoked once per matched instance with that instance's own parameters.
const (
	ExecutionModeOnce        = "once"
	ExecutionModePerInstance = "per_instance"
)

// Action source type constants
const (
	ActionSourceTypeTool = "tool"
	ActionSourceTypeMCP  = "mcp"
	// ActionSourceTypeAssignment is a property assignment: the platform writes the object itself.
	ActionSourceTypeAssignment = "assignment"
	// ActionSourceTypeCypher is a Cypher statement: the platform writes the objects it changes.
	ActionSourceTypeCypher = "cypher"
	// ActionSourceTypeToolEdits is a tool with apply_edits: a function that returns the changes,
	// which the platform writes. Stored definitions say tool; the query side reads this type
	// instead, so that an executor that does not know it refuses to run the action. Running it
	// as a tool would report success with nothing written.
	ActionSourceTypeToolEdits = "tool_edits"
)

// ActionInputBinding is the value an event class gives an input of its handling action: a
// constant (value_from const), or the property of the object the action runs on that value names
// (value_from property).
type ActionInputBinding struct {
	ValueFrom string `json:"value_from"`
	Value     any    `json:"value"`
}

// ActionExecutionRequest represents the request to execute an action
type ActionExecutionRequest struct {
	RelationTarget     *ActionRelationTarget `json:"relation_target,omitempty"`
	ObjectInput        map[string]any        `json:"object_input,omitempty"`
	KNID               string                `json:"-"`
	Branch             string                `json:"-"`
	ActionTypeID       string                `json:"-"`
	TriggerType        string                `json:"trigger_type,omitempty"` // "manual", "scheduled" or "agent", defaults to "manual"
	InstanceIdentities []map[string]any      `json:"_instance_identities"`
	DynamicParams      map[string]any        `json:"dynamic_params,omitempty"`
	// InputBindings gives inputs of the action the values an event class binds them to: a
	// constant, or a property of the object the action runs on. Only the platform's handling of
	// an event (trigger_type event) sends them.
	InputBindings        map[string]ActionInputBinding `json:"input_bindings,omitempty"`
	GovernanceRequestID  string                        `json:"governance_request_id,omitempty"`
	GovernancePermitID   string                        `json:"governance_permit_id,omitempty"`
	GovernancePlanDigest string                        `json:"governance_plan_digest,omitempty"`
	// BKNContext is the caller's optional correlation label: the Conversation and Interaction
	// (BKN Trace) the execution belongs to. It is never used for authorization.
	BKNContext *ActionBKNContext `json:"bkn_context,omitempty"`

	// ConversationID and InteractionID are the resolved correlation ids (body bkn_context, else
	// the bkn-conversation-id / bkn-interaction-id headers), set by the handler. Empty for
	// scheduled executions.
	ConversationID string `json:"-"`
	InteractionID  string `json:"-"`

	Instances []ObjectSystemInfo `json:"-"`
	ObjDatas  []map[string]any   `json:"-"`
	// InstanceIdentityHash is a stable fingerprint of resolved Instances + dynamic_params
	// (set by scheduler before duplicate check).
	InstanceIdentityHash string `json:"-"`
	// AlternateInstanceIdentityHash matches the other stored encoding of parameters without inputs.
	AlternateInstanceIdentityHash string `json:"-"`
	// Internal is set by the handler of the internal execute route. A record-event action is
	// accepted only there, from its schedule.
	Internal bool `json:"-"`
}

// ActionBKNContext is the same {conversation_id, interaction_id} shape the Context Loader
// surface uses. Both ids are caller-owned labels, not credentials.
type ActionBKNContext struct {
	ConversationID string `json:"conversation_id,omitempty"`
	InteractionID  string `json:"interaction_id,omitempty"`
}

// ActionExecutionResponse represents the immediate response after submitting execution
type ActionExecutionResponse struct {
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	CreatedAt   int64  `json:"created_at"`
}

// ActionExecution represents a single execution request (may contain multiple objects)
type ActionExecution struct {
	ID                      string                  `json:"id"` // execution_id
	KNID                    string                  `json:"kn_id"`
	ActionTypeID            string                  `json:"action_type_id"`
	ActionTypeName          string                  `json:"action_type_name"`
	ActionSourceType        string                  `json:"action_source_type"` // "tool" | "mcp" | "assignment" | "cypher" | "tool_edits"
	ActionSource            ActionSource            `json:"action_source"`
	ObjectTypeID            string                  `json:"object_type_id"`
	TriggerType             string                  `json:"trigger_type"`             // "manual" | "scheduled" | "agent"
	Status                  string                  `json:"status"`                   // "pending" | "running" | "completed" | "failed"
	ExecutionMode           string                  `json:"execution_mode,omitempty"` // "once" | "per_instance", resolved from the action parameters
	TargetCount             int                     `json:"target_count,omitzero"`    // matched instances; equals TotalCount under per_instance
	TotalCount              int                     `json:"total_count"`              // tool invocations planned for this execution
	SuccessCount            int                     `json:"success_count"`
	FailedCount             int                     `json:"failed_count"`
	Results                 []ObjectExecutionResult `json:"results"`
	ResultsTotal            *int                    `json:"results_total,omitzero"`  // total count of results (for pagination)
	ResultsOffset           *int                    `json:"results_offset,omitzero"` // current offset of results
	ResultsLimit            *int                    `json:"results_limit,omitzero"`  // current limit of results
	DynamicParams           map[string]any          `json:"dynamic_params,omitempty"`
	GovernanceRequestID     string                  `json:"governance_request_id,omitempty"`
	GovernancePermitID      string                  `json:"governance_permit_id,omitempty"`
	GovernancePlanDigest    string                  `json:"governance_plan_digest,omitempty"`
	ExecutorID              string                  `json:"executor_id"`                         // user ID who triggered (deprecated, use Executor instead)
	Executor                AccountInfo             `json:"executor"`                            // user info who triggered the execution
	StartTime               int64                   `json:"start_time"`                          // execution start time (Unix milliseconds)
	EndTime                 int64                   `json:"end_time,omitzero"`                   // execution end time (Unix milliseconds)
	DurationMs              *int64                  `json:"duration_ms,omitzero"`                // execution duration in milliseconds
	ActionTypeSnapshot      map[string]any          `json:"action_type_snapshot,omitempty"`      // Action-type configuration snapshot captured at execution time, matching the manager response.
	PermissionSnapshot      []PermissionRequirement `json:"permission_snapshot,omitempty"`       // Caller permission facts rechecked before every external call.
	Proxy                   *AccountInfo            `json:"proxy_subject,omitempty"`             // Effective downstream principal resolved by the service.
	ProxyVersion            int64                   `json:"proxy_version,omitzero"`              // BKN mapping version captured at submission.
	ProxyModelVersion       string                  `json:"proxy_model_version,omitempty"`       // Published model version synchronized to the proxy.
	ProxyPermissionSnapshot []PermissionRequirement `json:"proxy_permission_snapshot,omitempty"` // Downstream facts enforced by the final proxy PEP.
	InstanceIdentityHash    string                  `json:"instance_identity_hash,omitempty"`    // fingerprint of instances + dynamic_params for duplicate detection
	ConversationID          string                  `json:"conversation_id,omitempty"`           // caller-declared Conversation the execution belongs to; correlation only
	InteractionID           string                  `json:"interaction_id,omitempty"`            // caller-declared Interaction (one Agent run); correlation only
}

// ObjectExecutionResult represents execution result for a single object.
// Under ExecutionModeOnce a single result stands for the whole execution, and the matched
// instances it covers are carried in Targets.
type ObjectExecutionResult struct {
	IndexSync *ActionIndexSync `json:"index_sync,omitempty"`
	ObjectSystemInfo
	Targets      []ObjectSystemInfo `json:"targets,omitempty"` // instances covered by this invocation (once mode only)
	Status       string             `json:"status"`            // "pending" | "success" | "failed"
	Parameters   map[string]any     `json:"parameters,omitempty"`
	Changes      []ObjectChange     `json:"changes,omitempty"` // objects the platform wrote, or was to write, itself
	Result       any                `json:"result,omitzero"`
	ErrorMessage string             `json:"error_message,omitempty"`
	StartTime    int64              `json:"start_time,omitzero"`
	EndTime      int64              `json:"end_time,omitzero"`
	DurationMs   *int64             `json:"duration_ms,omitzero"`
}

// ObjectChange is one object an execution creates, changes or deletes. It names the properties and
// never carries their values: a reader of the record may not be allowed to see them.
type ObjectChange struct {
	ObjectTypeID     string         `json:"object_type_id"`
	InstanceIdentity map[string]any `json:"_instance_identity"`
	Operation        string         `json:"operation"` // "add" | "modify" | "delete"
	Properties       []string       `json:"properties,omitempty"`
	Written          bool           `json:"written"`
}

// ExecutionProgress is the progress an execution has made so far. Results are stored
// separately, see ActionLogsService.AppendResults.
type ExecutionProgress struct {
	SuccessCount int
	FailedCount  int
}

// ExecutionOutcome is the terminal record of an execution.
type ExecutionOutcome struct {
	Status       string // completed | failed | cancelled; a cancelled execution stays cancelled
	SuccessCount int
	FailedCount  int
	EndTime      int64
	DurationMs   int64
	// TargetCount, when set, replaces the target count recorded at submission: a record-event
	// action learns its targets only when it selects them.
	TargetCount *int
}

// ActionLogQuery represents query parameters for execution logs (supports both GET query params and JSON body)
type ActionLogQuery struct {
	GovernanceRequestID  string   `json:"governance_request_id,omitempty" form:"governance_request_id" binding:"max=128"`
	KNID                 string   `json:"-" form:"-"`
	ActionTypeID         string   `json:"action_type_id,omitempty" form:"action_type_id"`
	Status               string   `json:"status,omitempty" form:"status"`
	Statuses             []string `json:"statuses,omitempty"` // when set, OR-match any status (takes precedence over Status)
	TriggerType          string   `json:"trigger_type,omitempty" form:"trigger_type"`
	InstanceIdentityHash string   `json:"instance_identity_hash,omitempty"`                 // exact match on duplicate fingerprint
	ConversationID       string   `json:"conversation_id,omitempty" form:"conversation_id"` // exact match
	InteractionID        string   `json:"interaction_id,omitempty" form:"interaction_id"`   // exact match
	Keyword              string   `json:"keyword,omitempty" form:"keyword"`                 // case-insensitive literal substring of the execution id
	StartTimeRange       []int64  `json:"start_time_range,omitempty"`                       // [start, end] for JSON body
	StartTimeFrom        int64    `json:"-" form:"start_time_from"`                         // for GET query params
	StartTimeTo          int64    `json:"-" form:"start_time_to"`                           // for GET query params
	Offset               int      `json:"offset,omitempty" form:"offset"`
	Limit                int      `json:"limit,omitempty" form:"limit"`
	NeedTotal            bool     `json:"need_total,omitempty" form:"need_total"`
	SearchAfter          []any    `json:"search_after,omitempty"`
	SearchAfterStr       string   `json:"-" form:"search_after"` // comma-separated string for GET query params

	// ObjectTypeID keeps the executions of actions bound to this object type.
	ObjectTypeID string `json:"object_type_id,omitempty" form:"object_type_id"`
	// TargetKey keeps the executions one of whose targets has this identity key (see
	// TargetIdentityKey). It needs ObjectTypeID.
	TargetKey string `json:"target_key,omitempty" form:"target_key"`
	// AlternateInstanceIdentityHash optionally matches a second fingerprint for internal duplicate detection.
	AlternateInstanceIdentityHash string `json:"-" form:"-"`
}

// ActionLogDetailQuery represents query parameters for single execution log detail
type ActionLogDetailQuery struct {
	KNID          string `form:"-"`
	LogID         string `form:"-"`
	ResultsLimit  int    `form:"results_limit"`  // pagination limit for results, default 100, max 1000
	ResultsOffset int    `form:"results_offset"` // pagination offset for results, default 0
	ResultsStatus string `form:"results_status"` // filter results by status: "success" | "failed"
}

// MaxActionResultsWindow bounds offset+limit when paging an execution's results; it matches
// OpenSearch's default index.max_result_window.
const MaxActionResultsWindow = 10000

// ErrActionResultsWindowExceeded rejects a results page that ends beyond MaxActionResultsWindow.
var ErrActionResultsWindowExceeded = fmt.Errorf("results offset + limit must not exceed %d", MaxActionResultsWindow)

// ActionResultsQuery selects one page of an execution's results.
type ActionResultsQuery struct {
	KNID   string `form:"-"`
	LogID  string `form:"-"`
	Offset int    `form:"offset"`
	Limit  int    `form:"limit"`
	Status string `form:"status"` // "success" | "failed" | "cancelled"; empty means all
}

// ActionExecutionResultList is one page of an execution's results.
type ActionExecutionResultList struct {
	Entries    []ObjectExecutionResult `json:"entries"`
	TotalCount int                     `json:"total_count"`
}

// ActionExecutionList represents a list of action executions with pagination
type ActionExecutionList struct {
	Entries     []ActionExecution `json:"entries"`
	TotalCount  *int              `json:"total_count,omitzero"`
	SearchAfter []any             `json:"search_after,omitempty"`
}

// MCPExecutionRequest represents the request to execute an MCP action
type MCPExecutionRequest struct {
	McpID      string         `json:"mcp_id"`
	ToolName   string         `json:"tool_name"`
	Parameters map[string]any `json:"parameters"`
	Timeout    int64          `json:"timeout"` // timeout in seconds
}

// CancelExecutionRequest represents the request to cancel an execution
type CancelExecutionRequest struct {
	Reason string `json:"reason,omitempty"`
}

// CancelExecutionResponse represents the response after cancelling an execution
type CancelExecutionResponse struct {
	ExecutionID    string `json:"execution_id"`
	Status         string `json:"status"`
	Message        string `json:"message"`
	CancelledCount int    `json:"cancelled_count"` // number of objects that were pending and now cancelled
	CompletedCount int    `json:"completed_count"` // number of objects that were already completed before cancel
}
