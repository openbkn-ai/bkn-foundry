// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package permissionguide turns object-type access limits into guidance an
// agent can relay: what was withheld and where the user can request more.
//
// It only restates signals ontology-query already gave the caller (a 403, the
// effective property levels, the row-filter flag). It never infers a limit
// from an empty result or an empty value, and it never names or links an
// object type the caller may not view.
package permissionguide

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	infraErr "github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

const (
	resourceTypeObjectType = "object_type"
	operationQueryData     = "query_data"

	// visibilityTTL bounds how long a view_detail probe is reused for one
	// caller and object type. A revoked grant can keep a link alive for this
	// long; the link itself grants nothing, Studio checks again.
	visibilityTTL        = time.Minute
	visibilityCacheLimit = 4096
)

// scopeCodes are the Studio requestPermission values for each scope.
var scopeCodes = map[interfaces.PermissionRequestScope]string{
	interfaces.PermissionScopeGrant:          "1",
	interfaces.PermissionScopeRowFilter:      "2",
	interfaces.PermissionScopePropertyGrants: "3",
}

// ObjectTypeReader reads an object type definition without a permission check.
// It is used for the display name only after the caller's view_detail has been
// confirmed.
type ObjectTypeReader interface {
	GetObjectTypeDetail(ctx context.Context, knID string, otIds []string, includeDetail bool) ([]*interfaces.ObjectType, error)
}

// Guide builds PermissionGuidance for object-type tool calls.
type Guide struct {
	disabled     bool
	pathTemplate string
	schemas      interfaces.ObjectSchemaAccess
	objectTypes  ObjectTypeReader
	publisher    notify.Publisher
	now          func() time.Time

	mu      sync.Mutex
	visible map[string]visibility
}

type visibility struct {
	viewable bool
	name     string
	expires  time.Time
}

// Option configures a Guide.
type Option func(*Guide)

// WithPublisher sends refusals that carry a request link to the caller as
// in-app notifications too (see NotifyRefusal). Without it NotifyRefusal does
// nothing.
func WithPublisher(publisher notify.Publisher) Option {
	return func(g *Guide) { g.publisher = publisher }
}

// New returns a Guide. schemas answers whether the caller may view an object
// type (ontology-query's /schema requires view_detail); objectTypes supplies
// its display name.
func New(cfg config.PermissionRequestConfig, schemas interfaces.ObjectSchemaAccess, objectTypes ObjectTypeReader,
	opts ...Option) *Guide {
	g := &Guide{
		disabled:     cfg.Disabled,
		pathTemplate: strings.TrimSpace(cfg.PathTemplate),
		schemas:      schemas,
		objectTypes:  objectTypes,
		now:          time.Now,
		visible:      map[string]visibility{},
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// ForObjectTypeError returns guidance when err is a permission refusal of a
// call that targeted one object type, and nil for every other error.
func (g *Guide) ForObjectTypeError(ctx context.Context, err error, knID, otID string) *interfaces.PermissionGuidance {
	if g == nil || knID == "" || otID == "" {
		return nil
	}
	if status, ok := infraErr.HTTPStatus(err); !ok || status != http.StatusForbidden {
		return nil
	}
	return g.build(ctx, knID, otID, []interfaces.PermissionShortfall{{
		Scope: interfaces.PermissionScopeGrant, Operations: []string{operationQueryData},
	}})
}

// ForObjectTypeDenial is ForObjectTypeError for tools whose 403 may come from
// a resource other than the object type (for example, a logic property's tool).
// It answers only when ontology-query's refusal names this object type.
func (g *Guide) ForObjectTypeDenial(ctx context.Context, err error, knID, otID string) *interfaces.PermissionGuidance {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) ||
		!strings.Contains(fmt.Sprint(httpErr.ErrorDetails), "object_type:"+knID+"/"+otID) {
		return nil
	}
	return g.ForObjectTypeError(ctx, err, knID, otID)
}

// ForObjectQuery returns guidance for a successful query whose result was
// masked or narrowed, and nil when every returned property was full and no
// row filter applied.
//
// effective covers every property of the object type, not only the returned
// ones, so it is narrowed to the requested properties when the caller chose
// them; an empty list means all properties were returned.
func (g *Guide) ForObjectQuery(ctx context.Context, knID, otID string, requested []string,
	effective map[string]interfaces.PropertyAccessLevel, rowFilterApplied bool) *interfaces.PermissionGuidance {
	if g == nil || knID == "" || otID == "" {
		return nil
	}
	var shortfalls []interfaces.PermissionShortfall
	if restricted := restrictedProperties(effective, requested); len(restricted) > 0 {
		shortfalls = append(shortfalls, interfaces.PermissionShortfall{
			Scope: interfaces.PermissionScopePropertyGrants, Properties: restricted,
		})
	}
	if rowFilterApplied {
		shortfalls = append(shortfalls, interfaces.PermissionShortfall{Scope: interfaces.PermissionScopeRowFilter})
	}
	if len(shortfalls) == 0 {
		return nil
	}
	return g.build(ctx, knID, otID, shortfalls)
}

// ForObjectTypeImpact builds guidance from an explicit permission impact. It
// is used by multi-object queries, where each object type needs its own request
// link and there is no single effective-permissions map.
func (g *Guide) ForObjectTypeImpact(ctx context.Context, knID, otID string,
	properties []string, rowFilterApplied bool) *interfaces.PermissionGuidance {
	if g == nil || knID == "" || otID == "" {
		return nil
	}
	var shortfalls []interfaces.PermissionShortfall
	if len(properties) > 0 {
		properties = append([]string(nil), properties...)
		sort.Strings(properties)
		unique := properties[:0]
		for _, property := range properties {
			if len(unique) == 0 || unique[len(unique)-1] != property {
				unique = append(unique, property)
			}
		}
		shortfalls = append(shortfalls, interfaces.PermissionShortfall{
			Scope: interfaces.PermissionScopePropertyGrants, Properties: unique,
		})
	}
	if rowFilterApplied {
		shortfalls = append(shortfalls, interfaces.PermissionShortfall{Scope: interfaces.PermissionScopeRowFilter})
	}
	if len(shortfalls) == 0 {
		return nil
	}
	return g.build(ctx, knID, otID, shortfalls)
}

// restrictedProperties lists properties whose raw value was withheld. A
// property the caller cannot see at all (none) is absent from the map by
// design and stays unmentioned.
func restrictedProperties(effective map[string]interfaces.PropertyAccessLevel, requested []string) []string {
	var wanted map[string]bool
	if len(requested) > 0 {
		wanted = make(map[string]bool, len(requested))
		for _, name := range requested {
			wanted[name] = true
		}
	}
	var names []string
	for name, level := range effective {
		if level != interfaces.PropertyAccessFull && (wanted == nil || wanted[name]) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (g *Guide) build(ctx context.Context, knID, otID string,
	shortfalls []interfaces.PermissionShortfall) *interfaces.PermissionGuidance {
	guidance := &interfaces.PermissionGuidance{
		Resource: interfaces.PermissionGuidanceResource{
			Type: resourceTypeObjectType, ID: knID + "/" + otID, KnID: knID, OtID: otID,
		},
		Shortfalls: shortfalls,
	}
	linked := false
	if g.canRequest(ctx) {
		// Studio's request dialog needs the object type page; a caller who
		// cannot view it gets no link and no name, only the refusal.
		if seen := g.lookup(ctx, knID, otID); seen.viewable {
			guidance.Resource.Name = seen.name
			// Without a known public origin the link stays relative to the Studio host.
			origin := common.GetPublicOriginFromCtx(ctx)
			for i := range guidance.Shortfalls {
				guidance.Shortfalls[i].RequestPermissionURL = origin +
					g.requestPath(ctx, knID, otID, seen.name, guidance.Shortfalls[i])
			}
			linked = true
		}
	}
	guidance.Message = message(ctx, guidance, linked)
	return guidance
}

// message renders the user-facing sentence: one clause per shortfall, then
// the next step. With a link the user is told to wait for approval before
// rerunning, since a submitted request does not change access by itself.
func message(ctx context.Context, guidance *interfaces.PermissionGuidance, linked bool) string {
	name := guidance.Resource.Name
	if name == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceUnnamedObjectType", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		name = localizedText
	}
	var parts []string
	for _, shortfall := range guidance.Shortfalls {
		switch shortfall.Scope {
		case interfaces.PermissionScopeGrant:
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceGrant", map[string]any{"Arg1": name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			parts = append(parts, localizedText)
		case interfaces.PermissionScopePropertyGrants:
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceListSeparator", map[string]any{})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			separator := localizedText
			localizedText, renderErr = i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidancePropertyGrants", map[string]any{"Arg1": name, "Arg2": strings.Join(shortfall.Properties, separator)})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			parts = append(parts, localizedText)
		case interfaces.PermissionScopeRowFilter:
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceRowFilter", map[string]any{"Arg1": name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			parts = append(parts, localizedText)
		}
	}
	if linked {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceRequestHint", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		parts = append(parts, localizedText)
		if actions := requestActions(ctx, guidance.Shortfalls); actions != "" {
			parts = append(parts, actions)
		}
	} else {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceContactAdmin", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		parts = append(parts, localizedText)
	}
	separator := ""
	if language := strings.ToLower(string(common.GetLanguageFromCtx(ctx))); strings.HasPrefix(language, "en") {
		separator = " "
	}
	return strings.Join(parts, separator)
}

// requestActions makes the localized user-facing message actionable by
// carrying the same URLs as the structured shortfalls. Models that summarize
// a successful business result often quote message but omit sibling fields;
// keeping the links in both places prevents that lossy presentation without
// changing what permissions are requested.
func requestActions(ctx context.Context, shortfalls []interfaces.PermissionShortfall) string {
	const separator, suffix = "; ", "."
	var actions []string
	for _, shortfall := range shortfalls {
		if shortfall.RequestPermissionURL == "" {
			continue
		}
		var labelKey string
		switch shortfall.Scope {
		case interfaces.PermissionScopeGrant:
			labelKey = "PermissionGuidanceActionGrant"
		case interfaces.PermissionScopePropertyGrants:
			labelKey = "PermissionGuidanceActionPropertyGrants"
		case interfaces.PermissionScopeRowFilter:
			labelKey = "PermissionGuidanceActionRowFilter"
		default:
			continue
		}
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail."+labelKey, map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		label := localizedText
		if strings.HasPrefix(shortfall.RequestPermissionURL, "http://") ||
			strings.HasPrefix(shortfall.RequestPermissionURL, "https://") {
			actions = append(actions, fmt.Sprintf("[%s](%s)", label, shortfall.RequestPermissionURL))
		} else {
			actions = append(actions, label+": "+shortfall.RequestPermissionURL)
		}
	}
	if len(actions) == 0 {
		return ""
	}
	return strings.Join(actions, separator) + suffix
}

// canRequest reports whether a request link can help this caller. Studio
// offers the request flow to signed-in users only.
func (g *Guide) canRequest(ctx context.Context) bool {
	if g.disabled || g.pathTemplate == "" || g.schemas == nil {
		return false
	}
	auth, ok := common.GetAccountAuthContextFromCtx(ctx)
	return ok && auth != nil && auth.AccountID != "" && auth.AccountType == interfaces.AccessorTypeUser
}

// Query keys of the request dialog's prefill values.
const (
	prefillOperations = "operations"
	prefillProperties = "properties"
	prefillReason     = "reason"
	prefillSource     = "source"
)

// prefillValue is one query value Studio reads to prefill the request
// dialog, already escaped for the query string.
type prefillValue struct {
	key   string
	value string
}

// requestPath fills the route template and appends the values Studio uses to
// prefill the request dialog: the operations or properties to request, a
// default reason and source=agent for audit.
func (g *Guide) requestPath(ctx context.Context, knID, otID, name string,
	shortfall interfaces.PermissionShortfall) string {
	return requestRoute(g.pathTemplate, knID, otID, shortfall.Scope, prefill(ctx, name, shortfall))
}

// requestRoute fills template with the escaped IDs and the scope code and
// appends values in order.
func requestRoute(template, knID, otID string, scope interfaces.PermissionRequestScope,
	values []prefillValue) string {
	path := strings.NewReplacer(
		"{kn_id}", url.PathEscape(knID),
		"{ot_id}", url.PathEscape(otID),
		"{scope_code}", scopeCodes[scope],
	).Replace(template)
	if len(values) == 0 {
		return path
	}
	params := make([]string, len(values))
	for i, value := range values {
		params[i] = value.key + "=" + value.value
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + strings.Join(params, "&")
}

// prefill returns the dialog's prefill values for shortfall, with the reason
// in the request language.
func prefill(ctx context.Context, name string, shortfall interfaces.PermissionShortfall) []prefillValue {
	if name == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceUnnamedObjectType", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		name = localizedText
	}
	var values []prefillValue
	switch shortfall.Scope {
	case interfaces.PermissionScopeGrant:
		values = append(values, prefillValue{prefillOperations, escapedList(shortfall.Operations)})
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceReasonGrant", map[string]any{"Arg1": name})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		values = append(values, prefillValue{prefillReason, queryEscape(localizedText)})
	case interfaces.PermissionScopePropertyGrants:
		values = append(values, prefillValue{prefillProperties, escapedList(shortfall.Properties)})
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceListSeparator", map[string]any{})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		localizedText, renderErr = i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceReasonPropertyGrants", map[string]any{"Arg1": name, "Arg2": strings.Join(shortfall.Properties, localizedText)})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		values = append(values, prefillValue{prefillReason, queryEscape(localizedText)})
	case interfaces.PermissionScopeRowFilter:
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "agentRetrieval.Detail.PermissionGuidanceReasonRowFilter", map[string]any{"Arg1": name})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		values = append(values, prefillValue{prefillReason, queryEscape(localizedText)})
	}
	return append(values, prefillValue{prefillSource, "agent"})
}

// queryEscape escapes a query value with %20 for spaces, which both
// URLSearchParams and decodeURIComponent read back correctly ("+" is not).
func queryEscape(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// escapedList joins escaped items with a literal comma, the list form Studio
// splits on.
func escapedList(items []string) string {
	escaped := make([]string, len(items))
	for i, item := range items {
		escaped[i] = queryEscape(item)
	}
	return strings.Join(escaped, ",")
}

// lookup probes view_detail through the schema endpoint and caches the answer
// per caller, so a run of queries against one masked object type costs one
// probe rather than one per call.
func (g *Guide) lookup(ctx context.Context, knID, otID string) visibility {
	auth, _ := common.GetAccountAuthContextFromCtx(ctx)
	key := auth.AccountID + "\x00" + knID + "\x00" + otID
	now := g.now()

	g.mu.Lock()
	cached, ok := g.visible[key]
	g.mu.Unlock()
	if ok && now.Before(cached.expires) {
		return cached
	}

	seen := visibility{expires: now.Add(visibilityTTL)}
	if _, err := g.schemas.GetObjectTypeSchema(ctx, knID, otID); err == nil {
		seen.viewable = true
		seen.name = g.displayName(ctx, knID, otID)
	} else if status, ok := infraErr.HTTPStatus(err); !ok || status >= http.StatusInternalServerError {
		// A failed probe is not an answer; do not remember it.
		return seen
	}

	g.mu.Lock()
	if len(g.visible) >= visibilityCacheLimit {
		g.visible = map[string]visibility{}
	}
	g.visible[key] = seen
	g.mu.Unlock()
	return seen
}

func (g *Guide) displayName(ctx context.Context, knID, otID string) string {
	if g.objectTypes == nil {
		return ""
	}
	objectTypes, err := g.objectTypes.GetObjectTypeDetail(ctx, knID, []string{otID}, false)
	if err != nil {
		return ""
	}
	for _, objectType := range objectTypes {
		if objectType != nil && objectType.ID == otID {
			return objectType.Name
		}
	}
	return ""
}
