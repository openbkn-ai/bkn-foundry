// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/knversionkit"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/extension/mcptool"
)

// toolBuilder assembles the MCP tool surface: core's tools, whatever the
// enterprise code line plugged in, and the per-request decisions that keep an
// under-licensed enterprise binary indistinguishable from a community one.
//
// It exists so the licence-aware parts live in exactly one place. A hook copied
// into sixteen call sites is a hook that will be missing from the seventeenth.
type toolBuilder struct {
	locale *mcpLocaleBundle

	// pending holds what to register, in registration order.
	pending []pendingTool
	// names maps an advertised tool name to whatever claimed it, so a
	// collision fails at assembly instead of silently dropping a tool.
	names map[string]string
	// keys is the same guard for the ordering key. /mcp/info sorts by key, so
	// two entries sharing one — an ExtraTool keyed after a core tool but
	// advertised under another name — would order unpredictably between runs.
	keys map[string]string
	// patched holds the decorated variant of a core tool, advertised only
	// while the licence covers the decorator.
	patched map[string]mcp.Tool
	// unversioned holds a core tool without kn_version and draft_revision,
	// advertised while the licence does not cover knowledge-network versions.
	unversioned map[string]mcp.Tool
	// gated maps an enterprise tool's advertised name to its declaration, for
	// the visibility filter.
	gated map[string]mcptool.ExtraTool
}

type pendingTool struct {
	key     string
	tool    mcp.Tool
	handler mcptool.Handler
}

func newToolBuilder(locale *mcpLocaleBundle) *toolBuilder {
	return &toolBuilder{
		locale:      locale,
		names:       map[string]string{},
		keys:        map[string]string{},
		patched:     map[string]mcp.Tool{},
		unversioned: map[string]mcp.Tool{},
		gated:       map[string]mcptool.ExtraTool{},
	}
}

// add registers a core tool, taking metadata and schemas from the locale
// bundle.
func (b *toolBuilder) add(key string, h mcptool.Handler) {
	in, out := b.locale.ToolSchemas(key)
	if knversionkit.HasKnVersionProperty(in) {
		h = knversionkit.WithKnVersion(h)
	}
	b.addWith(key, b.locale.ToolMeta(key), in, out, h)
}

// addWith is where a core tool meets its decorator, if it has one.
//
// The tool is registered with core's own schema and the patched variant is kept
// aside. Which one gets advertised is decided when tools/list is answered, not
// here: registration is unconditional, so an unlicensed binary would otherwise
// publish a paid parameter in its schema and stop being byte-identical to
// community. The handler is wrapped either way — Wrap re-checks the licence on
// every call and falls back to core's own result when it does not hold.
func (b *toolBuilder) addWith(key string, meta ToolMeta, in, out json.RawMessage, h mcptool.Handler) {
	b.claimName(meta.Name, key)
	if d, ok := mcptool.DecoratorFor(key); ok {
		patchedMeta, patchedIn, patchedOut := decoratedVariant(b.locale.locale, key, meta, in, out)
		b.patched[meta.Name] = newToolWithSchemas(patchedMeta, patchedIn, patchedOut)
		h = d.Wrap(h)
	}
	if knversionkit.HasKnVersionProperty(in) {
		b.unversioned[meta.Name] = newToolWithSchemas(meta, knversionkit.WithoutKnVersion(in), out)
	}
	b.pending = append(b.pending, pendingTool{key, newToolWithSchemas(meta, in, out), h})
}

// decoratedVariant is what a licensed caller sees of a decorated tool: core's
// wording and schemas, replaced by the decorator's variant and patched input.
func decoratedVariant(locale, key string, meta ToolMeta, in, out json.RawMessage) (ToolMeta, json.RawMessage, json.RawMessage) {
	d, ok := mcptool.DecoratorFor(key)
	if !ok {
		return meta, in, out
	}
	if d.Variant != nil {
		v := d.Variant(mcptool.Env{Locale: locale}, mcptool.Variant{
			Title: meta.Title, GroupTitle: meta.GroupTitle, Description: meta.Description,
			Input: in, Output: out, Gateway: meta.Gateway,
		})
		if v.Title != "" {
			meta.Title = v.Title
		}
		if v.GroupTitle != "" {
			meta.GroupTitle = v.GroupTitle
		}
		if v.Description != "" {
			meta.Description = v.Description
		}
		if len(v.Input) > 0 {
			in = v.Input
		}
		if len(v.Output) > 0 {
			out = v.Output
		}
		if v.Gateway != nil {
			meta.Gateway = v.Gateway
		}
	}
	return meta, d.Patch(in), out
}

// extraVariant renders an extension tool for one locale; late-bound tools see
// the definitions of the tools assembled before them.
func extraVariant(t mcptool.ExtraTool, env mcptool.Env) mcptool.Variant {
	v := mcptool.Variant{Title: t.Title, GroupTitle: t.GroupTitle, Description: t.Desc, Input: t.Input, Output: t.Output}
	if t.Localize != nil {
		l := t.Localize(env)
		if l.Title != "" {
			v.Title = l.Title
		}
		if l.GroupTitle != "" {
			v.GroupTitle = l.GroupTitle
		}
		if l.Description != "" {
			v.Description = l.Description
		}
		if len(l.Input) > 0 {
			v.Input = l.Input
		}
		if len(l.Output) > 0 {
			v.Output = l.Output
		}
		v.Gateway = l.Gateway
	}
	return v
}

// extraSchemas is the input (with bkn_context offered for business tools) and
// output schema an extension tool advertises in the locale.
func extraSchemas(t mcptool.ExtraTool, locale string) (json.RawMessage, json.RawMessage) {
	v := extraVariant(t, mcptool.Env{Locale: locale})
	t.Input = v.Input
	return extraInputSchema(t), v.Output
}

// addExtras appends the enterprise-only tools. In a community binary the
// registry is empty and this is a no-op loop: the tools are absent from the
// catalogue rather than present-and-refusing.
func (b *toolBuilder) addExtras() {
	var late []mcptool.ExtraTool
	for _, t := range mcptool.Extras() {
		if t.Localize != nil || t.HandleFor != nil {
			late = append(late, t)
			continue
		}
		b.addExtra(t, mcptool.Env{Locale: b.locale.locale})
	}
	// Late-bound tools are rendered from the tools assembled so far.
	env := mcptool.Env{Locale: b.locale.locale, Tools: b.definitions()}
	for _, t := range late {
		b.addExtra(t, env)
	}
}

func (b *toolBuilder) addExtra(t mcptool.ExtraTool, env mcptool.Env) {
	b.claimName(t.Name, t.Key)
	b.gated[t.Name] = t
	v := extraVariant(t, env)
	meta := ToolMeta{Name: t.Name, Title: v.Title, Group: t.Group, GroupTitle: v.GroupTitle, Order: t.Order, Description: v.Description, Gateway: v.Gateway}
	t.Input = v.Input
	tool := newToolWithSchemas(meta, extraInputSchema(t), v.Output)
	if t.Annotations != nil {
		tool.Annotations = *t.Annotations
		tool.Annotations.Title = meta.Title
	}
	handler := t.Handle
	if t.HandleFor != nil {
		handler = t.HandleFor(env)
	}
	t.Handle = handler
	// Business extensions use the same lifecycle context as core tools.
	// Control-plane extensions bootstrap or manage work and authorize their own
	// resources, so they keep the provider's input schema.
	b.pending = append(b.pending, pendingTool{t.Key, tool, mcptool.Gated(t)})
}

// definitions lists what the builder has assembled, in tool-key order.
func (b *toolBuilder) definitions() []mcptool.Definition {
	out := make([]mcptool.Definition, 0, len(b.pending))
	for _, p := range b.pending {
		out = append(out, mcptool.Definition{
			Key: p.key, Name: p.tool.Name, Title: p.tool.Title, Description: p.tool.Description,
			Input: p.tool.RawInputSchema, Output: p.tool.RawOutputSchema,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// verifyDecoratorsLanded fails assembly if some decorator was registered
// against a tool this builder never assembled.
//
// Such a decorator is inert in a way that looks like it works: /mcp/info walks
// tools_meta.json and stamps the paid parameter onto the entry, while
// tools/list only swaps schemas for tools the builder registered — the two
// descriptions of the same tool disagree, and After never runs. Before the
// lifecycle tools arrived, every advertised key came through the builder and
// this could not happen; eleven of them now bypass it.
//
// The check is a count rather than a name because the socket registry does not
// enumerate keys, and adding that API for a startup assertion would mean
// changing the shared library and bumping every consumer. The count is enough
// to stop the process; the message says where to look.
func (b *toolBuilder) verifyDecoratorsLanded() {
	if registered, landed := mcptool.DecoratorCount(), len(b.patched); registered != landed {
		panic(fmt.Sprintf(
			"mcp: %d decorator(s) registered but only %d landed on an assembled tool — a decorator on a tool this builder does not assemble (a lifecycle tool, say) would show up in /mcp/info and nowhere else",
			registered, landed))
	}
}

// claimName records who advertises a tool name and panics on a collision.
//
// This is the one way an extension could break the promise that community
// behaviour is unchanged: an ExtraTool named after a core tool would replace it
// in mcp-go's registry — later registration wins, silently — and the community
// tool would simply vanish from tools/list with nothing logged. The socket
// cannot catch it at Register time, because core's names are only resolved
// here, once the locale is known.
func (b *toolBuilder) claimName(name, key string) {
	if prev, dup := b.names[name]; dup {
		panic(fmt.Sprintf("mcp: tool name %q is claimed by both %q and %q — registering both would silently drop one", name, prev, key))
	}
	if prev, dup := b.keys[key]; dup {
		panic(fmt.Sprintf("mcp: tool key %q is claimed by both %q and %q — /mcp/info orders by key, so the two would swap places between runs", key, prev, name))
	}
	b.names[name] = key
	b.keys[key] = name
}

// claimLifecycleNames records the tracing lifecycle tools' advertised names.
//
// They are added to the server directly by registerLifecycleTools, not through
// this builder, so without this they would be invisible to the collision check
// and an ExtraTool could take one of their names — silently, because mcp-go's
// AddTool lets the later registration win.
func (b *toolBuilder) claimLifecycleNames() {
	for key := range lifecycleToolNames {
		b.claimName(b.locale.ToolMeta(key).Name, key)
	}
}

// filter is mcp-go's ToolFilterFunc: it decides what tools/list shows, per
// request, against the licence in force at that moment.
//
// Three jobs. Enterprise tools the licence does not cover are dropped, so the
// catalogue matches what a community binary would show. Decorated core tools
// are swapped for their patched variant only while the decorator is covered,
// so the paid parameter appears and disappears with the licence instead of
// being baked in at boot. Core tools lose kn_version and draft_revision while
// the licence does not cover knowledge-network versions.
//
// This is also what makes a licence installed later take effect without a
// restart: the registry is frozen, the answer is not.
func (b *toolBuilder) filter(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	versions := knversionkit.Offered()
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if extra, isExtra := b.gated[t.Name]; isExtra {
			if extra.Allowed() {
				out = append(out, t)
			}
			continue
		}
		// The patched variant keeps kn_version: decorators are paid, so a
		// licence that covers one covers knowledge-network versions too.
		if patched, hasPatch := b.patched[t.Name]; hasPatch {
			if d, ok := mcptool.DecoratorFor(b.names[t.Name]); ok && d.Allowed() {
				out = append(out, patched)
				continue
			}
		}
		if unversioned, ok := b.unversioned[t.Name]; ok && !versions {
			out = append(out, unversioned)
			continue
		}
		out = append(out, t)
	}
	return out
}

// attach installs the assembled tools on the server.
func (b *toolBuilder) attach(srv *server.MCPServer) {
	for _, p := range b.pending {
		srv.AddTool(p.tool, p.handler)
	}
}

// extraByName finds the enterprise declaration advertised as name or keyed by it.
func extraByName(name string) (mcptool.ExtraTool, bool) {
	for _, t := range mcptool.Extras() {
		if t.Name == name || t.Key == name {
			return t, true
		}
	}
	return mcptool.ExtraTool{}, false
}

// traceIsOpaque reports whether the tool's data must stay out of Trace.
func traceIsOpaque(name string) bool {
	t, ok := extraByName(name)
	return ok && t.Trace != nil && t.Trace.Opaque
}

func traceIdentityKeys(name string) []string {
	if t, ok := extraByName(name); ok && t.Trace != nil {
		return t.Trace.IdentityKeys
	}
	return nil
}

func traceKeepsBKNContext(name string) bool {
	t, ok := extraByName(name)
	return ok && t.Trace != nil && t.Trace.KeepBKNContext
}
