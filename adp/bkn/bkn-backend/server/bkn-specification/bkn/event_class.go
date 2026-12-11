// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// An object type's kinds give it platform behaviours, each configured by the section of the same
// name (SPECIFICATION.md §6.9, from 2.1). There is one kind, event: the object type is an event
// class, each of its objects an event of the network's event ledger. The platform keeps an event
// class's data source, properties and keys, and its relation to the object type its events are
// about.

// ObjectTypeKindEvent is the kind of an event class.
const ObjectTypeKindEvent = "event"

// objectTypeKinds are the kinds an object type may list.
var objectTypeKinds = []string{ObjectTypeKindEvent}

// Event source values: a rule finds the events, or people and applications report them.
const (
	EventSourceRule   = "rule"
	EventSourceReport = "report"
)

// How an event class handles its events with an action type: auto runs it on the object of each
// event a check newly finds; suggest only offers it to the person handling an event. A class may
// name several handlings, each its own action type.
const (
	EventHandlingAuto    = "auto"
	EventHandlingSuggest = "suggest"
)

// Where the value of a bound input of a handling action is from: a constant, a property of the
// object the event is about, or the event itself.
const (
	EventHandlingFromConst    = "const"
	EventHandlingFromProperty = "property"
	EventHandlingFromEvent    = "event"
)

// The fields of an event a bound input takes with value_from event. EventAttributePrefix names a
// hit attribute instead: attributes.<key> takes the key (the text of the value) of the attribute
// the check recorded on the event under that key.
const (
	EventFieldID         = "id"
	EventFieldTitle      = "title"
	EventFieldSeverity   = "severity"
	EventFieldOccurredAt = "occurred_at"
	EventFieldObjectKey  = "object_key"
	EventFieldObjectName = "object_name"
	EventAttributePrefix = "attributes."
)

// EventFields are the fields of an event a bound input can take, besides its hit attributes.
var EventFields = []string{EventFieldID, EventFieldTitle, EventFieldSeverity, EventFieldOccurredAt, EventFieldObjectKey, EventFieldObjectName}

// MetricEventAttributes are the keys of the hit attributes a metric recognition basis records on
// an event. unit, period_start and period_end are there only when the metric has them.
var MetricEventAttributes = []string{"value", "threshold", "metric_id", "metric_version", "unit", "period_start", "period_end"}

// EventValueProblem says what is wrong with the name of the event value a bound input takes, or ""
// when it names a field of the event or a hit attribute.
func EventValueProblem(name string) string {
	if key, ok := strings.CutPrefix(name, EventAttributePrefix); ok {
		if strings.TrimSpace(key) == "" {
			return "names no attribute after " + EventAttributePrefix
		}
		return ""
	}
	for _, field := range EventFields {
		if name == field {
			return ""
		}
	}
	return fmt.Sprintf("takes %q, which is not a field of an event: use one of %s, or %s<key> for an attribute the check recorded",
		name, strings.Join(EventFields, ", "), EventAttributePrefix)
}

// EventAttributeKey is the key of the hit attribute a bound input takes, or "" when it takes no
// attribute.
func EventAttributeKey(parameter EventHandlingParameter) string {
	if parameter.ValueFrom != EventHandlingFromEvent {
		return ""
	}
	name, _ := parameter.Value.(string)
	key, _ := strings.CutPrefix(name, EventAttributePrefix)
	if key == name {
		return ""
	}
	return key
}

// Limits of an event class, the platform's own.
const (
	EventClassIDMax         = 64
	EventSeverityMax        = 16
	EventHandlingNoteMax    = 500
	EventHandlingsMax       = 10
	EventEscalationHoursMax = 720
	eventSectionTitle       = "Event"
	eventSubjectRelationID  = "_subject"
)

// ObjectTypeEvent is the ### Event section of an event class: the configuration of the event kind.
type ObjectTypeEvent struct {
	Source       string  `yaml:"source"`
	Subject      string  `yaml:"subject"`
	Severity     string  `yaml:"severity,omitempty"`
	MergeHours   float64 `yaml:"merge_hours,omitempty"`
	HandlingNote string  `yaml:"handling_note,omitempty"`
	// Handlings are the action types that handle an event of the class, each at most once.
	Handlings []EventHandling `yaml:"handlings,omitempty"`
	// Escalation is what the platform does about an event still open some hours after it opened.
	Escalation *EventEscalation `yaml:"escalation,omitempty"`
}

// EventHandling is an action type that handles the events of a class, and how.
type EventHandling struct {
	ActionTypeID string `yaml:"action_type_id"`
	Mode         string `yaml:"mode"`
	// Parameters gives inputs of the action type a value, by the input's name. Run by itself, the
	// action needs each of its inputs given here; suggested, these are the values offered.
	Parameters map[string]EventHandlingParameter `yaml:"parameters,omitempty"`
}

// EventEscalation is what the platform does about an event of the class that has not ended
// AfterHours after it opened: it changes the event's severity to Severity, and runs Action on the
// object the event is about. It does so once for an event, and at least one of the two is given.
type EventEscalation struct {
	AfterHours float64                `yaml:"after_hours"`
	Severity   string                 `yaml:"severity,omitempty"`
	Action     *EventEscalationAction `yaml:"action,omitempty"`
}

// EventEscalationAction is the action type an escalation runs by itself, with every input given.
type EventEscalationAction struct {
	ActionTypeID string                            `yaml:"action_type_id"`
	Parameters   map[string]EventHandlingParameter `yaml:"parameters,omitempty"`
}

// EventActionUse is one use an event class makes of an action type: one of its handlings, or the
// action of its escalation.
type EventActionUse struct {
	// Field is where the class names the action type, such as handlings[1] or escalation.action.
	Field        string
	ActionTypeID string
	Parameters   map[string]EventHandlingParameter
	// ByItself says the platform runs the action type with nobody there: each input needs a value.
	ByItself bool
}

// Via is how a reference from the class to the action type is named: handlings or escalation.
func (use EventActionUse) Via() string {
	if strings.HasPrefix(use.Field, "escalation") {
		return "escalation"
	}
	return "handlings"
}

// ActionUses are the uses the class makes of action types, its handlings first.
func (event *ObjectTypeEvent) ActionUses() []EventActionUse {
	if event == nil {
		return nil
	}
	uses := make([]EventActionUse, 0, len(event.Handlings)+1)
	for i, handling := range event.Handlings {
		uses = append(uses, EventActionUse{
			Field: fmt.Sprintf("handlings[%d]", i), ActionTypeID: handling.ActionTypeID,
			Parameters: handling.Parameters, ByItself: handling.Mode == EventHandlingAuto,
		})
	}
	if event.Escalation != nil && event.Escalation.Action != nil {
		uses = append(uses, EventActionUse{
			Field: "escalation.action", ActionTypeID: event.Escalation.Action.ActionTypeID,
			Parameters: event.Escalation.Action.Parameters, ByItself: true,
		})
	}
	return uses
}

// EventHandlingParameter is the value of an input of a handling action: a constant (value_from
// const), or the property of the object the event is about that value names (value_from property).
type EventHandlingParameter struct {
	ValueFrom string `yaml:"value_from"`
	Value     any    `yaml:"value"`
}

// HasKind reports whether the object type lists the kind.
func (ot *BknObjectType) HasKind(kind string) bool {
	return ot != nil && containsString(ot.Kinds, kind)
}

// IsEventClass reports whether the object type is an event class.
func (ot *BknObjectType) IsEventClass() bool { return ot.HasKind(ObjectTypeKindEvent) }

// EventSubjectRelationID is the ID of the relation the platform keeps from an event class to the
// object type its events are about. A package does not carry it.
func EventSubjectRelationID(classID string) string { return classID + eventSubjectRelationID }

// parseObjectTypeKinds reads the kinds of an object type of a 2.1 or 3.0 package and the sections
// that configure them.
func parseObjectTypeKinds(obj *BknObjectType, fm rawFrontmatter, sections map[string]string) error {
	kinds, err := parseKindsNode(fm.values["kinds"])
	if err != nil {
		return err
	}
	obj.Kinds = kinds
	section, hasSection := sections[eventSectionTitle]
	switch {
	case obj.IsEventClass() && !hasSection:
		return specErrorf("object type %s lists the event kind; write its configuration in \"### Event\"", obj.ID)
	case !obj.IsEventClass() && hasSection:
		return specErrorf("section \"### Event\" configures the event kind; list it in the frontmatter as kinds: [event]")
	case !hasSection:
		return nil
	}
	event, err := parseEventSection(section)
	if err != nil {
		return err
	}
	obj.Event = event
	return ValidateEventClass(obj)
}

func parseKindsNode(node *yaml.Node) ([]string, error) {
	if node == nil {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, specErrorf("frontmatter kinds must be a list, such as [event]")
	}
	kinds := make([]string, 0, len(node.Content))
	for _, item := range node.Content {
		kind := strings.TrimSpace(item.Value)
		switch {
		case item.Kind != yaml.ScalarNode || item.Tag == "!!null":
			return nil, specErrorf("frontmatter kinds must list kinds, such as [event]")
		case !containsString(objectTypeKinds, kind):
			return nil, specErrorf("frontmatter kinds lists %q; the kinds are %s", kind, strings.Join(objectTypeKinds, ", "))
		case containsString(kinds, kind):
			return nil, specErrorf("frontmatter kinds lists %q more than once", kind)
		}
		kinds = append(kinds, kind)
	}
	return kinds, nil
}

// parseEventSection reads the yaml block of ### Event: the configuration under the single key event.
func parseEventSection(section string) (*ObjectTypeEvent, error) {
	content := scanContent(section)
	if len(content.blocks) == 0 {
		return nil, specErrorf("section \"### Event\" holds no yaml code block; write the configuration under event: in a ```yaml block")
	}
	var payload struct {
		Event *eventSection `yaml:"event"`
	}
	decoder := yaml.NewDecoder(strings.NewReader(content.blocks[0].body))
	decoder.KnownFields(true)
	if err := decoder.Decode(&payload); err != nil {
		return nil, specErrorf("section \"### Event\" is invalid: %v", err)
	}
	if payload.Event == nil {
		return nil, specErrorf("section \"### Event\" must hold the configuration under the single key event:")
	}
	event := &payload.Event.ObjectTypeEvent
	if legacy := payload.Event.HandlingAction; legacy != nil {
		if len(event.Handlings) > 0 {
			return nil, specErrorf("section \"### Event\" writes both handling_action and handlings; write the handlings only")
		}
		event.Handlings = []EventHandling{*legacy}
	}
	TrimEvent(event)
	return event, nil
}

// eventSection is ### Event as written. A package of 0.2.2 before handlings were a list names a
// single handling_action, which is read as the only handling.
type eventSection struct {
	ObjectTypeEvent `yaml:",inline"`
	HandlingAction  *EventHandling `yaml:"handling_action,omitempty"`
}

// TrimEvent trims what an event class's configuration names: its source, subject, severity, note,
// and the action types, modes and bound inputs of its handlings and escalation.
func TrimEvent(event *ObjectTypeEvent) {
	event.Source = strings.TrimSpace(event.Source)
	event.Subject = strings.TrimSpace(event.Subject)
	event.Severity = strings.TrimSpace(event.Severity)
	event.HandlingNote = strings.TrimSpace(event.HandlingNote)
	for i := range event.Handlings {
		handling := &event.Handlings[i]
		handling.ActionTypeID = strings.TrimSpace(handling.ActionTypeID)
		handling.Mode = strings.TrimSpace(handling.Mode)
		handling.Parameters = TrimHandlingParameters(handling.Parameters)
	}
	if escalation := event.Escalation; escalation != nil {
		escalation.Severity = strings.TrimSpace(escalation.Severity)
		if action := escalation.Action; action != nil {
			action.ActionTypeID = strings.TrimSpace(action.ActionTypeID)
			action.Parameters = TrimHandlingParameters(action.Parameters)
		}
	}
}

// ValidateEventClass checks an event class's configuration on its own. The platform checks the
// same on every save; whether the subject exists is a matter of the network (ValidateNetwork).
func ValidateEventClass(ot *BknObjectType) error {
	if !ot.IsEventClass() {
		if ot != nil && ot.Event != nil {
			return specErrorf("object type %s has an event configuration but does not list the event kind", ot.ID)
		}
		return nil
	}
	event := ot.Event
	switch {
	case event == nil:
		return specErrorf("object type %s lists the event kind; write its configuration in \"### Event\"", ot.ID)
	case utf8.RuneCountInString(ot.ID) > EventClassIDMax:
		return specErrorf("the id of event class %s exceeds %d characters", ot.ID, EventClassIDMax)
	case event.Source != EventSourceRule && event.Source != EventSourceReport:
		return specErrorf("event class %s: event.source must be %s or %s", ot.ID, EventSourceRule, EventSourceReport)
	case event.Subject == "":
		return specErrorf("event class %s: event.subject is required: the object type the events are about", ot.ID)
	case event.Subject == ot.ID:
		return specErrorf("event class %s cannot be its own subject", ot.ID)
	case utf8.RuneCountInString(event.Severity) > EventSeverityMax:
		return specErrorf("event class %s: event.severity exceeds %d characters", ot.ID, EventSeverityMax)
	case event.MergeHours < 0 || math.IsNaN(event.MergeHours) || math.IsInf(event.MergeHours, 0):
		return specErrorf("event class %s: event.merge_hours must be a non-negative number", ot.ID)
	case utf8.RuneCountInString(event.HandlingNote) > EventHandlingNoteMax:
		return specErrorf("event class %s: event.handling_note exceeds %d characters", ot.ID, EventHandlingNoteMax)
	}
	if problem := EventActionProblem(event); problem != "" {
		return specErrorf("event class %s: %s", ot.ID, problem)
	}
	return nil
}

// EventActionProblem says what is wrong with the handlings and the escalation of an event class
// on their own, or "" when nothing is. Whether each action type can handle the class's events is
// a matter of the network (EventActionRefusal).
func EventActionProblem(event *ObjectTypeEvent) string {
	if len(event.Handlings) > EventHandlingsMax {
		return fmt.Sprintf("event.handlings has %d entries; a class has at most %d", len(event.Handlings), EventHandlingsMax)
	}
	named := make(map[string]int, len(event.Handlings))
	for i, handling := range event.Handlings {
		field := fmt.Sprintf("event.handlings[%d]", i)
		switch {
		case handling.ActionTypeID == "":
			return field + ".action_type_id is required: the action type that handles the events"
		case handling.Mode != EventHandlingAuto && handling.Mode != EventHandlingSuggest:
			return fmt.Sprintf("%s.mode must be %s or %s", field, EventHandlingAuto, EventHandlingSuggest)
		case handling.Mode == EventHandlingAuto && event.Source != EventSourceRule:
			return fmt.Sprintf("%s: only a class whose source is rule runs a handling by itself; use mode %s",
				field, EventHandlingSuggest)
		}
		if first, seen := named[handling.ActionTypeID]; seen {
			return fmt.Sprintf("%s names action type %q, which event.handlings[%d] names: a class handles its events with an action type once",
				field, handling.ActionTypeID, first)
		}
		named[handling.ActionTypeID] = i
		if problem := HandlingParameterProblem(handling.Parameters); problem != "" {
			return field + ".parameters: " + problem
		}
	}
	escalation := event.Escalation
	if escalation == nil {
		return ""
	}
	switch hours := escalation.AfterHours; {
	case math.IsNaN(hours) || math.IsInf(hours, 0) || hours <= 0 || hours > EventEscalationHoursMax:
		return fmt.Sprintf("event.escalation.after_hours must be more than 0 and at most %d", EventEscalationHoursMax)
	case utf8.RuneCountInString(escalation.Severity) > EventSeverityMax:
		return fmt.Sprintf("event.escalation.severity exceeds %d characters", EventSeverityMax)
	case escalation.Severity == "" && escalation.Action == nil:
		return "event.escalation changes the severity, runs an action type, or both: give severity or action"
	case escalation.Action == nil:
		return ""
	case event.Source != EventSourceRule:
		return "event.escalation.action: a reported event has no identity of its object to run an action type on; " +
			"the escalation of a class whose source is report only changes the severity"
	case escalation.Action.ActionTypeID == "":
		return "event.escalation.action.action_type_id is required: the action type the escalation runs"
	}
	if problem := HandlingParameterProblem(escalation.Action.Parameters); problem != "" {
		return "event.escalation.action.parameters: " + problem
	}
	return ""
}

// TrimHandlingParameters trims the names of bound inputs, where their values are from and the
// properties and event values they name.
func TrimHandlingParameters(parameters map[string]EventHandlingParameter) map[string]EventHandlingParameter {
	if len(parameters) == 0 {
		return nil
	}
	trimmed := make(map[string]EventHandlingParameter, len(parameters))
	for name, parameter := range parameters {
		parameter.ValueFrom = strings.TrimSpace(parameter.ValueFrom)
		if name, ok := parameter.Value.(string); ok && (parameter.ValueFrom == EventHandlingFromProperty || parameter.ValueFrom == EventHandlingFromEvent) {
			parameter.Value = strings.TrimSpace(name)
		}
		trimmed[strings.TrimSpace(name)] = parameter
	}
	return trimmed
}

// HandlingParameterProblem says what is wrong with the bound inputs of a handling action on their
// own, or "" when nothing is: each names an input, says where its value is from, and has one.
func HandlingParameterProblem(parameters map[string]EventHandlingParameter) string {
	for _, name := range sortedParameterNames(parameters) {
		parameter := parameters[name]
		switch {
		case name == "":
			return "an input needs its name"
		case parameter.ValueFrom != EventHandlingFromConst && parameter.ValueFrom != EventHandlingFromProperty &&
			parameter.ValueFrom != EventHandlingFromEvent:
			return fmt.Sprintf("value_from of input %s must be %s, %s or %s", name, EventHandlingFromConst, EventHandlingFromProperty, EventHandlingFromEvent)
		case parameter.ValueFrom == EventHandlingFromConst && parameter.Value == nil:
			return fmt.Sprintf("input %s needs a value", name)
		case parameter.ValueFrom == EventHandlingFromProperty:
			if property, _ := parameter.Value.(string); property == "" {
				return fmt.Sprintf("input %s needs the name of the property it takes", name)
			}
		case parameter.ValueFrom == EventHandlingFromEvent:
			value, _ := parameter.Value.(string)
			if value == "" {
				return fmt.Sprintf("input %s needs the name of the event field it takes", name)
			}
			if problem := EventValueProblem(value); problem != "" {
				return fmt.Sprintf("input %s %s", name, problem)
			}
		}
	}
	return ""
}

func sortedParameterNames(parameters map[string]EventHandlingParameter) []string {
	names := make([]string, 0, len(parameters))
	for name := range parameters {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ActionActsOn names the object type an action type acts on: the object type it binds, or, for a
// tool action type, which binds none, the object type of its condition. "" when it acts on none.
func ActionActsOn(boundObject, conditionObject string) string {
	if bound := strings.TrimSpace(boundObject); bound != "" {
		return bound
	}
	return strings.TrimSpace(conditionObject)
}

// ActsOn names the object type the action type acts on (ActionActsOn).
func (at *BknActionType) ActsOn() string {
	if at == nil {
		return ""
	}
	conditionObject := ""
	if at.TriggerCondition != nil {
		conditionObject = at.TriggerCondition.ObjectTypeID
	}
	return ActionActsOn(at.BoundObject, conditionObject)
}

// OnlyNamesObjectType reports whether a condition names the object type it applies to and nothing
// else: a tool action type with it acts on that object type, with no further limit.
func (cfg *ActionCondCfg) OnlyNamesObjectType() bool {
	return cfg != nil && strings.TrimSpace(cfg.ObjectTypeID) != "" && strings.TrimSpace(cfg.Operation) == "" &&
		strings.TrimSpace(cfg.Field) == "" && len(cfg.SubConds) == 0 && strings.TrimSpace(cfg.ValueFrom) == "" && cfg.Value == nil
}

// HandlingPropertyNames are the properties of an object type a bound input of a handling action
// can take: its data properties, and its logic properties that need no input from a caller, since
// nobody gives one when an event is handled.
func HandlingPropertyNames(ot *BknObjectType) []string {
	names := make([]string, 0, len(ot.DataProperties)+len(ot.LogicProperties))
	for _, property := range ot.DataProperties {
		names = append(names, property.Name)
	}
	for _, property := range ot.LogicProperties {
		if property != nil && !LogicPropertyAsksForInput(property.Parameters) {
			names = append(names, property.Name)
		}
	}
	return names
}

// LogicPropertyAsksForInput reports whether a logic property takes a parameter from its caller.
func LogicPropertyAsksForInput(parameters []Parameter) bool {
	for _, parameter := range parameters {
		if strings.EqualFold(strings.TrimSpace(parameter.ValueFrom), "input") {
			return true
		}
	}
	return false
}

// EventActionRefusal says why an action type cannot be used as the class uses it, or "" when it
// can. The action type must act on the class's subject (ActionActsOn) and must not record events;
// one the platform runs by itself has each of its inputs given, since nobody is there to give them.
func EventActionRefusal(subject string, use EventActionUse, actsOn string, recordsEvents bool, inputs []string) string {
	switch {
	case recordsEvents:
		return fmt.Sprintf("%s: action type %q records events; an action type that handles events acts on the subject", use.Field, use.ActionTypeID)
	case actsOn == "":
		return fmt.Sprintf("%s: action type %q acts on no object type; the events are about %q: "+
			"bind it to %q, or, for a tool action type, give it a condition on %q", use.Field, use.ActionTypeID, subject, subject, subject)
	case actsOn != subject:
		return fmt.Sprintf("%s: action type %q acts on %q; the events are about %q", use.Field, use.ActionTypeID, actsOn, subject)
	}
	asked := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		asked[input] = true
	}
	for _, name := range sortedParameterNames(use.Parameters) {
		if !asked[name] {
			return fmt.Sprintf("%s: action type %q asks for no input %q; only its inputs take a value here", use.Field, use.ActionTypeID, name)
		}
	}
	if use.ByItself {
		var missing []string
		for _, input := range inputs {
			if _, ok := use.Parameters[input]; !ok {
				missing = append(missing, input)
			}
		}
		if len(missing) > 0 {
			return fmt.Sprintf("%s: action type %q asks for input (%s), which nobody gives when it runs by itself: "+
				"give each a constant, a property of the object or a value of the event", use.Field, use.ActionTypeID, strings.Join(missing, ", "))
		}
	}
	return ""
}

// EventActionPropertyRefusal says which bound input of the use takes a property the subject does
// not have, or "" when none does.
func EventActionPropertyRefusal(subject string, use EventActionUse, properties []string) string {
	have := make(map[string]bool, len(properties))
	for _, property := range properties {
		have[property] = true
	}
	for _, name := range sortedParameterNames(use.Parameters) {
		parameter := use.Parameters[name]
		if parameter.ValueFrom != EventHandlingFromProperty {
			continue
		}
		if property, _ := parameter.Value.(string); !have[property] {
			return fmt.Sprintf("%s: input %q takes property %q, which %q does not have", use.Field, name, property, subject)
		}
	}
	return ""
}

// EventAttributeRefusal says which bound input of the use takes a hit attribute that the rule of
// the class does not record, or "" when none does. recorded are the keys the rule records, known
// before it runs only for a metric rule (MetricEventAttributes).
func EventAttributeRefusal(use EventActionUse, recorded []string) string {
	for _, name := range sortedParameterNames(use.Parameters) {
		key := EventAttributeKey(use.Parameters[name])
		if key != "" && !slices.Contains(recorded, key) {
			return fmt.Sprintf("%s: input %q takes attribute %q, which the rule of the class does not record; it records %s",
				use.Field, name, key, strings.Join(recorded, ", "))
		}
	}
	return ""
}

// HasEventClasses reports whether the network has an event class, which a package carries from
// 2.1 on.
func HasEventClasses(doc *BknNetwork) bool {
	for _, ot := range doc.ObjectTypes {
		if ot.IsEventClass() {
			return true
		}
	}
	return false
}

// kindsField is the kinds frontmatter field, or nothing for a plain object type. The 2.1 writer
// writes it too.
func kindsField(kinds []string) []frontmatterField {
	if len(kinds) == 0 {
		return nil
	}
	field := listField("kinds", kinds)
	field.legacy = true
	return []frontmatterField{field}
}

// writeEvent writes the ### Event section of an event class.
func writeEvent(sb *strings.Builder, ot *BknObjectType) {
	if !ot.IsEventClass() || ot.Event == nil {
		return
	}
	config := &yaml.Node{Kind: yaml.MappingNode}
	add := func(key string, value *yaml.Node) { config.Content = append(config.Content, strNode(key), value) }
	add("source", strNode(ot.Event.Source))
	add("subject", strNode(ot.Event.Subject))
	if ot.Event.Severity != "" {
		add("severity", strNode(ot.Event.Severity))
	}
	if ot.Event.MergeHours != 0 {
		add("merge_hours", hoursNode(ot.Event.MergeHours))
	}
	if ot.Event.HandlingNote != "" {
		add("handling_note", strNode(ot.Event.HandlingNote))
	}
	if len(ot.Event.Handlings) > 0 {
		handlings := &yaml.Node{Kind: yaml.SequenceNode}
		for _, handling := range ot.Event.Handlings {
			node := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
				strNode("action_type_id"), strNode(handling.ActionTypeID), strNode("mode"), strNode(handling.Mode),
			}}
			if parameters := parametersNode(handling.Parameters); parameters != nil {
				node.Content = append(node.Content, strNode("parameters"), parameters)
			}
			handlings.Content = append(handlings.Content, node)
		}
		add("handlings", handlings)
	}
	if escalation := ot.Event.Escalation; escalation != nil {
		node := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{strNode("after_hours"), hoursNode(escalation.AfterHours)}}
		if escalation.Severity != "" {
			node.Content = append(node.Content, strNode("severity"), strNode(escalation.Severity))
		}
		if action := escalation.Action; action != nil {
			actionNode := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{strNode("action_type_id"), strNode(action.ActionTypeID)}}
			if parameters := parametersNode(action.Parameters); parameters != nil {
				actionNode.Content = append(actionNode.Content, strNode("parameters"), parameters)
			}
			node.Content = append(node.Content, strNode("action"), actionNode)
		}
		add("escalation", node)
	}
	root := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{strNode("event"), config}}
	_, _ = fmt.Fprintf(sb, "### Event\n\n%s\n", encodeYAMLBlock(root))
}

// parametersNode writes the bound inputs of an action type by name, or nothing when it has none.
func parametersNode(parameters map[string]EventHandlingParameter) *yaml.Node {
	if len(parameters) == 0 {
		return nil
	}
	node := &yaml.Node{Kind: yaml.MappingNode}
	for _, name := range sortedParameterNames(parameters) {
		parameter := parameters[name]
		value := &yaml.Node{}
		if err := value.Encode(parameter.Value); err != nil {
			value = strNode(fmt.Sprint(parameter.Value))
		}
		node.Content = append(node.Content, strNode(name), &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			strNode("value_from"), strNode(parameter.ValueFrom), strNode("value"), value,
		}})
	}
	return node
}

// hoursNode writes hours as people write them: 24, not 24.0.
func hoursNode(hours float64) *yaml.Node {
	if hours == math.Trunc(hours) && math.Abs(hours) < 1<<53 {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprintf("%d", int64(hours))}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: fmt.Sprintf("%g", hours)}
}
