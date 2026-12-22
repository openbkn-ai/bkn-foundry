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

// Guards the exported frontmatter layout: plain values are written bare and tags as a [a, b] flow
// list, including an empty one. Exports and the stored BKN raw content depend on these bytes.
func TestSerializeFrontmatter_PlainValuesStayBare(t *testing.T) {
	text := SerializeObjectType(&BknObjectType{BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
		Type: "object_type", ID: "pod", Name: "Pod实例（更新版）", Tags: []string{"拓扑架构", "Kubernetes"},
	}})
	assert.True(t, strings.Contains(text, "\nid: pod\n"), text)
	assert.True(t, strings.Contains(text, "\nname: Pod实例（更新版）\n"), text)
	assert.True(t, strings.Contains(text, "\ntags: [拓扑架构, Kubernetes]\n"), text)

	empty := SerializeRelationType(&BknRelationType{BknRelationTypeFrontmatter: BknRelationTypeFrontmatter{
		Type: "relation_type", ID: "r", Name: "属于",
	}})
	assert.True(t, strings.Contains(empty, "\ntags: []\n"), empty)
}

// A value the bare form would change or break is quoted, so an exported 2.x package reads back as
// it was. "订单: 明细" used to fail the whole export, and " #" used to cut the name short.
func TestSerializeFrontmatter_ValuesReadBackUnchanged(t *testing.T) {
	values := []string{
		"订单: 明细", "a #b", "- a", "[a", "{a}", "@a", "*a", "&a", "!a", "%a", "'a'", `"a"`, `a\b`, "a:", " a ", "a\nid: b",
		"---", "null", "~", "001", "1.0", "1e3", "2024-01-01", "a, b", "a]", "true", "Pod实例（更新版）", "it's", "a:b", "a#b",
	}
	for _, value := range values {
		tags := []string{"拓扑架构", value}
		files := map[string]string{
			"network": SerializeBknNetwork(&BknNetwork{BknNetworkFrontmatter: BknNetworkFrontmatter{
				Type: "knowledge_network", ID: "x", Name: value, Tags: tags, Version: value, Branch: value}}),
			"object type":   SerializeObjectType(&BknObjectType{BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{ID: "x", Name: value, Tags: tags}}),
			"relation type": SerializeRelationType(&BknRelationType{BknRelationTypeFrontmatter: BknRelationTypeFrontmatter{ID: "x", Name: value, Tags: tags}}),
			"action type":   SerializeActionType(&BknActionType{BknActionTypeFrontmatter: BknActionTypeFrontmatter{ID: "x", Name: value, Tags: tags}}),
			"risk type":     SerializeRiskType(&BknRiskType{BknRiskTypeFrontmatter: BknRiskTypeFrontmatter{ID: "x", Name: value, Tags: tags}}),
			"concept group": SerializeConceptGroup(&BknConceptGroup{BknConceptGroupFrontmatter: BknConceptGroupFrontmatter{ID: "x", Name: value, Tags: tags}}, nil),
		}
		for kind, text := range files {
			fm, err := ParseFrontmatter(text)
			if !assert.NoError(t, err, "%s %q", kind, value) {
				continue
			}
			assert.Equal(t, "x", strVal(fm, "id"), "%s %q", kind, value)
			assert.Equal(t, value, strVal(fm, "name"), "%s %q", kind, value)
			assert.Equal(t, tags, strSliceVal(fm, "tags"), "%s %q", kind, value)
			if kind == "network" {
				assert.Equal(t, value, strVal(fm, "version"), "%q", value)
				assert.Equal(t, value, strVal(fm, "branch"), "%q", value)
			}
		}
	}
}

// The export that failed: writing a 2.x package checks every file against its checksum.
func TestWriteLegacy_KeepsFrontmatterStrings(t *testing.T) {
	net, err := loadV3(t)
	require.NoError(t, err)
	net.BknSpec = BknSpecLegacy
	net.Name, net.ObjectTypes[0].Name, net.ObjectTypes[0].Tags = "网络: 测试", "订单: 明细", []string{"001", "a, b"}

	files := exportFiles(t, net)
	assert.Contains(t, files["object_types/pod.bkn"], "\nid: pod\nname: '订单: 明细'\ntags: [\"001\", 'a, b']\n")
	again, err := loadFiles(files)
	require.NoError(t, err)
	assert.Equal(t, "网络: 测试", again.Name)
	assert.Equal(t, "订单: 明细", again.ObjectTypes[0].Name)
	assert.Equal(t, []string{"001", "a, b"}, again.ObjectTypes[0].Tags)
}
