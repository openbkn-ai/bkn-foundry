// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
)

// An extension tool that declares Trace.Opaque dispatches arbitrary caller or
// function data: its nested arguments and results may carry business data or
// credentials. The guard, the lifecycle adapter and the capability manifest
// treat it through the declaration alone, so these tests use a stand-in tool
// and hold for every edition tool that makes the same declaration.

const opaqueProbe = "probe_opaque"

func registerOpaqueProbe(t *testing.T) {
	t.Helper()
	withSocket(t, entitlement.FixedGate(licverify.EditionEnterprise))
	tool := extraTool(opaqueProbe, opaqueProbe)
	tool.Trace = &mcptool.Trace{
		Role: "business_function", Evidence: "execution_only", Children: "managed_children_only", Mapper: "none",
		Opaque: true, IdentityKeys: []string{"toolbox_id", "tool_id"},
	}
	mcptool.Register(tool)
}

func opaqueProbeRequest() mcpsdk.CallToolRequest {
	request := validBusinessToolRequest()
	request.Params.Name = opaqueProbe
	return request
}

func TestOpaqueToolReplayProjectsOnlySafeReadbackReceipt(t *testing.T) {
	registerOpaqueProbe(t)
	for _, status := range []string{"pending", "completed", "failed"} {
		t.Run(status, func(t *testing.T) {
			downstreamCalls := 0
			guarded := guardBusinessToolCall(
				func(context.Context, operationIntent) (*operationResult, *lifecycleError, error) {
					return &operationResult{
						Created: false, Execute: false,
						Operation: map[string]any{
							"operation_id": "op-1", "attempt_status": status,
							"input": map[string]any{"arguments": map[string]any{"secret": "must-not-leak"}},
						},
						Receipt: map[string]any{
							"receipt_id": "receipt-1", "conversation_id": "conv-1", "interaction_id": "int-1",
							"operation_id": "op-1", "tool_name": opaqueProbe, "receipt_status": status,
							"owner": "owner-must-not-leak", "request_id": "request-must-not-leak",
						},
					}, nil, nil
				},
				func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
					downstreamCalls++
					return mcpsdk.NewToolResultText("unexpected"), nil
				},
			)
			result, err := guarded(trustedSessionGuardContext(), opaqueProbeRequest())
			if err != nil || !result.IsError || downstreamCalls != 0 {
				t.Fatalf("replay=%#v err=%v downstream=%d", result, err, downstreamCalls)
			}
			text, ok := mcpsdk.AsTextContent(result.Content[0])
			if !ok || strings.Contains(text.Text, "must-not-leak") {
				t.Fatalf("replay error leaked durable payload: %#v", result.Content)
			}
			structured, ok := result.StructuredContent.(map[string]any)
			if !ok {
				t.Fatalf("opaque tool replay omitted structured readback: %#v", result.StructuredContent)
			}
			receipt, ok := structured["bkn_receipt"].(map[string]any)
			if !ok || receipt["receipt_id"] != "receipt-1" || receipt["operation_id"] != "op-1" {
				t.Fatalf("unexpected replay readback: %#v", structured)
			}
			errorValue, ok := structured["error"].(map[string]any)
			if !ok || errorValue["code"] == nil {
				t.Fatalf("replay omitted structured error code: %#v", structured)
			}
			for _, field := range []string{"owner", "request_id", "operation"} {
				if _, found := receipt[field]; found {
					t.Fatalf("replay receipt leaked %s: %#v", field, receipt)
				}
			}
		})
	}
}

// Without the declaration the same replay keeps the generic response shape: the
// compact projection belongs to opaque tools only.
func TestOrdinaryExtensionToolReplayKeepsTheGenericShape(t *testing.T) {
	withSocket(t, entitlement.FixedGate(licverify.EditionEnterprise))
	mcptool.Register(extraTool(opaqueProbe, opaqueProbe))
	guarded := guardBusinessToolCall(
		func(context.Context, operationIntent) (*operationResult, *lifecycleError, error) {
			return &operationResult{
				Operation: map[string]any{"operation_id": "op-1", "attempt_status": "completed"},
				Receipt: map[string]any{
					"receipt_id": "receipt-1", "receipt_status": "completed", "owner": "kept-in-generic-shape",
				},
			}, nil, nil
		},
		func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return mcpsdk.NewToolResultText("unexpected"), nil
		},
	)
	result, err := guarded(trustedSessionGuardContext(), opaqueProbeRequest())
	if err != nil || result == nil {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), "receipt-1") {
		t.Fatalf("generic replay lost its receipt: %s", raw)
	}
}

func TestSessionGuardKeepsOuterContractForOpaqueTool(t *testing.T) {
	registerOpaqueProbe(t)
	request := opaqueProbeRequest()
	request.Params.Arguments.(map[string]any)["toolbox_id"] = "box_warehouse"
	request.Params.Arguments.(map[string]any)["tool_id"] = "tool_reconcile_inventory"
	request.Params.Arguments.(map[string]any)["arguments"] = map[string]any{"material_code": "525-000016"}

	var seen operationIntent
	result, err := guardBusinessToolCall(
		func(_ context.Context, intent operationIntent) (*operationResult, *lifecycleError, error) {
			seen = intent
			return &operationResult{}, nil, nil
		},
		func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return mcpsdk.NewToolResultText("ok"), nil
		},
	)(trustedSessionGuardContext(), request)
	if err != nil || result.IsError {
		t.Fatalf("opaque tool rejected: result=%#v err=%v", result, err)
	}
	if seen.ToolName != opaqueProbe {
		t.Fatalf("operation tool name = %q", seen.ToolName)
	}
	if seen.Input["toolbox_id"] != "box_warehouse" || seen.Input["tool_id"] != "tool_reconcile_inventory" {
		t.Fatalf("operation input lost safe capability identity: %#v", seen.Input)
	}
}

func TestSessionGuardKeepsReadbackIdentifiersForOpaqueTool(t *testing.T) {
	registerOpaqueProbe(t)
	durable := bkntrace.Receipt{
		ReceiptID:          "rcpt_function_1",
		SchemaVersion:      "3.0.0",
		Owner:              bkntrace.Owner{ApplicationPrincipalID: "app-1", EffectiveSubjectID: "user-1"},
		ConversationID:     "conv-1",
		InteractionID:      "int-1",
		OperationID:        "op-function-1",
		Attempt:            1,
		OperationKey:       "mcp:function-1",
		ToolName:           "toolbox_function:box_warehouse:tool_reconcile_inventory",
		ReceiptStatus:      "completed",
		EvidenceDurability: "durable",
		RequestID:          "req-1",
		TraceID:            strings.Repeat("a", 32),
		RowVersion:         3,
	}
	guarded := guardBusinessToolCallWithCompletion(
		func(context.Context, operationIntent) (*operationResult, *lifecycleError, error) {
			return &operationResult{
				Created: true, Execute: true,
				Operation: map[string]any{"operation_id": "op-function-1", "attempt": float64(1)},
				Receipt:   map[string]any{"receipt_id": "rcpt_function_1", "receipt_status": "pending"},
			}, nil, nil
		},
		func(_ context.Context, ensured *operationResult, _ *mcpsdk.CallToolResult) (*operationResult, *lifecycleError, error) {
			return &operationResult{Operation: ensured.Operation, Receipt: durable}, nil, nil
		},
		nil,
		func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return mcpsdk.NewToolResultStructured(map[string]any{"answer": "ok"}, `{"answer":"ok"}`), nil
		},
	)

	request := opaqueProbeRequest()
	request.Params.Arguments.(map[string]any)["toolbox_id"] = "box_warehouse"
	request.Params.Arguments.(map[string]any)["tool_id"] = "tool_reconcile_inventory"
	result, err := guarded(context.Background(), request)
	if err != nil || result.IsError {
		t.Fatalf("opaque tool failed: result=%#v err=%v", result, err)
	}
	receipt := result.StructuredContent.(map[string]any)["bkn_receipt"].(map[string]any)
	for _, field := range []string{"receipt_id", "conversation_id", "interaction_id", "operation_id", "tool_name", "receipt_status", "evidence_durability"} {
		if receipt[field] == nil || receipt[field] == "" {
			t.Fatalf("readback receipt omitted %s: %#v", field, receipt)
		}
	}
	for _, field := range []string{"owner", "request_id", "trace_id", "operation_key", "row_version", "issued_at"} {
		if _, present := receipt[field]; present {
			t.Fatalf("readback receipt leaked %s: %#v", field, receipt)
		}
	}
}

func TestOpaqueToolFailurePayloadContainsOnlySafeSummary(t *testing.T) {
	registerOpaqueProbe(t)
	failure := operationFailure{
		Code: "tool_error", Stage: "tool_execution",
		Message: "sensitive downstream error: token=must-not-persist",
		Result:  mcpsdk.NewToolResultError("sensitive downstream error: token=must-not-persist"),
	}
	raw, err := terminalPayloadForTool(opaqueProbe, failure, true)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("must-not-persist")) || bytes.Contains(raw, []byte("sensitive downstream")) {
		t.Fatalf("opaque tool failure payload leaked error content: %s", raw)
	}
	var summary map[string]any
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatal(err)
	}
	if summary["status"] != "failed" || summary["error_code"] != "tool_error" || summary["stage"] != "tool_execution" || !strings.HasPrefix(stringValue(summary["result_hash"]), "sha256:") {
		t.Fatalf("unexpected failure summary: %#v", summary)
	}
}

func TestOpaqueToolTerminalPayloadContainsOnlySafeSummary(t *testing.T) {
	registerOpaqueProbe(t)
	result := mcpsdk.NewToolResultStructured(map[string]any{
		"rows": []any{map[string]any{"customer": "sensitive-customer", "token": "must-not-persist"}},
	}, `{"rows":[{"customer":"sensitive-customer","token":"must-not-persist"}]}`)

	raw, err := terminalPayloadForTool(opaqueProbe, result, false)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("sensitive-customer")) || bytes.Contains(raw, []byte("must-not-persist")) {
		t.Fatalf("opaque tool terminal payload leaked result content: %s", raw)
	}
	var summary map[string]any
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatal(err)
	}
	if summary["status"] != "completed" || !strings.HasPrefix(stringValue(summary["result_hash"]), "sha256:") {
		t.Fatalf("unexpected terminal summary: %#v", summary)
	}
}

func TestNormalizedBusinessInputForOpaqueToolExcludesArguments(t *testing.T) {
	registerOpaqueProbe(t)
	input := map[string]any{
		"kn_id":         "kn_supply_chain",
		"toolbox_id":    "box_warehouse",
		"tool_id":       "tool_reconcile_inventory",
		"authorization": "Bearer top-level-secret",
		"token":         "must-not-be-stored",
		"arguments": map[string]any{
			"material_code": "525-000016",
			"authorization": "must-not-be-stored",
		},
		"bkn_context": map[string]any{"conversation_id": "conv-1", "interaction_id": "int-1"},
	}
	var got map[string]any
	if err := json.Unmarshal(normalizedBusinessInputForTool(opaqueProbe, "kn_supply_chain", input), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"kn_id": "kn_supply_chain", "toolbox_id": "box_warehouse", "tool_id": "tool_reconcile_inventory"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored opaque tool input=%#v, want %v", got, want)
	}
}

func TestOpaqueToolRetainsRegisteredCapabilityProfile(t *testing.T) {
	registerOpaqueProbe(t)
	var profile CapabilityProfile
	if err := json.Unmarshal(capabilityProfileJSON(opaqueProbe), &profile); err != nil {
		t.Fatal(err)
	}
	if profile.CanonicalToolName != opaqueProbe || profile.Resolution != capabilityResolutionMatched {
		t.Fatalf("opaque tool profile lost manifest registration: %#v", profile)
	}
	if profile.ChildEvidencePolicy != "managed_children_only" {
		t.Fatalf("child evidence policy = %q", profile.ChildEvidencePolicy)
	}
}

// Through the real lifecycle path: the operation the guard opens carries only
// the declared identity keys, and what it records on completion or failure is a
// status and a hash, never the function's data.
func TestOpaqueToolLifecyclePersistsOnlyTerminalSummaries(t *testing.T) {
	registerOpaqueProbe(t)
	var captured [][]byte
	attempt := 0
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/interactions/int-1"):
			_ = json.NewEncoder(w).Encode(bkntrace.Interaction{
				InteractionID: "int-1", ConversationID: "conv-1", ExecutionStatus: "active", LeaseToken: "lease-1", LeaseEpoch: 1,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/operations:ensure"):
			var body struct {
				ToolName string                   `json:"tool_name"`
				Input    bkntrace.PayloadEnvelope `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode ensure: %v", err)
			}
			if body.ToolName != opaqueProbe || bytes.Contains(body.Input.Inline, []byte("must-not-persist")) {
				t.Errorf("unsafe ensure request: tool=%q input=%s", body.ToolName, body.Input.Inline)
			}
			attempt++
			_ = json.NewEncoder(w).Encode(bkntrace.OperationResult{
				Created: true, Execute: true,
				Operation: bkntrace.Operation{OperationID: "op-" + strconv.Itoa(attempt), ConversationID: "conv-1", InteractionID: "int-1", ToolName: opaqueProbe, Attempt: 1, AttemptStatus: "pending"},
				Receipt:   bkntrace.Receipt{ReceiptID: "receipt-" + strconv.Itoa(attempt), ReceiptStatus: "pending"},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/attempts/1:"):
			var body struct {
				Output bkntrace.PayloadEnvelope `json:"output"`
				Error  bkntrace.PayloadEnvelope `json:"error"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode completion: %v", err)
			}
			payload := body.Output.Inline
			if len(payload) == 0 {
				payload = body.Error.Inline
			}
			captured = append(captured, append([]byte(nil), payload...))
			status := "completed"
			if strings.HasSuffix(r.URL.Path, ":fail") {
				status = "failed"
			}
			_ = json.NewEncoder(w).Encode(bkntrace.OperationResult{
				Operation: bkntrace.Operation{OperationID: "op", Attempt: 1, AttemptStatus: status},
				Receipt:   bkntrace.Receipt{ReceiptID: "receipt", ReceiptStatus: status},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer core.Close()

	call := 0
	handler := lifecycleToolMiddleware(bkntrace.NewLifecycleClient(core.URL, core.Client()))(
		func(_ context.Context, _ mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			call++
			if call == 1 {
				return mcpsdk.NewToolResultStructured(map[string]any{"rows": []any{map[string]any{"secret": "must-not-persist"}}}, `{"rows":[{"secret":"must-not-persist"}]}`), nil
			}
			return mcpsdk.NewToolResultError("downstream secret: must-not-persist"), nil
		},
	)
	for _, key := range []string{"success", "failure"} {
		request := businessToolRequest("session-1", "conv-1", "int-1", "opaque-"+key)
		request.Params.Name = opaqueProbe
		request.Params.Arguments.(map[string]any)["toolbox_id"] = "box-1"
		request.Params.Arguments.(map[string]any)["tool_id"] = "tool-1"
		request.Params.Arguments.(map[string]any)["arguments"] = map[string]any{"secret": "must-not-persist"}
		result, err := handler(trustedMCPIntegrationContext(context.Background(), 700), request)
		if err != nil || result == nil {
			t.Fatalf("%s result=%#v err=%v", key, result, err)
		}
	}
	if len(captured) != 2 {
		t.Fatalf("captured terminal payloads=%d, want 2", len(captured))
	}
	for _, raw := range captured {
		if bytes.Contains(raw, []byte("must-not-persist")) || bytes.Contains(raw, []byte("downstream secret")) {
			t.Fatalf("terminal payload leaked function data: %s", raw)
		}
		var summary map[string]any
		if err := json.Unmarshal(raw, &summary); err != nil || summary["result_hash"] == nil {
			t.Fatalf("terminal payload is not a summary: %s err=%v", raw, err)
		}
	}
}

// A tool that forwards the validated identifiers to nested calls keeps
// bkn_context when Trace capture is off; every other tool loses it.
func TestKeepBKNContextToolKeepsManagedContextWhenUntraced(t *testing.T) {
	withSocket(t, entitlement.FixedGate(licverify.EditionEnterprise))
	keeps := extraTool("probe_keeps", "probe_keeps")
	keeps.Trace = &mcptool.Trace{KeepBKNContext: true}
	mcptool.Register(keeps)
	mcptool.Register(extraTool("probe_plain", "probe_plain"))

	for name, wantKept := range map[string]bool{"probe_keeps": true, "probe_plain": false, "search_schema": false} {
		t.Run(name, func(t *testing.T) {
			var seen map[string]any
			handler := guardBusinessToolCall(nil, func(_ context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				seen = req.GetArguments()
				return mcpsdk.NewToolResultText("ok"), nil
			})
			request := validBusinessToolRequest()
			request.Params.Name = name
			request.Params.Arguments = map[string]any{
				"bkn_context": map[string]any{"conversation_id": "conv_a", "interaction_id": "int_b"},
			}
			result, err := handler(common.SetTraceContextToCtx(context.Background(), common.TraceContext{}), request)
			if err != nil || result == nil || result.IsError {
				t.Fatalf("untraced call failed: result=%#v err=%v", result, err)
			}
			bkn, kept := seen["bkn_context"].(map[string]any)
			if kept != wantKept || (kept && (bkn["conversation_id"] != "conv_a" || bkn["interaction_id"] != "int_b")) {
				t.Fatalf("bkn_context kept=%v (%#v), want kept=%v", kept, seen, wantKept)
			}
		})
	}
}
