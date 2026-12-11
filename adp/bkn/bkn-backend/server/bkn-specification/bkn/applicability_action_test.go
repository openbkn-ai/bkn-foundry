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

const applicabilityFile = "action_types/restart_pod.bkn"

// applicable restarts a pod among those the function late_pods returns for the namespace the
// caller gives.
var applicable = "---\ntype: action_type\nid: restart_pod\nname: 重启Pod\ntags: []\naction_intent: modify\n---\n\n" +
	"## ActionType: 重启Pod\n\n重启重启过多的 Pod。\n\n" +
	"### Operation Config\n\n```yaml\noperation_config:\n  type: object\n  targets:\n    function:\n      box_id: box_k8s\n      tool_id: late_pods\n" +
	"      parameters:\n        namespace:\n          value_from: input\n          value: namespace\n        restarts:\n          value_from: const\n          value: 3\n```\n\n" +
	"### Bound Object\n\n| Bound Object |\n|--------------|\n| pod |\n\n" +
	"### Parameter Binding\n\n| Name | Type | Source | Operation | ValueFrom | Value | Description |\n|------|------|--------|-----------|-----------|-------|-------------|\n" +
	"| namespace | string | Body | | input | | |\n"

func loadApplicable(t *testing.T, spec, old, new string) (*BknNetwork, error) {
	t.Helper()
	return eventSpecs[spec](t, "", "", v3Edit{file: applicabilityFile, new: changed(t, applicable, old, new)})
}

func TestApplicabilityFunctionRoundTrip(t *testing.T) {
	for spec := range eventSpecs {
		t.Run(spec, func(t *testing.T) {
			net, err := loadApplicable(t, spec, "", "")
			require.NoError(t, err)
			at := actionTypeOf(net, "restart_pod")
			require.NotNil(t, at)
			require.NotNil(t, at.ApplicabilityTargets())
			assert.Equal(t, "late_pods", at.ApplicabilityTargets().Function.ToolID)
			assert.True(t, HasApplicabilityTargets(net))
			assert.Empty(t, recognitionCodes(t, net))

			files := exportFiles(t, net)
			assert.Contains(t, files[applicabilityFile], "tool_id: late_pods")
			again, err := loadFiles(files)
			require.NoError(t, err, "the exporter's own output reads back:\n%s", files[applicabilityFile])
			assert.Equal(t, at.OperationConfig, actionTypeOf(again, "restart_pod").OperationConfig)
		})
	}
}

// cypherApplicable is applicable with a Cypher query in place of the function.
func cypherApplicable(t *testing.T) string {
	return changed(t, applicable,
		"    function:\n      box_id: box_k8s\n      tool_id: late_pods\n",
		"    cypher:\n      query: MATCH (p:pod) WHERE p.namespace = $namespace AND p.restarts >= $restarts RETURN p\n")
}

func TestApplicabilityCypherRoundTrip(t *testing.T) {
	for spec := range eventSpecs {
		t.Run(spec, func(t *testing.T) {
			net, err := eventSpecs[spec](t, "", "", v3Edit{file: applicabilityFile, new: cypherApplicable(t)})
			require.NoError(t, err)
			at := actionTypeOf(net, "restart_pod")
			require.NotNil(t, at)
			targets := at.ApplicabilityTargets()
			require.NotNil(t, targets)
			require.NotNil(t, targets.Cypher)
			assert.Nil(t, targets.Function)
			assert.Equal(t, "input", targets.Cypher.Parameters["namespace"].ValueFrom)
			assert.True(t, HasApplicabilityTargets(net))
			assert.Empty(t, recognitionCodes(t, net))

			again, err := loadFiles(exportFiles(t, net))
			require.NoError(t, err)
			assert.Equal(t, at.OperationConfig, actionTypeOf(again, "restart_pod").OperationConfig)
		})
	}
}

func TestApplicabilityFunctionIsRefusedUnder20(t *testing.T) {
	_, err := ParseActionTypeFile(applicable, applicabilityFile)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bkn_spec 2.1")
}

func TestApplicabilityFunctionInNetwork(t *testing.T) {
	tool := "---\ntype: action_type\nid: restart_pod\nname: 重启Pod\ntags: []\naction_intent: modify\n---\n\n" +
		"## ActionType: 重启Pod\n\n" +
		"### Operation Config\n\n```yaml\noperation_config:\n  type: tool\n  targets:\n    function:\n      box_id: box_k8s\n      tool_id: late_pods\n```\n\n" +
		"### Trigger Condition\n\n```yaml\nobject_type_id: pod\n```\n"
	net, err := eventSpecs[BknSpecV21](t, "", "", v3Edit{file: applicabilityFile, new: tool})
	require.NoError(t, err)
	assert.Empty(t, recognitionCodes(t, net), "a tool action names the object type the function returns")
	again, err := loadFiles(exportFiles(t, net))
	require.NoError(t, err)
	assert.Equal(t, &ActionCondCfg{ObjectTypeID: "pod"}, actionTypeOf(again, "restart_pod").TriggerCondition)

	for name, test := range map[string]struct{ old, new string }{
		"creation": {"action_intent: modify", "action_intent: add"},
		"a condition as well": {"### Bound Object", "### Trigger Condition\n\n```yaml\nfield: pod_name\noperation: ==\nvalue: x\n```\n\n" +
			"### Bound Object"},
		"a Cypher query as well": {"    function:\n", "    cypher:\n      query: MATCH (p:pod) RETURN p\n    function:\n"},
		"an empty Cypher query":  {"    function:\n      box_id: box_k8s\n      tool_id: late_pods\n", "    cypher:\n      query: \"\"\n"},
		"a metric anomaly": {"    function:\n      box_id: box_k8s\n      tool_id: late_pods\n      parameters:\n        namespace:\n          value_from: input\n          value: namespace\n        restarts:\n          value_from: const\n          value: 3\n",
			"    metric:\n      metric_id: restarts\n      version: 1\n"},
		"an unknown input":         {"          value: namespace\n", "          value: cluster\n"},
		"the check time":           {"          value_from: const\n          value: 3\n", "          value_from: check_time\n          value: -PT1H\n"},
		"a constant without value": {"          value_from: const\n          value: 3\n", "          value_from: const\n"},
		"no tool":                  {"      tool_id: late_pods\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			net, err := loadApplicable(t, BknSpecV21, test.old, test.new)
			require.NoError(t, err)
			assert.Contains(t, recognitionCodes(t, net), "invalid_applicability_targets")
		})
	}
}

// A tool action whose condition only names the object type it acts on keeps that object type
// when it is written and read back; its parameters take that object's properties.
func TestToolConditionNamingOnlyItsObjectTypeRoundTrips(t *testing.T) {
	tool := "---\ntype: action_type\nid: notify_pod\nname: 通知\ntags: []\naction_intent: modify\n---\n\n" +
		"## ActionType: 通知\n\n" +
		"### Trigger Condition\n\n```yaml\nobject_type_id: pod\n```\n\n" +
		"### Parameter Binding\n\n| Name | Type | Source | Operation | ValueFrom | Value | Description |\n|------|------|--------|-----------|-----------|-------|-------------|\n" +
		"| name | string | Body | | property | pod_name | |\n"
	at, err := ParseActionTypeFile(tool, "action_types/notify_pod.bkn")
	require.NoError(t, err)
	require.Equal(t, &ActionCondCfg{ObjectTypeID: "pod"}, at.TriggerCondition)
	assert.Equal(t, "pod", at.ActsOn())
	again, err := ParseActionTypeFile(SerializeActionType(at), "action_types/notify_pod.bkn")
	require.NoError(t, err)
	assert.Equal(t, at.TriggerCondition, again.TriggerCondition)
}

// A 2.0 export leaves the action out: without its function it would apply to every pod.
func TestApplicabilityFunctionIsLeftOutOfA20Export(t *testing.T) {
	net, err := loadApplicable(t, BknSpecV21, "", "")
	require.NoError(t, err)
	assert.Contains(t, exportFiles(t, net), applicabilityFile)

	net.BknSpec = BknSpecLegacy
	files := exportFiles(t, net)
	assert.NotContains(t, files, applicabilityFile)
	require.NotNil(t, actionTypeOf(net, "restart_pod"), "the network itself keeps the action")
	_, err = loadFiles(files)
	require.NoError(t, err, "the 2.0 package reads back")
	assert.False(t, strings.Contains(files["network.bkn"], "restart_pod"))
}
