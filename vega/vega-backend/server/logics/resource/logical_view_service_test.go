// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

type prepareViewService struct {
	request           *interfaces.ResourceRequest
	metadataAtPrepare map[string]any
	sourceMetadata    map[string]any
	schemaDefinition  []*interfaces.Property
}

func (*prepareViewService) ValidateRequest(context.Context, *interfaces.ResourceRequest) error {
	return nil
}

func (viewService *prepareViewService) Prepare(_ context.Context, req *interfaces.ResourceRequest) (*interfaces.PreparedLogicalView, error) {
	viewService.request = req
	viewService.metadataAtPrepare = req.SourceMetadata
	prepared := &interfaces.PreparedLogicalView{
		LogicalType: interfaces.LogicalType_Derived, Definition: req.LogicalViewDefinition,
		SourceMetadata: viewService.sourceMetadata, SchemaDefinition: viewService.schemaDefinition,
	}
	if req.LogicalViewDefinition != nil {
		definition, err := interfaces.DecodeDerivedLogicalViewDefinition(req.LogicalViewDefinition)
		if err != nil {
			return nil, err
		}
		prepared.Definition = definition
	}
	if prepared.SchemaDefinition == nil {
		prepared.SchemaDefinition = []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}
	}
	return prepared, nil
}

func (*prepareViewService) QueryWithPaging(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("query is not expected")
}

func (*prepareViewService) PreviewQueryView(context.Context, *interfaces.ResourceRequest) (*interfaces.ResourcePreview, error) {
	return nil, errors.New("preview is not expected")
}

func (*prepareViewService) PrepareQuerySources(context.Context, interfaces.QueryFormat, any, []*interfaces.Resource) (*interfaces.PreparedQuerySources, error) {
	return nil, errors.New("SQL preparation is not expected")
}

func TestLogicalViewServiceEntryPoints(t *testing.T) {
	previous := GetLogicalViewService()
	t.Cleanup(func() { SetLogicalViewService(previous) })
	ctx := context.Background()
	req := &interfaces.ResourceRequest{}
	view := &interfaces.Resource{}
	params := &interfaces.ResourceDataQueryParams{}

	SetLogicalViewService(nil)
	for _, err := range []error{
		ValidateLogicalViewRequest(ctx, req),
		func() error { _, err := PrepareLogicalView(ctx, req); return err }(),
		func() error {
			result, err := QueryLogicalViewWithPaging(ctx, view, params)
			assert.Nil(t, result)
			return err
		}(),
	} {
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusNotImplemented, httpErr.HTTPCode)
	}

	service := &prepareViewService{sourceMetadata: map[string]any{
		"source_resource": map[string]any{"original_name": "orders"},
	}}
	SetLogicalViewService(service)
	require.NoError(t, ValidateLogicalViewRequest(ctx, req))
	prepared, err := PrepareLogicalView(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, req, service.request)
	assert.Equal(t, interfaces.LogicalType_Derived, prepared.LogicalType)
	assert.Equal(t, []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}, prepared.SchemaDefinition)
	result, err := QueryLogicalViewWithPaging(ctx, view, params)
	assert.Nil(t, result)
	assert.EqualError(t, err, "query is not expected")
}

func TestResourceServiceCreateLogicalViewSourceMetadata(t *testing.T) {
	viewService := &prepareViewService{sourceMetadata: map[string]any{
		"source_resource": map[string]any{"original_name": "orders"},
	}}
	previous := GetLogicalViewService()
	SetLogicalViewService(viewService)
	t.Cleanup(func() { SetLogicalViewService(previous) })

	rs, mockRA, _, _, _, _, _ := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
			assert.Equal(t, viewService.sourceMetadata, got.SourceMetadata)
			assert.Equal(t, interfaces.LogicalType_Derived, got.LogicType)
			assert.JSONEq(t, `{"source_resource_id":"source-1","source_resource_ids":["source-1"]}`, got.LogicDefinitionStr)
			return nil
		})

	_, err := rs.Create(context.Background(), &interfaces.ResourceRequest{
		CatalogID: "cat1", Name: "view", Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:           interfaces.LogicalType_Derived,
		LogicalViewDefinition: map[string]any{"source_resource_id": "source-1"},
		SchemaDefinition:      []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		SourceMetadata:        map[string]any{"injected": true},
	})
	require.NoError(t, err)
	assert.Nil(t, viewService.metadataAtPrepare)
}

func TestResourceServiceCreateLogicalViewRejectsMissingPreparedSourceMetadata(t *testing.T) {
	viewService := &prepareViewService{}
	previous := GetLogicalViewService()
	SetLogicalViewService(viewService)
	t.Cleanup(func() { SetLogicalViewService(previous) })

	rs, _, _, _, _, _, _ := newTestService(t)
	_, err := rs.Create(context.Background(), &interfaces.ResourceRequest{
		CatalogID: "cat1", Name: "view", Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:           interfaces.LogicalType_Derived,
		LogicalViewDefinition: map[string]any{"source_resource_id": "source-1"},
		SchemaDefinition:      []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		SourceMetadata:        map[string]any{"source_resource": map[string]any{"original_name": "forged"}},
	})
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	assert.Nil(t, viewService.metadataAtPrepare)
}

func TestPrepareLogicalViewRejectsIncompleteSourceMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
	}{
		{name: "missing snapshot", metadata: map[string]any{"properties": map[string]any{}}},
		{name: "empty snapshot", metadata: map[string]any{"source_resource": map[string]any{}}},
		{name: "invalid snapshot", metadata: map[string]any{"source_resource": "orders"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewService := &prepareViewService{sourceMetadata: tc.metadata}
			previous := GetLogicalViewService()
			SetLogicalViewService(viewService)
			t.Cleanup(func() { SetLogicalViewService(previous) })

			req := &interfaces.ResourceRequest{SourceMetadata: map[string]any{"source_resource": map[string]any{"original_name": "forged"}}}
			prepared, err := PrepareLogicalView(context.Background(), req)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
			assert.Nil(t, prepared)
			assert.Nil(t, viewService.metadataAtPrepare)
		})
	}
}

func TestResourceServiceUpdateLogicalViewSourceMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		definition              map[string]any
		storedDefinition        any
		schema                  []*interfaces.Property
		storedSchema            []*interfaces.Property
		requestSchema           []*interfaces.Property
		wantBuildCheck          bool
		withoutPreparedMetadata bool
	}{
		{
			name:       "preserves scanned statistics for metadata-only update",
			definition: map[string]any{"source_resource_id": "source-1"},
		},
		{
			name:       "empty stored property containers preserve scanned statistics",
			definition: map[string]any{"source_resource_id": "source-1"},
			storedSchema: []*interfaces.Property{{
				Name: "id", Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{}, Attributes: map[string]any{},
			}},
		},
		{
			name: "preserves scanned statistics with a fixed filter",
			definition: map[string]any{"source_resource_id": "source-1",
				"filter_condition": map[string]any{"operation": "eq", "value": json.Number("1.0")}},
			storedDefinition: map[string]any{"source_resource_id": "source-1",
				"filter_condition": map[string]any{"operation": "eq", "value": float64(1)}},
		},
		{
			name:                    "rejects update when prepare does not provide metadata",
			definition:              map[string]any{"source_resource_id": "source-1"},
			withoutPreparedMetadata: true,
		},
		{
			name:           "clears scanned statistics when definition changes",
			definition:     map[string]any{"source_resource_id": "source-2"},
			wantBuildCheck: true,
		},
		{
			name:           "clears scanned statistics when public schema changes",
			definition:     map[string]any{"source_resource_id": "source-1"},
			schema:         []*interfaces.Property{{Name: "alias", Type: interfaces.DataType_String}},
			wantBuildCheck: true,
		},
		{
			name:       "inherited features do not turn a name edit into a build change",
			definition: map[string]any{"source_resource_id": "source-1"},
			schema: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword}}}},
			storedSchema: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{}}}}},
			requestSchema: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewService := &prepareViewService{schemaDefinition: tc.schema, sourceMetadata: map[string]any{
				"properties":      map[string]any{},
				"source_resource": map[string]any{"original_name": "current.orders"},
			}}
			if tc.withoutPreparedMetadata {
				viewService.sourceMetadata = nil
			}
			previous := GetLogicalViewService()
			SetLogicalViewService(viewService)
			t.Cleanup(func() { SetLogicalViewService(previous) })

			rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
			if !tc.withoutPreparedMetadata {
				expectResourceServiceTransaction(t, rs, true)
			}
			mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			if !tc.withoutPreparedMetadata {
				mockCS.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
			}
			if tc.wantBuildCheck {
				mockBTA.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
			}
			storedSchema := tc.storedSchema
			if storedSchema == nil {
				storedSchema = []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}
			}
			storedDefinition := tc.storedDefinition
			if storedDefinition == nil {
				storedDefinition = map[string]any{"source_resource_id": "source-1"}
			}
			count, countTime := int64(6), int64(100)
			resource := &interfaces.Resource{
				RowCount: &count, RowCountTime: &countTime,
				ID: "r1", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				Name: "orders", LogicalType: interfaces.LogicalType_Derived,
				LogicalViewDefinition: storedDefinition,
				SchemaDefinition:      storedSchema,
				SourceMetadata: map[string]any{
					"properties":      map[string]any{"row_count": 6},
					"source_resource": map[string]any{"original_name": "old.orders"},
				},
			}
			if !tc.withoutPreparedMetadata {
				if tc.wantBuildCheck {
					mockRA.EXPECT().UpdateRowCount(gomock.Any(), gomock.Not(gomock.Nil()), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
						assert.Nil(t, got.RowCount)
						assert.Nil(t, got.RowCountTime)
						return 1, nil
					})
				}
				mockRA.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), int64(0)).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
						assert.Equal(t, map[string]any{}, got.SourceMetadata["properties"])
						assert.Equal(t, int64(6), *got.RowCount)
						assert.Equal(t, int64(100), *got.RowCountTime)
						assert.Equal(t, viewService.sourceMetadata["source_resource"], got.SourceMetadata["source_resource"])
						assert.NotContains(t, got.SourceMetadata, "injected")
						assert.Equal(t, interfaces.LogicalType_Derived, got.LogicType)
						expected := make(map[string]any, len(tc.definition)+1)
						for key, value := range tc.definition {
							expected[key] = value
						}
						expected["source_resource_ids"] = []any{tc.definition["source_resource_id"]}
						storedJSON, err := json.Marshal(expected)
						require.NoError(t, err)
						assert.JSONEq(t, string(storedJSON), got.LogicDefinitionStr)
						return 1, nil
					})
			}
			requestedSchema := tc.schema
			if requestedSchema == nil {
				requestedSchema = []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}
			}
			if tc.requestSchema != nil {
				requestedSchema = tc.requestSchema
			}
			err := updateResourceForTest(t, rs, resource, &interfaces.ResourceRequest{
				CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				Name: "renamed orders", LogicalType: interfaces.LogicalType_Derived,
				LogicalViewDefinition: tc.definition,
				SchemaDefinition:      requestedSchema,
				SourceMetadata:        map[string]any{"properties": map[string]any{"row_count": 999}, "injected": true},
			})
			if tc.withoutPreparedMetadata {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
			} else {
				require.NoError(t, err)
			}
			assert.Nil(t, viewService.metadataAtPrepare)
		})
	}
}

func TestResourceServiceUpdateStoresPreparedQueryDefinition(t *testing.T) {
	ctx := t.Context()
	views := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(views)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	rs, ra, permissions, _, _, catalogs, builds := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	catalogs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
	builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)

	ra.EXPECT().GetByID(gomock.Any(), nil, "view").Return(&interfaces.Resource{
		ID: "view", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
		LogicType: interfaces.LogicalType_Query, UpdateTime: 41,
		LogicDefinitionStr: `{"query_format":"sql","query":"SELECT id FROM {{old}}","source_resource_ids":["old"]}`,
	}, nil)
	const query = "SELECT id FROM {{replacement}}"
	rawDefinition := map[string]any{"query_format": "sql", "query": query, "source_resource_ids": []string{"injected"}}
	confirmedField := &interfaces.Property{
		Name: "id", Type: interfaces.DataType_Integer, DisplayName: "Order ID",
		Description: "Order identifier", Filterable: new(false),
	}
	preparedField := *confirmedField
	preparedFilterable := new(false)
	preparedField.Filterable = preparedFilterable
	preparedField.OriginalType = "bigint"
	request := &interfaces.ResourceRequest{
		ID: "view", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
		LogicalType: interfaces.LogicalType_Query, LogicalViewDefinition: rawDefinition,
		SchemaDefinition: []*interfaces.Property{confirmedField}, ExpectedUpdateTime: 41,
	}
	views.EXPECT().Prepare(gomock.Any(), request).Return(&interfaces.PreparedLogicalView{
		LogicalType: interfaces.LogicalType_Query,
		Definition: &interfaces.QueryLogicalViewDefinition{
			QueryFormat: interfaces.QueryFormatSQL, Query: query, SourceResourceIDs: []string{"replacement"},
		},
		SchemaDefinition: []*interfaces.Property{&preparedField},
	}, nil)
	ra.EXPECT().UpdateRowCount(gomock.Any(), gomock.Not(nil), gomock.Any(), gomock.Any()).Return(int64(1), nil)
	ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), request.ExpectedUpdateTime).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, stored *interfaces.Resource, _ int64) (int64, error) {
			assert.JSONEq(t, `{"query_format":"sql","query":"SELECT id FROM {{replacement}}","source_resource_ids":["replacement"]}`, stored.LogicDefinitionStr)
			require.Len(t, stored.SchemaDefinition, 1)
			field := stored.SchemaDefinition[0]
			assert.Equal(t, "Order ID", field.DisplayName)
			assert.Equal(t, "Order identifier", field.Description)
			assert.Equal(t, "bigint", field.OriginalType)
			assert.Same(t, preparedFilterable, field.Filterable)
			assert.False(t, field.EffectiveFilterable())
			return 1, nil
		})

	require.NoError(t, rs.Update(ctx, request))
	assert.Equal(t, []string{"injected"}, rawDefinition["source_resource_ids"])
	assert.Empty(t, request.SchemaDefinition[0].OriginalType)
}

func TestResourceServiceUpdateQueryViewFieldMetadata(t *testing.T) {
	for _, tc := range []struct {
		name         string
		outputType   string
		wantRowReset bool
	}{
		{name: "metadata update preserves row count", outputType: interfaces.DataType_Integer},
		{name: "output type change clears row count", outputType: interfaces.DataType_String, wantRowReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			views := vmock.NewMockLogicalViewService(gomock.NewController(t))
			previous := GetLogicalViewService()
			SetLogicalViewService(views)
			t.Cleanup(func() { SetLogicalViewService(previous) })

			rs, ra, permissions, _, _, catalogs, builds := newTestService(t)
			expectResourceServiceTransaction(t, rs, true)
			permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			catalogs.EXPECT().CheckExistByID(gomock.Any(), "cat1").Return(true, nil)
			count, countTime := int64(6), int64(100)
			resource := &interfaces.Resource{
				ID: "view", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				LogicType: interfaces.LogicalType_Query, UpdateTime: 41, RowCount: &count, RowCountTime: &countTime,
				LogicDefinitionStr: `{"query_format":"sql","query":"SELECT id FROM {{orders}}","source_resource_ids":["orders"]}`,
				SchemaDefinition: []*interfaces.Property{{
					Name: "id", Type: interfaces.DataType_Integer, DisplayName: "Old label",
					Description: "Old description", Filterable: new(true),
				}},
			}
			ra.EXPECT().GetByID(gomock.Any(), nil, "view").Return(resource, nil)
			field := &interfaces.Property{
				Name: "id", Type: tc.outputType, DisplayName: "Order ID",
				Description: "Order identifier", Filterable: new(false),
			}
			const query = "SELECT id FROM {{orders}}"
			req := &interfaces.ResourceRequest{
				ID: "view", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				LogicalType: interfaces.LogicalType_Query, ExpectedUpdateTime: 41,
				LogicalViewDefinition: &interfaces.QueryLogicalViewDefinition{QueryFormat: interfaces.QueryFormatSQL, Query: query},
				SchemaDefinition:      []*interfaces.Property{field},
			}
			views.EXPECT().Prepare(gomock.Any(), req).Return(&interfaces.PreparedLogicalView{
				LogicalType: interfaces.LogicalType_Query,
				Definition: &interfaces.QueryLogicalViewDefinition{
					QueryFormat: interfaces.QueryFormatSQL, Query: query, SourceResourceIDs: []string{"orders"},
				},
				SchemaDefinition: []*interfaces.Property{field},
			}, nil)
			if tc.wantRowReset {
				builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
				ra.EXPECT().UpdateRowCount(gomock.Any(), gomock.Not(nil), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
						assert.Nil(t, got.RowCount)
						assert.Nil(t, got.RowCountTime)
						return 1, nil
					})
			}
			ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), req.ExpectedUpdateTime).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) (int64, error) {
					assert.Equal(t, "Order ID", got.SchemaDefinition[0].DisplayName)
					assert.Equal(t, "Order identifier", got.SchemaDefinition[0].Description)
					assert.False(t, got.SchemaDefinition[0].EffectiveFilterable())
					assert.Equal(t, new(int64(6)), got.RowCount)
					assert.Equal(t, new(int64(100)), got.RowCountTime)
					return 1, nil
				})

			require.NoError(t, rs.Update(t.Context(), req))
		})
	}
}

func TestResourceServiceInternalCreateStoresLogicFields(t *testing.T) {
	previous := GetLogicalViewService()
	SetLogicalViewService(&prepareViewService{sourceMetadata: map[string]any{"source_resource": map[string]any{"original_name": "orders"}}})
	t.Cleanup(func() { SetLogicalViewService(previous) })
	rs, ra, _, _, _, _, _ := newTestService(t)
	expectResourceServiceTransaction(t, rs, true)
	ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
		assert.Equal(t, interfaces.LogicalType_Derived, got.LogicType)
		assert.JSONEq(t, `{"source_resource_id":"source-1","source_resource_ids":["source-1"]}`, got.LogicDefinitionStr)
		return nil
	})
	got, err := rs.InternalCreate(t.Context(), &interfaces.ResourceRequest{
		ID: "view", CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:           interfaces.LogicalType_Derived,
		LogicalViewDefinition: &interfaces.DerivedLogicalViewDefinition{SourceResourceID: "source-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, interfaces.LogicalType_Derived, got.LogicalType)
	require.NotNil(t, got.LogicalViewDefinition)
}

func TestResourceServicePreview(t *testing.T) {
	ctx := t.Context()
	rs := &resourceService{}
	previous := GetLogicalViewService()
	t.Cleanup(func() { SetLogicalViewService(previous) })
	SetLogicalViewService(nil)
	draft := &interfaces.ResourceRequest{
		CatalogID: "catalog", Category: interfaces.ResourceCategoryLogicalView, LogicalType: interfaces.LogicalType_Query,
		LogicalViewDefinition: map[string]any{"query_format": "sql", "query": "SELECT a FROM {{new_table}}"},
	}
	_, err := rs.Preview(ctx, draft)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, http.StatusNotImplemented, failure.HTTPCode)

	mock := vmock.NewMockLogicalViewService(gomock.NewController(t))
	SetLogicalViewService(mock)
	for _, invalid := range []*interfaces.ResourceRequest{
		{Category: draft.Category, LogicalType: draft.LogicalType},
		{CatalogID: draft.CatalogID},
		{CatalogID: draft.CatalogID, Category: interfaces.ResourceCategoryFile},
		{CatalogID: draft.CatalogID, Category: draft.Category},
		{CatalogID: draft.CatalogID, Category: draft.Category, LogicalType: interfaces.LogicalType_Composite},
	} {
		_, err := rs.Preview(ctx, invalid)
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
	}

	want := &interfaces.ResourcePreview{Entries: []map[string]any{}}
	mock.EXPECT().PreviewQueryView(ctx, draft).Return(want, nil)
	got, err := rs.Preview(ctx, draft)
	require.NoError(t, err)
	assert.Same(t, want, got)
}
