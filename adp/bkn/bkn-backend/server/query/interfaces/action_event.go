// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

// A record-event action (operation category event) selects, at each check, the objects of its
// bound object type that meet its rule, and hands them to the event ledger of bkn-backend in one
// rule check. Only its schedule runs it, as the schedule's execution subject.

// PermissionOperationModify is the operation that lets a person change a knowledge network's
// definitions, which trying an action type needs as saving it does.
const PermissionOperationModify = "modify"

// Limits of one rule check, the ledger's own (bkn-backend validates them).
const (
	EventRuleHitsMax       = 20000
	EventKeyMax            = 250
	EventNameMax           = 256
	EventAttributesMax     = 64
	EventAttributeNameMax  = 128
	EventAttributeKeyMax   = 250
	EventAttributeLabelMax = 250
	EventDetailMaxBytes    = 16 << 10
	EventTrialHitsMax      = 200
	EventRuleCheckStatusOK = "ok"
)

// EventAttribute is one attribute of a hit: its value as a key and as a label.
type EventAttribute struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// EventClipped is what the ledger's limits cut from the hits of a selection, so that a trial and
// a check record say so instead of recording less in silence. Attributes and Values name at most
// EventAttributesMax attributes each, in the order of the source's columns.
type EventClipped struct {
	// Keys counts the objects left out for a key longer than EventKeyMax characters.
	Keys int `json:"keys,omitempty"`
	// Names counts the hits whose name was cut to EventNameMax characters.
	Names int `json:"names,omitempty"`
	// Attributes names the attributes a hit left out: past the first EventAttributesMax, or named
	// in more than EventAttributeNameMax characters.
	Attributes []string `json:"attributes,omitempty"`
	// Values names the attributes whose value a hit cut to EventAttributeKeyMax characters.
	Values []string `json:"values,omitempty"`
	// Details counts the hits whose detail was larger than EventDetailMaxBytes and left out.
	Details int `json:"details,omitempty"`
}

// EventHit is one object a check found: its identity key, its name and the attributes the event
// carries. Detail is written to the event only when the check opens it.
type EventHit struct {
	Key        string                    `json:"key"`
	Name       string                    `json:"name"`
	Attributes map[string]EventAttribute `json:"attributes"`
	Detail     map[string]any            `json:"detail,omitempty"`
	// Identity is the object's identity, which the handling action of an event of the object is
	// executed on. A check sends it; a trial does not show it.
	Identity map[string]any `json:"identity,omitempty"`
}

// EventRuleCheckRequest is the body of POST .../rule-checks. Covered is nil when the check read
// every object it could; otherwise it names the objects it read, and the others are left alone.
type EventRuleCheckRequest struct {
	EventType    string     `json:"event_type"`
	ActionTypeID string     `json:"action_type_id"`
	RuleVersion  string     `json:"rule_version"`
	Status       string     `json:"status"`
	Message      string     `json:"message,omitempty"`
	Hits         []EventHit `json:"hits"`
	Covered      []string   `json:"covered"`
}

// EventRuleCheckResult is the ledger's answer to a rule check, kept as it came.
type EventRuleCheckResult struct {
	Events []json.RawMessage `json:"events"`
	Check  map[string]any    `json:"check"`
}

// CypherKindObject is the value kind of a node.
const CypherKindObject = "object"

// EventRuleAccess is what a record-event action needs from bkn-backend, each call made as the
// account in ctx: a Cypher query of the network, and the ledger's rule check.
//
//go:generate mockgen -source ../interfaces/action_event.go -destination ../interfaces/mock/mock_action_event.go
type EventRuleAccess interface {
	QueryCypher(ctx context.Context, knID, branch string, query *CypherQueryRequest) (*CypherQueryResult, error)
	RecordRuleCheck(ctx context.Context, knID, executionID string, check *EventRuleCheckRequest) (*EventRuleCheckResult, error)
}

// ActionTrialResponse is what trying an action type found: what a record-event action would
// record, or what an action on existing objects applies to now.
type ActionTrialResponse struct {
	Event *EventTrialResult `json:"event,omitempty"`
	// Applicable lists the objects an action that modifies or deletes objects, or a tool action
	// on an object type, applies to now: those that meet its condition, or those its applicability
	// function returns. Each hit's attributes are the properties its condition reads.
	Applicable *EventTrialResult `json:"applicable,omitempty"`
	// Changes lists what an action the platform writes objects for would do to the given targets.
	Changes []ObjectChangeTrial `json:"changes,omitempty"`
}

// ObjectChangeTrial is one object an action would create, change or delete: the values of the
// properties it writes as they are now, and as they would be. Before is empty for a new object,
// After for a deleted one.
type ObjectChangeTrial struct {
	ObjectTypeID     string         `json:"object_type_id"`
	InstanceIdentity map[string]any `json:"_instance_identity"`
	Display          any            `json:"_display,omitzero"`
	Operation        string         `json:"operation"` // "add" | "modify" | "delete"
	Before           map[string]any `json:"before,omitempty"`
	After            map[string]any `json:"after,omitempty"`
}

// EventTrialResult is what a record-event action would record if it checked now: at most
// EventTrialHitsMax of its hits, how many there are (up to the selection limit), whether the
// selection was cut at that limit, and what the ledger's limits cut from the hits (absent when
// they cut nothing). RowFilterApplied is set only when it is known.
type EventTrialResult struct {
	Subject          string       `json:"subject"`
	Hits             []EventHit   `json:"hits"`
	HitCount         int          `json:"hit_count"`
	Limited          bool         `json:"limited"`
	RowFilterApplied *bool        `json:"row_filter_applied,omitzero"`
	Clipped          EventClipped `json:"clipped,omitzero"`
}

// ActionTrialService tries an action type definition without saving or executing it.
type ActionTrialService interface {
	TrialAction(ctx context.Context, knID, branch string, action *ActionType) (*ActionTrialResponse, error)
}

// ApplicabilityTrialService tries the applicability of an action type that is not a record-event
// action, as the account in ctx: the objects it applies to now. inputs stand for the inputs a
// caller would give, which its condition or its applicability function may read.
type ApplicabilityTrialService interface {
	TrialApplicability(ctx context.Context, knID, branch string, action *ActionType, inputs map[string]any) (*ActionTrialResponse, error)
}

// WriteTrialService tries an action the platform writes objects for, as the account in ctx: the
// changes it would make to targets with inputs. It makes every check an execution makes and
// writes nothing. An action that creates an object takes no targets.
type WriteTrialService interface {
	TrialWrite(ctx context.Context, knID, branch string, action *ActionType,
		targets []map[string]any, inputs map[string]any) (*ActionTrialResponse, error)
}

// TargetIdentityKey is the identity key of an action target: the value of its single key as text,
// or, for an identity of several keys, its canonical JSON with the keys sorted. It is the key a
// record-event action gives the ledger for the object, and what the action-log filter target_key
// matches. Empty when the identity is empty or cannot be written.
func TargetIdentityKey(identity map[string]any) string {
	switch len(identity) {
	case 0:
		return ""
	case 1:
		for _, value := range identity {
			if text, ok := ScalarText(value); ok {
				return text
			}
		}
	}
	// encoding/json writes map keys sorted, and json.Number as its digits.
	encoded, err := json.Marshal(identity)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// ScalarText writes a string, a number or a boolean as text, a number exactly as it was read;
// ok is false for any other value.
func ScalarText(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case ObjectMetricPublicErrorDetail:
		return string(v), true
	case json.Number:
		return v.String(), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}

// AttributeText writes any value as attribute text: JSON for one that is not a scalar.
func AttributeText(value any) string {
	if text, ok := ScalarText(value); ok {
		return text
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}
