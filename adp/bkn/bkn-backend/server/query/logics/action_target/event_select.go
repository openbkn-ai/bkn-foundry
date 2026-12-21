// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package action_target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

// Selector selects the targets of a record-event action: the objects of its bound object type
// that meet its rule at a check, read as the account in the context. The condition is read by the
// object query, a Cypher query by bkn-backend, a function by the execution factory and a metric
// by the object metric runtime, so the account's permissions and row filters apply as they do
// everywhere else.
type Selector struct {
	Models  interfaces.OntologyManagerAccess
	Objects interfaces.ObjectTypeService
	Queries interfaces.QueryAuthorizationService
	Rules   interfaces.EventRuleAccess
	Tools   interfaces.AgentOperatorAccess
	Metrics interfaces.ObjectMetricQueryServiceV1
	// Limit is the most targets one check selects; a selection past it is cut and marked.
	Limit int
}

// EventTarget is one object a check selected: its hit for the ledger, and its identity for the
// execution record.
type EventTarget struct {
	interfaces.EventHit
	Identity map[string]any
}

// Selection is what one check found. Covered, when not nil, names the only objects the check
// read: the selection was cut, or some metric groups had no value to judge.
type Selection struct {
	Subject          *interfaces.ObjectType
	Targets          []EventTarget
	Covered          []string
	Limited          bool
	RowFilterApplied *bool
	// Columns are the attributes in the order the source returns them: an event keeps the first
	// EventAttributesMax of them. Attributes it does not list come after, by name.
	Columns []string
	// Clipped is what the ledger's limits cut from the hits.
	Clipped interfaces.EventClipped
	// Message explains a check that read less than every object, for the check record.
	Message string
}

// SelectionError is a selection that failed: the check cannot decide anything. Unavailable says
// a dependency could not answer for now, such as the network's proxy still catching up with the
// last change: the same rule may select a moment later, so the rule is not at fault.
type SelectionError struct {
	Reason      string
	Unavailable bool
}

func (e *SelectionError) Error() string { return e.Reason }

func selectionFailed(format string, args ...any) error {
	return &SelectionError{Reason: fmt.Sprintf(format, args...)}
}

// dependencyFailed is a selection that failed because a dependency refused or could not answer:
// what the selection was doing, then what the dependency said.
func dependencyFailed(err error, format string, args ...any) error {
	return &SelectionError{Reason: fmt.Sprintf(format, args...) + ": " + DependencyReason(err),
		Unavailable: dependencyUnavailable(err)}
}

// dependencyUnavailable reports whether a dependency could not answer for now: it answered 502, 503
// or 504, could not be reached, or did not answer in time. None of these says the rule is wrong.
func dependencyUnavailable(err error) bool {
	if errors.Is(err, interfaces.ErrDependencyUnavailable) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// A refused connection, a reset or a timeout on the way: no answer came back.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.HTTPCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// DependencyReason writes a dependency's refusal as its code and what it said, not as the raw
// JSON of the error.
func DependencyReason(err error) string {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		return err.Error()
	}
	parts := []string{httpErr.ErrorCode}
	if httpErr.Description != "" {
		parts = append(parts, httpErr.Description)
	}
	if httpErr.ErrorDetails != nil {
		if text := interfaces.AttributeText(httpErr.ErrorDetails); text != "" && text != "null" && text != `""` {
			parts = append(parts, text)
		}
	}
	return fmt.Sprintf("%s (HTTP %d)", strings.Join(parts, ": "), httpErr.HTTPCode)
}

// Select runs the rule of a record-event action at the check, on a branch of the network.
func (s *Selector) Select(ctx context.Context, knID, branch string, action *interfaces.ActionType,
	clock CheckClock) (*Selection, error) {
	if err := ValidateDefinition(action); err != nil {
		return nil, &SelectionError{Reason: err.Error()}
	}
	if action.OperationConfig.Type != interfaces.ActionOperationEvent {
		return nil, selectionFailed("only a record-event action selects its targets")
	}
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	subject, exists, err := s.Models.GetObjectType(ctx, knID, branch, action.ObjectTypeID)
	if err != nil {
		return nil, dependencyFailed(err, "read object type %s", action.ObjectTypeID)
	}
	if !exists {
		return nil, selectionFailed("the bound object type %s does not exist", action.ObjectTypeID)
	}
	if len(subject.PrimaryKeys) == 0 {
		return nil, selectionFailed("object type %s has no primary key to name its objects by", subject.OTID)
	}
	limit := min(max(s.Limit, 1), interfaces.EventRuleHitsMax)

	var selection *Selection
	targets := action.OperationConfig.Targets
	switch {
	case targets == nil:
		selection, err = s.byCondition(ctx, knID, branch, action.Condition, &subject, clock, limit)
	case targets.Cypher != nil:
		selection, err = s.byCypher(ctx, knID, branch, targets.Cypher, &subject, clock)
	case targets.Function != nil:
		selection, err = s.byFunction(ctx, targets.Function, &subject, clock)
	default:
		selection, err = s.byMetric(ctx, knID, branch, targets.Metric, &subject, clock)
	}
	if err != nil {
		return nil, err
	}
	selection.Subject = &subject
	s.finish(ctx, knID, branch, selection, limit)
	return selection, nil
}

// finish keeps what the ledger takes: the first hit of each key, at most limit hits, names and
// attributes clipped to the ledger's sizes. A cut selection covers only the hits it kept, and what
// the sizes cut is reported in Clipped and the message.
func (s *Selector) finish(ctx context.Context, knID, branch string, selection *Selection, limit int) {
	kept := make([]EventTarget, 0, min(len(selection.Targets), limit))
	seen := make(map[string]bool, len(selection.Targets))
	dropped := 0
	for _, target := range selection.Targets {
		switch {
		case target.Key == "" || seen[target.Key]:
			continue
		case utf8.RuneCountInString(target.Key) > interfaces.EventKeyMax:
			dropped++
			continue
		}
		if len(kept) == limit {
			selection.Limited = true
			break
		}
		seen[target.Key] = true
		kept = append(kept, target)
	}
	selection.Targets = kept
	if selection.Limited {
		selection.Covered = make([]string, 0, len(kept))
		for _, target := range kept {
			selection.Covered = append(selection.Covered, target.Key)
		}
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("the selection was truncated at %d objects; only they were judged", len(kept)))
	}
	if dropped > 0 {
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("%d objects had keys longer than %d characters and were left out", dropped, interfaces.EventKeyMax))
	}
	s.fillNames(ctx, knID, branch, selection)
	clipped := interfaces.EventClipped{Keys: dropped}
	var leftOut, cut nameList
	for index := range selection.Targets {
		target := &selection.Targets[index]
		if target.Name == "" {
			target.Name = target.Key
		}
		if name := clip(target.Name, interfaces.EventNameMax); name != target.Name {
			target.Name = name
			clipped.Names++
		}
		var left, values []string
		target.Attributes, left, values = clipAttributes(target.Attributes, selection.Columns)
		leftOut.add(left)
		cut.add(values)
		if target.Detail != nil {
			if encoded, err := json.Marshal(target.Detail); err != nil || len(encoded) > interfaces.EventDetailMaxBytes {
				target.Detail = nil
				clipped.Details++
			}
		}
	}
	clipped.Attributes, clipped.Values = leftOut.names, cut.names
	selection.Clipped = clipped
	if clipped.Names > 0 {
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("%d names were cut to %d characters", clipped.Names, interfaces.EventNameMax))
	}
	if len(leftOut.seen) > 0 {
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("%d attributes were left out: an event keeps the first %d, each named in at most %d characters",
			len(leftOut.seen), interfaces.EventAttributesMax, interfaces.EventAttributeNameMax))
	}
	if len(cut.seen) > 0 {
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("values of %d attributes were cut to %d characters", len(cut.seen), interfaces.EventAttributeKeyMax))
	}
	if clipped.Details > 0 {
		selection.Message = joinMessage(selection.Message, fmt.Sprintf("%d details larger than %d bytes were left out", clipped.Details, interfaces.EventDetailMaxBytes))
	}
	if selection.RowFilterApplied != nil && *selection.RowFilterApplied {
		selection.Message = joinMessage(selection.Message, "a row filter narrowed what the executor reads of "+selection.Subject.OTID)
	}
}

func joinMessage(message, more string) string {
	if message == "" {
		return more
	}
	return message + "; " + more
}

func clip(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	return string([]rune(text)[:max])
}

// clipAttributes keeps at most the ledger's number of attributes, the first in order, each
// clipped. It names the attributes it left out and those whose value it cut; an attribute without
// a name is left out unnamed.
func clipAttributes(attributes map[string]interfaces.EventAttribute, order []string) (
	clipped map[string]interfaces.EventAttribute, leftOut, cut []string) {
	clipped = make(map[string]interfaces.EventAttribute, min(len(attributes), interfaces.EventAttributesMax))
	for _, name := range attributeOrder(attributes, order) {
		switch {
		case name == "":
			continue
		case utf8.RuneCountInString(name) > interfaces.EventAttributeNameMax || len(clipped) == interfaces.EventAttributesMax:
			leftOut = append(leftOut, name)
			continue
		}
		attribute := attributes[name]
		kept := interfaces.EventAttribute{
			Key:   clip(attribute.Key, interfaces.EventAttributeKeyMax),
			Label: clip(attribute.Label, interfaces.EventAttributeLabelMax),
		}
		if kept != attribute {
			cut = append(cut, name)
		}
		clipped[name] = kept
	}
	return clipped, leftOut, cut
}

// nameList collects distinct names in the order they come, listing at most EventAttributesMax of
// them.
type nameList struct {
	names []string
	seen  map[string]bool
}

func (l *nameList) add(names []string) {
	for _, name := range names {
		if l.seen[name] {
			continue
		}
		if l.seen == nil {
			l.seen = map[string]bool{}
		}
		l.seen[name] = true
		if len(l.names) < interfaces.EventAttributesMax {
			l.names = append(l.names, name)
		}
	}
}

// attributeOrder lists the names of attributes in order, then those order does not list, by name.
func attributeOrder(attributes map[string]interfaces.EventAttribute, order []string) []string {
	names := make([]string, 0, len(attributes))
	listed := make(map[string]bool, len(order))
	for _, name := range order {
		if _, exists := attributes[name]; exists && !listed[name] {
			listed[name] = true
			names = append(names, name)
		}
	}
	rest := make([]string, 0, len(attributes)-len(names))
	for name := range attributes {
		if !listed[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(names, rest...)
}

func textAttribute(value any) interfaces.EventAttribute {
	text := interfaces.AttributeText(value)
	return interfaces.EventAttribute{Key: text, Label: text}
}

// nameLookupBatch is how many objects one name lookup reads.
const nameLookupBatch = 1000

// fillNames names the targets that have no name by their object's display property. A lookup
// that fails leaves them named by their key.
func (s *Selector) fillNames(ctx context.Context, knID, branch string, selection *Selection) {
	subject := selection.Subject
	if subject.DisplayKey == "" || s.Objects == nil {
		return
	}
	missing := map[string][]int{}
	identities := []map[string]any{}
	for index, target := range selection.Targets {
		if target.Name != "" || len(target.Identity) == 0 {
			continue
		}
		if _, known := missing[target.Key]; !known {
			identities = append(identities, target.Identity)
		}
		missing[target.Key] = append(missing[target.Key], index)
	}
	if len(identities) == 0 {
		return
	}
	if s.Queries != nil {
		if err := s.Queries.AuthorizeObjectTypeQuery(ctx, knID, branch, subject.OTID); err != nil {
			return
		}
	}
	properties := append(append([]string(nil), subject.PrimaryKeys...), subject.DisplayKey)
	for start := 0; start < len(identities); start += nameLookupBatch {
		batch := identities[start:min(start+nameLookupBatch, len(identities))]
		objects, err := s.Objects.ScanObjectsByObjectTypeID(ctx, &interfaces.ObjectQueryBaseOnObjectType{
			KNID: knID, Branch: branch, ObjectTypeID: subject.OTID,
			ActualCondition:       identitiesCondition(subject, batch),
			Properties:            properties,
			CommonQueryParameters: interfaces.CommonQueryParameters{RequiredFullProperties: subject.PrimaryKeys},
		}, len(batch))
		if err != nil {
			return
		}
		for _, data := range objects.Datas {
			identity, _ := data[interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY].(map[string]any)
			name, ok := interfaces.ScalarText(data[interfaces.SYSTEM_PROPERTY_DISPLAY])
			if !ok || name == "" {
				continue
			}
			for _, index := range missing[interfaces.TargetIdentityKey(identity)] {
				selection.Targets[index].Name = name
			}
		}
	}
}

// identitiesCondition matches the objects of the identities: by in on a single primary key.
func identitiesCondition(subject *interfaces.ObjectType, identities []map[string]any) *cond.CondCfg {
	if len(subject.PrimaryKeys) == 1 {
		key := subject.PrimaryKeys[0]
		values := make([]any, 0, len(identities))
		for _, identity := range identities {
			values = append(values, identity[key])
		}
		return &cond.CondCfg{Name: key, Operation: cond.OperationIn, ValueFrom: cond.ValueFrom_Const, Value: values}
	}
	return logics.BuildInstanceIdentitiesCondition(identities)
}

// identityOfKey is the identity of the subject's object whose key is key, each key value of the
// type of its property; nil when the key does not name one.
func identityOfKey(subject *interfaces.ObjectType, key string) map[string]any {
	if len(subject.PrimaryKeys) == 1 {
		name := subject.PrimaryKeys[0]
		return map[string]any{name: typedKeyValue(subject, name, key)}
	}
	decoder := json.NewDecoder(strings.NewReader(key))
	decoder.UseNumber()
	var identity map[string]any
	if decoder.Decode(&identity) != nil || len(identity) != len(subject.PrimaryKeys) {
		return nil
	}
	for _, name := range subject.PrimaryKeys {
		if identity[name] == nil {
			return nil
		}
	}
	return identity
}

// typedKeyValue writes a key value read as text with the type of its property.
func typedKeyValue(subject *interfaces.ObjectType, property, text string) any {
	for _, field := range subject.DataProperties {
		if field.Name != property {
			continue
		}
		switch schemaForType(field.Type)["type"] {
		case "integer", "number":
			var number json.Number
			if json.Unmarshal([]byte(text), &number) == nil {
				return number
			}
		case "boolean":
			switch text {
			case "true":
				return true
			case "false":
				return false
			}
		}
	}
	return text
}

// byCondition selects the objects of the bound object type that meet the condition, through the
// object query, page by page. The check time and day become constants first, and a comparison
// with another property becomes a comparison of two fields.
func (s *Selector) byCondition(ctx context.Context, knID, branch string, condition *cond.CondCfg,
	subject *interfaces.ObjectType, clock CheckClock, limit int) (*Selection, error) {
	resolved, err := resolveEventCondition(condition, clock)
	if err != nil {
		return nil, &SelectionError{Reason: err.Error()}
	}
	return s.scanByCondition(ctx, knID, branch, condition, resolved, subject, limit)
}

// scanByCondition selects the objects of subject that meet resolved, the condition as the object
// query reads it, page by page. The properties condition reads become the targets' attributes.
func (s *Selector) scanByCondition(ctx context.Context, knID, branch string, condition, resolved *cond.CondCfg,
	subject *interfaces.ObjectType, limit int) (*Selection, error) {
	if err := validateTargetCondition(condition, subject); err != nil {
		return nil, &SelectionError{Reason: err.Error()}
	}
	if s.Queries != nil {
		if err := s.Queries.AuthorizeObjectTypeQuery(ctx, knID, branch, subject.OTID); err != nil {
			return nil, dependencyFailed(err, "read %s", subject.OTID)
		}
	}
	attributes := conditionProperties(condition, subject)
	properties := append(append([]string(nil), subject.PrimaryKeys...), attributes...)
	if subject.DisplayKey != "" {
		properties = append(properties, subject.DisplayKey)
	}
	objects, err := s.Objects.ScanObjectsByObjectTypeID(ctx, &interfaces.ObjectQueryBaseOnObjectType{
		KNID: knID, Branch: branch, ObjectTypeID: subject.OTID,
		ActualCondition:       resolved,
		Properties:            dedupe(properties),
		CommonQueryParameters: interfaces.CommonQueryParameters{RequiredFullProperties: dedupe(append(append([]string(nil), subject.PrimaryKeys...), attributes...))},
	}, limit)
	if err != nil {
		return nil, dependencyFailed(err, "query %s by the condition", subject.OTID)
	}
	rowFilter := objects.RowFilterApplied
	selection := &Selection{Limited: objects.Incomplete || len(objects.Datas) > limit, RowFilterApplied: &rowFilter,
		Columns: attributes}
	for _, data := range objects.Datas {
		identity, _ := data[interfaces.SYSTEM_PROPERTY_INSTANCE_IDENTITY].(map[string]any)
		if len(identity) == 0 {
			return nil, selectionFailed("the executor cannot read the primary key of %s, so its objects cannot be told apart", subject.OTID)
		}
		target := EventTarget{Identity: identity, EventHit: interfaces.EventHit{
			Key: interfaces.TargetIdentityKey(identity), Attributes: map[string]interfaces.EventAttribute{},
		}}
		if name, ok := interfaces.ScalarText(data[interfaces.SYSTEM_PROPERTY_DISPLAY]); ok {
			target.Name = name
		}
		for _, property := range attributes {
			if value, exists := data[property]; exists && value != nil {
				target.Attributes[property] = textAttribute(value)
			}
		}
		selection.Targets = append(selection.Targets, target)
	}
	return selection, nil
}

// conditionProperties are the properties a condition reads, other than the primary keys: they
// become the attributes of the events, so an event shows why it was found.
func conditionProperties(condition *cond.CondCfg, subject *interfaces.ObjectType) []string {
	primary := make(map[string]bool, len(subject.PrimaryKeys))
	for _, key := range subject.PrimaryKeys {
		primary[key] = true
	}
	var names []string
	for _, name := range targetProperties(subject, condition, nil) {
		if !primary[name] {
			names = append(names, name)
		}
	}
	return names
}

func dedupe(names []string) []string {
	seen := make(map[string]bool, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		if name != "" && !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	return result
}

// resolveEventCondition writes the condition as the object query reads it: the check time and
// day as constants, a property reference as a comparison of two fields.
func resolveEventCondition(cfg *cond.CondCfg, clock CheckClock) (*cond.CondCfg, error) {
	if cfg == nil {
		return nil, nil
	}
	result := *cfg
	if cfg.Operation == cond.OperationAnd || cfg.Operation == cond.OperationOr {
		result.SubConds = make([]*cond.CondCfg, len(cfg.SubConds))
		for index, child := range cfg.SubConds {
			resolved, err := resolveEventCondition(child, clock)
			if err != nil {
				return nil, err
			}
			result.SubConds[index] = resolved
		}
		return &result, nil
	}
	switch cfg.ValueFrom {
	case "", cond.ValueFrom_Const:
	case interfaces.LOGIC_PARAMS_VALUE_FROM_PROP:
		if _, noValue := cond.NotRequiredValueOperationMap[cfg.Operation]; noValue {
			return nil, fmt.Errorf("condition operator %q does not accept a reference", cfg.Operation)
		}
		name, ok := cfg.Value.(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("condition property reference requires a name")
		}
		result.ValueFrom, result.Value = cond.ValueFrom_Field, name
	case interfaces.ActionValueFromCheckTime, interfaces.ActionValueFromCheckDate:
		value, err := clock.Value(cfg.ValueFrom, cfg.Value)
		if err != nil {
			return nil, fmt.Errorf("condition on %q: %w", cfg.Name, err)
		}
		result.ValueFrom, result.Value = cond.ValueFrom_Const, value
	default:
		return nil, fmt.Errorf("unsupported value_from %q in a record-event condition", cfg.ValueFrom)
	}
	return &result, nil
}
