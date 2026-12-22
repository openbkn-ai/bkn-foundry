// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/config"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	rowfiltersocket "github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
)

func TestRowFilterPublishedObjectTypeResolverUsesInternalCapabilityContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != rowFilterCapabilityPath {
			t.Fatalf("request = %s %s", request.Method, request.URL.Path)
		}
		if request.Header.Get(rowFilterAccountIDHeader) != "operator-1" || request.Header.Get(rowFilterAccountTypeHeader) != rowFilterOperatorAccountType {
			t.Fatalf("operator headers = (%q, %q)", request.Header.Get(rowFilterAccountIDHeader), request.Header.Get(rowFilterAccountTypeHeader))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object_type_ref":"kn-1/customer","published":true,"properties":{"region":{"display_name":"Sales region","type":"string","exact_filterable":true}}}`))
	}))
	defer server.Close()
	resolver, err := NewRowFilterPublishedObjectTypeResolver(config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second}, config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	capability, err := resolver.ResolvePublishedObjectType(t.Context(), "operator-1", "kn-1/customer")
	if err != nil {
		t.Fatal(err)
	}
	if !capability.Published || capability.Properties["region"].DisplayName != "Sales region" || capability.Properties["region"].Type != rowfiltersocket.ValueString || !capability.Properties["region"].ExactFilterable {
		t.Fatalf("capability = %+v", capability)
	}
}

func TestRowFilterPublishedObjectTypeResolverRejectsMismatchedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		_, _ = w.Write([]byte(`{"object_type_ref":"kn-1/order"}`))
	}))
	defer server.Close()
	resolver, err := NewRowFilterPublishedObjectTypeResolver(config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second}, config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolvePublishedObjectType(t.Context(), "operator-1", "kn-1/customer"); err == nil {
		t.Fatal("expected object type mismatch error")
	}
}

func TestRowFilterPublishedObjectTypeResolverAcceptsForwardCompatibleFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object_type_ref":"kn-1/customer","published":true,"properties":{},"future_capability":"ignored"}`))
	}))
	defer server.Close()
	resolver, err := NewRowFilterPublishedObjectTypeResolver(config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second}, config.UpstreamConfig{BaseURL: server.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolvePublishedObjectType(t.Context(), "operator-1", "kn-1/customer"); err != nil {
		t.Fatalf("forward-compatible capability response = %v", err)
	}
}

func TestRowFilterPublishedObjectTypeResolverRequiresOperator(t *testing.T) {
	resolver := &rowFilterPublishedObjectTypeResolver{endpoint: "http://unused.invalid", client: http.DefaultClient}
	if _, err := resolver.ResolvePublishedObjectType(t.Context(), "", "kn-1/customer"); err == nil {
		t.Fatal("expected missing operator error")
	}
}

func TestRelationResolverUsesBKNBackendUpstream(t *testing.T) {
	query := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("relation path must use the BKN backend upstream")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer query.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/bkn-backend/in/v1/data-permission-relations" || r.Header.Get(rowFilterAccountIDHeader) != "publisher" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"version":"path-v1","rows_read":2,"values":["a"]}`))
	}))
	defer backend.Close()
	resolver, err := NewRowFilterPublishedObjectTypeResolver(
		config.UpstreamConfig{BaseURL: query.URL, Timeout: time.Second},
		config.UpstreamConfig{BaseURL: backend.URL, Timeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := resolver.(datapolicy.RelationPathResolver).ResolveRelationPath(t.Context(), "publisher", datapolicy.RelationPathRequest{Path: datapolicy.RelationPath{Version: "path-v1"}})
	if err != nil || result.Version != "path-v1" || result.RowsRead != 2 || len(result.Values) != 1 {
		t.Fatalf("relation result: %+v, %v", result, err)
	}
}
