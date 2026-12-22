// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resultcache

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

func TestProbesReadWhereTheQueryReads(t *testing.T) {
	for name, test := range map[string]struct {
		origin, keyType string
		want            []string
	}{
		"source, integer": {interfaces.VEGA_QUERY_SOURCE_SOURCE, "integer", []string{
			`{"paging":{"mode":"single","limit":1},"output_fields":["__value"],"ignore_local_index":true,` +
				`"aggregation":{"aggr":"count","alias":"__value","property":"*"}}`,
			`{"paging":{"mode":"single","limit":1},"output_fields":["__value"],"ignore_local_index":true,` +
				`"aggregation":{"aggr":"sum","alias":"__value","property":"version"}}`,
		}},
		"source, datetime": {interfaces.VEGA_QUERY_SOURCE_SOURCE, "datetime", []string{
			`{"paging":{"mode":"single","limit":1},"output_fields":["__value"],"ignore_local_index":true,` +
				`"aggregation":{"aggr":"count","alias":"__value","property":"*"}}`,
			`{"paging":{"mode":"single","limit":1},"output_fields":["__value"],"ignore_local_index":true,` +
				`"aggregation":{"aggr":"max","alias":"__value","property":"version"}}`,
		}},
		"local index, timestamp": {interfaces.VEGA_QUERY_SOURCE_LOCAL_INDEX, "timestamp", []string{
			`{"paging":{"mode":"single","limit":1},"need_total":true,"output_fields":["__value"],` +
				`"ignore_local_index":false,"aggregation":{"aggr":"max","alias":"__value","property":"version"}}`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				w.origin = test.origin
				c, request := w.instance(), w.request()
				request.Sources[0].Type = test.keyType
				w.read(t.Context(), c, request)
				require.Equal(t, outcomeMiss, w.read(t.Context(), c, request).outcome)
				var sent []string
				for _, params := range w.probes {
					body, err := json.Marshal(params)
					require.NoError(t, err)
					sent = append(sent, string(body))
				}
				assert.ElementsMatch(t, test.want, sent)
				assert.Equal(t, outcomeHit, w.read(t.Context(), c, request).outcome)
			})
		})
	}
}

func TestAnUnclearProbeLeavesTheReadToTheQuery(t *testing.T) {
	aggregate := func(count, sum any) func(string) any {
		return func(name string) any {
			if name == "count" {
				return count
			}
			return sum
		}
	}
	for name, spoil := range map[string]func(*world){
		"refused":           func(w *world) { w.probeErr = errors.New("403") },
		"not a number":      func(w *world) { w.answer = aggregate(json.Number("3"), "NaN") },
		"a rounded text":    func(w *world) { w.answer = aggregate(json.Number("3"), "1.2e+20") },
		"a rounded number":  func(w *world) { w.answer = aggregate(json.Number("3"), json.Number("9007199254740992")) },
		"an unknown type":   func(w *world) { w.answer = aggregate(json.Number("3"), true) },
		"no key value":      func(w *world) { w.answer = aggregate(json.Number("3"), nil) },
		"no row count":      func(w *world) { w.answer = aggregate(nil, json.Number("10")) },
		"read elsewhere":    func(w *world) { w.origin = interfaces.VEGA_QUERY_SOURCE_LOCAL_INDEX },
		"longer than worth": func(w *world) { w.probeTime = time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, w *world) {
				c := w.instance()
				w.warm(c, true)
				w.change(func() { spoil(w) })
				result := w.read(t.Context(), c, w.request())
				require.NoError(t, result.err)
				assert.Equal(t, outcomeProbeFailed, result.outcome)
				assert.Equal(t, "[1 2 7]", result.rows)
				assert.LessOrEqual(t, result.took, w.queryTime+w.queryTime/4)
				w.counts()

				if name == "read elsewhere" {
					return // the next read knows where to probe
				}
				assert.Equal(t, outcomeCheap, w.read(t.Context(), c, w.request()).outcome)
				_, probes := w.counts()
				assert.Zero(t, probes, "a table that failed is left alone for a while")
				w.pass(costMemory + time.Second)
				assert.Equal(t, outcomeProbeFailed, w.read(t.Context(), c, w.request()).outcome)
			})
		})
	}
}

func TestAnEmptyTableHasAFingerprint(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.versions = nil
		w.answer = func(aggregate string) any {
			if aggregate == "count" {
				return json.Number("0")
			}
			return nil
		}
		w.warm(c, true)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
	})
}

func TestLargeSumsComeAsExactText(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c, sum := w.instance(), "123456789012345678901234567890"
		w.answer = func(aggregate string) any {
			if aggregate == "count" {
				return json.Number("3")
			}
			return sum
		}
		w.warm(c, true)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)
		sum = "123456789012345678901234567891"
		assert.Equal(t, outcomeMiss, w.read(t.Context(), c, w.request()).outcome)
	})
}

func TestQueriesNotMuchDearerThanTheirProbeAreNotCached(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.probeTime = 200 * time.Millisecond
		w.warm(c, true)
		assert.Equal(t, outcomeHit, w.read(t.Context(), c, w.request()).outcome)

		small := w.request()
		small.Body = "a cheaper query of the same table"
		w.change(func() { w.queryTime = 700 * time.Millisecond })
		w.read(t.Context(), c, small)
		w.counts()
		result := w.read(t.Context(), c, small)
		assert.Equal(t, outcomeCheap, result.outcome)
		assert.Equal(t, w.queryTime, result.took)
		_, probes := w.counts()
		assert.Zero(t, probes)
	})
}

// A probe that was running when a read arrived may have missed a change made
// just before, so the read waits for the next one.
func TestAReadNeverUsesAProbeOlderThanItself(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		instances := []*Cache{w.instance(), w.instance()}
		w.warm(instances[0], true)
		early := w.start(t.Context(), instances[0], w.request())
		time.Sleep(w.probeTime / 2)
		w.change(func() { w.versions = []int64{1, 2, 8} })
		late := []func() answered{
			w.start(t.Context(), instances[0], w.request()), w.start(t.Context(), instances[1], w.request()),
			w.start(t.Context(), instances[1], w.request()),
		}
		assert.Equal(t, "[1 2 7]", early().rows)
		for _, read := range late {
			assert.Equal(t, "[1 2 8]", read().rows)
		}
		mostProbing := w.mostProbing
		_, probes := w.counts()
		assert.Equal(t, 4, probes, "the late reads share the second probe")
		assert.Equal(t, 2, mostProbing)
	})
}

func TestAProbeThatLostItsLockPublishesNothing(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		ctx := t.Context()
		_, _, ours, err := c.joinRound(ctx, "table", 0, time.Second, "slow")
		require.NoError(t, err)
		require.True(t, ours)
		w.redis.FastForward(time.Second + probeLockMargin + time.Millisecond)
		_, _, ours, err = c.joinRound(ctx, "table", 1, time.Second, "next")
		require.NoError(t, err)
		require.True(t, ours)
		c.finishRound(ctx, "table", "slow", "old", time.Millisecond)
		_, done, _, err := c.joinRound(ctx, "table", 1, time.Second, "reader")
		require.NoError(t, err)
		assert.False(t, done)
		c.finishRound(ctx, "table", "next", "new", time.Millisecond)
		value, done, _, err := c.joinRound(ctx, "table", 1, time.Second, "reader")
		require.NoError(t, err)
		assert.True(t, done)
		assert.Equal(t, "new", value)
	})
}

// A probe given too little time says nothing to a read that would give it more.
func TestAFailureOnlyCountsForReadsWithNoMoreTime(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		ctx := t.Context()
		_, _, _, err := c.joinRound(ctx, "table", 0, time.Second, "short")
		require.NoError(t, err)
		c.finishRound(ctx, "table", "short", "", time.Second)
		_, done, _, err := c.joinRound(ctx, "table", 0, time.Second, "as short")
		require.NoError(t, err)
		assert.True(t, done)
		_, done, ours, err := c.joinRound(ctx, "table", 0, 2*time.Second, "longer")
		require.NoError(t, err)
		assert.False(t, done)
		assert.True(t, ours)
	})
}

func TestACanceledReadLeavesItsProbeToTheOthers(t *testing.T) {
	run(t, func(t *testing.T, w *world) {
		c := w.instance()
		w.warm(c, true)
		first := w.start(t.Context(), c, w.request())
		time.Sleep(w.probeTime / 2)
		ctx, cancel := context.WithCancel(t.Context())
		canceled := w.start(ctx, c, w.request())
		waiting := w.start(t.Context(), c, w.request())
		time.Sleep(w.probeTime)
		cancel()
		assert.Equal(t, outcomeHit, first().outcome)
		canceled()
		assert.Equal(t, outcomeHit, waiting().outcome)
	})
}
