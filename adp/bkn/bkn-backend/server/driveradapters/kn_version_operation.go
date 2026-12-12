// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
)

// Enabling versioning and publishing write the concept index of the new version for the whole
// network before they commit. On a large network that outlasts the proxies in front of
// bkn-backend, and a proxy that gives up cancels the request, which rolls the operation back.
//
// A request that sends "Prefer: respond-async" with an Idempotency-Key runs the operation apart
// from its connection. When it ends within knVersionAsyncWait the response is the one the
// request would have had anyway; otherwise 202 names the operation, and
// GET .../versioning/operations/:key answers 202 until it ends, then that same response.
// Without the preference, or without a key, the request runs as before.
//
// Operations are kept in memory, by the replica that runs them, for an hour after they end. A
// restart loses them and rolls back one that was running; asking about it then answers 404, and
// the versioning state tells whether it committed.
const (
	knVersionAsyncWait      = 5 * time.Second
	knVersionOperationKeep  = time.Hour
	knVersionOperationRetry = "2"
)

// knVersionOutcome is the response an operation ends with.
type knVersionOutcome struct {
	status int
	body   any
	err    error
}

type knVersionOperation struct {
	done    chan struct{}
	outcome knVersionOutcome
	ended   time.Time
}

func (op *knVersionOperation) finished() bool {
	select {
	case <-op.done:
		return true
	default:
		return false
	}
}

type knVersionOperations struct {
	mu   sync.Mutex
	ops  map[string]*knVersionOperation
	wait time.Duration
	now  func() time.Time
}

func newKNVersionOperations() *knVersionOperations {
	return &knVersionOperations{ops: map[string]*knVersionOperation{}, wait: knVersionAsyncWait, now: time.Now}
}

var defaultKNVersionOperations = newKNVersionOperations()

func (r *restHandler) knVersionOperations() *knVersionOperations {
	if r.versionOps != nil {
		return r.versionOps
	}
	return defaultKNVersionOperations
}

func knVersionOperationID(knID, key string) string { return knID + "\x00" + key }

// start runs the operation of knID named by key, unless one with that key is running or ended
// well, which is returned instead: the key names one operation, as it does for the version
// service. One that failed is run again, as a request repeated with its key would be.
func (o *knVersionOperations) start(ctx context.Context, knID, key string,
	run func(context.Context) knVersionOutcome) *knVersionOperation {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	id := knVersionOperationID(knID, key)
	if op, ok := o.ops[id]; ok && (!op.finished() || op.outcome.err == nil) {
		return op
	}
	op := &knVersionOperation{done: make(chan struct{})}
	o.ops[id] = op
	// The connection may go away; the operation, and what it reads from the request context
	// (the account, the language, the trace), stay.
	ctx = context.WithoutCancel(ctx)
	go func() {
		outcome := runKNVersionOperation(ctx, run)
		o.mu.Lock()
		op.outcome, op.ended = outcome, o.now()
		o.mu.Unlock()
		close(op.done)
	}()
	return op
}

// runKNVersionOperation turns a panic into an internal error: no recovery middleware covers a
// goroutine, and one would stop the service.
func runKNVersionOperation(ctx context.Context, run func(context.Context) knVersionOutcome) (outcome knVersionOutcome) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err := fmt.Errorf("version operation panicked: %v", recovered)
			otellog.LogError(ctx, "Knowledge network version operation failed", err)
			outcome = knVersionOutcome{err: httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KNVersion_InternalError).WithErrorDetails(err.Error())}
		}
	}()
	return run(ctx)
}

func (o *knVersionOperations) find(knID, key string) *knVersionOperation {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	return o.ops[knVersionOperationID(knID, key)]
}

// sweepLocked forgets the operations that ended more than knVersionOperationKeep ago.
func (o *knVersionOperations) sweepLocked() {
	cutoff := o.now().Add(-knVersionOperationKeep)
	for id, op := range o.ops {
		if op.finished() && op.ended.Before(cutoff) {
			delete(o.ops, id)
		}
	}
}

// prefersAsync reports "Prefer: respond-async" (RFC 7240) among the request's preferences.
func prefersAsync(c *gin.Context) bool {
	for _, header := range c.Request.Header.Values("Prefer") {
		for _, preference := range strings.Split(header, ",") {
			name, _, _ := strings.Cut(preference, ";")
			if strings.EqualFold(strings.TrimSpace(name), "respond-async") {
				return true
			}
		}
	}
	return false
}

// replyKNVersionOperation answers an operation that may outlast the proxies: see the comment at
// the top of this file.
func (r *restHandler) replyKNVersionOperation(c *gin.Context, ctx context.Context, key string,
	run func(context.Context) knVersionOutcome) {
	if key == "" || !prefersAsync(c) {
		replyKNVersionOutcome(c, run(ctx))
		return
	}
	knID := c.Param("kn_id")
	ops := r.knVersionOperations()
	op := ops.start(ctx, knID, key, run)
	timer := time.NewTimer(ops.wait)
	defer timer.Stop()
	select {
	case <-op.done:
		replyKNVersionOutcome(c, op.outcome)
	case <-timer.C:
		replyKNVersionRunning(c, knID, key)
	}
}

// getKNVersionOperation answers GET /versioning/operations/:key.
func (r *restHandler) getKNVersionOperation(c *gin.Context, ctx context.Context) {
	knID, key := c.Param("kn_id"), c.Param("key")
	// Asking about an operation needs what reading the network's versioning needs.
	if _, err := r.kvs.GetState(ctx, knID); err != nil {
		replyKNVersionError(c, err)
		return
	}
	op := r.knVersionOperations().find(knID, key)
	if op == nil {
		replyKNVersionError(c, httperrors.NewHTTPError(i18n.GetLanguageCtx(c), http.StatusNotFound,
			berrors.BknBackend_KNVersion_OperationNotFound))
		return
	}
	if !op.finished() {
		replyKNVersionRunning(c, knID, key)
		return
	}
	replyKNVersionOutcome(c, op.outcome)
}

func replyKNVersionOutcome(c *gin.Context, outcome knVersionOutcome) {
	if outcome.err != nil {
		replyKNVersionError(c, outcome.err)
		return
	}
	rest.ReplyOK(c, outcome.status, outcome.body)
}

func replyKNVersionRunning(c *gin.Context, knID, key string) {
	c.Header("Location", fmt.Sprintf("/api/bkn-backend/v1/knowledge-networks/%s/versioning/operations/%s",
		url.PathEscape(knID), url.PathEscape(key)))
	c.Header("Retry-After", knVersionOperationRetry)
	rest.ReplyOK(c, http.StatusAccepted, gin.H{"status": "running", "operation": key})
}
