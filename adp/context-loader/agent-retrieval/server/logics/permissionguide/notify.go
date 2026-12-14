// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permissionguide

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/notification"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

// A refused call's guidance lives only in that tool result. When nobody reads
// the run as it happens (an eval plan on its creator's behalf, an app on a
// user's AppKey), nobody learns what to request. NotifyRefusal sends the same
// request link to the caller's in-app notifications. The kind and its params
// are listed in bkn-foundry docs/api/bkn-notify/kinds.md.

const (
	accessDeniedKind = notification.Source + ".object_type.access_denied"

	// notificationRoute is the object type page relative to Studio's route
	// root, which in-app links leave out. The default path template is this
	// route under /studio; a deployment that changes the template does not
	// move it.
	notificationRoute = "/knowledge-network/workspace/{kn_id}/object-types/{ot_id}/detail?requestPermission={scope_code}"

	// bkn-notify's limits, applied here so that a long link or property
	// list is shortened rather than the whole notification rejected.
	maxNotificationLink   = 1024
	maxNotificationParams = 4 << 10
	maxNotificationParam  = 512
	// maxListedProperties caps the property names in params and the title;
	// property_count carries the full count.
	maxListedProperties = 20
)

// refusalActions is the one action of each scope a refusal can carry.
var refusalActions = map[interfaces.PermissionRequestScope]string{
	interfaces.PermissionScopeGrant:          "request_permission",
	interfaces.PermissionScopePropertyGrants: "request_property_permission",
}

// NotifyRefusal tells the caller about a refused call through an in-app
// notification: one for each grant or property shortfall that carries a
// request link. It is for the error branches only; guidance on a successful
// but narrowed result is already in the agent's hands, and partial access is
// a normal setup.
//
// A shortfall has a link only when the caller is a user who may view the
// object type and the deployment offers requests, so that is checked once,
// in build. The dedup key holds the UTC date: the same missing permission
// notifies a user at most once a day, however often a run is refused.
// Publishing only queues; it never slows the call down or fails it.
func (g *Guide) NotifyRefusal(ctx context.Context, guidance ...*interfaces.PermissionGuidance) {
	if g == nil || g.publisher == nil {
		return
	}
	auth, ok := common.GetAccountAuthContextFromCtx(ctx)
	if !ok || auth == nil || auth.AccountID == "" || auth.AccountType != interfaces.AccessorTypeUser {
		return
	}
	day := g.now().UTC().Format(time.DateOnly)
	for _, entry := range guidance {
		if entry == nil {
			continue
		}
		for _, shortfall := range entry.Shortfalls {
			if _, ok := refusalActions[shortfall.Scope]; !ok || shortfall.RequestPermissionURL == "" {
				continue
			}
			n := refusalNotification(ctx, entry.Resource, shortfall, auth.AccountID, day)
			if err := g.publisher.Publish(ctx, n); err != nil {
				logger.Warnf("skip access-denied notification for %s: %v", entry.Resource.ID, err)
			}
		}
	}
}

func refusalNotification(ctx context.Context, resource interfaces.PermissionGuidanceResource,
	shortfall interfaces.PermissionShortfall, recipient, day string) notify.Notification {
	link := notificationLink(ctx, resource, shortfall)
	action := refusalActions[shortfall.Scope]
	return notify.Notification{
		Kind:          accessDeniedKind,
		DedupKey:      refusalKey(resource, shortfall, day),
		Recipients:    []string{recipient},
		Params:        refusalParams(resource, shortfall),
		FallbackTitle: refusalTitle(resource, shortfall),
		Link:          link,
		Actions: []notify.Action{{
			ID: action, FallbackLabel: defaultText("agentRetrieval.Notify.Action."+action, nil), Link: link,
		}},
	}
}

// refusalKey names one missing permission on one UTC day. The digest keeps
// it short and ASCII whatever the IDs and property names hold. The recipient
// is not part of it: bkn-notify keys each recipient's copy apart.
func refusalKey(resource interfaces.PermissionGuidanceResource,
	shortfall interfaces.PermissionShortfall, day string) string {
	parts := []string{resource.Type, resource.ID, string(shortfall.Scope), prefillOperations}
	parts = append(parts, sortedCopy(shortfall.Operations)...)
	parts = append(parts, prefillProperties)
	parts = append(parts, sortedCopy(shortfall.Properties)...)
	sum := sha256.New()
	for _, part := range parts {
		sum.Write([]byte(part))
		sum.Write([]byte{0})
	}
	return "perm:" + hex.EncodeToString(sum.Sum(nil)) + ":" + day
}

// refusalParams fill Studio's template. The object type name is there only
// because the caller may view the object type (no link otherwise), and
// operations go as codes for Studio to name.
func refusalParams(resource interfaces.PermissionGuidanceResource,
	shortfall interfaces.PermissionShortfall) map[string]string {
	params := map[string]string{
		"kn_id": cutText(resource.KnID, maxNotificationParam),
		"ot_id": cutText(resource.OtID, maxNotificationParam),
		"scope": string(shortfall.Scope),
	}
	if resource.Name != "" {
		params["object_type_name"] = cutText(resource.Name, maxNotificationParam)
	}
	switch shortfall.Scope {
	case interfaces.PermissionScopeGrant:
		params["operations"] = cutText(strings.Join(shortfall.Operations, ","), maxNotificationParam)
	case interfaces.PermissionScopePropertyGrants:
		params["properties"] = cutText(strings.Join(listed(shortfall.Properties), ", "), maxNotificationParam)
		params["property_count"] = strconv.Itoa(len(shortfall.Properties))
	}
	// Past bkn-notify's size limit the property list goes first, then the
	// name; a template that needs either shows fallback_title instead.
	for _, key := range []string{"properties", "object_type_name"} {
		if paramsSize(params) <= maxNotificationParams {
			break
		}
		delete(params, key)
	}
	return params
}

// refusalTitle is the text Studio shows without a template for the kind, in
// the deployment's default language rather than the caller's: a notification
// is read later, in whatever language the reader's Studio is set to.
func refusalTitle(resource interfaces.PermissionGuidanceResource, shortfall interfaces.PermissionShortfall) string {
	name := resource.Name
	if name == "" {
		name = defaultText("agentRetrieval.Detail.PermissionGuidanceUnnamedObjectType", nil)
	}
	if shortfall.Scope == interfaces.PermissionScopeGrant {
		return defaultText("agentRetrieval.Notify.AccessDeniedGrant", map[string]any{"Arg1": name})
	}
	properties := strings.Join(listed(shortfall.Properties),
		defaultText("agentRetrieval.Detail.PermissionGuidanceListSeparator", nil))
	if len(shortfall.Properties) > maxListedProperties {
		properties = defaultText("agentRetrieval.Notify.PropertyListMore",
			map[string]any{"Arg1": properties, "Arg2": len(shortfall.Properties)})
	}
	return defaultText("agentRetrieval.Notify.AccessDeniedPropertyGrants",
		map[string]any{"Arg1": name, "Arg2": properties})
}

// notificationLink is the conversation's request link without Studio's
// origin and route root, with the same prefill values. Values that would
// take it past bkn-notify's limit are left out, the reason first and then
// the property list; the user fills them in the dialog instead.
func notificationLink(ctx context.Context, resource interfaces.PermissionGuidanceResource,
	shortfall interfaces.PermissionShortfall) string {
	values := prefill(ctx, resource.Name, shortfall)
	link := requestRoute(notificationRoute, resource.KnID, resource.OtID, shortfall.Scope, values)
	for _, key := range []string{prefillReason, prefillProperties} {
		if len(link) <= maxNotificationLink {
			break
		}
		values = withoutPrefill(values, key)
		link = requestRoute(notificationRoute, resource.KnID, resource.OtID, shortfall.Scope, values)
	}
	return link
}

func withoutPrefill(values []prefillValue, key string) []prefillValue {
	kept := make([]prefillValue, 0, len(values))
	for _, value := range values {
		if value.key != key {
			kept = append(kept, value)
		}
	}
	return kept
}

// listed returns the property names a notification names.
func listed(properties []string) []string {
	if len(properties) > maxListedProperties {
		return properties[:maxListedProperties]
	}
	return properties
}

func sortedCopy(items []string) []string {
	sorted := append([]string(nil), items...)
	sort.Strings(sorted)
	return sorted
}

// cutText shortens s to max characters, the last one an ellipsis, as the
// publisher would; cutting here first lets paramsSize see the final size.
func cutText(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

func paramsSize(params map[string]string) int {
	encoded, err := json.Marshal(params)
	if err != nil {
		return maxNotificationParams + 1
	}
	return len(encoded)
}

// defaultText renders a message in the deployment's default language; the
// locale tests keep both bundles complete, so a gap falls back to the ID.
func defaultText(id string, data map[string]any) string {
	if data == nil {
		data = map[string]any{}
	}
	rendered, err := i18n.Render(i18n.DefaultLanguage, id, data)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
		return id
	}
	return rendered
}
