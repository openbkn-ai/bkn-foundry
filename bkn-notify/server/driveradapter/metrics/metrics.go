// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package metrics counts publishes, closes, validation failures and cleanup,
// follows the outbound sends, and serves it all in the Prometheus text format,
// as bkn-safe does.
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// OtherSource is the source label of every source not in the known list, so
// that a caller making up sources cannot grow the label set without bound.
const OtherSource = "other"

// Registry holds the counters. The zero value is not usable; use New.
type Registry struct {
	sources map[string]bool

	mu       sync.Mutex
	counters map[string]*counter
}

type counter struct {
	help   string
	labels []string
	values map[string]float64 // keyed by the label values joined with \x00
}

// Counter names and their labels.
const (
	PublishRequests  = "bkn_notify_publish_requests_total"
	PublishedRows    = "bkn_notify_published_notifications_total"
	CloseRequests    = "bkn_notify_close_requests_total"
	ClosedRows       = "bkn_notify_closed_notifications_total"
	ValidationErrors = "bkn_notify_validation_failures_total"
	CleanRuns        = "bkn_notify_clean_runs_total"
	CleanedRows      = "bkn_notify_cleaned_rows_total"
	OutboundSends    = "bkn_notify_outbound_sends_total"
	OutboundSeconds  = "bkn_notify_outbound_delivery_seconds_total"
	// OutboundPending is a gauge.
	OutboundPending = "bkn_notify_outbound_pending"
)

// New returns a registry that keeps the given sources as label values.
func New(knownSources []string) *Registry {
	r := &Registry{sources: map[string]bool{}, counters: map[string]*counter{}}
	for _, s := range knownSources {
		if s = strings.TrimSpace(s); s != "" {
			r.sources[s] = true
		}
	}
	r.define(PublishRequests, "Publish requests by source and result (ok, invalid, error).", "source", "result")
	r.define(PublishedRows, "Notifications in publish requests by source and outcome (created, duplicate).", "source", "outcome")
	r.define(CloseRequests, "Close requests by source and result (ok, invalid, error).", "source", "result")
	r.define(ClosedRows, "Notifications closed by source.", "source")
	r.define(ValidationErrors, "Rejected internal requests by source, field and reason.", "source", "field", "reason")
	r.define(CleanRuns, "Cleanup runs by result (ok, error).", "result")
	r.define(CleanedRows, "Rows deleted by cleanup by table (notification, key, merge_lock, outbound).", "table")
	r.define(OutboundSends, "Outbound sends by channel and result (sent, merged, retried, failed, cancelled).", "channel", "result")
	r.define(OutboundSeconds, "Seconds from publication to message, added up over the sent ones, by channel.", "channel")
	r.define(OutboundPending, "Outbound sends not ended yet, by channel. Every replica reports the same total: use max, not sum.", "channel")
	return r
}

func (r *Registry) define(name, help string, labels ...string) {
	r.counters[name] = &counter{help: help, labels: labels, values: map[string]float64{}}
}

// Source returns the label value for a source.
func (r *Registry) Source(source string) string {
	if r.sources[source] {
		return source
	}
	return OtherSource
}

// Add adds delta to a counter. The label values go in the counter's order.
func (r *Registry) Add(name string, delta float64, labelValues ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.counters[name]
	if !ok || len(labelValues) != len(c.labels) {
		return
	}
	c.values[strings.Join(labelValues, "\x00")] += delta
}

// Set gives a gauge its value.
func (r *Registry) Set(name string, value float64, labelValues ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.counters[name]; ok && len(labelValues) == len(c.labels) {
		c.values[strings.Join(labelValues, "\x00")] = value
	}
}

// Value returns a counter's value, for tests.
func (r *Registry) Value(name string, labelValues ...string) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.counters[name]
	if !ok {
		return 0
	}
	return c.values[strings.Join(labelValues, "\x00")]
}

// ServeHTTP writes every counter in the Prometheus text exposition format.
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	names := make([]string, 0, len(r.counters))
	for name := range r.counters {
		names = append(names, name)
	}
	sort.Strings(names)
	var out strings.Builder
	for _, name := range names {
		c := r.counters[name]
		kind := "gauge"
		if strings.HasSuffix(name, "_total") {
			kind = "counter"
		}
		fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s %s\n", name, c.help, name, kind)
		keys := make([]string, 0, len(c.values))
		for key := range c.values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			values := strings.Split(key, "\x00")
			pairs := make([]string, len(values))
			for i, v := range values {
				pairs[i] = fmt.Sprintf("%s=%q", c.labels[i], v)
			}
			fmt.Fprintf(&out, "%s{%s} %g\n", name, strings.Join(pairs, ","), c.values[key])
		}
	}
	_, _ = w.Write([]byte(out.String()))
}
