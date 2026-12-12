// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearchtraceaccess

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/internal/testopensearch"
	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/infra/opensearch"
)

type corruptColdSpanObjects struct{ data []byte }

func (store *corruptColdSpanObjects) ColdSpanObjectRef(id string) string { return "fixture/" + id }
func (store *corruptColdSpanObjects) PutArchiveObject(_ context.Context, _ string, data []byte) error {
	store.data = bytes.Clone(data)
	return nil
}
func (store *corruptColdSpanObjects) Read(context.Context, string) (io.ReadCloser, error) {
	data := bytes.Clone(store.data)
	data[len(data)-1] ^= 1
	return io.NopCloser(bytes.NewReader(data)), nil
}

func TestColdSpanChecksumFailureDoesNotPublishOrDelete(t *testing.T) {
	client := testopensearch.NewWithHTTPClient(t, "http://archive-test", opensearch.AuthConfig{}, &http.Client{Transport: archiveSafetyTransport(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unverified cold copy triggered OpenSearch request: %s %s", req.Method, req.URL.Path)
		return nil, nil
	})})
	store := NewColdSpanStore(client, "hot", &corruptColdSpanObjects{})
	err := store.archiveBatch(context.Background(), []coldSpan{{
		Document: opensearch.FrozenDocument{Index: "hot", ID: "fixture", SeqNo: new(int64(0)), PrimaryTerm: new(int64(1))},
		TraceID:  "trace-1", Source: []byte(`{"traceId":"trace-1","spanId":"span-1"}`),
	}})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("corrupt archived object accepted: %v", err)
	}
}
