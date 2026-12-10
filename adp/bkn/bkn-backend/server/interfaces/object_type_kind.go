// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
)

// ObjectTypeKindEvent makes an object type an event class: each object is an event of the
// network's event ledger, and the platform keeps the class's data source, properties and keys.
const ObjectTypeKindEvent = "event"

// ObjectTypeEvent is the configuration of the event kind.
type ObjectTypeEvent struct {
	// Source is rule or report, fixed once the class exists.
	Source string `json:"source" mapstructure:"source"`
	// Subject is the object type the events are about.
	Subject string `json:"subject,omitempty" mapstructure:"subject"`
	// Severity is the default severity of the class's events.
	Severity string `json:"severity,omitempty" mapstructure:"severity"`
	// MergeHours is the window in which a report about the same object is a duplicate.
	MergeHours float64 `json:"merge_hours,omitzero" mapstructure:"merge_hours"`
	// HandlingNote says what to do about an event of the class.
	HandlingNote string `json:"handling_note,omitempty" mapstructure:"handling_note"`
	// Handlings are the action types that handle an event of the class, each at most once.
	Handlings []ObjectTypeEventHandling `json:"handlings,omitempty" mapstructure:"handlings"`
	// Escalation is what the platform does about an event still open some hours after it opened.
	Escalation *ObjectTypeEventEscalation `json:"escalation,omitempty" mapstructure:"escalation"`
}

// ObjectTypeEventHandling is an action type that handles the events of a class, and how: auto
// runs it on the object of each event a check newly finds, suggest only offers it to the person
// handling an event.
type ObjectTypeEventHandling struct {
	ActionTypeID string `json:"action_type_id" mapstructure:"action_type_id"`
	Mode         string `json:"mode" mapstructure:"mode"`
	// Parameters gives inputs of the action type a value, by the input's name: run by itself, the
	// action needs each of its inputs given here; suggested, these are the values offered.
	Parameters map[string]ObjectTypeEventHandlingParameter `json:"parameters,omitempty" mapstructure:"parameters"`
}

// ObjectTypeEventHandlingParameter is the value of an input of an action type that handles
// events: a constant (value_from const), the property of the object the event is about that value
// names (value_from property), or the field or hit attribute of the event that value names
// (value_from event: id, title, severity, occurred_at, object_key, object_name or attributes.<key>).
type ObjectTypeEventHandlingParameter struct {
	ValueFrom string `json:"value_from" mapstructure:"value_from"`
	Value     any    `json:"value" mapstructure:"value"`
}

// ObjectTypeEventEscalation is what the platform does, once, about an event of the class that has
// not ended AfterHours after it opened: it changes the event's severity to Severity, and runs
// Action on the object the event is about.
type ObjectTypeEventEscalation struct {
	AfterHours float64                          `json:"after_hours" mapstructure:"after_hours"`
	Severity   string                           `json:"severity,omitempty" mapstructure:"severity"`
	Action     *ObjectTypeEventEscalationAction `json:"action,omitempty" mapstructure:"action"`
}

// ObjectTypeEventEscalationAction is the action type an escalation runs by itself, with every
// input given.
type ObjectTypeEventEscalationAction struct {
	ActionTypeID string                                      `json:"action_type_id" mapstructure:"action_type_id"`
	Parameters   map[string]ObjectTypeEventHandlingParameter `json:"parameters,omitempty" mapstructure:"parameters"`
}

// objectTypeEventJSON is the event configuration as written. Before handlings were a list, 0.2.2
// stored and took a single handling_action, which is read as the only handling.
type objectTypeEventJSON struct {
	Source         string                     `json:"source"`
	Subject        string                     `json:"subject,omitempty"`
	Severity       string                     `json:"severity,omitempty"`
	MergeHours     float64                    `json:"merge_hours,omitzero"`
	HandlingNote   string                     `json:"handling_note,omitempty"`
	Handlings      []ObjectTypeEventHandling  `json:"handlings,omitempty"`
	Escalation     *ObjectTypeEventEscalation `json:"escalation,omitempty"`
	HandlingAction *ObjectTypeEventHandling   `json:"handling_action,omitempty"`
}

// ErrEventHandlingWrittenTwice refuses an event configuration that names its handlings in both
// the list and the single handling_action of before.
var ErrEventHandlingWrittenTwice = errors.New("event writes both handling_action and handlings; write the handlings only")

// UnmarshalJSON reads the event configuration, taking a single handling_action as the only handling.
func (event *ObjectTypeEvent) UnmarshalJSON(data []byte) error {
	var written objectTypeEventJSON
	if err := json.Unmarshal(data, &written); err != nil {
		return err
	}
	return event.from(written)
}

// UnmarshalJSONFrom is UnmarshalJSON for JSON v2, decoding with the caller's options, such as how
// it reads numbers.
func (event *ObjectTypeEvent) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var written objectTypeEventJSON
	if err := jsonv2.UnmarshalDecode(dec, &written); err != nil {
		return err
	}
	return event.from(written)
}

func (event *ObjectTypeEvent) from(written objectTypeEventJSON) error {
	*event = ObjectTypeEvent{
		Source: written.Source, Subject: written.Subject, Severity: written.Severity,
		MergeHours: written.MergeHours, HandlingNote: written.HandlingNote,
		Handlings: written.Handlings, Escalation: written.Escalation,
	}
	if written.HandlingAction != nil {
		if len(written.Handlings) > 0 {
			return ErrEventHandlingWrittenTwice
		}
		event.Handlings = []ObjectTypeEventHandling{*written.HandlingAction}
	}
	return nil
}

// Delete-protection references from an event class to an action type: through one of its
// handlings, or the action of its escalation.
const (
	EventActionViaHandlings  = "handlings"
	EventActionViaEscalation = "escalation"
)

// EventActionReference is an action type an event class names, and where.
type EventActionReference struct {
	ActionTypeID string
	Via          string
}

// ActionTypeReferences are the action types the class names, its handlings first.
func (event *ObjectTypeEvent) ActionTypeReferences() []EventActionReference {
	if event == nil {
		return nil
	}
	references := make([]EventActionReference, 0, len(event.Handlings)+1)
	for _, handling := range event.Handlings {
		references = append(references, EventActionReference{ActionTypeID: handling.ActionTypeID, Via: EventActionViaHandlings})
	}
	if event.Escalation != nil && event.Escalation.Action != nil {
		references = append(references, EventActionReference{ActionTypeID: event.Escalation.Action.ActionTypeID, Via: EventActionViaEscalation})
	}
	return references
}

// HasKind reports whether the object type has the kind.
func (ot *ObjectType) HasKind(kind string) bool {
	return ot != nil && slices.Contains(ot.Kinds, kind)
}

// ObjectTypeKind is the platform behaviour one kind gives an object type. The module that
// provides the kind registers it; the object type service refuses a kind no module provides.
type ObjectTypeKind interface {
	// Available reports whether object types of the kind may be created or changed now, as the
	// license allows. Ones that exist are read and deleted either way.
	Available() bool
	// Complete checks the kind's configuration and fills the definitions the platform keeps for
	// the kind. stored is the object type being replaced, nil for a new one. A definition the
	// caller wrote that differs from what the platform keeps is refused. It reads nothing.
	Complete(ctx context.Context, objectType *ObjectType, stored *ObjectType) error
	// Check checks what the kind depends on in the network, before anything is written.
	Check(ctx context.Context, objectType *ObjectType, stored *ObjectType) error
	// Saved keeps what the kind makes beside the object type, in the transaction that saved it.
	// stored is the object type it replaced, nil for a new one.
	Saved(ctx context.Context, tx *sql.Tx, objectType *ObjectType, stored *ObjectType) error
	// OwnedRelationTypes are the relation types the kind keeps for the object type, as the kind
	// writes them. They start from the object type. They cannot be changed through the relation
	// type API or an import, nor are they exported, and they do not keep the object type from
	// being deleted.
	OwnedRelationTypes(objectType *ObjectType) []*RelationType
	// Deleting refuses the deletion of an object type of the kind, or removes what the kind
	// keeps beside it, in the transaction that deletes it.
	Deleting(ctx context.Context, tx *sql.Tx, objectType *ObjectType) error
	// PlatformResource reports whether the Vega resource bound to the object type objectTypeID of
	// the network knID is one the platform keeps for the kind. The platform grants such a
	// resource to the network's proxy, and the caller needs no permission of their own on it.
	PlatformResource(knID, objectTypeID, resourceID string) bool
}
