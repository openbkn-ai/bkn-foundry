// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package opensearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

func TestOpenSearchConnectorGetMetadata(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withFlavor bool
	}{
		{name: "standard fields"},
		{name: "optional build flavor", withFlavor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := map[string]any{
				"number": "2.18.0", "distribution": "opensearch", "build_type": "tar",
				"build_hash": "abc123", "build_date": "2024-10-29", "build_snapshot": false,
				"lucene_version": "9.12.0", "minimum_wire_compatibility_version": "7.10.0",
				"minimum_index_compatibility_version": "7.0.0",
			}
			info := map[string]any{
				"name": "node-1", "cluster_name": "search", "cluster_uuid": "test-uuid",
				"version": version, "tagline": "test cluster",
			}
			want := map[string]any{
				"name": "node-1", "cluster_name": "search", "cluster_uuid": "test-uuid", "tagline": "test cluster",
				"version_number": "2.18.0", "version_distribution": "opensearch",
				"build_type": "tar", "build_hash": "abc123", "build_date": "2024-10-29", "build_snapshot": false,
				"lucene_version": "9.12.0", "minimum_wire_compatibility_version": "7.10.0",
				"minimum_index_compatibility_version": "7.0.0",
			}
			if tc.withFlavor {
				version["build_flavor"] = "default"
				want["build_flavor"] = "default"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(info))
			}))
			t.Cleanup(server.Close)
			client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
			require.NoError(t, err)
			got, err := (&OpenSearchConnector{client: client}).GetMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestPropertyUnmarshalJSON(t *testing.T) {
	t.Run("keeps dynamic attributes and nested fields", func(t *testing.T) {
		var prop Property

		err := jsoncodec.Unmarshal([]byte(`{
			"type": "text",
			"index": false,
			"analyzer": "ik_max_word",
			"meta": {"description": "商品标题"},
			"numeric_metadata": 9007199254740993,
			"fields": {
				"keyword": {"type": "keyword", "ignore_above": 256}
			},
			"properties": {
				"title": {"type": "keyword"}
			}
		}`), &prop)

		require.NoError(t, err)
		assert.Equal(t, "text", prop.Type)
		assert.Equal(t, false, prop.Attributes["index"])
		assert.Equal(t, "ik_max_word", prop.Attributes["analyzer"])
		assert.Equal(t, map[string]any{"description": "商品标题"}, prop.Attributes["meta"])
		assert.Equal(t, json.Number("9007199254740993"), prop.Attributes["numeric_metadata"])
		out := map[string]interfaces.IndexFieldMeta{}
		parseProperties("", map[string]Property{"title": prop}, out)
		assert.Equal(t, "商品标题", out["title"].Description)
		assert.Equal(t, false, out["title"].Attributes["index"])
		assert.Equal(t, "ik_max_word", out["title"].Attributes["analyzer"])
		require.NotNil(t, out["title"].Filterable)
		assert.False(t, *out["title"].Filterable, "父字段不能借助 keyword 子字段开放过滤")
		encoded, err := jsoncodec.Marshal(out["title"])
		require.NoError(t, err)
		var metadata map[string]any
		require.NoError(t, jsoncodec.Unmarshal(encoded, &metadata))
		assert.NotContains(t, metadata, "analyzer")
		assert.NotContains(t, metadata, "searchable")
		attributes, ok := metadata["attributes"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, false, attributes["index"])
		assert.Equal(t, "ik_max_word", attributes["analyzer"])
		require.Contains(t, prop.Fields, "keyword")
		assert.Equal(t, "keyword", prop.Fields["keyword"].Type)
		assert.Equal(t, json.Number("256"), prop.Fields["keyword"].Attributes["ignore_above"])
		require.Contains(t, prop.Properties, "title")
		assert.Equal(t, "keyword", prop.Properties["title"].Type)
	})

	t.Run("returns json error", func(t *testing.T) {
		var prop Property

		err := prop.UnmarshalJSON([]byte(`{`))

		require.Error(t, err)
	})
}

func TestParseProperties(t *testing.T) {
	t.Run("flattens object fields and keeps sub fields", func(t *testing.T) {
		out := map[string]interfaces.IndexFieldMeta{}
		parseProperties("", map[string]Property{
			"description": {
				Type: "text",
				Attributes: map[string]any{
					"analyzer": "ik_max_word",
					"meta":     map[string]any{"description": "商品标题", "owner": "catalog-team"},
				},
				Fields: map[string]Property{
					"keyword": {Type: "keyword", Attributes: map[string]any{"ignore_above": 256}},
				},
			},
			"profile": {
				Type: "object",
				Properties: map[string]Property{
					"age": {Type: "integer", Attributes: map[string]any{"doc_values": true}},
				},
			},
			"not_searchable": {
				Type:       "keyword",
				Attributes: map[string]any{"index": false},
			},
			"ignored": {},
		}, out)

		require.Contains(t, out, "description")
		assert.Equal(t, "description", out["description"].Name)
		assert.Equal(t, "商品标题", out["description"].Description)
		assert.Equal(t, "text", out["description"].Type)
		assert.Equal(t, "ik_max_word", out["description"].Attributes["analyzer"])
		assert.NotContains(t, out["description"].Attributes, "index")
		require.Len(t, out["description"].SubFields, 1)
		assert.Equal(t, "keyword", out["description"].SubFields[0].Name)
		assert.Equal(t, "keyword", out["description"].SubFields[0].Type)
		require.Contains(t, out, "profile.age")
		assert.Equal(t, "integer", out["profile.age"].Type)
		assert.Equal(t, false, out["not_searchable"].Attributes["index"])
		assert.NotContains(t, out, "profile")
		assert.NotContains(t, out, "ignored")
	})
	t.Run("uses index and doc values for main and child fields", func(t *testing.T) {
		out := map[string]interfaces.IndexFieldMeta{}
		parseProperties("", map[string]Property{
			"text_only": {Type: "text", Attributes: map[string]any{"index": false}},
			"no_paths":  {Type: "keyword", Attributes: map[string]any{"index": false, "doc_values": false}},
			"doc_only":  {Type: "long", Attributes: map[string]any{"index": false}},
			"child_only": {Type: "text", Attributes: map[string]any{"index": false}, Fields: map[string]Property{
				"raw": {Type: "keyword", Attributes: map[string]any{"index": false}},
			}},
		}, out)
		for name, want := range map[string]bool{"text_only": false, "no_paths": false, "doc_only": true, "child_only": false} {
			require.NotNil(t, out[name].Filterable, name)
			assert.Equal(t, want, *out[name].Filterable, name)
			assert.Equal(t, false, out[name].Attributes["index"], name)
		}
		require.Len(t, out["child_only"].SubFields, 1)
		child := out["child_only"].SubFields[0]
		assert.Equal(t, "raw", child.Name)
		assert.Equal(t, false, child.Attributes["index"])
		assert.True(t, (&OpenSearchConnector{}).IsFilterable(&interfaces.IndexFieldMeta{
			Name: "child_only.raw", Type: child.Type, Attributes: child.Attributes,
		}))
	})

}

func TestDescriptionFromFieldMeta(t *testing.T) {
	assert.Equal(t, "字段说明", descriptionFromFieldMeta(map[string]any{
		"meta": map[string]any{"description": "字段说明"},
	}))
	assert.Empty(t, descriptionFromFieldMeta(map[string]any{"meta": map[string]any{"description": 1}}))
	assert.Empty(t, descriptionFromFieldMeta(map[string]any{"meta": "invalid"}))
}

func TestFetchMappingsExtractsMappingMeta(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/products/_mapping", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"products": {
				"mappings": {
					"_meta": {"description": "产品索引", "version": "1.0", "owner": {"team": "search"}},
					"properties": {
						"title": {"type": "text"},
						"payload": {"properties": {"n": {"type": "long"}}},
						"disabled": {"type": "object", "enabled": false}
					}
				}
			}
		}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	index := &interfaces.IndexMeta{Name: "products", Description: "索引描述", MappingMeta: map[string]any{"old": true}}

	require.NoError(t, connector.fetchMappings(context.Background(), index))
	assert.Equal(t, "索引描述", index.Description)
	assert.Equal(t, map[string]any{
		"description": "产品索引",
		"version":     "1.0",
		"owner":       map[string]any{"team": "search"},
	}, index.MappingMeta)
	assert.Len(t, index.Mapping, 2)
	assert.Contains(t, index.Mapping, "title")
	assert.Contains(t, index.Mapping, "payload.n")
	assert.Equal(t, []string{"disabled", "payload"}, index.ObjectFields)
}

func TestOpenSearchConnectorGetIndexMeta(t *testing.T) {
	for _, index := range []*interfaces.IndexMeta{nil, {}} {
		err := (&OpenSearchConnector{}).GetIndexMeta(context.Background(), index)
		require.ErrorContains(t, err, "invalid index metadata")
	}
	for _, pattern := range []string{"products-alias", "products-a,products-b"} {
		t.Run("uses resolved index for pattern "+pattern, func(t *testing.T) {
			calls := map[string]int{}
			client, err := newTestOpenSearchClient(t, opensearch.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					calls[request.URL.Path]++
					var body string
					switch request.URL.Path {
					case "/products/_mapping":
						body = `{"products":{"mappings":{"properties":{"title":{"type":"keyword"}}}}}`
					case "/products/_settings":
						assert.Equal(t, "true", request.URL.Query().Get("flat_settings"))
						body = `{
							"products":{"settings":{
								"index.number_of_shards":"1",
								"index.creation_date":"1772682337114",
								"index.version.created":"136287827",
								"index.routing_path":["tenant","day"],
								"index.analysis.analyzer.keyword_lower.type":"custom",
								"index.analysis.analyzer.keyword_lower.tokenizer":"keyword",
								"index.analysis.analyzer.keyword_lower.filter":["lowercase"],
								"index.plugin_x.custom":"unmodeled"
							}},
							"other":{"settings":{"index.number_of_shards":"2","index.plugin_x.other":"ignored"}}
						}`
					default:
						t.Fatalf("unexpected request: %s", request.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client, Config: &opensearchConfig{IndexPatterns: []string{pattern}}}
			index := &interfaces.IndexMeta{Name: "products", Properties: map[string]any{"docs.count": "3"}, CreationTime: 123}
			require.NoError(t, connector.GetIndexMeta(context.Background(), index))
			assert.Equal(t, map[string]int{"/products/_mapping": 1, "/products/_settings": 1}, calls)
			assert.Equal(t, int64(123), index.CreationTime)
			assert.Equal(t, map[string]any{
				"docs.count": "3", "index.number_of_shards": "1", "index.creation_date": "1772682337114",
				"index.version.created": "136287827", "index.routing_path": []any{"tenant", "day"},
				"index.analysis.analyzer.keyword_lower.type":      "custom",
				"index.analysis.analyzer.keyword_lower.tokenizer": "keyword",
				"index.analysis.analyzer.keyword_lower.filter":    []any{"lowercase"},
				"index.plugin_x.custom":                           "unmodeled",
			}, index.Properties)
			assert.Contains(t, index.Mapping, "title")
		})
	}
}

func TestOpenSearchConnectorValidateIndexScope(t *testing.T) {
	connector := &OpenSearchConnector{
		Config: &opensearchConfig{IndexPatterns: []string{"catalog-*", "metric-*"}},
	}

	require.NoError(t, connector.validateIndexScope("metric-cpu"))
}

func TestFetchMappingsDefaultsMissingMappingMetaToEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"products":{"mappings":{"properties":{}}}}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	index := &interfaces.IndexMeta{Name: "products", Description: "索引描述", MappingMeta: map[string]any{"old": true}, ObjectFields: []string{"removed"}}

	require.NoError(t, connector.fetchMappings(context.Background(), index))
	assert.Equal(t, "索引描述", index.Description)
	assert.Empty(t, index.MappingMeta)
	assert.Empty(t, index.ObjectFields)
}

func TestFetchMappingsRejectsMalformedResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "invalid JSON", body: "{"},
		{name: "non-string alias path", body: `{"products":{"mappings":{"properties":{"age":{"type":"long"},"bad_alias":{"type":"alias","path":42}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, tc.body)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
			require.NoError(t, err)
			connector := &OpenSearchConnector{client: client}
			err = connector.fetchMappings(t.Context(), &interfaces.IndexMeta{Name: "products"})
			require.ErrorIs(t, err, opensearch.ErrJSONUnmarshalBody)
		})
	}
}

func TestCollectSubFields(t *testing.T) {
	t.Run("returns nil for empty fields", func(t *testing.T) {
		assert.Nil(t, collectSubFields(Property{}))
	})

	t.Run("sorts sub fields by name", func(t *testing.T) {
		got := collectSubFields(Property{
			Fields: map[string]Property{
				"z": {Type: "keyword"},
				"a": {Type: "text"},
			},
		})

		require.Len(t, got, 2)
		assert.Equal(t, "a", got[0].Name)
		assert.Equal(t, "z", got[1].Name)
	})
}

type countRowsTransport func(*http.Request) (*http.Response, error)

func (transport countRowsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestOpenSearchConnectorCountRows(t *testing.T) {
	for _, tt := range []struct {
		name, body   string
		status       int
		count        int64
		index        *interfaces.IndexMeta
		transportErr error
		wantError    bool
		noRequest    bool
	}{
		{name: "count", body: `{"count":42,"_shards":{"total":1,"successful":1,"failed":0}}`, count: 42},
		{name: "empty", body: `{"count":0,"_shards":{"total":1,"successful":1,"failed":0}}`},
		{name: "large count", body: `{"count":9007199254740993,"_shards":{"total":1,"successful":1,"failed":0}}`, count: 9007199254740993},
		{name: "http error", status: 403, body: `{"error":"private source details"}`, wantError: true},
		{name: "transport error", transportErr: context.DeadlineExceeded, wantError: true},
		{name: "failed shard", body: `{"count":4,"_shards":{"total":2,"successful":1,"failed":1}}`, wantError: true},
		{name: "unavailable shard", body: `{"count":4,"_shards":{"total":2,"successful":1,"failed":0}}`, wantError: true},
		{name: "negative count", body: `{"count":-1,"_shards":{"total":1,"successful":1,"failed":0}}`, wantError: true},
		{name: "missing shards", body: `{"count":42}`, wantError: true},
		{name: "invalid json", body: `{`, wantError: true},
		{name: "nil index", noRequest: true, wantError: true},
		{name: "empty name", index: &interfaces.IndexMeta{}, noRequest: true, wantError: true},
		{name: "outside scope", index: &interfaces.IndexMeta{Name: "other"}, noRequest: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			client, err := newTestOpenSearchClient(t, opensearch.Config{
				Addresses: []string{"http://opensearch.test"}, DisableRetry: true,
				Transport: countRowsTransport(func(request *http.Request) (*http.Response, error) {
					calls++
					assert.Equal(t, "/products/_count", request.URL.Path)
					if tt.transportErr != nil {
						return nil, tt.transportErr
					}
					status := tt.status
					if status == 0 {
						status = http.StatusOK
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
				}),
			})
			require.NoError(t, err)
			var connector interfaces.IndexConnector = &OpenSearchConnector{client: client, Config: &opensearchConfig{IndexPatterns: []string{"products"}}}
			index := tt.index
			if index == nil && tt.name != "nil index" {
				index = &interfaces.IndexMeta{Name: "products"}
			}
			count, err := connector.CountRows(context.Background(), index)
			if tt.wantError {
				require.Error(t, err)
				assert.Zero(t, count)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.count, count)
			}
			if tt.transportErr != nil {
				assert.True(t, errors.Is(err, tt.transportErr))
			}
			if tt.status == 403 {
				assert.NotContains(t, err.Error(), "private source details")
			}
			if tt.noRequest {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}
		})
	}
}

func TestFetchMappingsResolvesAliasTypes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"products":{"mappings":{"properties":{
			"age":{"type":"long"},
			"created":{"type":"date"},
			"profile":{"properties":{"name":{"type":"text","fields":{"raw":{"type":"keyword"}}}}},
			"age_alias":{"type":"alias","path":"age"},
			"date_alias":{"type":"alias","path":"created"},
			"name_alias":{"type":"alias","path":"profile.name.raw"},
			"missing_alias":{"type":"alias","path":"missing"},
			"cycle_alias":{"type":"alias","path":"cycle_alias"},
			"chain_alias":{"type":"alias","path":"age_alias"},
			"object_alias":{"type":"alias","path":"profile"}
		}}}}`))
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}
	index := &interfaces.IndexMeta{Name: "products"}

	require.NoError(t, connector.fetchMappings(t.Context(), index))
	for name, want := range map[string]string{
		"age_alias": "long", "date_alias": "date", "name_alias": "keyword",
		"missing_alias": "", "cycle_alias": "", "chain_alias": "", "object_alias": "",
	} {
		t.Run(name, func(t *testing.T) {
			field := index.Mapping[name]
			assert.Equal(t, "alias", field.Type)
			assert.Equal(t, want, field.ResolvedType)
			assert.Contains(t, field.Attributes, "path")
			encoded, err := jsoncodec.Marshal(field)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "ResolvedType")
		})
	}
	for _, name := range []string{"age_alias", "date_alias"} {
		property := &interfaces.Property{Name: name, Type: connector.MapType(index.Mapping[name].ResolvedType)}
		cfg := &interfaces.FilterCondCfg{Field: name, ValueFrom: interfaces.ValueFrom_Const, Value: []any{1, 10}}
		condition, err := (&filter_condition.RangeCond{}).New(t.Context(), cfg,
			map[string]*interfaces.Property{name: property})
		require.NoError(t, err, name)
		assert.NotNil(t, condition, name)
	}
}

func TestResolveIndexAliasTypes(t *testing.T) {
	fields := map[string]interfaces.IndexFieldMeta{
		"blocked":  {Name: "blocked", Type: "keyword", Attributes: map[string]any{"index": false, "doc_values": false}},
		"doc_only": {Name: "doc_only", Type: "long", Attributes: map[string]any{"index": false}},
		"title": {Name: "title", Type: "text", Attributes: map[string]any{"index": false}, SubFields: []interfaces.IndexSubFieldMeta{
			{Name: "blocked", Type: "keyword", Attributes: map[string]any{"index": false, "doc_values": false}},
			{Name: "doc_only", Type: "keyword", Attributes: map[string]any{"index": false}},
		}},
	}
	aliases := map[string]string{"blocked_alias": "blocked", "doc_alias": "doc_only", "blocked_child_alias": "title.blocked", "doc_child_alias": "title.doc_only", "main_alias": "title"}
	for name, target := range aliases {
		fields[name] = interfaces.IndexFieldMeta{Name: name, Type: "alias", Attributes: map[string]any{"path": target}}
	}
	resolveIndexAliasTypes(fields)
	for name, want := range map[string]bool{"blocked_alias": false, "doc_alias": true, "blocked_child_alias": false, "doc_child_alias": true, "main_alias": false} {
		field := fields[name]
		require.NotNil(t, field.Filterable, name)
		assert.Equal(t, want, *field.Filterable, name)
		assert.Equal(t, map[string]any{"path": aliases[name]}, field.Attributes)
		assert.Equal(t, "alias", field.Type)
	}
}
