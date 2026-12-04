// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/knversionkit"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// MCPToolInfo External description of a single tool (name / display metadata / description / input and output schema).
//
// title / group / group_title / order has the same origin as tools/list: where title falls in the protocol.
// On its own field, the other three fall in the `_meta` of the tool, which are all tiled fields. Two places must be given.
// The same answer - the reason for the existence of this endpoint is "to be able to see clearly the capabilities without shaking hands.".
type MCPToolInfo struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Group        string          `json:"group,omitempty"`
	GroupTitle   string          `json:"group_title,omitempty"`
	Order        int             `json:"order,omitempty"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema,omitempty"`
	OutputSchema json.RawMessage `json:"output_schema,omitempty"`
}

// MCPInfo MCP service self-describing document: endpoint, protocol, authentication, tool directory, client configuration example.
// For Agent/people to learn how to integrate in one go via GET without having to go through the MCP handshake first.
type MCPInfo struct {
	Service             string          `json:"service"`
	Endpoint            string          `json:"endpoint"`
	Protocol            string          `json:"protocol"`
	Transport           string          `json:"transport"`
	Auth                string          `json:"auth"`
	Language            string          `json:"language"`
	SupportedLanguages  []string        `json:"supported_languages"`
	ToolCount           int             `json:"tool_count"`
	Tools               []MCPToolInfo   `json:"tools"`
	ClientConfigExample json.RawMessage `json:"client_config_example"`
	// Extensions are the top-level fields an extension adds (mcptool.InfoExtension),
	// written after the fields above. Empty in a Community binary.
	Extensions map[string]any `json:"-"`
}

// MarshalJSON writes the extension's fields, sorted by name, after the core's.
func (m MCPInfo) MarshalJSON() ([]byte, error) {
	type plain MCPInfo
	raw, err := jsoncodec.Marshal(plain(m))
	if err != nil || len(m.Extensions) == 0 || len(raw) < 2 || raw[len(raw)-1] != '}' {
		return raw, err
	}
	names := make([]string, 0, len(m.Extensions))
	for name := range m.Extensions {
		names = append(names, name)
	}
	sort.Strings(names)
	out := append([]byte(nil), raw[:len(raw)-1]...)
	for _, name := range names {
		key, err := jsoncodec.Marshal(name)
		if err != nil {
			return nil, err
		}
		value, err := jsoncodec.Marshal(m.Extensions[name])
		if err != nil {
			return nil, err
		}
		out = append(out, ',')
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, value...)
	}
	return append(out, '}'), nil
}

// tryLoadToolSchemas has the same origin as loadToolSchemas, but returns nil instead of panic when it cannot be read or fails to parse.
// For use by info endpoint fault tolerance. After getting it, stack it one layer according to locale, and have the same answer as tools/list:
// kn_version and draft_revision are left out while the licence does not cover knowledge-network versions.
func tryLoadToolSchemas(locale *mcpLocaleBundle, toolKey string) (input, output json.RawMessage) {
	if input, output, ok := lifecycleToolSchemas(toolKey); ok {
		return locale.OverlaySchemas(toolKey, input, output)
	}
	data, err := schemasFS.ReadFile(fmt.Sprintf("schemas/%s.json", toolKey))
	if err != nil {
		return nil, nil
	}
	var wrapper toolSchemaFile
	if err := jsoncodec.Unmarshal(data, &wrapper); err != nil {
		return nil, nil
	}
	if isBusinessTool(toolKey) {
		wrapper.InputSchema = offerBKNContext(wrapper.InputSchema)
	}
	wrapper.InputSchema = knversionkit.OfferKnVersion(wrapper.InputSchema)
	input, output = locale.OverlaySchemas(toolKey, wrapper.InputSchema, wrapper.OutputSchema)
	if !knversionkit.Offered() {
		input = knversionkit.WithoutKnVersion(input)
	}
	return input, output
}

// BuildMCPInfo builds the MCP self-description in the baseline locale.
// Request-facing callers use BuildMCPInfoForLocale.
func BuildMCPInfo(endpoint string) (*MCPInfo, error) {
	return BuildMCPInfoForLocale(endpoint, defaultMCPLocale)
}

// BuildMCPInfoForLocale builds the MCP self-description using the requested
// effective locale. endpoint is the public MCP Streamable HTTP address.
func BuildMCPInfoForLocale(endpoint, localeName string) (*MCPInfo, error) {
	info, err := buildMCPInfoForLocale(endpoint, localeName)
	if err != nil {
		return nil, err
	}
	info.Extensions = mcptool.InfoExtensionFields(endpoint, info.Language)
	return info, nil
}

// BuildBaseMCPInfoForLocale is the document without the fields an extension
// adds. An extension that derives such a field from the catalogue builds the
// catalogue with this, so it does not call itself.
func BuildBaseMCPInfoForLocale(endpoint, localeName string) (*MCPInfo, error) {
	return buildMCPInfoForLocale(endpoint, localeName)
}

func buildMCPInfoForLocale(endpoint, localeName string) (*MCPInfo, error) {
	data, err := schemasFS.ReadFile("schemas/tools_meta.json")
	if err != nil {
		return nil, fmt.Errorf("read tools_meta.json: %w", err)
	}
	var meta map[string]ToolMeta
	if err := jsoncodec.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("parse tools_meta.json: %w", err)
	}
	// Resolve localized text from the same resource bundle as tools/list.

	// Use the same set of judgments based on the current gear as tools/list: decorated tools bring paid parameters,
	// Unauthorized enterprise tools do not appear. If the two places are inconsistent, the endpoint is worse than not existing - its.
	// The purpose is to let people see their capabilities clearly without shaking hands.
	type entry struct {
		key  string
		info MCPToolInfo
	}
	locale := loadMCPLocaleBundle(localeName)
	all := make([]entry, 0, len(meta))
	for key := range meta {
		// Unassembled tools cannot appear here: the purpose of this endpoint is to "see the capabilities without shaking hands",
		// Broadcasting a tools/call entry that will answer "No such tool" is worse than not broadcasting at all.
		// The full profile never assembles the gateway, and the sandbox toolkit is
		// rendered from this list, so a gateway tool here would reach both.
		if _, gateway := gatewayTools[key]; gateway {
			continue
		}
		m := locale.ToolMeta(key)
		in, out := tryLoadToolSchemas(locale, key)
		if d, ok := mcptool.DecoratorFor(key); ok && d.Allowed() {
			m, in, out = decoratedVariant(locale.locale, key, m, in, out)
		}
		all = append(all, entry{key, MCPToolInfo{
			Name:         m.Name,
			Title:        m.Title,
			Group:        m.Group,
			GroupTitle:   m.GroupTitle,
			Order:        m.Order,
			Description:  m.Description,
			InputSchema:  in,
			OutputSchema: out,
		}})
	}
	// Community binary here is an empty loop. Late-bound extension tools are
	// rendered last, from the definitions of everything else, like tools/list.
	var late []mcptool.ExtraTool
	for _, t := range mcptool.Extras() {
		if !t.Allowed() {
			continue
		}
		if t.Localize != nil || t.HandleFor != nil {
			late = append(late, t)
			continue
		}
		all = append(all, extraEntry(t, mcptool.Env{Locale: locale.locale}))
	}
	catalogue := make([]mcptool.Definition, 0, len(all))
	for _, e := range all {
		catalogue = append(catalogue, mcptool.Definition{Key: e.key, Name: e.info.Name, Description: e.info.Description,
			Input: e.info.InputSchema, Output: e.info.OutputSchema})
	}
	for _, t := range late {
		all = append(all, extraEntry(t, mcptool.Env{Locale: locale.locale, Tools: catalogue}))
	}

	// Sort by tool key, not by external name. Currently tools_meta.json is the same as locales/en-US.
	// The name here is always equal to the key, and the results of the two arrangements are the same - but that is a coincidence, change the name in the locale.
	// The order on the community side has changed accordingly.
	// Stable sorting: The assembly period has ensured that the keys are non-duplicate (toolBuilder.claimName), and the stable sorting is.
	// The second insurance - when duplication occurs, at least the sequence will not jitter between the two processes.
	sort.SliceStable(all, func(i, j int) bool { return all[i].key < all[j].key })

	tools := make([]MCPToolInfo, 0, len(all))
	for _, e := range all {
		tools = append(tools, e.info)
	}

	// Accept-Language belongs in the example because this block is what an
	// integrator copies. MCP defines no locale field, so the transport header is
	// the only channel; omitting it falls back to the service default language.
	cfg, _ := jsoncodec.Marshal(map[string]any{
		"mcpServers": map[string]any{
			serverName: map[string]any{
				"url": endpoint,
				"headers": map[string]string{
					"Authorization":   "Bearer <access-token>",
					"Accept-Language": locale.locale,
				},
			},
		},
	})

	return &MCPInfo{
		Service:             serverName,
		Endpoint:            endpoint,
		Protocol:            "MCP / JSON-RPC 2.0 (initialize → tools/list → tools/call)",
		Transport:           "Streamable HTTP",
		Auth:                "Bearer credential via Authorization header — an OAuth access token, or a long-lived user-issued AppKey (prefix bak_). No other headers required.",
		Language:            locale.locale,
		SupportedLanguages:  []string{defaultMCPLocale, "en-US"},
		ToolCount:           len(tools),
		Tools:               tools,
		ClientConfigExample: cfg,
	}, nil
}

// extraEntry describes one enterprise tool the way tools/list advertises it.
func extraEntry(t mcptool.ExtraTool, env mcptool.Env) struct {
	key  string
	info MCPToolInfo
} {
	v := extraVariant(t, env)
	t.Input = v.Input
	return struct {
		key  string
		info MCPToolInfo
	}{t.Key, MCPToolInfo{
		Name: t.Name, Title: v.Title, Group: t.Group, GroupTitle: v.GroupTitle, Order: t.Order,
		Description: v.Description, InputSchema: extraInputSchema(t), OutputSchema: v.Output,
	}}
}
