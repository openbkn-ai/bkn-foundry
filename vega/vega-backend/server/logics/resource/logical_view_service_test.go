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
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

type prepareViewService struct {
	request           *interfaces.CreateResourceRequest
	catalog           *interfaces.Catalog
	metadataAtPrepare map[string]any
	sourceMetadata    map[string]any
	schemaDefinition  []*interfaces.Property
	buildChanged      bool
	prepareErr        error
}

func (*prepareViewService) ValidateRequest(context.Context, *interfaces.CreateResourceRequest) error {
	return nil
}

func (viewService *prepareViewService) Prepare(_ context.Context, req *interfaces.CreateResourceRequest, catalog *interfaces.Catalog) (*interfaces.PreparedLogicalView, error) {
	viewService.request = req
	viewService.catalog = catalog
	viewService.metadataAtPrepare = req.SourceMetadata
	if viewService.prepareErr != nil {
		return nil, viewService.prepareErr
	}
	prepared := &interfaces.PreparedLogicalView{
		LogicalType: "derived", Definition: req.LogicalViewDefinition,
		SourceMetadata: viewService.sourceMetadata, SchemaDefinition: viewService.schemaDefinition,
	}
	if req.LogicalViewDefinition != nil {
		definition, err := decodeViewDefinitionFixture(req.LogicalViewDefinition)
		if err != nil {
			return nil, err
		}
		definition["source_resource_ids"] = []any{definition["source_resource_id"]}
		prepared.Definition = definition
	}
	if prepared.SchemaDefinition == nil {
		prepared.SchemaDefinition = []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}
	}
	return prepared, nil
}

func (*prepareViewService) DescribeLogicalView(resource *interfaces.Resource) interfaces.LogicalViewDetail {
	definition, _ := decodeViewDefinitionFixture(resource.LogicalViewDefinition)
	var ids []string
	if id, _ := definition["source_resource_id"].(string); id != "" {
		ids = []string{id}
	}
	delete(definition, "source_resource_ids")
	return interfaces.LogicalViewDetail{Definition: definition, SourceResourceIDs: ids, SourceMetadata: resource.SourceMetadata}
}

func (viewService *prepareViewService) LogicalViewChangedForBuild(*interfaces.Resource, *interfaces.PreparedLogicalView) bool {
	return viewService.buildChanged
}

func (*prepareViewService) ValidateIndexSource(context.Context, *interfaces.Resource) error {
	return errors.New("index source validation is not expected")
}

func decodeViewDefinitionFixture(raw any) (map[string]any, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var definition map[string]any
	err = jsoncodec.Unmarshal(data, &definition)
	return definition, err
}

func (*prepareViewService) QueryWithPaging(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("query is not expected")
}

func (*prepareViewService) PreviewLogicalView(context.Context, *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
	return nil, errors.New("preview is not expected")
}

func (*prepareViewService) PrepareSQLQuery(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
	return nil, errors.New("SQL preparation is not expected")
}

func (*prepareViewService) PrepareDSLQuery(context.Context, map[string]any, *interfaces.Resource, interfaces.PagingMode) (*interfaces.PreparedDSLQuery, error) {
	return nil, errors.New("DSL preparation is not expected")
}

func (*prepareViewService) ValidateSQLCursor(context.Context, []*interfaces.Resource, any) error {
	return errors.New("SQL cursor validation is not expected")
}

func (*prepareViewService) ValidateSQLCursorSources(context.Context, []*interfaces.Resource, any, *interfaces.Catalog, interfaces.TableConnector) error {
	return errors.New("SQL cursor source validation is not expected")
}

func (*prepareViewService) ValidateRawDSLCursor(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor validation is not expected")
}

func (*prepareViewService) ValidateRawDSLCursorSource(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor source validation is not expected")
}

func (*prepareViewService) NormalizeSQLViewData(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryResult) error {
	return errors.New("SQL view result normalization is not expected")
}

func (*prepareViewService) ApplySQLViewProbe(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) (*interfaces.PreparedSQLQuery, error) {
	return nil, errors.New("SQL view probe is not expected")
}

func (*prepareViewService) FinishSQLViewDraft(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) error {
	return errors.New("SQL view draft completion is not expected")
}

func (*prepareViewService) ProjectRawDSLResult(context.Context, any, *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("DSL result projection is not expected")
}

func TestLogicalViewServiceEntryPoints(t *testing.T) {
	previous := GetLogicalViewService()
	t.Cleanup(func() { SetLogicalViewService(previous) })
	ctx := context.Background()
	req := &interfaces.CreateResourceRequest{LogicalViewDefinition: map[string]any{"source_resource_id": "source-1"}}
	catalog := &interfaces.Catalog{}
	view := &interfaces.Resource{}
	params := &interfaces.ResourceDataQueryParams{}

	SetLogicalViewService(nil)
	for _, err := range []error{
		ValidateLogicalViewRequest(ctx, req),
		func() error { _, err := PrepareLogicalView(ctx, req, catalog); return err }(),
		func() error {
			result, err := QueryLogicalViewWithPaging(ctx, view, params, nil)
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
	prepared, err := PrepareLogicalView(ctx, req, catalog)
	require.NoError(t, err)
	assert.Equal(t, req, service.request)
	assert.Equal(t, "derived", prepared.LogicalType)
	assert.Equal(t, []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}}, prepared.SchemaDefinition)
	result, err := QueryLogicalViewWithPaging(ctx, view, params, nil)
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

	rs, mockRA, _, _, _, catalogs, _ := newTestService(t)
	catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
	catalogs.EXPECT().GetAuthorizedCatalog(gomock.Any(), catalog.ID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, false).Return(catalog, nil)
	expectResourceServiceTransaction(t, rs, true)
	mockRA.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
			assert.Equal(t, viewService.sourceMetadata, got.SourceMetadata)
			assert.Equal(t, "derived", got.LogicType)
			assert.JSONEq(t, `{"source_resource_id":"source-1","source_resource_ids":["source-1"]}`, got.LogicDefinitionStr)
			return nil
		})

	_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
		CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{Name: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:           "derived",
		LogicalViewDefinition: map[string]any{"source_resource_id": "source-1"},
		SchemaDefinition:      []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		SourceMetadata:        map[string]any{"injected": true},
	})
	require.NoError(t, err)
	assert.Nil(t, viewService.metadataAtPrepare)
	assert.Same(t, catalog, viewService.catalog)
}

func TestResourceServiceCreateCompositeViewStoresIndexConfig(t *testing.T) {
	ctx := t.Context()
	views := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(views)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	rs, ra, _, _, _, catalogs, _ := newTestService(t)
	catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
	catalogs.EXPECT().GetAuthorizedCatalog(gomock.Any(), catalog.ID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, false).Return(catalog, nil)
	expectResourceServiceTransaction(t, rs, true)
	schema := []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer, Filterable: new(true)}}
	definition := json.RawMessage(`{"id":"view","type":"union_all","inputs":[{"id":"a","type":"resource","resource_id":"a","columns":[{"source_field":"id","output_field":"id"}]},{"id":"b","type":"resource","resource_id":"b","columns":[{"source_field":"id","output_field":"id"}]}]}`)
	req := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{Name: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "composite",
		LogicalViewDefinition: definition,
		SchemaDefinition:      schema,
		IndexConfig:           &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}},
	}
	views.EXPECT().Prepare(gomock.Any(), gomock.Any(), catalog).Return(&interfaces.PreparedLogicalView{
		LogicalType: "composite", Definition: definition, SchemaDefinition: schema,
	}, nil)
	views.EXPECT().DescribeLogicalView(gomock.Any()).Return(interfaces.LogicalViewDetail{Definition: definition})
	ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
		assert.Equal(t, req.IndexConfig, got.IndexConfig)
		assert.Equal(t, "composite", got.LogicType)
		return nil
	})

	got, err := rs.Create(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, req.IndexConfig, got.IndexConfig)
	assert.Equal(t, []string{"id"}, req.IndexConfig.PrimaryKeyFields)
}

func TestResourceServiceCreateLogicalViewRejectsMissingPreparedDefinition(t *testing.T) {
	viewService := &prepareViewService{}
	previous := GetLogicalViewService()
	SetLogicalViewService(viewService)
	t.Cleanup(func() { SetLogicalViewService(previous) })

	rs, _, _, _, _, catalogs, _ := newTestService(t)
	catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
	catalogs.EXPECT().GetAuthorizedCatalog(gomock.Any(), catalog.ID, []string{interfaces.OPERATION_TYPE_RESOURCE_MANAGE}, false).Return(catalog, nil)
	_, err := rs.Create(context.Background(), &interfaces.CreateResourceRequest{
		CatalogID: "cat1", EntityMetadata: interfaces.EntityMetadata{Name: "view"}, Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:      "derived",
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_String}},
		SourceMetadata:   map[string]any{"source_resource": map[string]any{"original_name": "forged"}},
	})
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	assert.Equal(t, "failed to encode resource definition", httpErr.ErrorDetails)
	assert.Nil(t, viewService.metadataAtPrepare)
}

func TestPrepareLogicalViewPropagatesExtensionError(t *testing.T) {
	ctx := t.Context()
	service := vmock.NewMockLogicalViewService(gomock.NewController(t))
	previous := GetLogicalViewService()
	SetLogicalViewService(service)
	t.Cleanup(func() { SetLogicalViewService(previous) })
	req := &interfaces.CreateResourceRequest{SourceMetadata: map[string]any{"injected": true}}
	want := *req
	want.SourceMetadata = nil
	catalog := &interfaces.Catalog{}
	failure := errors.New("invalid view schema")
	service.EXPECT().Prepare(ctx, &want, catalog).Return(nil, failure)

	prepared, err := PrepareLogicalView(ctx, req, catalog)

	require.ErrorIs(t, err, failure)
	assert.Nil(t, prepared)
	assert.Equal(t, map[string]any{"injected": true}, req.SourceMetadata)
}

func TestLogicalViewUpdateUsesResolvedService(t *testing.T) {
	ctx := t.Context()
	rs, _, _, _, _, catalogs, _ := newTestService(t)
	req := &interfaces.UpdateResourceRequest{
		LogicalViewDefinition: json.RawMessage(`{"source_resource_id":"orders"}`),
	}
	stored := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "derived",
		LogicalViewDefinition: json.RawMessage(`{"source_resource_id":"previous"}`),
	}
	previous := GetLogicalViewService()
	t.Cleanup(func() { SetLogicalViewService(previous) })
	SetLogicalViewService(nil)

	changed, prepared, err := rs.validateResourceUpdateScope(ctx, stored, req)
	var unavailable *httperrors.HTTPError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, http.StatusNotImplemented, unavailable.HTTPCode)
	assert.False(t, changed)
	assert.Nil(t, prepared)

	lvs := vmock.NewMockLogicalViewService(gomock.NewController(t))
	SetLogicalViewService(lvs)
	draft := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "derived",
		LogicalViewDefinition: req.LogicalViewDefinition,
	}
	preparedView := &interfaces.PreparedLogicalView{
		LogicalType:      stored.LogicalType,
		Definition:       json.RawMessage(`{"source_resource_id":"orders","source_resource_ids":["orders"]}`),
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
	}
	catalog := &interfaces.Catalog{ID: stored.CatalogID, ConnectorType: "test-table", Enabled: true}
	gomock.InOrder(
		catalogs.EXPECT().InternalGetByID(ctx, stored.CatalogID, false).Return(catalog, nil),
		lvs.EXPECT().Prepare(ctx, draft, catalog).DoAndReturn(func(context.Context, *interfaces.CreateResourceRequest, *interfaces.Catalog) (*interfaces.PreparedLogicalView, error) {
			SetLogicalViewService(nil)
			return preparedView, nil
		}),
		lvs.EXPECT().LogicalViewChangedForBuild(stored, preparedView).Return(false),
	)

	changed, prepared, err = rs.validateResourceUpdateScope(ctx, stored, req)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Same(t, preparedView, prepared)
}

func TestResourceServiceUpdateLogicalViewSourceMetadata(t *testing.T) {
	for _, tc := range []struct {
		name             string
		definition       map[string]any
		storedDefinition any
		schema           []*interfaces.Property
		storedSchema     []*interfaces.Property
		requestSchema    []*interfaces.Property
		wantBuildCheck   bool
		prepareErr       error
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
			name:       "returns schema validation failure from prepare",
			definition: map[string]any{"source_resource_id": "source-1"},
			prepareErr: errors.New("invalid view schema"),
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
			}, buildChanged: tc.wantBuildCheck, prepareErr: tc.prepareErr}
			previous := GetLogicalViewService()
			SetLogicalViewService(viewService)
			t.Cleanup(func() { SetLogicalViewService(previous) })

			rs, mockRA, mockPS, _, _, mockCS, mockBTA := newTestService(t)
			if tc.prepareErr == nil {
				expectResourceServiceTransaction(t, rs, true)
			}
			mockPS.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			mockCS.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(
				&interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}, nil)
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
				EntityMetadata: interfaces.EntityMetadata{
					ID:   "r1",
					Name: "orders",
				}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				LogicalType:           "derived",
				LogicalViewDefinition: storedDefinition,
				SchemaDefinition:      storedSchema,
				SourceMetadata: map[string]any{
					"properties":      map[string]any{"row_count": 6},
					"source_resource": map[string]any{"original_name": "old.orders"},
				},
			}
			if tc.prepareErr == nil {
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
						assert.Equal(t, "derived", got.LogicType)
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
			err := updateResourceForTest(t, rs, resource, &interfaces.UpdateResourceRequest{

				EntityMetadata:        interfaces.EntityMetadata{Name: "renamed orders"},
				LogicalViewDefinition: tc.definition,
				SchemaDefinition:      requestedSchema,
			})
			if tc.prepareErr != nil {
				require.ErrorIs(t, err, tc.prepareErr)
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
	catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
	catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
	builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)

	legacyIndexConfig := &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"old_missing_key"}}
	ra.EXPECT().GetByID(gomock.Any(), nil, "view").Return(&interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
		LogicType: "query", UpdateTime: 41,
		LogicDefinitionStr: `{"query_format":"sql","query":"SELECT id FROM {{old}}","source_resource_ids":["old"]}`,
		IndexConfig:        legacyIndexConfig,
	}, nil)
	const query = "SELECT id FROM {{replacement}}"
	rawDefinition := map[string]any{"query_format": "sql", "query": query, "source_resource_ids": []string{"injected"}}
	confirmedField := &interfaces.Property{
		Name: "id", Type: interfaces.DataType_Integer, DisplayName: "Order ID",
		Description: "Order identifier", Filterable: new(true),
	}
	preparedField := *confirmedField
	preparedFilterable := new(false)
	preparedField.Filterable = preparedFilterable
	preparedField.OriginalType = "bigint"
	request := &interfaces.UpdateResourceRequest{
		EntityMetadata:        interfaces.EntityMetadata{ID: "view"},
		LogicalViewDefinition: rawDefinition,
		SchemaDefinition:      []*interfaces.Property{confirmedField}, ExpectedUpdateTime: 41,
		IndexConfig: &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}},
	}
	draft := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query",
		LogicalViewDefinition: rawDefinition, SchemaDefinition: request.SchemaDefinition, IndexConfig: request.IndexConfig,
	}
	views.EXPECT().ValidateRequest(gomock.Any(), draft).Return(nil)
	views.EXPECT().Prepare(gomock.Any(), draft, catalog).Return(&interfaces.PreparedLogicalView{
		LogicalType:      "query",
		Definition:       map[string]any{"query_format": "sql", "query": query, "source_resource_ids": []string{"replacement"}},
		SchemaDefinition: []*interfaces.Property{&preparedField},
	}, nil)
	views.EXPECT().LogicalViewChangedForBuild(gomock.Any(), gomock.Any()).Return(true)
	ra.EXPECT().UpdateRowCount(gomock.Any(), gomock.Not(nil), gomock.Any(), gomock.Any()).Return(int64(1), nil)
	ra.EXPECT().Update(gomock.Any(), gomock.Not(nil), gomock.Any(), request.ExpectedUpdateTime).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, stored *interfaces.Resource, _ int64) (int64, error) {
			assert.JSONEq(t, `{"query_format":"sql","query":"SELECT id FROM {{replacement}}","source_resource_ids":["replacement"]}`, stored.LogicDefinitionStr)
			assert.Equal(t, request.IndexConfig, stored.IndexConfig)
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
		changeKey    bool
	}{
		{name: "metadata update preserves row count", outputType: interfaces.DataType_Integer},
		{name: "new primary key invalidates index but preserves row count", outputType: interfaces.DataType_Integer, changeKey: true},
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
			catalog := &interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
			count, countTime := int64(6), int64(100)
			resource := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
				LogicType: "query", UpdateTime: 41, RowCount: &count, RowCountTime: &countTime,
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
			req := &interfaces.UpdateResourceRequest{
				EntityMetadata:        interfaces.EntityMetadata{ID: resource.ID},
				ExpectedUpdateTime:    41,
				LogicalViewDefinition: map[string]any{"query_format": "sql", "query": query},
				SchemaDefinition:      []*interfaces.Property{field},
			}
			if tc.changeKey {
				resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
				resource.LocalIndexName = "view-index"
				req.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}}
				builds.EXPECT().InternalList(gomock.Any(), gomock.Any()).Return(nil, nil)
				ra.EXPECT().UpdateLocalIndexState(gomock.Any(), gomock.Not(nil), resource.ID,
					interfaces.ResourceLocalIndexStatusStale, resource.LocalIndexName, "", gomock.Any(), gomock.Any()).Return(true, nil)
			}
			draft := &interfaces.CreateResourceRequest{
				EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query",
				LogicalViewDefinition: req.LogicalViewDefinition, SchemaDefinition: req.SchemaDefinition, IndexConfig: req.IndexConfig,
			}
			views.EXPECT().ValidateRequest(gomock.Any(), draft).Return(nil)
			views.EXPECT().Prepare(gomock.Any(), draft, catalog).Return(&interfaces.PreparedLogicalView{
				LogicalType:      "query",
				Definition:       map[string]any{"query_format": "sql", "query": query, "source_resource_ids": []string{"orders"}},
				SchemaDefinition: []*interfaces.Property{field},
			}, nil)
			views.EXPECT().LogicalViewChangedForBuild(resource, gomock.Any()).Return(tc.wantRowReset)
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
	rs, ra, _, _, _, catalogs, _ := newTestService(t)
	catalogs.EXPECT().InternalGetByID(gomock.Any(), "cat1", false).Return(
		&interfaces.Catalog{ID: "cat1", ConnectorType: "test-table", Enabled: true}, nil)
	expectResourceServiceTransaction(t, rs, true)
	ra.EXPECT().Create(gomock.Any(), gomock.Not(nil), gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, got *interfaces.Resource) error {
		assert.Equal(t, "derived", got.LogicType)
		assert.JSONEq(t, `{"source_resource_id":"source-1","source_resource_ids":["source-1"]}`, got.LogicDefinitionStr)
		return nil
	})
	got, err := rs.InternalCreate(t.Context(), &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "cat1", Category: interfaces.ResourceCategoryLogicalView,
		LogicalType:           "derived",
		LogicalViewDefinition: map[string]any{"source_resource_id": "source-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, "derived", got.LogicalType)
	require.NotNil(t, got.LogicalViewDefinition)
}

func TestResourceServicePreview(t *testing.T) {
	ctx := t.Context()
	rs := &resourceService{}
	previous := GetLogicalViewService()
	t.Cleanup(func() { SetLogicalViewService(previous) })
	SetLogicalViewService(nil)
	draft := &interfaces.CreateResourceRequest{
		CatalogID: "catalog", Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query",
		LogicalViewDefinition: map[string]any{"query_format": "sql", "query": "SELECT a FROM {{new_table}}"},
	}
	_, err := rs.Preview(ctx, draft)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, http.StatusNotImplemented, failure.HTTPCode)

	mock := vmock.NewMockLogicalViewService(gomock.NewController(t))
	SetLogicalViewService(mock)
	for _, invalid := range []*interfaces.CreateResourceRequest{
		{Category: draft.Category, LogicalType: draft.LogicalType},
		{CatalogID: draft.CatalogID},
		{CatalogID: draft.CatalogID, Category: interfaces.ResourceCategoryFile},
	} {
		_, err := rs.Preview(ctx, invalid)
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
	}

	want := &interfaces.ResourcePreview{Entries: []map[string]any{}}
	mock.EXPECT().PreviewLogicalView(ctx, draft).Return(want, nil)
	got, err := rs.Preview(ctx, draft)
	require.NoError(t, err)
	assert.Same(t, want, got)

	futureView := &interfaces.CreateResourceRequest{
		CatalogID: draft.CatalogID, Category: draft.Category, LogicalType: "future-view",
		LogicalViewDefinition: map[string]any{"definition": "extension-owned"},
	}
	mock.EXPECT().PreviewLogicalView(ctx, futureView).Return(want, nil)
	got, err = rs.Preview(ctx, futureView)
	require.NoError(t, err)
	assert.Same(t, want, got)
}

func describeQueryViewFixture(view *interfaces.Resource) interfaces.LogicalViewDetail {
	definition, _ := decodeViewDefinitionFixture(view.LogicalViewDefinition)
	raw, _ := definition["source_resource_ids"].([]any)
	ids := make([]string, len(raw))
	for i, id := range raw {
		ids[i], _ = id.(string)
	}
	delete(definition, "source_resource_ids")
	var metadata map[string]any
	if properties, ok := view.SourceMetadata["properties"]; ok {
		metadata = map[string]any{"properties": properties}
	}
	return interfaces.LogicalViewDetail{Definition: definition, SourceResourceIDs: ids, SourceMetadata: metadata}
}
