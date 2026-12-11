// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
)

const (
	publishPath = "/api/notify/in/v1/notifications"
	closePath   = "/api/notify/in/v1/notifications/close"
)

// Reasons a request is dropped, as they appear in the log.
const (
	dropQueueFull = "queue_full"
	dropRejected  = "rejected"
	dropFailed    = "failed"
	dropShutdown  = "shutdown"
)

type limits struct {
	queue           int
	workers         int
	attemptTimeout  time.Duration
	retries         int
	backoff         time.Duration
	shutdownTimeout time.Duration
	logEvery        time.Duration
}

func defaultLimits() limits {
	return limits{
		queue:           1000,
		workers:         2,
		attemptTimeout:  2 * time.Second,
		retries:         3,
		backoff:         200 * time.Millisecond,
		shutdownTimeout: 5 * time.Second,
		logEvery:        time.Minute,
	}
}

// request is one HTTP call waiting in the queue.
type request struct {
	path   string
	body   []byte
	header http.Header
}

type client struct {
	baseURL string
	source  string
	http    *http.Client
	limits  limits
	drops   *dropLog

	mu     sync.RWMutex
	closed bool
	queue  chan request

	// stop ends the attempts in flight once Shutdown gives up waiting.
	stop    context.Context
	abort   context.CancelFunc
	workers sync.WaitGroup
}

func newClient(cfg Config, l limits) *client {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	log := cfg.Logger
	if log == nil {
		log = logger.GetLogger()
	}
	stop, abort := context.WithCancel(context.Background())
	c := &client{
		baseURL: strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		source:  cfg.Source,
		http:    httpClient,
		limits:  l,
		drops:   &dropLog{log: log, every: l.logEvery, counts: map[string]int{}},
		queue:   make(chan request, l.queue),
		stop:    stop,
		abort:   abort,
	}
	c.workers.Add(l.workers)
	for i := 0; i < l.workers; i++ {
		go c.work()
	}
	return c
}

type wireAction struct {
	ID            string `json:"id"`
	FallbackLabel string `json:"fallback_label"`
	Link          string `json:"link"`
}

func wireActions(actions []Action) []wireAction {
	if len(actions) == 0 {
		return nil
	}
	out := make([]wireAction, len(actions))
	for i, a := range actions {
		out[i] = wireAction(a)
	}
	return out
}

type publishBody struct {
	Source        string            `json:"source"`
	Kind          string            `json:"kind"`
	DedupKey      string            `json:"dedup_key"`
	Recipients    []string          `json:"recipients"`
	Params        map[string]string `json:"params,omitempty"`
	FallbackTitle string            `json:"fallback_title"`
	Link          string            `json:"link,omitempty"`
	Actions       []wireAction      `json:"actions,omitempty"`
	TodoReminder  bool              `json:"todo_reminder,omitempty"`
}

// closeBody leaves recipients out to close for everyone; prepareClose never
// gives an empty list, so a request never closes for everyone by accident.
type closeBody struct {
	Source     string   `json:"source"`
	DedupKey   string   `json:"dedup_key"`
	Recipients []string `json:"recipients,omitempty"`
}

func (c *client) Publish(ctx context.Context, n Notification) error {
	n, err := prepare(c.source, n)
	if err != nil {
		return err
	}
	header := traceHeader(ctx)
	for _, recipients := range chunks(n.Recipients, maxRecipients) {
		body, err := json.Marshal(publishBody{
			Source: c.source, Kind: n.Kind, DedupKey: n.DedupKey, Recipients: recipients,
			Params: n.Params, FallbackTitle: n.FallbackTitle, Link: n.Link,
			Actions: wireActions(n.Actions), TodoReminder: n.TodoReminder,
		})
		if err != nil {
			return fmt.Errorf("notify: encode notification: %w", err)
		}
		c.enqueue(request{path: publishPath, body: body, header: header})
	}
	return nil
}

func (c *client) CloseReminder(ctx context.Context, dedupKey string, opts ...CloseOption) error {
	recipients, err := prepareClose(c.source, dedupKey, opts)
	if err != nil {
		return err
	}
	header := traceHeader(ctx)
	groups := [][]string{nil}
	if recipients != nil {
		groups = chunks(recipients, maxRecipients)
	}
	for _, group := range groups {
		body, err := json.Marshal(closeBody{Source: c.source, DedupKey: dedupKey, Recipients: group})
		if err != nil {
			return fmt.Errorf("notify: encode close request: %w", err)
		}
		c.enqueue(request{path: closePath, body: body, header: header})
	}
	return nil
}

// enqueue never blocks: a full queue drops the request.
func (c *client) enqueue(r request) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		c.drops.add(dropShutdown)
		return
	}
	select {
	case c.queue <- r:
	default:
		c.drops.add(dropQueueFull)
	}
}

func (c *client) work() {
	defer c.workers.Done()
	for r := range c.queue {
		if c.stop.Err() != nil {
			c.drops.add(dropShutdown)
			continue
		}
		c.deliver(r)
	}
}

// deliver tries a request once and retries it on a network error, a 429 or
// a 5xx. Any other 4xx is a request the service will never take.
func (c *client) deliver(r request) {
	for attempt := 0; ; attempt++ {
		retry, err := c.send(r)
		if err == nil {
			return
		}
		if !retry {
			c.drops.add(dropRejected)
			return
		}
		if c.stop.Err() != nil {
			c.drops.add(dropShutdown)
			return
		}
		if attempt == c.limits.retries {
			c.drops.add(dropFailed)
			return
		}
		select {
		case <-time.After(c.limits.backoff << attempt):
		case <-c.stop.Done():
			c.drops.add(dropShutdown)
			return
		}
	}
}

func (c *client) send(r request) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(c.stop, c.limits.attemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+r.path, bytes.NewReader(r.body))
	if err != nil {
		return false, err
	}
	for key, values := range r.header {
		req.Header[key] = values
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return true, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("status %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("status %d", resp.StatusCode)
	}
}

// Shutdown stops taking requests and waits for the queue to drain, for at
// most five seconds or until ctx ends; what is left then is dropped.
func (c *client) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.queue)
	c.mu.Unlock()

	drained := make(chan struct{})
	go func() {
		c.workers.Wait()
		close(drained)
	}()
	timer := time.NewTimer(c.limits.shutdownTimeout)
	defer timer.Stop()
	var err error
	select {
	case <-drained:
	case <-timer.C:
		err = errors.New("notify: shutdown timed out, queued requests dropped")
	case <-ctx.Done():
		err = fmt.Errorf("notify: shutdown: %w", ctx.Err())
	}
	c.abort()
	<-drained
	c.drops.flush()
	return err
}

// traceHeader carries the caller's trace into the background request.
func traceHeader(ctx context.Context) http.Header {
	header := http.Header{}
	if ctx != nil {
		otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(header))
	}
	return header
}

func chunks(ids []string, size int) [][]string {
	out := make([][]string, 0, (len(ids)+size-1)/size)
	for len(ids) > size {
		out = append(out, ids[:size])
		ids = ids[size:]
	}
	return append(out, ids)
}

// dropLog counts dropped requests by reason and logs each reason at most
// once per interval, with the count since its last line, so an unavailable
// bkn-notify does not flood the log.
type dropLog struct {
	log    Logger
	every  time.Duration
	mu     sync.Mutex
	counts map[string]int
	last   map[string]time.Time
}

func (d *dropLog) add(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.counts[reason]++
	if d.last == nil {
		d.last = map[string]time.Time{}
	}
	now := time.Now()
	if last, ok := d.last[reason]; ok && now.Sub(last) < d.every {
		return
	}
	d.last[reason] = now
	d.log.Warnf("bkn-notify: dropped %d notification request(s): %s", d.counts[reason], reason)
	d.counts[reason] = 0
}

// flush logs the counts not logged yet.
func (d *dropLog) flush() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for reason, count := range d.counts {
		if count > 0 {
			d.log.Warnf("bkn-notify: dropped %d notification request(s): %s", count, reason)
			d.counts[reason] = 0
		}
	}
}
