// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package opensearch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenSearchConnectorCreateIndex(t *testing.T) {
	for _, tc := range []struct {
		indexName     string
		strictMapping bool
	}{
		{indexName: "vega-dataset-test"},
		{indexName: "vega-build-test", strictMapping: true},
	} {
		t.Run(tc.indexName, func(t *testing.T) {
			calls := 0
			client, err := newTestOpenSearchClient(t, opensearch.Config{Transport: datasetTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				assert.Equal(t, "/"+tc.indexName, r.URL.Path)
				status, body := http.StatusNotFound, ""
				if r.Method == http.MethodPut {
					var config map[string]any
					require.NoError(t, json.NewDecoder(r.Body).Decode(&config))
					assert.Equal(t, map[string]any{"knn": true}, config["settings"].(map[string]any)["index"])
					mapping := config["mappings"].(map[string]any)
					assert.Equal(t, map[string]any{"resource_id": "resource"}, mapping["_meta"])
					if tc.strictMapping {
						assert.Equal(t, "strict", mapping["dynamic"])
					} else {
						assert.NotContains(t, mapping, "dynamic")
					}
					status, body = http.StatusOK, `{"acknowledged":true}`
				} else {
					assert.Equal(t, http.MethodHead, r.Method)
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			require.NoError(t, err)
			err = (&OpenSearchConnector{client: client}).CreateIndex(context.Background(), tc.indexName,
				map[string]any{"title": map[string]any{"type": "keyword"}}, map[string]string{"resource_id": "resource"}, tc.strictMapping)
			require.NoError(t, err)
			assert.Equal(t, 2, calls)
		})
	}
}

func TestUpdateIndexOnlyUpdatesMapping(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/dataset-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/dataset-1/_mapping":
			var body struct {
				Properties map[string]any `json:"properties"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"type": "object"}, body.Properties["legacy_payload"])
			assert.Equal(t, map[string]any{"type": "object", "enabled": false}, body.Properties["new_payload"])
			_, err := w.Write([]byte(`{"acknowledged":true}`))
			require.NoError(t, err)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newTestOpenSearchClient(t, opensearch.Config{Addresses: []string{server.URL}})
	require.NoError(t, err)
	connector := &OpenSearchConnector{client: client}

	err = connector.UpdateIndex(context.Background(), "dataset-1", map[string]any{
		"content_vector": map[string]any{"type": "knn_vector", "dimension": 3},
		"legacy_payload": map[string]any{"type": "object"},
		"new_payload":    map[string]any{"type": "object", "enabled": false},
	})

	require.NoError(t, err)
	assert.Equal(t, []string{
		"HEAD /dataset-1",
		"PUT /dataset-1/_mapping",
	}, requests)
}

func TestUpdateIndexUsesSuppliedDateFormats(t *testing.T) {
	properties := map[string]any{
		"legacy_day": map[string]any{"type": "date"},
		"created_at": map[string]any{"type": "date", "format": "strict_date_time"},
	}
	var requests []string
	client, err := newTestOpenSearchClient(t, opensearch.Config{Transport: datasetTransport(func(r *http.Request) (*http.Response, error) {
		request := r.Method + " " + r.URL.Path
		requests = append(requests, request)
		body := ""
		switch request {
		case "HEAD /dataset-1":
		case "PUT /dataset-1/_mapping":
			var mapping struct {
				Properties map[string]any `json:"properties"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&mapping))
			assert.Equal(t, properties, mapping.Properties)
			body = `{"acknowledged":true}`
		default:
			t.Fatalf("unexpected request: %s", request)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})})
	require.NoError(t, err)
	require.NoError(t, (&OpenSearchConnector{client: client}).UpdateIndex(t.Context(), "dataset-1", properties))
	assert.Equal(t, []string{"HEAD /dataset-1", "PUT /dataset-1/_mapping"}, requests)
}

func TestUpdateIndexPreservesExistingVectorMethod(t *testing.T) {
	const oldMethod = `{"name":"hnsw","engine":"lucene","parameters":{"ef_construction":256}}`
	const newMethod = `{"name":"hnsw","engine":"lucene","space_type":"cosinesimil","parameters":{"ef_construction":256,"m":48}}`
	properties := map[string]any{
		"existing_vector": map[string]any{"type": "knn_vector", "dimension": 3, "method": json.RawMessage(newMethod)},
		"new_vector":      map[string]any{"type": "knn_vector", "dimension": 4, "method": json.RawMessage(newMethod)},
	}
	var requests []string
	client, err := newTestOpenSearchClient(t, opensearch.Config{Transport: datasetTransport(func(r *http.Request) (*http.Response, error) {
		request := r.Method + " " + r.URL.Path
		requests = append(requests, request)
		var body string
		switch request {
		case "HEAD /dataset-1":
		case "GET /dataset-1/_mapping":
			body = `{"dataset-1":{"mappings":{"properties":{"existing_vector":{"type":"knn_vector","dimension":3,"method":` + oldMethod + `}}}}}`
		case "PUT /dataset-1/_mapping":
			var mapping struct {
				Properties map[string]struct {
					Dimension int             `json:"dimension"`
					Method    json.RawMessage `json:"method"`
				} `json:"properties"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&mapping))
			assert.JSONEq(t, oldMethod, string(mapping.Properties["existing_vector"].Method))
			assert.JSONEq(t, newMethod, string(mapping.Properties["new_vector"].Method))
			assert.Equal(t, 3, mapping.Properties["existing_vector"].Dimension)
			assert.Equal(t, 4, mapping.Properties["new_vector"].Dimension)
			body = `{"acknowledged":true}`
		default:
			t.Fatalf("unexpected request: %s", request)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})})
	require.NoError(t, err)
	require.NoError(t, (&OpenSearchConnector{client: client}).UpdateIndex(t.Context(), "dataset-1", properties))
	assert.Equal(t, []string{"HEAD /dataset-1", "GET /dataset-1/_mapping", "PUT /dataset-1/_mapping"}, requests)
	assert.Equal(t, json.RawMessage(newMethod), properties["existing_vector"].(map[string]any)["method"])
}
