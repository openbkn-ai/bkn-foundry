// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	interfacesmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func TestVegaBackendService_GetResourceByID(t *testing.T) {
	ctrl := gomock.NewController(t)
	vba := interfacesmock.NewMockVegaBackendAccess(ctrl)
	vbs := &vegaBackendService{vba: vba}
	resource := &interfaces.VegaResource{ID: "resource-1"}

	vba.EXPECT().GetResourceByID(gomock.Any(), resource.ID).Return(resource, nil)

	got, err := vbs.GetResourceByID(context.Background(), resource.ID)
	if err != nil {
		t.Fatalf("GetResourceByID() error = %v", err)
	}
	if got != resource {
		t.Fatalf("GetResourceByID() = %p, want %p", got, resource)
	}
}

func TestDatasetQueriesSelectCallerOrConceptProxy(t *testing.T) {
	caller := interfaces.AccountInfo{ID: "user-42", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	vba := interfacesmock.NewMockVegaBackendAccess(gomock.NewController(t))
	service := &vegaBackendService{vba: vba}
	params := &interfaces.ResourceDataQueryParams{
		Paging: interfaces.ResourceDataPagingRequest{Cursor: "cursor-1"},
	}
	vba.EXPECT().QueryResourceData(ctx, interfaces.BKN_DATASET_ID, params, false).
		Return(&interfaces.DatasetQueryResponse{}, nil)
	_, err := service.QueryResourceData(ctx, interfaces.BKN_DATASET_ID, params)
	require.NoError(t, err)

	proxyCtx := gomock.Cond(func(ctx context.Context) bool {
		proxy, ok := interfaces.ProxyAccountFromContext(ctx)
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == caller && ok &&
			proxy.ID == interfaces.ADMIN_ACCOUNT_ID && proxy.Type == interfaces.ADMIN_ACCOUNT_TYPE
	})
	want := &interfaces.DatasetQueryResponse{Entries: []map[string]any{
		{"id": "concept-1", "create_time": "2025-10-14T12:34:56.123Z", "update_time": "2025-10-14T20:34:56.456+08:00"},
		{"id": "concept-2", "update_time": "1970-01-01T00:00:00Z", "create_time": nil, "detail": map[string]any{"update_time": "2025-10-14T12:34:56Z"}},
	}}
	vba.EXPECT().QueryResourceData(proxyCtx, interfaces.BKN_DATASET_ID, params, true).Return(want, nil)
	got, err := service.QueryConceptDatasetData(ctx, params)
	require.NoError(t, err)
	require.Same(t, want, got)
	require.Equal(t, []map[string]any{
		{"id": "concept-1", "create_time": int64(1760445296123), "update_time": int64(1760445296456)},
		{"id": "concept-2", "update_time": int64(0), "create_time": nil, "detail": map[string]any{"update_time": "2025-10-14T12:34:56Z"}},
	}, got.Entries)

	vba.EXPECT().QueryResourceData(proxyCtx, interfaces.BKN_DATASET_ID, params, true).
		Return(&interfaces.DatasetQueryResponse{Entries: []map[string]any{{"update_time": json.Number("1760445296456")}}}, nil)
	_, err = service.QueryConceptDatasetData(ctx, params)
	require.ErrorContains(t, err, "update_time")

	denied := interfaces.NewDependencyError("vega", "resource_data", interfaces.DependencyForbidden, http.StatusForbidden)
	vba.EXPECT().QueryResourceData(proxyCtx, interfaces.BKN_DATASET_ID, params, true).Return(nil, denied)
	_, err = service.QueryConceptDatasetData(ctx, params)
	require.ErrorIs(t, err, denied)
}

func TestDatasetDeletesByQuerySelectCallerOrConceptProxy(t *testing.T) {
	vba := interfacesmock.NewMockVegaBackendAccess(gomock.NewController(t))
	service := &vegaBackendService{vba: vba}
	caller := interfaces.AccountInfo{ID: "editor", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	filter := map[string]any{"field": "kn_id", "operation": "==", "value": "kn-1", "value_from": "const"}

	vba.EXPECT().DeleteDatasetDocumentsByQuery(ctx, interfaces.BKN_DATASET_ID, filter, false).Return(nil)
	require.NoError(t, service.DeleteDatasetDocumentsByQuery(ctx, interfaces.BKN_DATASET_ID, filter))

	proxyCtx := gomock.Cond(func(ctx context.Context) bool {
		proxy, ok := interfaces.ProxyAccountFromContext(ctx)
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == caller && ok &&
			proxy.ID == interfaces.ADMIN_ACCOUNT_ID && proxy.Type == interfaces.ADMIN_ACCOUNT_TYPE
	})
	wantErr := errors.New("delete failed")
	vba.EXPECT().DeleteDatasetDocumentsByQuery(proxyCtx, interfaces.BKN_DATASET_ID, filter, true).Return(wantErr)
	require.ErrorIs(t, service.DeleteConceptDatasetDocumentsByQuery(ctx, filter), wantErr)
}

func TestSingleDatasetWritesSelectCallerOrConceptProxy(t *testing.T) {
	t.Setenv("TZ", "UTC")
	vba := interfacesmock.NewMockVegaBackendAccess(gomock.NewController(t))
	service := &vegaBackendService{vba: vba}
	caller := interfaces.AccountInfo{ID: "editor", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	document := interfaces.DatasetDocument{
		ID:       "document-1",
		Document: map[string]any{"_id": "document-1", "create_time": "2025-10-14T20:34:56.123+08:00", "update_time": nil},
	}

	vba.EXPECT().WriteDatasetDocument(ctx, interfaces.BKN_DATASET_ID, document.ID, document.Document, false).Return(nil)
	require.NoError(t, service.WriteDatasetDocument(ctx, interfaces.BKN_DATASET_ID, document))

	proxyCtx := gomock.Cond(func(ctx context.Context) bool {
		proxy, ok := interfaces.ProxyAccountFromContext(ctx)
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == caller && ok &&
			proxy.ID == interfaces.ADMIN_ACCOUNT_ID && proxy.Type == interfaces.ADMIN_ACCOUNT_TYPE
	})
	wantErr := errors.New("write failed")
	vba.EXPECT().WriteDatasetDocument(proxyCtx, interfaces.BKN_DATASET_ID, document.ID, document.Document, true).Return(wantErr)
	require.ErrorIs(t, service.WriteConceptDatasetDocument(ctx, document), wantErr)
}

func TestWriteDatasetDocumentsUsesPerBatchBoundedConcurrency(t *testing.T) {
	ctrl := gomock.NewController(t)
	access := interfacesmock.NewMockVegaBackendAccess(ctrl)
	service := &vegaBackendService{vba: access}
	var mu sync.Mutex
	inFlight := 0
	maximum := 0
	callCount := 0
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	access.EXPECT().WriteDatasetDocument(gomock.Any(), "dataset", gomock.Any(), gomock.Any(), false).
		DoAndReturn(func(_ context.Context, _, _ string, _ map[string]any, _ bool) error {
			mu.Lock()
			callCount++
			inFlight++
			maximum = max(maximum, inFlight)
			currentCall := callCount
			mu.Unlock()
			if currentCall <= 3 {
				started <- struct{}{}
			}
			<-release
			mu.Lock()
			inFlight--
			mu.Unlock()
			return nil
		}).Times(8)

	documents := make([]interfaces.DatasetDocument, 8)
	for index := range documents {
		documents[index] = interfaces.DatasetDocument{ID: string(rune('a' + index)), Document: map[string]any{}}
	}
	ctx := WithDatasetWriteConcurrency(context.Background(), 3)
	result := make(chan error, 1)
	go func() {
		result <- service.WriteDatasetDocuments(ctx, "dataset", documents)
	}()
	for range 3 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent Vega writes")
		}
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if maximum != 3 {
		t.Fatalf("maximum concurrency = %d, want 3", maximum)
	}
}

func TestWriteDatasetDocumentsStopsDispatchAfterFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	access := interfacesmock.NewMockVegaBackendAccess(ctrl)
	service := &vegaBackendService{vba: access}
	want := errors.New("write failed")
	access.EXPECT().WriteDatasetDocument(gomock.Any(), "dataset", gomock.Any(), gomock.Any(), false).
		Return(want).MaxTimes(2)
	documents := []interfaces.DatasetDocument{
		{ID: "a", Document: map[string]any{}},
		{ID: "b", Document: map[string]any{}},
		{ID: "c", Document: map[string]any{}},
	}
	ctx := WithDatasetWriteConcurrency(context.Background(), 1)
	if err := service.WriteDatasetDocuments(ctx, "dataset", documents); !errors.Is(err, want) {
		t.Fatalf("WriteDatasetDocuments() error = %v, want %v", err, want)
	}
}

func TestWriteDatasetDocumentsRemainsSequentialWithoutExecutor(t *testing.T) {
	ctrl := gomock.NewController(t)
	access := interfacesmock.NewMockVegaBackendAccess(ctrl)
	service := &vegaBackendService{vba: access}
	first := access.EXPECT().WriteDatasetDocument(gomock.Any(), "dataset", "a", gomock.Any(), false).Return(nil)
	access.EXPECT().WriteDatasetDocument(gomock.Any(), "dataset", "b", gomock.Any(), false).Return(nil).After(first)
	if err := service.WriteDatasetDocuments(context.Background(), "dataset", []interfaces.DatasetDocument{
		{ID: "a", Document: map[string]any{}},
		{ID: "b", Document: map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteDatasetDocumentsTracksFailedRequestByDocumentID(t *testing.T) {
	ctrl := gomock.NewController(t)
	access := interfacesmock.NewMockVegaBackendAccess(ctrl)
	service := &vegaBackendService{vba: access}
	want := errors.New("ambiguous Vega response")
	access.EXPECT().WriteDatasetDocument(gomock.Any(), "dataset", "doc-1", gomock.Any(), false).Return(want)
	ctx, tracker := WithDatasetWriteTracker(context.Background())
	err := service.WriteDatasetDocuments(ctx, "dataset", []interfaces.DatasetDocument{
		{ID: "doc-1", Document: map[string]any{"_id": "doc-1"}},
	})
	if !errors.Is(err, want) {
		t.Fatalf("WriteDatasetDocuments() error = %v, want %v", err, want)
	}
	ids := tracker.AttemptedDocumentIDs("dataset")
	if len(ids) != 1 || ids[0] != "doc-1" {
		t.Fatalf("attempted IDs = %v, want doc-1", ids)
	}
}

func TestDatasetWritersSelectIdentityExplicitly(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	access := interfacesmock.NewMockVegaBackendAccess(gomock.NewController(t))
	service := &vegaBackendService{vba: access}
	caller := interfaces.AccountInfo{ID: "editor", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	documents := []interfaces.DatasetDocument{
		{ID: "doc-1", Document: map[string]any{"_id": "doc-1", "update_time": "2025-10-14T12:34:56.123Z"}},
		{ID: "doc-2", Document: map[string]any{"_id": "doc-2", "create_time": "2025-10-14T20:34:56.456+08:00"}},
	}

	for _, document := range documents {
		access.EXPECT().WriteDatasetDocument(ctx, interfaces.BKN_DATASET_ID, document.ID, document.Document, false).Return(nil)
	}
	if err := service.WriteDatasetDocuments(ctx, interfaces.BKN_DATASET_ID, documents); err != nil {
		t.Fatal(err)
	}

	proxyCtx := gomock.Cond(func(ctx context.Context) bool {
		proxy, ok := interfaces.ProxyAccountFromContext(ctx)
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == caller && ok &&
			proxy.ID == interfaces.ADMIN_ACCOUNT_ID && proxy.Type == interfaces.ADMIN_ACCOUNT_TYPE
	})
	for _, document := range documents {
		access.EXPECT().WriteDatasetDocument(proxyCtx, interfaces.BKN_DATASET_ID, document.ID, document.Document, true).Return(nil)
	}
	require.NoError(t, service.WriteConceptDatasetDocuments(WithDatasetWriteConcurrency(ctx, 2), documents))
}

func TestNewDatasetDocumentFormatsTimestamps(t *testing.T) {
	input := map[string]any{
		"create_time": int64(1760445296123),
		"update_time": int64(1760445296450),
		"detail":      map[string]any{"update_time": int64(42)},
	}
	for _, tc := range []struct {
		zone, create, update string
	}{
		{"", "2025-10-14T12:34:56.123Z", "2025-10-14T12:34:56.45Z"},
		{"Asia/Shanghai", "2025-10-14T20:34:56.123+08:00", "2025-10-14T20:34:56.45+08:00"},
		{"America/New_York", "2025-10-14T08:34:56.123-04:00", "2025-10-14T08:34:56.45-04:00"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			t.Setenv("TZ", tc.zone)
			document, err := NewDatasetDocument("doc", input)
			require.NoError(t, err)
			require.Equal(t, map[string]any{
				"_id": "doc", "create_time": tc.create, "update_time": tc.update,
				"detail": map[string]any{"update_time": json.Number("42")},
			}, document.Document)
			require.Equal(t, int64(1760445296123), input["create_time"])
		})
	}
}

func TestNewDatasetDocumentRejectsInvalidTimestampAndTimeZone(t *testing.T) {
	t.Setenv("TZ", "")
	_, err := NewDatasetDocument("invalid", map[string]any{"update_time": json.Number("1760445296456.5")})
	require.ErrorContains(t, err, "update_time")

	t.Setenv("TZ", "Invalid/Zone")
	_, err = NewDatasetDocument("invalid", map[string]any{"create_time": int64(1760445296123)})
	require.ErrorContains(t, err, "load deployment time zone")
}

func TestNewDatasetDocumentKeepsMapPayloadAndID(t *testing.T) {
	document, err := NewDatasetDocument("doc-1", struct {
		Name   string `json:"name"`
		Hidden string `json:"-"`
	}{Name: "resource", Hidden: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if document.ID != "doc-1" || document.Document["_id"] != "doc-1" ||
		document.Document["name"] != "resource" {
		t.Fatalf("unexpected indexed document: %#v", document)
	}
	if _, exists := document.Document["Hidden"]; exists {
		t.Fatalf("non-persisted field leaked into index: %#v", document.Document)
	}
}

func TestNewDatasetDocumentPreservesExactJSONNumbers(t *testing.T) {
	input := json.RawMessage(`{"_id":"old","object":{"sequence":9007199254740993},"values":[1.234567890123456789]}`)
	document, err := NewDatasetDocument("doc-1", input)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(document.Document)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"_id":"doc-1","object":{"sequence":9007199254740993},"values":[1.234567890123456789]}`
	if string(encoded) != want {
		t.Fatalf("indexed document = %s, want %s", encoded, want)
	}
}

func TestDatasetDeletesByIDSelectCallerOrConceptProxy(t *testing.T) {
	access := interfacesmock.NewMockVegaBackendAccess(gomock.NewController(t))
	service := &vegaBackendService{vba: access}
	caller := interfaces.AccountInfo{ID: "editor", Type: interfaces.ACCESSOR_TYPE_USER}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	access.EXPECT().DeleteDatasetDocumentByID(ctx, interfaces.BKN_DATASET_ID, "document-1", false).Return(nil)
	require.NoError(t, service.DeleteDatasetDocumentByID(ctx, interfaces.BKN_DATASET_ID, "document-1"))

	proxyCtx := gomock.Cond(func(ctx context.Context) bool {
		proxy, ok := interfaces.ProxyAccountFromContext(ctx)
		return ctx.Value(interfaces.ACCOUNT_INFO_KEY) == caller && ok &&
			proxy.ID == interfaces.ADMIN_ACCOUNT_ID && proxy.Type == interfaces.ADMIN_ACCOUNT_TYPE
	})

	wantErr := errors.New("delete failed")
	access.EXPECT().DeleteDatasetDocumentByID(proxyCtx, interfaces.BKN_DATASET_ID, "document-1", true).Return(wantErr)
	require.ErrorIs(t, service.DeleteConceptDatasetDocumentByID(ctx, "document-1"), wantErr)
}
