// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package bkntrace

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// This file is the socket extension code plugs trace evidence into. Everything
// an extension registers declares the capability it belongs to and the minimum
// edition it needs; the licence is checked on every use, so an extension that
// is linked but not licensed leaves the evidence exactly as the Community
// build writes it.

// MaxInlinePayloadBytes is the largest payload an event or artifact carries
// inline.
const MaxInlinePayloadBytes = maxInlinePayloadBytes

// ---------------------------------------------------------------------------
// Request events

// RequestEvents builds events for the managed request in a context. It is how
// an extension tool writes its own evidence without access to the core's
// unexported event context.
type RequestEvents struct{ ec eventContext }

// RequestEventContext returns the event builder of the managed request ctx
// belongs to. ok is false when the call is not a managed, traced one, in which
// case nothing is to be written.
func RequestEventContext(ctx context.Context) (*RequestEvents, bool) {
	ec, ok := contextFromRequest(ctx, nil)
	if !ok {
		return nil, false
	}
	return &RequestEvents{ec: ec}, true
}

// NewEvent builds one event with the request's identity and a stable event id.
func (r *RequestEvents) NewEvent(eventType, operation string, payload map[string]any, claimID, causationEventID string) Event {
	return buildEvent(r.ec, eventType, operation, payload, claimID, causationEventID)
}

// CausationEventID is the event the request's evidence is caused by.
func (r *RequestEvents) CausationEventID() string { return r.ec.causationEventID }

// InteractionID is the Interaction the request belongs to.
func (r *RequestEvents) InteractionID() string { return r.ec.interactionID }

// OperationID is the Operation the request runs as.
func (r *RequestEvents) OperationID() string { return r.ec.operationID }

// ControlledRef is a reference to a target the service itself observed.
func ControlledRef(refID, refType string) map[string]any { return controlledRef(refID, refType) }

// SubmitRequestEvents publishes events and returns the id of the first one,
// or "" when there was nothing to publish.
func SubmitRequestEvents(ctx context.Context, logger interfaces.Logger, events []Event) string {
	return submitAndReturnFirstEventID(ctx, logger, nil, events)
}

// ---------------------------------------------------------------------------
// Payload artifacts

var artifactDirections = socket.New[artifactDirection]("bkntrace artifact direction")

type artifactDirection struct {
	name         string
	artifactType string
}

// RegisterArtifactDirection names an extra payload artifact direction and the
// artifact type its payloads are stored as. Assembly time only.
func RegisterArtifactDirection(direction, artifactType, capability string, min licverify.Edition) {
	if strings.TrimSpace(direction) == "" || strings.TrimSpace(artifactType) == "" {
		panic("bkntrace: RegisterArtifactDirection needs a direction and an artifact type")
	}
	artifactDirections.Add(direction, capability, min, artifactDirection{name: direction, artifactType: artifactType})
}

func artifactTypeForDirection(direction string) (string, bool) {
	switch direction {
	case "input":
		return "query", true
	case "error":
		return "logic_execution", true
	case "output", "":
		return "data_result", true
	}
	if d, ok := artifactDirections.Get(direction); ok {
		return d.artifactType, true
	}
	return "data_result", false
}

// PutDirectionArtifact stores a JSON payload of a registered direction for the
// current Operation and returns the artifact reference and content hash.
func PutDirectionArtifact(ctx context.Context, direction string, content []byte) (ref, hash string, err error) {
	if _, ok := artifactDirections.Get(direction); !ok {
		return "", "", fmt.Errorf("bkntrace: artifact direction %q is not registered", direction)
	}
	ec, ok := contextFromRequest(ctx, nil)
	if !ok {
		return "", "", errors.New("payload artifact requires managed capture")
	}
	scope := payloadArtifactScope{InteractionID: ec.interactionID, OperationID: ec.operationID, Direction: direction}
	return (evidencePayloadArtifactWriter{}).Put(withPayloadArtifactScope(ctx, scope), "application/json", content)
}

// ---------------------------------------------------------------------------
// Business reference classes

// RefClass is a business-reference class an extension contributes, on top of
// the classes the core knows.
type RefClass struct {
	Capability string
	MinEdition licverify.Edition

	// Type is the ref_type, Prefix the first segment of a canonical ref id.
	Type   string
	Prefix string
	// Segments is the number of colon-separated segments of a canonical id,
	// the prefix included.
	Segments int
	// KeyMayContainColons lets the last segment carry colons itself.
	KeyMayContainColons bool
	// VersionSuffix admits one extra trailing segment "v<N>" after the
	// canonical segments, which is dropped when the id is canonicalised.
	VersionSuffix bool
	// ConceptKind is the short name search results use for the class; it is
	// accepted as an alias of Type.
	ConceptKind string
}

var refClasses = socket.New[RefClass]("bkntrace ref class")

// RegisterRefClass adds a business-reference class. Assembly time only.
func RegisterRefClass(c RefClass) {
	if c.Type == "" || c.Prefix == "" || c.Segments < 2 {
		panic("bkntrace: RegisterRefClass needs Type, Prefix and at least two Segments")
	}
	refClasses.Add(c.Type, c.Capability, c.MinEdition, c)
}

func extensionRefClass(refType string) (RefClass, bool) {
	c, ok := refClasses.Get(refType)
	if !ok || !entitlement.AtLeast(c.MinEdition) {
		return RefClass{}, false
	}
	return c, true
}

func extensionRefClassByConceptKind(kind string) (RefClass, bool) {
	for _, c := range refClasses.All() {
		if c.ConceptKind != "" && c.ConceptKind == kind && entitlement.AtLeast(c.MinEdition) {
			return c, true
		}
	}
	return RefClass{}, false
}

// canonicalExtensionRefID is trace30CanonicalRefID for an extension class.
func canonicalExtensionRefID(c RefClass, refID string) bool {
	parts := strings.Split(refID, ":")
	if c.KeyMayContainColons {
		parts = strings.SplitN(refID, ":", c.Segments)
	}
	if c.VersionSuffix && len(parts) == c.Segments+1 {
		last := parts[c.Segments]
		if len(last) < 2 || last[0] != 'v' {
			return false
		}
		version, err := strconv.Atoi(last[1:])
		if err != nil || version <= 0 {
			return false
		}
		parts = parts[:c.Segments]
	}
	if len(parts) != c.Segments || parts[0] != c.Prefix {
		return false
	}
	for _, part := range parts[1:] {
		if part == "" {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Evidence of extra concept kinds

// ConceptEvidence tells the search_schema evidence how to record an extra
// concept kind the answer carries (SearchSchemaResp.Extra).
type ConceptEvidence struct {
	Capability string
	MinEdition licverify.Edition

	// Key is the response key of the kind, for example "metric_types".
	Key string
	// Refs builds the evidence references of the kind's items.
	Refs func(knID string, items []any) []map[string]any
}

var conceptEvidence = socket.New[ConceptEvidence]("bkntrace concept evidence")

// RegisterConceptEvidence adds the evidence of an extra concept kind. Assembly
// time only.
func RegisterConceptEvidence(e ConceptEvidence) {
	if e.Key == "" || e.Refs == nil {
		panic("bkntrace: RegisterConceptEvidence needs a Key and Refs")
	}
	conceptEvidence.Add(e.Key, e.Capability, e.MinEdition, e)
}

// ConceptRefs builds the evidence references of concept items the way the
// core does for object and relation types.
func ConceptRefs(kind, refType, knID string, items []any) []map[string]any {
	return conceptRefs(kind, refType, knID, items)
}

// ConceptSummary is the redacted summary whose hash a concept reference carries.
func ConceptSummary(kind string, item map[string]any) map[string]any {
	return safeConceptSummary(kind, item)
}

// ConceptItem decodes one search result item into a map.
func ConceptItem(item any) (map[string]any, bool) { return asMap(item) }

// FirstString returns the first non-empty string among keys.
func FirstString(item map[string]any, keys ...string) string { return firstString(item, keys...) }

// IntValue reads a JSON number.
func IntValue(value any, fallback int) int { return intValue(value, fallback) }

func extensionConceptEvidence(extra map[string][]any) (refs []map[string]any, count int) {
	return extensionConceptEvidenceFor("", extra)
}

func extensionConceptEvidenceFor(knID string, extra map[string][]any) (refs []map[string]any, count int) {
	if len(extra) == 0 {
		return nil, 0
	}
	for _, e := range conceptEvidence.All() {
		if !entitlement.AtLeast(e.MinEdition) {
			continue
		}
		items := extra[e.Key]
		count += len(items)
		if knID != "" {
			refs = append(refs, e.Refs(knID, items)...)
		}
	}
	return refs, count
}

// ---------------------------------------------------------------------------
// Schema snapshots

// SnapshotExtension lets an extension add to the schema snapshot a tool
// records as evidence, so the evidence is the answer the caller was given.
type SnapshotExtension struct {
	Capability string
	MinEdition licverify.Edition

	// Extend receives the definition the core is about to record and returns
	// the one to record instead. ok false keeps the core's.
	Extend func(ctx context.Context, knID string, ids []string, definition any) (SnapshotExtended, bool)
}

// SnapshotExtended is what a SnapshotExtension returns.
type SnapshotExtended struct {
	Definition any
	// DefinitionCount, when set, replaces the recorded definition count.
	DefinitionCount *int
	// Complete, when set, replaces the recorded completeness.
	Complete *bool
}

var snapshotExtensions = socket.New[SnapshotExtension]("bkntrace snapshot extension")

// RegisterSnapshotExtension extends the snapshot of one schema kind ("network",
// "object" or "relation"). Assembly time only.
func RegisterSnapshotExtension(kind string, e SnapshotExtension) {
	if kind == "" || e.Extend == nil {
		panic("bkntrace: RegisterSnapshotExtension needs a kind and Extend")
	}
	snapshotExtensions.Add(kind, e.Capability, e.MinEdition, e)
}

func extendSnapshot(ctx context.Context, kind, knID string, ids []string, definition any, count int, complete bool) (any, int, bool) {
	e, ok := snapshotExtensions.Get(kind)
	if !ok || !entitlement.AtLeast(e.MinEdition) {
		return definition, count, complete
	}
	out, ok := e.Extend(ctx, knID, ids, definition)
	if !ok {
		return definition, count, complete
	}
	if out.Definition != nil {
		definition = out.Definition
	}
	if out.DefinitionCount != nil {
		count = *out.DefinitionCount
	}
	if out.Complete != nil {
		complete = *out.Complete
	}
	return definition, count, complete
}

type snapshotParamsKey struct{}

// WithSnapshotParams records the request parameters a schema tool answered
// with (for example branch and detail_level), for the snapshot extensions to
// read with SnapshotParams.
func WithSnapshotParams(ctx context.Context, params map[string]any) context.Context {
	return context.WithValue(ctx, snapshotParamsKey{}, params)
}

// SnapshotParams returns the parameters WithSnapshotParams recorded, or nil.
func SnapshotParams(ctx context.Context) map[string]any {
	params, _ := ctx.Value(snapshotParamsKey{}).(map[string]any)
	return params
}

// ResetExtensionsForTest empties every trace extension registry. Test binaries
// only.
func ResetExtensionsForTest() {
	artifactDirections.ResetForTest()
	refClasses.ResetForTest()
	conceptEvidence.ResetForTest()
	snapshotExtensions.ResetForTest()
}
