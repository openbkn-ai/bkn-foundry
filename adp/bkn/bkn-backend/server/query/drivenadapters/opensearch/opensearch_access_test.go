// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/opensearch-project/opensearch-go/v5"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

var (
	testCtx = i18n.WithLanguage(context.Background(), i18n.DefaultLanguage)
)

// mockTransport simulates OpenSearch HTTP responses.
type mockTransport struct {
	roundTripFunc func(*http.Request) (*http.Response, error)
}

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if m.roundTripFunc != nil {
		return m.roundTripFunc(req)
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}, nil
}

func MockNewOpenSearchAccess(t *testing.T, appSetting *common.AppSetting, transport *mockTransport) (*openSearchAccess, *mockTransport) {
	if transport == nil {
		transport = &mockTransport{}
	}

	t.Helper()
	t.Setenv("OPENSEARCH_GO_ROUTER", "false")
	client, err := opensearchapi.NewClient(opensearchapi.Config{Client: opensearch.Config{Transport: transport, DisableRetry: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	osa := &openSearchAccess{
		appSetting: appSetting,
		client:     client,
	}

	return osa, transport
}

func TestSearchAndCountRejectPartialShardResults(t *testing.T) {
	const shards = `"_shards":{"total":2,"successful":1,"skipped":0,"failed":1,"failures":[{"shard":1,"index":"test-index","reason":{"type":"no_shard_available_action_exception","reason":"shard unavailable"}}]}`
	access, _ := MockNewOpenSearchAccess(t, &common.AppSetting{}, &mockTransport{
		roundTripFunc: func(req *http.Request) (*http.Response, error) {
			body := `{"took":1,"timed_out":false,"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_source":{"name":"document"}}]},` + shards + "}"
			if strings.HasSuffix(req.URL.Path, "/_count") {
				body = `{"count":1,` + shards + "}"
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		},
	})
	query := map[string]any{"query": map[string]any{"match_all": map[string]any{}}}

	t.Run("search", func(t *testing.T) {
		hits, err := access.SearchData(testCtx, "test-index", query)
		if partial, ok := errors.AsType[*opensearchapi.PartialSearchError](err); hits != nil || !ok || partial.FailedShards != 1 {
			t.Fatalf("expected a partial shard error and no hits, got hits=%v err=%v", hits, err)
		}
	})
	t.Run("count", func(t *testing.T) {
		result, err := access.Count(testCtx, "test-index", query)
		if partial, ok := errors.AsType[*opensearchapi.PartialSearchError](err); result != nil || !ok || partial.FailedShards != 1 {
			t.Fatalf("expected a partial shard error and no count, got result=%s err=%v", result, err)
		}
	})
}

func Test_openSearchAccess_CreateIndex(t *testing.T) {
	Convey("test CreateIndex\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "PUT")
				So(req.URL.Path, ShouldContainSubstring, "test-index")

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"acknowledged": true}`)),
				}, nil
			},
		})

		indexBody := map[string]any{
			"settings": map[string]any{
				"number_of_shards": 1,
			},
		}

		Convey("CreateIndex Success \n", func() {
			err := osa.CreateIndex(testCtx, "test-index", indexBody)
			So(err, ShouldBeNil)
		})

		Convey("CreateIndex Failed - marshal error\n", func() {
			invalidBody := make(chan int)
			err := osa.CreateIndex(testCtx, "test-index", invalidBody)
			So(err, ShouldNotBeNil)
		})

		Convey("CreateIndex Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa2.CreateIndex(testCtx, "test-index", indexBody)
			So(err, ShouldNotBeNil)
		})

		Convey("CreateIndex Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			err := osa3.CreateIndex(testCtx, "test-index", indexBody)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_IndexExists(t *testing.T) {
	Convey("test IndexExists\n", t, func() {
		appSetting := &common.AppSetting{}

		Convey("IndexExists Success - exists\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					So(req.Method, ShouldEqual, "HEAD")
					So(req.URL.Path, ShouldContainSubstring, "test-index")

					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				},
			})

			exists, err := osa.IndexExists(testCtx, "test-index")
			So(err, ShouldBeNil)
			So(exists, ShouldBeTrue)
		})

		Convey("IndexExists Success - not exists\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 404,
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				},
			})

			exists, err := osa.IndexExists(testCtx, "test-index")
			So(err, ShouldBeNil)
			So(exists, ShouldBeFalse)
		})

		Convey("IndexExists Failed - HTTP error\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			exists, err := osa.IndexExists(testCtx, "test-index")
			So(exists, ShouldBeFalse)
			So(err, ShouldNotBeNil)
		})

		Convey("IndexExists Failed - other status code\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 500,
						Body:       io.NopCloser(strings.NewReader(`{"error": "internal error"}`)),
					}, nil
				},
			})

			exists, err := osa.IndexExists(testCtx, "test-index")
			So(exists, ShouldBeFalse)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_DeleteIndex(t *testing.T) {
	Convey("test DeleteIndex\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "DELETE")
				So(req.URL.Path, ShouldContainSubstring, "test-index")

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"acknowledged": true}`)),
				}, nil
			},
		})

		Convey("DeleteIndex Success \n", func() {
			err := osa.DeleteIndex(testCtx, "test-index")
			So(err, ShouldBeNil)
		})

		Convey("DeleteIndex Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa2.DeleteIndex(testCtx, "test-index")
			So(err, ShouldNotBeNil)
		})

		Convey("DeleteIndex Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			err := osa3.DeleteIndex(testCtx, "test-index")
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_InsertData(t *testing.T) {
	Convey("test InsertData\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "PUT")
				So(req.URL.Path, ShouldContainSubstring, "test-index")
				So(req.URL.Path, ShouldContainSubstring, "doc1")

				return &http.Response{
					StatusCode: 201,
					Body:       io.NopCloser(strings.NewReader(`{"_id": "doc1", "result": "created"}`)),
				}, nil
			},
		})

		data := map[string]any{
			"title":   "Test Document",
			"content": "This is a test",
		}

		Convey("InsertData Success \n", func() {
			err := osa.InsertData(testCtx, "test-index", "doc1", data)
			So(err, ShouldBeNil)
		})

		Convey("InsertData Failed - marshal error\n", func() {
			invalidData := make(chan int)
			err := osa.InsertData(testCtx, "test-index", "doc1", invalidData)
			So(err, ShouldNotBeNil)
		})

		Convey("InsertData Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa2.InsertData(testCtx, "test-index", "doc1", data)
			So(err, ShouldNotBeNil)
		})

		Convey("InsertData Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			err := osa3.InsertData(testCtx, "test-index", "doc1", data)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_UpdateData(t *testing.T) {
	Convey("test UpdateData\n", t, func() {
		appSetting := &common.AppSetting{}
		body := map[string]any{"doc": map[string]any{"success_count": 5}}

		Convey("UpdateData sends a partial update and reports the result\n", func() {
			var sent map[string]any
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					So(req.Method, ShouldEqual, "POST")
					So(req.URL.Path, ShouldEqual, "/test-index/_update/doc1")
					So(req.URL.Query().Get("refresh"), ShouldEqual, "true")
					So(req.URL.Query().Get("retry_on_conflict"), ShouldEqual, "3")
					raw, _ := io.ReadAll(req.Body)
					_ = json.Unmarshal(raw, &sent)
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"_id": "doc1", "result": "updated"}`)),
					}, nil
				},
			})

			result, err := osa.UpdateData(testCtx, "test-index", "doc1", body)
			So(err, ShouldBeNil)
			So(result, ShouldEqual, interfaces.UpdateResultUpdated)
			So(sent, ShouldResemble, map[string]any{"doc": map[string]any{"success_count": float64(5)}})
		})

		Convey("UpdateData reports noop when a script leaves the document untouched\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"_id": "doc1", "result": "noop"}`)),
					}, nil
				},
			})

			result, err := osa.UpdateData(testCtx, "test-index", "doc1", body)
			So(err, ShouldBeNil)
			So(result, ShouldEqual, interfaces.UpdateResultNoop)
		})

		Convey("UpdateData maps a missing document to ErrDocumentNotFound\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 404,
						Body:       io.NopCloser(strings.NewReader(`{"error": {"type": "document_missing_exception"}}`)),
					}, nil
				},
			})

			_, err := osa.UpdateData(testCtx, "test-index", "doc1", body)
			So(errors.Is(err, interfaces.ErrDocumentNotFound), ShouldBeTrue)
		})

		Convey("UpdateData Failed - response error\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			_, err := osa.UpdateData(testCtx, "test-index", "doc1", body)
			So(err, ShouldNotBeNil)
			So(errors.Is(err, interfaces.ErrDocumentNotFound), ShouldBeFalse)
		})

		Convey("UpdateData Failed - HTTP error\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			_, err := osa.UpdateData(testCtx, "test-index", "doc1", body)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_BulkIndexDocuments(t *testing.T) {
	Convey("test BulkIndexDocuments\n", t, func() {
		appSetting := &common.AppSetting{}
		docs := []interfaces.BulkDocument{
			{ID: "exec_1_0", Body: map[string]any{"execution_id": "exec_1", "seq": 0}},
			{ID: "exec_1_1", Body: map[string]any{"execution_id": "exec_1", "seq": 1}},
		}

		Convey("BulkIndexDocuments writes index actions under the explicit IDs\n", func() {
			var lines []string
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					So(req.Method, ShouldEqual, "POST")
					So(req.URL.Path, ShouldEqual, "/_bulk")
					// Visible on return without forcing a refresh of the shared index.
					So(req.URL.Query().Get("refresh"), ShouldEqual, "wait_for")
					raw, _ := io.ReadAll(req.Body)
					lines = strings.Split(strings.TrimSpace(string(raw)), "\n")
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"errors": false, "items": []}`)),
					}, nil
				},
			})

			err := osa.BulkIndexDocuments(testCtx, "results-index", docs)
			So(err, ShouldBeNil)
			So(lines, ShouldHaveLength, 4)

			var meta map[string]map[string]any
			So(json.Unmarshal([]byte(lines[0]), &meta), ShouldBeNil)
			So(meta["index"]["_index"], ShouldEqual, "results-index")
			So(meta["index"]["_id"], ShouldEqual, "exec_1_0")

			var body map[string]any
			So(json.Unmarshal([]byte(lines[1]), &body), ShouldBeNil)
			So(body, ShouldResemble, map[string]any{"execution_id": "exec_1", "seq": float64(0)})
			So(body, ShouldNotContainKey, "__id")
		})

		Convey("BulkIndexDocuments skips an empty batch\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					t.Fatal("no request expected for an empty batch")
					return nil, nil
				},
			})
			So(osa.BulkIndexDocuments(testCtx, "results-index", nil), ShouldBeNil)
		})

		Convey("BulkIndexDocuments fails when an item fails\n", func() {
			const response = `{"errors":true,"items":[
				{"index":{"_index":"results-index","_id":"exec_1_0","status":201,"result":"created"}},
				{"index":{"_index":"results-index","_id":"exec_1_1","status":400,
					"error":{"type":"mapper_parsing_exception","reason":"source-details-fixture"}}}
			]}`
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(response)),
					}, nil
				},
			})
			err := osa.BulkIndexDocuments(testCtx, "results-index", docs)
			partial, ok := errors.AsType[*opensearchapi.PartialBulkError](err)
			So(ok, ShouldBeTrue)
			So(partial.SucceededCount, ShouldEqual, 1)
			So(partial.FailedItems, ShouldHaveLength, 1)
			So(err.Error(), ShouldNotContainSubstring, "source-details-fixture")
		})

		Convey("BulkIndexDocuments Failed - response error\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 500,
						Body:       io.NopCloser(strings.NewReader(`{"error": "boom"}`)),
					}, nil
				},
			})
			So(osa.BulkIndexDocuments(testCtx, "results-index", docs), ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_DeleteByQuery(t *testing.T) {
	Convey("test DeleteByQuery\n", t, func() {
		appSetting := &common.AppSetting{}
		query := map[string]any{"query": map[string]any{"terms": map[string]any{"execution_id": []string{"e1"}}}}

		Convey("DeleteByQuery skips conflicts, tolerates missing indices and reports the count\n", func() {
			var sent map[string]any
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					So(req.Method, ShouldEqual, "POST")
					So(req.URL.Path, ShouldEqual, "/ontology_action_executions_*/_delete_by_query")
					So(req.URL.Query().Get("conflicts"), ShouldEqual, "proceed")
					So(req.URL.Query().Get("allow_no_indices"), ShouldEqual, "true")
					So(req.URL.Query().Get("ignore_unavailable"), ShouldEqual, "true")
					So(req.URL.Query().Get("refresh"), ShouldEqual, "true")
					raw, _ := io.ReadAll(req.Body)
					_ = json.Unmarshal(raw, &sent)
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"deleted": 42, "failures": []}`)),
					}, nil
				},
			})

			deleted, err := osa.DeleteByQuery(testCtx, "ontology_action_executions_*", query)
			So(err, ShouldBeNil)
			So(deleted, ShouldEqual, 42)
			So(sent, ShouldContainKey, "query")
		})

		Convey("DeleteByQuery on a missing index deletes nothing\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 404,
						Body:       io.NopCloser(strings.NewReader(`{"error": {"type": "index_not_found_exception"}}`)),
					}, nil
				},
			})
			deleted, err := osa.DeleteByQuery(testCtx, "ontology_action_execution_results", query)
			So(err, ShouldBeNil)
			So(deleted, ShouldEqual, 0)
		})

		Convey("DeleteByQuery reports item failures\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"deleted": 3, "failures": [{"cause": "boom"}]}`)),
					}, nil
				},
			})
			deleted, err := osa.DeleteByQuery(testCtx, "idx", query)
			So(err, ShouldNotBeNil)
			So(deleted, ShouldEqual, 3)
		})

		Convey("DeleteByQuery Failed - response error\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 500,
						Body:       io.NopCloser(strings.NewReader(`{"error": "boom"}`)),
					}, nil
				},
			})
			_, err := osa.DeleteByQuery(testCtx, "idx", query)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_BulkInsertData(t *testing.T) {
	Convey("test BulkInsertData\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "POST")
				So(req.URL.Path, ShouldEqual, "/_bulk")

				bulkResponse := map[string]any{
					"took":   10,
					"errors": false,
					"items":  []any{},
				}
				respBytes, _ := json.Marshal(bulkResponse)

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(respBytes)),
				}, nil
			},
		})

		dataList := []any{
			map[string]any{
				"_id":   "doc1",
				"title": "Document 1",
			},
			map[string]any{
				"_id":   "doc2",
				"title": "Document 2",
			},
		}

		Convey("BulkInsertData Success \n", func() {
			err := osa.BulkInsertData(testCtx, "test-index", dataList)
			So(err, ShouldBeNil)
		})

		Convey("BulkInsertData Success - empty list\n", func() {
			err := osa.BulkInsertData(testCtx, "test-index", []any{})
			So(err, ShouldBeNil)
		})

		Convey("BulkInsertData Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa2.BulkInsertData(testCtx, "test-index", dataList)
			So(err, ShouldNotBeNil)
		})

		Convey("BulkInsertData Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			err := osa3.BulkInsertData(testCtx, "test-index", dataList)
			So(err, ShouldNotBeNil)
		})

		Convey("BulkInsertData returns the SDK partial failure", func() {
			const response = `{"errors":true,"items":[{"index":{"_id":"test-1","status":400,"error":{"type":"mapper_parsing_exception","reason":"source-details-fixture"}}}]}`
			failingAccess, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(response)),
					}, nil
				},
			})
			err := failingAccess.BulkInsertData(testCtx, "test-index", dataList)
			So(err, ShouldNotBeNil)
			_, partial := errors.AsType[*opensearchapi.PartialBulkError](err)
			So(partial, ShouldBeTrue)
			So(err.Error(), ShouldNotContainSubstring, "source-details-fixture")
		})
	})
}

func Test_openSearchAccess_SearchData(t *testing.T) {
	Convey("test SearchData\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "POST")
				So(req.URL.Path, ShouldContainSubstring, "test-index")

				searchResponse := map[string]any{
					"hits": map[string]any{
						"hits": []any{
							map[string]any{
								"_source": map[string]any{
									"title":   "Document 1",
									"content": "Content 1",
								},
								"_score": 1.5,
								"sort":   []any{1},
							},
							map[string]any{
								"_source": map[string]any{
									"title":   "Document 2",
									"content": "Content 2",
								},
								"_score": 1.2,
								"sort":   []any{2},
							},
						},
					},
				}
				respBytes, _ := json.Marshal(searchResponse)

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(respBytes)),
				}, nil
			},
		})

		query := map[string]any{
			"query": map[string]any{
				"match_all": map[string]any{},
			},
		}

		Convey("SearchData Success \n", func() {
			hits, err := osa.SearchData(testCtx, "test-index", query)
			So(err, ShouldBeNil)
			So(len(hits), ShouldEqual, 2)
			So(hits[0].Source["title"], ShouldEqual, "Document 1")
			So(hits[0].Score, ShouldEqual, 1.5)
		})

		Convey("SearchData Failed - marshal error\n", func() {
			invalidQuery := make(chan int)
			hits, err := osa.SearchData(testCtx, "test-index", invalidQuery)
			So(hits, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})

		Convey("SearchData Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			hits, err := osa2.SearchData(testCtx, "test-index", query)
			So(hits, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})

		Convey("SearchData Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			hits, err := osa3.SearchData(testCtx, "test-index", query)
			So(hits, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})

		Convey("SearchData Failed - decode error\n", func() {
			osa4, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`invalid json`)),
					}, nil
				},
			})

			hits, err := osa4.SearchData(testCtx, "test-index", query)
			So(hits, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_DeleteData(t *testing.T) {
	Convey("test DeleteData\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "DELETE")
				So(req.URL.Path, ShouldContainSubstring, "test-index")
				So(req.URL.Path, ShouldContainSubstring, "doc1")

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"_id": "doc1", "result": "deleted"}`)),
				}, nil
			},
		})

		Convey("DeleteData Success \n", func() {
			err := osa.DeleteData(testCtx, "test-index", "doc1")
			So(err, ShouldBeNil)
		})

		Convey("DeleteData Success - not found (404)\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 404,
						Body:       io.NopCloser(strings.NewReader(`{"found": false}`)),
					}, nil
				},
			})

			err := osa2.DeleteData(testCtx, "test-index", "doc1")
			So(err, ShouldBeNil)
		})

		Convey("DeleteData Failed - HTTP error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa3.DeleteData(testCtx, "test-index", "doc1")
			So(err, ShouldNotBeNil)
		})

		Convey("DeleteData Failed - other error status\n", func() {
			osa4, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 500,
						Body:       io.NopCloser(strings.NewReader(`{"error": "internal error"}`)),
					}, nil
				},
			})

			err := osa4.DeleteData(testCtx, "test-index", "doc1")
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_BulkDeleteData(t *testing.T) {
	Convey("test BulkDeleteData\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "POST")
				So(req.URL.Path, ShouldEqual, "/_bulk")

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"took": 10, "errors": false}`)),
				}, nil
			},
		})

		docIDs := []string{"doc1", "doc2", "doc3"}

		Convey("BulkDeleteData Success \n", func() {
			err := osa.BulkDeleteData(testCtx, "test-index", docIDs)
			So(err, ShouldBeNil)
		})

		Convey("BulkDeleteData Success - empty list\n", func() {
			err := osa.BulkDeleteData(testCtx, "test-index", []string{})
			So(err, ShouldBeNil)
		})

		Convey("BulkDeleteData Failed - marshal error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					// Return an error after reading the request body to simulate a serialization issue.
					return nil, errors.New("marshal error")
				},
			})

			err := osa2.BulkDeleteData(testCtx, "test-index", docIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("BulkDeleteData Failed - HTTP error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			err := osa3.BulkDeleteData(testCtx, "test-index", docIDs)
			So(err, ShouldNotBeNil)
		})

		Convey("BulkDeleteData Failed - response error\n", func() {
			osa4, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			err := osa4.BulkDeleteData(testCtx, "test-index", docIDs)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_Count(t *testing.T) {
	Convey("test Count\n", t, func() {
		appSetting := &common.AppSetting{}
		osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
			roundTripFunc: func(req *http.Request) (*http.Response, error) {
				So(req.Method, ShouldEqual, "POST")
				So(req.URL.Path, ShouldContainSubstring, "test-index")
				So(req.URL.Path, ShouldContainSubstring, "_count")

				countResponse := map[string]any{
					"count": 100,
				}
				respBytes, _ := json.Marshal(countResponse)

				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(respBytes)),
				}, nil
			},
		})

		query := map[string]any{
			"query": map[string]any{
				"match_all": map[string]any{},
			},
		}

		Convey("Count Success \n", func() {
			result, err := osa.Count(testCtx, "test-index", query)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)

			var countResp map[string]any
			err = json.Unmarshal(result, &countResp)
			So(err, ShouldBeNil)
			So(countResp["count"], ShouldEqual, float64(100))
		})

		Convey("Count Failed - marshal error\n", func() {
			invalidQuery := make(chan int)
			result, err := osa.Count(testCtx, "test-index", invalidQuery)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})

		Convey("Count Failed - HTTP error\n", func() {
			osa2, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("network error")
				},
			})

			result, err := osa2.Count(testCtx, "test-index", query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})

		Convey("Count Failed - response error\n", func() {
			osa3, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: 400,
						Body:       io.NopCloser(strings.NewReader(`{"error": "bad request"}`)),
					}, nil
				},
			})

			result, err := osa3.Count(testCtx, "test-index", query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_openSearchAccess_PutMapping(t *testing.T) {
	Convey("test PutMapping\n", t, func() {
		appSetting := &common.AppSetting{}
		body := map[string]any{"properties": map[string]any{"conversation_id": map[string]any{"type": "keyword"}}}

		Convey("PutMapping sends PUT /<index>/_mapping with the body\n", func() {
			var gotBody string
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					So(req.Method, ShouldEqual, "PUT")
					So(req.URL.Path, ShouldEqual, "/test-index/_mapping")
					raw, _ := io.ReadAll(req.Body)
					gotBody = string(raw)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"acknowledged": true}`))}, nil
				},
			})
			So(osa.PutMapping(testCtx, "test-index", body), ShouldBeNil)
			So(gotBody, ShouldContainSubstring, `"conversation_id"`)
		})

		Convey("PutMapping reports a conflicting mapping\n", func() {
			osa, _ := MockNewOpenSearchAccess(t, appSetting, &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error": "mapper_parsing_exception"}`))}, nil
				},
			})
			So(osa.PutMapping(testCtx, "test-index", body), ShouldNotBeNil)
		})
	})
}
