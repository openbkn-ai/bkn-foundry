// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package token

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// maxCachedTokens bounds the cache; past it the expired entries are dropped,
// and if none have expired, all of them.
const maxCachedTokens = 10000

// sharedVerifyTimeout bounds one introspection that several requests wait on,
// so that one caller's cancelled request does not fail the others.
const sharedVerifyTimeout = 10 * time.Second

// Cached answers repeated checks of one credential from memory for ttl after
// a successful check, and merges concurrent checks of one credential into one
// call. Failures are never cached. A revoked credential is still accepted
// until its entry expires, so it serves only the unread summary, which the
// bell polls every minute.
type Cached struct {
	inner driven.TokenVerifier
	ttl   time.Duration
	now   func() time.Time

	mu      sync.Mutex
	entries map[string]cacheEntry
	group   singleflight.Group
}

type cacheEntry struct {
	caller  entity.Caller
	expires time.Time
}

var _ driven.TokenVerifier = (*Cached)(nil)

// NewCached wraps a verifier. A ttl of zero or less keeps only the merging of
// concurrent checks.
func NewCached(inner driven.TokenVerifier, ttl time.Duration) *Cached {
	return &Cached{inner: inner, ttl: ttl, now: time.Now, entries: map[string]cacheEntry{}}
}

func (c *Cached) Verify(ctx context.Context, token string) (entity.Caller, error) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	if caller, ok := c.lookup(key); ok {
		return caller, nil
	}
	result, err, _ := c.group.Do(key, func() (any, error) {
		shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedVerifyTimeout)
		defer cancel()
		caller, err := c.inner.Verify(shared, token)
		if err == nil {
			c.store(key, caller)
		}
		return caller, err
	})
	if err != nil {
		return entity.Caller{}, err
	}
	return result.(entity.Caller), nil
}

func (c *Cached) lookup(key string) (entity.Caller, bool) {
	if c.ttl <= 0 {
		return entity.Caller{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !c.now().Before(entry.expires) {
		return entity.Caller{}, false
	}
	return entry.caller, true
}

func (c *Cached) store(key string, caller entity.Caller) {
	if c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= maxCachedTokens {
		for k, entry := range c.entries {
			if !now.Before(entry.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxCachedTokens {
			c.entries = map[string]cacheEntry{}
		}
	}
	c.entries[key] = cacheEntry{caller: caller, expires: now.Add(c.ttl)}
}
