// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permissionguide

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/creasty/defaults"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/common"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/config"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/notification"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

var refusalKeyPattern = regexp.MustCompile(`^perm:[0-9a-f]{64}:\d{4}-\d{2}-\d{2}$`)

// notifyingGuide is a Guide that records what it publishes, at a fixed time.
func notifyingGuide(cfg config.PermissionRequestConfig, probe *schemaProbeStub, at time.Time) (*Guide, *notify.Recorder) {
	recorder := notify.NewRecorder(notification.Source)
	guide := New(cfg, probe, objectTypeReaderStub{name: "客户信息"}, WithPublisher(recorder))
	guide.now = func() time.Time { return at }
	return guide, recorder
}

func defaultConfig(t *testing.T) config.PermissionRequestConfig {
	t.Helper()
	var cfg config.PermissionRequestConfig
	if err := defaults.Set(&cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func propertyGuidance(t *testing.T, guide *Guide, ctx context.Context, properties ...string) *interfaces.PermissionGuidance {
	t.Helper()
	guidance := guide.ForObjectTypeImpact(ctx, "kn", "ot", properties, false)
	if guidance == nil || guidance.Shortfalls[0].RequestPermissionURL == "" {
		t.Fatalf("guidance = %+v, want a linked property shortfall", guidance)
	}
	return guidance
}

func onlyNotification(t *testing.T, recorder *notify.Recorder) notify.Notification {
	t.Helper()
	published := recorder.Published()
	if len(published) != 1 {
		t.Fatalf("published %d notifications, want 1: %+v", len(published), published)
	}
	return published[0]
}

func TestRefusedQueryNotifiesTheCaller(t *testing.T) {
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, at)
	ctx := userCtx("https://bkn.example.com")

	guide.NotifyRefusal(ctx, guide.ForObjectTypeError(ctx, forbidden(), "55555", "6666"))

	got := onlyNotification(t, recorder)
	if !refusalKeyPattern.MatchString(got.DedupKey) || !strings.HasSuffix(got.DedupKey, ":2026-12-14") {
		t.Fatalf("dedup key = %q", got.DedupKey)
	}
	link := got.Link
	got.DedupKey, got.Link = "", ""
	want := notify.Notification{
		Kind:       "agent-retrieval.object_type.access_denied",
		Recipients: []string{"u-1"},
		Params: map[string]string{
			"kn_id": "55555", "ot_id": "6666", "object_type_name": "客户信息",
			"scope": "grant", "operations": "query_data",
		},
		FallbackTitle: "智能体缺少「客户信息」的数据查询权限",
		Actions:       []notify.Action{{ID: "request_permission", FallbackLabel: "去申请权限", Link: link}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("notification = %+v\nwant %+v", got, want)
	}

	route, query := splitLink(t, link)
	if route != "/knowledge-network/workspace/55555/object-types/6666/detail" {
		t.Fatalf("route = %q, want the in-app path without origin or /studio", route)
	}
	wantQuery := url.Values{
		"requestPermission": {"1"},
		"operations":        {"query_data"},
		"reason":            {"智能体查询「客户信息」的数据时缺少数据查询权限"},
		"source":            {"agent"},
	}
	if !reflect.DeepEqual(query, wantQuery) {
		t.Fatalf("query = %v, want %v", query, wantQuery)
	}
}

// The notification's link and the conversation's open the same dialog with
// the same prefill under the default template, which is the in-app route
// under Studio's /studio root.
func TestNotificationLinkMatchesTheDefaultTemplate(t *testing.T) {
	guide, recorder := notifyingGuide(defaultConfig(t), &schemaProbeStub{}, time.Now())
	ctx := userCtx("")

	grant := guide.ForObjectTypeError(ctx, forbidden(), "kn 1", "ot/1")
	properties := guide.ForObjectTypeImpact(ctx, "kn 1", "ot/1", []string{"phone", "e-mail"}, false)
	guide.NotifyRefusal(ctx, grant, properties)

	published := recorder.Published()
	if len(published) != 2 {
		t.Fatalf("published %+v, want two", published)
	}
	for i, guidance := range []*interfaces.PermissionGuidance{grant, properties} {
		if conversation := guidance.Shortfalls[0].RequestPermissionURL; conversation != "/studio"+published[i].Link {
			t.Fatalf("conversation link %q, notification link %q: want the same page", conversation, published[i].Link)
		}
	}
}

func TestNoNotificationWithoutARequestLink(t *testing.T) {
	appCtx := common.SetAccountAuthContextToCtx(context.Background(), &interfaces.AccountAuthContext{
		AccountID: "app-1", AccountType: interfaces.AccessorTypeApp,
	})
	cases := map[string]struct {
		cfg   config.PermissionRequestConfig
		probe *schemaProbeStub
		ctx   context.Context
	}{
		"requests disabled":                  {config.PermissionRequestConfig{Disabled: true, PathTemplate: testTemplate}, &schemaProbeStub{}, userCtx("")},
		"app account":                        {config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, appCtx},
		"anonymous caller":                   {config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, context.Background()},
		"caller cannot view the object type": {config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{err: forbidden()}, userCtx("")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			guide, recorder := notifyingGuide(tc.cfg, tc.probe, time.Now())

			guidance := guide.ForObjectTypeError(tc.ctx, forbidden(), "kn", "ot")
			guide.NotifyRefusal(tc.ctx, guidance)

			if guidance == nil {
				t.Fatal("the refusal still gets guidance")
			}
			if published := recorder.Published(); len(published) != 0 {
				t.Fatalf("published %+v, want nothing", published)
			}
		})
	}
}

func TestRowFilterShortfallsAndMissingGuidanceDoNotNotify(t *testing.T) {
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	ctx := userCtx("")

	rowFilter := guide.ForObjectTypeImpact(ctx, "kn", "ot", nil, true)
	guide.NotifyRefusal(ctx, rowFilter, nil)
	guide.NotifyRefusal(ctx)

	if published := recorder.Published(); len(published) != 0 {
		t.Fatalf("published %+v, want nothing for a row filter", published)
	}
}

func TestGuideWithoutPublisherDoesNothing(t *testing.T) {
	guide := newTestGuide(&schemaProbeStub{})
	ctx := userCtx("")
	guide.NotifyRefusal(ctx, guide.ForObjectTypeError(ctx, forbidden(), "kn", "ot"))

	var none *Guide
	none.NotifyRefusal(ctx, nil)
}

// The key names a missing permission and a UTC day: the same shortfall
// shares it through the day, whoever is refused and in whatever order the
// properties came; another day, object type or property list gets another.
func TestRefusalKeyNamesOnePermissionOnOneUTCDay(t *testing.T) {
	shanghai := time.FixedZone("UTC+8", 8*3600)
	key := func(at time.Time, accountID, otID string, properties ...string) string {
		guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, at)
		ctx := common.SetAccountAuthContextToCtx(context.Background(), &interfaces.AccountAuthContext{
			AccountID: accountID, AccountType: interfaces.AccessorTypeUser,
		})
		var guidance *interfaces.PermissionGuidance
		if len(properties) == 0 {
			guidance = guide.ForObjectTypeError(ctx, forbidden(), "kn", otID)
		} else {
			guidance = guide.ForObjectTypeImpact(ctx, "kn", otID, properties, false)
		}
		guide.NotifyRefusal(ctx, guidance)
		return onlyNotification(t, recorder).DedupKey
	}
	morning := time.Date(2026, 12, 14, 7, 59, 0, 0, shanghai) // 2026-12-13 23:59 UTC
	eight := time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)    // 2026-12-14 00:00 UTC
	evening := time.Date(2026, 12, 14, 23, 30, 0, 0, shanghai)

	base := key(eight, "u-1", "ot")
	if len(base) != 80 || !refusalKeyPattern.MatchString(base) || !strings.HasSuffix(base, ":2026-12-14") {
		t.Fatalf("key = %q, want perm:<sha256>:<UTC date>, 80 characters", base)
	}
	if got := key(evening, "u-1", "ot"); got != base {
		t.Fatalf("same UTC day: key %q, want %q", got, base)
	}
	if got := key(eight, "u-2", "ot"); got != base {
		t.Fatalf("another user: key %q, want the shared %q", got, base)
	}
	if got := key(morning, "u-1", "ot"); got == base || !strings.HasSuffix(got, ":2026-12-13") {
		t.Fatalf("before 08:00 UTC+8 is the previous UTC day: key %q", got)
	}
	if got := key(eight, "u-1", "ot-2"); got == base {
		t.Fatal("another object type shares the key")
	}

	properties := key(eight, "u-1", "ot", "phone", "email")
	if got := key(eight, "u-1", "ot", "email", "phone"); got != properties {
		t.Fatalf("property order changed the key: %q vs %q", got, properties)
	}
	if properties == base {
		t.Fatal("a property shortfall shares the grant's key")
	}
	if got := key(eight, "u-1", "ot", "phone"); got == properties {
		t.Fatal("another property list shares the key")
	}
}

func TestPropertyNotificationNamesAtMostTwentyProperties(t *testing.T) {
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	ctx := userCtx("")
	var properties []string
	for i := 0; i < 25; i++ {
		properties = append(properties, fmt.Sprintf("p%02d", i))
	}

	guide.NotifyRefusal(ctx, propertyGuidance(t, guide, ctx, properties...))

	got := onlyNotification(t, recorder)
	if got.Params["scope"] != "property_grants" || got.Params["property_count"] != "25" ||
		got.Params["properties"] != strings.Join(properties[:20], ", ") {
		t.Fatalf("params = %+v", got.Params)
	}
	if _, ok := got.Params["operations"]; ok {
		t.Fatalf("params = %+v, want no operations for a property shortfall", got.Params)
	}
	wantTitle := "智能体无法读取「客户信息」中字段 " + strings.Join(properties[:20], "、") + " 等 25 个 的原始值"
	if got.FallbackTitle != wantTitle {
		t.Fatalf("title = %q, want %q", got.FallbackTitle, wantTitle)
	}
	if len(got.Actions) != 1 || got.Actions[0].ID != "request_property_permission" ||
		got.Actions[0].FallbackLabel != "申请属性权限" || got.Actions[0].Link != got.Link {
		t.Fatalf("actions = %+v", got.Actions)
	}
	if _, query := splitLink(t, got.Link); query.Get("requestPermission") != "3" ||
		query.Get("properties") != strings.Join(properties, ",") {
		t.Fatalf("link = %q, want every property requested", got.Link)
	}
}

// Property names reach the link escaped, so a name holding a backslash, a
// control character, a space or a comma still makes a valid in-app link (the
// recorder checks it by bkn-notify's rules) and reads back intact. ".." is
// only refused as a path segment; in a query value it is plain text.
func TestSpecialPropertyNamesAreEscapedIntoTheLink(t *testing.T) {
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	ctx := userCtx("")
	names := []string{"..", `a\b`, "tab\there", "x,y", "空 格"}

	guide.NotifyRefusal(ctx, propertyGuidance(t, guide, ctx, names...))

	got := onlyNotification(t, recorder)
	raw := strings.SplitN(got.Link, "?", 2)[1]
	for _, unescaped := range []string{`\`, "\t", " ", "x,y"} {
		if strings.Contains(raw, unescaped) {
			t.Fatalf("link %q holds %q unescaped", got.Link, unescaped)
		}
	}
	var decoded []string
	for _, part := range strings.Split(strings.SplitN(strings.SplitN(raw, "properties=", 2)[1], "&", 2)[0], ",") {
		value, err := url.QueryUnescape(part)
		if err != nil {
			t.Fatal(err)
		}
		decoded = append(decoded, value)
	}
	if want := sortedCopy(names); !reflect.DeepEqual(decoded, want) {
		t.Fatalf("properties read back as %q, want %q", decoded, want)
	}
}

// An ID that would put a ".." segment in the path breaks bkn-notify's link
// rule; the notification is skipped and the call goes on.
func TestDotSegmentIDSkipsTheNotification(t *testing.T) {
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	ctx := userCtx("")

	guidance := guide.ForObjectTypeError(ctx, forbidden(), "kn", "..")
	if guidance.Shortfalls[0].RequestPermissionURL == "" {
		t.Fatal("the conversation still gets its link")
	}
	guide.NotifyRefusal(ctx, guidance)

	if published := recorder.Published(); len(published) != 0 {
		t.Fatalf("published %+v, want nothing", published)
	}
}

// A long link loses the reason first, then the property list; the
// notification still goes out with a link within bkn-notify's limit.
func TestLongLinksLeaveOutTheReasonThenTheProperties(t *testing.T) {
	ctx := userCtx("")
	cases := map[string]struct {
		properties     []string
		wantProperties bool
	}{
		// About 430 characters of escaped names: the reason, which
		// repeats them, is what tips the link over.
		"reason only": {properties: repeated("字段", 11, 2), wantProperties: true},
		// About 1500 characters of escaped names on their own.
		"reason and properties": {properties: repeated("长字段名", 20, 2)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
			full := propertyGuidance(t, guide, ctx, tc.properties...)

			guide.NotifyRefusal(ctx, full)

			got := onlyNotification(t, recorder)
			if len(got.Link) > maxNotificationLink {
				t.Fatalf("link is %d characters", len(got.Link))
			}
			_, query := splitLink(t, got.Link)
			if query.Has("reason") || query.Get("source") != "agent" || query.Get("requestPermission") != "3" {
				t.Fatalf("query = %v, want the reason left out", query)
			}
			if full.Shortfalls[0].RequestPermissionURL == "" || len("/studio"+got.Link) >= len(full.Shortfalls[0].RequestPermissionURL) {
				t.Fatal("the conversation link should keep every value")
			}
			if properties := strings.Join(sortedCopy(tc.properties), ","); tc.wantProperties && query.Get("properties") != properties {
				t.Fatalf("query = %v, want the properties kept", query)
			}
			if !tc.wantProperties && query.Has("properties") {
				t.Fatalf("query = %v, want the properties left out too", query)
			}
		})
	}
}

// Params past bkn-notify's 4 KB lose the property list, then the name,
// rather than the whole notification.
func TestOversizedParamsLeaveOutThePropertyListFirst(t *testing.T) {
	ctx := userCtx("")
	wide := strings.Repeat("𝔸", 600) // four bytes each
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	guide.objectTypes = objectTypeReaderStub{name: wide}

	guide.NotifyRefusal(ctx, propertyGuidance(t, guide, ctx, repeated(wide[:4*30], 20, 2)...))

	got := onlyNotification(t, recorder)
	if _, ok := got.Params["properties"]; ok {
		t.Fatalf("params kept the property list: %d bytes", paramsSize(got.Params))
	}
	if got.Params["object_type_name"] != cutText(wide, maxNotificationParam) || got.Params["property_count"] != "20" {
		t.Fatalf("params = %v", got.Params)
	}
}

func TestFallbackTitleUsesTheDefaultLanguage(t *testing.T) {
	guide, recorder := notifyingGuide(config.PermissionRequestConfig{PathTemplate: testTemplate}, &schemaProbeStub{}, time.Now())
	ctx := common.SetLanguageToCtx(userCtx(""), common.Language("en-US"))

	guidance := guide.ForObjectTypeError(ctx, forbidden(), "kn", "ot")
	guide.NotifyRefusal(ctx, guidance)

	got := onlyNotification(t, recorder)
	if got.FallbackTitle != "智能体缺少「客户信息」的数据查询权限" || got.Actions[0].FallbackLabel != "去申请权限" {
		t.Fatalf("title %q, label %q: want the default language", got.FallbackTitle, got.Actions[0].FallbackLabel)
	}
	// The prefill matches the conversation's link, in the request language.
	if !strings.HasSuffix(guidance.Shortfalls[0].RequestPermissionURL, got.Link) {
		t.Fatalf("conversation link %q, notification link %q", guidance.Shortfalls[0].RequestPermissionURL, got.Link)
	}
}

// repeated returns n names made of prefix and a two-digit index, each
// prefix repeated times times.
func repeated(prefix string, n, times int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%02d", strings.Repeat(prefix, times), i)
	}
	return names
}
