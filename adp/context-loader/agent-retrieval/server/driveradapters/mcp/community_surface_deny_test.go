// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

// communityDenied lists what the community Context Loader surface must never say:
// Execution Factory (functions, skills, mounts, sandbox code) and the Dynamic
// Model (actions, metrics, events). From 0.2.2 these capabilities are part of the
// Professional edition, so a community client must find no trace of them in the
// tool list, a schema, a description or the server instructions.
var communityDenied = regexp.MustCompile(`(?i)\b(actions?|action_types?|metrics?|metric_types?|event[ _-]?(?:class(?:es)?|types?)|skills?|mount(?:s|ed|ing)?|capabilit(?:y|ies)|mounted_capabilities|sandbox|toolbox(?:es)?|run_code|run_shell|query_metric|drill_through_metric|execute_tool|execute_action|execute_skill|search_capabilities|get_action_info|functions?)\b|行动|动作|指标|技能|挂载|沙箱|函数|事件类|工具箱`)

// communityAllowed are phrases that contain a denied word without naming the
// removed feature. Each is stripped before the scan.
var communityAllowed = []*regexp.Regexp{
	// Cypher's own vocabulary: the grammar lists which function calls it accepts.
	regexp.MustCompile(`(?i)function calls? other than`),
	regexp.MustCompile(`聚合以外的函数调用`),
	// An index operator capability is a property of a data property, not a mount.
	regexp.MustCompile(`(?i)a property whose capability differs`),
	regexp.MustCompile(`能力与对象类不同的属性`),
	regexp.MustCompile(`能力不同的属性`),
	// TODO(#3477): get_logic_properties_values is out of this change's scope and still carries the
	// metric/tool wording of main. Remove these entries when #3477 rewrites that tool.
	regexp.MustCompile(`可由工具、函数等能力实现；对象指标始终使用 query_metric 查询`),
	regexp.MustCompile(`(?i)may use tools, functions, or other object-type capabilities; object metrics are always queried with query_metric`),
	regexp.MustCompile(`(?i)\((?:metric/tool)\)|（metric/tool）`),
}

func scanDenied(text string) []string {
	for _, allowed := range communityAllowed {
		text = allowed.ReplaceAllString(text, " ")
	}
	var hits []string
	for _, match := range communityDenied.FindAllStringIndex(text, -1) {
		start, end := match[0]-30, match[1]+30
		if start < 0 {
			start = 0
		}
		if end > len(text) {
			end = len(text)
		}
		hits = append(hits, strings.ReplaceAll(text[start:end], "\n", " "))
	}
	return hits
}

func TestCommunitySurfaceNamesNothingFromExecutionFactoryOrDynamicModel(t *testing.T) {
	noExtensions(t)

	for _, locale := range []string{"zh-CN", "en-US"} {
		bundle := loadMCPLocaleBundle(locale)
		profiles := map[string]func() *server.MCPServer{
			"full": func() *server.MCPServer {
				srv, _ := newMCPServerForLocale(nil, locale)
				return srv
			},
			"compact": func() *server.MCPServer { return compactServer(t, locale) },
		}
		for profile, build := range profiles {
			srv := build()
			for _, tool := range listedToolNamesWithBodies(t, srv) {
				for _, hit := range scanDenied(tool.text) {
					t.Errorf("%s/%s: tool %s mentions %q", locale, profile, tool.name, hit)
				}
			}
		}
		for label, text := range map[string]string{
			"instructions":         bundle.ServerInstructions(),
			"compact instructions": bundle.CompactServerInstructions(),
		} {
			for _, hit := range scanDenied(text) {
				t.Errorf("%s: %s mention %q", locale, label, hit)
			}
		}

		info, err := buildMCPInfoForLocale("https://example.invalid/mcp", locale)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(info)
		for _, hit := range scanDenied(string(raw)) {
			t.Errorf("%s: /mcp/info mentions %q", locale, hit)
		}
	}
}

func TestCommunityToolListHasNoRemovedToolNames(t *testing.T) {
	noExtensions(t)
	removed := []string{
		"get_action_info", "execute_action", "get_action_execution", "list_action_executions",
		"query_metric", "drill_through_metric",
		"list_skills", "get_skill_content", "read_skill_file", "execute_skill",
		"search_capabilities", "execute_tool", "run_code", "run_shell",
	}
	for _, name := range assembledNames(t) {
		for _, gone := range removed {
			if name == gone {
				t.Errorf("community tools/list still publishes %s", name)
			}
		}
	}
}

type listedToolBody struct{ name, text string }

// listedToolNamesWithBodies returns every tool of a server with its whole JSON
// (description, input schema, output schema, annotations) as one string.
func listedToolNamesWithBodies(t *testing.T, srv *server.MCPServer) []listedToolBody {
	t.Helper()
	var out []listedToolBody
	for _, st := range srv.ListTools() {
		raw, err := json.Marshal(st.Tool)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, listedToolBody{name: st.Tool.Name, text: string(raw)})
	}
	return out
}
