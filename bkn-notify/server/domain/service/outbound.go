// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity/locale"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

const (
	// hourlyLimit is how many messages one user gets on one channel within an
	// hour before the rest are summed up in one.
	hourlyLimit = 20
	dueBatch    = 200
	// claimLease outlasts sendTimeout, so a send in progress is not claimed
	// again.
	claimLease  = 5 * time.Minute
	sendTimeout = 30 * time.Second
)

// retryDelays are the waits after each failed attempt; the failure after the
// last one is final.
var retryDelays = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

func (s *Service) channel(name entity.Channel) driven.Channel {
	for _, channel := range s.Channels {
		if channel.Name() == name {
			return channel
		}
	}
	return nil
}

// enqueue writes the outbound sends of freshly written notifications (ids by
// recipient) in the publishing transaction. A recipient's mode decides;
// publication.Channels adds to "todo" and never turns on a channel that is
// off.
func (s *Service) enqueue(ctx context.Context, tx driven.KeyTx, publication entity.Publication,
	ids map[string]uint64, now, expireAt time.Time) error {
	if len(s.Channels) == 0 || len(ids) == 0 {
		return nil
	}
	recipients := make([]string, 0, len(ids))
	for recipient := range ids {
		recipients = append(recipients, recipient)
	}
	slices.Sort(recipients)
	modes, err := tx.ChannelModesOf(ctx, recipients)
	if err != nil {
		return err
	}
	var deliveries []entity.Delivery
	for _, recipient := range recipients {
		for _, channel := range s.Channels {
			name := channel.Name()
			mode := modes[recipient][name]
			wanted := mode == entity.ModeAll ||
				mode == entity.ModeTodo && (publication.TodoReminder || slices.Contains(publication.Channels, name))
			if wanted {
				deliveries = append(deliveries, entity.Delivery{
					NotificationID: ids[recipient], RecipientID: recipient, Channel: name,
					Status: entity.DeliveryPending, NextAttemptAt: now, CreatedAt: now, ExpireAt: expireAt,
				})
			}
		}
	}
	return tx.Enqueue(ctx, deliveries)
}

// ChannelSettings returns every channel with the caller's mode and whether it
// can reach them. Without the directory the modes can still be read and changed.
func (s *Service) ChannelSettings(ctx context.Context, caller entity.Caller) ([]entity.ChannelSetting, error) {
	modes, err := s.Store.ChannelModes(ctx, caller.AccountID)
	if err != nil {
		return nil, err
	}
	var contact entity.Contact
	var lookupErr error
	if len(s.Channels) > 0 {
		var contacts map[string]entity.Contact
		if contacts, lookupErr = s.Directory.Contacts(ctx, []string{caller.AccountID}); lookupErr != nil {
			slog.WarnContext(ctx, "contact lookup failed", "error", lookupErr)
		}
		contact = contacts[caller.AccountID]
	}
	settings := make([]entity.ChannelSetting, 0, len(entity.Channels))
	for _, name := range entity.Channels {
		setting := entity.ChannelSetting{Channel: name, Mode: entity.ModeOff}
		if mode, ok := modes[name]; ok {
			setting.Mode = mode
		}
		switch channel := s.channel(name); {
		case channel == nil:
			setting.Reason = entity.UnavailableNotConfigured
		case lookupErr != nil:
			setting.Reason = entity.UnavailableLookupFailed
		case channel.Address(contact) != "":
			setting.Available = true
		case name == entity.ChannelFeishu:
			setting.Reason = entity.UnavailableNoMapping
		default:
			setting.Reason = entity.UnavailableNoAddress
		}
		settings = append(settings, setting)
	}
	return settings, nil
}

// SetChannelMode saves the caller's mode of one channel, with the language of
// their request if it has one, and returns the settings.
func (s *Service) SetChannelMode(ctx context.Context, caller entity.Caller, channel entity.Channel,
	mode entity.ChannelMode, locale string) ([]entity.ChannelSetting, error) {
	if !slices.Contains(entity.Channels, channel) {
		return nil, &entity.ValidationError{Field: "channel", Reason: entity.ReasonMalformed}
	}
	switch mode {
	case entity.ModeOff, entity.ModeTodo, entity.ModeAll:
	default:
		return nil, &entity.ValidationError{Field: "mode", Reason: entity.ReasonMalformed}
	}
	if err := s.Store.SaveChannelMode(ctx, caller.AccountID, channel, mode, locale, s.now()); err != nil {
		return nil, err
	}
	return s.ChannelSettings(ctx, caller)
}

// SendDue sends what is due and reports what became of each send. A send
// whose result cannot be recorded is tried again, so a message may arrive
// twice but is not lost.
func (s *Service) SendDue(ctx context.Context) ([]entity.DeliveryResult, error) {
	due, err := s.Store.DueDeliveries(ctx, s.now(), dueBatch)
	if err != nil {
		return nil, err
	}
	type target struct {
		recipient string
		channel   entity.Channel
	}
	var groups [][]entity.Delivery
	digests := map[target]int{}
	for _, d := range due {
		key := target{d.RecipientID, d.Channel}
		if i, ok := digests[key]; ok && d.Digest {
			groups[i] = append(groups[i], d)
			continue
		}
		if d.Digest {
			digests[key] = len(groups)
		}
		groups = append(groups, []entity.Delivery{d})
	}
	var results []entity.DeliveryResult
	// A channel that timed out is left alone for the rest of the batch: each
	// further send could wait as long, with the other channels behind it.
	hung := map[entity.Channel]bool{}
	for _, group := range groups {
		if hung[group[0].Channel] {
			// Left due, they would fill the next batch ahead of the other channels.
			now := s.now()
			for _, d := range group {
				if _, err := s.Store.ClaimDelivery(ctx, d.ID, now, now.Add(retryDelays[0])); err != nil {
					return results, err
				}
			}
			continue
		}
		if err := s.send(ctx, group, &results, hung); err != nil {
			return results, err
		}
	}
	return results, nil
}

// Backlog counts the sends of each channel that have not ended.
func (s *Service) Backlog(ctx context.Context) (map[entity.Channel]int, error) {
	return s.Store.PendingDeliveries(ctx)
}

// send handles one message: a single send, or several held ones summed up.
func (s *Service) send(ctx context.Context, group []entity.Delivery, results *[]entity.DeliveryResult,
	hung map[entity.Channel]bool) error {
	now := s.now()
	recipient, name, digest := group[0].RecipientID, group[0].Channel, group[0].Digest
	finish := func(d entity.Delivery, status entity.DeliveryStatus) error {
		var sentAt *time.Time
		result := entity.DeliveryResult{Channel: name, Status: status}
		if status == entity.DeliverySent {
			sentAt = &now
			result.Took = now.Sub(d.CreatedAt)
		}
		*results = append(*results, result)
		return s.Store.FinishDelivery(ctx, d.ID, status, sentAt)
	}
	channel := s.channel(name)
	modes, err := s.Store.ChannelModes(ctx, recipient)
	if err != nil {
		return err
	}
	on := channel != nil && (modes[name] == entity.ModeTodo || modes[name] == entity.ModeAll)

	var live []entity.Delivery
	var last entity.Notification
	for _, d := range group {
		claimed, err := s.Store.ClaimDelivery(ctx, d.ID, now, now.Add(claimLease))
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		n, found, err := s.Store.FindNotification(ctx, d.NotificationID)
		if err != nil {
			return err
		}
		if !on || !found || n.ReadAt != nil || n.ClosedAt != nil || n.DeletedAt != nil {
			if err := finish(d, entity.DeliveryCancelled); err != nil {
				return err
			}
			continue
		}
		live, last = append(live, d), n
	}
	if len(live) == 0 {
		return nil
	}
	if !digest {
		count, oldest, err := s.Store.SentSince(ctx, recipient, name, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if count >= hourlyLimit {
			return s.Store.HoldDelivery(ctx, live[0].ID, oldest.Add(time.Hour))
		}
	}

	contacts, err := s.Directory.Contacts(ctx, []string{recipient})
	if err == nil {
		contact := contacts[recipient]
		address := channel.Address(contact)
		if !contact.Enabled || address == "" {
			for _, d := range live {
				if err := finish(d, entity.DeliveryCancelled); err != nil {
					return err
				}
			}
			return nil
		}
		locale, localeErr := s.Store.ChannelLocale(ctx, recipient, name)
		if localeErr != nil {
			return localeErr
		}
		if locale == "" {
			locale = s.DefaultLocale
		}
		sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
		err = channel.Send(sendCtx, address, s.message(locale, last, digest, len(live)))
		cancel()
		var timeout net.Error
		hung[name] = errors.As(err, &timeout) && timeout.Timeout()
	}
	if err == nil {
		for i, d := range live {
			status := entity.DeliverySent
			if i > 0 {
				status = entity.DeliveryMerged
			}
			if err := finish(d, status); err != nil {
				return err
			}
		}
		return nil
	}

	slog.WarnContext(ctx, "outbound send failed", "channel", name, "delivery", live[0].ID, "error", err)
	// The held sends of one summary share the first one's attempts.
	attempts := live[0].Attempts + 1
	for _, d := range live {
		if errors.Is(err, entity.ErrPermanent) || attempts > len(retryDelays) {
			if err := finish(d, entity.DeliveryFailed); err != nil {
				return err
			}
			continue
		}
		*results = append(*results, entity.DeliveryResult{Channel: name, Status: entity.DeliveryRetried})
		if err := s.Store.RetryDelivery(ctx, d.ID, attempts, now.Add(retryDelays[attempts-1])); err != nil {
			return err
		}
	}
	return nil
}

// message is the text of one send, in the recipient's language: Chinese unless
// the locale is English. The title is the publisher's fallback title.
func (s *Service) message(language string, n entity.Notification, digest bool, count int) entity.Message {
	words := locale.For(language)
	message := entity.Message{Title: n.FallbackTitle, Link: s.StudioURL + n.Link, Button: words.Open}
	if n.Link == "" {
		message.Link = s.StudioURL + "/"
	}
	if digest {
		// Studio has no page of its own for the list: its bell opens it.
		message.Link = s.StudioURL + "/account/profile?notifications=open"
		message.Title = fmt.Sprintf(words.More, count)
	}
	return message
}
