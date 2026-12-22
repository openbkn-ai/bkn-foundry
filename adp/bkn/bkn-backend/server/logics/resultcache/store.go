// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resultcache

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
)

const (
	// The version changes with the format of anything kept below it.
	keyPrefix = "bkn:rc:v1:"

	// redisTimeout bounds each exchange, so a Redis that hangs costs a read
	// little before its query runs without the cache.
	redisTimeout = 100 * time.Millisecond
	// redisRetry is how long reads skip the cache after Redis failed, so that
	// only one of them waits for a Redis that hangs.
	redisRetry = 5 * time.Second
	// costMemory is how long the cost of a table's last probe counts.
	costMemory = time.Minute
	// queryLock is how long a crashed instance keeps the others waiting for the
	// result it was querying; a running one renews the lock.
	queryLock = 10 * time.Second
	// probeLockMargin is what a probe's lock outlives its timeout by.
	probeLockMargin = time.Second
	pollInterval    = 10 * time.Millisecond
)

// cost is what is remembered of a read's last query.
type cost struct {
	Elapsed  time.Duration `json:"elapsed"`
	Origin   string        `json:"origin"`
	TooLarge bool          `json:"too_large,omitempty"`
}

func costKey(key string) string     { return keyPrefix + "q:" + key }
func entryKey(key string) string    { return keyPrefix + "e:" + key }
func roundKey(target string) string { return keyPrefix + "p:" + target }
func lockKey(subject string) string { return keyPrefix + "l:" + subject }
func millis(d time.Duration) int64  { return d.Milliseconds() }

func (c *Cache) failed(err error) {
	if errors.Is(err, context.Canceled) {
		return // the caller gave up, not Redis
	}
	c.skipUntil.Store(time.Now().Add(redisRetry).UnixNano())
	logger.Warnf("Result cache: Redis failed, reads skip the cache for %s: %s", redisRetry, common.SafeErrorSummary(err))
}

// recall returns nil for a read nothing is remembered of.
func (c *Cache) recall(ctx context.Context, key string) (*cost, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	data, err := c.rdb.Get(ctx, costKey(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		c.failed(err)
		return nil, err
	}
	known := &cost{}
	return known, json.Unmarshal(data, known)
}

func (c *Cache) remember(ctx context.Context, key string, known cost, ttl time.Duration) {
	if known.Origin == "" {
		return
	}
	data, _ := json.Marshal(known)
	c.set(ctx, costKey(key), data, ttl)
}

// keep stores a result with the fingerprint it answers for, over the last one.
func (c *Cache) keep(ctx context.Context, key, fingerprint string, data []byte, ttl time.Duration) {
	c.set(ctx, entryKey(key), append([]byte(fingerprint), data...), ttl)
}

func (c *Cache) set(ctx context.Context, key string, data []byte, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	if err := c.rdb.Set(ctx, key, data, ttl).Err(); err != nil {
		c.failed(err)
	}
}

func (c *Cache) drop(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	_ = c.rdb.Del(ctx, entryKey(key)).Err()
}

// claimEntry answers with the kept result when it carries the fingerprint, and
// otherwise with whether the caller now holds the lock to query it.
// KEYS: entry, cost, lock. ARGV: fingerprint, idle TTL, token, lock TTL.
var claimEntry = redis.NewScript(`
if redis.call('GETRANGE', KEYS[1], 0, #ARGV[1] - 1) == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  redis.call('PEXPIRE', KEYS[2], ARGV[2])
  return redis.call('GET', KEYS[1])
end
if redis.call('SET', KEYS[3], ARGV[3], 'NX', 'PX', ARGV[4]) then return 1 end
return 0`)

// entry returns the result kept with the fingerprint, waiting for an instance
// that is querying it. Without one it runs query, which keeps what it returns.
func (c *Cache) entry(ctx context.Context, key, fingerprint string, ttl time.Duration,
	query func() []byte) ([]byte, string) {
	token, lock := rand.Text(), lockKey(key+fingerprint)
	for waited := false; ; waited = true {
		data, found, ours, err := c.claim(ctx, claimEntry, []string{entryKey(key), costKey(key), lock},
			fingerprint, millis(ttl), token, millis(queryLock))
		switch {
		case err != nil:
			return query(), outcomeNoStore
		case found && waited:
			return []byte(data[len(fingerprint):]), outcomeMerged
		case found:
			return []byte(data[len(fingerprint):]), outcomeHit
		case ours && waited:
			// The query waited for kept nothing: it failed, or its result was too
			// large. Those who waited query side by side, not one after another.
			c.unlock(ctx, lock, token)
			return query(), outcomeMiss
		case ours:
			defer c.hold(ctx, lock, token)()
			return query(), outcomeMiss
		}
		if !pause(ctx) {
			return nil, ""
		}
	}
}

var renewLock = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
return 0`)

// hold renews a lock until the returned function releases it.
func (c *Cache) hold(ctx context.Context, lock, token string) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(queryLock / 3)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				c.run(ctx, renewLock, []string{lock}, token, millis(queryLock))
			}
		}
	}()
	return func() {
		close(done)
		c.unlock(ctx, lock, token)
	}
}

var releaseLock = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0`)

func (c *Cache) unlock(ctx context.Context, lock, token string) {
	c.run(ctx, releaseLock, []string{lock}, token)
}

// arrive returns, for each table, how many probes were started so far and what
// the last one cost.
func (c *Cache) arrive(ctx context.Context, targets []string) ([]int64, []time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	pipe := c.rdb.Pipeline()
	replies := make([]*redis.SliceCmd, len(targets))
	for i, target := range targets {
		replies[i] = pipe.HMGet(ctx, roundKey(target), "started", "cost")
	}
	if _, err := pipe.Exec(ctx); err != nil {
		c.failed(err)
		return nil, nil, err
	}
	started, costs := make([]int64, len(targets)), make([]time.Duration, len(targets))
	for i, reply := range replies {
		var state struct {
			Started int64 `redis:"started"`
			Cost    int64 `redis:"cost"`
		}
		if err := reply.Scan(&state); err != nil {
			return nil, nil, fmt.Errorf("read the probe state: %w", err)
		}
		started[i], costs[i] = state.Started, time.Duration(state.Cost)
	}
	return started, costs, nil
}

// claimRound answers with what a probe started after the caller arrived found,
// and otherwise with whether the caller now holds the lock to run the next one.
// A failure counts only for callers who would not give a probe more time.
// KEYS: round, lock. ARGV: probes started on arrival, budget, token, lock TTL,
// round TTL.
var claimRound = redis.NewScript(`
local last = redis.call('HMGET', KEYS[1], 'finished', 'value', 'cost')
if tonumber(last[1] or 0) > tonumber(ARGV[1]) and (last[2] ~= '' or tonumber(last[3]) >= tonumber(ARGV[2])) then
  return last[2]
end
if redis.call('SET', KEYS[2], ARGV[3], 'NX', 'PX', ARGV[4]) then
  redis.call('HINCRBY', KEYS[1], 'started', 1)
  redis.call('PEXPIRE', KEYS[1], ARGV[5])
  return 1
end
return 0`)

func (c *Cache) joinRound(ctx context.Context, target string, arrived int64, budget time.Duration,
	token string) (value string, done, ours bool, err error) {
	lock := budget + probeLockMargin
	return c.claim(ctx, claimRound, []string{roundKey(target), lockKey(target)},
		arrived, int64(budget), token, millis(lock), millis(lock+costMemory))
}

// finishRound publishes a probe. An instance that lost its lock publishes
// nothing: others may have started a probe since.
// KEYS: round, lock. ARGV: token, value, cost, round TTL.
var finishRound = redis.NewScript(`
if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'finished', redis.call('HGET', KEYS[1], 'started') or 0, 'value', ARGV[2], 'cost', ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
return redis.call('DEL', KEYS[2])`)

func (c *Cache) finishRound(ctx context.Context, target, token, value string, spent time.Duration) {
	c.run(ctx, finishRound, []string{roundKey(target), lockKey(target)},
		token, value, strconv.FormatInt(int64(spent), 10), millis(costMemory))
}

// claim runs a script that answers with a value, with 1 when the caller got the
// lock, or with 0 when another holds it. Like run, it goes on when the caller is
// canceled: Redis may have given it a lock that nobody would release then.
func (c *Cache) claim(ctx context.Context, script *redis.Script, keys []string,
	args ...any) (value string, found, ours bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
	defer cancel()
	reply, err := script.Run(ctx, c.rdb, keys, args...).Result()
	if err != nil {
		c.failed(err)
		return "", false, false, err
	}
	if value, found = reply.(string); found {
		return value, true, false, nil
	}
	return "", false, reply == int64(1), nil
}

func (c *Cache) run(ctx context.Context, script *redis.Script, keys []string, args ...any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
	defer cancel()
	if err := script.Run(ctx, c.rdb, keys, args...).Err(); err != nil {
		c.failed(err)
	}
}

// pause waits between two looks at Redis; false when the context is done.
func pause(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pollInterval):
		return true
	}
}
