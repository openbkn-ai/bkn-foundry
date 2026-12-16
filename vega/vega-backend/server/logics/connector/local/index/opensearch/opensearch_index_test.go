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
