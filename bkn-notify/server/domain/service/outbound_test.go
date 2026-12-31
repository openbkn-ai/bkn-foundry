// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/service"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/memory"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// fakeChannel records what is sent and fails with err while it is set.
type fakeChannel struct {
	name  entity.Channel
	sent  []entity.Message
	err   error
	calls int
}

func (f *fakeChannel) Name() entity.Channel { return f.name }

func (f *fakeChannel) Address(c entity.Contact) string {
	if f.name == entity.ChannelEmail {
		return c.Email
	}
	return c.FeishuUserID
}

func (f *fakeChannel) Send(_ context.Context, _ string, m entity.Message) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

type brokenDirectory struct{}

func (brokenDirectory) Contacts(context.Context, []string) (map[string]entity.Contact, error) {
	return nil, errors.New("bkn-safe is down")
}

type directory map[string]entity.Contact

func (d directory) Contacts(_ context.Context, ids []string) (map[string]entity.Contact, error) {
	contacts := map[string]entity.Contact{}
	for _, id := range ids {
		if c, ok := d[id]; ok {
			contacts[id] = c
		}
	}
	return contacts, nil
}

func newSending(t *testing.T) (*service.Service, *memory.Store, *clock, *fakeChannel) {
	t.Helper()
	svc, store, c := newService()
	email := &fakeChannel{name: entity.ChannelEmail}
	svc.Channels = []driven.Channel{email}
	svc.Directory = directory{
		"u1": {ID: "u1", Email: "u1@example.com", Enabled: true},
		"u2": {ID: "u2", Enabled: true},
	}
	svc.StudioURL = "https://studio.example.com"
	return svc, store, c, email
}

func setMode(t *testing.T, svc *service.Service, user string, mode entity.ChannelMode) {
	t.Helper()
	if _, err := svc.SetChannelMode(context.Background(), caller(user), entity.ChannelEmail, mode, ""); err != nil {
		t.Fatal(err)
	}
}

func sendDue(t *testing.T, svc *service.Service) []entity.DeliveryStatus {
	t.Helper()
	results, err := svc.SendDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var statuses []entity.DeliveryStatus
	for _, r := range results {
		statuses = append(statuses, r.Status)
	}
	return statuses
}

func TestModeAndRequestedChannelsDecideWhatIsQueued(t *testing.T) {
	cases := []struct {
		mode      entity.ChannelMode
		todo      bool
		requested bool
		queued    bool
	}{
		{"", true, true, false},
		{entity.ModeOff, true, true, false},
		{entity.ModeTodo, false, false, false},
		{entity.ModeTodo, true, false, true},
		{entity.ModeTodo, false, true, true},
		{entity.ModeAll, false, false, true},
	}
	for _, tc := range cases {
		svc, store, _, _ := newSending(t)
		if tc.mode != "" {
			setMode(t, svc, "u1", tc.mode)
		}
		p := publication("k1", "u1")
		p.TodoReminder = tc.todo
		if tc.requested {
			p.Channels = []entity.Channel{entity.ChannelEmail}
		}
		mustPublish(t, svc, p)
		if got := len(store.Deliveries()) == 1; got != tc.queued {
			t.Errorf("%+v: queued %v", tc, got)
		}
	}
}

func TestSendsTitleAndLinkOnly(t *testing.T) {
	svc, store, _, email := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	mustPublish(t, svc, publication("k1", "u1"))
	sendDue(t, svc)
	sendDue(t, svc)
	want := entity.Message{Title: "Index build failed", Link: "https://studio.example.com/vega/build-tasks/k1", Button: "打开"}
	if len(email.sent) != 1 || email.sent[0] != want {
		t.Fatalf("sent %+v, want %+v once", email.sent, want)
	}
	if d := store.Deliveries()[0]; d.Status != entity.DeliverySent || d.SentAt == nil {
		t.Fatalf("delivery %+v", d)
	}
}

func TestSkipsWhatNoLongerNeedsSending(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(*service.Service, *memory.Store){
		"read": func(svc *service.Service, store *memory.Store) {
			_, _ = svc.MarkRead(ctx, caller("u1"), entity.Selection{IDs: ids(store.All()[0].ID)})
		},
		"closed": func(svc *service.Service, _ *memory.Store) {
			_, _ = svc.Close(ctx, entity.Closing{Source: "vega-backend", DedupKey: "k1"})
		},
		"turned off": func(svc *service.Service, _ *memory.Store) {
			_, _ = svc.SetChannelMode(ctx, caller("u1"), entity.ChannelEmail, entity.ModeOff, "")
		},
		"no address": func(svc *service.Service, _ *memory.Store) { svc.Directory = directory{"u1": {Enabled: true}} },
		"disabled account": func(svc *service.Service, _ *memory.Store) {
			svc.Directory = directory{"u1": {Email: "u1@example.com"}}
		},
	}
	for name, before := range cases {
		svc, store, _, email := newSending(t)
		setMode(t, svc, "u1", entity.ModeAll)
		mustPublish(t, svc, publication("k1", "u1"))
		before(svc, store)
		sendDue(t, svc)
		if len(email.sent) != 0 || store.Deliveries()[0].Status != entity.DeliveryCancelled {
			t.Errorf("%s: sent %d, delivery %+v", name, len(email.sent), store.Deliveries()[0])
		}
	}
}

func TestMergedRepeatIsNotSentAgain(t *testing.T) {
	svc, store, _, email := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	first, second, third := publication("k1", "u1"), publication("k2", "u1"), publication("k3", "u1")
	second.Link, third.Link = first.Link, first.Link
	mustPublish(t, svc, first)
	// Still waiting when the repeat replaces it: it moves to the visible one.
	mustPublish(t, svc, second)
	sendDue(t, svc)
	mustPublish(t, svc, third)
	sendDue(t, svc)
	if len(email.sent) != 1 || len(store.Deliveries()) != 1 {
		t.Fatalf("sent %d, deliveries %+v", len(email.sent), store.Deliveries())
	}
}

func TestRetriesWithGrowingDelaysThenFails(t *testing.T) {
	svc, store, c, email := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	mustPublish(t, svc, publication("k1", "u1"))
	email.err = errors.New("server is down")
	for _, delay := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour} {
		if got := sendDue(t, svc); !slices.Equal(got, []entity.DeliveryStatus{entity.DeliveryRetried}) {
			t.Fatalf("attempt: %v", got)
		}
		if next := store.Deliveries()[0].NextAttemptAt; next != c.now.Add(delay) {
			t.Fatalf("next attempt after %v, want %v", next.Sub(c.now), delay)
		}
		c.add(delay - time.Second)
		if got := sendDue(t, svc); got != nil {
			t.Fatalf("tried before it was due: %v", got)
		}
		c.add(time.Second)
	}
	if got := sendDue(t, svc); !slices.Equal(got, []entity.DeliveryStatus{entity.DeliveryFailed}) {
		t.Fatalf("last attempt: %v", got)
	}
}

func TestHangingChannelDoesNotHoldUpTheOthers(t *testing.T) {
	svc, store, c, email := newSending(t)
	feishu := &fakeChannel{name: entity.ChannelFeishu}
	svc.Channels = append(svc.Channels, feishu)
	users := []string{"u1", "u3", "u4"}
	people := directory{}
	for _, user := range users {
		people[user] = entity.Contact{ID: user, Email: user + "@example.com", FeishuUserID: user, Enabled: true}
	}
	svc.Directory = people
	for _, user := range users {
		setMode(t, svc, user, entity.ModeAll)
		if _, err := svc.SetChannelMode(context.Background(), caller(user), entity.ChannelFeishu, entity.ModeAll, ""); err != nil {
			t.Fatal(err)
		}
	}
	mustPublish(t, svc, publication("k1", users...))
	email.err = context.DeadlineExceeded // what a server that accepts and then hangs ends in

	sendDue(t, svc)

	if email.calls != 1 || len(feishu.sent) != len(users) {
		t.Fatalf("email tried %d times, feishu sent %d", email.calls, len(feishu.sent))
	}
	for _, d := range store.Deliveries() {
		if d.Channel == entity.ChannelEmail && (d.NextAttemptAt != c.now.Add(time.Minute) || d.Status != entity.DeliveryPending) {
			t.Fatalf("delivery %+v", d)
		}
	}
	email.err = nil
	c.add(time.Minute)
	sendDue(t, svc)
	if len(email.sent) != len(users) {
		t.Fatalf("email sent %d", len(email.sent))
	}
}

func TestPermanentFailureIsNotRetried(t *testing.T) {
	svc, store, _, email := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	mustPublish(t, svc, publication("k1", "u1"))
	email.err = fmt.Errorf("refused: %w", entity.ErrPermanent)
	sendDue(t, svc)
	if store.Deliveries()[0].Status != entity.DeliveryFailed {
		t.Fatalf("delivery %+v", store.Deliveries()[0])
	}
}

func TestOverTheHourlyLimitIsSummedUp(t *testing.T) {
	svc, _, c, email := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	for i := range 23 {
		mustPublish(t, svc, publication(fmt.Sprintf("k%d", i), "u1"))
	}
	sendDue(t, svc)
	if len(email.sent) != 20 {
		t.Fatalf("sent %d within the hour, want 20", len(email.sent))
	}
	if backlog, err := svc.Backlog(context.Background()); err != nil || backlog[entity.ChannelEmail] != 3 {
		t.Fatalf("backlog %v, %v", backlog, err)
	}
	c.add(time.Hour)
	results, err := svc.SendDue(context.Background())
	if err != nil || results[0].Took != time.Hour {
		t.Fatalf("results %+v, %v", results, err)
	}
	want := entity.Message{Title: "还有 3 条通知", Link: "https://studio.example.com/account/profile?notifications=open", Button: "打开"}
	if len(email.sent) != 21 || email.sent[20] != want {
		t.Fatalf("after the hour: %d messages, last %+v", len(email.sent), email.sent[len(email.sent)-1])
	}
}

func TestClaimIsTakenOnce(t *testing.T) {
	svc, store, c, _ := newSending(t)
	setMode(t, svc, "u1", entity.ModeAll)
	mustPublish(t, svc, publication("k1", "u1"))
	id := store.Deliveries()[0].ID
	for _, want := range []bool{true, false} {
		claimed, err := store.ClaimDelivery(context.Background(), id, c.now, c.now.Add(time.Minute))
		if err != nil || claimed != want {
			t.Fatalf("claimed %v, %v; want %v", claimed, err, want)
		}
	}
}

func TestChannelSettingsSayWhyUnavailable(t *testing.T) {
	svc, _, _, _ := newSending(t)
	got, err := svc.ChannelSettings(context.Background(), caller("u2"))
	if err != nil {
		t.Fatal(err)
	}
	want := []entity.ChannelSetting{
		{Channel: entity.ChannelEmail, Mode: entity.ModeOff, Reason: entity.UnavailableNoAddress},
		{Channel: entity.ChannelFeishu, Mode: entity.ModeOff, Reason: entity.UnavailableNotConfigured},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("settings %+v", got)
	}
	svc.Channels = append(svc.Channels, &fakeChannel{name: entity.ChannelFeishu})
	got, err = svc.ChannelSettings(context.Background(), caller("u1"))
	if err != nil || !got[0].Available || got[1].Reason != entity.UnavailableNoMapping {
		t.Fatalf("settings %+v, %v", got, err)
	}
	svc.Directory = brokenDirectory{}
	got, err = svc.SetChannelMode(context.Background(), caller("u1"), entity.ChannelEmail, entity.ModeAll, "")
	if err != nil || got[0].Mode != entity.ModeAll || got[0].Reason != entity.UnavailableLookupFailed {
		t.Fatalf("settings without the directory %+v, %v", got, err)
	}
}

func TestMessageLanguageIsTheSavedOneElseTheDefault(t *testing.T) {
	for name, tc := range map[string]struct{ saved, fallback, button string }{
		"saved":         {"en-US", "zh-CN", "Open"},
		"saved Chinese": {"zh-CN", "en-US", "打开"},
		"default":       {"", "en-US", "Open"},
		"nothing":       {"", "", "打开"},
	} {
		svc, _, _, email := newSending(t)
		svc.DefaultLocale = tc.fallback
		// A later save without a language keeps the stored one.
		for _, locale := range []string{tc.saved, ""} {
			if _, err := svc.SetChannelMode(context.Background(), caller("u1"), entity.ChannelEmail,
				entity.ModeAll, locale); err != nil {
				t.Fatal(err)
			}
		}
		mustPublish(t, svc, publication("1", "u1"))
		sendDue(t, svc)
		if len(email.sent) != 1 || email.sent[0].Button != tc.button {
			t.Errorf("%s: sent %+v", name, email.sent)
		}
	}
}
