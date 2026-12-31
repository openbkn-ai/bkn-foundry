// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const assignmentFile = "action_types/relabel_pod.bkn"

// assignmentAction relabels a pod: the platform writes the properties the parameters name.
var assignmentAction = "---\ntype: action_type\nid: relabel_pod\nname: 改标签\ntags: []\naction_intent: modify\n---\n\n" +
	"## ActionType: 改标签\n\n" +
	"### Operation Config\n\n```yaml\noperation_config:\n  type: object\n```\n\n" +
	"### Bound Object\n\n| Bound Object |\n|--------------|\n| pod |\n\n" +
	"### Action Source\n\n| Type | BoxID | ToolID | McpID | ToolName |\n|------|-------|--------|-------|----------|\n" +
	"| assignment |  |  |  |  |\n\n" +
	"### Parameter Binding\n\n| Name | Type | Source | Operation | ValueFrom | Value | Description | Required |\n" +
	"|------|------|--------|-----------|-----------|-------|-------------|----------|\n" +
	"| label | string |  |  | input |  | 新标签 | true |\n" +
	"| note | string |  |  | input |  |  |  |\n" +
	"| state | string |  |  | const | \"done\" |  |  |\n" +
	"| updated_at | datetime |  |  | current_time |  |  |  |\n" +
	"| updated_by | string |  |  | current_user |  |  |  |\n"

func loadAssignment(t *testing.T, spec, old, new string) (*BknNetwork, error) {
	t.Helper()
	return eventSpecs[spec](t, "", "", v3Edit{file: assignmentFile, new: changed(t, assignmentAction, old, new)})
}

func TestAssignmentActionRoundTrips(t *testing.T) {
	for spec := range eventSpecs {
		t.Run(spec, func(t *testing.T) {
			net, err := loadAssignment(t, spec, "", "")
			require.NoError(t, err)
			at := actionTypeOf(net, "relabel_pod")
			require.NotNil(t, at)
			assert.True(t, at.IsAssignment())
			assert.Empty(t, recognitionCodes(t, net))
			require.Len(t, at.Parameters, 5)
			assert.True(t, at.Parameters[0].Required)
			assert.False(t, at.Parameters[1].Required)
			assert.Equal(t, "done", at.Parameters[2].Value)
			assert.Nil(t, at.Parameters[3].Value, "the time of the execution has no value in the definition")

			files := exportFiles(t, net)
			again, err := loadFiles(files)
			require.NoError(t, err, "the exporter's own output reads back:\n%s", files[assignmentFile])
			read := actionTypeOf(again, "relabel_pod")
			assert.Equal(t, at.ActionSource, read.ActionSource)
			assert.Equal(t, at.Parameters, read.Parameters)
			assert.Equal(t, files[assignmentFile], exportFiles(t, again)[assignmentFile])
			assert.Empty(t, FindInvalidParameters(net), "the network check knows the value sources")
		})
	}
}

// Only a property assignment reads Required, so every other action is written as before.
func TestToolActionIsWrittenWithoutRequired(t *testing.T) {
	text := SerializeActionType(&BknActionType{
		BknActionTypeFrontmatter: BknActionTypeFrontmatter{ID: "notify", Name: "notify"},
		ActionSource:             &ActionSource{Type: "tool", BoxID: "b1", ToolID: "t1"},
		Parameters:               []Parameter{{Name: "to", Type: "string", ValueFrom: "input", Required: true}},
	})
	assert.Contains(t, text, "| Name | Type | Source | Operation | ValueFrom | Value | Description |\n")
	assert.Contains(t, text, "| to | string |  |  | input |  |  |\n")
}

func TestAssignmentActionMistakesAreRefused(t *testing.T) {
	_, err := loadAssignment(t, BknSpecV3, "| 新标签 | true |", "| 新标签 | yes |")
	require.ErrorContains(t, err, `action parameter "label": Required must be true, false or empty`)

	for name, edit := range map[string][2]string{
		"no bound object":           {"| pod |\n", ""},
		"tool operation":            {"type: object", "type: tool"},
		"value sources with a tool": {"| assignment |  |  |", "| tool | b1 | t1 |"},
		"unknown action source":     {"| assignment |", "| cypher |"},
	} {
		t.Run(name, func(t *testing.T) {
			net, err := loadAssignment(t, BknSpecV21, edit[0], edit[1])
			require.NoError(t, err)
			assert.Contains(t, recognitionCodes(t, net), "invalid_action_type")
		})
	}
}
