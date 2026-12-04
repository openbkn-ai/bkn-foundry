// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// escalatedWith escalates the events of late_pod with the configuration written under escalation.
func escalatedWith(config string) string {
	return handlingNote + "  escalation:\n" + config
}

// An escalation changes the severity, runs an action type with each input given, or both; it
// exports and reads back.
func TestEventEscalationRoundTrips(t *testing.T) {
	for name, c := range map[string]struct {
		yaml string
		want EventEscalation
	}{
		"the severity": {"    after_hours: 4\n    severity: critical\n", EventEscalation{AfterHours: 4, Severity: "critical"}},
		"an action": {"    after_hours: 0.5\n    action:\n      action_type_id: restart_pod\n      parameters:\n        reason:\n" +
			"          value_from: const\n          value: 超时未恢复\n",
			EventEscalation{AfterHours: 0.5, Action: &EventEscalationAction{ActionTypeID: "restart_pod",
				Parameters: map[string]EventHandlingParameter{"reason": {ValueFrom: EventHandlingFromConst, Value: "超时未恢复"}}}}},
		"both": {"    after_hours: 72\n    severity: critical\n    action:\n      action_type_id: restart_pod\n      parameters:\n        reason:\n" +
			"          value_from: property\n          value: pod_name\n",
			EventEscalation{AfterHours: 72, Severity: "critical", Action: &EventEscalationAction{ActionTypeID: "restart_pod",
				Parameters: map[string]EventHandlingParameter{"reason": {ValueFrom: EventHandlingFromProperty, Value: "pod_name"}}}}},
	} {
		for spec, load := range eventSpecs {
			t.Run(spec+"/"+name, func(t *testing.T) {
				net, err := load(t, handlingNote, escalatedWith(c.yaml), v3Edit{file: restartPodFile, new: asksForInput})
				require.NoError(t, err)
				class := objectTypeOf(net, "late_pod")
				assert.Equal(t, &c.want, class.Event.Escalation)
				assert.Empty(t, handlingCodes(t, net))

				files := exportFiles(t, net)
				assert.Contains(t, files[lateOrderFile], "  escalation:\n"+c.yaml)
				again, err := loadFiles(files)
				require.NoError(t, err)
				assert.Equal(t, class.Event, objectTypeOf(again, "late_pod").Event)
			})
		}
	}
}

func TestEventEscalationIsRefusedWhereItIsWrittenWrong(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"no hours":          {"    severity: critical\n", "after_hours must be more than 0"},
		"no time at all":    {"    after_hours: 0\n    severity: critical\n", "after_hours must be more than 0"},
		"negative hours":    {"    after_hours: -1\n    severity: critical\n", "after_hours must be more than 0"},
		"over thirty days":  {"    after_hours: 721\n    severity: critical\n", "at most 720"},
		"not a number":      {"    after_hours: .nan\n    severity: critical\n", "after_hours must be more than 0"},
		"nothing to do":     {"    after_hours: 4\n", "give severity or action"},
		"a long severity":   {"    after_hours: 4\n    severity: " + strings.Repeat("高", EventSeverityMax+1) + "\n", "escalation.severity exceeds"},
		"an action unnamed": {"    after_hours: 4\n    action:\n      parameters: {}\n", "escalation.action.action_type_id is required"},
		"an unknown key":    {"    after_hours: 4\n    severity: critical\n    levels: 2\n", "field levels not found"},
		"a bad input": {"    after_hours: 4\n    action:\n      action_type_id: restart_pod\n      parameters:\n        reason:\n" +
			"          value_from: const\n", "input reason needs a value"},
	} {
		for spec, load := range eventSpecs {
			t.Run(spec+"/"+name, func(t *testing.T) {
				_, err := load(t, handlingNote, escalatedWith(c.yaml), v3Edit{file: restartPodFile, new: asksForInput})
				require.ErrorContains(t, err, c.want)
			})
		}
	}
}

// A reported event has no identity of its object: the escalation of a report class only changes
// the severity.
func TestAReportClassEscalatesOnlyTheSeverity(t *testing.T) {
	const report = "source: report\n  subject: pod\n  severity: high\n  merge_hours: 1.5\n"
	const rule = "source: rule\n  subject: pod\n  severity: high\n  merge_hours: 1.5\n"
	net, err := eventSpecs[BknSpecV21](t, rule+handlingNote, report+escalatedWith("    after_hours: 4\n    severity: critical\n"))
	require.NoError(t, err)
	assert.Equal(t, &EventEscalation{AfterHours: 4, Severity: "critical"}, objectTypeOf(net, "late_pod").Event.Escalation)

	_, err = eventSpecs[BknSpecV21](t, rule+handlingNote,
		report+escalatedWith("    after_hours: 4\n    action:\n      action_type_id: restart_pod\n"),
		v3Edit{file: restartPodFile, new: restartPod})
	require.ErrorContains(t, err, "only changes the severity")
}

// The action of an escalation is an action type of the network that acts on the subject, records
// no events and has each input given: nobody is there when it runs.
func TestEventEscalationActionInNetwork(t *testing.T) {
	onAnotherObject := changed(t, restartPod, "| pod |", "| node |")
	for name, c := range map[string]struct {
		action, file, code, want string
	}{
		"a missing action type":  {"drain_pod", restartPod, "invalid_handling_action_ref", "escalation.action: action type \"drain_pod\""},
		"another object type":    {"restart_pod", onAnotherObject, "invalid_handling_action", "acts on \"node\""},
		"an input not given":     {"restart_pod", asksForInput, "invalid_handling_action", "asks for input (reason)"},
		"the recognition action": {"late_pod_check", restartPod, "invalid_handling_action", "records events"},
		"one asking for nothing": {"restart_pod", restartPod, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			net, err := eventSpecs[BknSpecV21](t, handlingNote, escalatedWith("    after_hours: 4\n    action:\n      action_type_id: "+c.action+"\n"),
				v3Edit{file: restartPodFile, new: c.file}, v3Edit{file: recognitionFile, new: recognition})
			require.NoError(t, err)
			var codes, fields, messages []string
			for _, issue := range ValidateNetwork(net).Errors {
				if issue.Table == "object_type:late_pod" {
					codes, fields, messages = append(codes, issue.Code), append(fields, issue.Column), append(messages, issue.Message)
				}
			}
			if c.code == "" {
				assert.Empty(t, codes)
				return
			}
			assert.Equal(t, []string{c.code}, codes)
			assert.True(t, strings.HasPrefix(fields[0], "event.escalation.action"), fields[0])
			assert.Contains(t, messages[0], c.want)
		})
	}
}

// The uses a class makes of action types name where it makes them: its handlings first, in order,
// then the action of its escalation, which the platform runs by itself.
func TestEventActionUses(t *testing.T) {
	event := &ObjectTypeEvent{
		Handlings: []EventHandling{
			{ActionTypeID: "notify_owner", Mode: EventHandlingSuggest},
			{ActionTypeID: "restart_pod", Mode: EventHandlingAuto},
		},
		Escalation: &EventEscalation{AfterHours: 4, Action: &EventEscalationAction{ActionTypeID: "page_supervisor"}},
	}
	uses := event.ActionUses()
	require.Len(t, uses, 3)
	assert.Equal(t, EventActionUse{Field: "handlings[0]", ActionTypeID: "notify_owner"}, uses[0])
	assert.Equal(t, EventActionUse{Field: "handlings[1]", ActionTypeID: "restart_pod", ByItself: true}, uses[1])
	assert.Equal(t, EventActionUse{Field: "escalation.action", ActionTypeID: "page_supervisor", ByItself: true}, uses[2])
	assert.Equal(t, []string{"handlings", "handlings", "escalation"}, []string{uses[0].Via(), uses[1].Via(), uses[2].Via()})
	assert.Empty(t, (&ObjectTypeEvent{Escalation: &EventEscalation{AfterHours: 4, Severity: "critical"}}).ActionUses())
	assert.Nil(t, (*ObjectTypeEvent)(nil).ActionUses())
}
