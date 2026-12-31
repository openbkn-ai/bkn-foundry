// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resultcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

type response = interfaces.DatasetQueryResponse

// world is a table in Vega and the Redis that every instance of the service
// shares. Its tests run in a synctest bubble: a query takes a second of fake
// time, a probe 10 ms, and Redis none.
type world struct {
	t       *testing.T
	redis   *miniredis.Miniredis
	setting common.ResultCacheSetting

	mu        sync.Mutex
	versions  []int64 // the incremental key of each row
	origin    string  // where Vega reads the table from
	queryTime time.Duration
	probeTime time.Duration
	queryErr  error
	probeErr  error
	// answer replaces the value of a probe's aggregate.
	answer      func(aggregate string) any
	queries     int
	probes      []*interfaces.ResourceDataQueryParams
	probing     int
	mostProbing int
}

// The log starts goroutines on its first use, which must not belong to a bubble.
func TestMain(m *testing.M) {
	logger.InitGlobalLogger(logger.LogSetting{LogLevel: "panic", LogFileName: os.DevNull})
	os.Exit(m.Run())
}

func run(t *testing.T, test func(t *testing.T, w *world)) {
	server := miniredis.RunT(t)
	synctest.Test(t, func(t *testing.T) {
		test(t, &world{
			t: t, redis: server,
			setting: common.ResultCacheSetting{
				Enabled: true, MaxEntryBytes: 1 << 20, IdleTTL: time.Hour, MinGain: 4,
			},
			versions: []int64{1, 2, 7}, origin: interfaces.VEGA_QUERY_SOURCE_SOURCE,
			queryTime: time.Second, probeTime: 10 * time.Millisecond,
		})
	})
}

// instance is one more replica of the service.
func (w *world) instance() *Cache {
	client := redis.NewClient(&redis.Options{Addr: w.redis.Addr(), MaxRetries: -1, IdleCheckFrequency: -1})
	w.t.Cleanup(func() { _ = client.Close() })
	return New(client, func() common.ResultCacheSetting { return w.setting })
}

func (w *world) request() Request {
	return Request{
		Identity: "account-1", API: "data/orders", Body: map[string]any{"limit": 10},
		Sources: []Source{{ResourceID: "orders", Field: "version", Type: "integer"}},
		Probe:   w.probe,
	}
}

// query answers with the rows as they are when it starts.
func (w *world) query(ctx context.Context) (*response, error) {
	w.mu.Lock()
	w.queries++
	result := &response{QuerySource: w.origin, Entries: []map[string]any{
		{"versions": fmt.Sprint(w.versions), "big": json.Number("9007199254740993"), "none": nil},
	}}
	took, failure := w.queryTime, w.queryErr
	w.mu.Unlock()
	if err := sleep(ctx, took); err != nil {
		return nil, err
	}
	if failure != nil {
		return nil, failure
	}
	return result, nil
}

func (w *world) probe(ctx context.Context, _ string, params *interfaces.ResourceDataQueryParams) (*response, error) {
	aggregate := params.Aggregation["aggr"].(string)
	w.mu.Lock()
	w.probes = append(w.probes, params)
	w.probing++
	w.mostProbing = max(w.mostProbing, w.probing)
	rows, sum := int64(len(w.versions)), int64(0)
	for _, version := range w.versions {
		sum += version
	}
	var value any = json.Number(fmt.Sprint(sum))
	if aggregate == "count" {
		value = json.Number(fmt.Sprint(rows))
	}
	if w.answer != nil {
		value = w.answer(aggregate)
	}
	result := &response{QuerySource: w.origin, Entries: []map[string]any{{probeAlias: value}}}
	if params.NeedTotal {
		result.TotalCount = &rows
	}
	took, failure := w.probeTime, w.probeErr
	w.mu.Unlock()
	err := sleep(ctx, took)
	w.mu.Lock()
	w.probing--
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return result, failure
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (w *world) change(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
}

// counts returns the queries and probe requests since the last call.
func (w *world) counts() (queries, probes int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	queries, probes = w.queries, len(w.probes)
	w.queries, w.probes, w.mostProbing = 0, nil, 0
	return queries, probes
}

// pass lets time go by for the service and for Redis.
func (w *world) pass(d time.Duration) {
	time.Sleep(d)
	w.redis.FastForward(d)
}

// answered is one finished read.
type answered struct {
	rows    string
	outcome string
	err     error
	took    time.Duration
	value   *response
}

func (w *world) read(ctx context.Context, c *Cache, request Request) answered {
	started := time.Now()
	r := &read[response]{Cache: c, setting: w.setting, request: request, query: w.query}
	value, outcome, err := r.answer(ctx)
	result := answered{outcome: outcome, err: err, took: time.Since(started), value: value}
	if value != nil {
		result.rows, _ = value.Entries[0]["versions"].(string)
	}
	return result
}

// start runs a read in the background; the result comes from the function returned.
func (w *world) start(ctx context.Context, c *Cache, request Request) func() answered {
	done := make(chan answered, 1)
	go func() { done <- w.read(ctx, c, request) }()
	return func() answered { return <-done }
}

// warm makes the next read look for a kept result, and keeps one if asked to.
func (w *world) warm(c *Cache, keep bool) {
	w.t.Helper()
	require.Equal(w.t, outcomeFirstRead, w.read(w.t.Context(), c, w.request()).outcome)
	if keep {
		require.Equal(w.t, outcomeMiss, w.read(w.t.Context(), c, w.request()).outcome)
	}
	w.counts()
}

func TestReadOnlyQueriesWithoutTheCache(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		off := w.instance()
		w.setting.Enabled = false
		for _, c := range []*Cache{nil, off} {
			for range 3 {
				value, err := Read(t.Context(), c, w.request(), w.query)
				require.NoError(t, err)
				assert.Equal(t, "[1 2 7]", value.Entries[0]["versions"])
			}
			queries, probes := w.counts()
			assert.Equal(t, 3, queries)
			assert.Zero(t, probes)
		}
		assert.Empty(t, w.redis.Keys())

		w.setting.Enabled = true
		_, err := Read(t.Context(), off, w.request(), w.query)
		require.NoError(t, err)
		assert.NotEmpty(t, w.redis.Keys(), "the settings are read on every use")
	})
}

func TestReadRecordsItsOutcome(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	defer otel.SetTracerProvider(old)
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		for range 3 {
			_, err := Read(t.Context(), c, w.request(), w.query)
			require.NoError(t, err)
		}
	})
	var outcomes []string
	for _, span := range recorder.Ended() {
		for _, attr := range span.Attributes() {
			if attr.Key == attribute.Key(spanAttrOutcome) {
				outcomes = append(outcomes, attr.Value.AsString())
			}
		}
	}
	assert.Equal(t, []string{outcomeFirstRead, outcomeMiss, outcomeHit}, outcomes)
}

func TestUnchangedDataIsQueriedOnce(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		first := w.read(t.Context(), c, w.request())
		assert.Equal(t, outcomeFirstRead, first.outcome)
		_, probes := w.counts()
		assert.Zero(t, probes, "a query of unknown cost is not worth a probe")

		assert.Equal(t, outcomeMiss, w.read(t.Context(), c, w.request()).outcome)
		w.counts()
		for range 5 {
			synctest.Wait() // A read answers before its probe lock is released.
			hit := w.read(t.Context(), c, w.request())
			assert.Equal(t, outcomeHit, hit.outcome)
			assert.Equal(t, first.value, hit.value, "numbers, nulls and empty fields come back as they were")
			assert.Equal(t, w.probeTime, hit.took)
			hit.value.Entries[0]["versions"] = "changed by the caller"
		}
		queries, probes := w.counts()
		assert.Zero(t, queries)
		assert.Equal(t, 10, probes)
	})
}

func TestChangedDataIsQueriedAgain(t *testing.T) {
	for name, versions := range map[string][]int64{
		"a row was added":                          {1, 2, 7, 1},
		"a row without a key value was added":      {1, 2, 7, 0},
		"a row was removed":                        {1, 7},
		"a row below the highest one was updated":  {1, 3, 7},
		"the last row was removed and one updated": {1, 9},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				c := w.instance()
				w.warm(c, true)
				w.change(func() { w.versions = versions })
				again := w.read(t.Context(), c, w.request())
				assert.Equal(t, outcomeMiss, again.outcome)
				assert.Equal(t, fmt.Sprint(versions), again.rows)
				hit := w.read(t.Context(), c, w.request())
				assert.Equal(t, outcomeHit, hit.outcome)
				assert.Equal(t, fmt.Sprint(versions), hit.rows)
			})
		})
	}
}

// The fingerprint is taken before the query, so a result is never kept with a
// newer fingerprint than its data has.
func TestDataChangedDuringTheQueryIsQueriedAgain(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, false)
		reading := w.start(t.Context(), c, w.request())
		time.Sleep(w.queryTime / 2)
		w.change(func() { w.versions = []int64{1, 2, 8} })
		assert.Equal(t, "[1 2 7]", reading().rows)
		again := w.read(t.Context(), c, w.request())
		assert.Equal(t, outcomeMiss, again.outcome)
		assert.Equal(t, "[1 2 8]", again.rows)
	})
}

func TestOtherReadsAreNotAnsweredWithAKeptResult(t *testing.T) {
	for name, change := range map[string]func(*Request){
		"identity": func(r *Request) { r.Identity = "account-2" },
		"route":    func(r *Request) { r.API = "data/customers" },
		"body":     func(r *Request) { r.Body = map[string]any{"limit": 11} },
		"key":      func(r *Request) { r.Sources = []Source{{ResourceID: "orders", Field: "seq", Type: "integer"}} },
		"unhashable identity": func(r *Request) {
			r.Identity = func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				c := w.instance()
				w.warm(c, true)
				other := w.request()
				change(&other)
				assert.Equal(t, outcomeFirstRead, w.read(t.Context(), c, other).outcome)
			})
		})
	}
}

func TestReadsWithoutAUsableKeyNeverReachRedis(t *testing.T) {
	usable := Source{ResourceID: "orders", Field: "version", Type: "integer"}
	for name, sources := range map[string][]Source{
		"no table":            nil,
		"no key":              {{ResourceID: "orders"}},
		"no resource":         {{Field: "version", Type: "integer"}},
		"unsupported type":    {{ResourceID: "orders", Field: "version", Type: "string"}},
		"date":                {{ResourceID: "orders", Field: "day", Type: "date"}},
		"decimal":             {{ResourceID: "orders", Field: "version", Type: "decimal"}},
		"one table without a": {usable, {ResourceID: "customers"}},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				c, request := w.instance(), w.request()
				request.Sources = sources
				for range 3 {
					assert.Equal(t, outcomeNoKey, w.read(t.Context(), c, request).outcome)
				}
				queries, probes := w.counts()
				assert.Equal(t, 3, queries)
				assert.Zero(t, probes)
				assert.Empty(t, w.redis.Keys())
			})
		})
	}
}

func TestReadsWithUntrackedDependenciesAreNotKept(t *testing.T) {
	filter := func(operation string, value any) any {
		return &interfaces.ResourceDataQueryParams{FilterCondition: map[string]any{
			"field": "day", "operation": operation, "value": value,
		}}
	}
	for name, test := range map[string]struct {
		body any
		kept bool
	}{
		"relation membership":   {filter("relation_in", map[string]any{"stages": []any{"other resource"}}), false},
		"before":                {filter("before", 3), false},
		"current":               {filter("current", "month"), false},
		"date math":             {filter("range", []any{"now-1d", "now"}), false},
		"a named day":           {filter(">=", "Today"), false},
		"a named day in SQL":    {interfaces.RawQueryRequest{Query: "SELECT 1 FROM t WHERE day > ' yesterday'"}, false},
		"a body JSON refuses":   {filter("==", math.NaN()), false},
		"a fixed day":           {filter(">=", "2026-12-22"), true},
		"a word that has one":   {filter("==", "unknown"), true},
		"an ordinary statement": {interfaces.RawQueryRequest{Query: "SELECT f_before FROM t WHERE f = 'current'"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				c, request := w.instance(), w.request()
				request.Body = test.body
				outcomes := []string{w.read(t.Context(), c, request).outcome, w.read(t.Context(), c, request).outcome}
				if test.kept {
					assert.Equal(t, []string{outcomeFirstRead, outcomeMiss}, outcomes)
					return
				}
				assert.Equal(t, []string{outcomeVolatile, outcomeVolatile}, outcomes)
				assert.Empty(t, w.redis.Keys())
			})
		})
	}
}

func TestTheOrderOfTablesDoesNotMatter(t *testing.T) {
	a := Source{ResourceID: "a", Field: "version", Type: "integer"}
	b := Source{ResourceID: "b", Field: "updated", Type: "datetime"}
	one, ok := usableSources([]Source{b, a, b})
	require.True(t, ok)
	assert.Equal(t, []Source{a, b}, one)
}

func TestLargeResultsAreNotKept(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.setting.MaxEntryBytes = 10
		w.warm(c, true)
		assert.Equal(t, outcomeTooLarge, w.read(t.Context(), c, w.request()).outcome)
		queries, probes := w.counts()
		assert.Equal(t, 1, queries)
		assert.Zero(t, probes)
		for _, key := range w.redis.Keys() {
			assert.NotContains(t, key, ":e:")
		}

		w.pass(w.setting.IdleTTL + time.Second)
		w.setting.MaxEntryBytes = 1 << 20
		w.warm(c, true)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome, "it is looked at again later")
	})
}

// Entries leave Redis when nobody reads them, not when they reach an age.
func TestOnlyIdleEntriesExpire(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, true)
		for range 5 {
			w.pass(w.setting.IdleTTL * 3 / 4)
			assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
		}
		w.pass(w.setting.IdleTTL + time.Second)
		assert.Empty(t, w.redis.Keys())
	})
}

func TestRedisHoldsNeitherAccountNorQueryInItsKeys(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		w.warm(w.instance(), true)
		keys := w.redis.Keys()
		require.NotEmpty(t, keys)
		for _, key := range keys {
			assert.True(t, strings.HasPrefix(key, "bkn:rc:v1:"))
			assert.NotContains(t, key, "account-1")
			assert.NotContains(t, key, "orders")
		}
	})
}

func TestAnUnreadableEntryIsQueriedAgain(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, true)
		for _, key := range w.redis.Keys() {
			if strings.Contains(key, ":e:") {
				kept, err := w.redis.Get(key)
				require.NoError(t, err)
				require.NoError(t, w.redis.Set(key, kept[:64]+"garbage"))
			}
		}
		broken := w.read(t.Context(), c, w.request())
		require.NoError(t, broken.err)
		assert.Equal(t, "[1 2 7]", broken.rows)
		assert.Equal(t, outcomeMiss, w.read(t.Context(), c, w.request()).outcome)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
	})
}

func TestConcurrentReadsShareOneQuery(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		instances := []*Cache{w.instance(), w.instance()}
		w.warm(instances[0], false)
		var reads []func() answered
		for i := range 20 {
			reads = append(reads, w.start(t.Context(), instances[i%2], w.request()))
		}
		outcomes := map[string]int{}
		for _, read := range reads {
			result := read()
			require.NoError(t, result.err)
			assert.Equal(t, "[1 2 7]", result.rows)
			outcomes[result.outcome]++
			result.value.Entries[0]["versions"] = "changed by the caller"
		}
		assert.Equal(t, map[string]int{outcomeMiss: 1, outcomeMerged: 19}, outcomes)
		mostProbing := w.mostProbing
		queries, _ := w.counts()
		assert.Equal(t, 1, queries)
		assert.LessOrEqual(t, mostProbing, 2, "one probe at a time, of two requests")

		assert.Equal(t, outcomeHit, w.read(t.Context(), instances[1], w.request()).outcome,
			"another instance finds the result")
	})
}

func TestACanceledReadLeavesItsQueryToTheOthers(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, other := w.instance(), w.instance()
		w.warm(c, false)
		ctx, cancel := context.WithCancel(t.Context())
		canceled := w.start(ctx, c, w.request())
		time.Sleep(w.queryTime / 2)
		here, there := w.start(t.Context(), c, w.request()), w.start(t.Context(), other, w.request())
		time.Sleep(w.queryTime / 4)
		cancel()
		assert.ErrorIs(t, canceled().err, context.Canceled)
		for _, waiting := range []func() answered{here, there} {
			result := waiting()
			require.NoError(t, result.err)
			assert.Equal(t, outcomeMerged, result.outcome)
			assert.Equal(t, "[1 2 7]", result.rows)
		}
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
	})
}

func TestAReadStopsWaitingAtItsDeadline(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, other := w.instance(), w.instance()
		w.warm(c, false)
		leading := w.start(t.Context(), c, w.request())
		time.Sleep(w.queryTime / 2)
		for _, instance := range []*Cache{c, other} {
			short := w.request()
			short.Deadline = time.Now().Add(100 * time.Millisecond)
			ctx, cancel := context.WithDeadline(t.Context(), short.Deadline)
			result := w.read(ctx, instance, short)
			cancel()
			assert.ErrorIs(t, result.err, context.DeadlineExceeded)
			assert.Equal(t, 100*time.Millisecond, result.took)
		}
		assert.Equal(t, "[1 2 7]", leading().rows)
	})
}

func TestAFailureIsNotShared(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, other := w.instance(), w.instance()
		w.warm(c, false)
		w.change(func() { w.queryErr = errors.New("the source is down") })
		leading := w.start(t.Context(), c, w.request())
		time.Sleep(w.queryTime / 2)
		w.change(func() { w.queryErr = nil })
		here, there := w.start(t.Context(), c, w.request()), w.start(t.Context(), other, w.request())
		assert.EqualError(t, leading().err, "the source is down")
		for _, waiting := range []func() answered{here, there} {
			result := waiting()
			require.NoError(t, result.err)
			assert.Equal(t, "[1 2 7]", result.rows)
		}
	})
}

func TestACrashedInstanceHoldsTheOthersUpOnlyUntilItsLockExpires(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, crashed := w.instance(), w.instance()
		w.warm(c, false)
		ctx, cancel := context.WithCancel(t.Context())
		leading := w.start(ctx, crashed, w.request())
		time.Sleep(w.queryTime / 2)
		require.NoError(t, crashed.rdb.Close())

		waiting := w.start(t.Context(), c, w.request())
		time.Sleep(5 * time.Second)
		w.counts()
		w.redis.FastForward(queryLock)
		result := waiting()
		require.NoError(t, result.err)
		assert.Equal(t, "[1 2 7]", result.rows)
		queries, _ := w.counts()
		assert.Equal(t, 1, queries)
		cancel()
		leading()
	})
}

// A query may take longer than its lock lives.
func TestALongQueryKeepsItsLock(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, other := w.instance(), w.instance()
		w.warm(c, false)
		w.change(func() { w.queryTime = 4 * queryLock })
		leading := w.start(t.Context(), c, w.request())
		time.Sleep(time.Second)
		waiting := w.start(t.Context(), other, w.request())
		for range 39 {
			w.pass(time.Second)
		}
		assert.Equal(t, outcomeMiss, leading().outcome)
		assert.Equal(t, outcomeMerged, waiting().outcome)
	})
}

func TestWithoutRedisReadsOnlyQuery(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, true)
		w.redis.SetError("LOADING")
		result := w.read(t.Context(), c, w.request())
		require.NoError(t, result.err)
		assert.Equal(t, outcomeNoStore, result.outcome)
		_, probes := w.counts()
		assert.Zero(t, probes)
		w.redis.SetError("")
		w.pass(redisRetry)

		w.change(func() { w.versions = []int64{5} })
		losing := w.start(t.Context(), c, w.request())
		time.Sleep(w.probeTime / 2)
		w.redis.SetError("LOADING")
		result = losing()
		require.NoError(t, result.err)
		assert.Equal(t, "[5]", result.rows, "a Redis lost on the way costs no result")
		w.redis.SetError("")
	})
}

// Waiting for a Redis that hangs would make every small read slow.
func TestAFailedRedisIsLeftAloneForAWhile(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, other := w.instance(), w.instance()
		w.warm(c, true)
		w.redis.SetError("LOADING")
		assert.Equal(t, outcomeNoStore, w.read(t.Context(), c, w.request()).outcome)
		w.redis.SetError("")
		assert.Equal(t, outcomeNoStore, w.read(t.Context(), c, w.request()).outcome, "Redis was tried again at once")
		assert.Equal(t, outcomeHit, w.read(t.Context(), other, w.request()).outcome)
		w.pass(redisRetry)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
	})
}

func TestACanceledReadDoesNotCountAgainstRedis(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, true)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		require.Error(t, w.read(canceled, c, w.request()).err)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
	})
}
