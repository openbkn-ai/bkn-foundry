// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package action_target

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

// An action that modifies or deletes objects, or a tool action on an object type, may take the
// objects it applies to from a read-only Cypher query, or from a Cypher function of the network:
// its operation_config.targets holds the query or the function, in place of its condition. An
// execution still names its targets. The query or the function runs once for the execution, as the
// caller, with the execution's inputs; each target must be among the objects it returns.

// ApplicabilityTargets are the Cypher query or the function that give the objects an action
// other than a record-event action applies to, or nil.
func ApplicabilityTargets(action *interfaces.ActionType) *interfaces.ActionEventTargets {
	if action == nil || action.OperationConfig == nil || action.OperationConfig.Type == interfaces.ActionOperationEvent {
		return nil
	}
	return action.OperationConfig.Targets
}

// The bounds bkn-backend sets when it saves an applicability query or function
// (interfaces/action_event.go); a trial keeps to them as well.
const (
	applicabilityQueryMax     = 16 << 10
	applicabilityParameterMax = 32
)

var applicabilityParameterName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// validateApplicabilityDefinition checks the targets of an action that is not a record-event
// action: a Cypher query or a function, in place of the condition of an action on existing
// objects. It makes the checks bkn-backend makes when it saves them, so a trial refuses what
// saving would.
func validateApplicabilityDefinition(action *interfaces.ActionType) error {
	cfg := action.OperationConfig
	targets := cfg.Targets
	if targets.Metric != nil || (targets.Cypher == nil) == (targets.Function == nil) {
		return fmt.Errorf("operation_config.targets of an action that is not a record-event action holds either cypher or function")
	}
	switch {
	case cfg.Type == "object" && (action.ActionType == "modify" || action.ActionType == "delete"):
		if action.Condition != nil {
			return fmt.Errorf("an action whose operation_config.targets give the objects it applies to has no condition")
		}
	case cfg.Type == "tool":
		if action.Condition == nil || action.Condition.ObjectTypeID == "" || ConditionClauses(action.Condition) != nil {
			return fmt.Errorf("a tool action with operation_config.targets names its object type in a condition without clauses")
		}
	default:
		return fmt.Errorf("operation_config.targets apply to object operations that modify or delete, and to tool operations on an object type")
	}
	path, parameters := "targets.function", map[string]interfaces.ActionTargetParameter(nil)
	if targets.Cypher != nil {
		query := strings.TrimSpace(targets.Cypher.Query)
		if query == "" {
			return fmt.Errorf("targets.cypher.query is required")
		}
		if len(query) > applicabilityQueryMax {
			return fmt.Errorf("targets.cypher.query exceeds %d bytes", applicabilityQueryMax)
		}
		path, parameters = "targets.cypher", targets.Cypher.Parameters
	} else {
		if strings.TrimSpace(targets.Function.BoxID) == "" || strings.TrimSpace(targets.Function.ToolID) == "" {
			return fmt.Errorf("targets.function requires box_id and tool_id")
		}
		parameters = targets.Function.Parameters
	}
	if len(parameters) > applicabilityParameterMax {
		return fmt.Errorf("%s takes at most %d parameters", path, applicabilityParameterMax)
	}
	// An event handling may bind an input to a constant or a property before the action runs
	// (applicabilityArguments), so the input need only be one of the action's parameters.
	declared := make(map[string]bool, len(action.Parameters))
	for _, parameter := range action.Parameters {
		declared[parameter.Name] = true
	}
	for name, parameter := range parameters {
		if !applicabilityParameterName.MatchString(name) {
			return fmt.Errorf("%s.parameters: name %q must be letters, digits and _", path, name)
		}
		switch parameter.ValueFrom {
		case cond.ValueFrom_Const:
			if parameter.Value == nil {
				return fmt.Errorf("%s.parameters.%s has no value", path, name)
			}
		case interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT:
			input, ok := parameter.Value.(string)
			if !ok || input == "" {
				return fmt.Errorf("%s.parameters.%s takes the name of an input of the action", path, name)
			}
			if !declared[input] {
				return fmt.Errorf("%s.parameters.%s takes %q, which is not a parameter of the action", path, name, input)
			}
		default:
			return fmt.Errorf("%s.parameters.%s: value_from must be const or input", path, name)
		}
	}
	return nil
}

// applicabilityRule names what gives the objects an action applies to, for a message.
func applicabilityRule(targets *interfaces.ActionEventTargets) string {
	if targets.Cypher != nil {
		return "the applicability query"
	}
	return "the applicability function " + targets.Function.ToolID
}

// applicabilityParameters are the parameters of the query or the function.
func applicabilityParameters(targets *interfaces.ActionEventTargets) map[string]interfaces.ActionTargetParameter {
	if targets.Cypher != nil {
		return targets.Cypher.Parameters
	}
	return targets.Function.Parameters
}

// applicabilityArguments are the arguments of the query or the function for one execution: each
// constant as it is, each input as the caller gave it. An input an event handling bound to a
// constant has that constant; one bound to a property differs from object to object, so the query
// or the function cannot run once for all of them.
func applicabilityArguments(action *interfaces.ActionType, targets *interfaces.ActionEventTargets, dynamic map[string]any) (map[string]any, error) {
	parameters := applicabilityParameters(targets)
	arguments := make(map[string]any, len(parameters))
	for name, parameter := range parameters {
		if parameter.ValueFrom != interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT {
			arguments[name] = parameter.Value
			continue
		}
		input, _ := parameter.Value.(string)
		value := logics.ActionDynamicParamGetValue(dynamic, input)
		if value == nil {
			for _, declared := range action.Parameters {
				if declared.Name != input {
					continue
				}
				switch declared.ValueFrom {
				case interfaces.LOGIC_PARAMS_VALUE_FROM_CONST:
					value = declared.Value
				case interfaces.LOGIC_PARAMS_VALUE_FROM_PROP:
					return nil, fmt.Errorf("%s takes input %q, which this execution binds to a property of each object; bind it to a constant",
						applicabilityRule(targets), input)
				}
			}
		}
		if value == nil {
			return nil, fmt.Errorf("%s takes input %q, which has no value", applicabilityRule(targets), input)
		}
		arguments[name] = value
	}
	return arguments, nil
}

// applicableSelection runs the query or calls the function once, as the caller, and reads the
// objects of subject it returns.
func applicableSelection(ctx context.Context, rules interfaces.EventRuleAccess, tools interfaces.AgentOperatorAccess,
	knID, branch string, targets *interfaces.ActionEventTargets, arguments map[string]any, subject *interfaces.ObjectType) (*Selection, error) {
	if targets.Cypher != nil {
		if rules == nil {
			return nil, &SelectionError{Reason: "Cypher queries are not available", Unavailable: true}
		}
		return queryCypher(ctx, rules, knID, branch, targets.Cypher.Query, arguments, subject)
	}
	if tools == nil {
		return nil, &SelectionError{Reason: "functions are not available", Unavailable: true}
	}
	return callTableFunction(ctx, tools, targets.Function, arguments, subject)
}

// checkApplicability refuses the execution unless the applicability query or function of the
// action returns every target. A result cut at its limit that lacks a target cannot tell whether
// the action applies to it, and is refused as such.
func (s *Resolver) checkApplicability(ctx context.Context, action *interfaces.ActionType, req *interfaces.ActionExecutionRequest,
	subject *interfaces.ObjectType, instances []interfaces.ObjectSystemInfo) error {
	targets := ApplicabilityTargets(action)
	if targets == nil {
		return nil
	}
	arguments, err := applicabilityArguments(action, targets, req.DynamicParams)
	if err != nil {
		return actionTargetError(ctx, err.Error())
	}
	branch := req.Branch
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	selection, err := applicableSelection(ctx, s.Rules, s.Tools, req.KNID, branch, targets, arguments, subject)
	if err != nil {
		return selectionHTTPError(ctx, err)
	}
	keys := make(map[string]bool, len(selection.Targets))
	for _, target := range selection.Targets {
		if key := interfaces.TargetIdentityKey(target.Identity); key != "" {
			keys[key] = true
		}
	}
	for _, instance := range instances {
		key := interfaces.TargetIdentityKey(instance.InstanceIdentity)
		if keys[key] {
			continue
		}
		if selection.Limited {
			return actionTargetError(ctx, fmt.Sprintf(
				"%s returned a cut result without target %s, so whether the action applies to it cannot be told",
				applicabilityRule(targets), key))
		}
		return actionTargetError(ctx, fmt.Sprintf("target %s is not among the objects %s returns", key, applicabilityRule(targets)))
	}
	return nil
}

// selectionHTTPError writes a failed selection as the answer to the caller: a dependency that
// could not answer for now is unavailable; anything else is the definition's or the call's fault.
func selectionHTTPError(ctx context.Context, err error) error {
	var refused *SelectionError
	if !errors.As(err, &refused) {
		return err
	}
	if refused.Unavailable {
		return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, oerrors.OntologyQuery_InternalError).
			WithErrorDetails(refused.Reason)
	}
	return actionTargetError(ctx, refused.Reason)
}

// ApplicabilitySubject is the object type an action applies to: the bound object type of an
// object operation, or the one a tool action's condition names; "" for any other.
func ApplicabilitySubject(action *interfaces.ActionType) string {
	if action == nil || action.OperationConfig == nil {
		return ""
	}
	switch action.OperationConfig.Type {
	case "object":
		if action.ActionType == "modify" || action.ActionType == "delete" {
			return action.ObjectTypeID
		}
	case "tool":
		if action.Condition != nil {
			return action.Condition.ObjectTypeID
		}
	}
	return ""
}

// TryApplicability selects the objects an action that modifies or deletes objects, or a tool
// action on an object type, applies to now, as the account in ctx: those that meet its condition,
// or those its applicability query or function returns. inputs stand for the inputs a caller would
// give.
// Nothing is executed.
func (s *Selector) TryApplicability(ctx context.Context, knID, branch string, action *interfaces.ActionType,
	inputs map[string]any) (*Selection, error) {
	if action == nil || action.OperationConfig == nil || action.OperationConfig.Type == interfaces.ActionOperationEvent {
		return nil, selectionFailed("a record-event action is tried by its check")
	}
	if err := ValidateDefinition(action); err != nil {
		return nil, &SelectionError{Reason: err.Error()}
	}
	subjectID := ApplicabilitySubject(action)
	if subjectID == "" {
		return nil, selectionFailed("only object operations that modify or delete, and tool operations on an object type, can be tried")
	}
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	subject, exists, err := s.Models.GetObjectType(ctx, knID, branch, subjectID)
	if err != nil {
		return nil, dependencyFailed(err, "read object type %s", subjectID)
	}
	if !exists {
		return nil, selectionFailed("the object type %s does not exist", subjectID)
	}
	if len(subject.PrimaryKeys) == 0 {
		return nil, selectionFailed("object type %s has no primary key to name its objects by", subject.OTID)
	}
	limit := min(max(s.Limit, 1), interfaces.EventRuleHitsMax)

	var selection *Selection
	if targets := ApplicabilityTargets(action); targets != nil {
		arguments, err := applicabilityArguments(action, targets, inputs)
		if err != nil {
			return nil, &SelectionError{Reason: err.Error()}
		}
		selection, err = applicableSelection(ctx, s.Rules, s.Tools, knID, branch, targets, arguments, &subject)
		if err != nil {
			return nil, err
		}
	} else {
		condition := ConditionClauses(action.Condition)
		resolved, err := resolveApplicabilityCondition(condition, inputs)
		if err != nil {
			return nil, &SelectionError{Reason: err.Error()}
		}
		selection, err = s.scanByCondition(ctx, knID, branch, condition, resolved, &subject, limit)
		if err != nil {
			return nil, err
		}
	}
	selection.Subject = &subject
	s.finish(ctx, knID, branch, selection, limit)
	return selection, nil
}

// resolveApplicabilityCondition writes an applicability condition as the object query reads it:
// an input as the value given for it, a property reference as a comparison of two fields.
func resolveApplicabilityCondition(cfg *cond.CondCfg, inputs map[string]any) (*cond.CondCfg, error) {
	if cfg == nil {
		return nil, nil
	}
	result := *cfg
	if cfg.Operation == cond.OperationAnd || cfg.Operation == cond.OperationOr {
		result.SubConds = make([]*cond.CondCfg, len(cfg.SubConds))
		for index, child := range cfg.SubConds {
			if child == nil {
				return nil, fmt.Errorf("null condition child")
			}
			resolved, err := resolveApplicabilityCondition(child, inputs)
			if err != nil {
				return nil, err
			}
			result.SubConds[index] = resolved
		}
		return &result, nil
	}
	switch cfg.ValueFrom {
	case "", cond.ValueFrom_Const:
	case interfaces.LOGIC_PARAMS_VALUE_FROM_PROP, interfaces.LOGIC_PARAMS_VALUE_FROM_INPUT:
		if _, noValue := cond.NotRequiredValueOperationMap[cfg.Operation]; noValue {
			return nil, fmt.Errorf("condition operator %q does not accept a reference", cfg.Operation)
		}
		name, ok := cfg.Value.(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("condition %s reference requires a name", cfg.ValueFrom)
		}
		if cfg.ValueFrom == interfaces.LOGIC_PARAMS_VALUE_FROM_PROP {
			result.ValueFrom, result.Value = cond.ValueFrom_Field, name
			break
		}
		value := logics.ActionDynamicParamGetValue(inputs, name)
		if value == nil {
			return nil, fmt.Errorf("the condition on %q compares with input %q: give it a value to try the condition", cfg.Name, name)
		}
		result.ValueFrom, result.Value = cond.ValueFrom_Const, value
	default:
		return nil, fmt.Errorf("unsupported action condition value_from %q", cfg.ValueFrom)
	}
	return &result, nil
}

// TrialResult is a selection as a trial shows it: how many objects it found, at most
// EventTrialHitsMax of them, without the detail a check records, and what the ledger's limits cut.
func TrialResult(selection *Selection) *interfaces.EventTrialResult {
	trial := &interfaces.EventTrialResult{
		Hits:             make([]interfaces.EventHit, 0, min(len(selection.Targets), interfaces.EventTrialHitsMax)),
		HitCount:         len(selection.Targets),
		Limited:          selection.Limited,
		RowFilterApplied: selection.RowFilterApplied,
		Clipped:          selection.Clipped,
	}
	if selection.Subject != nil {
		trial.Subject = selection.Subject.OTID
	}
	for _, target := range selection.Targets[:min(len(selection.Targets), interfaces.EventTrialHitsMax)] {
		hit := target.EventHit
		hit.Detail, hit.Identity = nil, nil
		trial.Hits = append(trial.Hits, hit)
	}
	return trial
}
