// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package notify publishes in-app notifications to bkn-notify and closes
// reminders when the item they point at ends.
//
// A service creates one Publisher at startup with its source name and calls
// Publish after the business transaction commits, only when a state really
// changed. Publish checks the fields and queues the request; it never waits
// for the network. Requests that still fail after retries, or that find the
// queue full, are dropped and counted in the log: the business pages stay
// the record, a lost notification only loses a reminder.
//
// Kinds, params and links follow docs/api/bkn-notify/kinds.md.
package notify

import (
	"context"
	"net/http"
	"strings"
)

// Publisher is what a service calls. Unit tests swap in a Recorder.
type Publisher interface {
	// Publish checks n and queues it for delivery. It returns an error only
	// when a field breaks a rule; display text that is too long is cut with
	// an ellipsis instead. ctx only carries the trace: delivery goes on
	// after the caller's request ends.
	Publish(ctx context.Context, n Notification) error
	// CloseReminder marks a reminder as handled: every recipient's copy is
	// marked seen and read, and later publications of the key are written
	// closed. With OnlyFor it closes only those recipients' copies.
	CloseReminder(ctx context.Context, dedupKey string, opts ...CloseOption) error
	// Shutdown stops taking requests and sends what is queued, for at most
	// five seconds or until ctx ends.
	Shutdown(ctx context.Context) error
}

// Config sets up a Publisher.
type Config struct {
	// BaseURL is bkn-notify's in-cluster address with scheme and port, as in
	// BKN_NOTIFY_URL. Empty means notifications are off: the Publisher does
	// nothing.
	BaseURL string
	// Source is this service's name, the same as its Helm chart. Every kind
	// it publishes starts with "<Source>.".
	Source string
	// HTTPClient sends the requests; nil uses a plain client. Each attempt
	// has its own two-second timeout either way.
	HTTPClient *http.Client
	// Logger receives the dropped-request summaries; nil uses comm-go's
	// global logger.
	Logger Logger
}

// Logger is the one method the Publisher logs with.
type Logger interface {
	Warnf(template string, args ...interface{})
}

// Notification is one event for one or more people.
type Notification struct {
	// Kind is "<source>.<object>.<event>", e.g. vega-backend.build_task.failed.
	Kind string
	// DedupKey names the event: the object ID and state, plus what tells one
	// entry into the state from another when the object can repeat it. A
	// reminder's key must be derivable again when the item ends.
	DedupKey string
	// Recipients are account IDs, as the token subject. More than 100 are
	// sent in several requests.
	Recipients []string
	// Params fill Studio's template for the kind. Plain text only, nothing a
	// recipient may not see, no secrets.
	Params map[string]string
	// FallbackTitle is shown when Studio has no template for the kind, in
	// the platform's default language.
	FallbackTitle string
	// Link is a Studio in-app path without the route root.
	Link string
	// Actions are at most two next steps.
	Actions []Action
	// TodoReminder is set only when the item is already in the top bar's
	// todo count.
	TodoReminder bool
}

// Action is a next step: a button that opens Link.
type Action struct {
	ID            string
	FallbackLabel string
	Link          string
}

// CloseOption narrows CloseReminder.
type CloseOption func(*closeOptions)

type closeOptions struct {
	only       bool
	recipients []string
}

// OnlyFor closes the reminder for these recipients only, for example one
// reviewer who rejected while others can still decide. It needs at least one
// recipient: closing for everyone is CloseReminder without options.
func OnlyFor(recipients ...string) CloseOption {
	return func(o *closeOptions) {
		o.only = true
		o.recipients = append(o.recipients, recipients...)
	}
}

// NewPublisher returns the Publisher for cfg, one that does nothing when
// BaseURL is empty.
func NewPublisher(cfg Config) Publisher {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return noop{}
	}
	return newClient(cfg, defaultLimits())
}

type noop struct{}

func (noop) Publish(context.Context, Notification) error                 { return nil }
func (noop) CloseReminder(context.Context, string, ...CloseOption) error { return nil }
func (noop) Shutdown(context.Context) error                              { return nil }
