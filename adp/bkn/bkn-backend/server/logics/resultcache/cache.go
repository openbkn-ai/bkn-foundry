// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package resultcache keeps the results of Vega reads in Redis and answers a
// read from there only when the data is confirmed unchanged.
//
// Each table a read uses has a fingerprint: its row count with the sum (integer)
// or the maximum (datetime) of its object type's incremental key. A result is
// kept with the fingerprint taken before its query ran, and answers a later read
// only when the fingerprint taken for that read is the same. Nothing expires by
// age, and every error leads to the ordinary query.
package resultcache

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/singleflight"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// How a read was answered, recorded on its span. All but the first two ran the
// query.
const (
	outcomeHit         = "hit"
	outcomeMerged      = "merged"             // the query of a concurrent read answered it
	outcomeMiss        = "miss"               // the data changed, or no result was kept
	outcomeFirstRead   = "first_read"         // nothing is known yet about what the query costs
	outcomeNoKey       = "no_incremental_key" // a table without a usable incremental key
	outcomeVolatile    = "volatile"           // the result changes while the data does not
	outcomeTooLarge    = "too_large"
	outcomeCheap       = "cheap" // checking the data would cost too much next to the query
	outcomeProbeFailed = "probe_failed"
	outcomeNoStore     = "store_unavailable"

	spanAttrOutcome = "result_cache.outcome"
)

// usesClock finds, in the JSON of a request, what Vega or the source evaluates
// against the current time: the before and current operations, and date text such
// as "now-1d" (OpenSearch) or 'today' (PostgreSQL). It finds ordinary text that
// starts with these words too, which costs that read only its cache.
var usesClock = regexp.MustCompile(`(?i)"operation":"(before|current)"|["']\s*(now|today|tomorrow|yesterday)`)

// Cache is shared by every read path of the process; instances of the service
// share its content through Redis. A nil Cache only runs queries.
type Cache struct {
	rdb      redis.UniversalClient
	settings func() common.ResultCacheSetting
	flights  singleflight.Group
	// skipUntil is when Redis is tried again after a failure, in Unix nanoseconds.
	skipUntil atomic.Int64
}

// New returns a cache that reads its settings on every use.
func New(rdb redis.UniversalClient, settings func() common.ResultCacheSetting) *Cache {
	return &Cache{rdb: rdb, settings: settings}
}

// Source is a table a read uses: the field and type its object type's
// incremental key maps to. An empty Field or a type that cannot show changes
// keeps the read out of the cache.
type Source struct {
	ResourceID string
	Field      string
	Type       string
}

// Request describes one read. Identity, API and Body together decide the result:
// two reads that agree on them may answer each other.
type Request struct {
	// Identity is the account the read runs as, and the proxy binding if any.
	Identity any
	// API names the Vega route and what its path holds.
	API string
	// Body is what is sent there, without anything that differs between two
	// reads of the same data, such as the time left.
	Body    any
	Sources []Source
	// Probe reads a table's data under the same identity as the query.
	Probe Probe
	// Deadline is when the read stops waiting for others; zero leaves that to
	// the context.
	Deadline time.Time
}

// Probe runs one Vega resource data query.
type Probe func(ctx context.Context, resourceID string,
	params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error)

// Read answers the request from the cache, or runs query. The result belongs to
// the caller, who may change it.
func Read[T any](ctx context.Context, c *Cache, request Request,
	query func(context.Context) (*T, error)) (*T, error) {
	if c == nil {
		return query(ctx)
	}
	setting := c.settings()
	if !setting.Enabled {
		return query(ctx)
	}
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Read through the result cache")
	defer span.End()
	r := &read[T]{Cache: c, setting: setting, request: request, query: query}
	value, outcome, err := r.answer(ctx)
	span.SetAttributes(attribute.String(spanAttrOutcome, outcome))
	logger.Debugf("Result cache: %s for %s", outcome, request.API)
	return value, err
}

type read[T any] struct {
	*Cache
	setting common.ResultCacheSetting
	request Request
	query   func(context.Context) (*T, error)
	key     string
}

func (r *read[T]) answer(ctx context.Context) (*T, string, error) {
	bypass := func(outcome string) (*T, string, error) {
		value, err := r.query(ctx)
		return value, outcome, err
	}
	sources, ok := usableSources(r.request.Sources)
	if !ok {
		return bypass(outcomeNoKey)
	}
	if time.Now().UnixNano() < r.skipUntil.Load() {
		return bypass(outcomeNoStore)
	}
	body, err := json.Marshal(r.request.Body)
	// Relation membership depends on other resources that are not included in
	// the fingerprints of a single-resource read. Always resolve it afresh.
	if err != nil || usesClock.Match(body) || bytes.Contains(body, []byte(`"operation":"relation_in"`)) {
		return bypass(outcomeVolatile)
	}
	identity := digest(r.request.Identity)
	r.key = digest(identity, r.request.API, string(body), sources)

	known, err := r.recall(ctx, r.key)
	switch {
	case err != nil:
		return bypass(outcomeNoStore)
	case known == nil:
		return r.direct(ctx, outcomeFirstRead)
	case known.TooLarge:
		return bypass(outcomeTooLarge)
	}

	wait := ctx
	if !r.request.Deadline.IsZero() {
		var cancel context.CancelFunc
		wait, cancel = context.WithDeadline(ctx, r.request.Deadline)
		defer cancel()
	}
	budget := known.Elapsed / time.Duration(max(r.setting.MinGain, 1))
	fingerprint, problem := r.fingerprint(wait, r.request.Probe, identity, sources, known.Origin, budget)
	switch problem {
	case "":
		return r.shared(ctx, wait, fingerprint, known.Origin)
	case outcomeNoStore:
		return bypass(problem)
	}
	return r.direct(ctx, problem)
}

// direct runs the query and remembers what it cost, which decides whether later
// reads check for a kept result.
func (r *read[T]) direct(ctx context.Context, outcome string) (*T, string, error) {
	started := time.Now()
	value, err := r.query(ctx)
	if err == nil {
		r.remember(ctx, r.key, cost{Elapsed: time.Since(started), Origin: origin(value)}, r.setting.IdleTTL)
	}
	return value, outcome, err
}

// shared answers from the result kept with this fingerprint, or from one query
// that every concurrent read of the same result waits for, in this instance and
// in the others. The query keeps running when the read that started it is
// canceled. A failure is never shared: each read reports its own.
func (r *read[T]) shared(ctx, wait context.Context, fingerprint, from string) (*T, string, error) {
	// Written only by the flight this read leads, and read after it is done.
	var own *T
	var ownErr error
	var outcome string
	flight := r.flights.DoChan(r.key+fingerprint, func() (any, error) {
		waiting, stop := detach(wait)
		defer stop()
		var data []byte
		data, outcome = r.entry(waiting, r.key, fingerprint, r.setting.IdleTTL, func() []byte {
			querying, stop := detach(ctx)
			defer stop()
			started := time.Now()
			if own, ownErr = r.query(querying); ownErr != nil {
				return nil
			}
			spent := cost{Elapsed: time.Since(started), Origin: origin(own)}
			var kept []byte
			// A result from another place than the fingerprint says nothing about it.
			if spent.Origin == from {
				kept = encode(own)
				spent.TooLarge = len(kept) > r.setting.MaxEntryBytes
			}
			if kept != nil && !spent.TooLarge {
				r.keep(querying, r.key, fingerprint, kept, r.setting.IdleTTL)
			}
			r.remember(querying, r.key, spent, r.setting.IdleTTL)
			return kept
		})
		return data, nil
	})
	select {
	case <-wait.Done():
	case result := <-flight:
		if own != nil || ownErr != nil {
			return own, outcome, ownErr
		}
		if outcome == "" {
			outcome = outcomeMerged
		}
		if data, _ := result.Val.([]byte); data != nil {
			if value, err := decode[T](data); err == nil {
				return value, outcome, nil
			}
			r.drop(ctx, r.key)
		}
	}
	value, err := r.query(ctx)
	return value, outcomeMiss, err
}

// detach keeps a context's values and deadline but not its cancellation.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(detached, deadline)
	}
	return detached, func() {}
}

// usableSources returns the tables in a fixed order, each once, or false when one
// of them has no incremental key that shows its changes.
func usableSources(sources []Source) ([]Source, bool) {
	for _, source := range sources {
		if source.ResourceID == "" || source.Field == "" || aggregateOf(source.Type) == "" {
			return nil, false
		}
	}
	sorted := slices.Clone(sources)
	slices.SortFunc(sorted, func(a, b Source) int {
		return cmp.Or(strings.Compare(a.ResourceID, b.ResourceID), strings.Compare(a.Field, b.Field),
			strings.Compare(a.Type, b.Type))
	})
	return slices.Compact(sorted), len(sources) > 0
}

// origin is where Vega read a result from. An empty one keeps it out of the cache.
func origin(result any) string {
	switch result := result.(type) {
	case *interfaces.DatasetQueryResponse:
		if result != nil {
			return result.QuerySource
		}
	case *interfaces.RawQueryResponse:
		if result != nil {
			return interfaces.VEGA_QUERY_SOURCE_SOURCE
		}
	}
	return ""
}

// digest hashes the JSON of its parts, so that a key in Redis shows neither the
// account nor the query. Parts JSON cannot hold get a digest nothing else has.
func digest(parts ...any) string {
	data, err := json.Marshal(parts)
	if err != nil {
		return rand.Text()
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// encode returns nil for a result that cannot be kept.
func encode(result any) []byte {
	data, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	var compressed bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if _, err := writer.Write(data); err != nil || writer.Close() != nil {
		return nil
	}
	return compressed.Bytes()
}

func decode[T any](data []byte) (*T, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	value := new(T)
	return value, jsoncodec.Unmarshal(plain, value)
}
