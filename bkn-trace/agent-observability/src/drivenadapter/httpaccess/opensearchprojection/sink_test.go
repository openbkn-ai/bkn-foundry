// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearchprojection_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/internal/testopensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/drivenadapter/httpaccess/opensearchprojection"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/port/driven/iprojectionoutbox"
)

func TestSinkIndexesByStableAggregateID(t *testing.T) {
	t.Parallel()

	var path string
	var query string
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		query = r.URL.RawQuery
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"_index":"bkn-trace-core-v3","_id":"interaction:int-1","_version":7,"result":"created"}`)
	}))
	t.Cleanup(server.Close)
	client := testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second)
	sink := opensearchprojection.New(client, "bkn-trace-core-v3")
	item := iprojectionoutbox.Item{
		ID: 1, AggregateType: "interaction", AggregateID: "int-1",
		AggregateVersion: 7,
		EventID:          "evt-1", EventType: "interaction.completed",
		Payload: []byte(`{"interaction_id":"int-1"}`),
	}

	if err := sink.Project(context.Background(), item); err != nil {
		t.Fatalf("project: %v", err)
	}
	if path != "/bkn-trace-core-v3/_doc/interaction:int-1" || string(body) != string(item.Payload) {
		t.Fatalf("unexpected projection request: path=%q body=%s", path, body)
	}
	if query != "version=7&version_type=external" {
		t.Fatalf("projection did not enforce aggregate version: %q", query)
	}
}

func TestSinkAcknowledgesStaleAggregateVersionWithoutRetry(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "version_conflict_engine_exception", http.StatusConflict)
	}))
	t.Cleanup(server.Close)
	sink := opensearchprojection.New(
		testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second),
		"bkn-trace-core",
	)
	err := sink.Project(context.Background(), iprojectionoutbox.Item{
		AggregateType: "interaction", AggregateID: "int-1",
		AggregateVersion: 1, Payload: []byte(`{"row_version":1}`),
	})
	if err != nil {
		t.Fatalf("stale aggregate version must be safely superseded: %v", err)
	}
}

func TestPrepareVersionDefinesMappingsRequiredByEmptyProjectionQueries(t *testing.T) {
	t.Parallel()

	var mapping map[string]any
	indexChecked := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/bkn-trace-core-v014" {
			indexChecked = true
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPut || r.URL.Path != "/bkn-trace-core-v014" {
			t.Fatalf("unexpected index preparation request: %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&mapping); err != nil {
			t.Fatalf("decode index mapping: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"acknowledged":true,"shards_acknowledged":true,"index":"bkn-trace-core-v014"}`)
	}))
	t.Cleanup(server.Close)

	sink := opensearchprojection.New(
		testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second),
		"bkn-trace-core",
	)
	if err := sink.PrepareVersion(context.Background(), "bkn-trace-core-v014"); err != nil {
		t.Fatalf("prepare projection index: %v", err)
	}
	if !indexChecked {
		t.Fatal("preparing a versioned projection index must check whether it already exists")
	}

	properties, ok := mapping["mappings"].(map[string]any)["properties"].(map[string]any)
	if !ok {
		t.Fatalf("receipt projection mapping must define properties: %#v", mapping)
	}
	assertOpaqueEnvelopeMapping(t, properties)
	issuedAt, ok := properties["issued_at"].(map[string]any)
	if !ok || issuedAt["type"] != "date" {
		t.Fatalf("issued_at must be mapped as date for empty-index sorting: %#v", issuedAt)
	}
	requestID, ok := properties["request_id"].(map[string]any)
	if !ok || requestID["fields"].(map[string]any)["keyword"].(map[string]any)["type"] != "keyword" {
		t.Fatalf("request_id must retain the exact keyword subfield used by summary queries: %#v", requestID)
	}
	receiptStatus, ok := properties["receipt_status"].(map[string]any)
	if !ok || receiptStatus["fields"].(map[string]any)["keyword"].(map[string]any)["type"] != "keyword" {
		t.Fatalf("receipt_status must retain the exact keyword subfield used by runtime logs: %#v", receiptStatus)
	}
	terminalAt, ok := properties["terminal_at"].(map[string]any)
	if !ok || terminalAt["type"] != "date" {
		t.Fatalf("terminal_at must be mapped as date for runtime-log sorting: %#v", terminalAt)
	}
	createdAt, ok := properties["created_at"].(map[string]any)
	if !ok || createdAt["type"] != "date" {
		t.Fatalf("created_at must be mapped as date for empty-index conversation sorting: %#v", createdAt)
	}
	externalConversationKey, ok := properties["external_conversation_key"].(map[string]any)
	if !ok || externalConversationKey["type"] != "text" || externalConversationKey["fields"].(map[string]any)["keyword"].(map[string]any)["type"] != "keyword" {
		t.Fatalf("external_conversation_key must preserve the legacy dynamic text+keyword mapping: %#v", externalConversationKey)
	}
	generation, ok := properties["generation"].(map[string]any)
	if !ok || generation["type"] != "long" {
		t.Fatalf("generation must be mapped for empty-index conversation filtering: %#v", generation)
	}
	operationID, ok := properties["operation_id"].(map[string]any)
	if !ok || operationID["type"] != "keyword" {
		t.Fatalf("operation_id must retain the receipt projection schema: %#v", operationID)
	}
}

func TestEnsureBootstrapCreatesVersionedIndexAndAliasWhenNeitherExists(t *testing.T) {
	t.Parallel()

	requests := make([]string, 0, 4)
	var mapping map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case http.MethodGet + " /_alias/bkn-trace-core":
			http.NotFound(w, r)
		case http.MethodHead + " /bkn-trace-core":
			w.WriteHeader(http.StatusNotFound)
		case http.MethodHead + " /bkn-trace-core-v015-r1":
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut + " /bkn-trace-core-v015-r1":
			if err := json.NewDecoder(r.Body).Decode(&mapping); err != nil {
				t.Fatalf("decode bootstrap mapping: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"acknowledged":true,"shards_acknowledged":true,"index":"bkn-trace-core-v015-r1"}`)
		case http.MethodPost + " /_aliases":
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		default:
			t.Fatalf("unexpected bootstrap request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	if err := sink.EnsureBootstrap(context.Background(), "bkn-trace-core-v015-r1"); err != nil {
		t.Fatalf("bootstrap projection alias: %v", err)
	}
	assertOpaqueEnvelopeMapping(t, mapping["mappings"].(map[string]any)["properties"].(map[string]any))
	want := []string{
		"GET /_alias/bkn-trace-core",
		"HEAD /bkn-trace-core",
		"HEAD /bkn-trace-core-v015-r1",
		"PUT /bkn-trace-core-v015-r1",
		"POST /_aliases",
	}
	if len(requests) != len(want) {
		t.Fatalf("unexpected bootstrap sequence: got=%v want=%v", requests, want)
	}
	for index := range want {
		if requests[index] != want[index] {
			t.Fatalf("unexpected bootstrap sequence: got=%v want=%v", requests, want)
		}
	}
}

func TestEnsureBootstrapDoesNotReplaceAnExistingAlias(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case http.MethodGet + " /_alias/bkn-trace-core":
			_, _ = io.WriteString(w, `{"existing":{"aliases":{"bkn-trace-core":{}}}}`)
		case http.MethodPut + " /existing/_mapping":
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case http.MethodGet + " /bkn-trace-core/_mapping":
			_, _ = w.Write([]byte(`{"existing":{"mappings":{"properties":{}}}}`))
		default:
			t.Fatalf("bootstrap changed an existing alias: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	if err := sink.EnsureBootstrap(context.Background(), "bkn-trace-core-v015-r1"); err != nil {
		t.Fatalf("accept existing projection alias: %v", err)
	}
}

func TestEnsureBootstrapAddsConversationMappingToExistingAlias(t *testing.T) {
	t.Parallel()

	requests := make([]string, 0, 2)
	var mapping map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case http.MethodGet + " /_alias/bkn-trace-core":
			_, _ = io.WriteString(w, `{"existing":{"aliases":{"bkn-trace-core":{}}}}`)
		case http.MethodGet + " /bkn-trace-core/_mapping":
			_, _ = w.Write([]byte(`{"existing":{"mappings":{"properties":{}}}}`))
		case http.MethodPut + " /existing/_mapping":
			if err := json.NewDecoder(r.Body).Decode(&mapping); err != nil {
				t.Fatalf("decode mapping update: %v", err)
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		default:
			t.Fatalf("unexpected bootstrap request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	if err := sink.EnsureBootstrap(context.Background(), "bkn-trace-core-v015-r1"); err != nil {
		t.Fatalf("upgrade existing projection alias: %v", err)
	}
	want := []string{"GET /_alias/bkn-trace-core", "GET /bkn-trace-core/_mapping", "PUT /existing/_mapping"}
	if len(requests) != len(want) {
		t.Fatalf("unexpected existing-alias upgrade requests: got=%v want=%v", requests, want)
	}
	for index := range want {
		if requests[index] != want[index] {
			t.Fatalf("unexpected existing-alias upgrade requests: got=%v want=%v", requests, want)
		}
	}
	properties, ok := mapping["properties"].(map[string]any)
	if !ok {
		t.Fatalf("mapping update must define properties: %#v", mapping)
	}
	assertOpaqueEnvelopeMapping(t, properties)
	createdAt, ok := properties["created_at"].(map[string]any)
	if !ok || createdAt["type"] != "date" {
		t.Fatalf("created_at must be mapped as date for empty-index conversation sorting: %#v", createdAt)
	}
	externalConversationKey, ok := properties["external_conversation_key"].(map[string]any)
	if !ok || externalConversationKey["type"] != "text" || externalConversationKey["fields"].(map[string]any)["keyword"].(map[string]any)["type"] != "keyword" {
		t.Fatalf("existing aliases must receive the compatible conversation key mapping: %#v", externalConversationKey)
	}
	generation, ok := properties["generation"].(map[string]any)
	if !ok || generation["type"] != "long" {
		t.Fatalf("existing aliases must receive the compatible generation mapping: %#v", generation)
	}
	if _, found := properties["operation_id"]; found {
		t.Fatalf("existing-alias mapping update must not redefine receipt fields: %#v", properties["operation_id"])
	}
}

func TestEnsureBootstrapRejectsAConcreteIndexWithTheAliasName(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case http.MethodGet + " /_alias/bkn-trace-core":
			http.NotFound(w, r)
		case http.MethodHead + " /bkn-trace-core":
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("bootstrap must not mutate a concrete alias-name index: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	err := sink.EnsureBootstrap(context.Background(), "bkn-trace-core-v015-r1")
	if err == nil || !strings.Contains(err.Error(), "concrete index") {
		t.Fatalf("bootstrap must reject concrete index collision: %v", err)
	}
}

func TestValidateVersionRejectsCorruptedDocumentContent(t *testing.T) {
	t.Parallel()

	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/bkn-trace-core-v4/_mget" {
				t.Fatalf("unexpected validation path: %s", request.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewBufferString(
					`{"docs":[{"_id":"interaction:int-1","found":true,"_source":{"state":"failed"}}]}`,
				)),
				Header: make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")
	err := sink.ValidateVersion(context.Background(), "bkn-trace-core-v4", []iprojectionoutbox.Item{{
		AggregateType: "interaction",
		AggregateID:   "int-1",
		Payload:       []byte(`{"state":"completed"}`),
	}})
	if err == nil {
		t.Fatal("corrupted projection content must fail validation")
	}
}

func TestValidateVersionAcceptsCanonicalEquivalentJSON(t *testing.T) {
	t.Parallel()

	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewBufferString(
					`{"docs":[{"_id":"interaction:int-1","found":true,"_source":{"state":"completed","count":1}}]}`,
				)),
				Header: make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")
	err := sink.ValidateVersion(context.Background(), "bkn-trace-core-v4", []iprojectionoutbox.Item{{
		AggregateType: "interaction",
		AggregateID:   "int-1",
		Payload:       []byte(`{"count":1,"state":"completed"}`),
	}})
	if err != nil {
		t.Fatalf("canonical equivalent projection content: %v", err)
	}
}

func TestValidateVersionUsesHighestAggregateVersionPerDocument(t *testing.T) {
	t.Parallel()

	var requestedIDs []string
	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body struct {
				IDs []string `json:"ids"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatalf("decode multi-get request: %v", err)
			}
			requestedIDs = body.IDs
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewBufferString(
					`{"docs":[{"_id":"interaction:int-1","found":true,"_source":{"row_version":3}}]}`,
				)),
				Header: make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")
	err := sink.ValidateVersion(
		context.Background(),
		"bkn-trace-core-v4",
		[]iprojectionoutbox.Item{
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 2, Payload: []byte(`{"row_version":2}`),
			},
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 3, Payload: []byte(`{"row_version":3}`),
			},
		},
	)
	if err != nil {
		t.Fatalf("validate highest aggregate version: %v", err)
	}
	if len(requestedIDs) != 1 || requestedIDs[0] != "interaction:int-1" {
		t.Fatalf("multi-get request was not deduplicated: %#v", requestedIDs)
	}
}

func TestValidateVersionRejectsSameVersionDifferentPayload(t *testing.T) {
	t.Parallel()

	requested := false
	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			requested = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewBufferString(
					`{"docs":[{"_id":"interaction:int-1","found":true,"_source":{"state":"failed"}}]}`,
				)),
				Header: make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")
	err := sink.ValidateVersion(
		context.Background(),
		"bkn-trace-core-v4",
		[]iprojectionoutbox.Item{
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 3, Payload: []byte(`{"state":"completed"}`),
			},
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 3, Payload: []byte(`{"state":"failed"}`),
			},
		},
	)
	if err == nil {
		t.Fatal("same aggregate version with different payload must fail validation")
	}
	if requested {
		t.Fatal("contract conflict must be rejected before querying OpenSearch")
	}
}

func TestValidateVersionRejectsOlderVersionPayloadConflictAfterNewerVersion(t *testing.T) {
	t.Parallel()

	requested := false
	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			requested = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewBufferString(
					`{"docs":[{"_id":"interaction:int-1","found":true,"_source":{"state":"completed"}}]}`,
				)),
				Header: make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")
	err := sink.ValidateVersion(
		context.Background(),
		"bkn-trace-core-v4",
		[]iprojectionoutbox.Item{
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 2, Payload: []byte(`{"state":"active"}`),
			},
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 3, Payload: []byte(`{"state":"completed"}`),
			},
			{
				AggregateType: "interaction", AggregateID: "int-1",
				AggregateVersion: 2, Payload: []byte(`{"state":"failed"}`),
			},
		},
	)
	if err == nil {
		t.Fatal("older aggregate version with conflicting payload must fail validation")
	}
	if requested {
		t.Fatal("contract conflict must be rejected before querying OpenSearch")
	}
}

func TestSinkClassifiesInvalidDocumentAsPermanent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "mapper_parsing_exception", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	sink := opensearchprojection.New(
		testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second),
		"bkn-trace-core",
	)

	err := sink.Project(context.Background(), iprojectionoutbox.Item{
		AggregateType: "evidence_event", AggregateID: "evt-invalid",
		AggregateVersion: 1, EventID: "evt-invalid", Payload: []byte(`{"broken":true}`),
	})
	if !iprojectionoutbox.IsPermanent(err) {
		t.Fatalf("invalid document error was not classified as permanent: %v", err)
	}
}

func TestSinkLeavesOpenSearchOutageRetryable(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	sink := opensearchprojection.New(
		testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second),
		"bkn-trace-core",
	)

	err := sink.Project(context.Background(), iprojectionoutbox.Item{
		AggregateType: "evidence_event", AggregateID: "evt-retry",
		AggregateVersion: 1, EventID: "evt-retry", Payload: []byte(`{"valid":true}`),
	})
	if err == nil || iprojectionoutbox.IsPermanent(err) {
		t.Fatalf("OpenSearch outage must remain retryable: %v", err)
	}
}

func TestCountVersionRefreshesIndexBeforeValidation(t *testing.T) {
	t.Parallel()

	var paths []string
	client := testopensearch.NewWithHTTPClient(t,
		"http://opensearch.test",
		opensearch.AuthConfig{},
		&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			paths = append(paths, request.Method+" "+request.URL.Path)
			body := `{"_shards":{"total":1,"successful":1,"failed":0}}`
			if request.URL.Path == "/bkn-trace-core-v4/_count" {
				body = `{"count":1,"_shards":{"total":1,"successful":1,"failed":0}}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(body)),
				Header:     make(http.Header),
			}, nil
		})},
	)
	sink := opensearchprojection.New(client, "bkn-trace-core")

	count, err := sink.CountVersion(context.Background(), "bkn-trace-core-v4")
	if err != nil || count != 1 {
		t.Fatalf("count rebuilt version: count=%d err=%v", count, err)
	}
	if len(paths) != 2 ||
		paths[0] != "GET /bkn-trace-core-v4/_refresh" ||
		paths[1] != "GET /bkn-trace-core-v4/_count" {
		t.Fatalf("version was not refreshed before validation: %#v", paths)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func assertOpaqueEnvelopeMapping(t *testing.T, properties map[string]any) {
	t.Helper()
	envelope, ok := properties["envelope"].(map[string]any)
	if !ok || envelope["type"] != "object" || envelope["dynamic"] != false {
		t.Fatalf("opaque producer envelopes must preserve source without expanding the index mapping: %#v", envelope)
	}
	if _, found := envelope["enabled"]; found {
		t.Fatal("envelope must retain already mapped legacy fields, rather than disabling the object")
	}
	if _, found := envelope["properties"]; found {
		t.Fatal("compatible envelope mapping must not redefine legacy field types")
	}
}

func TestOpaqueEnvelopeProjectionPreservesCompleteSource(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"event_id":"evt-opaque","owner":{"application_principal_id":"sdk","effective_subject_id":"user"},"envelope":{"event":{"payload":{"arbitrary_key":{"nested_value":[1,"two",null]}}},"owner":{"application_principal_id":"sdk"}}}`)
	var stored []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PUT /bkn-trace-core/_doc/evidence_event:evt-opaque":
			stored, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"result":"created"}`))
		case "POST /bkn-trace-core/_mget":
			_ = json.NewEncoder(w).Encode(map[string]any{"docs": []any{map[string]any{"_id": "evidence_event:evt-opaque", "found": true, "_source": json.RawMessage(stored)}}})
		default:
			t.Errorf("unexpected projection request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	item := iprojectionoutbox.Item{AggregateType: "evidence_event", AggregateID: "evt-opaque", AggregateVersion: 1, Payload: payload}
	if err := sink.Project(context.Background(), item); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, payload) {
		t.Fatal("projection must not flatten, redact, or remove opaque envelope content")
	}
	if err := sink.ValidateVersion(context.Background(), "bkn-trace-core", []iprojectionoutbox.Item{item}); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureBootstrapPreservesMixedAliasEnvelopeTypes(t *testing.T) {
	t.Parallel()
	patches := map[string]map[string]any{}
	var writes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /_alias/bkn-trace-core":
			_, _ = io.WriteString(w, `{"legacy":{"aliases":{"bkn-trace-core":{}}}}`)
		case "GET /bkn-trace-core/_mapping":
			_, _ = w.Write([]byte(`{"legacy":{"mappings":{"properties":{"envelope":{"type":"keyword"}}}},"object":{"mappings":{"properties":{"envelope":{"properties":{"legacy_field":{"type":"long"}}}}}},"unmapped":{"mappings":{"properties":{}}},"explicit":{"mappings":{"properties":{"envelope":{"type":"object"}}}},"nested":{"mappings":{"properties":{"envelope":{"type":"nested"}}}},"disabled":{"mappings":{"properties":{"envelope":{"type":"object","enabled":false}}}}}`))
		case "PUT /legacy/_mapping", "PUT /object/_mapping", "PUT /unmapped/_mapping", "PUT /explicit/_mapping", "PUT /nested/_mapping", "PUT /disabled/_mapping":
			var patch map[string]any
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				t.Error(err)
			}
			patches[r.URL.Path] = patch
			writes = append(writes, r.URL.Path)
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		default:
			t.Errorf("bootstrap must patch each concrete index compatibly without replacing alias: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
	if err := sink.EnsureBootstrap(context.Background(), "unused-new-version"); err != nil {
		t.Fatal(err)
	}
	if len(patches) != 6 {
		t.Fatalf("expected all six alias targets, got %v", patches)
	}
	wantWrites := []string{"/disabled/_mapping", "/explicit/_mapping", "/legacy/_mapping", "/nested/_mapping", "/object/_mapping", "/unmapped/_mapping"}
	for i, path := range wantWrites {
		if writes[i] != path {
			t.Fatalf("alias targets must be patched in stable order: %v", writes)
		}
	}
	for path, patch := range patches {
		props := patch["properties"].(map[string]any)
		if path == "/legacy/_mapping" || path == "/nested/_mapping" || path == "/disabled/_mapping" {
			if _, present := props["envelope"]; present {
				t.Fatal("legacy scalar envelope type must not be changed")
			}
		} else {
			assertOpaqueEnvelopeMapping(t, props)
		}
		if _, present := props["created_at"]; !present {
			t.Fatal("audit query mapping must still be applied")
		}
	}
}

func TestEnsureBootstrapStopsBeforeMappingWriteWhenMappingReadFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"outage", http.StatusServiceUnavailable, `{}`},
		{"invalid JSON", http.StatusOK, `invalid`},
		{"empty targets", http.StatusOK, `{}`},
		{"missing mapping", http.StatusOK, `{"legacy":{}}`},
		{"empty body", http.StatusOK, ``},
		{"malformed target mapping", http.StatusOK, `{"legacy":{"mappings":{"properties":{"envelope":{"type":12}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/_alias/bkn-trace-core" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method == http.MethodGet && r.URL.Path == "/bkn-trace-core/_mapping" {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				writes++
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			sink := opensearchprojection.New(testopensearch.New(t, server.URL, opensearch.AuthConfig{}, time.Second), "bkn-trace-core")
			if err := sink.EnsureBootstrap(context.Background(), "unused-new-version"); err == nil {
				t.Fatal("unknown existing mappings must not be assumed compatible")
			}
			if writes != 0 {
				t.Fatal("mapping read failure must not mutate existing index")
			}
		})
	}
}
