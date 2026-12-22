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
	"math"
	"regexp"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"golang.org/x/sync/errgroup"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

const probeAlias = "__value"

var (
	errNoFingerprint = errors.New("no fingerprint")
	// exactNumber leaves out NaN, which hides every change, and exponents, which
	// only a rounded number is written with.
	exactNumber = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
)

// aggregateOf is the aggregate of an incremental key that changes whenever a row
// is added or updated; empty for a type that has none.
func aggregateOf(keyType string) string {
	switch keyType {
	case data_type.DATATYPE_INTEGER:
		return "sum"
	case data_type.DATATYPE_DATETIME, data_type.DATATYPE_TIMESTAMP:
		return "max"
	}
	return ""
}

// fingerprint returns the state of every table, or the outcome that says why it
// is not worth taking or could not be taken. Each table may take up to budget.
func (c *Cache) fingerprint(ctx context.Context, probe Probe, identity string, sources []Source, from string,
	budget time.Duration) (string, string) {
	targets := make([]string, len(sources))
	for i, source := range sources {
		targets[i] = digest(identity, source, from)
	}
	rounds, costs, err := c.arrive(ctx, targets)
	if err != nil {
		return "", outcomeNoStore
	}
	for _, cost := range costs {
		if cost >= budget {
			return "", outcomeCheap
		}
	}
	values := make([]string, len(sources))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, source := range sources {
		group.Go(func() (err error) {
			values[i], err = c.round(groupCtx, targets[i], rounds[i], budget, func(ctx context.Context) (string, error) {
				return measure(ctx, probe, source, from)
			})
			return err
		})
	}
	switch err := group.Wait(); {
	case errors.Is(err, errNoFingerprint):
		return "", outcomeProbeFailed
	case err != nil:
		return "", outcomeNoStore
	}
	return digest(targets, values), ""
}

// round returns the state of one table as a probe started after this read
// arrived found it. Reads of all instances share the probes: one runs at a time,
// and those arriving meanwhile share the next. One that is running already may
// have missed a change made just before the read, so it does not count.
func (c *Cache) round(ctx context.Context, target string, arrived int64, budget time.Duration,
	measure func(context.Context) (string, error)) (string, error) {
	token := rand.Text()
	for deadline := time.Now().Add(budget); time.Now().Before(deadline); {
		value, done, ours, err := c.joinRound(ctx, target, arrived, budget, token)
		switch {
		case err != nil:
			return "", err
		case ours:
			return c.lead(ctx, target, token, budget, measure)
		case done && value == "":
			return "", errNoFingerprint
		case done:
			return value, nil
		}
		if !pause(ctx) {
			break
		}
	}
	return "", errNoFingerprint
}

// lead runs the probe others may be waiting for. It goes on when this read is
// canceled. A failure counts as the whole budget, so that the table is not
// probed again on every read.
func (c *Cache) lead(ctx context.Context, target, token string, budget time.Duration,
	measure func(context.Context) (string, error)) (string, error) {
	found := make(chan string, 1)
	go func() {
		probing, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		started := time.Now()
		value, err := measure(probing)
		spent := time.Since(started)
		if err != nil {
			logger.Infof("Result cache: no fingerprint within %s: %s", budget, common.SafeErrorSummary(err))
			value, spent = "", budget
		}
		found <- value
		c.finishRound(ctx, target, token, value, spent)
	}()
	select {
	case value := <-found:
		if value != "" {
			return value, nil
		}
	case <-ctx.Done():
	}
	return "", errNoFingerprint
}

// measure reads the row count and the key's aggregate from where the query reads
// its rows.
func measure(ctx context.Context, probe Probe, source Source, from string) (string, error) {
	fromSource := from == interfaces.VEGA_QUERY_SOURCE_SOURCE
	ask := func(ctx context.Context, field, aggregate string) (*interfaces.DatasetQueryResponse, error) {
		response, err := probe(ctx, source.ResourceID, &interfaces.ResourceDataQueryParams{
			Aggregation:  map[string]any{"property": field, "aggr": aggregate, "alias": probeAlias},
			OutputFields: []string{probeAlias},
			Paging: interfaces.ResourceDataPagingRequest{
				Mode: interfaces.ResourceDataPagingModeSingle, Limit: 1,
			},
			// A source counts the rows of the aggregate here, an index the documents.
			NeedTotal:        !fromSource,
			IgnoreLocalIndex: &fromSource,
		})
		if err != nil {
			return nil, err
		}
		if response == nil || response.QuerySource != from {
			return nil, errors.New("the probe did not read where the query reads")
		}
		return response, nil
	}

	var rows string
	var keys *interfaces.DatasetQueryResponse
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() (err error) {
		keys, err = ask(groupCtx, source.Field, aggregateOf(source.Type))
		return err
	})
	if fromSource {
		group.Go(func() error {
			response, err := ask(groupCtx, "*", "count")
			if err != nil {
				return err
			}
			rows, err = exactText(aggregateValue(response), true)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return "", err
	}
	if !fromSource && keys.TotalCount != nil {
		rows = fmt.Sprint(*keys.TotalCount)
	}
	if rows == "" {
		return "", errors.New("the row count is missing")
	}
	key, err := exactText(aggregateValue(keys), aggregateOf(source.Type) == "sum")
	if err != nil {
		return "", err
	}
	if key == "" && rows != "0" {
		return "", errors.New("the incremental key has no value")
	}
	return rows + "|" + key, nil
}

func aggregateValue(response *interfaces.DatasetQueryResponse) any {
	if len(response.Entries) == 0 {
		return nil
	}
	return response.Entries[0][probeAlias]
}

// exactText returns an aggregate as text, empty for null. It refuses a number so
// large that a float may no longer show a change of one.
func exactText(value any, numeric bool) (string, error) {
	switch value := value.(type) {
	case nil:
		return "", nil
	case string:
		if numeric && !exactNumber.MatchString(value) {
			return "", errors.New("the aggregate is not an exact number")
		}
		return value, nil
	case json.Number:
		number, err := value.Float64()
		if err != nil || math.Abs(number) >= 1<<53 {
			return "", errors.New("the aggregate is too large to be exact")
		}
		return value.String(), nil
	}
	return "", fmt.Errorf("unexpected aggregate type %T", value)
}
