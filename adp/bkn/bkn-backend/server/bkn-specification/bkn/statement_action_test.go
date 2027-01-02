// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package bkn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cypherStatement = "MATCH (p:pod {name: $name})\nSET p.label = $label, p.updated_at = $now"

// cypherAction relabels a pod by a statement instead of property by property.
var cypherAction = "---\ntype: action_type\nid: relabel_pod\nname: 改标签\ntags: []\naction_intent: modify\n---\n\n" +
	"## ActionType: 改标签\n\n" +
	"### Operation Config\n\n```yaml\noperation_config:\n  type: object\n```\n\n" +
	"### Bound Object\n\n| Bound Object |\n|--------------|\n| pod |\n\n" +
	"### Action Source\n\n| Type | BoxID | ToolID | McpID | ToolName |\n|------|-------|--------|-------|----------|\n" +
	"| cypher |  |  |  |  |\n\n" +
	"**Statement**\n\n```cypher\n" + cypherStatement + "\n```\n\n" +
	"### Parameter Binding\n\n| Name | Type | Source | Operation | ValueFrom | Value | Description | Required |\n" +
	"|------|------|--------|-----------|-----------|-------|-------------|----------|\n" +
	"| name | string |  |  | property | name |  |  |\n" +
	"| label | string |  |  | input |  | 新标签 |  |\n" +
	"| now | datetime |  |  | current_time |  |  |  |\n"

func loadCypherAction(t *testing.T, spec, old, new string) (*BknNetwork, error) {
	t.Helper()
	return eventSpecs[spec](t, "", "", v3Edit{file: assignmentFile, new: changed(t, cypherAction, old, new)})
}

func TestCypherActionRoundTrips(t *testing.T) {
	for spec := range eventSpecs {
		t.Run(spec, func(t *testing.T) {
			net, err := loadCypherAction(t, spec, "", "")
			require.NoError(t, err)
			at := actionTypeOf(net, "relabel_pod")
			require.NotNil(t, at)
			assert.True(t, at.IsPlatformWrite())
			assert.Equal(t, cypherStatement, at.ActionSource.Statement)
			assert.Empty(t, recognitionCodes(t, net))

			files := exportFiles(t, net)
			again, err := loadFiles(files)
			require.NoError(t, err, "the exporter's own output reads back:\n%s", files[assignmentFile])
			read := actionTypeOf(again, "relabel_pod")
			assert.Equal(t, at.ActionSource, read.ActionSource)
			assert.Equal(t, at.Parameters, read.Parameters)
			assert.Empty(t, FindInvalidParameters(net), "the network check knows the value sources")
		})
	}
}

// The label above the block is optional: the block is what is read.
func TestCypherActionReadsABareBlock(t *testing.T) {
	net, err := loadCypherAction(t, BknSpecV3, "**Statement**\n\n", "")
	require.NoError(t, err)
	assert.Equal(t, cypherStatement, actionTypeOf(net, "relabel_pod").ActionSource.Statement)
}

func TestCypherActionMistakesAreRefused(t *testing.T) {
	for name, edit := range map[string][2]string{
		"no statement":    {"```cypher\n" + cypherStatement + "\n```\n\n", ""},
		"no bound object": {"| pod |\n", ""},
		"tool operation":  {"type: object", "type: tool"},
	} {
		t.Run(name, func(t *testing.T) {
			net, err := loadCypherAction(t, BknSpecV21, edit[0], edit[1])
			require.NoError(t, err)
			assert.Contains(t, recognitionCodes(t, net), "invalid_action_type")
		})
	}
}

// A tool that returns the changes has a type of its own, which a platform that does not know it
// refuses. Otherwise it is written as any tool is.
func TestToolEditsActionRoundTrips(t *testing.T) {
	tool := &BknActionType{
		BknActionTypeFrontmatter: BknActionTypeFrontmatter{ID: "reprice", Name: "reprice", ActionType: "modify"},
		BoundObject:              "pod",
		ActionSource:             &ActionSource{Type: ActionSourceToolEdits, BoxID: "b1", ToolID: "t1"},
		ImpactContracts:          []*ImpactContractItem{{ObjectTypeID: "pod", ExpectedOperation: "modify"}},
		Parameters:               []Parameter{{Name: "to", Type: "string", ValueFrom: "input"}},
	}
	text := SerializeActionType(tool)
	assert.Contains(t, text, "| tool_edits | b1 | t1 |  |  |\n")
	assert.NotContains(t, text, "Required")
	read, err := ParseActionTypeFile(text, "")
	require.NoError(t, err)
	assert.Equal(t, tool.ActionSource, read.ActionSource)
	result := &ValidationResult{}
	validateActionTypeDeep(result, "action_type", read)
	assert.Empty(t, result.Errors)
	read.ActionSource.McpID, read.ImpactContracts = "m1", nil
	validateActionTypeDeep(result, "action_type", read)
	assert.Len(t, result.Errors, 2)
}
