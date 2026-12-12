// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package tracesvc

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/opensearchvo"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/oteltracevo"
)

type fakeTracePort struct {
	query  json.RawMessage
	result opensearchvo.SearchResult
}

func (p *fakeTracePort) SearchTraces(_ context.Context, query json.RawMessage) (opensearchvo.SearchResult, error) {
	p.query = query
	return p.result, nil
}

func TestGetTraceGraphByTraceIDBuildsTreeStatusAndDuration(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_001")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if !strings.Contains(string(port.query), `"traceId":"trace_graph_001"`) {
		t.Fatalf("expected trace id term query, got %s", string(port.query))
	}
	if response.TraceID != "trace_graph_001" || response.Status != "error" || response.DurationNano != 110 {
		t.Fatalf("unexpected graph summary: %+v", response)
	}
	if response.Partial || len(response.PartialReasons) != 0 {
		t.Fatalf("expected complete graph, got %+v", response.PartialReasons)
	}
	if response.Page.NodeCount != 3 || response.Page.EdgeCount != 2 {
		t.Fatalf("unexpected page: %+v", response.Page)
	}
	if len(response.Data.Nodes) != 3 || len(response.Data.Edges) != 2 {
		t.Fatalf("unexpected graph data: %+v", response.Data)
	}
	if response.Data.Nodes[0].SpanID != "root" || response.Data.Nodes[0].ParentSpanID != "" || response.Data.Nodes[0].Status != "ok" {
		t.Fatalf("root node should be first and ok: %+v", response.Data.Nodes[0])
	}
	if response.Data.Nodes[2].Status != "error" || response.Data.Nodes[2].ErrorMessage != "tool failed" {
		t.Fatalf("expected error node with message: %+v", response.Data.Nodes[2])
	}
}

func TestCountSpansByTraceIDsUsesOneAggregationQuery(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(`{
		"aggregations":{"by_trace":{"buckets":[
			{"key":"trace_a","span_count":{"value":16}},
			{"key":"trace_b","span_count":{"value":3}}
		]}}
	}`)}
	service := New(port)

	counts, err := service.CountSpansByTraceIDs(context.Background(), []string{"trace_a", "trace_b", "trace_a", ""})
	if err != nil {
		t.Fatalf("count spans: %v", err)
	}
	if counts["trace_a"] != 16 || counts["trace_b"] != 3 || len(counts) != 2 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	query := string(port.query)
	if !strings.Contains(query, `"size":0`) || !strings.Contains(query, `"terms":{"traceId.keyword":["trace_a","trace_b"]}`) ||
		!strings.Contains(query, `"field":"spanId.keyword"`) || !strings.Contains(query, `"execution_hint":"map"`) {
		t.Fatalf("expected one bounded terms aggregation query, got %s", query)
	}
}

type failingColdSpanReader struct{}

func (failingColdSpanReader) ReadColdSpans(context.Context, []string) ([]json.RawMessage, error) {
	return nil, errors.New("fixture object unavailable")
}

func (failingColdSpanReader) ListColdSpanTraceIDs(context.Context, []string) ([]string, error) {
	return []string{"cold"}, nil
}

func TestCountSpansByTraceIDsKeepsUnrelatedHotCountOnColdFailure(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(`{"aggregations":{"by_trace":{"buckets":[{"key":"cold","span_count":{"value":1}},{"key":"hot","span_count":{"value":4}}]}}}`)}
	service := New(port)
	service.SetColdSpanReader(failingColdSpanReader{})
	counts, err := service.CountSpansByTraceIDs(context.Background(), []string{"cold", "hot"})
	if err != nil || len(counts) != 1 || counts["hot"] != 4 {
		t.Fatalf("cold failure must omit only the incomplete count: %+v, %v", counts, err)
	}
}

func TestGetTraceGraphByTraceIDSupportsSS4OFlatSpanDocuments(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphSS4OFlatSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_ss4o")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if strings.Contains(string(port.query), "startTimeUnixNano") {
		t.Fatalf("query must not sort on missing SS4O field startTimeUnixNano: %s", string(port.query))
	}
	if response.Page.NodeCount != 1 || len(response.Data.Nodes) != 1 {
		t.Fatalf("expected one SS4O span node, got %+v", response)
	}
	node := response.Data.Nodes[0]
	if node.SpanID != "ss4o_span" || node.ServiceName != "bkn-trace-e2e-lite-probe" {
		t.Fatalf("unexpected SS4O node mapping: %+v", node)
	}
	if node.StartNano == 0 || node.EndNano == 0 || node.DurationNano != int64(1000000000) {
		t.Fatalf("expected RFC3339 timestamps to map to nanos, got %+v", node)
	}
}

func TestGetTraceGraphByTraceIDSupportsSS4OFlatSpanWithoutAttributes(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphSS4OFlatWithoutAttributesSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_ss4o_no_attrs")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	node := response.Data.Nodes[0]
	if node.StartNano == 0 || node.ServiceName != "bkn-trace-e2e-lite-probe" {
		t.Fatalf("expected SS4O flat span mapping without attributes, got %+v", node)
	}
}

func TestGetTraceGraphByTraceIDRecognizesSS4OErrorStatus(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphSS4OErrorSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_ss4o_error")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if response.Status != "error" || response.Data.Nodes[0].Status != "error" {
		t.Fatalf("expected SS4O Error status to map to error, got %+v", response)
	}
}

func TestGetTraceGraphByTraceIDMarksOrphanSpanPartial(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphOrphanSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_orphan")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if !response.Partial || !contains(response.PartialReasons, "orphan_span") {
		t.Fatalf("expected orphan partial reason, got %+v", response)
	}
	if response.Page.NodeCount != 1 || response.Page.EdgeCount != 0 {
		t.Fatalf("orphan span must not create dangling edge: %+v", response.Page)
	}
}

func TestGetTraceGraphByTraceIDTreatsMissingServerParentAsExternalEntry(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphExternalEntrySearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_external_entry")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if response.Partial || contains(response.PartialReasons, "orphan_span") {
		t.Fatalf("external server parent must not make the OpenBKN trace partial: %+v", response)
	}
	if response.Page.NodeCount != 1 || response.Page.EdgeCount != 0 {
		t.Fatalf("external entry must remain a root without a dangling edge: %+v", response.Page)
	}
}

func TestGetTraceGraphByTraceIDMarksQueryTruncated(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphTruncatedSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_truncated")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if !strings.Contains(string(port.query), `"size":1001`) {
		t.Fatalf("expected limit+1 query for truncation detection, got %s", string(port.query))
	}
	if !response.Partial || !contains(response.PartialReasons, "trace_query_truncated") {
		t.Fatalf("expected truncation partial reason, got %+v", response)
	}
	if !response.Page.Truncated || response.Page.NodeCount != 1000 {
		t.Fatalf("expected truncated page with capped nodes, got %+v", response.Page)
	}
}

func TestGetTraceGraphByTraceIDDeduplicatesRepeatedSpans(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphDuplicateSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_duplicate")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if response.Page.NodeCount != 1 || len(response.Data.Nodes) != 1 {
		t.Fatalf("expected duplicate span to be collapsed, got %+v", response)
	}
	if response.Data.Nodes[0].SpanID != "duplicate" || response.Data.Nodes[0].ServiceName != "bkn-agent" {
		t.Fatalf("expected first span record to win, got %+v", response.Data.Nodes[0])
	}
}

func TestGetTraceGraphByTraceIDClampsInvalidDurations(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(traceGraphInvalidTimeSearchResult())}
	service := New(port)

	response, found, err := service.GetTraceGraphByTraceID(context.Background(), "trace_graph_bad_time")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected trace graph to be found")
	}
	if response.DurationNano < 0 || response.Data.Nodes[0].DurationNano < 0 {
		t.Fatalf("durations must not be negative: %+v", response)
	}
	if !response.Partial || !contains(response.PartialReasons, "invalid_span_timestamp") {
		t.Fatalf("expected invalid timestamp partial reason, got %+v", response)
	}
}

func TestGetTraceGraphByTraceIDNotFound(t *testing.T) {
	port := &fakeTracePort{result: opensearchvo.SearchResult(`{"hits":{"hits":[]}}`)}
	service := New(port)

	_, found, err := service.GetTraceGraphByTraceID(context.Background(), "missing")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found {
		t.Fatal("expected not found")
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func traceGraphSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "resourceSpans": [
            {
              "resource": {
                "attributes": [
                  {"key": "service.name", "value": {"stringValue": "bkn-agent"}}
                ]
              },
              "scopeSpans": [
                {
                  "scope": {"name": "bkn-agent"},
                  "spans": [
                    {
                      "traceId": "trace_graph_001",
                      "spanId": "root",
                      "name": "POST /chat",
                      "kind": "SERVER",
                      "startTimeUnixNano": "100",
                      "endTimeUnixNano": "210",
                      "status": {"code": "STATUS_CODE_OK"}
                    },
                    {
                      "traceId": "trace_graph_001",
                      "spanId": "child",
                      "parentSpanId": "root",
                      "name": "tool.search",
                      "kind": "CLIENT",
                      "startTimeUnixNano": "120",
                      "endTimeUnixNano": "180",
                      "status": {"code": "STATUS_CODE_OK"}
                    },
                    {
                      "traceId": "trace_graph_001",
                      "spanId": "error",
                      "parentSpanId": "child",
                      "name": "tool.invoke",
                      "kind": "CLIENT",
                      "startTimeUnixNano": "150",
                      "endTimeUnixNano": "170",
                      "status": {"code": "STATUS_CODE_ERROR", "message": "tool failed"}
                    }
                  ]
                }
              ]
            }
          ]
        }
      }
    ]
  }
}`)
}

func traceGraphOrphanSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "resourceSpans": [
            {
              "scopeSpans": [
                {
                  "spans": [
                    {
                      "traceId": "trace_graph_orphan",
                      "spanId": "orphan",
                      "parentSpanId": "missing_parent",
                      "name": "worker.step",
                      "kind": "INTERNAL",
                      "startTimeUnixNano": "10",
                      "endTimeUnixNano": "20",
                      "status": {"code": "STATUS_CODE_OK"}
                    }
                  ]
                }
              ]
            }
          ]
        }
      }
    ]
  }
}`)
}

func traceGraphExternalEntrySearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "resourceSpans": [
            {
              "scopeSpans": [
                {
                  "spans": [
                    {
                      "traceId": "trace_graph_external_entry",
                      "spanId": "openbkn_entry",
                      "parentSpanId": "third_party_agent_parent",
                      "name": "POST /api/agent-retrieval/v1/mcp/*path",
                      "kind": "SERVER",
                      "startTimeUnixNano": "10",
                      "endTimeUnixNano": "20",
                      "status": {"code": "STATUS_CODE_OK"}
                    }
                  ]
                }
              ]
            }
          ]
        }
      }
    ]
  }
}`)
}

func traceGraphSS4OFlatSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "attributes": {
            "bkn.module.name": "bkn-trace",
            "bkn.request.id": "req_bkn_trace_e2e_lite_probe_001"
          },
          "endTime": "2026-07-24T11:57:31Z",
          "kind": "Server",
          "name": "bkn-trace.e2e_lite_probe",
          "parentSpanId": "",
          "resource": {
            "service.name": "bkn-trace-e2e-lite-probe"
          },
          "spanId": "ss4o_span",
          "startTime": "2026-07-24T11:57:30Z",
          "status": {
            "code": "Ok",
            "message": ""
          },
          "traceId": "trace_graph_ss4o"
        }
      }
    ]
  }
}`)
}

func traceGraphSS4OFlatWithoutAttributesSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "endTime": "2026-07-24T11:57:31Z",
          "kind": "Server",
          "name": "bkn-trace.e2e_lite_probe",
          "parentSpanId": "",
          "resource": {
            "service.name": "bkn-trace-e2e-lite-probe"
          },
          "spanId": "ss4o_span_no_attrs",
          "startTime": "2026-07-24T11:57:30Z",
          "status": {
            "code": "Ok",
            "message": ""
          },
          "traceId": "trace_graph_ss4o_no_attrs"
        }
      }
    ]
  }
}`)
}

func traceGraphSS4OErrorSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "endTime": "2026-07-24T11:57:31Z",
          "kind": "Server",
          "name": "bkn-trace.e2e_lite_probe",
          "parentSpanId": "",
          "resource": {
            "service.name": "bkn-trace-e2e-lite-probe"
          },
          "spanId": "ss4o_span_error",
          "startTime": "2026-07-24T11:57:30Z",
          "status": {
            "code": "Error",
            "message": "failed"
          },
          "traceId": "trace_graph_ss4o_error"
        }
      }
    ]
  }
}`)
}

func traceGraphTruncatedSearchResult() []byte {
	spans := make([]string, 0, 1001)
	for i := 0; i < 1001; i++ {
		parent := ""
		if i > 0 {
			parent = `,"parentSpanId":"span_0"`
		}
		spans = append(spans, `{"traceId":"trace_graph_truncated","spanId":"span_`+strconv.Itoa(i)+`"`+parent+`,"name":"step","kind":"INTERNAL","startTimeUnixNano":"`+strconv.Itoa(i)+`","endTimeUnixNano":"`+strconv.Itoa(i+1)+`","status":{"code":"STATUS_CODE_OK"}}`)
	}
	return []byte(`{"hits":{"hits":[{"_source":{"resourceSpans":[{"scopeSpans":[{"spans":[` + strings.Join(spans, ",") + `]}]}]}}]}}`)
}

func traceGraphInvalidTimeSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "resourceSpans": [
            {
              "scopeSpans": [
                {
                  "spans": [
                    {
                      "traceId": "trace_graph_bad_time",
                      "spanId": "bad_time",
                      "name": "bad.time",
                      "kind": "INTERNAL",
                      "startTimeUnixNano": "20",
                      "endTimeUnixNano": "bad",
                      "status": {"code": "STATUS_CODE_OK"}
                    }
                  ]
                }
              ]
            }
          ]
        }
      }
    ]
  }
}`)
}

func traceGraphDuplicateSearchResult() []byte {
	return []byte(`{
  "hits": {
    "hits": [
      {
        "_source": {
          "resourceSpans": [
            {
              "resource": {
                "attributes": [
                  {"key": "service.name", "value": {"stringValue": "bkn-agent"}}
                ]
              },
              "scopeSpans": [
                {
                  "spans": [
                    {
                      "traceId": "trace_graph_duplicate",
                      "spanId": "duplicate",
                      "name": "agent.run",
                      "kind": "SERVER",
                      "startTimeUnixNano": "10",
                      "endTimeUnixNano": "20",
                      "status": {"code": "STATUS_CODE_OK"}
                    }
                  ]
                }
              ]
            }
          ]
        }
      },
      {
        "_source": {
          "traceId": "trace_graph_duplicate",
          "spanId": "duplicate",
          "name": "agent.run.duplicate",
          "kind": "SERVER",
          "startTimeUnixNano": "10",
          "endTimeUnixNano": "20",
          "status": {"code": "STATUS_CODE_OK"}
        }
      }
    ]
  }
}`)
}

func TestGraphDuplicateWindowStillReportsTruncation(t *testing.T) {
	hits := make([]map[string]any, DefaultTraceGraphSpanLimit+1)
	for i := range hits {
		hits[i] = map[string]any{"_source": map[string]any{"traceId": "duplicate-window", "spanId": "same", "startTimeUnixNano": "1", "endTimeUnixNano": "2"}}
	}
	raw, _ := json.Marshal(map[string]any{"hits": map[string]any{"total": map[string]any{"value": 2000, "relation": "eq"}, "hits": hits}})
	graph, found, err := New(&fakeTracePort{result: raw}).GetTraceGraphByTraceID(context.Background(), "duplicate-window")
	if err != nil || !found || !graph.Page.Truncated {
		t.Fatalf("bounded raw window must not imply all unique spans loaded: %+v, %v", graph.Page, err)
	}
}

func TestGraphRejectsPartialSearch(t *testing.T) {
	for _, prefix := range []string{`"timed_out":true,`, `"_shards":{"failed":1},`} {
		raw := opensearchvo.SearchResult(`{` + prefix + `"hits":{"hits":[]}}`)
		if _, _, err := New(&fakeTracePort{result: raw}).GetTraceGraphByTraceID(context.Background(), "trace"); err == nil {
			t.Fatalf("partial search must fail: %s", raw)
		}
	}
}

func TestGraphExhaustedDuplicateWindowIsNotTruncated(t *testing.T) {
	hits := make([]map[string]any, DefaultTraceGraphSpanLimit+1)
	for i := range hits {
		hits[i] = map[string]any{"_source": map[string]any{"traceId": "exhausted", "spanId": "same", "startTimeUnixNano": "1", "endTimeUnixNano": "2"}}
	}
	raw, _ := json.Marshal(map[string]any{"hits": map[string]any{"total": map[string]any{"value": len(hits), "relation": "eq"}, "hits": hits}})
	graph, found, err := New(&fakeTracePort{result: raw}).GetTraceGraphByTraceID(context.Background(), "exhausted")
	if err != nil || !found || graph.Page.Truncated || graph.Page.RawRecordCount != len(hits) {
		t.Fatalf("proven raw exhaustion: %+v, %v", graph.Page, err)
	}
}
func TestTruncatedGraphDoesNotDiagnoseCollectionLossForOutsideParent(t *testing.T) {
	graph := buildTraceGraph("trace", []spanRecord{{Span: oteltracevo.Span{TraceID: "trace", SpanID: "child", ParentSpanID: "outside", StartTimeUnixNano: "1", EndTimeUnixNano: "2"}}}, true)
	if contains(graph.PartialReasons, "orphan_span") || !contains(graph.PartialReasons, "parent_outside_display") {
		t.Fatalf("wrong display-window diagnosis: %v", graph.PartialReasons)
	}
}
