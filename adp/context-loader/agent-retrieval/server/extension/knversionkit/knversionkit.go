// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package knversionkit is the one owner of how an MCP tool reads a knowledge
// network version: the kn_version / draft_revision schema properties, the
// argument-then-header resolution, the branch conflict rule and the single retry
// when the draft moves mid-call. The core's own tools and the extension tools an
// edition registers through the mcptool socket use these same functions, so the
// contract cannot drift between them.
package knversionkit

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/bkntrace"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/knversion"
)

// MinEdition is the lowest tier whose knowledge networks have drafts and
// numbered versions, the same tier bkn-backend requires for them.
const MinEdition = licverify.EditionProfessional

// Offered reports whether the licence in force lets the tools advertise
// kn_version and draft_revision. Below MinEdition a network has no versions to
// choose between, so the arguments are left out of every schema a client sees.
// It is asked per request, so installing a licence takes effect without a
// restart.
func Offered() bool { return entitlement.AtLeast(MinEdition) }

// OfferKnVersion adds kn_version and draft_revision to the input schema of a
// tool that addresses a knowledge network (one that has kn_id). Other schemas
// are returned unchanged.
func OfferKnVersion(input json.RawMessage) json.RawMessage {
	var schema map[string]any
	if err := jsoncodec.Unmarshal(input, &schema); err != nil {
		return input
	}
	properties, _ := schema["properties"].(map[string]any)
	if _, hasKn := properties["kn_id"]; !hasKn {
		return input
	}
	properties[knversion.QueryVersion] = map[string]any{
		"type":        "string",
		"description": "Version to read: running (default), draft or a number. Overrides X-Kn-Version.",
	}
	properties[knversion.QueryDraftRevision] = map[string]any{
		"type":        "integer",
		"description": "Draft revision to pin; only with kn_version=draft.",
	}
	raw, err := jsoncodec.Marshal(schema, jsonv2.Deterministic(true))
	if err != nil {
		return input
	}
	return raw
}

// WithoutKnVersion removes kn_version and draft_revision from an input schema,
// undoing OfferKnVersion. A schema that does not offer them is returned
// unchanged.
func WithoutKnVersion(input json.RawMessage) json.RawMessage {
	if !HasKnVersionProperty(input) {
		return input
	}
	var schema map[string]any
	if err := jsoncodec.Unmarshal(input, &schema); err != nil {
		return input
	}
	properties, _ := schema["properties"].(map[string]any)
	delete(properties, knversion.QueryVersion)
	delete(properties, knversion.QueryDraftRevision)
	raw, err := jsoncodec.Marshal(schema, jsonv2.Deterministic(true))
	if err != nil {
		return input
	}
	return raw
}

// HasKnVersionProperty tells whether an input schema already offers kn_version.
func HasKnVersionProperty(input json.RawMessage) bool {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(input, &schema); err != nil {
		return false
	}
	_, ok := schema.Properties[knversion.QueryVersion]
	return ok
}

// WithKnVersion makes a tool read one knowledge-network version.
//
// The version comes from the tool arguments, else from the connection headers.
// It is carried on the context to the bkn-backend and ontology-query clients,
// which send it on every read and pin it from the first response. If the draft
// moves on during a call whose draft revision the caller did not fix, the whole
// call is repeated once against the new draft, and the schema snapshot targets
// the first run retained for the receipt are dropped with its answer.
func WithKnVersion(h mcptool.Handler) mcptool.Handler {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		sel, err := knVersionFromRequest(req)
		if err != nil {
			bkntrace.RecordToolFailure(ctx, "invalid_arguments", "input_validation")
			return mcp.NewToolResultError(err.Error()), nil
		}
		if sel == nil {
			return h(ctx, req)
		}
		result, err := h(knversion.WithSelector(ctx, sel), req)
		if sel.RevisionMismatch() && !sel.RevisionFixed() {
			sel = sel.Renew()
			bkntrace.DiscardSchemaSnapshotTargets(ctx)
			result, err = h(knversion.WithSelector(ctx, sel), req)
		}
		bkntrace.RecordKnVersion(ctx, sel.Label())
		return result, err
	}
}

// knVersionFromRequest returns nil when neither the arguments nor the headers
// ask for a version, so such calls run exactly as before.
func knVersionFromRequest(req mcp.CallToolRequest) (*knversion.Selector, error) {
	args := req.GetArguments()
	version := argString(args[knversion.QueryVersion])
	revision := argString(args[knversion.QueryDraftRevision])
	if version == "" {
		// An argument wins over the header as a whole, so the header's draft
		// revision only goes with the header's own version.
		version = strings.TrimSpace(req.Header.Get(knversion.HeaderVersion))
		if revision == "" {
			revision = strings.TrimSpace(req.Header.Get(knversion.HeaderDraftRevision))
		}
	}
	if version == "" && revision == "" {
		return nil, nil
	}
	sel, err := knversion.Resolve(version, revision)
	if err != nil {
		return nil, err
	}
	if branch := argString(args["branch"]); branch != "" && sel.Version() != "" {
		if !branchMatchesVersion(branch, sel.Version()) {
			return nil, fmt.Errorf("branch %q and kn_version %q disagree: with kn_version, leave branch out "+
				"(or main); branch draft only goes with kn_version draft", branch, sel.Version())
		}
	}
	return sel, nil
}

// branchMatchesVersion tells whether the legacy branch can go with kn_version. main is
// the schema default of branch, which PTC stubs always send, so kn_version wins over it,
// as it does in bkn-backend. draft only goes with the draft; no other branch has a version.
func branchMatchesVersion(branch, version string) bool {
	switch branch {
	case "main":
		return true
	case knversion.Draft:
		return version == knversion.Draft
	}
	return false
}

func argString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case float64:
		return fmt.Sprintf("%.0f", t)
	case json.Number:
		return t.String()
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}
