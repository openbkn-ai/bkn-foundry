// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package dataset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestDatasetServiceIndexLifecycle(t *testing.T) {
	t.Run("create and update pass declared decimal precision to the index manager", func(t *testing.T) {
		for _, operation := range []string{"create", "update"} {
			t.Run(operation, func(t *testing.T) {
				ds, lim := newDatasetServiceMock(t)
				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "dataset-decimal"},
					Category:       interfaces.ResourceCategoryDataset,
					LocalIndexName: "dataset-index",
					SourceMetadata: map[string]any{"columns": "invalid column metadata"},
					SchemaDefinition: []*interfaces.Property{
						{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": json.Number("12"), "scale": json.Number("2")}},
					},
				}
				wantSchema := []*interfaces.Property{
					{Name: "amount", OriginalName: "amount", OriginalType: "scaled_float", Type: interfaces.DataType_Decimal,
						Attributes: map[string]any{"precision": json.Number("12"), "scale": json.Number("2"), "scaling_factor": float64(100)}},
				}
				if operation == "create" {
					lim.EXPECT().CreateIndex(gomock.Any(), gomock.Any(), wantSchema, map[string]string{"resource_id": resource.ID}, false).Return(nil)
					require.NoError(t, ds.Create(t.Context(), resource))
				} else {
					lim.EXPECT().UpdateIndex(gomock.Any(), resource.LocalIndexName, wantSchema).Return(nil)
					require.NoError(t, ds.Update(t.Context(), resource, nil))
				}
				assert.Empty(t, resource.SchemaDefinition[0].OriginalType)
				assert.Equal(t, map[string]any{"precision": json.Number("12"), "scale": json.Number("2")}, resource.SchemaDefinition[0].Attributes)
			})
		}
	})
	ctx := context.Background()
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
		SourceIdentifier: "source",
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: "integer"}},
	}

	indexSchema := []*interfaces.Property{{Name: "id", OriginalName: "id", OriginalType: "long", Type: interfaces.DataType_Integer}}

	t.Run("create", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().CreateIndex(gomock.Any(), gomock.Any(), indexSchema, map[string]string{"resource_id": "dataset-1"}, false).
			DoAndReturn(func(_ context.Context, indexName string, _ []*interfaces.Property, _ map[string]string, _ bool) error {
				assert.Regexp(t, `^vega-dataset-[0-9a-f-]+$`, indexName)
				return nil
			})

		require.NoError(t, ds.Create(ctx, resource))
		assert.Regexp(t, `^vega-dataset-[0-9a-f-]+$`, resource.LocalIndexName)
		assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, resource.LocalIndexStatus)
	})

	t.Run("create persists disabled JSON indexing", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-json"}, SchemaDefinition: []*interfaces.Property{
			{Name: "payload", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": true, "source": "jsonb"}},
		}}
		lim.EXPECT().CreateIndex(gomock.Any(), gomock.Any(), gomock.Any(), map[string]string{"resource_id": "dataset-json"}, false).
			DoAndReturn(func(_ context.Context, _ string, schema []*interfaces.Property, _ map[string]string, _ bool) error {
				assert.Equal(t, map[string]any{"enabled": false, "source": "jsonb"}, schema[0].Attributes)
				return nil
			})
		require.NoError(t, ds.Create(ctx, resource))
		assert.Equal(t, false, resource.SchemaDefinition[0].Attributes["enabled"])
	})

	t.Run("create wraps index error", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().CreateIndex(gomock.Any(), gomock.Any(), indexSchema, map[string]string{"resource_id": "dataset-1"}, false).Return(errors.New("create failed"))

		err := ds.Create(ctx, resource)

		assertHTTPError(t, err)
		assert.Contains(t, err.Error(), "create failed")
	})

	t.Run("update uses historical source-id index name", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource.LocalIndexName = "vega-dataset-index-1"
		lim.EXPECT().UpdateIndex(gomock.Any(), "vega-dataset-index-1", indexSchema).Return(nil)

		require.NoError(t, ds.Update(ctx, resource, resource.SchemaDefinition))
	})

	t.Run("update preserves existing calendar mappings", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		previousSchema := []*interfaces.Property{
			{Name: "day", Type: interfaces.DataType_Date},
			{Name: "created_at", Type: interfaces.DataType_Datetime},
			{Name: "updated_at", Type: interfaces.DataType_Timestamp},
			{Name: "day_time", Type: interfaces.DataType_Time},
		}
		newDay := &interfaces.Property{Name: "closed_day", Type: interfaces.DataType_Date}
		resource := &interfaces.Resource{
			LocalIndexName:   "vega-dataset-index-1",
			SchemaDefinition: append(previousSchema, newDay),
		}
		expected := []*interfaces.Property{
			{Name: "day_time", OriginalName: "day_time", OriginalType: "keyword", Type: interfaces.DataType_Time},
			{Name: "closed_day", OriginalName: "closed_day", OriginalType: "date", Type: interfaces.DataType_Date,
				Attributes: map[string]any{"format": "strict_date"}},
		}
		lim.EXPECT().UpdateIndex(gomock.Any(), resource.LocalIndexName, expected).Return(nil)

		require.NoError(t, ds.Update(ctx, resource, previousSchema))
		assert.Len(t, resource.SchemaDefinition, 5)
	})

	t.Run("update skips mapping request when all fields are existing calendar fields", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)
		resource := &interfaces.Resource{
			LocalIndexName:   "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{Name: "created_at", Type: interfaces.DataType_Datetime}},
		}

		require.NoError(t, ds.Update(ctx, resource, resource.SchemaDefinition))
	})

	t.Run("delete skips missing index", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource.LocalIndexName = "dataset-1"
		lim.EXPECT().CheckIndexExist(gomock.Any(), resource.LocalIndexName).Return(false, nil)

		require.NoError(t, ds.Delete(ctx, resource))
	})

	t.Run("delete existing index", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource.LocalIndexName = "dataset-1"
		lim.EXPECT().CheckIndexExist(gomock.Any(), resource.LocalIndexName).Return(true, nil)
		lim.EXPECT().DeleteIndex(gomock.Any(), resource.LocalIndexName).Return(nil)

		require.NoError(t, ds.Delete(ctx, resource))
	})
}

func TestDatasetServiceDocumentOperations(t *testing.T) {
	ctx := context.Background()
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
		LocalIndexName:   "dataset-1",
		SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String}},
	}
	params := &interfaces.ResourceDataQueryParams{}
	docs := []map[string]any{{"id": 1}}
	t.Run("delete filters use the capability of the feature target physical field", func(t *testing.T) {
		for _, tc := range []struct {
			name, kind, operation, feature, featureName, physicalName, physicalType string
			parent, child, allowed                                                  bool
		}{
			{"fulltext uses enabled child", interfaces.DataType_String, "match", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, false, true, true},
			{"fulltext rejects disabled child", interfaces.DataType_String, "match", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, true, false, false},
			{"text exact uses enabled keyword", interfaces.DataType_Text, "eq", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, false, true, true},
			{"text exact rejects disabled keyword", interfaces.DataType_Text, "eq", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, true, false, false},
			{"main exact cannot borrow fulltext child", interfaces.DataType_String, "eq", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, false, true, false},
			{"main fulltext cannot borrow keyword child", interfaces.DataType_Text, "match", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, false, true, false},
			{"knn uses enabled generated field", interfaces.DataType_String, "knn_vector", interfaces.PropertyFeatureType_Vector, "embedding", "field_vector", interfaces.DataType_Vector, false, true, true},
			{"knn rejects disabled generated field", interfaces.DataType_String, "knn_vector", interfaces.PropertyFeatureType_Vector, "embedding", "field_vector", interfaces.DataType_Vector, true, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				lim := vmock.NewMockLocalIndexManager(ctrl)
				rs := vmock.NewMockResourceService(ctrl)
				feature := interfaces.PropertyFeature{FeatureType: tc.feature, FeatureName: tc.featureName}
				main := &interfaces.Property{Name: "field", OriginalName: "field", Type: tc.kind, Filterable: &tc.parent, Features: []interfaces.PropertyFeature{feature}}
				physical := &interfaces.Property{Name: tc.physicalName, OriginalName: tc.physicalName, Type: tc.physicalType, Filterable: &tc.child}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{main}}
				rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil)
				lim.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{main, physical}, nil)
				var value any = "query"
				queryField := "field"
				if tc.operation == "knn_vector" {
					value = []float32{1, 2}
					queryField = tc.physicalName
				}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: queryField, Operation: tc.operation, Value: value}}
				if tc.allowed {
					lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "index", resource, params).DoAndReturn(
						func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.DeleteByQueryResult, error) {
							require.NotNil(t, query.ActualFilterCond)
							assert.Equal(t, queryField, query.FilterCondCfg.Field)
							return &interfaces.DeleteByQueryResult{Deleted: 1}, nil
						})
				}
				result, err := (&datasetService{lim: lim, rs: rs}).DeleteDocumentsByQuery(ctx, resource, params)
				if tc.allowed {
					require.NoError(t, err)
					assert.EqualValues(t, 1, result.Deleted)
				} else {
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Contains(t, httpErr.ErrorDetails, "not filterable")
					assert.Nil(t, result)
				}
				assert.Equal(t, tc.parent, *main.Filterable)
				assert.Equal(t, tc.child, *physical.Filterable)
			})
		}
	})

	t.Run("delete by query stops on LIM metadata failures before deleting", func(t *testing.T) {
		for _, failure := range []struct {
			name   string
			cause  error
			status int
		}{
			{"decimal mapping", interfaces.NewDecimalIndexError("amount", "invalid_scale"), http.StatusBadRequest},
			{"unknown mapping", errors.New("private mapping diagnostic"), http.StatusInternalServerError},
		} {
			t.Run(failure.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				lim := vmock.NewMockLocalIndexManager(ctrl)
				rs := vmock.NewMockResourceService(ctrl)
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String}}}
				rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil)
				lim.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return(nil, failure.cause)
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: "eq", Value: "value"}}
				result, err := (&datasetService{lim: lim, rs: rs}).DeleteDocumentsByQuery(ctx, resource, params)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, failure.status, httpErr.HTTPCode)
				assert.Nil(t, result)
				assert.Nil(t, params.ActualFilterCond)
				if failure.status == http.StatusBadRequest {
					assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
					assert.Equal(t, "amount", httpErr.Metadata["field"])
					assert.Equal(t, "invalid_scale", httpErr.Metadata["reason"])
				} else {
					assert.NotContains(t, httpErr.ErrorDetails, "private mapping diagnostic")
				}
			})
		}
	})

	t.Run("delete by query honors disabled metadata returned by the injected LIM", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{lim: lim, rs: rs}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{
			{Name: "title", Type: interfaces.DataType_String, Filterable: new(true)},
		}}
		projected := *resource.SchemaDefinition[0]
		projected.Filterable = new(false)
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil)
		lim.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{&projected}, nil)
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationEqual, Value: "value"}}
		result, err := ds.DeleteDocumentsByQuery(ctx, resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "not filterable")
		assert.Nil(t, result)
		assert.Nil(t, params.ActualFilterCond)
		assert.True(t, *resource.SchemaDefinition[0].Filterable)
	})

	t.Run("delete by query uses LIM filterability without changing resource flags", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Category: interfaces.ResourceCategoryDataset,
			LocalIndexName: "dataset-1", SchemaDefinition: []*interfaces.Property{
				{Name: "title", Type: interfaces.DataType_String, Filterable: new(false)},
			}}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationAnd, SubConds: []*interfaces.FilterCondCfg{
				{Field: "title", Operation: filter_condition.OperationEqual, Value: "protected"},
			},
		}}
		lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), resource.LocalIndexName, resource, params).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.DeleteByQueryResult, error) {
				require.NotNil(t, query.ActualFilterCond)
				return &interfaces.DeleteByQueryResult{Deleted: 1}, nil
			})
		result, err := ds.DeleteDocumentsByQuery(ctx, resource, params)
		require.NoError(t, err)
		assert.EqualValues(t, 1, result.Deleted)
		assert.False(t, *resource.SchemaDefinition[0].Filterable)
	})

	t.Run("temporal range errors preserve the actionable code", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		cause := interfaces.NewTemporalRangeError("created", "date", 2147483647, "year")
		lim.EXPECT().ListDocuments(gomock.Any(), "dataset-1", resource, params).Return(nil, cause)
		page, err := ds.ListDocuments(ctx, resource, params)
		var rows []map[string]any
		var total *int64
		if page != nil {
			rows = page.Entries
			total = page.TotalCount
		}
		assert.Nil(t, rows)
		assert.Zero(t, total)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_QueryTimeOutOfRange, httpErr.ErrorCode)
		assert.Equal(t, "created", httpErr.Metadata["field"])
		dated := &interfaces.Resource{LocalIndexName: "dataset-1", SchemaDefinition: []*interfaces.Property{{Name: "created", Type: interfaces.DataType_Datetime}}}
		query := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "created", Operation: "before", Value: []any{2147483647, "year"}}}
		lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "dataset-1", dated, query).Return(nil, cause)
		result, err := ds.DeleteDocumentsByQuery(ctx, dated, query)
		assert.Nil(t, result)
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_QueryTimeOutOfRange, httpErr.ErrorCode)
		assert.Equal(t, "created", httpErr.Metadata["field"])
	})

	t.Run("list documents", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		page := &interfaces.ResourceDataQueryResult{Entries: docs, TotalCount: new(int64(1)), IsApproximate: true, SearchAfter: []any{"next"}}
		lim.EXPECT().ListDocuments(gomock.Any(), "dataset-1", resource, params).Return(page, nil)

		gotResult, err := ds.ListDocuments(ctx, resource, params)
		var got []map[string]any
		var total *int64
		if gotResult != nil {
			got = gotResult.Entries
			total = gotResult.TotalCount
		}

		require.NoError(t, err)
		assert.Equal(t, docs, got)
		assert.Equal(t, new(int64(1)), total)
		assert.Same(t, page, gotResult)
		assert.True(t, gotResult.IsApproximate)
		assert.Equal(t, []any{"next"}, gotResult.SearchAfter)
		assert.Empty(t, params.SearchAfter)
	})

	t.Run("count documents requests an exact total", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().ListDocuments(gomock.Any(), "dataset-1", resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, got *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.True(t, got.NeedTotal)
				assert.Equal(t, 1, got.Paging.Limit)
				return &interfaces.ResourceDataQueryResult{Entries: nil, TotalCount: new(int64(42))}, nil
			})

		total, err := ds.CountDocuments(ctx, resource)

		require.NoError(t, err)
		assert.Equal(t, int64(42), total)
	})

	t.Run("list documents preserves keyword limit code and metadata", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().ListDocuments(gomock.Any(), "dataset-1", resource, params).Return(nil, fmt.Errorf("build: %w", interfaces.NewKeywordLimitError("status", 256)))
		rowsResult, err := ds.ListDocuments(ctx, resource, params)
		var rows []map[string]any
		var total *int64
		if rowsResult != nil {
			rows = rowsResult.Entries
			total = rowsResult.TotalCount
		}
		assert.Nil(t, rows)
		assert.Zero(t, total)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, "VegaBackend.Resource.QueryValueExceedsKeywordLimit", httpErr.ErrorCode)
		assert.Equal(t, map[string]any{"field": "status", "limit": 256}, httpErr.Metadata)
	})

	t.Run("list documents answers 400 for a condition the index cannot build", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		cause := fmt.Errorf("failed to build filter query: %w",
			interfaces.NewConditionBuildError("text field body has no keyword feature; re-save the resource configuration and rebuild the local index, or use match"))
		lim.EXPECT().ListDocuments(gomock.Any(), "dataset-1", resource, params).Return(nil, cause)

		_, err := ds.ListDocuments(ctx, resource, params)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "re-save the resource configuration")
	})

	t.Run("get documents preserves positions for ignored missing documents", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"doc-1", "missing"}).
			Return([]map[string]any{{"id": "doc-1"}, nil}, nil)

		got, err := ds.GetDocuments(ctx, resource, []string{"doc-1", "missing"}, true)

		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": "doc-1"}, nil}, got)
	})

	t.Run("get documents preserves dataset JSON types", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "dataset-1", Category: interfaces.ResourceCategoryDataset,
			SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json}}}
		values := []any{map[string]any{"id": "creator"}, []any{"value", true}, int64(42), true, "{incomplete", nil}
		documents := make([]map[string]any, len(values)+1)
		ids := make([]string, len(documents))
		for i := range documents {
			ids[i] = fmt.Sprintf("doc-%d", i)
			if i < len(values) {
				documents[i] = map[string]any{"payload": values[i]}
			}
		}
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", ids).Return(documents, nil)

		got, err := ds.GetDocuments(ctx, resource, ids, true)

		require.NoError(t, err)
		require.Len(t, got, len(documents))
		for i, value := range values {
			assert.Equal(t, value, got[i]["payload"])
		}
		assert.Nil(t, got[len(values)])
	})

	t.Run("get documents formats instants in the service timezone and preserves the calendar date", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/Los_Angeles") {
			return
		}
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{LocalIndexName: "dataset-1", Category: interfaces.ResourceCategoryDataset,
			SchemaDefinition: []*interfaces.Property{
				{Name: "day", Type: interfaces.DataType_Date},
				{Name: "legacy_day", Type: interfaces.DataType_Date},
				{Name: "at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": "epoch_second"}},
				{Name: "legacy_at", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "strict_date_optional_time"}},
				{Name: "unparsed_at", Type: interfaces.DataType_Datetime},
			}}
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"doc"}).
			Return([]map[string]any{{
				"day": "2026-12-25",
				"legacy_day": []any{
					json.Number("1704067200000"), "1704067200000",
					"253402300800000", json.Number("-62167219200000"),
					"2026-12-25T01:00:00", "2026-12-25T01:00:00+08:00",
					json.Number("2024"), "2024",
				},
				"at":          "2026-12-25T00:00:00.123456789Z",
				"legacy_at":   []any{json.Number("1704067200000"), "1704067200000", "2026-12-25T00:00:00", "2026-12-25"},
				"unparsed_at": "infinity",
			}}, nil)
		got, err := ds.GetDocuments(t.Context(), resource, []string{"doc"}, false)
		require.NoError(t, err)
		encoded, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"day":"2026-12-25","at":"2026-12-24T16:00:00.123456789-08:00",
			"legacy_day":["2024-01-01","2024-01-01","253402300800000",-62167219200000,"2026-12-25","2026-12-24","2024-01-01","2024-01-01"],
			"legacy_at":["2023-12-31T16:00:00-08:00","2023-12-31T16:00:00-08:00","2026-12-24T16:00:00-08:00","2026-12-24T16:00:00-08:00"],
			"unparsed_at":"infinity"}]`, string(encoded))
	})

	t.Run("get documents allows resource-level query permission", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{lim: lim, rs: rs}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, CatalogID: "catalog-1", LocalIndexName: "dataset-1"}

		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID,
			interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		lim.EXPECT().GetDocuments(gomock.Any(), resource.LocalIndexName, []string{"doc-1"}).
			Return([]map[string]any{{"id": "doc-1"}}, nil)

		documents, err := ds.GetDocuments(ctx, resource, []string{"doc-1"}, false)

		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": "doc-1"}}, documents)
	})

	t.Run("get documents rejects missing documents by default", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"missing"}).Return([]map[string]any{nil}, nil)

		_, err := ds.GetDocuments(ctx, resource, []string{"missing"}, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "document missing not found")
	})

	t.Run("get documents requires query_data permission", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{rs: rs}
		denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID,
			interfaces.OPERATION_TYPE_QUERY_DATA).Return(denied)

		_, err := ds.GetDocuments(ctx, resource, []string{"doc-1"}, false)

		require.ErrorIs(t, err, denied)
	})

	t.Run("delete documents", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"doc-1", "doc-2"}).
			Return([]map[string]any{{"id": "doc-1"}, {"id": "doc-2"}}, nil)
		lim.EXPECT().DeleteDocuments(gomock.Any(), "dataset-1", []string{"doc-1", "doc-2"}).Return(nil)

		require.NoError(t, ds.DeleteDocuments(ctx, resource, []string{"doc-1", "doc-2"}, false))
	})

	t.Run("tolerant delete skips missing documents", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"doc-1", "missing"}).
			Return([]map[string]any{{"id": "doc-1"}, nil}, nil)
		lim.EXPECT().DeleteDocuments(gomock.Any(), "dataset-1", []string{"doc-1"}).Return(nil)

		require.NoError(t, ds.DeleteDocuments(ctx, resource, []string{"doc-1", "missing"}, true))
	})

	t.Run("tolerant delete succeeds when all documents are missing", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().GetDocuments(gomock.Any(), "dataset-1", []string{"missing"}).Return([]map[string]any{nil}, nil)

		require.NoError(t, ds.DeleteDocuments(ctx, resource, []string{"missing"}, true))
	})

	t.Run("creates a document with a service generated id", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		lim.EXPECT().CreateDocuments(gomock.Any(), "dataset-1", []map[string]any{{"title": "one"}}).
			Return([]string{"doc-1"}, nil)

		docID, err := ds.CreateDocument(ctx, resource, map[string]any{"title": "one"})

		require.NoError(t, err)
		assert.Equal(t, "doc-1", docID)
	})

	t.Run("rejects caller supplied document id before materializing or writing", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)

		_, err := ds.CreateDocument(ctx, resource, map[string]any{"_id": "doc-1"})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	})

	t.Run("forwards undeclared fields in single document writes", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		input := map[string]any{"title": "one", "extra": true}
		lim.EXPECT().CreateDocuments(gomock.Any(), "dataset-1", []map[string]any{input}).
			Return([]string{"doc-1"}, nil)
		lim.EXPECT().IndexDocuments(gomock.Any(), "dataset-1", []interfaces.DocumentWrite{
			{ID: "doc-1", Document: input},
		}).Return([]interfaces.DocumentWriteResult{{ID: "doc-1", Status: http.StatusOK}}, nil)

		id, err := ds.CreateDocument(ctx, resource, input)
		require.NoError(t, err)
		assert.Equal(t, "doc-1", id)
		require.NoError(t, ds.ReplaceDocument(ctx, resource, "doc-1", input))
	})

	t.Run("requires data_write permission for document mutations", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{lim: lim, rs: rs}
		denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("Access denied: insufficient permissions for[data_write]")
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID,
			interfaces.OPERATION_TYPE_DATA_WRITE).Return(denied)

		err := ds.DeleteDocuments(ctx, resource, []string{"doc-1"}, false)

		require.ErrorIs(t, err, denied)
	})

	t.Run("delete by query rejects stored JSON as missing field", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "dataset-1", SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json}}}
		for _, operation := range []string{filter_condition.OperationNotExist, filter_condition.OperationNull} {
			_, err := ds.DeleteDocumentsByQuery(ctx, resource, &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "payload", Operation: operation}})
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Contains(t, httpErr.ErrorDetails, "not found")
		}
	})

	t.Run("delete by query wraps error", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"},
			LocalIndexName: "dataset-1",
			SchemaDefinition: []*interfaces.Property{{
				Name: "id",
				Type: interfaces.DataType_Integer,
			}},
		}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Field:     "id",
			Operation: filter_condition.OperationEqual,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     1,
		}}
		lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "dataset-1", resource, params).Return(nil, errors.New("delete failed"))

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)

		assertHTTPError(t, err)
		assert.Contains(t, err.Error(), "completion is unknown")
		assert.NotContains(t, err.Error(), "delete failed")
	})

	t.Run("delete by query defaults nested value sources before index access", func(t *testing.T) {
		ds, lim := newDatasetServiceMock(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "dataset-1",
			SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String}},
		}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationAnd,
			SubConds: []*interfaces.FilterCondCfg{{
				Field: "title", Operation: filter_condition.OperationLike,
				Value: "old",
			}},
		}}
		lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "dataset-1", resource, params).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, got *interfaces.ResourceDataQueryParams) (*interfaces.DeleteByQueryResult, error) {
				assert.Equal(t, interfaces.ValueFrom_Const, got.FilterCondCfg.SubConds[0].ValueFrom)
				require.NotNil(t, got.ActualFilterCond)
				return &interfaces.DeleteByQueryResult{}, nil
			})

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)
		require.NoError(t, err)
	})

	t.Run("delete by query distinguishes invalid operations before index access", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			operation string
			nested    bool
			code      string
		}{
			{"unsupported root", "unknown", false, verrors.VegaBackend_UnsupportFilterConditionOperation},
			{"unsupported child", "unknown", true, verrors.VegaBackend_UnsupportFilterConditionOperation},
			{"missing root", "", false, verrors.VegaBackend_NullParameter_FilterConditionOperation},
			{"missing child", "", true, verrors.VegaBackend_NullParameter_FilterConditionOperation},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ds, _ := newDatasetServiceMock(t)
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "dataset-1"}
				condition := &interfaces.FilterCondCfg{
					Field: "title", Operation: tc.operation,
					Value: "old",
				}
				if tc.nested {
					condition = &interfaces.FilterCondCfg{
						Operation: filter_condition.OperationAnd, SubConds: []*interfaces.FilterCondCfg{condition},
					}
				}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: condition}

				_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)

				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, tc.code, httpErr.ErrorCode)
				assert.Nil(t, params.ActualFilterCond)
			})
		}
	})

	t.Run("delete by query rejects unsupported value source before index access", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, LocalIndexName: "dataset-1",
			SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String}},
		}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Field: "title", Operation: filter_condition.OperationEqual,
			ValueFrom: "unknown", Value: "old",
		}}

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_InvalidParameter_FilterConditionValueFrom, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "value_from")
		assert.Nil(t, params.ActualFilterCond)
	})

	t.Run("delete by query rejects an empty filter without calling the index", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, &interfaces.ResourceDataQueryParams{
			FilterCondCfg: &interfaces.FilterCondCfg{},
		})

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "non-empty filter")
	})

	for _, operation := range []string{filter_condition.OperationAnd, filter_condition.OperationOr} {
		t.Run("delete by query rejects an "+operation+" condition containing only empty filters", func(t *testing.T) {
			ds, _ := newDatasetServiceMock(t)

			_, err := ds.DeleteDocumentsByQuery(ctx, resource, &interfaces.ResourceDataQueryParams{
				FilterCondCfg: &interfaces.FilterCondCfg{
					Operation: operation,
					SubConds:  []*interfaces.FilterCondCfg{{}},
				},
			})

			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Contains(t, httpErr.ErrorDetails, "no effective child conditions")
		})
	}

	t.Run("delete by query uses generated vector from one complete query schema", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{lim: lim, rs: rs}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"},
			LocalIndexName: "dataset-1",
			SchemaDefinition: []*interfaces.Property{{
				Name: "content",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
				}},
			}},
		}
		vector := &interfaces.Property{Name: "content_vector", OriginalName: "content_vector", Type: interfaces.DataType_Vector, Filterable: new(true),
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil)
		lim.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{resource.SchemaDefinition[0], vector}, nil)
		lim.EXPECT().GeneratedFields(gomock.Any()).Times(0)
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Field:     "content_vector",
			Operation: filter_condition.OperationKnnVector,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     []float32{0.1, 0.2},
		}}
		lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "dataset-1", resource, params).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, got *interfaces.ResourceDataQueryParams) (*interfaces.DeleteByQueryResult, error) {
				require.NotNil(t, got.ActualFilterCond)
				assert.Equal(t, filter_condition.OperationKnnVector, got.ActualFilterCond.GetOperation())
				actual, ok := got.ActualFilterCond.(*filter_condition.KnnVectorCond)
				require.True(t, ok)
				assert.Equal(t, "content_vector", actual.FilterFieldName)
				return &interfaces.DeleteByQueryResult{}, nil
			})

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)
		require.NoError(t, err)
	})

	t.Run("delete by query returns bad request for an invalid condition", func(t *testing.T) {
		ds, _ := newDatasetServiceMock(t)
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"},
			LocalIndexName: "dataset-1",
			SchemaDefinition: []*interfaces.Property{{
				Name: "content",
				Type: interfaces.DataType_Text,
			}},
		}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Field:     "missing",
			Operation: filter_condition.OperationEqual,
			ValueFrom: interfaces.ValueFrom_Const,
			Value:     "value",
		}}

		_, err := ds.DeleteDocumentsByQuery(ctx, resource, params)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
	})
}

// Ordinary document fixtures do not exercise physical schema projection.
func newDatasetLocalIndexManagerMock(ctrl *gomock.Controller) *vmock.MockLocalIndexManager {
	manager := vmock.NewMockLocalIndexManager(ctrl)
	manager.EXPECT().SchemaForQuery(gomock.Any()).DoAndReturn(func(schema []*interfaces.Property) ([]*interfaces.Property, error) {
		projected := make([]*interfaces.Property, 0, len(schema))
		for _, source := range schema {
			if source.Type == interfaces.DataType_Json {
				continue
			}
			field := *source
			field.Filterable = new(true)
			projected = append(projected, &field)
		}

		for _, source := range schema {
			for _, feature := range source.Features {
				if feature.FeatureType == interfaces.PropertyFeatureType_Vector && feature.RefProperty == "" {
					name := source.Name + "_vector"
					projected = append(projected, &interfaces.Property{Name: name, Type: interfaces.DataType_Vector, Filterable: new(true), Features: []interfaces.PropertyFeature{feature}})
				}
			}
		}
		return projected, nil
	}).AnyTimes()
	return manager
}

func newDatasetServiceMock(t *testing.T) (*datasetService, *vmock.MockLocalIndexManager) {
	t.Helper()

	ctrl := gomock.NewController(t)
	lim := newDatasetLocalIndexManagerMock(ctrl)
	rs := vmock.NewMockResourceService(ctrl)
	rs.EXPECT().CheckResourcePermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	return &datasetService{lim: lim, rs: rs}, lim
}

func assertHTTPError(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.NotEmpty(t, httpErr.ErrorCode)
}

func TestDatasetServiceBulkReplaceDocuments(t *testing.T) {
	ctx := context.Background()
	t.Run("rejects malformed dates before single or bulk writes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ds := &datasetService{rs: rs, lim: newDatasetLocalIndexManagerMock(ctrl)}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset"},
			LocalIndexName: "index",
			SchemaDefinition: []*interfaces.Property{
				{Name: "day", Type: interfaces.DataType_Date},
				{Name: "site.metrics.at", Type: interfaces.DataType_Datetime},
			},
		}
		rs.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil).Times(2)
		for _, tc := range []struct {
			field   string
			invalid map[string]any
		}{
			{"day", map[string]any{"_id": "invalid", "day": "2026-02-29"}},
			{"site.metrics.at", map[string]any{"_id": "invalid", "site.metrics": map[string]any{"at": json.Number("1760445296123.0")}}},
		} {
			t.Run(tc.field, func(t *testing.T) {
				err := ds.ReplaceDocument(ctx, resource, "invalid", tc.invalid)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, tc.field, httpErr.Metadata["FieldName"])

				results, err := ds.BulkReplaceDocuments(ctx, resource, []map[string]any{
					{"_id": "valid", "day": "2026-10-14", "site.metrics.at": "2026-10-14T00:00:00.12Z"},
					tc.invalid,
				})
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, tc.field, httpErr.Metadata["FieldName"])
				assert.Nil(t, results)
			})
		}
	})

	t.Run("forwards undeclared fields and preserves per-document mapping errors", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		ds := &datasetService{lim: lim}
		resource := &interfaces.Resource{LocalIndexName: "index"}
		expected := []interfaces.DocumentWriteResult{
			{ID: "valid", Status: http.StatusCreated},
			{ID: "invalid", Status: http.StatusBadRequest, ErrorCode: interfaces.DocumentInvalid},
		}
		lim.EXPECT().IndexDocuments(ctx, "index", []interfaces.DocumentWrite{
			{ID: "valid", Document: map[string]any{"extra": 1}},
			{ID: "invalid", Document: map[string]any{"extra": "text"}},
		}).Return(expected, nil)
		results, err := ds.BulkReplaceDocuments(ctx, resource, []map[string]any{
			{"_id": "valid", "extra": 1},
			{"_id": "invalid", "extra": "text"},
		})
		require.NoError(t, err)
		assert.Equal(t, expected, results)
	})

	t.Run("uses supplied resource and preserves individual results", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		ds := &datasetService{lim: lim}
		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "dataset"},
			Category:         interfaces.ResourceCategoryDataset,
			LocalIndexName:   "index",
			SchemaDefinition: []*interfaces.Property{{Name: "new", Type: interfaces.DataType_String}},
		}

		input := []map[string]any{
			{"_id": "ok", "new": "value"},
			{"_id": "conflict"},
		}
		lim.EXPECT().IndexDocuments(ctx, "index", []interfaces.DocumentWrite{{ID: "ok", Document: map[string]any{"new": "value"}}, {ID: "conflict", Document: map[string]any{}}}).Return([]interfaces.DocumentWriteResult{
			{ID: "ok", Status: 201}, {ID: "conflict", Status: 409, ErrorCode: interfaces.DocumentConflict},
		}, nil)
		results, err := ds.BulkReplaceDocuments(ctx, resource, input)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, 201, results[0].Status)
		assert.Equal(t, interfaces.DocumentConflict, results[1].ErrorCode)
		assert.Equal(t, map[string]any{"_id": "ok", "new": "value"}, input[0])
	})

	t.Run("duplicate IDs reject entire batch before inference or writes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{lim: lim, mfs: mfs}
		resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
		result, err := ds.BulkReplaceDocuments(ctx, resource, []map[string]any{
			{"_id": "valid", "content": "hello"}, {"_id": "duplicate"}, {"_id": "duplicate"},
		})
		require.Nil(t, result)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, 400, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_InvalidParameter_RequestBody, httpErr.ErrorCode)
	})
	t.Run("write error is returned for entire request", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, LocalIndexName: "index"}

		writeErr := errors.New("index unavailable")
		lim.EXPECT().IndexDocuments(ctx, "index", gomock.Any()).Return(nil, writeErr)
		results, err := (&datasetService{lim: lim}).BulkReplaceDocuments(ctx, resource, []map[string]any{{"_id": "doc"}})
		require.ErrorIs(t, err, writeErr)
		assert.Nil(t, results)
	})

	for _, tc := range []struct {
		name  string
		entry map[string]any
	}{
		{"null entry", nil}, {"missing ID", map[string]any{}}, {"null ID", map[string]any{"_id": nil}},
		{"numeric ID", map[string]any{"_id": 123}}, {"empty ID", map[string]any{"_id": ""}},
		{"blank ID", map[string]any{"_id": " \t\n"}},
		{"oversized ID", map[string]any{"_id": strings.Repeat("a", 513)}},
		{"oversized UTF8 ID", map[string]any{"_id": strings.Repeat("界", 171)}},
		{"invalid UTF8 ID", map[string]any{"_id": string([]byte{0xff})}},
	} {
		t.Run(tc.name+" rejects entire batch", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ds := &datasetService{lim: newDatasetLocalIndexManagerMock(ctrl), mfs: vmock.NewMockModelFactoryService(ctrl)}
			resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
			results, err := ds.BulkReplaceDocuments(ctx, resource, []map[string]any{{"_id": "valid", "content": "hello"}, tc.entry})
			assert.Nil(t, results)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, 400, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_InvalidParameter_RequestBody, httpErr.ErrorCode)
		})
	}

	t.Run("constructs writes from materialized documents", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := newDatasetLocalIndexManagerMock(ctrl)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{lim: lim, mfs: mfs}
		resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
		model := &interfaces.SmallModel{ModelID: "model"}
		mfs.EXPECT().GetModelByID(ctx, "model").Return(model, nil)
		mfs.EXPECT().GetVector(ctx, model, []string{"hello"}).Return([]*interfaces.VectorResp{{Vector: []float32{1, 2}}}, nil)
		lim.EXPECT().IndexDocuments(ctx, "index", []interfaces.DocumentWrite{{ID: "doc", Document: map[string]any{"content": "hello", "content_vector": []float32{1, 2}}}}).Return([]interfaces.DocumentWriteResult{{ID: "doc", Status: 201}}, nil)
		entries := []map[string]any{{"_id": "doc", "content": "hello"}}
		results, err := ds.BulkReplaceDocuments(ctx, resource, entries)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, 201, results[0].Status)
		assert.NotContains(t, entries[0], "content_vector")
	})

	for _, failure := range []string{"invalid vector", "registry", "inference"} {
		t.Run(failure+" prevents entire batch write", func(t *testing.T) {
			core, logs := observer.New(zap.ErrorLevel)
			sharedLogger := logger.GetLogger()
			original := *sharedLogger
			*sharedLogger = *zap.New(core).Sugar()
			t.Cleanup(func() { *sharedLogger = original })
			ctrl := gomock.NewController(t)
			lim := newDatasetLocalIndexManagerMock(ctrl)
			mfs := vmock.NewMockModelFactoryService(ctrl)
			resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
			entries := []map[string]any{{"_id": "explicit", "content_vector": []float32{1, 2}}, {"_id": "infer", "content": "hello"}}
			status := 500
			if failure == "invalid vector" {
				entries = append(entries, map[string]any{"_id": "bad", "content_vector": []float32{1}})
				status = 400
			} else {
				model := &interfaces.SmallModel{ModelID: "model"}
				if failure == "registry" {
					mfs.EXPECT().GetModelByID(ctx, "model").Return(nil, errors.New("secret registry detail"))
				} else {
					mfs.EXPECT().GetModelByID(ctx, "model").Return(model, nil)
					mfs.EXPECT().GetVector(ctx, model, []string{"hello"}).Return(nil, errors.New("secret model detail"))
				}
			}
			results, err := (&datasetService{lim: lim, mfs: mfs}).BulkReplaceDocuments(ctx, resource, entries)
			assert.Nil(t, results)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, status, httpErr.HTTPCode)
			if status == 400 {
				assert.Empty(t, logs.All())
			} else {
				require.Len(t, logs.All(), 1)
				assert.Contains(t, logs.All()[0].Message, "secret")
			}
			assert.NotContains(t, httpErr.Error(), "secret")
			assert.NotContains(t, entries[1], "content_vector")
		})
	}

}

func TestDatasetServiceDeleteDocumentsByQueryIncompleteResult(t *testing.T) {
	ds, lim := newDatasetServiceMock(t)
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "kind", Type: interfaces.DataType_String}}}
	params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "kind", Operation: filter_condition.OperationEqual2, Value: "old"}}
	progress := &interfaces.DeleteByQueryResult{Deleted: 2, TimedOut: true, VersionConflicts: 1, Failures: []interfaces.DocumentWriteResult{{ID: "", Status: 400, ErrorCode: interfaces.DocumentInvalid}}}
	lim.EXPECT().DeleteDocumentsByQuery(gomock.Any(), "index", resource, params).Return(progress, interfaces.NewDeleteByQueryIncompleteError(progress))
	result, err := ds.DeleteDocumentsByQuery(context.Background(), resource, params)
	require.Same(t, progress, result)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, verrors.VegaBackend_Dataset_DeleteIncomplete, httpErr.ErrorCode)
	assert.Equal(t, 500, httpErr.HTTPCode)
	assert.Same(t, progress, httpErr.ErrorDetails)
}

func TestDatasetServiceReplaceDocumentChecksIndexResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []interfaces.DocumentWriteResult
		err     error
		ok      bool
	}{
		{"success", []interfaces.DocumentWriteResult{{ID: "doc", Status: 201}}, nil, true},
		{"item failure", []interfaces.DocumentWriteResult{{ID: "doc", Status: 429}}, nil, false},
		{"missing result", nil, nil, false},
		{"wrong ID", []interfaces.DocumentWriteResult{{ID: "other", Status: 201}}, nil, false},
		{"request failure", nil, errors.New("secret index detail"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			lim := newDatasetLocalIndexManagerMock(ctrl)
			resource := &interfaces.Resource{
				EntityMetadata:   interfaces.EntityMetadata{ID: "dataset"},
				LocalIndexName:   "index",
				SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_String}},
			}
			rs.EXPECT().CheckResourcePermission(gomock.Any(), "dataset", interfaces.OPERATION_TYPE_DATA_WRITE).Return(nil)
			lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: "doc", Document: map[string]any{"content": "hello"}}}).Return(tc.results, tc.err)
			err := (&datasetService{rs: rs, lim: lim}).ReplaceDocument(context.Background(), resource, "doc", map[string]any{"content": "hello"})
			if tc.ok {
				require.NoError(t, err)
			} else {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, 500, httpErr.HTTPCode)
				assert.NotContains(t, httpErr.Error(), "secret")
			}
		})
	}
}
