// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	osclient "github.com/opensearch-project/opensearch-go/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

const completeSearchMetadata = `"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0}`

func TestOpenSearchQueryResolvesRenamedPublicFields(t *testing.T) {
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			var body map[string]any
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			assert.Equal(t, []any{"weather.city", "_score"}, body["_source"])
			assert.Equal(t, true, body["track_scores"])
			assert.Equal(t, []any{map[string]any{"weather.city": map[string]any{"order": "asc"}}}, body["sort"])
			response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_id":"doc","_score":0.5,"_source":{"weather":{"city":"Paris"},"_score":4}}]}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{
			{Name: "city_name", OriginalName: "weather.city", Type: interfaces.DataType_String},
			{Name: "field_score", OriginalName: "_score", Type: interfaces.DataType_Integer},
		},
	}
	params := &interfaces.ResourceDataQueryParams{
		OutputFields: []string{"city_name", "field_score", interfaces.FieldScore},
		Sort:         []*interfaces.SortField{{Field: "city_name", Direction: "asc"}},
	}
	result, err := connector.ExecuteQuery(context.Background(), "weather", resource, params)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	entry := result.Entries[0]
	assert.Equal(t, "Paris", entry["city_name"])
	assert.Equal(t, json.Number("4"), entry["field_score"])
	assert.Equal(t, 0.5, entry["_score"])
	assert.NotContains(t, entry, "weather")
}

func TestOpenSearchQueryRejectsUnpublishedOriginalName(t *testing.T) {
	requests := 0
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Body:       io.NopCloser(strings.NewReader(`{"error":"unexpected request"}`)),
			}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	res := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{
			{Name: "field_score_3", OriginalName: "field_score", Type: interfaces.DataType_String, OriginalType: "keyword"},
		},
	}
	for _, tc := range []struct {
		name   string
		params *interfaces.ResourceDataQueryParams
	}{
		{"sort", &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{{Field: "field_score", Direction: "asc"}}}},
		{"aggregation", &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "field_score", Aggr: "count"}}},
		{"exact distinct", &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "field_score", Aggr: "count_distinct", AllowApproximate: new(false)}}},
		{"group", &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "field_score"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := connector.ExecuteQuery(t.Context(), "events", res, tc.params)
			var invalidField *interfaces.ConditionBuildError
			assert.ErrorAs(t, err, &invalidField)
			assert.ErrorContains(t, err, `"field_score"`)
			assert.Nil(t, result)
		})
	}
	assert.Zero(t, requests)
}

func TestOpenSearchQueryUsesScannedAliasKeywordLimit(t *testing.T) {
	requests := 0
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			requests++
			if request.Body == nil {
				return nil, fmt.Errorf("unexpected %s request to %s", request.Method, request.URL.Path)
			}
			var body map[string]any
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			assert.Equal(t, map[string]any{"term": map[string]any{"title_alias": "abc"}}, body["query"])
			response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	title := &interfaces.Property{
		Name: "title", OriginalName: "title", OriginalType: "text", Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword}},
	}
	alias := &interfaces.Property{
		Name: "label", OriginalName: "title_alias", OriginalType: "alias", Type: interfaces.DataType_String,
		Attributes: map[string]any{"path": "title.keyword"},
	}
	textAlias := &interfaces.Property{
		Name: "text_label", OriginalName: "title_text_alias", OriginalType: "alias", Type: interfaces.DataType_Text,
		Attributes: map[string]any{"path": "title"},
	}
	id := &interfaces.Property{Name: "id", OriginalName: "id", OriginalType: "keyword", Type: interfaces.DataType_String}
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{title, alias, textAlias, id},
		SourceMetadata: map[string]any{"mapping": map[string]any{
			"title": map[string]any{"type": "text", "sub_fields": []map[string]any{
				{"name": "keyword", "type": "keyword", "attributes": map[string]any{"ignore_above": json.Number("3")}},
			}},
			"title_alias":      map[string]any{"type": "alias", "attributes": map[string]any{"path": "title.keyword"}},
			"title_text_alias": map[string]any{"type": "alias", "attributes": map[string]any{"path": "title"}},
		}},
	}
	newCondition := func(t *testing.T, field *interfaces.Property, value string) interfaces.FilterCondition {
		t.Helper()
		condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
			Field: field.Name, Operation: filter_condition.OperationEqual, ValueFrom: interfaces.ValueFrom_Const, Value: value,
		}, map[string]*interfaces.Property{field.Name: field})
		require.NoError(t, err)
		return condition
	}
	longValue := newCondition(t, alias, "abcd")
	for _, tc := range []struct {
		name        string
		aggregation *interfaces.Aggregation
	}{
		{name: "documents"},
		{name: "aggregate", aggregation: &interfaces.Aggregation{Aggr: "count", Property: alias.Name}},
		{name: "exact distinct", aggregation: &interfaces.Aggregation{Aggr: "count_distinct", Property: id.Name, AllowApproximate: new(false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := connector.ExecuteQuery(t.Context(), "index", resource, &interfaces.ResourceDataQueryParams{ActualFilterCond: longValue, Aggregation: tc.aggregation})
			var limit *interfaces.KeywordLimitError
			require.ErrorAs(t, err, &limit)
			assert.Equal(t, alias.Name, limit.Field)
			assert.Equal(t, 3, limit.Limit)
			assert.Nil(t, result)
		})
	}
	t.Run("alias to text uses its selected keyword subfield", func(t *testing.T) {
		_, err := connector.ExecuteQuery(t.Context(), "index", resource, &interfaces.ResourceDataQueryParams{
			ActualFilterCond: newCondition(t, textAlias, "abcd"),
		})
		var limit *interfaces.KeywordLimitError
		require.ErrorAs(t, err, &limit)
		assert.Equal(t, textAlias.Name, limit.Field)
		assert.Equal(t, 3, limit.Limit)
	})
	t.Run("cursor", func(t *testing.T) {
		session, err := connector.OpenIndexRead(t.Context(), "index", resource, &interfaces.ResourceDataQueryParams{
			ActualFilterCond: longValue, Sort: []*interfaces.SortField{{Field: alias.Name, Direction: "asc"}},
		}, time.Minute)
		var limit *interfaces.KeywordLimitError
		require.ErrorAs(t, err, &limit)
		assert.Nil(t, session)
	})
	t.Run("stored filter", func(t *testing.T) {
		_, err := connector.ExecuteQuery(t.Context(), "index", resource, &interfaces.ResourceDataQueryParams{
			FixedActualFilterCond: &filter_condition.AndCond{SubConds: []interfaces.FilterCondition{longValue}},
		})
		var stored *interfaces.StoredConditionBuildError
		var limit *interfaces.KeywordLimitError
		require.ErrorAs(t, err, &stored)
		require.ErrorAs(t, err, &limit)
	})
	assert.Zero(t, requests)

	title.Features[0].Config = map[string]any{"ignore_above": 1}
	title.Features[0].IsNative = true
	_, err = connector.ExecuteQuery(t.Context(), "index", resource, &interfaces.ResourceDataQueryParams{ActualFilterCond: newCondition(t, alias, "abc")})
	require.NoError(t, err)
	assert.Equal(t, 1, requests)
}

func TestOpenSearchFilteredQueryRejectsCorruptMapping(t *testing.T) {
	requests := 0
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			requests++
			return nil, fmt.Errorf("unexpected %s request to %s", request.Method, request.URL.Path)
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	status := &interfaces.Property{Name: "status", OriginalName: "physical_status", OriginalType: "keyword", Type: interfaces.DataType_String}
	condition, err := filter_condition.NewFilterCondition(t.Context(), &interfaces.FilterCondCfg{
		Field: status.Name, Operation: filter_condition.OperationEqual, ValueFrom: interfaces.ValueFrom_Const, Value: "open",
	}, map[string]*interfaces.Property{status.Name: status})
	require.NoError(t, err)
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{status},
		SourceMetadata: map[string]any{"mapping": "corrupt"},
	}

	for _, params := range []*interfaces.ResourceDataQueryParams{
		{ActualFilterCond: condition},
		{FixedActualFilterCond: condition},
	} {
		result, err := connector.ExecuteQuery(t.Context(), "events", resource, params)
		assert.ErrorContains(t, err, "invalid stored source index metadata")
		var stored *interfaces.StoredConditionBuildError
		assert.NotErrorAs(t, err, &stored)
		assert.Nil(t, result)
	}
	assert.Zero(t, requests)
}

func TestOpenSearchDocumentProjection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		zone   string
		schema []*interfaces.Property
		fields map[string]interfaces.IndexFieldMeta
		output []string
		hit    string
		query  map[string]any
		entry  map[string]any
	}{
		{
			name: "dates use the resource schema before public name projection",
			zone: "Asia/Shanghai",
			schema: []*interfaces.Property{
				{Name: "created", OriginalName: "created_at", Type: interfaces.DataType_Datetime},
				{Name: "seen", OriginalName: "seen_alias", OriginalType: "alias", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"path": "unpublished"}},
			},
			fields: map[string]interfaces.IndexFieldMeta{"unpublished": {Type: "date"}},
			output: []string{"created", "seen"},
			hit:    `{"_id":"doc","_source":{"created_at":"2026-08-13T09:30"},"fields":{"seen_alias":["2026-08-13T10:30:00Z"]}}`,
			query: map[string]any{
				"_source": []any{"created_at"},
				"fields":  []any{"seen_alias"},
			},
			entry: map[string]any{"_id": "doc", "created": "2026-08-13T17:30:00+08:00", "seen": "2026-08-13T18:30:00+08:00"},
		},
		{
			name: "date alias uses its multi-field format",
			zone: "Asia/Shanghai",
			schema: []*interfaces.Property{
				{Name: "text_value", OriginalName: "text_value", OriginalType: "keyword", Type: interfaces.DataType_String},
				{Name: "seen", OriginalName: "seen_alias", OriginalType: "alias", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"path": "text_value.as_date"}},
			},
			fields: map[string]interfaces.IndexFieldMeta{
				"text_value": {Type: "keyword", SubFields: []interfaces.IndexSubFieldMeta{{Name: "as_date", Type: "date", Attributes: map[string]any{"format": "yyyyMMdd"}}}},
			},
			output: []string{"seen"},
			hit:    `{"_id":"doc","fields":{"seen_alias":["20260813"]}}`,
			query:  map[string]any{"_source": false, "fields": []any{"seen_alias"}},
			entry:  map[string]any{"_id": "doc", "seen": "2026-08-13T08:00:00+08:00"},
		},
		{
			name: "date alias without target metadata keeps its value",
			zone: "Asia/Shanghai",
			schema: []*interfaces.Property{
				{Name: "seen", OriginalName: "seen_alias", OriginalType: "alias", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"path": "text_value.as_date"}},
			},
			output: []string{"seen"},
			hit:    `{"_id":"doc","fields":{"seen_alias":["20260813"]}}`,
			query:  map[string]any{"_source": false, "fields": []any{"seen_alias"}},
			entry:  map[string]any{"_id": "doc", "seen": "20260813"},
		},
		{
			name: "two public names read the same source key",
			schema: []*interfaces.Property{
				{Name: "city_name", OriginalName: "city", Type: interfaces.DataType_String},
				{Name: "city", OriginalName: "city_alias", OriginalType: "alias", Type: interfaces.DataType_String, Attributes: map[string]any{"path": "city"}},
			},
			output: []string{"city_name", "city"},
			hit:    `{"_id":"doc","_source":{"city":"Paris"}}`,
			entry:  map[string]any{"_id": "doc", "city_name": "Paris", "city": "Paris"},
		},
		{
			name: "literal wildcard source name cannot add an unrequested property",
			schema: []*interfaces.Property{
				{Name: "price_label", OriginalName: "price*", Type: interfaces.DataType_String},
				{Name: "price_usd", OriginalName: "price_usd", Type: interfaces.DataType_String},
			},
			output: []string{"price_label"},
			hit:    `{"_id":"doc","_source":{"price*":"tag","price_usd":"10"}}`,
			query:  map[string]any{"_source": []any{"price*"}},
			entry:  map[string]any{"_id": "doc", "price_label": "tag"},
		},
		{
			name: "selected nested paths keep their objects and array positions",
			schema: []*interfaces.Property{
				{Name: "address.city", OriginalName: "address.city", Type: interfaces.DataType_String},
			},
			output: []string{"address.city"},
			hit:    `{"_id":"doc","_source":{"address":[{"city":"Paris","postcode":"75000"},{"postcode":"10115"},null,{"city":"Berlin"}]}}`,
			entry:  map[string]any{"_id": "doc", "address": []any{map[string]any{"city": "Paris"}, map[string]any{}, nil, map[string]any{"city": "Berlin"}}},
		},
		{
			name: "renamed nested child remains in the requested parent document",
			schema: []*interfaces.Property{
				{Name: "address", OriginalName: "address", OriginalType: "nested", Type: interfaces.DataType_Json},
				{Name: "city_name", OriginalName: "address.city", Type: interfaces.DataType_String},
			},
			output: []string{"address", "city_name"},
			hit:    `{"_id":"doc","_source":{"address":[{"city":"Paris","postcode":"75000"}]}}`,
			entry: map[string]any{
				"_id": "doc", "address": json.RawMessage(`[{"city":"Paris","postcode":"75000"}]`), "city_name": []any{"Paris"},
			},
		},
		{
			name: "renamed nested parent does not erase the requested child",
			schema: []*interfaces.Property{
				{Name: "public_address", OriginalName: "address", OriginalType: "nested", Type: interfaces.DataType_Json},
				{Name: "address.city", OriginalName: "address.city", Type: interfaces.DataType_String},
			},
			output: []string{"public_address", "address.city"},
			hit:    `{"_id":"doc","_source":{"address":[{"city":"Paris"}]}}`,
			entry: map[string]any{
				"_id": "doc", "public_address": json.RawMessage(`[{"city":"Paris"}]`), "address": []any{map[string]any{"city": "Paris"}},
			},
		},
		{
			name: "renamed property cannot overwrite a requested nested value",
			schema: []*interfaces.Property{
				{Name: "address", OriginalName: "summary", Type: interfaces.DataType_String},
				{Name: "address.city", OriginalName: "address.city", Type: interfaces.DataType_String},
			},
			output: []string{"address", "address.city"},
			hit:    `{"_id":"doc","_source":{"summary":"office","address":{"city":"Paris"}}}`,
			entry:  map[string]any{"_id": "doc", "address": "office", "address.city": "Paris"},
		},
		{
			name: "multi-field alias uses mapping-aware projection",
			schema: []*interfaces.Property{
				{Name: "title", OriginalName: "title", Type: interfaces.DataType_Text},
				{Name: "title_exact", OriginalName: "title_keyword_alias", OriginalType: "alias", Type: interfaces.DataType_String, Attributes: map[string]any{"path": "title.keyword"}},
			},
			output: []string{"title_exact"},
			hit:    `{"_id":"doc","fields":{"title_keyword_alias":["example"]}}`,
			query:  map[string]any{"_source": false, "fields": []any{"title_keyword_alias"}},
			entry:  map[string]any{"_id": "doc", "title_exact": "example"},
		},
		{
			name: "multi-field alias and source values use separate projections by default",
			schema: []*interfaces.Property{
				{Name: "title", OriginalName: "title", Type: interfaces.DataType_Text},
				{Name: "title_exact", OriginalName: "title_keyword_alias", OriginalType: "alias", Type: interfaces.DataType_String, Attributes: map[string]any{"path": "title.keyword"}},
			},
			hit:   `{"_id":"doc","_source":{"title":["Example","Other"]},"fields":{"title_keyword_alias":["example","other"]}}`,
			query: map[string]any{"fields": []any{"title_keyword_alias"}},
			entry: map[string]any{"_id": "doc", "title": []any{"Example", "Other"}, "title_exact": []any{"example", "other"}},
		},
		{
			name: "nested score prefix survives when the hit has no score",
			schema: []*interfaces.Property{
				{Name: "_score.quality", OriginalName: "_score.quality", Type: interfaces.DataType_Integer},
			},
			output: []string{"_score.quality"},
			hit:    `{"_id":"doc","_score":null,"_source":{"_score":{"quality":7}}}`,
			entry:  map[string]any{"_id": "doc", "_score": map[string]any{"quality": json.Number("7")}},
		},
		{
			name: "explicit score and nested business field retain both values",
			schema: []*interfaces.Property{
				{Name: "_score.quality", OriginalName: "_score.quality", Type: interfaces.DataType_Integer},
			},
			output: []string{interfaces.FieldScore, "_score.quality"},
			hit:    `{"_id":"doc","_score":0.5,"_source":{"_score":{"quality":7}}}`,
			query:  map[string]any{"_source": []any{"_score.quality"}, "track_scores": true},
			entry:  map[string]any{"_id": "doc", "_score": 0.5, "_score.quality": json.Number("7")},
		},
		{
			name: "default projection retains nested business field and hit score",
			schema: []*interfaces.Property{
				{Name: "_score.quality", OriginalName: "_score.quality", Type: interfaces.DataType_Integer},
			},
			hit:   `{"_id":"doc","_score":0.5,"_source":{"_score":{"quality":7}}}`,
			entry: map[string]any{"_id": "doc", "_score": 0.5, "_score.quality": json.Number("7")},
		},
		{
			name: "default projection only exposes score from hit metadata",
			schema: []*interfaces.Property{
				{Name: "rank", OriginalName: "rank", Type: interfaces.DataType_Integer},
			},
			hit:   `{"_id":"doc","_source":{"_score":42,"rank":7}}`,
			entry: map[string]any{"_id": "doc", "rank": json.Number("7")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.zone != "" && !testutil.RunInTimeZone(t, tc.zone) {
				return
			}
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					var body map[string]any
					require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
					for key, value := range tc.query {
						assert.Equal(t, value, body[key], key)
					}
					response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":1,"relation":"eq"},"hits":[` + tc.hit + `]}}`
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: tc.schema}
			if tc.fields != nil {
				resource.SourceMetadata = map[string]any{"mapping": tc.fields}
			}
			result, err := connector.ExecuteQuery(t.Context(), "places", resource, &interfaces.ResourceDataQueryParams{OutputFields: tc.output})
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			for name, expected := range tc.entry {
				if value, ok := result.Entries[0][name].(time.Time); ok {
					encoded, err := json.Marshal(value)
					require.NoError(t, err)
					var formatted string
					require.NoError(t, json.Unmarshal(encoded, &formatted))
					result.Entries[0][name] = formatted
				}
				if wantJSON, ok := expected.(json.RawMessage); ok {
					actual, ok := result.Entries[0][name].(string)
					require.True(t, ok, "expected JSON text in %q", name)
					assert.JSONEq(t, string(wantJSON), actual)
					result.Entries[0][name] = wantJSON
				}
			}
			assert.Equal(t, []map[string]any{tc.entry}, result.Entries)
		})
	}
}

func TestOpenSearchDocumentSortRejectsBusinessScore(t *testing.T) {
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			t.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"unexpected request"}`))}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	const name = "field_score"
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{
		{Name: name, OriginalName: "_score", Type: interfaces.DataType_Integer},
	}}
	params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{{Field: name, Direction: "asc"}}}
	_, err = connector.ExecuteQuery(t.Context(), "places", resource, params)
	var conditionErr *interfaces.ConditionBuildError
	require.ErrorAs(t, err, &conditionErr)
	assert.ErrorContains(t, err, name)

	_, err = connector.OpenIndexRead(t.Context(), "places", resource, params, time.Minute)
	require.ErrorAs(t, err, &conditionErr)
	assert.ErrorContains(t, err, name)
}

func TestOpenSearchQueryScoreAndSearchAfter(t *testing.T) {
	for _, scoreSort := range []bool{true, false} {
		name := "explicit primary key sort"
		if scoreSort {
			name = "relevance sort with primary key tie breaker"
		}
		t.Run(name, func(t *testing.T) {
			requests := 0
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					assert.Equal(t, "/table-index/_search", request.URL.Path)
					var body map[string]any
					require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
					assert.Equal(t, true, body["track_scores"])
					assert.Equal(t, []any{"id"}, body["_source"])
					wantSort := []any{map[string]any{"id": map[string]any{"order": "asc"}}}
					if scoreSort {
						wantSort = append([]any{map[string]any{"_score": map[string]any{"order": "desc"}}}, wantSort...)
					}
					assert.Equal(t, wantSort, body["sort"])
					response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":3,"relation":"eq"},"hits":[{"_id":"1","_score":0.875,"_source":{"id":1},"sort":[0.875,1]},{"_id":"2","_score":0.875,"_source":{"id":2},"sort":[0.875,2]}]}}`
					if requests == 0 {
						assert.NotContains(t, body, "search_after")
					} else {
						wantAfter := []any{float64(2)}
						if scoreSort {
							wantAfter = []any{0.875, float64(2)}
						}
						assert.Equal(t, wantAfter, body["search_after"])
						response = `{` + completeSearchMetadata + `,"hits":{"total":{"value":3,"relation":"eq"},"hits":[{"_id":"3","_score":0.5,"_source":{"id":3},"sort":[0.5,3]}]}}`
					}
					if !scoreSort {
						response = strings.ReplaceAll(response, `"sort":[0.875,1]`, `"sort":[1]`)
						response = strings.ReplaceAll(response, `"sort":[0.875,2]`, `"sort":[2]`)
						response = strings.ReplaceAll(response, `"sort":[0.5,3]`, `"sort":[3]`)
					}
					requests++
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}}}
			params := &interfaces.ResourceDataQueryParams{OutputFields: []string{"id", "_score"},
				Sort: []*interfaces.SortField{{Field: "id", Direction: "asc"}}, Paging: interfaces.PagingRequest{Limit: 2}}
			if scoreSort {
				params.Sort = append([]*interfaces.SortField{{Field: "_score", Direction: "desc"}}, params.Sort...)
			}
			first, err := connector.ExecuteQuery(context.Background(), "table-index", resource, params)
			require.NoError(t, err)
			assert.True(t, first.IsSorted)
			require.Len(t, first.Entries, 2)
			assert.Equal(t, 0.875, first.Entries[0]["_score"])
			assert.Equal(t, 0.875, first.Entries[1]["_score"])
			params.SearchAfter = first.SearchAfter
			last, err := connector.ExecuteQuery(context.Background(), "table-index", resource, params)
			require.NoError(t, err)
			assert.True(t, last.IsSorted)
			require.Len(t, last.Entries, 1)
			assert.Equal(t, json.Number("3"), last.Entries[0]["id"])
			assert.Equal(t, 0.5, last.Entries[0]["_score"])
			assert.Equal(t, 2, requests)
		})
	}
}

func TestValidateStoredFilterConditionPreservesErrorSource(t *testing.T) {
	clock := gomonkey.ApplyFunc(time.Now, func() time.Time { return time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC) })
	t.Cleanup(clock.Reset)
	t.Run("temporal range rejected before search", func(t *testing.T) {
		for _, stored := range []bool{false, true} {
			for _, aggregate := range []bool{false, true} {
				t.Run(fmt.Sprintf("stored=%v/aggregate=%v", stored, aggregate), func(t *testing.T) {
					requests := 0
					client, err := newTestOpenSearchClient(t, osclient.Config{Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
						Transport: countRowsTransport(func(*http.Request) (*http.Response, error) {
							requests++
							return nil, errors.New("unexpected search")
						})})
					require.NoError(t, err)
					field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos"}
					actual := &filter_condition.BeforeCond{Lfield: field, Value: []any{int64(2147483647), "day"}}
					params := &interfaces.ResourceDataQueryParams{ActualFilterCond: actual}
					if stored {
						params.FixedActualFilterCond = actual
					}
					if aggregate {
						params.Aggregation = &interfaces.Aggregation{Aggr: "count", Property: "created"}
					}
					result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(t.Context(), "index", &interfaces.Resource{SchemaDefinition: []*interfaces.Property{field}}, params)
					var temporal *interfaces.TemporalRangeError
					require.ErrorAs(t, err, &temporal)
					assert.Equal(t, "created", temporal.Field)
					assert.Nil(t, result)
					assert.Zero(t, requests)
					if stored {
						var saved *interfaces.StoredConditionBuildError
						require.ErrorAs(t, err, &saved)
					}
				})
			}
		}
	})
	field := &interfaces.Property{Name: "body", OriginalName: "BODY", Type: interfaces.DataType_Text}
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{field}}
	cfg := &interfaces.FilterCondCfg{Field: "body", Operation: filter_condition.OperationEqual,
		ValueFrom: interfaces.ValueFrom_Const, Value: "example"}
	actual, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"body": field})
	require.NoError(t, err)
	params := &interfaces.ResourceDataQueryParams{FixedFilterCondCfg: cfg, FixedActualFilterCond: actual}
	err = (&OpenSearchConnector{}).validateStoredFilterCondition(resource, params, nil)
	var stored *interfaces.StoredConditionBuildError
	require.ErrorAs(t, err, &stored)
	assert.Contains(t, stored.Error(), "no keyword feature")
}

func TestOpenSearchQueryTracksTotalOnlyWhenRequested(t *testing.T) {
	queries := make(chan map[string]any, 3)
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var query map[string]any
		require.NoError(t, jsoncodec.Unmarshal(body, &query))
		queries <- query
		requestCount++
		w.Header().Set("Content-Type", "application/json")
		response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
		if requestCount == 3 {
			response = `{` + completeSearchMetadata + `,"hits":{"total":{"value":4,"relation":"eq"},"hits":[]},"aggregations":{"count":{"value":4}}}`
		}
		_, err = w.Write([]byte(response))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "status", OriginalName: "status", Type: interfaces.DataType_String}}}

	_, err = connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{})
	require.NoError(t, err)
	assert.NotContains(t, <-queries, "track_total_hits")

	_, err = connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{NeedTotal: true})
	require.NoError(t, err)
	assert.Equal(t, true, (<-queries)["track_total_hits"])

	result, err := connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{
		NeedTotal:   true,
		Aggregation: &interfaces.Aggregation{Property: "status", Aggr: "count"},
	})
	require.NoError(t, err)
	assert.Equal(t, true, (<-queries)["track_total_hits"])
	assert.Equal(t, new(int64(4)), result.TotalCount)
}

func TestOpenSearchQueryUsesTextKeywordField(t *testing.T) {
	for _, fieldName := range []string{"body", "body_alias"} {
		t.Run(fieldName, func(t *testing.T) {
			queries := make(chan map[string]any, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				var query map[string]any
				require.NoError(t, jsoncodec.Unmarshal(body, &query))
				queries <- query
				w.Header().Set("Content-Type", "application/json")
				_, err = w.Write([]byte(`{` + completeSearchMetadata + `,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]},"aggregations":{"__value":{"value":0},"group_by_body":{"buckets":[]},"group_by_body_alias":{"buckets":[]}}}`))
				require.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			host, portText, err := net.SplitHostPort(serverURL.Host)
			require.NoError(t, err)
			port, err := strconv.Atoi(portText)
			require.NoError(t, err)
			connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}
			resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{
				Name:         "body",
				OriginalName: "body",
				Type:         interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "raw",
					FeatureType: interfaces.PropertyFeatureType_Keyword,
				}},
			}}}

			resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{
				Name: "body_alias", OriginalName: "body_alias", OriginalType: "alias", Type: interfaces.DataType_Text,
				Attributes: map[string]any{"path": "body"},
			})

			_, err = connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{
				Sort: []*interfaces.SortField{{Field: fieldName, Direction: "asc"}},
			})
			require.NoError(t, err)
			sortQuery := <-queries
			sortFields := sortQuery["sort"].([]any)
			assert.Contains(t, sortFields[0].(map[string]any), "body.raw")

			_, err = connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: fieldName, Aggr: "count_distinct"},
			})
			require.NoError(t, err)
			aggregationQuery := <-queries
			aggregation := aggregationQuery["aggs"].(map[string]any)["__value"].(map[string]any)
			assert.Equal(t, "body.raw", aggregation["cardinality"].(map[string]any)["field"])

		})
	}
}

func TestOpenSearchQueryRejectsTextSortWithoutKeyword(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("query must be rejected before sending an OpenSearch request")
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "body", OriginalName: "body", Type: interfaces.DataType_Text}}}

	result, err := connector.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{
		Sort: []*interfaces.SortField{{Field: "body", Direction: "asc"}},
	})

	require.Error(t, err)
	assert.Nil(t, result)
	var buildErr *interfaces.ConditionBuildError
	require.ErrorAs(t, err, &buildErr)
}

func TestValidateAnalyzerCallsOpenSearch(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/_analyze", r.URL.Path)
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"tokens":[]}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

	available, err := connector.ValidateAnalyzer(context.Background(), "ik_max_word")
	require.NoError(t, err)
	assert.True(t, available)
	assert.Equal(t, 1, requests)
}

func TestValidateAnalyzerReportsUnavailableForOpenSearchResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/_analyze", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, err := w.Write([]byte(`{"error":"analyzer not found"}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

	available, err := connector.ValidateAnalyzer(context.Background(), "hanlp_index")
	require.NoError(t, err)
	assert.False(t, available)
}

func TestValidateAnalyzerReturnsDependencyErrorForNonBadRequestResponse(t *testing.T) {
	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/_analyze", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(statusCode)
				_, err := w.Write([]byte(`{"error":"dependency failure"}`))
				require.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			host, portText, err := net.SplitHostPort(serverURL.Host)
			require.NoError(t, err)
			port, err := strconv.Atoi(portText)
			require.NoError(t, err)
			connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

			available, err := connector.ValidateAnalyzer(context.Background(), "hanlp_index")
			require.Error(t, err)
			assert.False(t, available)
		})
	}
}

func TestValidateAnalyzerReturnsDependencyErrorForUnrelatedBadRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/_analyze", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, err := w.Write([]byte(`{"error":"invalid analyze request"}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

	available, err := connector.ValidateAnalyzer(context.Background(), "hanlp_index")
	require.Error(t, err)
	assert.False(t, available)
}

func TestExecuteRawQueryFlattensAggregationsIntoEntries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{` + completeSearchMetadata + `,
			"hits":{"total":{"value":4,"relation":"eq"},"hits":[]},
			"aggregations":{"by_status":{"buckets":[{"key":"open","doc_count":3}]}}
		}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

	result, err := connector.ExecuteRawQuery(context.Background(), &interfaces.Resource{SourceIdentifier: "events"}, map[string]any{
		"size": 0,
		"aggs": map[string]any{"by_status": map[string]any{"terms": map[string]any{"field": "status"}}},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"status": "open", "__value": json.Number("3")}}, result.Entries)
	require.NotNil(t, result.TotalCount)
	assert.Equal(t, int64(4), *result.TotalCount)
}

func TestExecuteRawQueryValidatesEarlyTerminationForAggregations(t *testing.T) {
	const aggregation = `{"by_status":{"terms":{"field":"status"}}}`
	const results = `"aggregations":{"by_status":{"buckets":[{"key":"open","doc_count":3}]}}`
	const response = `{` + completeSearchMetadata + `,"terminated_early":true,"hits":{"total":{"value":4,"relation":"eq"},"hits":[]},` + results + `}`
	for _, tc := range []struct {
		name    string
		options string
		body    string
		wantErr string
	}{
		{name: "explicitly disabled limit", options: `"size":0,"terminate_after":0`, body: response},
		{name: "explicit termination limit", options: `"size":0,"terminate_after":1`, body: response, wantErr: "terminated before completion"},
		{name: "hits requested", options: `"size":1`, body: response, wantErr: "terminated before completion"},
		{name: "missing aggregation payload", options: `"size":0`, body: strings.Replace(response, ","+results, "", 1), wantErr: "terminated before completion"},
		{name: "inexact requested total", options: `"size":0,"track_total_hits":true`, body: strings.Replace(response, `"relation":"eq"`, `"relation":"gte"`, 1), wantErr: "no exact total"},
		{name: "timed out", options: `"size":0`, body: strings.Replace(response, `"timed_out":false`, `"timed_out":true`, 1), wantErr: "search timed out"},
		{name: "failed shard", options: `"size":0`, body: strings.Replace(response, `"successful":1,"failed":0`, `"successful":0,"failed":1`, 1), wantErr: "incomplete index search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestBody := `{` + tc.options + `,"aggregations":` + aggregation + `}`
			var query map[string]any
			require.NoError(t, jsoncodec.Unmarshal([]byte(requestBody), &query))
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					assert.JSONEq(t, requestBody, string(body))
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			result, err := connector.ExecuteRawQuery(t.Context(), &interfaces.Resource{SourceIdentifier: "events"}, query, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"status": "open", "__value": json.Number("3")}}, result.Entries)
			assert.Equal(t, new(int64(4)), result.TotalCount)
		})
	}
}

func TestExecuteRawQueryClassifiesSearchPermissionFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		snapshot bool
	}{
		{name: "single page unauthorized", status: http.StatusUnauthorized},
		{name: "single page forbidden", status: http.StatusForbidden},
		{name: "PIT search unauthorized", status: http.StatusUnauthorized, snapshot: true},
		{name: "PIT search forbidden", status: http.StatusForbidden, snapshot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
							`{"error":{"type":"security_exception","reason":"search permission denied"},"status":%d}`, tc.status))),
					}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			result, err := connector.executeRawQuery(t.Context(), "events", map[string]any{"size": 1}, nil, nil, tc.snapshot, nil)

			var denied *interfaces.SourceReadForbiddenError
			assert.ErrorAs(t, err, &denied)
			assert.Nil(t, result)
		})
	}
}

func TestExecuteRawQueryUsesIndependentOutputKeys(t *testing.T) {
	for _, tc := range []struct {
		name        string
		aggregation string
		response    string
		keys        []string
		want        map[string]any
	}{
		{
			name:        "same physical date field at both levels",
			aggregation: `{"by_month":{"date_histogram":{"field":"created_at","calendar_interval":"month"},"aggs":{"by_day":{"date_histogram":{"field":"created_at","calendar_interval":"day"}}}}}`,
			response:    `{"by_month":{"buckets":[{"key_as_string":"2026-07","by_day":{"buckets":[{"key_as_string":"2026-07-21","doc_count":4}]}}]}}`,
			keys:        []string{"group_1", "group_2", "count"},
			want:        map[string]any{"group_1": "2026-07", "group_2": "2026-07-21", "count": json.Number("4")},
		},
		{
			name:        "physical field collides with the default count key",
			aggregation: `{"groups":{"terms":{"field":"__value"}}}`,
			response:    `{"groups":{"buckets":[{"key":"open","doc_count":4}]}}`,
			keys:        []string{"group", "count"},
			want:        map[string]any{"group": "open", "count": json.Number("4")},
		},
		{
			name:        "metric output key differs from its response name",
			aggregation: `{"groups":{"terms":{"field":"status"},"aggs":{"status":{"sum":{"field":"amount"}}}}}`,
			response:    `{"groups":{"buckets":[{"key":"open","status":{"value":9}}]}}`,
			keys:        []string{"group", "metric"},
			want:        map[string]any{"group": "open", "metric": json.Number("9")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(request.Body)
					require.NoError(t, err)
					assert.JSONEq(t, `{"aggs":`+tc.aggregation+`,"size":0,"track_total_hits":true}`, string(body))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{` + completeSearchMetadata +
							`,"terminated_early":true,"hits":{"total":{"value":4,"relation":"eq"},"hits":[]},"aggregations":` + tc.response + `}`)),
					}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			var query map[string]any
			require.NoError(t, jsoncodec.Unmarshal([]byte(`{"aggs":`+tc.aggregation+`,"size":0,"track_total_hits":true}`), &query))
			resource := &interfaces.Resource{SourceIdentifier: "events"}
			result, err := connector.ExecuteRawQuery(t.Context(), resource, query, tc.keys)
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{tc.want}, result.Entries)
			assert.Equal(t, new(int64(4)), result.TotalCount)

			_, err = connector.ExecuteRawQuery(t.Context(), resource, query, nil)
			var validationErr *interfaces.RawAggregationValidationError
			require.ErrorAs(t, err, &validationErr)
		})
	}
}

func TestExecuteRawQueryPreservesLargeIntegerSourceField(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events/_search" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var query map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&query))
		assert.Equal(t, []any{
			"identifier",
			map[string]any{"field": "custom", "format": "epoch_second"},
		}, query["fields"])
		response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":2,"relation":"eq"},"hits":[{"_id":"doc-1","_score":1.5,"_source":{"identifier":110101199001152345,"created":"2024-02-01T05:00:00.123456789","batch":[{"at":[1706749200000,null]},null],"day":"2024-02-01","custom":1706749200,"unsupported":"2024-02-01T05:00:00.123456789Z","label":"2024-02-01T05:00:00Z"},"fields":{"custom":["1706749200"]},"sort":[110101199001152345]},{"_id":"doc-2","_source":{"late":"2024-02-01T05:00:00.987654321Z"},"sort":[110101199001152346]}]}}`
		_, err := io.WriteString(w, response)
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	connector := &OpenSearchConnector{Config: &opensearchConfig{Host: host, Port: port}}

	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SourceIdentifier: "events", SourceMetadata: map[string]any{
		"mapping": map[string]interfaces.IndexFieldMeta{
			"custom": {Type: "date", Attributes: map[string]any{"format": "epoch_second"}},
		},
	}, SchemaDefinition: []*interfaces.Property{
		{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime},
		{Name: "batch.at", OriginalName: "batch.at", Type: interfaces.DataType_Timestamp},
		{Name: "day", OriginalName: "day", Type: interfaces.DataType_Datetime, OriginalType: "date"},
		{Name: "custom", OriginalName: "custom", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "epoch_second"}},
		{Name: "custom_alias", OriginalName: "custom_alias", Type: interfaces.DataType_Datetime, OriginalType: "alias", Attributes: map[string]any{"path": "custom"}},
		{Name: "label", OriginalName: "label", Type: interfaces.DataType_String},
		{Name: "late", OriginalName: "late", Type: interfaces.DataType_Datetime},
	}}
	fields := []any{"identifier", map[string]any{"field": "custom", "format": "epoch_second"}}
	query := map[string]any{"query": map[string]any{"match_all": map[string]any{}}, "fields": fields}
	result, err := connector.ExecuteRawQuery(context.Background(), resource, query, nil)
	require.NoError(t, err)
	assert.Equal(t, fields, query["fields"])
	require.Len(t, result.Entries, 2)
	assert.NotContains(t, result.Entries[0], interfaces.FieldID)
	assert.NotContains(t, result.Entries[0], interfaces.FieldScore)
	assert.Equal(t, json.Number("110101199001152345"), result.Entries[0]["identifier"])
	raw, err := json.Marshal(result.Entries[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"identifier":110101199001152345,"created":"2024-02-01T13:00:00.123456789+08:00",
		"batch":[{"at":["2024-02-01T09:00:00+08:00",null]},null],"day":"2024-02-01T08:00:00+08:00",
		"custom":"2024-02-01T09:00:00+08:00","unsupported":"2024-02-01T05:00:00.123456789Z","label":"2024-02-01T05:00:00Z"}`, string(raw))
	late, err := json.Marshal(result.Entries[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"late":"2024-02-01T13:00:00.987654321+08:00"}`, string(late))
	assert.Equal(t, []any{json.Number("110101199001152346")}, result.SearchAfter)
	assert.Equal(t, int64(2), *result.TotalCount)
}

func TestExecuteQueryDecodesManagedDateValuesWithoutReadingMapping(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/built/_search" {
				t.Errorf("unexpected index request %s", request.URL.Path)
				return nil, fmt.Errorf("unexpected index request %s", request.URL.Path)
			}
			body := `{` + completeSearchMetadata + `,"hits":{"hits":[{"_id":"doc","_source":{
				"at":2026,"created":1704067200123,"legacy":"1704153600000","numeric_text":"2026",
				"legacy_at":"2024-01-02T03:04:05.123456789","title":"event"
			}}]}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	})
	require.NoError(t, err)
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{
		{Name: "at", OriginalName: "at", Type: interfaces.DataType_Timestamp},
		{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime},
		{Name: "legacy", OriginalName: "legacy", Type: interfaces.DataType_Date},
		{Name: "numeric_text", OriginalName: "numeric_text", Type: interfaces.DataType_Datetime},
		{Name: "legacy_at", OriginalName: "legacy_at", Type: interfaces.DataType_Datetime},
		{Name: "title", OriginalName: "title", Type: interfaces.DataType_String},
	}}
	connector := &OpenSearchConnector{client: client, enabled: true}
	result, err := connector.ExecuteQuery(t.Context(), "built", resource, &interfaces.ResourceDataQueryParams{})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	raw, err := json.Marshal(result.Entries[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"_id":"doc","at":"2026-01-01T00:00:00Z","created":"2024-01-01T00:00:00.123Z",
		"legacy":"2024-01-02","numeric_text":"2026-01-01T00:00:00Z","legacy_at":"2024-01-02T03:04:05.123456789Z","title":"event"}`, string(raw))

	projected, err := connector.ExecuteQuery(t.Context(), "built", resource, &interfaces.ResourceDataQueryParams{OutputFields: []string{"title"}})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"_id": "doc", "title": "event"}}, projected.Entries)
}

func TestExecuteQueryDatasetDatetime(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, "/dataset/_search", request.URL.Path)
			response := `{` + completeSearchMetadata + `,"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_id":"doc-1","_source":{
				"created":"2024-01-01T00:00:00.123Z","nested":[{"at":"2024-01-01T01:00:00.123456+05:45"},null],
				"nested.at":"2024-01-01T01:00:00Z","day":"2024-01-01","new_day":1798041600000,"legacy_updated_at":1757583140948,"malformed":"invalid",
				"payload":{"created":"2024-01-01T01:00:00Z"}}}]}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(response))}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client, enabled: true}
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
		{Name: "created", Type: interfaces.DataType_Datetime},
		{Name: "nested.at", Type: interfaces.DataType_Timestamp},
		{Name: "day", Type: interfaces.DataType_Date},
		{Name: "new_day", Type: interfaces.DataType_Date, Attributes: map[string]any{"format": "epoch_millis"}},
		{Name: "legacy_updated_at", Type: interfaces.DataType_Timestamp},
		{Name: "malformed", Type: interfaces.DataType_Datetime},
	}}
	result, err := connector.ExecuteQuery(t.Context(), "dataset", resource, &interfaces.ResourceDataQueryParams{})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	assert.Equal(t, common.OnlyDate{Time: time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)}, result.Entries[0]["day"])
	assert.IsType(t, common.OnlyDate{}, result.Entries[0]["new_day"])
	raw, err := json.Marshal(result.Entries)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"_id":"doc-1","created":"2024-01-01T08:00:00.123+08:00",
		"nested":[{"at":"2024-01-01T03:15:00.123456+08:00"},null],"nested.at":"2024-01-01T09:00:00+08:00","day":"2024-01-01",
		"new_day":"2026-12-23","legacy_updated_at":"2025-09-11T17:32:20.948+08:00","malformed":"invalid",
		"payload":{"created":"2024-01-01T01:00:00Z"}}]`, string(raw))
}

func TestIndexCalendarProperties(t *testing.T) {
	target := &interfaces.Property{Name: "recorded", OriginalName: "recorded_at", OriginalType: "date_nanos",
		Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": "strict_date_optional_time_nanos"}}
	alias := &interfaces.Property{Name: "seen", OriginalName: "seen_alias", OriginalType: "alias",
		Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"path": "recorded_at"}}
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{alias, target}}
	properties := IndexCalendarProperties(resource, nil)
	require.Len(t, properties, 2)
	assert.Same(t, properties["recorded_at"], properties["seen_alias"])
	assert.Equal(t, target, properties["recorded_at"])
}

func datetimeResultProperties(formats map[string]string) map[string]*interfaces.Property {
	properties := make(map[string]*interfaces.Property, len(formats))
	for name, format := range formats {
		properties[name] = &interfaces.Property{Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": format}}
	}
	return properties
}

func TestFormatIndexCalendarSource(t *testing.T) {
	t.Run("mapped source dates are typed in scalars, objects and arrays", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		row := map[string]any{
			"created":     "2026-08-13T09:30:00.123456789Z",
			"nested":      map[string]any{"created": "2019"},
			"batch":       []any{map[string]any{"created": "2019"}},
			"dates":       []any{"2019"},
			"empty":       nil,
			"compact":     "20260813",
			"custom":      "2026/08/13 09:30:00",
			"unknown":     "13082026",
			"fractional":  json.Number("1704067200000.5"),
			"too_precise": "2026-08-13T09:30:00.1234567890Z",
			"other":       "2026-08-13T09:30",
		}
		formats := map[string]string{
			"created": "", "nested.created": "", "batch.created": "", "dates": "", "empty": "", "missing": "",
			"compact": "yyyyMMdd||epoch_millis", "custom": "yyyy/MM/dd HH:mm:ss", "unknown": "ddMMyyyy||epoch_millis",
			"fractional": "", "too_precise": "",
		}
		location, err := common.ServerLocation()
		require.NoError(t, err)
		require.NoError(t, index.FormatTemporalResultFields(row, datetimeResultProperties(formats), location))
		value, ok := row["created"].(time.Time)
		require.True(t, ok)
		assert.Equal(t, "2026-08-13T17:30:00.123456789+08:00", value.Format(time.RFC3339Nano))
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		assert.JSONEq(t, `{"created":"2026-08-13T17:30:00.123456789+08:00",
			"nested":{"created":"2019-01-01T08:00:00+08:00"},
			"batch":[{"created":"2019-01-01T08:00:00+08:00"}],
			"dates":["2019-01-01T08:00:00+08:00"],"empty":null,
			"compact":"2026-08-13T08:00:00+08:00","custom":"2026-08-13T17:30:00+08:00",
			"unknown":"13082026","fractional":"2024-01-01T08:00:00.0005+08:00",
			"too_precise":"2026-08-13T09:30:00.1234567890Z","other":"2026-08-13T09:30"}`, string(raw))
		fractional, ok := row["fractional"].(time.Time)
		require.True(t, ok)
		assert.Equal(t, 500_000, fractional.Nanosecond())
	})

	t.Run("invalid deployment time zone retains its error type", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		row := map[string]any{"created": "2026-08-13T09:30"}
		require.ErrorAs(t, index.FormatTemporalResultFields(row, datetimeResultProperties(map[string]string{"created": ""}), nil), new(*interfaces.ServerTimeZoneError))
	})

	t.Run("equivalent zero offsets in mapped formats", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		row := map[string]any{
			"named":           "2026-08-13T00:00:00.123+00:00",
			"negative_zero":   "2026-08-13T00:00:00-00:00",
			"custom":          "2026-08-13T00:00:00+0000",
			"variable_digits": "2026-08-13T00:00:00.1234+00:00",
		}
		formats := map[string]string{
			"named": "strict_date_time", "negative_zero": "strict_date_time_no_millis",
			"custom": "yyyy-MM-dd'T'HH:mm:ssXX", "variable_digits": "strict_date_time",
		}
		location, err := common.ServerLocation()
		require.NoError(t, err)
		require.NoError(t, index.FormatTemporalResultFields(row, datetimeResultProperties(formats), location))
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		assert.JSONEq(t, `{"named":"2026-08-13T08:00:00.123+08:00","negative_zero":"2026-08-13T08:00:00+08:00",
			"custom":"2026-08-13T08:00:00+08:00","variable_digits":"2026-08-13T08:00:00.1234+08:00"}`, string(raw))
	})
	t.Run("only epoch millis falls back to RFC3339", func(t *testing.T) {
		const timestamp = "2026-08-13T09:30:00Z"
		row := map[string]any{"millis": timestamp, "seconds": timestamp, "numeric": json.Number("2026")}
		formats := map[string]string{"millis": "epoch_millis", "seconds": "epoch_second", "numeric": "epoch_millis"}
		location := time.FixedZone("UTC+08:00", 8*60*60)
		require.NoError(t, index.FormatTemporalResultFields(row, datetimeResultProperties(formats), location))
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		assert.JSONEq(t, `{"millis":"2026-08-13T17:30:00+08:00","seconds":"2026-08-13T09:30:00Z",
			"numeric":"1970-01-01T08:00:02.026+08:00"}`, string(raw))
	})
}

func TestOpenSearchBuildHavingBucketSelector(t *testing.T) {
	t.Run("date thresholds reject relative literals", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		for _, fieldType := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
			t.Run(fieldType, func(t *testing.T) {
				field := &interfaces.Property{Name: "created", Type: fieldType}
				having := &interfaces.HavingClause{Field: "created_min", Operation: "range", Value: []any{"2026-10-19", "now"}}
				_, err := (&OpenSearchConnector{}).buildHavingBucketSelector(having, "created_min", field)
				require.ErrorAs(t, err, new(*interfaces.TemporalFormatError))
			})
		}
	})

	connector := &OpenSearchConnector{}
	field := &interfaces.Property{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime, OriginalType: "date_nanos"}
	t.Run("equivalent datetime inputs", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		for _, operation := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range"} {
			t.Run(operation, func(t *testing.T) {
				var expected map[string]any
				for _, input := range []any{"2026-10-19T00:00:00.123+08:00", "2026-10-19 00:00:00.123", json.Number("1792339200123"), "1792339200123"} {
					value := input
					switch operation {
					case "in", "not_in", "range", "out_range":
						value = []any{input, input}
					}
					having := &interfaces.HavingClause{Field: "__value", Operation: operation, Value: value}
					got, err := connector.buildHavingBucketSelector(having, "created_min", field)
					require.NoError(t, err)
					if expected == nil {
						expected = got
					} else {
						assert.Equal(t, expected, got)
					}
					selector := got["bucket_selector"].(map[string]any)
					assert.Equal(t, map[string]any{"metric": "created_min"}, selector["buckets_path"])
					script := selector["script"].(map[string]any)
					assert.NotContains(t, script["source"], "2026-10-19")
					parameters := script["params"].(map[string]any)
					switch operation {
					case "in", "not_in":
						assert.Equal(t, []any{float64(1792339200123), float64(1792339200123)}, parameters["values"])
					case "range", "out_range":
						assert.Equal(t, map[string]any{"lower": float64(1792339200123), "upper": float64(1792339200123)}, parameters)
					default:
						assert.Equal(t, float64(1792339200123), parameters["value"])
					}
					assert.Equal(t, value, having.Value)
				}
			})
		}
	})
	t.Run("numeric scripts use fixed expressions", func(t *testing.T) {
		cases := []struct {
			operation, source string
			value             any
			parameters        map[string]any
		}{
			{">=", "params.metric >= params.value", 10, map[string]any{"value": float64(10)}},
			{"in", "for (def value : params.values) { if (params.metric == value) return true; } return false;", []any{1, 2}, map[string]any{"values": []any{float64(1), float64(2)}}},
			{"not_in", "for (def value : params.values) { if (params.metric == value) return false; } return true;", []any{1, 2}, map[string]any{"values": []any{float64(1), float64(2)}}},
			{"range", "params.metric >= params.lower && params.metric <= params.upper", []any{1, 5}, map[string]any{"lower": float64(1), "upper": float64(5)}},
			{"out_range", "params.metric < params.lower || params.metric > params.upper", []any{1, 5}, map[string]any{"lower": float64(1), "upper": float64(5)}},
		}
		for _, tc := range cases {
			got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: tc.operation, Value: tc.value}, "metric.with.dots", nil)
			require.NoError(t, err)
			selector := got["bucket_selector"].(map[string]any)
			assert.Equal(t, map[string]any{"metric": "metric.with.dots"}, selector["buckets_path"])
			assert.Equal(t, map[string]any{"source": tc.source, "params": tc.parameters}, selector["script"])
		}
	})
	t.Run("decimal HAVING uses the output scale and exact thresholds", func(t *testing.T) {
		field := &interfaces.Property{Name: "amount", OriginalName: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"scale": 2}}
		for _, operation := range []string{"==", "!=", ">", ">=", "<", "<=", "in", "not_in", "range", "out_range"} {
			t.Run(operation, func(t *testing.T) {
				value := any(json.Number("0.300000000000000001"))
				if operation == "in" || operation == "not_in" || operation == "range" || operation == "out_range" {
					value = []any{json.Number("0.30"), json.Number("0.300000000000000001")}
				}
				got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Field: "total", Operation: operation, Value: value}, "total", field)
				require.NoError(t, err)
				script := got["bucket_selector"].(map[string]any)["script"].(map[string]any)
				assert.Contains(t, script["source"], "setScale(params.scale, RoundingMode.HALF_UP)")
				assert.Contains(t, script["source"], "compareTo(")
				parameters := script["params"].(map[string]any)
				assert.EqualValues(t, 2, parameters["scale"])
				switch operation {
				case "in", "not_in":
					assert.Equal(t, []any{"0.3", "0.300000000000000001"}, parameters["values"])
				case "range", "out_range":
					assert.Equal(t, "0.3", parameters["lower"])
					assert.Equal(t, "0.300000000000000001", parameters["upper"])
				default:
					assert.Equal(t, "0.300000000000000001", parameters["value"])
				}
			})
		}
	})
	t.Run("invalid decimal declarations and values retain condition errors", func(t *testing.T) {
		for _, scale := range []any{nil, -1, 309, "2"} {
			got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: 0}, "total", &interfaces.Property{Type: interfaces.DataType_Decimal, Attributes: map[string]any{"scale": scale}})
			var failure *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &failure)
			assert.Nil(t, got)
		}
		for _, value := range []any{"NaN", true, "1e1000000", "return true", strings.Repeat("1", 1025)} {
			got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: value}, "total", &interfaces.Property{Type: interfaces.DataType_Decimal, Attributes: map[string]any{"scale": 2}})
			var failure *interfaces.ConditionBuildError
			require.ErrorAs(t, err, &failure)
			assert.Nil(t, got)
		}
	})
	t.Run("decimal script source stays constant across scales and thresholds", func(t *testing.T) {
		var source any
		for _, tc := range []struct {
			scale int
			value json.Number
		}{{0, "0.30"}, {2, "0.300000000000000001"}, {18, "-0.30"}, {308, "1e300"}} {
			got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: "==", Value: tc.value}, "total", &interfaces.Property{Type: interfaces.DataType_Decimal, Attributes: map[string]any{"scale": tc.scale}})
			require.NoError(t, err)
			script := got["bucket_selector"].(map[string]any)["script"].(map[string]any)
			if source == nil {
				source = script["source"]
			}
			assert.Equal(t, source, script["source"])
			assert.EqualValues(t, tc.scale, script["params"].(map[string]any)["scale"])
		}
	})
	t.Run("count remains numeric", func(t *testing.T) {
		got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 2}, "min_date", field)
		require.NoError(t, err)
		selector := got["bucket_selector"].(map[string]any)
		assert.Equal(t, map[string]any{"metric": "_count"}, selector["buckets_path"])
		assert.Equal(t, map[string]any{"value": float64(2)}, selector["script"].(map[string]any)["params"])
	})
	t.Run("fractional milliseconds and calendar dates", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: "2026-10-19T00:00:00.1235+08:00"}, "min_date", field)
		require.NoError(t, err)
		script := got["bucket_selector"].(map[string]any)["script"].(map[string]any)
		assert.Equal(t, map[string]any{"value": 1792339200123.5}, script["params"])
		dateField := &interfaces.Property{Type: interfaces.DataType_Date}
		got, err = connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: "1970-01-02"}, "min_date", dateField)
		require.NoError(t, err)
		script = got["bucket_selector"].(map[string]any)["script"].(map[string]any)
		assert.Equal(t, map[string]any{"value": float64(86400000)}, script["params"])

		got, err = connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: "1970-01-02T03:00:00.1235+08:00"}, "min_date", dateField)
		require.NoError(t, err)
		script = got["bucket_selector"].(map[string]any)["script"].(map[string]any)
		assert.Equal(t, map[string]any{"value": 68400123.5}, script["params"])
	})
	for _, having := range []*interfaces.HavingClause{
		{Operation: "like", Value: 1}, {Operation: "range", Value: []any{1}},
		{Operation: "in", Value: []any{}}, {Operation: ">", Value: "return true"},
	} {
		got, err := connector.buildHavingBucketSelector(having, "total", nil)
		var conditionErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &conditionErr)
		assert.Nil(t, got)
	}
	t.Run("invalid temporal input retains condition error type", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: "2026-02-30"}, "total", field)
		var conditionErr *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &conditionErr)
		assert.Nil(t, got)
	})
	t.Run("invalid server timezone retains configuration error type", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "invalid/zone") {
			return
		}
		got, err := connector.buildHavingBucketSelector(&interfaces.HavingClause{Operation: ">", Value: "2026-10-19 00:00:00"}, "total", field)
		var zoneErr *interfaces.ServerTimeZoneError
		require.ErrorAs(t, err, &zoneErr)
		assert.Nil(t, got)
	})
}

func TestOpenSearchJSONQueryResults(t *testing.T) {
	for _, mode := range []string{"structured", "API resource", "raw"} {
		t.Run(mode, func(t *testing.T) {
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					body := `{` + completeSearchMetadata + `,"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_id":"1","_source":{"object":{"n":9007199254740993},"disabled":[{"n":1},{"n":2}],"array":[1,true],"text":"{incomplete","empty":"","nothing":null,"number":9007199254740993,"boolean":true,"null_text":"null","id":42,"vector":[1,2],"unknown":{"n":3}}}]}}`
					assert.Equal(t, "/events/_search", request.URL.Path)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			require.NoError(t, err)
			c := &OpenSearchConnector{client: client, enabled: true}
			resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{
				{Name: "object", OriginalName: "object", Type: interfaces.DataType_Json}, {Name: "array", OriginalName: "array", Type: interfaces.DataType_Json},
				{Name: "text", OriginalName: "text", Type: interfaces.DataType_Json}, {Name: "empty", OriginalName: "empty", Type: interfaces.DataType_Json}, {Name: "nothing", OriginalName: "nothing", Type: interfaces.DataType_Json}, {Name: "number", OriginalName: "number", Type: interfaces.DataType_Json}, {Name: "boolean", OriginalName: "boolean", Type: interfaces.DataType_Json}, {Name: "null_text", OriginalName: "null_text", Type: interfaces.DataType_Json},
				{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}, {Name: "vector", OriginalName: "vector", Type: interfaces.DataType_Vector},
			}}
			raw := mode == "raw"
			if raw {
				resource.SchemaDefinition[0] = &interfaces.Property{Name: "object.n", OriginalName: "object.n", Type: interfaces.DataType_Integer}
				resource.SourceMetadata = map[string]any{"object_fields": []any{"disabled", "object", "id"}}
			}
			if mode == "API resource" {
				resource.Category = interfaces.ResourceCategoryAPI
			}
			var entries []map[string]any
			switch mode {
			case "structured", "API resource":
				got, err := c.ExecuteQuery(context.Background(), "events", resource, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}})
				require.NoError(t, err)
				entries = got.Entries
			case "raw":
				got, err := c.ExecuteRawQuery(context.Background(), resource, map[string]any{"query": map[string]any{"match_all": map[string]any{}}}, nil)
				require.NoError(t, err)
				assert.Contains(t, got.Columns, interfaces.ColumnInfo{Name: "object", Type: interfaces.DataType_Json})
				assert.Contains(t, got.Columns, interfaces.ColumnInfo{Name: "disabled", Type: interfaces.DataType_Json})
				assert.Contains(t, got.Columns, interfaces.ColumnInfo{Name: "id", Type: interfaces.DataType_Integer})
				entries = got.Entries
			}
			require.Len(t, entries, 1)
			if mode == "API resource" {
				assert.Equal(t, map[string]any{"n": json.Number("9007199254740993")}, entries[0]["object"])
				assert.Equal(t, []any{json.Number("1"), true}, entries[0]["array"])
				assert.Equal(t, json.Number("9007199254740993"), entries[0]["number"])
				assert.Equal(t, true, entries[0]["boolean"])
			} else {
				assert.Equal(t, `{"n":9007199254740993}`, entries[0]["object"])
				assert.Equal(t, `[1,true]`, entries[0]["array"])
				assert.Equal(t, "9007199254740993", entries[0]["number"])
				assert.Equal(t, "true", entries[0]["boolean"])
				if raw {
					assert.Equal(t, `[{"n":1},{"n":2}]`, entries[0]["disabled"])
				}
			}
			assert.Equal(t, "{incomplete", entries[0]["text"])
			assert.Equal(t, "", entries[0]["empty"])
			assert.Nil(t, entries[0]["nothing"])
			assert.Equal(t, "null", entries[0]["null_text"])
			assert.Equal(t, json.Number("42"), entries[0]["id"])
			assert.Equal(t, []any{json.Number("1"), json.Number("2")}, entries[0]["vector"])
			assert.Equal(t, map[string]any{"n": json.Number("3")}, entries[0]["unknown"])
		})
	}
}

func TestStringifyJSONQueryFields(t *testing.T) {
	t.Run("discovered paths traverse objects and arrays", func(t *testing.T) {
		fields := map[string]interfaces.IndexFieldMeta{}
		parseProperties("", map[string]Property{"outer": {Type: "object", Properties: map[string]Property{"payload": {Type: "nested"}, "vector": {Type: "knn_vector"}}}}, fields)
		types := map[string]string{}
		for name, field := range fields {
			types[name] = (&OpenSearchConnector{}).MapType(field.Type)
		}
		for _, array := range []bool{false, true} {
			child := map[string]any{"payload": []any{map[string]any{"n": json.Number("9007199254740993")}}, "vector": []any{json.Number("1"), json.Number("2")}}
			var outer any = child
			if array {
				outer = []any{child, nil, map[string]any{"payload": "{incomplete"}}
			}
			source := map[string]any{"outer": outer}
			require.NoError(t, stringifyJSONQueryFields(source, types))
			assert.Equal(t, `[{"n":9007199254740993}]`, child["payload"])
			assert.Equal(t, []any{json.Number("1"), json.Number("2")}, child["vector"])
			if array {
				assert.Equal(t, "{incomplete", outer.([]any)[2].(map[string]any)["payload"])
			}
		}
	})
	t.Run("parents are serialized before children", func(t *testing.T) {
		source := map[string]any{"parent": map[string]any{"child": map[string]any{"n": 1}}}
		require.NoError(t, stringifyJSONQueryFields(source, map[string]string{"parent": interfaces.DataType_Json, "parent.child": interfaces.DataType_Json}))
		assert.Equal(t, `{"child":{"n":1}}`, source["parent"])
	})
	t.Run("literal dotted keys and missing values", func(t *testing.T) {
		source := map[string]any{"outer.payload": map[string]any{"n": 1}, "outer": map[string]any{"payload": nil}, "empty": nil}
		require.NoError(t, stringifyJSONQueryFields(source, map[string]string{"outer.payload": interfaces.DataType_Json, "missing.child": interfaces.DataType_Json, "empty.child": interfaces.DataType_Json}))
		assert.Equal(t, `{"n":1}`, source["outer.payload"])
		assert.Nil(t, source["outer"].(map[string]any)["payload"])
		assert.NotContains(t, source, "missing")
		assert.Nil(t, source["empty"])
	})
}

func TestOpenSearchConnectorExecuteQueryRequiresCompleteShards(t *testing.T) {
	const valid = `{"timed_out":false,"_shards":{"total":2,"successful":2,"failed":0},"hits":{"total":{"value":9,"relation":"eq"},"hits":[{"_source":{"id":9007199254740993}}]}}`
	const empty = `{"timed_out":false,"_shards":{"total":2,"successful":2,"failed":0},"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
	for _, tc := range []struct {
		name    string
		body    string
		total   *int64
		wantErr string
	}{
		{name: "returns the selected document", body: valid, total: new(int64(9))},
		{name: "accepts shards skipped by prefiltering", body: strings.Replace(valid, `"failed":0`, `"skipped":1,"failed":0`, 1), total: new(int64(9))},
		{name: "accepts a confirmed empty index", body: empty, total: new(int64(0))},
		{name: "rejects timeout", body: strings.Replace(empty, `"timed_out":false`, `"timed_out":true`, 1), wantErr: "index search timed out"},
		{name: "rejects premature termination when exact total is requested", body: strings.Replace(empty, `"timed_out":false`, `"timed_out":false,"terminated_early":true`, 1), wantErr: "terminated before completion"},
		{name: "rejects failed shards", body: strings.Replace(empty, `"failed":0`, `"failed":1`, 1), wantErr: "incomplete index search"},
		{name: "rejects unavailable shards", body: strings.Replace(empty, `"successful":2`, `"successful":1`, 1), wantErr: "incomplete index search"},
		{name: "rejects a missing successful shard count", body: strings.Replace(empty, `"successful":2,`, "", 1), wantErr: "incomplete index search"},
		{name: "rejects missing shard status", body: `{"timed_out":false,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`, wantErr: "incomplete index search"},
		{name: "omits an inexact total", body: strings.Replace(valid, `"relation":"eq"`, `"relation":"gte"`, 1)},
		{name: "omits an unavailable total", body: strings.Replace(valid, `"total":{"value":9,"relation":"eq"},`, "", 1)},
		{name: "rejects a missing document list", body: strings.Replace(empty, `,"hits":[]`, "", 1), wantErr: "no document list"},
		{name: "rejects an inconsistent empty total", body: strings.Replace(valid, `"value":9`, `"value":0`, 1), wantErr: "more documents than its exact total"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(req *http.Request) (*http.Response, error) {
					requests++
					require.Equal(t, "/published-index/_search", req.URL.Path)
					assert.Equal(t, "false", req.URL.Query().Get("allow_partial_search_results"))
					var body map[string]any
					require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
					assert.NotContains(t, body, "pit")
					assert.Equal(t, float64(1), body["size"])
					assert.Equal(t, true, body["track_total_hits"])
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}}}
			params := &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Limit: 1}, NeedTotal: true,
			}

			result, err := connector.ExecuteQuery(t.Context(), "published-index", resource, params)
			assert.Equal(t, 1, requests)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.total, result.TotalCount)
			if tc.total != nil && *tc.total == 0 {
				require.Empty(t, result.Entries)
			} else {
				require.Len(t, result.Entries, 1)
				require.Equal(t, json.Number("9007199254740993"), result.Entries[0]["id"])
			}
		})
	}
}

func TestOpenSearchSearchEntryPointsRejectPartialShards(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}}}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *OpenSearchConnector) error
	}{
		{name: "structured without total", run: func(ctx context.Context, c *OpenSearchConnector) error {
			_, err := c.ExecuteQuery(ctx, "events", resource, &interfaces.ResourceDataQueryParams{})
			return err
		}},
		{name: "raw DSL", run: func(ctx context.Context, c *OpenSearchConnector) error {
			_, err := c.ExecuteRawQuery(ctx, &interfaces.Resource{SourceIdentifier: "events"}, map[string]any{"query": map[string]any{"match_all": map[string]any{}}}, nil)
			return err
		}},
		{name: "single metric aggregation", run: func(ctx context.Context, c *OpenSearchConnector) error {
			_, err := c.ExecuteQuery(ctx, "events", resource, &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "sum"},
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const body = `{"timed_out":false,"_shards":{"total":2,"successful":1,"failed":0},"hits":{"hits":[]},"aggregations":{}}`
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "/events/_search", req.URL.Path)
					assert.Equal(t, "false", req.URL.Query().Get("allow_partial_search_results"))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			require.NoError(t, err)
			require.ErrorContains(t, tc.run(t.Context(), &OpenSearchConnector{client: client, enabled: true}), "incomplete index search")
		})
	}
}

func TestOpenSearchRawQueryPreservesCallerOptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		query  map[string]any
		status int
	}{
		{name: "without fields", query: map[string]any{"sort": []string{"at"}, "search_after": []any{1704067200000}}, status: http.StatusOK},
		{name: "disabled stored fields", query: map[string]any{"stored_fields": "_none_"}, status: http.StatusOK},
		{name: "caller fields and wildcard", query: map[string]any{
			"fields":          []any{"title*", map[string]any{"field": "at", "format": "epoch_millis"}},
			"docvalue_fields": []string{"display*"},
		}, status: http.StatusOK},
		{name: "backend error", query: map[string]any{"query": map[string]any{"example": true}}, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := &interfaces.Resource{SourceIdentifier: "events", SchemaDefinition: []*interfaces.Property{
				{Name: "at", OriginalName: "at", Type: interfaces.DataType_Datetime, OriginalType: "date"},
			}}
			original, err := json.Marshal(tc.query)
			require.NoError(t, err)
			requests := 0
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(req *http.Request) (*http.Response, error) {
					requests++
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					assert.JSONEq(t, string(original), string(body))
					response := `{` + completeSearchMetadata + `,"hits":{"hits":[{"_id":"doc"}]}}`
					if tc.status == http.StatusBadRequest {
						response = `{"status":400,"error":{"type":"illegal_argument_exception","reason":"original query failed"}}`
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(response))}, nil
				}),
			})
			require.NoError(t, err)
			result, err := (&OpenSearchConnector{client: client, enabled: true}).ExecuteRawQuery(t.Context(), resource, tc.query, nil)
			assert.Equal(t, 1, requests)
			if tc.status == http.StatusBadRequest {
				require.ErrorContains(t, err, "original query failed")
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
		})
	}
}

func TestOpenSearchConnectorExecuteQueryDocValues(t *testing.T) {
	sortBy := func(field string) []*interfaces.SortField {
		return []*interfaces.SortField{{Field: field, Direction: "asc"}}
	}
	groupBy := func(field string) []*interfaces.GroupByItem {
		return []*interfaces.GroupByItem{{Property: field}}
	}
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{
			{Name: "search_code", OriginalName: "private_code", Type: interfaces.DataType_String, OriginalType: "keyword",
				Attributes: map[string]any{"index": true, "doc_values": false}, Filterable: new(true)},
			{Name: "sort_code", OriginalName: "sort_code", Type: interfaces.DataType_String, OriginalType: "keyword",
				Attributes: map[string]any{"index": false, "doc_values": true}, Filterable: new(true)},
			{Name: "title", OriginalName: "title", Type: interfaces.DataType_Text, OriginalType: "text",
				Attributes: map[string]any{"doc_values": false}, Filterable: new(true),
				Features: []interfaces.PropertyFeature{
					{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"doc_values": false}},
					{FeatureName: "lookup", FeatureType: interfaces.PropertyFeatureType_Keyword},
				}},
			{Name: "subtitle", OriginalName: "private_subtitle", Type: interfaces.DataType_Text, OriginalType: "text",
				Features: []interfaces.PropertyFeature{
					{FeatureName: "lookup", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"doc_values": true}},
				}},
			{Name: "caption", OriginalName: "private_caption", Type: interfaces.DataType_Text, OriginalType: "text",
				Features: []interfaces.PropertyFeature{{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword}}},
			{Name: "caption.raw", OriginalName: "private_caption.raw", Type: interfaces.DataType_String, OriginalType: "keyword",
				Attributes: map[string]any{"doc_values": false}},
			{Name: "title_lookup", OriginalName: "private_alias", Type: interfaces.DataType_String, OriginalType: "alias",
				Attributes: map[string]any{"path": "title.lookup"}},
			{Name: "title_raw", OriginalName: "private_raw_alias", Type: interfaces.DataType_String, OriginalType: "alias",
				Attributes: map[string]any{"path": "title.raw"}},
			{Name: "code_alias", OriginalName: "private_code_alias", Type: interfaces.DataType_String, OriginalType: "alias",
				Attributes: map[string]any{"path": "private_code"}},
		},
	}
	resource.SourceMetadata = map[string]any{"mapping": map[string]any{
		"title": map[string]any{"type": "text", "sub_fields": []any{
			map[string]any{"name": "raw", "type": "keyword", "attributes": map[string]any{"doc_values": true}},
			map[string]any{"name": "lookup", "type": "keyword", "attributes": map[string]any{"doc_values": false}},
		}},
		"private_subtitle": map[string]any{"type": "text", "sub_fields": []any{
			map[string]any{"name": "lookup", "type": "keyword", "attributes": map[string]any{"doc_values": false}},
		}},
	}}
	for _, tc := range []struct {
		name    string
		params  interfaces.ResourceDataQueryParams
		cursor  bool
		invalid string
		dsl     string
		mapping any
	}{
		{name: "sort indexed keyword", params: interfaces.ResourceDataQueryParams{Sort: sortBy("search_code")}, invalid: "search_code"},
		{name: "cursor sort indexed keyword", params: interfaces.ResourceDataQueryParams{Sort: sortBy("search_code")}, cursor: true, invalid: "search_code"},
		{name: "group by indexed keyword", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("search_code")}, invalid: "search_code"},
		{name: "count indexed keyword", params: interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "search_code", Aggr: "count"}}, invalid: "search_code"},
		{name: "group with count on indexed keyword", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("sort_code"), Aggregation: &interfaces.Aggregation{Property: "search_code", Aggr: "count"}}, invalid: "search_code"},
		{name: "exact distinct grouped by indexed keyword", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("search_code"), Aggregation: &interfaces.Aggregation{Property: "sort_code", Aggr: "count_distinct", AllowApproximate: new(false)}}, invalid: "search_code"},
		{name: "disabled native keyword subfield", params: interfaces.ResourceDataQueryParams{Sort: sortBy("subtitle")}, invalid: "subtitle"},
		{name: "group by alias to a disabled keyword subfield", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("title_lookup")}, invalid: "title_lookup"},
		{name: "cursor sort by alias to a disabled keyword subfield", params: interfaces.ResourceDataQueryParams{Sort: sortBy("title_lookup")}, cursor: true, invalid: "title_lookup"},
		{name: "disabled projected keyword field", params: interfaces.ResourceDataQueryParams{Sort: sortBy("caption")}, invalid: "caption", mapping: "invalid mapping"},
		{name: "alias to disabled keyword property", params: interfaces.ResourceDataQueryParams{Sort: sortBy("code_alias")}, invalid: "code_alias"},
		{name: "sort doc values only keyword using schema", params: interfaces.ResourceDataQueryParams{Sort: sortBy("sort_code")}, dsl: `"sort":[{"sort_code":{"order":"asc"}}]`, mapping: "invalid mapping"},
		{name: "group by doc values only keyword", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("sort_code")}, dsl: `"field":"sort_code"`},
		{name: "sort title by enabled keyword subfield", params: interfaces.ResourceDataQueryParams{Sort: sortBy("title")}, dsl: `"sort":[{"title.raw":{"order":"asc"}}]`},
		{name: "sort using alias to enabled keyword", params: interfaces.ResourceDataQueryParams{Sort: sortBy("title_raw")}, dsl: `"sort":[{"private_raw_alias":{"order":"asc"}}]`},
		{name: "group title by enabled keyword subfield", params: interfaces.ResourceDataQueryParams{GroupBy: groupBy("title")}, dsl: `"field":"title.raw"`},
		{name: "filter title by its first saved keyword subfield", params: interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title"}}, dsl: `"term":{"title.raw":"primary"}`},
		{name: "filter keyword with disabled doc values", params: interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "search_code"}}, dsl: `"term":{"private_code":"primary"}`},
		{name: "filter doc values only keyword", params: interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "sort_code"}}, dsl: `"term":{"sort_code":"primary"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client, err := newTestOpenSearchClient(t, osclient.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					requests++
					status := http.StatusOK
					var body string
					switch {
					case request.Method == http.MethodDelete:
						body = `{"succeeded":true,"num_freed":1}`
					case strings.HasSuffix(request.URL.Path, "/point_in_time"):
						body = `{"pit_id":"snapshot","_shards":{"total":1,"successful":1,"failed":0}}`
					case tc.invalid != "":
						status = http.StatusBadRequest
						body = `{"status":400,"error":{"type":"search_phase_execution_exception","reason":"private source diagnostic"}}`
					default:
						query, err := io.ReadAll(request.Body)
						require.NoError(t, err)
						assert.Contains(t, string(query), tc.dsl)
						body = `{` + completeSearchMetadata + `,"hits":{"hits":[{"_id":"doc","_source":{"sort_code":"primary"}}]}}`
						if len(tc.params.GroupBy) > 0 {
							body = groupedPage(`[{"key":{"0":"primary"},"doc_count":1}]`, `{"0":"primary"}`)
							if requests > 2 {
								body = groupedPage("[]", "")
							}
						}
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			queryResource := *resource
			if tc.mapping != nil {
				queryResource.SourceMetadata = map[string]any{"mapping": tc.mapping}
			}
			if cfg := tc.params.FilterCondCfg; cfg != nil {
				cfg.Operation, cfg.ValueFrom, cfg.Value = filter_condition.OperationEqual, interfaces.ValueFrom_Const, "primary"
				tc.params.ActualFilterCond, err = filter_condition.NewFilterCondition(t.Context(), cfg,
					map[string]*interfaces.Property{cfg.Field: findPropertyByName(cfg.Field, resource.SchemaDefinition)})
				require.NoError(t, err)
			}
			var result *interfaces.ResourceDataQueryResult
			if tc.cursor {
				var session interfaces.QueryPageSession
				session, err = connector.OpenIndexRead(t.Context(), "private-index", &queryResource, &tc.params, time.Minute)
				assert.Nil(t, session)
				if session != nil {
					t.Cleanup(func() { assert.NoError(t, session.Close()) })
				}
			} else {
				result, err = connector.ExecuteQuery(t.Context(), "private-index", &queryResource, &tc.params)
			}
			if tc.invalid != "" {
				assert.Nil(t, result)
				assert.Zero(t, requests, "reject before search or PIT creation")
				var condition *interfaces.ConditionBuildError
				require.ErrorAs(t, err, &condition)
				assert.Equal(t, fmt.Sprintf("field %q has doc values disabled", tc.invalid), condition.Error())
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			if len(tc.params.GroupBy) > 0 {
				assert.Equal(t, "primary", result.Entries[0][tc.params.GroupBy[0].Property])
				assert.Equal(t, 4, requests)
			} else {
				assert.Equal(t, "primary", result.Entries[0]["sort_code"])
				assert.Equal(t, 1, requests)
			}
		})
	}
}

func TestOpenSearchConnectorExecuteQueryPreservesBackendErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			body := `{"error":{"type":"illegal_argument_exception","reason":"Query vector has invalid dimension: 3. Dimension should be: 1024"}}`
			client, err := newTestOpenSearchClient(t, osclient.Config{Addresses: []string{"http://opensearch.test"}, DisableRetry: true, Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
				var query map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&query))
				assert.Equal(t, map[string]any{"knn": map[string]any{"embedding": map[string]any{"vector": []any{float64(0), float64(0), float64(0)}, "k": float64(10)}}}, query["query"])
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			require.NoError(t, err)
			cfg := &interfaces.FilterCondCfg{Field: "embedding", Operation: filter_condition.OperationKnnVector, Value: make([]float32, 3)}
			actual, err := filter_condition.NewFilterCondition(context.Background(), cfg, map[string]*interfaces.Property{"embedding": {Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector}})
			require.NoError(t, err)
			require.NotNil(t, actual)
			result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(context.Background(), "index", &interfaces.Resource{}, &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg, ActualFilterCond: actual})
			require.Error(t, err)
			assert.Nil(t, result)
			_, invalid := interfaces.RequestSideQueryError(err)
			assert.False(t, invalid, "backend errors without known index dimensions retain their original classification")
		})
	}
}

func TestOpenSearchConnectorExecuteQueryMultiMatchPhysicalFields(t *testing.T) {
	for _, tc := range []struct {
		name         string
		field        *interfaces.Property
		fields       []any
		wantPhysical string
	}{
		{name: "native pattern in a non-sole field list", field: &interfaces.Property{Name: "foo*", OriginalName: "foo*", Type: interfaces.DataType_Text}, fields: []any{"foo*", "body"}},
		{name: "native boost syntax", field: &interfaces.Property{Name: "foo^2", OriginalName: "foo^2", Type: interfaces.DataType_Text}, fields: []any{"foo^2"}},
		{name: "safe alias with a physical pattern", field: &interfaces.Property{Name: "published", OriginalName: "foo*", Type: interfaces.DataType_Text}, fields: []any{"published"}},
		{name: "safe alias with physical boost syntax", field: &interfaces.Property{Name: "published", OriginalName: "foo^2", Type: interfaces.DataType_Text}, fields: []any{"published"}},
		{name: "managed fulltext feature pattern", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "foo*"}}}, fields: []any{"published"}},
		{name: "managed fulltext feature boost syntax", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "foo^2"}}}, fields: []any{"published"}},
		{name: "empty bound fields", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_Text}, fields: []any{}},
		{name: "ordinary native field", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_Text}, fields: []any{"published"}, wantPhysical: "published"},
		{name: "ordinary physical alias", field: &interfaces.Property{Name: "published", OriginalName: "body.text", Type: interfaces.DataType_Text}, fields: []any{"published"}, wantPhysical: "body.text"},
		{name: "ordinary managed fulltext feature", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext}}}, fields: []any{"published"}, wantPhysical: "published.fulltext"},
		{name: "raw wildcard binds a concrete field", field: &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_Text}, fields: []any{"*"}, wantPhysical: "published"},
	} {
		for _, aggregate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aggregate=%v", tc.name, aggregate), func(t *testing.T) {
				requests := 0
				client, err := newTestOpenSearchClient(t, osclient.Config{Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
					Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
						requests++
						if tc.wantPhysical == "" {
							return nil, errors.New("invalid multi_match fields reached search")
						}
						assert.Equal(t, "/events/_search", request.URL.Path)
						var body map[string]any
						require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
						assert.Equal(t, map[string]any{"multi_match": map[string]any{
							"query": "example", "fields": []any{tc.wantPhysical}, "type": "phrase",
						}}, body["query"])
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{` + completeSearchMetadata + `,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]},"aggregations":{"__value":{"value":0}}}`))}, nil
					})})
				require.NoError(t, err)
				fields := map[string]*interfaces.Property{tc.field.Name: tc.field}
				schema := []*interfaces.Property{tc.field}
				if len(tc.fields) > 1 {
					fields["body"] = &interfaces.Property{Name: "body", OriginalName: "body", Type: interfaces.DataType_Text}
					schema = append(schema, fields["body"])
				}
				cfg := &interfaces.FilterCondCfg{Operation: filter_condition.OperationMultiMatch, ValueFrom: interfaces.ValueFrom_Const,
					Value: "example", RemainCfg: map[string]any{"fields": tc.fields, "match_type": "phrase"}}
				actual, err := filter_condition.NewFilterCondition(t.Context(), cfg, fields)
				require.NoError(t, err)
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg, ActualFilterCond: actual}
				if aggregate {
					schema = append(schema, &interfaces.Property{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer})
					params.Aggregation = &interfaces.Aggregation{Aggr: "count", Property: "id"}
				}
				result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(t.Context(), "events", &interfaces.Resource{SchemaDefinition: schema}, params)
				assert.Equal(t, tc.fields, cfg.RemainCfg["fields"], "binding must preserve the raw field list")
				if tc.wantPhysical == "" {
					var invalid *interfaces.ConditionBuildError
					require.ErrorAs(t, err, &invalid)
					assert.Nil(t, result)
					assert.Zero(t, requests, "invalid bound fields must fail before any search or mapping request")
					return
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, 1, requests)
			})
		}
	}
}

func TestOpenSearchConnectorExecuteQuerySumWithHitCountShortcut(t *testing.T) {
	client, err := newTestOpenSearchClient(t, osclient.Config{
		Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
		Transport: countRowsTransport(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"size":0,"query":{"match_all":{}},"aggs":{"total":{"sum":{"field":"amount"}}}}`, string(body))
			response := `{"timed_out":false,"terminated_early":true,"_shards":{"total":1,"successful":1,"skipped":0,"failed":0},"hits":{"total":{"value":6,"relation":"eq"},"hits":[]},"aggregations":{"total":{"value":1151.49}}}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
		}),
	})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
		{Name: "amount", OriginalName: "amount", Type: interfaces.DataType_Float},
	}}
	params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "amount", Aggr: "sum", Alias: "total"}}
	result, err := connector.ExecuteQuery(t.Context(), "orders", resource, params)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"total": json.Number("1151.49")}}, result.Entries)
}

func TestOpenSearchConnectorSingleAggregateSort(t *testing.T) {
	resource := &interfaces.Resource{
		Category:         interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}},
	}
	for _, mode := range []struct {
		name             string
		allowApproximate bool
		count            any
		responses        []string
	}{
		{name: "approximate", allowApproximate: true, count: json.Number("2"), responses: []string{
			`{` + completeSearchMetadata + `,"hits":{"hits":[]},"aggregations":{"total":{"value":2}}}`,
		}},
		{name: "exact", count: int64(2), responses: []string{
			`{"pit_id":"snapshot","_shards":{"total":1,"successful":1,"failed":0}}`,
			`{` + completeSearchMetadata + `,"aggregations":{"__distinct":{"buckets":[{"key":{"value":1},"doc_count":1},{"key":{"value":2},"doc_count":1}],"after_key":{"value":2}}}}`,
			`{` + completeSearchMetadata + `,"aggregations":{"__distinct":{"buckets":[]}}}`,
			`{"pits":[{"pit_id":"snapshot","successful":true}]}`,
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				field     *interfaces.SortField
				wantError string
			}{
				{name: "aggregate alias", field: &interfaces.SortField{Field: "total", Direction: interfaces.ASC_DIRECTION}},
				{name: "aggregate value reference", field: &interfaces.SortField{Field: "__value", Direction: interfaces.ASC_DIRECTION}},
				{name: "non-output field", field: &interfaces.SortField{Field: "id", Direction: interfaces.ASC_DIRECTION}, wantError: `sort field "id" is not a group or aggregate output`},
				{name: "nil sort item", wantError: "sort items must be objects"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					requests := 0
					client, err := newTestOpenSearchClient(t, osclient.Config{
						Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
						Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
							if strings.HasSuffix(request.URL.Path, "/_search") {
								var body map[string]any
								require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
								assert.NotContains(t, body, "sort")
							}
							require.Less(t, requests, len(mode.responses), "unexpected OpenSearch request")
							response := mode.responses[requests]
							requests++
							return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
						}),
					})
					require.NoError(t, err)
					params := &interfaces.ResourceDataQueryParams{
						Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count_distinct", Alias: "total", AllowApproximate: new(mode.allowApproximate)},
						Sort:        []*interfaces.SortField{tc.field},
					}
					result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(t.Context(), "orders", resource, params)
					if tc.wantError != "" {
						assert.Zero(t, requests)
						assert.Nil(t, result)
						var conditionErr *interfaces.ConditionBuildError
						require.ErrorAs(t, err, &conditionErr)
						assert.ErrorContains(t, conditionErr, tc.wantError)
						return
					}
					require.NoError(t, err)
					assert.Equal(t, []map[string]any{{"total": mode.count}}, result.Entries)
					assert.Equal(t, mode.allowApproximate, result.IsApproximate)
					assert.False(t, result.IsSorted)
					assert.Equal(t, len(mode.responses), requests)
				})
			}
		})
	}
}

func TestOpenSearchConnectorExecuteQueryHavingPaths(t *testing.T) {
	if !testutil.RunInTimeZone(t, "UTC") {
		return
	}
	t.Run("decimal aggregation selects scaled HAVING without changing count or AVG", func(t *testing.T) {
		for _, operation := range []string{"sum", "min", "max", "avg", "count", "count_distinct"} {
			for _, countOnly := range []bool{false, true} {
				client, err := newTestOpenSearchClient(t, osclient.Config{Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
					Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
						var query map[string]any
						require.NoError(t, json.NewDecoder(request.Body).Decode(&query))
						parent := query["aggs"].(map[string]any)[singleHavingGroup].(map[string]any)
						selector := parent["aggs"].(map[string]any)["having_filter"].(map[string]any)["bucket_selector"].(map[string]any)
						script := selector["script"].(map[string]any)
						if !countOnly && (operation == "sum" || operation == "min" || operation == "max") {
							assert.Contains(t, script["source"], "setScale(params.scale, RoundingMode.HALF_UP)")
							assert.Equal(t, float64(2), script["params"].(map[string]any)["scale"])
							assert.Equal(t, "0.3", script["params"].(map[string]any)["value"])
						} else {
							assert.Equal(t, "params.metric > params.value", script["source"])
							assert.Equal(t, map[string]any{"value": float64(0.3)}, script["params"])
						}
						if !countOnly && operation == "sum" {
							assert.Equal(t, map[string]any{"sum": map[string]any{"field": "amount"}}, parent["aggs"].(map[string]any)["total"])
							assert.Equal(t, "insert_zeros", selector["gap_policy"])
						} else {
							assert.NotContains(t, selector, "gap_policy")
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{` + completeSearchMetadata + `,"aggregations":{"__vega_single_group":{"buckets":{}}}}`))}, nil
					}),
				})
				require.NoError(t, err)
				resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "amount", OriginalName: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"scale": 2}}}}
				params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "amount", Aggr: operation, Alias: "total"}, Having: &interfaces.HavingClause{Field: "total", Operation: ">", Value: json.Number("0.30")}}
				if countOnly {
					params.Having.Field = "count(*)"
				}
				result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(context.Background(), "events", resource, params)
				require.NoError(t, err)
				assert.Empty(t, result.Entries)
			}
		}
	})
	for _, countOnly := range []bool{false, true} {
		for _, retained := range []bool{false, true} {
			requests := 0
			client, err := newTestOpenSearchClient(t, osclient.Config{Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					requests++
					var query map[string]any
					require.NoError(t, json.NewDecoder(request.Body).Decode(&query))
					parent := query["aggs"].(map[string]any)[singleHavingGroup].(map[string]any)
					assert.Equal(t, map[string]any{"filters": map[string]any{"all": map[string]any{"match_all": map[string]any{}}}}, parent["filters"])
					selector := parent["aggs"].(map[string]any)["having_filter"].(map[string]any)["bucket_selector"].(map[string]any)
					metric := "min_created"
					if countOnly {
						metric = "_count"
					}
					assert.Equal(t, map[string]any{"metric": metric}, selector["buckets_path"])
					buckets := map[string]any{}
					if retained {
						buckets["all"] = map[string]any{"doc_count": 3, "min_created": map[string]any{"value": 1792339200000}}
					}
					data, err := json.Marshal(map[string]any{singleHavingGroup: map[string]any{"buckets": buckets}})
					require.NoError(t, err)
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{` + completeSearchMetadata + `,"aggregations":` + string(data) + `}`))}, nil
				})})
			require.NoError(t, err)
			resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "created", OriginalName: "created", Type: interfaces.DataType_Datetime}}}
			params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "min", Alias: "min_created"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-10-19T00:00:00Z"}}
			if countOnly {
				params.Aggregation = nil
				params.Having = &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 2}
			}
			result, err := (&OpenSearchConnector{client: client}).ExecuteQuery(context.Background(), "events", resource, params)
			require.NoError(t, err)
			if retained {
				require.Len(t, result.Entries, 1)
				if countOnly {
					assert.Equal(t, json.Number("3"), result.Entries[0]["__value"])
				} else {
					value, ok := result.Entries[0]["min_created"].(common.MillisTime)
					require.True(t, ok)
					assert.Equal(t, "2026-10-18T16:00:00Z", value.Format(time.RFC3339Nano))
				}
			} else {
				assert.Empty(t, result.Entries)
			}
			assert.Equal(t, 1, requests)
		}
	}
}
