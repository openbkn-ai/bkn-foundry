// Copyright 2026 openbkn.ai
// Copyright The openbkn.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mcp

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io/fs"
	"log"
	"strconv"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

const defaultMCPLocale = "zh-CN"

// compactInstructionsResource holds the server instructions of the compact
// profile. A locale without its own copy falls back to the default locale's.
const compactInstructionsResource = "instructions_compact.txt"

// compactDescriptionsResource holds the short definitions of the compact
// profile (see compactEdits).
const compactDescriptionsResource = "compact_descriptions.json"

type mcpLocaleBundle struct {
	locale              string
	instructions        string
	compactInstructions string
	toolMeta            map[string]ToolMeta
	schemaDescriptions  map[string]map[string]string
	compactDescriptions map[string]map[string]any
}

// localeBundles memoises the parsed bundles.
//
// /mcp/info builds one per request, and each build re-reads and re-decodes
// three embedded files. A bundle is immutable once constructed and the set of
// locales is closed, so caching them is free of the usual staleness risk.
var localeBundles sync.Map // normalised locale -> *mcpLocaleBundle

func loadMCPLocaleBundle(locale string) *mcpLocaleBundle {
	normalized := string(i18n.ResolveLanguage(locale))
	if cached, ok := localeBundles.Load(normalized); ok {
		return cached.(*mcpLocaleBundle)
	}
	bundle := buildMCPLocaleBundle(normalized)
	localeBundles.Store(normalized, bundle)
	return bundle
}

const mcpResourcePrefix = "agentRetrieval.MCP.Resource."

// init installs immutable embedded copy before any MCP handler can render it.
func init() {
	bundles, err := loadMCPMessages(schemasFS)
	if err != nil {
		panic(err)
	}
	for index := range bundles {
		i18n.RegisterI18n(&bundles[index])
	}
	if err := i18n.ValidateMessageBundles(); err != nil {
		panic(err)
	}
}

// loadMCPMessages loads resource data only; language selection and template
// execution belong to comm-go/i18n. Instructions/code may contain literal {{.
func loadMCPMessages(resources fs.FS) ([]i18n.I18nMessages, error) {
	names := map[string]bool{}
	for _, language := range []i18n.Language{i18n.SimplifiedChinese, i18n.AmericanEnglish} {
		entries, err := fs.ReadDir(resources, "schemas/locales/"+string(language))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				names[entry.Name()] = true
			}
		}
	}
	for _, required := range []string{"instructions.txt", compactInstructionsResource, "tools_meta.json", "schema_descriptions.json", compactDescriptionsResource} {
		if !names[required] {
			return nil, fmt.Errorf("missing required MCP resource %s", required)
		}
	}
	bundles := make([]i18n.I18nMessages, 0, 2)
	for _, language := range []i18n.Language{i18n.SimplifiedChinese, i18n.AmericanEnglish} {
		messages := map[string]string{}
		for name := range names {
			content, err := readMCPResource(resources, string(language), name)
			// The default tool metadata is structural; description overlays are optional
			// for the language already used by the baseline schemas.
			if err != nil && language == i18n.SimplifiedChinese {
				switch name {
				case "tools_meta.json":
					data, readErr := fs.ReadFile(resources, "schemas/tools_meta.json")
					content = string(data)
					err = readErr
				case "schema_descriptions.json":
					content = "{}"
					err = nil
				}
			}
			if err != nil {
				return nil, fmt.Errorf("MCP locale %s resource %s: %w", language, name, err)
			}
			content = strings.TrimSpace(content)
			if content == "" {
				return nil, fmt.Errorf("empty MCP locale %s resource %s", language, name)
			}
			if strings.HasSuffix(name, ".json") && !json.Valid([]byte(content)) {
				return nil, fmt.Errorf("invalid MCP locale %s JSON resource %s", language, name)
			}
			// Validate structured resources before installing any global messages.
			var decodeErr error
			switch name {
			case "tools_meta.json":
				var metadata map[string]ToolMeta
				decodeErr = json.Unmarshal([]byte(content), &metadata)
			case "schema_descriptions.json":
				var descriptions map[string]map[string]string
				decodeErr = json.Unmarshal([]byte(content), &descriptions)
			case compactDescriptionsResource:
				var edits map[string]map[string]any
				decodeErr = json.Unmarshal([]byte(content), &edits)
			}
			if decodeErr != nil {
				return nil, fmt.Errorf("invalid MCP locale %s resource %s: %w", language, name, decodeErr)
			}
			messages[mcpResourcePrefix+name] = `{{printf "%s" ` + strconv.Quote(content) + `}}`
		}
		bundles = append(bundles, i18n.I18nMessages{Locale: language, Messages: messages})
	}
	if len(bundles[0].Messages) != len(bundles[1].Messages) {
		return nil, fmt.Errorf("MCP language message keys differ")
	}
	for key := range bundles[0].Messages {
		if _, exists := bundles[1].Messages[key]; !exists {
			return nil, fmt.Errorf("MCP language missing key %s", key)
		}
	}
	return bundles, nil
}

func buildMCPLocaleBundle(normalized string) *mcpLocaleBundle {
	bundle := &mcpLocaleBundle{locale: normalized}
	bundle.instructions = bundle.Resource("instructions.txt")
	bundle.compactInstructions = bundle.Resource(compactInstructionsResource)
	if err := jsoncodec.Unmarshal([]byte(bundle.Resource("tools_meta.json")), &bundle.toolMeta); err != nil {
		panic(err)
	}
	if err := jsoncodec.Unmarshal([]byte(bundle.Resource("schema_descriptions.json")), &bundle.schemaDescriptions); err != nil {
		panic(err)
	}
	if err := jsoncodec.Unmarshal([]byte(bundle.Resource(compactDescriptionsResource)), &bundle.compactDescriptions); err != nil {
		panic(err)
	}
	return bundle
}

func readMCPResource(resources fs.FS, locale, resource string) (string, error) {
	path := fmt.Sprintf("schemas/locales/%s/%s", locale, resource)
	data, err := fs.ReadFile(resources, path)
	if err != nil {
		return "", err
	}
	return stripMCPResourceLicenseHeader(string(data)), nil
}

func stripMCPResourceLicenseHeader(content string) string {
	if !strings.HasPrefix(content, "/*") {
		return content
	}

	end := strings.Index(content, "*/")
	if end == -1 {
		return content
	}
	header := content[:end+2]
	if !strings.Contains(header, "Copyright") || !strings.Contains(header, "openbkn.ai") {
		return content
	}
	return strings.TrimLeft(content[end+2:], "\r\n")
}

func (b *mcpLocaleBundle) ServerInstructions() string {
	return b.instructions
}

// CompactServerInstructions returns the instructions for the compact profile.
// They route only between the tools that profile publishes, so they must not
// name a tool that /mcp-compact does not offer.
func (b *mcpLocaleBundle) CompactServerInstructions() string {
	return b.compactInstructions
}

func (b *mcpLocaleBundle) Resource(name string) string {
	text, err := i18n.Render(i18n.Language(b.locale), mcpResourcePrefix+name, nil)
	if err != nil {
		log.Printf("WARN: cannot render MCP resource: %v", err)
	}
	return text
}

// ToolMeta returns the tool's metadata for the bundle's locale.
//
// A locale file translates; it does not re-model. So the localized entry
// overlays only the fields it actually carries and everything else falls back
// to the base file — a translator who adds a title but no group must not drop
// the tool out of its group, and Order is a layout decision that has no reason
// to differ between languages at all.
//
// Name is deliberately not overlayable. It is the identifier a tools/call
// carries, and a locale file that renamed it would give the same tool two
// different names depending on the deployment's language — every client
// integration written against one would break on the other. Before Title
// existed a locale file could set it, which was the only way to localise how a
// tool reads; now that Title is where display names live, that door closes.
func (b *mcpLocaleBundle) ToolMeta(toolKey string) ToolMeta {
	meta := loadToolMeta(toolKey)
	if b.toolMeta == nil {
		return meta
	}
	localized, ok := b.toolMeta[toolKey]
	if !ok {
		return meta
	}
	if localized.Title != "" {
		meta.Title = localized.Title
	}
	if localized.Group != "" {
		meta.Group = localized.Group
	}
	if localized.GroupTitle != "" {
		meta.GroupTitle = localized.GroupTitle
	}
	if localized.Order != 0 {
		meta.Order = localized.Order
	}
	if localized.Description != "" {
		meta.Description = localized.Description
	}
	if localized.Gateway != nil {
		meta.Gateway = localizeGatewayCard(meta.Gateway, localized.Gateway)
	}
	return meta
}

// localizeGatewayCard overlays a locale's gateway copy field by field, so a
// locale translates the text and inherits keywords and examples it does not
// restate. It returns a new card: the baseline is shared by every request.
func localizeGatewayCard(base, localized *GatewayCard) *GatewayCard {
	card := GatewayCard{}
	if base != nil {
		card = *base
	}
	overlay := func(into *string, from string) {
		if from != "" {
			*into = from
		}
	}
	overlay(&card.Summary, localized.Summary)
	overlay(&card.UseWhen, localized.UseWhen)
	overlay(&card.NotFor, localized.NotFor)
	overlay(&card.NextStep, localized.NextStep)
	if len(localized.Keywords) > 0 {
		card.Keywords = localized.Keywords
	}
	if len(localized.ExampleArguments) > 0 {
		card.ExampleArguments = localized.ExampleArguments
	}
	return &card
}

func (b *mcpLocaleBundle) ToolSchemas(toolKey string) (input, output json.RawMessage) {
	input, output = loadToolSchemas(toolKey)
	return b.OverlaySchemas(toolKey, input, output)
}

// OverlaySchemas applies the locale's description overlay to schemas the caller
// already has. Split out of ToolSchemas for /mcp/info, which loads its schemas
// its own way (nil instead of a panic when a file is missing) but has to end up
// with the same text tools/list serves.
func (b *mcpLocaleBundle) OverlaySchemas(
	toolKey string,
	input, output json.RawMessage,
) (json.RawMessage, json.RawMessage) {
	if b == nil || b.schemaDescriptions == nil {
		return input, output
	}
	replacements := b.schemaDescriptions[toolKey]
	if len(replacements) == 0 {
		return input, output
	}

	// A broken overlay degrades to the baseline schema. /mcp/info rebuilds this
	// per request through tryLoadToolSchemas, whose contract is to tolerate bad
	// resources — panicking here would have broken that promise and turned a
	// translation defect into a failed request.
	wrapped, err := marshalToolSchema(input, output)
	if err != nil {
		log.Printf("WARN: MCP overlay for %s: cannot wrap base schema, serving baseline: %v", toolKey, err)
		return input, output
	}
	var schema any
	if err := jsoncodec.Unmarshal(wrapped, &schema); err != nil {
		log.Printf("WARN: MCP overlay for %s: base schema is not valid JSON, serving baseline: %v", toolKey, err)
		return input, output
	}
	root, ok := schema.(map[string]any)
	if !ok {
		log.Printf("WARN: MCP overlay for %s: base schema root is not an object, serving baseline", toolKey)
		return input, output
	}
	for path, value := range replacements {
		setNested(root, strings.Split(path, "."), value)
	}
	// Localized schemas are still MCP tool declarations. Keep their byte-stable
	// representation aligned with the unlocalized embedded declaration.
	rawInput, err := jsoncodec.Marshal(root["input_schema"], jsonv2.Deterministic(true))
	if err != nil {
		log.Printf("WARN: MCP overlay for %s: cannot marshal localized input schema, serving baseline: %v", toolKey, err)
		return input, output
	}
	// A tool without an output schema has none to translate; marshalling the
	// missing key would publish the literal null.
	if len(output) == 0 {
		return rawInput, output
	}
	rawOutput, err := jsoncodec.Marshal(root["output_schema"], jsonv2.Deterministic(true))
	if err != nil {
		log.Printf("WARN: MCP overlay for %s: cannot marshal localized output schema, serving baseline: %v", toolKey, err)
		return input, output
	}
	return rawInput, rawOutput
}

func marshalToolSchema(input, output json.RawMessage) ([]byte, error) {
	return jsoncodec.Marshal(toolSchemaFile{
		InputSchema:  input,
		OutputSchema: output,
	})
}

// setNested sets the value at path, or removes it when value is nil. A path
// whose parent does not exist is ignored.
func setNested(root map[string]any, path []string, value any) {
	var current any = root
	for i, segment := range path {
		obj, ok := current.(map[string]any)
		if !ok {
			return
		}
		if i == len(path)-1 {
			if value == nil {
				delete(obj, segment)
			} else {
				obj[segment] = value
			}
			return
		}
		current = obj[segment]
	}
}
