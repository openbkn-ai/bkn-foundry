// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource_data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	mock_interfaces "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index/opensearch"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query_control"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func newQueryResourceServiceMock(ctrl *gomock.Controller, resourceID string, queries int) *mock_interfaces.MockResourceService {
	resources := mock_interfaces.NewMockResourceService(ctrl)
	resources.EXPECT().CheckResourcePermission(gomock.Any(), resourceID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil).Times(queries)
	return resources
}

func expectSourceCatalog(catalogs *mock_interfaces.MockCatalogService, catalogID string, catalog *interfaces.Catalog, queries int) {
	catalogs.EXPECT().InternalGetByID(gomock.Any(), catalogID, false).Return(catalog, nil).Times(queries)
	catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil).Times(queries)
}

// These fixtures exercise query orchestration, not connector schema projection.
// Cases that verify projected capabilities provide explicit manager responses.
func newResourceDataLocalIndexManagerMock(ctrl *gomock.Controller) *mock_interfaces.MockLocalIndexManager {
	manager := mock_interfaces.NewMockLocalIndexManager(ctrl)
	manager.EXPECT().SchemaForQuery(gomock.Any()).DoAndReturn(func(schema []*interfaces.Property) ([]*interfaces.Property, error) {
		projected := make([]*interfaces.Property, 0, len(schema))
		for _, source := range schema {
			if source == nil {
				continue
			}
			if source.Type == interfaces.DataType_Binary || source.Type == interfaces.DataType_Json || source.Type == interfaces.DataType_Other {
				continue
			}
			field := *source
			field.OriginalName = source.Name
			field.Filterable = new(true)
			if field.Type == interfaces.DataType_LargeInteger {
				field.Type = interfaces.DataType_String
			}
			projected = append(projected, &field)
		}
		for _, field := range resourceDataGeneratedFieldsFixture(schema) {
			projected = append(projected, field)
		}
		return projected, nil
	}).AnyTimes()
	manager.EXPECT().GeneratedFields(gomock.Any()).DoAndReturn(func(schema []*interfaces.Property) (map[string]*interfaces.Property, error) {
		return resourceDataGeneratedFieldsFixture(schema), nil
	}).AnyTimes()
	return manager
}

// resourceDataGeneratedFieldsFixture 为查询编排测试提供显式的生成字段元数据。
func resourceDataGeneratedFieldsFixture(schema []*interfaces.Property) map[string]*interfaces.Property {
	generated := map[string]*interfaces.Property{}
	for _, source := range schema {
		if source == nil {
			continue
		}
		for _, feature := range source.Features {
			if feature.FeatureType == interfaces.PropertyFeatureType_Vector && feature.RefProperty == "" && (source.Type == interfaces.DataType_String || source.Type == interfaces.DataType_Text) {
				name := source.Name + "_vector"
				generated[name] = &interfaces.Property{Name: name, Type: interfaces.DataType_Vector, Filterable: new(true), Features: []interfaces.PropertyFeature{feature}}
			}
		}
	}
	return generated
}

func registerMockLogicalViewService(t *testing.T, service interfaces.LogicalViewService) {
	t.Helper()
	previous := resourcelogic.GetLogicalViewService()
	resourcelogic.SetLogicalViewService(service)
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
}

func TestMapQueryError(t *testing.T) {
	for _, invalidCode := range []string{verrors.VegaBackend_Resource_InvalidParameter, verrors.VegaBackend_Query_InvalidParameter} {
		t.Run(invalidCode, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				cause    error
				code     string
				status   int
				metadata map[string]any
			}{
				{name: "source read forbidden", cause: interfaces.NewSourceReadForbiddenError(errors.New("private driver diagnostic")), status: http.StatusForbidden, code: verrors.VegaBackend_Resource_SourceReadForbidden},
				{name: "source permission precedes stored condition provenance", cause: interfaces.NewStoredConditionBuildError(interfaces.NewSourceReadForbiddenError(errors.New("private driver diagnostic"))), status: http.StatusForbidden, code: verrors.VegaBackend_Resource_SourceReadForbidden},
				{name: "execution budget", cause: interfaces.NewQueryExecutionBudgetError("row_scan", errors.New("private driver diagnostic")), status: http.StatusUnprocessableEntity, code: verrors.VegaBackend_Query_ExecutionBudgetExceeded, metadata: map[string]any{"budget": "row_scan"}},
				{name: "stored execution budget", cause: interfaces.NewStoredConditionBuildError(interfaces.NewQueryExecutionBudgetError("row_scan", errors.New("private driver diagnostic"))), status: http.StatusUnprocessableEntity, code: verrors.VegaBackend_Query_ExecutionBudgetExceeded, metadata: map[string]any{"budget": "row_scan"}},
				{name: "time range becomes HTTP 400", cause: interfaces.NewTemporalRangeError("created", "date_nanos", 2147483647, "day"), code: verrors.VegaBackend_Resource_QueryTimeOutOfRange, metadata: map[string]any{"field": "created", "field_type": "date_nanos", "interval": int64(2147483647), "unit": "day"}},
				{name: "stored time range becomes HTTP 400", cause: interfaces.NewStoredConditionBuildError(interfaces.NewTemporalRangeError("created", "date_nanos", 2147483647, "day")), code: verrors.VegaBackend_Resource_QueryTimeOutOfRange, metadata: map[string]any{"field": "created", "field_type": "date_nanos", "interval": int64(2147483647), "unit": "day"}},
				{name: "keyword limit", cause: interfaces.NewKeywordLimitError("status", 256), code: verrors.VegaBackend_Resource_QueryValueExceedsKeywordLimit,
					metadata: map[string]any{"field": "status", "limit": 256}},
				{name: "unknown output", cause: interfaces.NewOutputFieldError(interfaces.OutputFieldUnknown, "missing"), code: verrors.VegaBackend_Query_InvalidParameter_OutputField},
				{name: "unsupported output", cause: interfaces.NewOutputFieldError(interfaces.OutputFieldUnsupported, "blob"), code: verrors.VegaBackend_Query_UnsupportedOutputField},
				{name: "no queryable output", cause: interfaces.NewOutputFieldError(interfaces.OutputFieldNoneQueryable, ""), code: verrors.VegaBackend_Query_NoQueryableFields},
				{name: "output alias conflict", cause: interfaces.NewOutputFieldError(interfaces.OutputFieldAliasConflict, "name"),
					code: verrors.VegaBackend_Query_InvalidParameter, metadata: map[string]any{"reason": string(interfaces.OutputFieldAliasConflict)}},
				{name: "generic condition", cause: interfaces.NewConditionBuildError("invalid condition"), code: invalidCode},
				{name: "unsupported operation", cause: interfaces.NewUnsupportedOperationError("regex", errors.New("unsupported by this channel")), code: invalidCode},
				{name: "source query input", cause: interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterUnknownColumn, errors.New("private driver diagnostic")), code: invalidCode},
				{name: "stored generic condition", cause: interfaces.NewStoredConditionBuildError(interfaces.NewConditionBuildError("invalid saved condition"))},
				{name: "stored keyword", cause: interfaces.NewStoredConditionBuildError(interfaces.NewKeywordLimitError("status", 256))},
				{name: "stored output", cause: interfaces.NewStoredConditionBuildError(interfaces.NewOutputFieldError(interfaces.OutputFieldUnknown, "missing"))},
				{name: "already mapped", cause: httperrors.NewHTTPError(t.Context(), http.StatusConflict, verrors.VegaBackend_Catalog_IsDisabled), status: http.StatusConflict, code: verrors.VegaBackend_Catalog_IsDisabled},
				{name: "unknown failure", cause: errors.New("private driver diagnostic")},
			} {
				t.Run(tc.name, func(t *testing.T) {
					err := fmt.Errorf("query execution wrapper: %w", tc.cause)
					mapped := MapQueryError(t.Context(), err, invalidCode)
					if tc.code == "" {
						assert.Nil(t, mapped)
						return
					}
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, mapped, &httpErr)
					status := tc.status
					if status == 0 {
						status = http.StatusBadRequest
					}
					assert.Equal(t, status, httpErr.HTTPCode)
					assert.Equal(t, tc.code, httpErr.ErrorCode)
					assert.Equal(t, tc.metadata, httpErr.Metadata)
					assert.NotContains(t, httpErr.Error(), "private driver diagnostic")
					assert.NotContains(t, httpErr.Error(), "query execution wrapper")
				})
			}
		})
	}

}

func TestQuerySourcePageVectorConditionErrorProvenance(t *testing.T) {
	for _, tc := range []struct {
		name             string
		stored           bool
		modelFailure     bool
		embeddingFailure bool
		statusCode       int
	}{
		{name: "stored condition", stored: true, statusCode: http.StatusInternalServerError},
		{name: "request condition", statusCode: http.StatusInternalServerError},
		{name: "model lookup fails", modelFailure: true, statusCode: http.StatusInternalServerError},
		{name: "embedding service fails", embeddingFailure: true, statusCode: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCS := mock_interfaces.NewMockCatalogService(ctrl)
			mockMFS := mock_interfaces.NewMockModelFactoryService(ctrl)
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}
			switch {
			case tc.modelFailure:
				mockMFS.EXPECT().GetModelByID(gomock.Any(), "removed-model").Return(nil, errors.New("private model service failure"))
			case tc.embeddingFailure:
				model := &interfaces.SmallModel{ModelID: "removed-model"}
				mockMFS.EXPECT().GetModelByID(gomock.Any(), "removed-model").Return(model, nil)
				mockMFS.EXPECT().GetVector(gomock.Any(), model, []string{"query text"}).Return(nil, errors.New("private embedding service failure"))
			default:
				mockMFS.EXPECT().GetModelByID(gomock.Any(), "removed-model").Return(nil, nil)
			}
			rds := &resourceDataService{cs: mockCS, mfs: mockMFS, lim: newResourceDataLocalIndexManagerMock(ctrl)}
			resource := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "source"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable,
				LocalIndexName: "source-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "removed-model"},
				SchemaDefinition: []*interfaces.Property{{Name: "embedding", Type: interfaces.DataType_Vector,
					Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}}}},
			}
			condition := &interfaces.FilterCondCfg{Field: "embedding", Operation: filter_condition.OperationKnnVector,
				ValueFrom: interfaces.ValueFrom_Const, Value: "query text"}
			params := &interfaces.ResourceDataQueryParams{FilterCondCfg: condition}
			if tc.stored {
				params.FilterCondCfg = nil
				params.FixedFilterCondCfg = condition
			}
			rowsResult, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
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
			assert.Equal(t, tc.statusCode, httpErr.HTTPCode)
			assert.NotContains(t, httpErr.ErrorDetails, "private")
		})
	}
}

func TestResourceDataServiceValidateOutputFieldsParams(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryDataset, interfaces.ResourceCategoryFileset, interfaces.ResourceCategoryLogicalView} {
		t.Run(category, func(t *testing.T) {
			resource := &interfaces.Resource{Category: category, SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
			for _, fields := range [][]string{{"missing"}, {"id", "missing"}, {""}} {
				params := &interfaces.ResourceDataQueryParams{OutputFields: fields}
				before := append([]string(nil), fields...)
				err := (&resourceDataService{}).validateOutputFieldsParams(resource, params)
				var projection *interfaces.OutputFieldError
				require.ErrorAs(t, err, &projection)
				assert.Equal(t, interfaces.OutputFieldUnknown, projection.Reason)
				assert.Equal(t, before, params.OutputFields)
			}
			for _, fields := range [][]string{nil, {}, {"id"}} {
				require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, &interfaces.ResourceDataQueryParams{OutputFields: fields}))
			}
		})
	}
	t.Run("group projections use published result aliases", func(t *testing.T) {
		rds := &resourceDataService{}
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", Type: interfaces.DataType_Datetime},
		}}
		params := &interfaces.ResourceDataQueryParams{
			GroupBy: []*interfaces.GroupByItem{
				{Property: "created_at", ResultAlias: "created_day", CalendarInterval: "day"},
				{Property: "created_at", ResultAlias: "created_month", CalendarInterval: "month"},
			},
			OutputFields: []string{"created_month"},
		}
		require.NoError(t, rds.validateOutputFieldsParams(resource, params))
		rows := []map[string]any{{"created_day": 1767398400000, "created_month": 1767225600000}}
		assert.Equal(t, []map[string]any{{"created_month": 1767225600000}}, projectAggregateOutputFields(rows, params))

		params.OutputFields = []string{"created_at"}
		var projection *interfaces.OutputFieldError
		require.ErrorAs(t, rds.validateOutputFieldsParams(resource, params), &projection)
		assert.Equal(t, interfaces.OutputFieldUnknown, projection.Reason)
	})
	t.Run("aggregate result aliases follow the current query", func(t *testing.T) {
		rds := &resourceDataService{}
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable}
		for _, alias := range []string{"", "total"} {
			field := alias
			if field == "" {
				field = "__value"
			}
			params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count", Alias: alias}, OutputFields: []string{field}}
			require.NoError(t, rds.validateOutputFieldsParams(resource, params))
			params.OutputFields = []string{"unrelated_alias"}
			require.Error(t, rds.validateOutputFieldsParams(resource, params))
		}
	})

	t.Run("managed-index unavailable fields remain valid output fields", func(t *testing.T) {
		for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset} {
			for _, typ := range []string{interfaces.DataType_Binary, interfaces.DataType_Other} {
				resource := &interfaces.Resource{Category: category, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "value", Type: typ}, {Name: "json", Type: interfaces.DataType_Json}}}
				for _, selected := range [][]string{{"value"}, {"id", "value"}} {
					params := &interfaces.ResourceDataQueryParams{OutputFields: selected}
					require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, params))
					assert.Equal(t, selected, params.OutputFields)
				}
				for _, selected := range [][]string{nil, {}, {"id"}, {"json"}} {
					require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, &interfaces.ResourceDataQueryParams{OutputFields: selected}))
				}
				ignore := true
				if category == interfaces.ResourceCategoryTable {
					require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, &interfaces.ResourceDataQueryParams{OutputFields: []string{"value"}, IgnoreLocalIndex: &ignore}))
				}
			}
		}
	})
	t.Run("aggregate output contains only grouping dimensions and its actual alias", func(t *testing.T) {
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id"}, {Name: "region"}, {Name: "value", Type: interfaces.DataType_Other}}}
		params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "region"}}, Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"}}
		for _, name := range []string{"id", "value", "__value", "_score"} {
			params.OutputFields = []string{name}
			require.Error(t, (&resourceDataService{}).validateOutputFieldsParams(resource, params), name)
		}
		for _, fields := range [][]string{nil, {}, {"region"}, {"total"}, {"region", "total"}} {
			params.OutputFields = fields
			require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, params))
		}
		params.Aggregation = nil
		params.Having = &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0}
		params.OutputFields = []string{"region", "__value"}
		require.NoError(t, (&resourceDataService{}).validateOutputFieldsParams(resource, params))
		params.Having = nil
		params.OutputFields = []string{"__value"}
		require.Error(t, (&resourceDataService{}).validateOutputFieldsParams(resource, params))
	})

	t.Run("score requires another output field", func(t *testing.T) {
		rds := &resourceDataService{}
		for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryDataset, interfaces.ResourceCategoryAPI, interfaces.ResourceCategoryLogicalView} {
			t.Run(category, func(t *testing.T) {
				resource := &interfaces.Resource{Category: category, SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
				for _, fields := range [][]string{{interfaces.FieldScore}, {interfaces.FieldScore, interfaces.FieldScore}} {
					params := &interfaces.ResourceDataQueryParams{OutputFields: fields}
					var projection *interfaces.OutputFieldError
					require.ErrorAs(t, rds.validateOutputFieldsParams(resource, params), &projection)
					assert.Equal(t, interfaces.OutputFieldNoneQueryable, projection.Reason)
				}
				params := &interfaces.ResourceDataQueryParams{OutputFields: []string{interfaces.FieldScore, "id"}}
				require.NoError(t, rds.validateOutputFieldsParams(resource, params))
				params.OutputFields = []string{interfaces.FieldScore, "missing"}
				var projection *interfaces.OutputFieldError
				require.ErrorAs(t, rds.validateOutputFieldsParams(resource, params), &projection)
				assert.Equal(t, interfaces.OutputFieldUnknown, projection.Reason)
			})
		}
	})
}

func TestQuerySourcePageSearchPrerequisitesPrecedeOutputFields(t *testing.T) {
	for _, operation := range []string{filter_condition.OperationMatch, filter_condition.OperationMatchPhrase, filter_condition.OperationMultiMatch, filter_condition.OperationKnnVector} {
		for _, ignore := range []bool{false, true} {
			for _, nested := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/ignore_index=%t/nested=%t", operation, ignore, nested), func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					catalog := &interfaces.Catalog{Enabled: true}
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "title", Type: interfaces.DataType_Text}}}
					if ignore {
						resource.LocalIndexName = "index"
						resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					}
					condition := &interfaces.FilterCondCfg{Field: "title", Operation: operation, Value: "search text"}
					if nested {
						condition = &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{condition}}
					}
					params := &interfaces.ResourceDataQueryParams{IgnoreLocalIndex: &ignore, OutputFields: []string{"id", "_score"}, FilterCondCfg: condition}
					models := mock_interfaces.NewMockModelFactoryService(ctrl)
					catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					rowsResult, err := (&resourceDataService{cs: catalogs, mfs: models, lim: newResourceDataLocalIndexManagerMock(ctrl)}).QuerySourcePage(context.Background(), resource, params, nil, catalog)
					var rows []map[string]any
					var total *int64
					if rowsResult != nil {
						rows = rowsResult.Entries
						total = rowsResult.TotalCount
					}
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
					if ignore {
						assert.Contains(t, httpErr.ErrorDetails, "ignore_local_index")
					} else if operation == filter_condition.OperationKnnVector {
						assert.Contains(t, httpErr.ErrorDetails, "build one before vector search")
					} else {
						assert.Contains(t, httpErr.ErrorDetails, "build one before full-text search")
					}
					assert.NotContains(t, httpErr.ErrorDetails, "unknown output field")
					assert.Nil(t, rows)
					assert.Zero(t, total)
				})
			}
		}
	}
}

func TestQuerySourcePageInvalidOutputFields(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryDataset, interfaces.ResourceCategoryFileset, interfaces.ResourceCategoryLogicalView} {
		t.Run(category, func(t *testing.T) {
			for _, fields := range [][]string{{"missing"}, {"id", "missing"}} {
				ctrl := gomock.NewController(t)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				rds := &resourceDataService{cs: catalogs, lim: newResourceDataLocalIndexManagerMock(ctrl)}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Category: category, SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
				managedIndex := category == interfaces.ResourceCategoryDataset
				if managedIndex {
					resource.LocalIndexName = "dataset-index"
					resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
				}
				catalog := &interfaces.Catalog{Enabled: true}
				if !managedIndex {
					catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
				}
				params := &interfaces.ResourceDataQueryParams{OutputFields: fields}
				page, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if page != nil {
					rows = page.Entries
					total = page.TotalCount
				}
				var output *interfaces.OutputFieldError
				require.ErrorAs(t, err, &output)
				assert.Equal(t, interfaces.OutputFieldUnknown, output.Reason)
				assert.Equal(t, "missing", output.Field)
				assert.Nil(t, rows)
				assert.Zero(t, total)
				assert.Equal(t, fields, params.OutputFields)
			}
		})
	}
}

func TestQuerySourcePageClassifiesOutputFieldErrors(t *testing.T) {
	for _, tc := range []struct {
		reason interfaces.OutputFieldErrorReason
		code   string
		stored bool
	}{
		{interfaces.OutputFieldUnknown, verrors.VegaBackend_Query_InvalidParameter_OutputField, false},
		{interfaces.OutputFieldUnsupported, verrors.VegaBackend_Query_UnsupportedOutputField, false},
		{interfaces.OutputFieldNoneQueryable, verrors.VegaBackend_Query_NoQueryableFields, false},
		{interfaces.OutputFieldUnsupported, "", true},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			factory := mock_interfaces.NewMockConnectorFactory(ctrl)
			connector := mock_interfaces.NewMockTableConnector(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "value", Type: interfaces.DataType_String}}}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "mariadb"}
			if !tc.stored {
				catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(catalog, nil)
			}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			factory.EXPECT().CreateConnectorInstance(gomock.Any(), "mariadb", gomock.Any()).Return(connector, nil)
			connector.EXPECT().Connect(gomock.Any()).Return(nil)
			connector.EXPECT().Close(gomock.Any()).Return(nil)
			var cause error = interfaces.NewOutputFieldError(tc.reason, "value")
			if tc.stored {
				cause = interfaces.NewStoredConditionBuildError(cause)
			}
			connector.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(nil, fmt.Errorf("build query: %w", cause))
			rds := &resourceDataService{cs: catalogs, cf: factory}
			if tc.stored {
				page, err := rds.QuerySourcePage(t.Context(), resource, &interfaces.ResourceDataQueryParams{}, nil, catalog)
				var rows []map[string]any
				var total *int64
				if page != nil {
					rows = page.Entries
					total = page.TotalCount
				}
				var stored *interfaces.StoredConditionBuildError
				require.ErrorAs(t, err, &stored)
				require.ErrorIs(t, err, cause)
				assert.Nil(t, rows)
				assert.Zero(t, total)
			} else {
				rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
				result, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, tc.code, httpErr.ErrorCode)
				assert.Nil(t, result)
			}
		})
	}
	t.Run("index source preserves wrapped stored condition failures", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		factory := mock_interfaces.NewMockConnectorFactory(ctrl)
		connector := mock_interfaces.NewMockIndexConnector(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryIndex,
			SourceIdentifier: "physical-index",
			SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text}}}
		fixed := &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationEqual,
			ValueFrom: interfaces.ValueFrom_Const, Value: "example"}
		params := &interfaces.ResourceDataQueryParams{FixedFilterCondCfg: fixed}
		catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch"}
		catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
		factory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
		connector.EXPECT().Connect(gomock.Any()).Return(nil)
		connector.EXPECT().Close(gomock.Any()).Return(nil)
		cause := interfaces.NewConditionBuildError("text field has no keyword feature")
		storedCause := interfaces.NewStoredConditionBuildError(cause)
		connector.EXPECT().ExecuteQuery(gomock.Any(), resource.SourceIdentifier, resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Same(t, fixed, query.FixedFilterCondCfg)
				require.NotNil(t, query.FixedActualFilterCond)
				assert.Same(t, query.FixedActualFilterCond, query.ActualFilterCond)
				return nil, fmt.Errorf("compile index query: %w", storedCause)
			})
		service := &resourceDataService{cs: catalogs, cf: factory}

		rowsResult5, err := service.QuerySourcePage(context.Background(), resource, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult5 != nil {
			rows = rowsResult5.Entries
			total = rowsResult5.TotalCount
		}

		assert.Nil(t, rows)
		assert.Zero(t, total)
		var stored *interfaces.StoredConditionBuildError
		require.ErrorAs(t, err, &stored)
		assert.Same(t, storedCause, stored)
		assert.ErrorIs(t, err, cause)
	})

}

func TestQuerySourcePageAppliesManagedIndexFieldPolicy(t *testing.T) {
	for _, typ := range []string{interfaces.DataType_Binary, interfaces.DataType_Other} {
		for _, selected := range [][]string{nil, {}, {"value"}, {"id", "value"}, {"id"}} {
			t.Run(fmt.Sprintf("%s/output=%v", typ, selected), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				index := newResourceDataLocalIndexManagerMock(ctrl)
				catalog := &interfaces.Catalog{Enabled: true}
				resource := &interfaces.Resource{CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "value", Type: typ}}}
				params := &interfaces.ResourceDataQueryParams{OutputFields: selected}
				service := &resourceDataService{cs: catalogs, lim: index}
				if typ == interfaces.DataType_Other && slices.Contains(selected, "value") {
					result, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
					var queryErr *httperrors.HTTPError
					require.ErrorAs(t, err, &queryErr)
					assert.Equal(t, http.StatusBadRequest, queryErr.HTTPCode)
					assert.Contains(t, queryErr.ErrorDetails, "value")
					assert.Nil(t, result)
					return
				}
				wantParams := *params
				if typ == interfaces.DataType_Other && len(selected) == 0 {
					wantParams.OutputFields = []string{"id"}
				}
				stored := map[string]any{}
				if len(selected) == 0 || slices.Contains(selected, "id") {
					stored["id"] = 1
				}
				index.EXPECT().ListDocuments(gomock.Any(), "index", resource, &wantParams).Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{stored}, TotalCount: new(int64(1))}, nil)
				rowsResult, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if rowsResult != nil {
					rows = rowsResult.Entries
					total = rowsResult.TotalCount
				}
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, new(int64(1)), total)
				if typ == interfaces.DataType_Binary && (len(selected) == 0 || slices.Contains(selected, "value")) {
					assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeUnavailable}, rows[0]["value"])
				} else {
					assert.NotContains(t, rows[0], "value")
				}
				assert.Equal(t, selected, params.OutputFields)
			})
		}
	}
}

func TestQueryLocalIndexWithPagingRejectsOtherFields(t *testing.T) {
	view := &interfaces.Resource{
		Category:         interfaces.ResourceCategoryLogicalView,
		LogicalType:      "query",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		LocalIndexName:   "view-index",
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
			{Name: "embedding", Type: interfaces.DataType_Other},
		},
	}
	params := &interfaces.ResourceDataQueryParams{OutputFields: []string{"embedding"}}
	result, err := (&resourceDataService{}).QueryLocalIndexWithPaging(t.Context(), view, params)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, verrors.VegaBackend_Query_UnsupportedOutputField, failure.ErrorCode)
	assert.Nil(t, result)
}

func TestResourceDataPagingPreservesStoredOtherFilterError(t *testing.T) {
	view := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "view"},
		Category:         interfaces.ResourceCategoryLogicalView,
		LogicalType:      "query",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		LocalIndexName:   "view-index",
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
			{Name: "opaque", Type: interfaces.DataType_Other, Filterable: new(false)},
		},
	}
	params := &interfaces.ResourceDataQueryParams{
		FixedFilterCondCfg: &interfaces.FilterCondCfg{Field: "opaque", Operation: filter_condition.OperationEqual, Value: "x"},
	}
	for _, tc := range []struct {
		name       string
		localIndex bool
	}{
		{name: "resource paging"},
		{name: "local index paging", localIndex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resources := mock_interfaces.NewMockResourceService(gomock.NewController(t))
			service := &resourceDataService{rs: resources}
			var result *interfaces.ResourceDataQueryResult
			var err error
			if tc.localIndex {
				result, err = service.QueryLocalIndexWithPaging(t.Context(), view, params)
			} else {
				resources.EXPECT().CheckResourcePermission(t.Context(), view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
				result, err = service.QueryWithPaging(t.Context(), view, params)
			}
			assert.Nil(t, result)
			var stored *interfaces.StoredConditionBuildError
			require.ErrorAs(t, err, &stored)
			assert.ErrorContains(t, stored.Cause, `field "opaque" is not filterable`)
		})
	}
}

func TestQuerySourcePageRejectsNonCalendarGroupFields(t *testing.T) {
	for _, approximate := range []*bool{nil, new(false)} {
		name := "grouping"
		if approximate != nil {
			name = "exact count_distinct"
		}
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			catalogs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			service := &resourceDataService{cs: catalogs}
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
				{Name: "label", Type: interfaces.DataType_String},
			}}
			params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{
				{Property: "label", CalendarInterval: interfaces.CALENDAR_UNIT_WEEK},
			}}
			if approximate != nil {
				params.Aggregation = &interfaces.Aggregation{Property: "label", Aggr: "count_distinct", AllowApproximate: approximate}
			}
			result, err := service.QuerySourcePage(t.Context(), resource, params, nil, nil)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Nil(t, result)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_InvalidParameter_CalendarInterval, httpErr.ErrorCode)
		})
	}
}

func TestQuerySourcePageProjectsAggregateOutput(t *testing.T) {
	for _, channel := range []string{"source", "local_index"} {
		t.Run(channel, func(t *testing.T) {
			for _, selected := range [][]string{nil, {}, {"region"}, {"total"}, {"region", "total"}} {
				ctrl := gomock.NewController(t)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "mariadb"}
				rds := &resourceDataService{cs: catalogs}
				resource := &interfaces.Resource{CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, {Name: "region", Type: interfaces.DataType_String}, {Name: "total", Type: interfaces.DataType_Binary}}}
				params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "region"}}, Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"}, OutputFields: selected}
				original := []map[string]any{{"region": "east", "total": int64(2)}, {"region": nil, "total": int64(2)}}
				if channel == "local_index" {
					resource.LocalIndexName = "index"
					resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					index := newResourceDataLocalIndexManagerMock(ctrl)
					rds.lim = index
					index.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).Return(&interfaces.ResourceDataQueryResult{Entries: original, TotalCount: new(int64(42))}, nil)
				} else {
					factory := mock_interfaces.NewMockConnectorFactory(ctrl)
					connector := mock_interfaces.NewMockTableConnector(ctrl)
					rds.cf = factory
					catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					factory.EXPECT().CreateConnectorInstance(gomock.Any(), "mariadb", gomock.Any()).Return(connector, nil)
					connector.EXPECT().Connect(gomock.Any()).Return(nil)
					connector.EXPECT().Close(gomock.Any()).Return(nil)
					connector.EXPECT().ExecuteQuery(gomock.Any(), resource, params).Return(&interfaces.ResourceDataQueryResult{Entries: original, TotalCount: new(int64(42))}, nil)
				}
				rowsResult, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if rowsResult != nil {
					rows = rowsResult.Entries
					total = rowsResult.TotalCount
				}
				require.NoError(t, err)
				require.Len(t, rows, 2)
				assert.Equal(t, new(int64(42)), total)
				fields := selected
				if len(fields) == 0 {
					fields = []string{"region", "total"}
				}
				for i, row := range rows {
					assert.Len(t, row, len(fields))
					for _, field := range fields {
						assert.Contains(t, row, field)
						assert.Equal(t, original[i][field], row[field])
					}
				}
				assert.Equal(t, []map[string]any{{"region": "east", "total": int64(2)}, {"region": nil, "total": int64(2)}}, original)
				assert.Equal(t, selected, params.OutputFields)
			}
		})
	}
}

func TestEnsureResourceQueryableMetadata(t *testing.T) {
	tests := []struct {
		name        string
		resource    *interfaces.Resource
		wantError   bool
		wantDetails string
	}{
		{
			name: "rejects empty schema after discover failure for any resource category",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
				Enabled:            true,
				Category:           interfaces.ResourceCategoryFileset,
				LastDiscoverStatus: interfaces.DiscoverStatusError,
			},
			wantError:   true,
			wantDetails: "resource metadata discovery failed; refresh the resource schema before querying",
		},
		{
			name: "rejects empty schema after a successful discovery observation",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "fileset-1"},
				Enabled:            true,
				Category:           interfaces.ResourceCategoryFileset,
				LastDiscoverStatus: interfaces.DiscoverStatusUnchanged,
			},
			wantError:   true,
			wantDetails: "resource schema definition is empty; refresh the resource schema before querying",
		},
		{
			name: "allows last known schema after discover failure",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
				Enabled:            true,
				Category:           interfaces.ResourceCategoryTable,
				LastDiscoverStatus: interfaces.DiscoverStatusError,
				SchemaDefinition:   []*interfaces.Property{{Name: "id"}},
			},
		},
		{
			name: "rejects a missing resource even when its previous schema remains",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
				Enabled:            true,
				Category:           interfaces.ResourceCategoryDataset,
				LastDiscoverStatus: interfaces.DiscoverStatusMissing,
				SchemaDefinition:   []*interfaces.Property{{Name: "id"}},
			},
			wantError:   true,
			wantDetails: "resource is missing from its source; run discovery and restore the source resource before querying",
		},
		{
			name: "allows restored resource metadata",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
				Enabled:            true,
				Category:           interfaces.ResourceCategoryDataset,
				LastDiscoverStatus: interfaces.DiscoverStatusRestored,
				SchemaDefinition:   []*interfaces.Property{{Name: "id"}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := resourcelogic.EnsureResourceQueryable(context.Background(), test.resource)
			if !test.wantError {
				require.NoError(t, err)
				return
			}

			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Resource_MetadataUnavailable, httpErr.ErrorCode)
			assert.Equal(t, test.wantDetails, httpErr.ErrorDetails)
		})
	}
}

func TestEnsureResourceQueryableDoesNotExposeStatusMessage(t *testing.T) {
	resource := &interfaces.Resource{
		EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
		Enabled:            true,
		Category:           interfaces.ResourceCategoryFileset,
		LastDiscoverStatus: interfaces.DiscoverStatusError,
		StatusMessage:      "discover metadata failed: syntax error at or near LATERAL",
	}

	_, err := resourcelogic.EnsureResourceQueryable(context.Background(), resource)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.NotContains(t, httpErr.ErrorDetails, resource.StatusMessage)
	assert.NotContains(t, httpErr.ErrorDetails, "syntax error at or near LATERAL")
}

func TestResourceDataServiceQueryWithPagingAPI(t *testing.T) {
	for _, scenario := range []string{
		"single", "configured single", "sort ignored", "unknown sort field", "unknown cursor sort field", "null sort item", "invalid cursor keep alive",
		"requested total", "output fields", "unknown output field", "app proxy unknown output field",
		"app proxy", "denied resource", "cursor without paging rule", "cursor token", "invalid paging mode",
		"extension failure", "unavailable", "cancelled context",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := mock_interfaces.NewMockResourceService(ctrl)
			cs := mock_interfaces.NewMockCatalogService(ctrl)
			cf := mock_interfaces.NewMockConnectorFactory(ctrl)
			service := &resourceDataService{rs: rs, cs: cs, cf: cf}
			previous := resourcelogic.GetAPIResourceService()
			resourcelogic.SetAPIResourceService(nil)
			t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
			candidate := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryAPI, APIEffectType: interfaces.APIEffectRead, Enabled: true, Status: interfaces.ResourceStatusActive,
				SchemaDefinition: []*interfaces.Property{{Name: "id", OriginalName: "source_id", Type: interfaces.DataType_Integer}},
				APIDefinition:    &interfaces.APIDefinition{Variables: map[string]interfaces.CatalogVariable{"credential": {Value: "ENC:stored-fixture", Sensitive: true}}}, LogicDefinitionStr: "stored-definition"}
			params := &interfaces.ResourceDataQueryParams{NeedTotal: scenario == "requested total", BinaryMode: new(interfaces.BinaryModeMetadata)}
			if scenario == "configured single" || scenario == "invalid cursor keep alive" {
				candidate.APIDefinition.PagingRule = &interfaces.APIPagingRule{Mode: "page", DefaultLimit: 1, MaxLimit: 1}
			}
			if scenario == "invalid cursor keep alive" {
				params.Paging.Mode = interfaces.PagingModeCursor
				params.Paging.KeepAliveSec = -1
			}
			var sortErrorDetails string
			switch scenario {
			case "sort ignored":
				params.Sort = []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}, {Field: "id", Direction: interfaces.ASC_DIRECTION}}
			case "unknown sort field", "unknown cursor sort field":
				params.Sort = []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}, {Field: "source_id", Direction: interfaces.DESC_DIRECTION}}
				sortErrorDetails = `field "source_id" not found in schema`
			case "null sort item":
				params.Sort = []*interfaces.SortField{nil}
				sortErrorDetails = "sort items must be objects"
			}
			if scenario == "unknown cursor sort field" {
				candidate.APIDefinition.PagingRule = &interfaces.APIPagingRule{Mode: "page", DefaultLimit: 1, MaxLimit: 1}
				params.Paging.Mode = interfaces.PagingModeCursor
			}
			unknownOutputField := scenario == "unknown output field" || scenario == "app proxy unknown output field"
			if unknownOutputField || scenario == "denied resource" {
				params.OutputFields = []string{"id", "source_id"}
			} else if scenario == "output fields" {
				params.OutputFields = []string{"id"}
			}
			ctx, cancel := context.WithDeadline(t.Context(), time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC))
			defer cancel()
			if scenario == "cancelled context" {
				cancel()
			}
			var expectedErr error
			if scenario == "denied resource" {
				expectedErr = httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
			}
			if scenario == "app proxy" || scenario == "app proxy unknown output field" {
				ctx = interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{ID: "proxy", Type: "app"})
			}
			if scenario == "cursor token" || scenario == "unknown cursor sort field" {
				ctx = resourceDataCursorTestContext(ctx)
			}
			rs.EXPECT().CheckResourcePermission(ctx, candidate.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(expectedErr)
			switch scenario {
			case "cursor without paging rule":
				params.Paging.Mode = interfaces.PagingModeCursor
			case "cursor token":
				params.Paging.Cursor = "opaque"
			case "invalid paging mode":
				params.Paging.Mode = "invalid"
			}
			cs.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			if scenario != "unavailable" {
				extension := mock_interfaces.NewMockAPIResourceService(ctrl)
				resourcelogic.SetAPIResourceService(extension)
				if unknownOutputField || sortErrorDetails != "" || scenario == "denied resource" || scenario == "invalid cursor keep alive" ||
					scenario == "cursor token" || scenario == "invalid paging mode" {
					extension.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				} else {
					if scenario == "extension failure" {
						expectedErr = httperrors.NewHTTPError(ctx, http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed).WithMetadata(map[string]any{"stage": "response", "upstream_status": 401})
					}
					if scenario == "cancelled context" {
						expectedErr = httperrors.NewHTTPError(ctx, http.StatusGatewayTimeout, verrors.VegaBackend_Query_ExecuteFailed)
					}
					request := params
					if scenario == "cursor without paging rule" {
						single := *params
						single.Paging.Mode = interfaces.PagingModeSingle
						request = &single
					}
					extension.EXPECT().Query(gomock.Any(), candidate, request).DoAndReturn(func(received context.Context, resource *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						assert.Same(t, candidate, resource)
						if scenario != "cursor without paging rule" {
							assert.Same(t, params, query)
						}
						expectedDeadline, expectedOK := ctx.Deadline()
						deadline, ok := received.Deadline()
						assert.Equal(t, expectedOK, ok)
						assert.Equal(t, expectedDeadline, deadline)
						assert.Equal(t, ctx.Done(), received.Done())
						assert.Equal(t, "ENC:stored-fixture", resource.APIDefinition.Variables["credential"].Value)
						assert.Zero(t, query.Paging.Limit, "Resource-specific defaults belong to the extension")
						if expectedErr != nil {
							return nil, expectedErr
						}
						result := &interfaces.ResourceDataQueryResult{
							Entries: []map[string]any{{"id": 1}}, TotalCount: new(int64(8)), IsSorted: scenario == "sort ignored",
						}
						if scenario == "sort ignored" {
							assert.Equal(t, []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}, {Field: "id", Direction: interfaces.ASC_DIRECTION}}, query.Sort)
							result.Warnings = []string{"API Resource does not support sorting; sort was ignored"}
						}
						return result, nil
					})
				}
			}
			result, err := service.QueryWithPaging(ctx, candidate, params)
			switch scenario {
			case "single", "configured single", "sort ignored", "requested total", "output fields", "app proxy", "cursor without paging rule":
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"id": 1}}, result.Entries)
				assert.Equal(t, interfaces.ResourceQueryFromSource, result.QuerySource)
				assert.False(t, result.IsApproximate)
				assert.False(t, result.IsSorted)
				if scenario == "sort ignored" {
					assert.Equal(t, []string{"API Resource does not support sorting; sort was ignored"}, result.Warnings)
				}
				if scenario == "requested total" {
					assert.Equal(t, new(int64(8)), result.TotalCount)
				} else {
					assert.Nil(t, result.TotalCount)
				}
				assert.Equal(t, &interfaces.PagingResponse{}, result.Paging)
				if scenario == "cursor without paging rule" {
					assert.Equal(t, interfaces.PagingModeCursor, params.Paging.Mode)
				}
			case "denied resource", "extension failure", "cancelled context":
				assert.Nil(t, result)
				assert.Same(t, expectedErr, err)
			case "unknown sort field", "unknown cursor sort field", "null sort item":
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
				assert.Equal(t, sortErrorDetails, failure.ErrorDetails)
			case "unknown output field", "app proxy unknown output field":
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter_OutputField, failure.ErrorCode)
				assert.Contains(t, failure.ErrorDetails, "source_id")
			case "invalid paging mode", "invalid cursor keep alive":
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
			case "cursor token":
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusNotFound, failure.HTTPCode)
			default:
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				status := http.StatusBadRequest
				if scenario == "unavailable" {
					status = http.StatusNotImplemented
				}
				assert.Equal(t, status, failure.HTTPCode)
			}
			assert.Equal(t, "stored-definition", candidate.LogicDefinitionStr)
			assert.Equal(t, "ENC:stored-fixture", candidate.APIDefinition.Variables["credential"].Value)
		})
	}
}

func TestResourceDataServiceQueryAPICursor(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	service := &resourceDataService{rs: rs}
	previous := resourcelogic.GetAPIResourceService()
	extension := mock_interfaces.NewMockAPIResourceService(ctrl)
	resourcelogic.SetAPIResourceService(extension)
	t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "api"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryAPI,
		APIEffectType: interfaces.APIEffectRead, Enabled: true, Status: interfaces.ResourceStatusActive,
		SchemaDefinition: []*interfaces.Property{{Name: "id"}, {Name: "created", Type: interfaces.DataType_Datetime}},
		APIDefinition: &interfaces.APIDefinition{PagingRule: &interfaces.APIPagingRule{
			Mode: "page", DefaultLimit: 2, MaxLimit: 2,
		}},
	}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller"})
	sort := []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}}
	filter := map[string]any{"field": "created", "operation": "<=", "value": "2026-08-13T09:30:00Z"}
	params := &interfaces.ResourceDataQueryParams{
		Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, KeepAliveSec: 60},
		NeedTotal: true, OutputFields: []string{"id"}, Sort: sort,
		FilterCondition: filter,
	}
	initial := &interfaces.ResourceDataQueryParams{
		Paging:    interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
		NeedTotal: true, OutputFields: []string{"id"}, Sort: sort,
		FilterCondition: filter,
	}
	continuation := &interfaces.ResourceDataQueryParams{
		Paging:           interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Offset: 2, Limit: 2},
		IgnoreLocalIndex: new(true),
		OutputFields:     []string{"id"},
		Sort:             sort,
		FilterCondition:  filter,
	}
	gomock.InOrder(
		rs.EXPECT().CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil),
		extension.EXPECT().Query(gomock.Any(), resource, initial).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}, TotalCount: new(int64(3))}, nil),
		rs.EXPECT().CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil),
		extension.EXPECT().Query(gomock.Any(), resource, continuation).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 3}}}, nil),
	)
	first, err := service.QueryWithPaging(ctx, resource, params)
	require.NoError(t, err)
	require.NotNil(t, first.Paging.NextCursor)
	assert.False(t, first.IsSorted)
	assert.Equal(t, interfaces.ResourceQueryFromSource, first.QuerySource)
	assert.Zero(t, params.Paging.Limit)
	assert.Equal(t, interfaces.PagingModeCursor, params.Paging.Mode)
	assert.Equal(t, "2026-08-13T09:30:00Z", filter["value"])

	resource.LocalIndexName = "published-between-pages"
	resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
	second, err := service.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
		Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
	})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"id": 3}}, second.Entries)
	assert.Equal(t, new(int64(3)), second.TotalCount)
	assert.False(t, second.IsSorted)
	assert.Equal(t, interfaces.ResourceQueryFromSource, second.QuerySource)
	assert.Nil(t, second.Paging.NextCursor)
}

func TestAPIResourceCursorRequest(t *testing.T) {
	paged := func(mode string, defaultLimit, maxLimit int64) *interfaces.Resource {
		return &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "api"}, Category: interfaces.ResourceCategoryAPI,
			APIDefinition: &interfaces.APIDefinition{PagingRule: &interfaces.APIPagingRule{
				Mode: mode, DefaultLimit: defaultLimit, MaxLimit: maxLimit,
			}},
		}
	}
	cursor := func(limit int) *interfaces.ResourceDataQueryParams {
		return &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: limit, KeepAliveSec: 60},
		}
	}
	for _, tc := range []struct {
		name     string
		resource *interfaces.Resource
		limit    int
		offset   int
		want     int
	}{
		{name: "游标页长超过单页上限时按上限翻页", resource: paged("page", 30, 100), limit: 5000, want: 100},
		{name: "offset 模式同样按上限翻页", resource: paged("offset", 30, 100), limit: 101, want: 100},
		{name: "非零偏移保留原值供源端校验对齐", resource: paged("page", 30, 100), limit: 150, offset: 150, want: 100},
		{name: "回源页长使用 API 资源上限", resource: paged("page", 30, 15000), limit: 20000, want: 15000},
		{name: "页长等于上限时保持不变", resource: paged("page", 30, 100), limit: 100, want: 100},
		{name: "页长低于上限时保持不变", resource: paged("page", 30, 100), limit: 5, want: 5},
		{name: "未指定页长时使用默认页长", resource: paged("page", 30, 100), limit: 0, want: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := cursor(tc.limit)
			params.Paging.Offset = tc.offset
			request, err := apiResourceCursorRequest(t.Context(), tc.resource, params)
			require.NoError(t, err)
			assert.Equal(t, tc.want, request.Paging.Limit)
			assert.Equal(t, tc.offset, request.Paging.Offset)
			assert.Equal(t, interfaces.PagingModeCursor, request.Paging.Mode)
			assert.Equal(t, tc.limit, params.Paging.Limit, "调用方的参数不应被改写")
		})
	}

	t.Run("单页读取超过上限时不截断", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 101},
		}
		request, err := apiResourceCursorRequest(t.Context(), paged("page", 30, 100), params)
		require.NoError(t, err)
		assert.Same(t, params, request)
	})

	t.Run("游标从非零偏移按上限逐页读取", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		service := &resourceDataService{rs: rs}
		previous := resourcelogic.GetAPIResourceService()
		extension := mock_interfaces.NewMockAPIResourceService(ctrl)
		resourcelogic.SetAPIResourceService(extension)
		t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
		resource := paged("page", 1, 2)
		resource.CatalogID = "catalog"
		resource.APIEffectType = interfaces.APIEffectRead
		resource.Enabled = true
		resource.Status = interfaces.ResourceStatusActive
		resource.SchemaDefinition = []*interfaces.Property{{Name: "id"}}
		ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "caller"})
		page := func(offset int) *interfaces.ResourceDataQueryParams {
			return &interfaces.ResourceDataQueryParams{
				Paging:       interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Offset: offset, Limit: 2},
				OutputFields: []string{"id"},
			}
		}
		const startOffset = 2
		gomock.InOrder(
			rs.EXPECT().CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil),
			extension.EXPECT().Query(gomock.Any(), resource, page(startOffset)).
				Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 3}, {"id": 4}}}, nil),
			rs.EXPECT().CheckResourcePermission(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil),
			extension.EXPECT().Query(gomock.Any(), resource, page(startOffset+2)).
				Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 5}}}, nil),
		)
		first, err := service.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
			Paging:       interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: startOffset, Limit: 5000, KeepAliveSec: 60},
			OutputFields: []string{"id"},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": 3}, {"id": 4}}, first.Entries)
		require.NotNil(t, first.Paging.NextCursor)

		second, err := service.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
		})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{"id": 5}}, second.Entries)
		assert.Nil(t, second.Paging.NextCursor)
	})
}

func TestIndexedAPICursorReadsSourceWithoutStableSort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		sorted bool
	}{
		{name: "omitted sort without API paging"},
		{name: "omitted sort with API paging", limit: 1},
		{name: "sort without primary key or API paging", sorted: true},
		{name: "sort without primary key with API paging", limit: 1, sorted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			api := mock_interfaces.NewMockAPIResourceService(ctrl)
			previous := resourcelogic.GetAPIResourceService()
			resourcelogic.SetAPIResourceService(api)
			t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
			res := &interfaces.Resource{
				ID: "api", Category: interfaces.ResourceCategoryAPI, Enabled: true,
				LocalIndexName: "published", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
				APIDefinition:    &interfaces.APIDefinition{},
			}
			var sort []*interfaces.SortField
			if tc.sorted {
				sort = []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}}
			} else {
				res.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}}
			}
			pages := 1
			if tc.limit > 0 {
				res.APIDefinition.PagingRule = &interfaces.APIPagingRule{Mode: "offset", DefaultLimit: 1, MaxLimit: 1}
				pages = 2
			}
			service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, res.ID, pages)}
			ctx := resourceDataCursorTestContext(t.Context())
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor}, Sort: sort}
			var requests []any
			for offset := range pages {
				request := &interfaces.ResourceDataQueryParams{
					IgnoreLocalIndex: new(true),
					Paging:           interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: tc.limit, Offset: offset},
					Sort:             sort,
				}
				requests = append(requests, api.EXPECT().Query(gomock.Any(), res, request).Return(&interfaces.ResourceDataQueryResult{
					Entries: []map[string]any{{"id": offset + 1}}, TotalCount: new(int64(pages)),
				}, nil))
			}
			gomock.InOrder(requests...)
			for offset := range pages {
				page, err := service.QueryWithPaging(ctx, res, params)
				require.NoError(t, err)
				assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)
				assert.False(t, page.IsSorted)
				assert.Equal(t, []map[string]any{{"id": offset + 1}}, page.Entries)
				if offset == pages-1 {
					assert.Nil(t, page.Paging.NextCursor)
				} else {
					require.NotNil(t, page.Paging.NextCursor)
					params = &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: *page.Paging.NextCursor}}
				}
			}
		})
	}
}

func TestResourceDataServiceQueryWithPagingSharedConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name   string
		apiErr error
	}{
		{name: "successful API query"},
		{name: "failed API query", apiErr: httperrors.NewHTTPError(context.Background(), http.StatusBadGateway, verrors.VegaBackend_Query_ExecuteFailed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			indexes := newResourceDataLocalIndexManagerMock(ctrl)
			extension := mock_interfaces.NewMockAPIResourceService(ctrl)
			previous := resourcelogic.GetAPIResourceService()
			resourcelogic.SetAPIResourceService(extension)
			t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })

			limiter := query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
				Enabled: true,
				Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: 1},
			})
			schema := []*interfaces.Property{{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer}}
			api := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, CatalogID: "api-catalog", Category: interfaces.ResourceCategoryAPI, Enabled: true, SchemaDefinition: schema}
			dataset := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: "dataset-catalog", Category: interfaces.ResourceCategoryDataset, Enabled: true, SchemaDefinition: schema, LocalIndexName: "dataset-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable}
			resources := newQueryResourceServiceMock(ctrl, api.ID, 2)
			resources.EXPECT().CheckResourcePermission(gomock.Any(), dataset.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil).Times(2)
			service := &resourceDataService{
				rs: resources, cs: catalogs, lim: indexes, cl: limiter,
			}
			ctx := interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"})
			rows := []map[string]any{{"id": 1}}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), dataset.CatalogID, false).Return(&interfaces.Catalog{Enabled: true, ConnectorCfg: interfaces.ConnectorConfig{"concurrent": int64(1)}}, nil).Times(2)

			// 数据集占用额度时，API 调用必须在委托扩展前返回。
			indexes.EXPECT().ListDocuments(gomock.Any(), dataset.LocalIndexName, dataset, gomock.Any()).DoAndReturn(
				func(context.Context, string, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					page, err := service.QueryWithPaging(ctx, api, &interfaces.ResourceDataQueryParams{})
					assert.Nil(t, page)
					var failure *httperrors.HTTPError
					require.ErrorAs(t, err, &failure)
					assert.Equal(t, http.StatusTooManyRequests, failure.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Query_ConcurrencyLimitExceeded, failure.ErrorCode)
					return &interfaces.ResourceDataQueryResult{Entries: rows}, nil
				},
			)
			page, err := service.QueryWithPaging(ctx, dataset, &interfaces.ResourceDataQueryParams{})
			require.NoError(t, err)
			assert.Equal(t, rows, page.Entries)

			extension.EXPECT().Query(gomock.Any(), api, gomock.Any()).DoAndReturn(
				func(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					page, err := service.QueryWithPaging(ctx, dataset, &interfaces.ResourceDataQueryParams{})
					assert.Nil(t, page)
					var failure *httperrors.HTTPError
					require.ErrorAs(t, err, &failure)
					assert.Equal(t, http.StatusTooManyRequests, failure.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Query_ConcurrencyLimitExceeded, failure.ErrorCode)
					if tc.apiErr != nil {
						return nil, tc.apiErr
					}
					return &interfaces.ResourceDataQueryResult{Entries: rows}, nil
				},
			)
			page, err = service.QueryWithPaging(ctx, api, &interfaces.ResourceDataQueryParams{})
			if tc.apiErr != nil {
				require.ErrorIs(t, err, tc.apiErr)
				assert.Nil(t, page)
			} else {
				require.NoError(t, err)
				assert.Equal(t, rows, page.Entries)
			}
			release, err := limiter.Acquire(query_control.AcquireParams{})
			require.NoError(t, err)
			release()
		})
	}
}

func TestResourceDataServiceQueryWithPagingRejectsUnavailableTableMetadata(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := mock_interfaces.NewMockResourceService(ctrl)
	rs.EXPECT().CheckResourcePermission(gomock.Any(), "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil).Times(2)
	rds := &resourceDataService{rs: rs}
	resource := &interfaces.Resource{
		EntityMetadata:     interfaces.EntityMetadata{ID: "resource-1"},
		Enabled:            true,
		Category:           interfaces.ResourceCategoryFileset,
		LastDiscoverStatus: interfaces.DiscoverStatusError,
	}

	for _, params := range []*interfaces.ResourceDataQueryParams{
		{},
		{Paging: interfaces.PagingRequest{Cursor: "existing-cursor"}},
	} {
		_, err := rds.QueryWithPaging(context.Background(), resource, params)

		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_MetadataUnavailable, httpErr.ErrorCode)
	}
}

func TestResourceDataServiceQueryByID(t *testing.T) {
	caller := interfaces.AccountInfo{ID: "caller", Type: interfaces.ACCESSOR_TYPE_USER}
	proxy := interfaces.AccountInfo{ID: "app-proxy", Type: interfaces.ProxyAccountTypeApp}
	ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
	ctx = interfaces.WithProxyAccount(ctx, proxy)
	const resourceID = "view-1"

	t.Run("queries using the authorized resource snapshot", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		views := mock_interfaces.NewMockLogicalViewService(ctrl)
		registerMockLogicalViewService(t, views)
		service := &resourceDataService{rs: rs}
		view := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: resourceID, Name: "example"}, Category: interfaces.ResourceCategoryLogicalView, Enabled: true,
			Status:           interfaces.ResourceStatusDeprecated,
			SchemaDefinition: []*interfaces.Property{{Name: "id"}, {Name: "observed", Type: interfaces.DataType_Datetime}},
		}
		params := &interfaces.ResourceDataQueryParams{}
		gomock.InOrder(
			rs.EXPECT().GetAuthorizedResource(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(view, nil),
			views.EXPECT().QueryWithPaging(gomock.Any(), view, params, nil).
				Return(&interfaces.ResourceDataQueryResult{
					Entries: []map[string]any{{"id": "row-1", "observed": "2026-01-02T03:04:05.1-05:00"}}, Warnings: []string{"query warning"},
				}, nil),
		)

		result, category, err := service.QueryByID(ctx, resourceID, params)
		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceCategoryLogicalView, category)
		assert.Equal(t, []map[string]any{{"id": "row-1", "observed": "2026-01-02T03:04:05.1-05:00"}}, result.Entries)
		assert.Equal(t, []string{"resource view-1 (example) is deprecated", "query warning"}, result.Warnings)
	})

	for _, paging := range []interfaces.PagingRequest{
		{Mode: interfaces.PagingModeSingle},
		{Mode: interfaces.PagingModeCursor},
		{Cursor: "next-page"},
	} {
		t.Run("retains one copy of an upstream deprecation warning/"+string(paging.Mode)+paging.Cursor, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := mock_interfaces.NewMockResourceService(ctrl)
			views := mock_interfaces.NewMockLogicalViewService(ctrl)
			registerMockLogicalViewService(t, views)
			service := &resourceDataService{rs: rs}
			view := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: resourceID, Name: "example"}, Category: interfaces.ResourceCategoryLogicalView, Enabled: true,
				Status: interfaces.ResourceStatusDeprecated, SchemaDefinition: []*interfaces.Property{{Name: "id"}},
			}
			params := &interfaces.ResourceDataQueryParams{Paging: paging}
			warnings := []string{"resource view-1 (example) is deprecated", "query warning"}
			rs.EXPECT().GetAuthorizedResource(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(view, nil)
			views.EXPECT().QueryWithPaging(gomock.Any(), view, params, nil).
				Return(&interfaces.ResourceDataQueryResult{Warnings: warnings}, nil)

			result, _, err := service.QueryByID(ctx, resourceID, params)
			require.NoError(t, err)
			assert.Equal(t, warnings, result.Warnings)
		})
	}

	t.Run("stops before input validation when authorization is denied", func(t *testing.T) {
		rs := mock_interfaces.NewMockResourceService(gomock.NewController(t))
		service := &resourceDataService{rs: rs}
		denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		rs.EXPECT().GetAuthorizedResource(ctx, resourceID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denied)

		result, category, err := service.QueryByID(ctx, resourceID, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Offset: -1},
		})
		require.ErrorIs(t, err, denied)
		assert.Nil(t, result)
		assert.Empty(t, category)
	})

	t.Run("preserves an unavailable table connector during query preparation", func(t *testing.T) {
		for _, phase := range []string{"catalog lookup", "connector creation"} {
			t.Run(phase, func(t *testing.T) {
				recorder := tracetest.NewSpanRecorder()
				previousProvider := otel.GetTracerProvider()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				otel.SetTracerProvider(provider)
				t.Cleanup(func() {
					otel.SetTracerProvider(previousProvider)
					require.NoError(t, provider.Shutdown(context.Background()))
				})

				ctrl := gomock.NewController(t)
				resource := &interfaces.Resource{
					EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1",
					Category: interfaces.ResourceCategoryTable, Enabled: true,
					SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
				}
				resources := mock_interfaces.NewMockResourceService(ctrl)
				resources.EXPECT().GetAuthorizedResource(ctx, resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resource, nil)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
				service := &resourceDataService{rs: resources, cs: catalogs, cf: connectors}
				const internalDetail = "private connector diagnostic"
				var lookupSpan trace.SpanContext
				catalog := &interfaces.Catalog{ID: resource.CatalogID, Enabled: true, ConnectorType: "mysql"}
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).
					DoAndReturn(func(lookupCtx context.Context, _ string, _ bool) (*interfaces.Catalog, error) {
						lookupSpan = trace.SpanContextFromContext(lookupCtx)
						if phase == "catalog lookup" {
							return nil, httperrors.NewHTTPError(lookupCtx, http.StatusServiceUnavailable, verrors.VegaBackend_Resource_InternalError).
								WithErrorDetails(internalDetail)
						}
						return catalog, nil
					})
				if phase == "connector creation" {
					catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					connectors.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).
						Return(nil, fmt.Errorf("%s: %w", internalDetail, factory.ErrConnectorUnavailable))
				}

				result, category, err := service.QueryByID(ctx, resource.ID, &interfaces.ResourceDataQueryParams{})
				assert.Nil(t, result)
				assert.Equal(t, interfaces.ResourceCategoryTable, category)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusServiceUnavailable, httpErr.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Resource_InternalError, httpErr.ErrorCode)
				assert.NotContains(t, httpErr.Error(), internalDetail)
				spans := recorder.Ended()
				require.Len(t, spans, 1)
				assert.Equal(t, "List resource documents", spans[0].Name())
				assert.Equal(t, spans[0].SpanContext().SpanID(), lookupSpan.SpanID())
			})
		}
	})

	t.Run("permission denial releases the bound dataset continuation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := mock_interfaces.NewMockResourceService(ctrl)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		manager := newResourceDataLocalIndexManagerMock(ctrl)
		stream := mock_interfaces.NewMockQueryPageSession(ctrl)
		service := &resourceDataService{rs: rs, cs: catalogs, lim: manager}
		view := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: resourceID}, CatalogID: "catalog",
			Category: interfaces.ResourceCategoryLogicalView,
		}
		dataset := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: view.CatalogID,
			Category: interfaces.ResourceCategoryDataset, LocalIndexName: "documents",
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
		}
		denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		gomock.InOrder(
			catalogs.EXPECT().InternalGetByID(gomock.Any(), view.CatalogID, false).
				Return(&interfaces.Catalog{ID: view.CatalogID, Enabled: true}, nil),
			manager.EXPECT().OpenDocumentRead(gomock.Any(), dataset.LocalIndexName, dataset, gomock.Any(), gomock.Any()).Return(stream, nil),
			stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": 1}}, HasMore: true}, nil),
			rs.EXPECT().GetAuthorizedResource(ctx, view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil, denied),
			stream.EXPECT().Close().Return(nil),
		)
		params := &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
			Sort:   []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
		}
		runner := &resourceDataPageRunner{service: service, res: dataset}
		first, err := query_control.ExecuteInitialResourceDataCursor(ctx, view, dataset, interfaces.ResourceCategoryIndex, params, runner)
		require.NoError(t, err)
		require.NotNil(t, first.Paging.NextCursor)
		cursor := *first.Paging.NextCursor
		t.Cleanup(func() {
			if query_control.IsStructuredResourceCursor(ctx, view.ID, cursor) {
				assert.NoError(t, query_control.CloseCursorSession(ctx, cursor))
			}
		})
		result, category, err := service.QueryByID(ctx, view.ID, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Cursor: cursor},
		})
		require.ErrorIs(t, err, denied)
		assert.Nil(t, result)
		assert.Empty(t, category)
		assert.False(t, query_control.IsStructuredResourceCursor(ctx, view.ID, cursor))
	})

	t.Run("rejects unknown sort fields on SQL table source reads", func(t *testing.T) {
		for _, tc := range []struct {
			name              string
			mode              interfaces.PagingMode
			forceSource       bool
			fields            []string
			withImplicitCount bool
		}{
			{name: "explicit source", mode: interfaces.PagingModeSingle, forceSource: true, fields: []string{"missing"}},
			{name: "index unavailable", mode: interfaces.PagingModeSingle, fields: []string{"missing"}},
			{name: "unknown after valid", mode: interfaces.PagingModeSingle, fields: []string{"id", "missing"}},
			{name: "unknown before valid", mode: interfaces.PagingModeSingle, fields: []string{"missing", "id"}},
			{name: "cursor first page", mode: interfaces.PagingModeCursor, forceSource: true, fields: []string{"missing"}},
			{name: "aggregate output and unknown", mode: interfaces.PagingModeSingle, fields: []string{"__value", "missing"}, withImplicitCount: true},
			{name: "system score and unknown", mode: interfaces.PagingModeSingle, fields: []string{interfaces.FieldScore, "missing"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				ctx := resourceDataCursorTestContext(t.Context())
				resource := &interfaces.Resource{
					ID: resourceID, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, Enabled: true,
					SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
				}
				params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: tc.mode, Limit: 1}}
				if tc.forceSource {
					resource.LocalIndexName = "local-index"
					resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					params.IgnoreLocalIndex = new(true)
				}
				if tc.withImplicitCount {
					params.GroupBy = []*interfaces.GroupByItem{{Property: "id"}}
					params.Having = &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0}
				}
				for _, field := range tc.fields {
					params.Sort = append(params.Sort, &interfaces.SortField{Field: field, Direction: interfaces.ASC_DIRECTION})
				}
				rs := mock_interfaces.NewMockResourceService(ctrl)
				rs.EXPECT().GetAuthorizedResource(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resource, nil)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				factory := mock_interfaces.NewMockConnectorFactory(ctrl)
				source := mock_interfaces.NewMockTableConnector(ctrl)
				service := &resourceDataService{rs: rs, cs: catalogs, cf: factory}
				catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "mysql"}
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil).AnyTimes()
				catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil).AnyTimes()
				var sourceCalls int
				factory.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).
					DoAndReturn(func(context.Context, string, map[string]any) (interfaces.Connector, error) {
						sourceCalls++
						return source, nil
					}).AnyTimes()
				source.EXPECT().Connect(gomock.Any()).Return(nil).AnyTimes()
				source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
					Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}}, nil).AnyTimes()
				source.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()

				result, category, err := service.QueryByID(ctx, resource.ID, params)
				assert.Nil(t, result)
				assert.Equal(t, interfaces.ResourceCategoryTable, category)
				assert.Zero(t, sourceCalls)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
				assert.Contains(t, httpErr.ErrorDetails, `"missing"`)
			})
		}
	})

	t.Run("maps disabled OpenSearch doc values to a public parameter error", func(t *testing.T) {
		for _, operation := range []string{"sort", "group_by"} {
			t.Run(operation, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				resource := &interfaces.Resource{
					ID: resourceID, CatalogID: "catalog", Enabled: true,
					Category: interfaces.ResourceCategoryIndex, SourceIdentifier: "private-index",
					SchemaDefinition: []*interfaces.Property{{Name: "search_code", OriginalName: "private_code", Type: interfaces.DataType_String}},
				}
				params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 10}}
				if operation == "sort" {
					params.Sort = []*interfaces.SortField{{Field: "search_code", Direction: "asc"}}
				} else {
					params.GroupBy = []*interfaces.GroupByItem{{Property: "search_code"}}
				}
				resources := mock_interfaces.NewMockResourceService(ctrl)
				resources.EXPECT().GetAuthorizedResource(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resource, nil)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch"}, 1)
				factory := mock_interfaces.NewMockConnectorFactory(ctrl)
				connector := mock_interfaces.NewMockIndexConnector(ctrl)
				factory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
				connector.EXPECT().Connect(gomock.Any()).Return(nil)
				connector.EXPECT().ExecuteQuery(gomock.Any(), resource.SourceIdentifier, resource, gomock.Any()).
					Return(nil, fmt.Errorf("private transport detail: %w", interfaces.NewConditionBuildError(`field "search_code" has doc values disabled`)))
				connector.EXPECT().Close(gomock.Any()).Return(nil)
				service := &resourceDataService{rs: resources, cs: catalogs, cf: factory}

				result, _, err := service.QueryByID(ctx, resource.ID, params)
				assert.Nil(t, result)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
				assert.Equal(t, `field "search_code" has doc values disabled`, httpErr.ErrorDetails)
			})
		}
	})

	t.Run("rejects unknown fields before fileset and native index execution", func(t *testing.T) {
		for _, category := range []string{interfaces.ResourceCategoryFileset, interfaces.ResourceCategoryIndex} {
			t.Run(category, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				resource := &interfaces.Resource{
					ID: resourceID, CatalogID: "catalog", Category: category, Enabled: true,
					SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
				}
				params := &interfaces.ResourceDataQueryParams{
					Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
					Sort:   []*interfaces.SortField{{Field: "missing", Direction: interfaces.ASC_DIRECTION}},
				}
				if category == interfaces.ResourceCategoryIndex {
					params.Aggregation = &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"}
					params.Sort = append(params.Sort, &interfaces.SortField{Field: "total", Direction: interfaces.ASC_DIRECTION})
				}
				rs := mock_interfaces.NewMockResourceService(ctrl)
				rs.EXPECT().GetAuthorizedResource(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(resource, nil)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Times(0)
				service := &resourceDataService{rs: rs, cs: catalogs}

				result, resourceCategory, err := service.QueryByID(t.Context(), resource.ID, params)
				assert.Nil(t, result)
				assert.Equal(t, category, resourceCategory)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
				assert.Contains(t, httpErr.ErrorDetails, `"missing"`)
			})
		}
	})
}

func TestResourceDataServiceQueryWithPagingRequiresQueryDataPermission(t *testing.T) {
	caller := interfaces.AccountInfo{ID: "caller", Type: interfaces.ACCESSOR_TYPE_USER}
	for _, account := range []interfaces.AccountInfo{
		caller,
		{ID: "app-proxy", Type: interfaces.ProxyAccountTypeApp},
		{ID: "user-proxy", Type: interfaces.ACCESSOR_TYPE_USER},
	} {
		t.Run(account.ID, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, caller)
			if account != caller {
				ctx = interfaces.WithProxyAccount(ctx, account)
			}
			rs := mock_interfaces.NewMockResourceService(gomock.NewController(t))
			rds := &resourceDataService{rs: rs}
			denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
			rs.EXPECT().CheckResourcePermission(ctx, "resource-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(denied)

			result, err := rds.QueryWithPaging(ctx, &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}}, &interfaces.ResourceDataQueryParams{})
			require.ErrorIs(t, err, denied)
			assert.Nil(t, result)
		})
	}
}

func TestResourceDataDependencyFailureInvalidatesRotatedCursor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		queryByID  bool
		authorized bool
	}{
		{name: "QueryByID permission denial", queryByID: true},
		{name: "QueryWithPaging permission denial"},
		{name: "QueryByID view source failure after authorization", queryByID: true, authorized: true},
		{name: "QueryWithPaging view source failure after authorization", authorized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "view-reader", Type: "user"})
			ctrl := gomock.NewController(t)
			resources := mock_interfaces.NewMockResourceService(ctrl)
			stream := mock_interfaces.NewMockQueryPageSession(ctrl)
			view := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "view"}, CatalogID: "catalog",
				Category: interfaces.ResourceCategoryLogicalView, Enabled: true, Status: interfaces.ResourceStatusActive,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
			}
			source := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: view.CatalogID,
				Category: interfaces.ResourceCategoryDataset, LocalIndexName: "documents",
				LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			}
			catalog := &interfaces.Catalog{ID: view.CatalogID}
			page := &interfaces.QueryPage{Entries: []map[string]any{{"id": 1}}, HasMore: true}
			stream.EXPECT().ReadPage(ctx, 1).Return(page, nil).Times(2)
			closed := 0
			stream.EXPECT().Close().Do(func() { closed++ }).Return(nil)
			runner := testutil.ResourceDataPageRunnerFunc(func(ctx context.Context, _ *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				if session.ReadSession == nil {
					query_control.BindResourceDataIndexRead(session, stream, nil, catalog, source.LocalIndexName, source.LocalIndexStatus)
				}
				return query_control.ReadResourceCursorPage(ctx, session)
			})
			first, err := query_control.ExecuteInitialResourceDataCursor(ctx, view, source, interfaces.ResourceCategoryIndex,
				&interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}, runner)
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			cursor := *first.Paging.NextCursor
			currentCursor := cursor
			t.Cleanup(func() { _ = query_control.CloseCursorSession(ctx, currentCursor) })

			failure := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
			if tc.authorized {
				failure = httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Resource_NotQueryable)
				views := mock_interfaces.NewMockLogicalViewService(ctrl)
				registerMockLogicalViewService(t, views)
				views.EXPECT().QueryWithPaging(gomock.Any(), view, gomock.Any(), gomock.Not(gomock.Nil())).DoAndReturn(
					func(ctx context.Context, view *interfaces.Resource, params *interfaces.ResourceDataQueryParams, session *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
						require.Equal(t, cursor, params.Paging.Cursor)
						require.Same(t, query_control.LookupStructuredResourceCursor(ctx, view.ID, currentCursor), session)
						query_control.InvalidateBoundResourceDataSession(ctx, view.ID, session, failure)
						return nil, failure
					})
			}
			finishAuthorizedPage := func() {
				// A page that already passed authorization completes during the next permission check.
				page, err := query_control.ExecuteResourceDataCursorContinuation(ctx, view, source, cursor, runner)
				require.NoError(t, err)
				require.NotNil(t, page.Paging.NextCursor)
				currentCursor = *page.Paging.NextCursor
				require.NotEqual(t, cursor, currentCursor)
			}
			service := &resourceDataService{rs: resources}
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: cursor}}
			var result *interfaces.ResourceDataQueryResult
			if tc.queryByID {
				resources.EXPECT().GetAuthorizedResource(ctx, view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).
					DoAndReturn(func(context.Context, string, ...string) (*interfaces.Resource, error) {
						finishAuthorizedPage()
						if tc.authorized {
							return view, nil
						}
						return nil, failure
					})
				result, _, err = service.QueryByID(ctx, view.ID, params)
			} else {
				resources.EXPECT().CheckResourcePermission(ctx, view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).
					DoAndReturn(func(context.Context, string, string) error {
						finishAuthorizedPage()
						if tc.authorized {
							return nil
						}
						return failure
					})
				result, err = service.QueryWithPaging(ctx, view, params)
			}
			require.ErrorIs(t, err, failure)
			require.Nil(t, result)
			require.False(t, query_control.IsStructuredResourceCursor(ctx, view.ID, currentCursor))
			require.Equal(t, 1, closed)
		})
	}
}

func TestQuerySourcePageReportsExecutedSort(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	createdTime, err := common.InterpretWallClock(time.Date(2026, 10, 19, 5, 6, 7, 123456789, time.UTC))
	require.NoError(t, err)
	created := common.MillisTime{Time: createdTime}
	for _, tc := range []struct {
		name      string
		sort      []*interfaces.SortField
		effective []*interfaces.SortField
	}{
		{name: "score sort omitted by source", sort: []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}}},
		{
			name: "business sort executes",
			sort: []*interfaces.SortField{
				{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION},
				{Field: "id", Direction: interfaces.ASC_DIRECTION},
			},
			effective: []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			factory := mock_interfaces.NewMockConnectorFactory(ctrl)
			source := mock_interfaces.NewMockTableConnector(ctrl)
			resource := &interfaces.Resource{
				ID: "orders", Category: interfaces.ResourceCategoryTable, Enabled: true, CatalogID: "catalog",
				SchemaDefinition: []*interfaces.Property{
					{Name: "id", Type: interfaces.DataType_Integer},
					{Name: "created", Type: interfaces.DataType_Timestamp},
				},
			}
			service := &resourceDataService{cs: catalogs, cf: factory}
			params := &interfaces.ResourceDataQueryParams{Sort: tc.sort}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "mysql"}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			factory.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(source, nil)
			source.EXPECT().Connect(gomock.Any()).Return(nil)
			source.EXPECT().Close(gomock.Any()).Return(nil)
			source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).DoAndReturn(
				func(_ context.Context, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					assert.ElementsMatch(t, tc.effective, actual.Sort)
					return &interfaces.ResourceDataQueryResult{
						Columns: []interfaces.ColumnInfo{{Name: "created", Type: interfaces.DataType_Timestamp, WallClock: true}},
						Entries: []map[string]any{{"id": 1, "created": created}},
					}, nil
				})
			result, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
			require.NoError(t, err)
			assert.Equal(t, len(tc.effective) > 0, result.IsSorted)
			assert.Equal(t, []map[string]any{{"id": 1, "created": created}}, result.Entries)
		})
	}
}

func TestResourceDataIndexQueriesPreserveExecutedSort(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryTable} {
		t.Run(category, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			resource := &interfaces.Resource{
				ID: "orders", Category: category, Enabled: true, CatalogID: "catalog", SourceIdentifier: "orders",
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
			}
			service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, resource.ID, 1), cs: catalogs}
			params := &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"},
				Sort:        []*interfaces.SortField{{Field: "total", Direction: interfaces.ASC_DIRECTION}},
			}
			indexed := &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"total": int64(2)}}}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch"}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil)
			if category == interfaces.ResourceCategoryIndex {
				catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			}
			if category == interfaces.ResourceCategoryTable {
				resource.LocalIndexName = "orders-index"
				resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
				manager := newResourceDataLocalIndexManagerMock(ctrl)
				manager.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, params).Return(indexed, nil)
				service.lim = manager
			} else {
				factory := mock_interfaces.NewMockConnectorFactory(ctrl)
				connector := mock_interfaces.NewMockIndexConnector(ctrl)
				factory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).Return(connector, nil)
				connector.EXPECT().Connect(gomock.Any()).Return(nil)
				connector.EXPECT().Close(gomock.Any()).Return(nil)
				connector.EXPECT().ExecuteQuery(gomock.Any(), resource.SourceIdentifier, resource, params).Return(indexed, nil)
				service.cf = factory
			}
			result, err := service.QueryWithPaging(t.Context(), resource, params)
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"total": int64(2)}}, result.Entries)
			assert.False(t, result.IsSorted)
		})
	}
}

func TestResourceDataServiceQueryWithPagingLogicalViewMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		executed bool
		sort     []*interfaces.SortField
	}{
		{name: "omitted sort"},
		{name: "ignored score", sort: []*interfaces.SortField{{Field: "_score", Direction: interfaces.DESC_DIRECTION}}},
		{name: "empty sort", sort: []*interfaces.SortField{}},
		{name: "configured sort", executed: true, sort: []*interfaces.SortField{{Field: "name", Direction: interfaces.ASC_DIRECTION}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := mock_interfaces.NewMockResourceService(ctrl)
			lvs := mock_interfaces.NewMockLogicalViewService(ctrl)
			registerMockLogicalViewService(t, lvs)
			rds := &resourceDataService{rs: rs}
			view := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view-1"}, Category: interfaces.ResourceCategoryLogicalView,
				Enabled: true, SchemaDefinition: []*interfaces.Property{{Name: "name"}}}
			params := &interfaces.ResourceDataQueryParams{Sort: tc.sort}
			rs.EXPECT().CheckResourcePermission(gomock.Any(), view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
			lvs.EXPECT().QueryWithPaging(gomock.Any(), view, params, nil).Return(&interfaces.ResourceDataQueryResult{
				Entries: []map[string]any{{"name": "alice"}}, IsSorted: tc.executed, QuerySource: interfaces.ResourceQueryFromLocalIndex,
			}, nil)

			result, err := rds.QueryWithPaging(t.Context(), view, params)
			require.NoError(t, err)
			assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, result.QuerySource)
			assert.Equal(t, tc.executed, result.IsSorted)
		})
	}
}

func TestResourceDataServiceQueryWithPagingPreservesExtensionJSONValues(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		params interfaces.ResourceDataQueryParams
		source string
	}{
		{name: "detail", source: interfaces.ResourceQueryFromSource},
		{name: "grouped", params: interfaces.ResourceDataQueryParams{
			GroupBy:     []*interfaces.GroupByItem{{Property: "doc"}},
			Aggregation: &interfaces.Aggregation{Property: "label", Aggr: "count", Alias: "total"},
			NeedTotal:   true,
		}, source: interfaces.ResourceQueryFromSource},
		{name: "continuation", params: interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Cursor: "view-cursor"},
		}, source: interfaces.ResourceQueryFromSource},
		{name: "local index text", source: interfaces.ResourceQueryFromLocalIndex},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := mock_interfaces.NewMockResourceService(ctrl)
			views := mock_interfaces.NewMockLogicalViewService(ctrl)
			registerMockLogicalViewService(t, views)
			view := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "json-view"}, Category: interfaces.ResourceCategoryLogicalView, Enabled: true,
				LogicalType: "query",
				SchemaDefinition: []*interfaces.Property{
					{Name: "doc", Type: interfaces.DataType_Json},
					{Name: "label", Type: interfaces.DataType_String},
				},
			}
			columns := []interfaces.ColumnInfo{
				{Name: "doc", Type: interfaces.DataType_Json},
				{Name: "label", Type: interfaces.DataType_String},
				{Name: "total", Type: interfaces.DataType_Integer},
			}
			rs.EXPECT().CheckResourcePermission(gomock.Any(), view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
			views.EXPECT().QueryWithPaging(gomock.Any(), view, &scenario.params, nil).Return(&interfaces.ResourceDataQueryResult{
				QuerySource: scenario.source, Columns: columns,
				Entries: []map[string]any{
					{"doc": "null", "label": "null", "total": int64(2)},
					{"doc": nil, "total": int64(3)},
					{"doc": `"null"`},
					{"doc": `{"nested":null}`},
					{},
				},
				TotalCount: new(int64(5)),
			}, nil)
			result, err := (&resourceDataService{rs: rs}).QueryWithPaging(t.Context(), view, &scenario.params)
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{
				{"doc": "null", "label": "null", "total": int64(2)},
				{"doc": nil, "total": int64(3)},
				{"doc": `"null"`},
				{"doc": `{"nested":null}`},
				{},
			}, result.Entries)
			if scenario.params.NeedTotal {
				assert.Equal(t, new(int64(5)), result.TotalCount)
			}
		})
	}
}

func TestNormalizeSQLJSONValues(t *testing.T) {
	result := &interfaces.ResourceDataQueryResult{
		Columns: []interfaces.ColumnInfo{
			{Name: "doc", Type: interfaces.DataType_Json},
			{Name: "label", Type: interfaces.DataType_String},
		},
		Entries: []map[string]any{
			{"doc": " null ", "label": "null"},
			{"doc": nil},
			{"doc": `"null"`},
			{"doc": `{"nested":null}`},
			{},
		},
	}
	NormalizeSQLJSONValues(result)
	assert.Equal(t, []map[string]any{
		{"doc": nil, "label": "null"},
		{"doc": nil},
		{"doc": `"null"`},
		{"doc": `{"nested":null}`},
		{},
	}, result.Entries)
}

func TestResourceDataServicePreservesRenamedDerivedTextNull(t *testing.T) {
	for _, tc := range []struct {
		name   string
		paging interfaces.PagingRequest
	}{
		{name: "first page"},
		{name: "continuation", paging: interfaces.PagingRequest{Cursor: "derived-cursor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			view := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "derived-view"}, Category: interfaces.ResourceCategoryLogicalView, LogicalType: "derived",
				Enabled: true, Status: interfaces.ResourceStatusActive,
				SchemaDefinition: []*interfaces.Property{
					{Name: "published_doc", OriginalName: "doc", Type: interfaces.DataType_Json},
					{Name: "doc", OriginalName: "message", Type: interfaces.DataType_String},
				},
			}
			resources := mock_interfaces.NewMockResourceService(ctrl)
			resources.EXPECT().GetAuthorizedResource(gomock.Any(), view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(view, nil)
			views := mock_interfaces.NewMockLogicalViewService(ctrl)
			registerMockLogicalViewService(t, views)
			// The derived result has already normalized source JSON and renamed the row keys.
			views.EXPECT().QueryWithPaging(gomock.Any(), view, gomock.Any(), nil).Return(&interfaces.ResourceDataQueryResult{
				QuerySource: interfaces.ResourceQueryFromSource,
				Columns: []interfaces.ColumnInfo{
					{Name: "doc", Type: interfaces.DataType_Json},
					{Name: "message", Type: interfaces.DataType_String},
				},
				Entries: []map[string]any{{"published_doc": nil, "doc": "null"}},
			}, nil)

			result, _, err := (&resourceDataService{rs: resources}).QueryByID(t.Context(), view.ID, &interfaces.ResourceDataQueryParams{Paging: tc.paging})
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"published_doc": nil, "doc": "null"}}, result.Entries)
		})
	}
}

func TestResourceDataServiceQueryWithPagingProjectsAggregateOutput(t *testing.T) {
	ctrl := gomock.NewController(t)
	resources := mock_interfaces.NewMockResourceService(ctrl)
	views := mock_interfaces.NewMockLogicalViewService(ctrl)
	registerMockLogicalViewService(t, views)
	rds := &resourceDataService{rs: resources}
	view := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "view"}, Category: interfaces.ResourceCategoryLogicalView, Enabled: true, SchemaDefinition: []*interfaces.Property{{Name: "id"}, {Name: "region"}}}
	params := &interfaces.ResourceDataQueryParams{NeedTotal: true, GroupBy: []*interfaces.GroupByItem{{Property: "region"}}, Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count", Alias: "total"}, OutputFields: []string{"total"}}
	rows := []map[string]any{{"region": "east", "total": int64(2)}}
	next := "cursor"
	paging := &interfaces.PagingResponse{NextCursor: &next}
	resources.EXPECT().CheckResourcePermission(gomock.Any(), view.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
	views.EXPECT().QueryWithPaging(gomock.Any(), view, params, nil).Return(&interfaces.ResourceDataQueryResult{Entries: rows, TotalCount: new(int64(42)), QuerySource: interfaces.ResourceQueryFromLocalIndex, Paging: paging}, nil)
	result, err := rds.QueryWithPaging(context.Background(), view, params)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"total": int64(2)}}, result.Entries)
	assert.Equal(t, new(int64(42)), result.TotalCount)
	assert.Same(t, paging, result.Paging)
	assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, result.QuerySource)
	assert.Equal(t, []map[string]any{{"region": "east", "total": int64(2)}}, rows)
}

func TestResourceDataServiceQuery(t *testing.T) {
	t.Run("空检索值在所有查询通道调用下游前返回参数错误", func(t *testing.T) {
		for _, route := range []struct {
			name     string
			category string
			indexed  bool
		}{
			{"dataset", interfaces.ResourceCategoryDataset, true},
			{"managed_table", interfaces.ResourceCategoryTable, true},
			{"source_table", interfaces.ResourceCategoryTable, false},
			{"native_index", interfaces.ResourceCategoryIndex, false},
		} {
			for _, operation := range []string{"like", "not_like", "regex", "prefix", "not_prefix", "match", "match_phrase", "multi_match"} {
				// 源表无全文查询通道，仍由既有能力校验拒绝，不属于本次空串校验。
				if route.name == "source_table" && filter_condition.IsFulltextOperation(operation) {
					continue
				}
				t.Run(route.name+"/"+operation, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
					indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Category: route.category,
						Enabled: true, Status: interfaces.ResourceStatusActive,
						SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String, Filterable: new(true)}}}
					if route.indexed {
						resource.LocalIndexName = "index"
						resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
						indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return(resource.SchemaDefinition, nil)
					}
					cfg := &interfaces.FilterCondCfg{Field: "title", Operation: operation, Value: "",
						RemainCfg: map[string]any{"fields": []any{"title"}}}
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					catalog := &interfaces.Catalog{Enabled: true}
					catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil)
					if !route.indexed {
						catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					}
					result, err := (&resourceDataService{rs: resources, cs: catalogs, cf: connectors, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Contains(t, httpErr.ErrorDetails, "non-empty")
					assert.Nil(t, result)
					assert.Nil(t, params.ActualFilterCond)
					assert.Equal(t, "", cfg.Value)
				})
			}
		}
	})
	t.Run("非法逻辑字段向量在模型和索引调用前拒绝", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			value any
		}{
			{"number", float64(42)},
			{"boolean", true},
			{"object", map[string]any{"x": 1}},
			{"string elements", []any{"0.1", "0.2"}},
		} {
			for _, nested := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/nested=%v", tc.name, nested), func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					models := mock_interfaces.NewMockModelFactoryService(ctrl)
					models.EXPECT().GetModelByID(gomock.Any(), gomock.Any()).Times(0)
					models.EXPECT().GetVector(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
					indexes := newResourceDataLocalIndexManagerMock(ctrl)
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, Status: interfaces.ResourceStatusActive, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
						SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
					cfg := &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationKnnVector, ValueFrom: interfaces.ValueFrom_Const, Value: tc.value}
					if nested {
						cfg = &interfaces.FilterCondCfg{Operation: filter_condition.OperationAnd, SubConds: []*interfaces.FilterCondCfg{cfg}}
					}
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
					catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(&interfaces.Catalog{Enabled: true}, nil)
					called := false
					indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).DoAndReturn(func(context.Context, string, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						called = true
						return nil, errors.New("invalid backend vector payload")
					}).AnyTimes()
					resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
					service := &resourceDataService{rs: resources, cs: catalogs, lim: indexes, mfs: models}
					result, err := service.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, params)
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
					assert.Nil(t, result)
					assert.False(t, called, "invalid vector queries must not reach the index backend")
				})
			}
		}
	})
	t.Run("模型非法数值向量保留服务端错误且不调用索引", func(t *testing.T) {
		for _, vector := range [][]float32{nil, {}, {0.1, float32(math.NaN())}, {0.1, float32(math.Inf(1))}} {
			t.Run(fmt.Sprint(vector), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				indexes := newResourceDataLocalIndexManagerMock(ctrl)
				models := mock_interfaces.NewMockModelFactoryService(ctrl)
				model := &interfaces.SmallModel{ModelID: "model"}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, Status: interfaces.ResourceStatusActive, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
					IndexConfig:      &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"},
					SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}}}}}
				cfg := &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationKnnVector, ValueFrom: interfaces.ValueFrom_Const, Value: "query text"}
				catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(&interfaces.Catalog{Enabled: true}, nil)
				models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
				models.EXPECT().GetVector(gomock.Any(), model, []string{"query text"}).Return([]*interfaces.VectorResp{{Vector: vector}}, nil)
				called := false
				indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, gomock.Any()).DoAndReturn(func(context.Context, string, *interfaces.Resource, *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					called = true
					return nil, errors.New("invalid backend vector payload")
				}).AnyTimes()
				resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
				service := &resourceDataService{rs: resources, cs: catalogs, lim: indexes, mfs: models}
				result, err := service.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg})
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
				assert.Nil(t, result)
				assert.False(t, called)
				assert.Equal(t, "title", cfg.Field)
				assert.Equal(t, "query text", cfg.Value)
			})
		}
	})
	t.Run("向量解析与续页复用执行树并分别保留固定和发布全文范围", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		models := mock_interfaces.NewMockModelFactoryService(ctrl)
		feature := interfaces.PropertyFeature{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}
		content := &interfaces.Property{Name: "content", Type: interfaces.DataType_Text, Filterable: new(false), Features: []interfaces.PropertyFeature{feature}}
		hidden := &interfaces.Property{Name: "hidden", Type: interfaces.DataType_Text, Filterable: new(false)}
		vector := &interfaces.Property{Name: "content_vector", Type: interfaces.DataType_Vector, Filterable: new(true), Features: []interfaces.PropertyFeature{feature}}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
			Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{content, hidden}, IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}}
		queryFields := map[string]*interfaces.Property{"content": content, "hidden": hidden, "content_vector": vector}
		requestWildcard := &interfaces.FilterCondCfg{Operation: "match", Value: "query", RemainCfg: map[string]any{"fields": []any{"*"}}}
		request := &interfaces.FilterCondCfg{Field: "content", Operation: "knn_vector", Value: "search", SubConds: []*interfaces.FilterCondCfg{requestWildcard}}
		requestActual, err := filter_condition.NewFilterCondition(t.Context(), request, queryFields)
		require.NoError(t, err)
		require.NoError(t, filter_condition.ResolveFulltextWildcardFields(requestActual, []string{"content"}))
		fixed := &interfaces.FilterCondCfg{Operation: "match_phrase", Value: "stored", RemainCfg: map[string]any{"fields": []any{"*"}}}
		fixedActual, err := filter_condition.NewFilterCondition(t.Context(), fixed, queryFields)
		require.NoError(t, err)
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: request, FixedFilterCondCfg: fixed,
			ActualFilterCond: requestActual, FixedActualFilterCond: fixedActual}
		indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{content, hidden, vector}, nil).Times(2)
		indexes.EXPECT().GeneratedFields(resource.SchemaDefinition).Return(map[string]*interfaces.Property{"content_vector": vector}, nil)
		catalog := &interfaces.Catalog{Enabled: true}
		model := &interfaces.SmallModel{ModelID: "model"}
		models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
		models.EXPECT().GetVector(gomock.Any(), model, []string{"search"}).Return([]*interfaces.VectorResp{{Vector: []float32{0.1, 0.2}}}, nil)
		indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, gomock.Any()).DoAndReturn(
			func(ctx context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				combined, ok := query.ActualFilterCond.(*filter_condition.AndCond)
				require.True(t, ok)
				require.Len(t, combined.SubConds, 2)
				assert.Same(t, fixedActual, combined.SubConds[0])
				assert.Same(t, requestActual, combined.SubConds[1])
				assert.Same(t, request, query.FilterCondCfg)
				assert.Same(t, fixedActual, query.FixedActualFilterCond)
				knn := requestActual.(*filter_condition.KnnVectorCond)
				assert.Same(t, request, knn.Cfg)
				assert.Equal(t, "content_vector", knn.FilterFieldName)
				assert.Equal(t, []float32{0.1, 0.2}, knn.Cfg.Value)
				assert.Equal(t, []*interfaces.Property{content}, knn.SubConds[0].(*filter_condition.MatchCond).Fields)
				assert.Contains(t, fixedActual.(*filter_condition.MatchPhraseCond).Fields, hidden)
				dsl, err := (&opensearch.OpenSearchConnector{}).ConvertFilterCondition(knn, []*interfaces.Property{content, hidden, vector}, nil)
				require.NoError(t, err)
				encoded, err := json.Marshal(dsl)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), "content_vector")
				assert.NotContains(t, string(encoded), "hidden")
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"content": "row"}}}, nil
			}).Times(2)
		service := &resourceDataService{cs: catalogs, lim: indexes, mfs: models}
		for range 2 {
			result, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"content": "row"}}, result.Entries)
			assert.Same(t, requestActual, params.ActualFilterCond)
		}
		assert.Equal(t, []any{"*"}, requestWildcard.RemainCfg["fields"])
		assert.Equal(t, []any{"*"}, fixed.RemainCfg["fields"])
		assert.False(t, *content.Filterable)
		assert.False(t, *hidden.Filterable)
	})
	t.Run("执行已绑定的全文字段范围而不重新展开原始通配", func(t *testing.T) {
		for _, operation := range []string{"match", "match_phrase", "multi_match"} {
			t.Run(operation, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				resources := mock_interfaces.NewMockResourceService(ctrl)
				published := &interfaces.Property{Name: "published", OriginalName: "published", Type: interfaces.DataType_Text, Filterable: new(false)}
				hidden := &interfaces.Property{Name: "hidden", OriginalName: "hidden", Type: interfaces.DataType_Text, Filterable: new(false)}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
					Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
					SchemaDefinition: []*interfaces.Property{published, hidden}}
				cfg := &interfaces.FilterCondCfg{Operation: operation, Value: "query", RemainCfg: map[string]any{"fields": []any{"*"}}}
				var prepared interfaces.FilterCondition
				switch operation {
				case "match":
					prepared = &filter_condition.MatchCond{Cfg: cfg, Fields: []*interfaces.Property{published}}
				case "match_phrase":
					prepared = &filter_condition.MatchPhraseCond{Cfg: cfg, Fields: []*interfaces.Property{published}}
				case "multi_match":
					prepared = &filter_condition.MultiMatchCond{Cfg: cfg, Fields: []*interfaces.Property{published}}
				}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg, ActualFilterCond: prepared}
				indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return(resource.SchemaDefinition, nil)
				resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
				indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).DoAndReturn(
					func(ctx context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						assert.Same(t, prepared, query.ActualFilterCond)
						dsl, err := (&opensearch.OpenSearchConnector{}).ConvertFilterCondition(query.ActualFilterCond, resource.SchemaDefinition, nil)
						require.NoError(t, err)
						encoded, err := json.Marshal(dsl)
						require.NoError(t, err)
						assert.Contains(t, string(encoded), "published")
						assert.NotContains(t, string(encoded), "hidden")
						return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"published": "row"}}}, nil
					})
				result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
				require.NoError(t, err)
				assert.Equal(t, []map[string]any{{"published": "row"}}, result.Entries)
				assert.Equal(t, []any{"*"}, cfg.RemainCfg["fields"])
			})
		}
	})
	t.Run("不完整 LIKE 转义在查询下游前拒绝", func(t *testing.T) {
		for _, operation := range []string{"like", "not_like"} {
			for _, fixed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/fixed=%v", operation, fixed), func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
					indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "native-index"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryIndex,
						Enabled: true, Status: interfaces.ResourceStatusActive,
						SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_String, Filterable: new(true)}}}
					cfg := &interfaces.FilterCondCfg{Field: "title", Operation: operation, Value: `trailing\`}
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
					if fixed {
						params.FilterCondCfg = nil
						params.FixedFilterCondCfg = cfg
					}
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true}, 1)
					result, err := (&resourceDataService{rs: resources, cs: catalogs, cf: connectors, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					if fixed {
						assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
					} else {
						assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
						assert.Contains(t, httpErr.ErrorDetails, "escape")
					}
					assert.Nil(t, result)
					assert.Nil(t, params.ActualFilterCond)
					assert.Nil(t, params.FixedActualFilterCond)
					assert.Equal(t, `trailing\`, cfg.Value)
				})
			}
		}
	})
	t.Run("已有执行条件不绕过原始条件的开关校验", func(t *testing.T) {
		for _, operation := range []string{"match", "match_phrase", "multi_match"} {
			for _, scenario := range []string{"expanded", "explicit", "sibling", "rhs", "fixed", "nonfulltext"} {
				t.Run(operation+"/"+scenario, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					field := &interfaces.Property{Name: "title", OriginalName: "source_title", Type: interfaces.DataType_Text, Filterable: new(false)}
					projected := *field
					projected.OriginalName = field.Name
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
						Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
						SchemaDefinition: []*interfaces.Property{field}}
					cfg := &interfaces.FilterCondCfg{Operation: operation, Value: "query",
						RemainCfg: map[string]any{"fields": []any{"*"}}}
					prepared, err := filter_condition.NewFilterCondition(t.Context(), cfg, map[string]*interfaces.Property{"title": &projected})
					require.NoError(t, err)
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg, ActualFilterCond: prepared}
					explicit := &interfaces.FilterCondCfg{Field: "title", Operation: "eq", Value: "query"}
					switch scenario {
					case "explicit":
						cfg.RemainCfg["fields"] = []any{"title"}
					case "sibling":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{cfg, explicit}}
					case "rhs":
						cfg.ValueFrom, cfg.Value = interfaces.ValueFrom_Field, "title"
					case "fixed":
						params.FixedFilterCondCfg = explicit
					case "nonfulltext":
						cfg.Operation, cfg.Field = "eq", "title"
					}
					indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{&projected}, nil)
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
					if scenario == "expanded" {
						indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).DoAndReturn(
							func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
								assert.Same(t, prepared, query.ActualFilterCond)
								assert.NotNil(t, query.ActualFilterCond)
								dsl, err := (&opensearch.OpenSearchConnector{}).ConvertFilterCondition(query.ActualFilterCond, []*interfaces.Property{&projected}, nil)
								require.NoError(t, err)
								assert.Contains(t, dsl, operation)
								return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"title": "result"}}}, nil
							})
					}
					result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
					if scenario == "expanded" {
						require.NoError(t, err)
						assert.Equal(t, []map[string]any{{"title": "result"}}, result.Entries)
					} else {
						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						if scenario == "fixed" {
							assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
						} else {
							assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
							assert.Contains(t, httpErr.ErrorDetails, "not filterable")
						}
						assert.Nil(t, result)
						assert.Same(t, prepared, params.ActualFilterCond)
					}
					assert.False(t, *field.Filterable)
					assert.Equal(t, "source_title", field.OriginalName)
					assert.Empty(t, field.Features)
				})
			}
		}
	})
	t.Run("wildcard retains logical and generated fields without exposing feature subfields", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		resources := mock_interfaces.NewMockResourceService(ctrl)
		main := &interfaces.Property{Name: "field", OriginalName: "field", Type: interfaces.DataType_Text, Filterable: new(false),
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, FeatureName: "raw"}, {FeatureType: interfaces.PropertyFeatureType_Vector}}}
		raw := &interfaces.Property{Name: "field.raw", OriginalName: "field.raw", Type: interfaces.DataType_String, Filterable: new(true)}
		vector := &interfaces.Property{Name: "field_vector", OriginalName: "field_vector", Type: interfaces.DataType_Vector, Filterable: new(true)}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
			Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{main}}
		indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{main, raw, vector}, nil)
		indexes.EXPECT().GeneratedFields(gomock.Any()).Times(0)
		resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Operation: "multi_match", Value: "query", RemainCfg: map[string]any{"fields": []any{"*"}}}}
		indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).DoAndReturn(
			func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				actual, ok := query.ActualFilterCond.(*filter_condition.MultiMatchCond)
				require.True(t, ok)
				names := make([]string, len(actual.Fields))
				for i, field := range actual.Fields {
					names[i] = field.Name
				}
				assert.ElementsMatch(t, []string{"field", "field_vector"}, names)
				return &interfaces.ResourceDataQueryResult{}, nil
			})
		_, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
		require.NoError(t, err)
		assert.False(t, *main.Filterable)
	})
	t.Run("native index and forced source do not borrow managed physical capability", func(t *testing.T) {
		for _, category := range []string{interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryTable} {
			for _, physicalReference := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/physical=%v", category, physicalReference), func(t *testing.T) {
					ctrl := gomock.NewController(t)
					indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
					main := &interfaces.Property{Name: "field", Type: interfaces.DataType_String, Filterable: new(false),
						Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext, FeatureName: "search"}}}
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Category: category, Enabled: true,
						Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, SchemaDefinition: []*interfaces.Property{main}}
					cfg := &interfaces.FilterCondCfg{Field: "field", Operation: "match", Value: "query"}
					if physicalReference {
						cfg.Field, cfg.Operation = "field.search", "eq"
					}
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
					if category == interfaces.ResourceCategoryTable {
						params.IgnoreLocalIndex = new(true)
					}
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true}, 1)
					result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes, cf: connectors}).QueryWithPaging(t.Context(), resource, params)
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Nil(t, result)
					if physicalReference {
						assert.Contains(t, httpErr.ErrorDetails, "not found")
					} else {
						assert.Contains(t, httpErr.ErrorDetails, "not filterable")
					}
				})
			}
		}
	})

	t.Run("managed filters check the physical field selected by the feature", func(t *testing.T) {
		for _, tc := range []struct {
			name, kind, operation, feature, featureName, physicalName, physicalType string
			parent, child, allowed                                                  bool
		}{
			{"string fulltext uses enabled child", interfaces.DataType_String, "match", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, false, true, true},
			{"string fulltext rejects disabled child", interfaces.DataType_String, "match", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, true, false, false},
			{"text exact uses enabled keyword", interfaces.DataType_Text, "eq", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, false, true, true},
			{"text exact rejects disabled keyword", interfaces.DataType_Text, "eq", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, true, false, false},
			{"string exact cannot borrow fulltext capability", interfaces.DataType_String, "eq", interfaces.PropertyFeatureType_Fulltext, "search", "field.search", interfaces.DataType_Text, false, true, false},
			{"text fulltext cannot borrow keyword capability", interfaces.DataType_Text, "match", interfaces.PropertyFeatureType_Keyword, "raw", "field.raw", interfaces.DataType_String, false, true, false},
			{"knn uses enabled generated vector", interfaces.DataType_String, "knn_vector", interfaces.PropertyFeatureType_Vector, "embedding", "field_vector", interfaces.DataType_Vector, false, true, true},
			{"knn rejects disabled generated vector before model lookup", interfaces.DataType_String, "knn_vector", interfaces.PropertyFeatureType_Vector, "embedding", "field_vector", interfaces.DataType_Vector, true, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
				models := mock_interfaces.NewMockModelFactoryService(ctrl)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				resources := mock_interfaces.NewMockResourceService(ctrl)
				feature := interfaces.PropertyFeature{FeatureType: tc.feature, FeatureName: tc.featureName}
				if tc.feature == interfaces.PropertyFeatureType_Vector {
					feature.Config = map[string]any{"dimension": 2}
				}
				main := &interfaces.Property{Name: "field", OriginalName: "field", Type: tc.kind, Filterable: &tc.parent, Features: []interfaces.PropertyFeature{feature}}
				physical := &interfaces.Property{Name: tc.physicalName, OriginalName: tc.physicalName, Type: tc.physicalType, Filterable: &tc.child}
				generated := map[string]*interfaces.Property{}
				if tc.feature == interfaces.PropertyFeatureType_Vector {
					physical.Features = []interfaces.PropertyFeature{feature}
					generated[tc.physicalName] = physical
				}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
					Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
					IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{main}}
				indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{main, physical}, nil)
				generatedCalls := 0
				if tc.operation == "knn_vector" && tc.allowed {
					generatedCalls = 1
					model := &interfaces.SmallModel{ModelID: "model"}
					models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
					models.EXPECT().GetVector(gomock.Any(), model, []string{"query"}).Return([]*interfaces.VectorResp{{Vector: []float32{1, 2}}}, nil)
				}
				indexes.EXPECT().GeneratedFields(resource.SchemaDefinition).Return(generated, nil).Times(generatedCalls)
				resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
				cfg := &interfaces.FilterCondCfg{Field: "field", Operation: tc.operation, Value: "query"}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg, OutputFields: []string{"field"}}
				if tc.allowed {
					indexes.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).DoAndReturn(
						func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
							require.NotNil(t, query.ActualFilterCond)
							if tc.operation == "knn_vector" {
								assert.Equal(t, "field_vector", query.FilterCondCfg.Field)
							} else {
								assert.Equal(t, "field", query.FilterCondCfg.Field)
							}
							return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"field": "returned"}}}, nil
						})
				}
				result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes, mfs: models}).QueryWithPaging(t.Context(), resource, params)
				if tc.allowed {
					require.NoError(t, err)
					assert.Equal(t, []map[string]any{{"field": "returned"}}, result.Entries)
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

	t.Run("LIM metadata failures retain query error classification before model or backend calls", func(t *testing.T) {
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
				indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
				models := mock_interfaces.NewMockModelFactoryService(ctrl)
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				resources := mock_interfaces.NewMockResourceService(ctrl)
				connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
					Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
					SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text}}}
				resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
				catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
				indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return(nil, failure.cause)
				indexes.EXPECT().GeneratedFields(gomock.Any()).Times(0)
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: "knn_vector", Value: "query"}}
				result, err := (&resourceDataService{rs: resources, cs: catalogs, cf: connectors, lim: indexes, mfs: models}).QueryWithPaging(t.Context(), resource, params)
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

	t.Run("injected LIM query schema can reject a source-enabled field", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		resources := mock_interfaces.NewMockResourceService(ctrl)
		indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
		models := mock_interfaces.NewMockModelFactoryService(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
			Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Filterable: new(true)}}}
		projected := *resource.SchemaDefinition[0]
		projected.Filterable = new(false)
		indexes.EXPECT().SchemaForQuery(resource.SchemaDefinition).Return([]*interfaces.Property{&projected}, nil)
		indexes.EXPECT().GeneratedFields(gomock.Any()).Times(0)
		resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: "knn_vector", Value: "query"}}
		result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes, mfs: models}).QueryWithPaging(t.Context(), resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Contains(t, httpErr.ErrorDetails, "not filterable")
		assert.Nil(t, result)
		assert.True(t, *resource.SchemaDefinition[0].Filterable)
	})

	t.Run("dataset feature capability requires an available index", func(t *testing.T) {
		for _, status := range []string{"", interfaces.ResourceLocalIndexStatusUnavailable, interfaces.ResourceLocalIndexStatusStale, interfaces.ResourceLocalIndexStatusAvailable} {
			for _, indexName := range []string{"", "dataset-index"} {
				t.Run(status+"/"+indexName, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					indexes := newResourceDataLocalIndexManagerMock(ctrl)
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryDataset,
						Enabled: true, Status: interfaces.ResourceStatusActive, LocalIndexName: indexName, LocalIndexStatus: status,
						SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Filterable: new(false)}}}
					params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: "match", Value: "query"}}
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					if indexName != "" {
						catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{Enabled: true}, nil)
					}
					available := status == interfaces.ResourceLocalIndexStatusAvailable && indexName != ""
					if available {
						indexes.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, params).Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"title": "result"}}}, nil)
					}
					result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
					if available {
						require.NoError(t, err)
						assert.Equal(t, "result", result.Entries[0]["title"])
					} else if indexName == "" {
						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
						assert.Equal(t, verrors.VegaBackend_Resource_MetadataUnavailable, httpErr.ErrorCode)
						assert.Nil(t, result)
					} else {
						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
						assert.Contains(t, httpErr.ErrorDetails, "not filterable")
						assert.Nil(t, result)
					}
					assert.False(t, *resource.SchemaDefinition[0].Filterable)
				})
			}
		}
	})

	t.Run("native index rejects disabled fields before connector creation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		resources := mock_interfaces.NewMockResourceService(ctrl)
		connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
		indexes := mock_interfaces.NewMockLocalIndexManager(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "native-index"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryIndex,
			SourceIdentifier: "physical-index", Enabled: true, Status: interfaces.ResourceStatusActive,
			SchemaDefinition: []*interfaces.Property{
				{Name: "title", Type: interfaces.DataType_String, Filterable: new(false)},
			}}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{
			Field: "title", Operation: filter_condition.OperationEqual, Value: "protected",
		}}
		resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch"}, 1)
		result, err := (&resourceDataService{rs: resources, cs: catalogs, cf: connectors, lim: indexes}).QueryWithPaging(t.Context(), resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "not filterable")
		assert.Nil(t, result)
		assert.Nil(t, params.ActualFilterCond)
		// Neither connector creation nor a managed local-index call is permitted.
	})

	t.Run("filterability follows the execution schema and preserves projection", func(t *testing.T) {
		for _, indexed := range []bool{false, true} {
			for _, operation := range []string{"plain", "nested", "right field", "multi field", "match", "match phrase", "vector", "vector ordinary subfilter", "generated vector", "projection", "wildcard"} {
				t.Run(fmt.Sprintf("index=%v/%s", indexed, operation), func(t *testing.T) {
					ctrl := gomock.NewController(t)
					catalogs := mock_interfaces.NewMockCatalogService(ctrl)
					resources := mock_interfaces.NewMockResourceService(ctrl)
					indexes := newResourceDataLocalIndexManagerMock(ctrl)
					connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
					models := mock_interfaces.NewMockModelFactoryService(ctrl)
					resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
						Enabled: true, Status: interfaces.ResourceStatusActive,
						SchemaDefinition: []*interfaces.Property{
							{Name: "allowed", Type: interfaces.DataType_String},
							{Name: "blocked", Type: interfaces.DataType_String, Filterable: new(false), Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Fulltext}, {FeatureType: interfaces.PropertyFeatureType_Vector}}},
						}}
					if indexed {
						resource.LocalIndexName = "table-index"
						resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
						resource.IndexConfig = &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}
					}
					shouldSucceed := indexed || operation == "projection" || operation == "wildcard"
					params := &interfaces.ResourceDataQueryParams{OutputFields: []string{"blocked"}}
					switch operation {
					case "plain":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "blocked", Operation: "eq", Value: "x"}
					case "nested":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Operation: "and", SubConds: []*interfaces.FilterCondCfg{{Operation: "or", SubConds: []*interfaces.FilterCondCfg{{Field: "blocked", Operation: "null"}}}}}
					case "right field":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "allowed", Operation: "eq", ValueFrom: interfaces.ValueFrom_Field, Value: "blocked"}
					case "multi field":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Operation: "multi_match", Value: "x", RemainCfg: map[string]any{"fields": []any{"allowed", "blocked"}}}
					case "match":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "blocked", Operation: "match", Value: "x"}
					case "match phrase":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "blocked", Operation: "match_phrase", Value: "x"}
					case "vector", "vector ordinary subfilter":
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "blocked", Operation: "knn_vector", Value: "x"}
						if operation == "vector ordinary subfilter" {
							params.FilterCondCfg.SubConds = []*interfaces.FilterCondCfg{{Field: "blocked", Operation: "eq", Value: "x"}}
						}
						if indexed {
							model := &interfaces.SmallModel{ModelID: "model"}
							models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
							models.EXPECT().GetVector(gomock.Any(), model, []string{"x"}).Return([]*interfaces.VectorResp{{Vector: []float32{1, 2}}}, nil)
						}
					case "wildcard":
						if !indexed {
							return
						}
						params.FilterCondCfg = &interfaces.FilterCondCfg{Operation: "multi_match", Value: "x", RemainCfg: map[string]any{"fields": []any{"*"}}}
					case "generated vector":
						if !indexed {
							return
						}
						params.FilterCondCfg = &interfaces.FilterCondCfg{Field: "blocked_vector", Operation: "knn_vector", Value: []float32{1, 2}}
					}
					resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
					catalog := &interfaces.Catalog{Enabled: true}
					catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil)
					if !indexed {
						catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					}
					rows := []map[string]any{{"blocked": "still returned"}}
					if shouldSucceed {
						if indexed {
							indexes.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, gomock.Any()).DoAndReturn(
								func(_ context.Context, _ string, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
									if operation == "wildcard" {
										match, ok := actual.ActualFilterCond.(*filter_condition.MultiMatchCond)
										require.True(t, ok)
										names := make([]string, len(match.Fields))
										for i, property := range match.Fields {
											names[i] = property.Name
										}
										assert.ElementsMatch(t, []string{"allowed", "blocked", "blocked_vector"}, names)
									}
									if operation == "vector" || operation == "vector ordinary subfilter" || operation == "generated vector" {
										actualVector, ok := actual.ActualFilterCond.(*filter_condition.KnnVectorCond)
										require.True(t, ok)
										assert.Equal(t, "blocked_vector", actualVector.FilterFieldName)
									}
									return &interfaces.ResourceDataQueryResult{Entries: rows}, nil
								})
						} else {
							source := mock_interfaces.NewMockTableConnector(ctrl)
							connectors.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(source, nil)
							source.EXPECT().Connect(gomock.Any()).Return(nil)
							source.EXPECT().Close(gomock.Any()).Return(nil)
							source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: rows}, nil)
						}
					}
					result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes, cf: connectors, mfs: models}).QueryWithPaging(context.Background(), resource, params)
					if shouldSucceed {
						require.NoError(t, err)
						assert.Equal(t, rows, result.Entries)
						assert.False(t, *resource.SchemaDefinition[1].Filterable)
					} else {
						require.Error(t, err)
						assert.Nil(t, result)
						var httpErr *httperrors.HTTPError
						require.ErrorAs(t, err, &httpErr)
						assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
						assert.Contains(t, httpErr.ErrorDetails, "not filterable")
						// No expectation permits a connector, index, or model call.
					}
				})
			}
		}
	})

	for _, tc := range []struct {
		name       string
		allow      *bool
		ignore     *bool
		wantSource bool
		cause      error
	}{
		{name: "default distinct uses available index"},
		{name: "approximate distinct uses available index", allow: new(true)},
		{name: "exact distinct prefers source", allow: new(false), wantSource: true},
		{name: "exact distinct prefers source over explicit index allowance", allow: new(false), ignore: new(false), wantSource: true},
		{name: "explicit source remains source", allow: new(true), ignore: new(true), wantSource: true},
		{name: "exact source failure does not fall back to index", allow: new(false), wantSource: true, cause: interfaces.NewSourceReadForbiddenError(errors.New("source read denied"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			resources := mock_interfaces.NewMockResourceService(ctrl)
			indexes := newResourceDataLocalIndexManagerMock(ctrl)
			connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
			source := mock_interfaces.NewMockTableConnector(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
				Enabled: true, Status: interfaces.ResourceStatusActive,
				LocalIndexName: "table-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
			params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count_distinct", AllowApproximate: tc.allow}, IgnoreLocalIndex: tc.ignore}
			resources.EXPECT().CheckResourcePermission(gomock.Any(), resource.ID, interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
			catalog := &interfaces.Catalog{Enabled: true}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(catalog, nil)
			if tc.wantSource {
				catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			}
			rows := []map[string]any{{"__value": int64(15020)}}
			if tc.wantSource {
				connectors.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(source, nil)
				source.EXPECT().Connect(gomock.Any()).Return(nil)
				source.EXPECT().Close(gomock.Any()).Return(nil)
				if tc.cause != nil {
					source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(nil, tc.cause)
				} else {
					source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: rows}, nil)
				}
			} else {
				indexes.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ string, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						return &interfaces.ResourceDataQueryResult{Entries: rows, TotalCount: new(int64(0)), IsApproximate: true}, nil
					})
			}
			got, err := (&resourceDataService{rs: resources, cs: catalogs, lim: indexes, cf: connectors}).QueryWithPaging(context.Background(), resource, params)
			if tc.cause != nil {
				require.Nil(t, got)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, rows, got.Entries)
			assert.Equal(t, !tc.wantSource, got.IsApproximate)
			if tc.wantSource {
				assert.Equal(t, interfaces.ResourceQueryFromSource, got.QuerySource)
				assert.Equal(t, interfaces.ResourceCategoryTable, resourceDataPaginationCategory(resource, params))
			} else {
				assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, got.QuerySource)
			}
			assert.Same(t, tc.ignore, params.IgnoreLocalIndex)
		})
	}
	t.Run("public table query preserves local index score and cursor position", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		resources := mock_interfaces.NewMockResourceService(ctrl)
		index := newResourceDataLocalIndexManagerMock(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable,
			Enabled: true, Status: interfaces.ResourceStatusActive,
			LocalIndexName: "table-index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
		params := &interfaces.ResourceDataQueryParams{NeedTotal: true,
			Paging:       interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 2},
			Sort:         []*interfaces.SortField{{Field: "_score", Direction: "desc"}, {Field: "id", Direction: "asc"}},
			OutputFields: []string{"id", "_score"}, SearchAfter: []any{0.875, 1}}
		resources.EXPECT().CheckResourcePermission(gomock.Any(), "table-1", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
		catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{Enabled: true}, nil)
		index.EXPECT().ListDocuments(gomock.Any(), "table-index", resource, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				var resultSearchAfter []any

				assert.Equal(t, []*interfaces.SortField{{Field: "_score", Direction: "desc"}, {Field: "id", Direction: "asc"}}, actual.Sort)
				assert.Equal(t, []string{"id", "_score"}, actual.OutputFields)
				assert.Equal(t, []any{0.875, 1}, actual.SearchAfter)
				resultSearchAfter = []any{0.875, 2}
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 2, "_score": 0.875}}, TotalCount: new(int64(3)), SearchAfter: resultSearchAfter}, nil
			})
		result, err := (&resourceDataService{rs: resources, cs: catalogs, lim: index}).QueryWithPaging(context.Background(), resource, params)
		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, result.QuerySource)
		assert.Equal(t, []map[string]any{{"id": 2, "_score": 0.875}}, result.Entries)
		assert.Equal(t, new(int64(3)), result.TotalCount)
		assert.Equal(t, []any{0.875, 1}, params.SearchAfter)
	})
	t.Run("query rejects disabled catalog", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		rds := &resourceDataService{cs: mockCS}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:        true,
			CatalogID:      "catalog-1",
			Category:       interfaces.ResourceCategoryTable,
		}
		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).
			Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: false}, nil)

		_, err := rds.queryWithCursor(context.Background(), resource, &interfaces.ResourceDataQueryParams{}, nil)
		assertCatalogDisabledError(t, err)
	})

	t.Run("query table with a read-only local index uses local index manager", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockLIM := newResourceDataLocalIndexManagerMock(ctrl)
		rds := &resourceDataService{cs: mockCS, lim: mockLIM}
		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusReadOnly,
			LocalIndexName:   "vega-build-resource-1-task-1",
			SchemaDefinition: []*interfaces.Property{
				{Name: "name"},
				{Name: "blob", Type: interfaces.DataType_Binary},
				{Name: "native_value", Type: interfaces.DataType_Other},
			},
		}
		params := &interfaces.ResourceDataQueryParams{}
		wantRows := []map[string]any{{"name": "openbkn"}}

		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}
		mockLIM.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, &interfaces.ResourceDataQueryParams{
			OutputFields: []string{"name", "blob"},
		}).
			Return(&interfaces.ResourceDataQueryResult{Entries: wantRows, TotalCount: new(int64(1))}, nil)

		rowsResult, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult != nil {
			rows = rowsResult.Entries
			total = rowsResult.TotalCount
		}
		require.NoError(t, err)
		assert.Equal(t, new(int64(1)), total)
		assert.Equal(t, "openbkn", rows[0]["name"])
		assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeUnavailable}, rows[0]["blob"])
		assert.NotContains(t, rows[0], "native_value")
	})

	t.Run("query table with local index answers 400 for a condition the index cannot build", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockLIM := newResourceDataLocalIndexManagerMock(ctrl)
		rds := &resourceDataService{cs: mockCS, lim: mockLIM}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, Enabled: true, CatalogID: "catalog-1",
			Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			LocalIndexName:   "vega-build-resource-1-task-1",
			SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text}},
		}
		params := &interfaces.ResourceDataQueryParams{}
		cause := fmt.Errorf("failed to build filter query: %w",
			interfaces.NewConditionBuildError("text field title has no keyword feature; re-save the resource configuration and rebuild the local index, or use match"))

		mockCS.EXPECT().InternalGetByID(gomock.Any(), "catalog-1", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, nil)
		mockLIM.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, params).
			Return(nil, cause)

		rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "re-save the resource configuration")
	})

	t.Run("query table with local index preserves stored condition build failures", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockLIM := newResourceDataLocalIndexManagerMock(ctrl)
		rds := &resourceDataService{cs: mockCS, lim: mockLIM}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1",
			Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			LocalIndexName: "source-index", SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text}}}
		fixed := &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationEqual,
			ValueFrom: interfaces.ValueFrom_Const, Value: "example"}
		params := &interfaces.ResourceDataQueryParams{FixedFilterCondCfg: fixed}
		catalog := &interfaces.Catalog{Enabled: true}
		mockLIM.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Same(t, fixed, query.FixedFilterCondCfg)
				require.NotNil(t, query.FixedActualFilterCond)
				assert.Same(t, query.FixedActualFilterCond, query.ActualFilterCond)
				return nil, interfaces.NewStoredConditionBuildError(interfaces.NewConditionBuildError("text field has no keyword feature"))
			})
		rowsResult9, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult9 != nil {
			rows = rowsResult9.Entries
			total = rowsResult9.TotalCount
		}
		assert.Nil(t, rows)
		assert.Zero(t, total)
		var stored *interfaces.StoredConditionBuildError
		require.ErrorAs(t, err, &stored)
		var build *interfaces.ConditionBuildError
		require.ErrorAs(t, stored, &build)
		assert.Equal(t, "text field has no keyword feature", build.Reason)
	})

	t.Run("force source bypasses local index and returns binary metadata", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		rds := &resourceDataService{cs: mockCS, cf: mockCF}
		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "resource-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			Category:         interfaces.ResourceCategoryTable,
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			LocalIndexName:   "vega-build-resource-1-task-1",
			SchemaDefinition: []*interfaces.Property{{Name: "blob", Type: interfaces.DataType_Binary}},
		}
		ignoreLocalIndex := true
		binaryMode := interfaces.BinaryModeMetadata
		params := &interfaces.ResourceDataQueryParams{IgnoreLocalIndex: &ignoreLocalIndex, BinaryMode: &binaryMode}

		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}
		mockCS.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, params).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"blob": int64(12)}}, TotalCount: new(int64(1))}, nil)

		rowsResult10, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult10 != nil {
			rows = rowsResult10.Entries
			total = rowsResult10.TotalCount
		}
		require.NoError(t, err)
		assert.Equal(t, new(int64(1)), total)
		length := int64(12)
		assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeMetadata, ByteLength: &length}, rows[0]["blob"])
	})

	t.Run("source page returns binary content envelope", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		rds := &resourceDataService{cs: mockCS, cf: mockCF}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1",
			Category:         interfaces.ResourceCategoryTable,
			SchemaDefinition: []*interfaces.Property{{Name: "blob", Type: interfaces.DataType_Binary}}}
		binaryMode := interfaces.BinaryModeContent
		params := &interfaces.ResourceDataQueryParams{BinaryMode: &binaryMode, OutputFields: []string{"blob"}}
		catalog := &interfaces.Catalog{Enabled: true}
		mockCS.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, params).
			Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"blob": []byte{1, 2, 3}}}, TotalCount: new(int64(1))}, nil)

		rowsResult11, err := rds.QuerySourcePage(context.Background(), resource, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult11 != nil {
			rows = rowsResult11.Entries
			total = rowsResult11.TotalCount
		}
		require.NoError(t, err)
		assert.Equal(t, new(int64(1)), total)
		length := int64(3)
		data := "AQID"
		assert.Equal(t, interfaces.ResourceValue{Mode: interfaces.ResourceValueModeContent,
			ByteLength: &length, Data: &data}, rows[0]["blob"])
	})

	t.Run("query dataset maps local index errors", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		indexes := newResourceDataLocalIndexManagerMock(ctrl)
		rds := &resourceDataService{cs: mockCS, lim: indexes}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "dataset-1"}, Enabled: true, CatalogID: "catalog-1",
			Category: interfaces.ResourceCategoryDataset, LocalIndexName: "vega-dataset-index-1",
			SchemaDefinition: []*interfaces.Property{{Name: "body", Type: interfaces.DataType_Text}},
		}
		params := &interfaces.ResourceDataQueryParams{}
		downstream := interfaces.NewConditionBuildError("text field body has no keyword feature; re-save the resource configuration and rebuild the local index, or use match")

		mockCS.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true,
		}, nil)
		indexes.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, gomock.Any()).Return(nil, downstream)

		rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
		_, err := rds.QueryWithPaging(t.Context(), resource, params)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "re-save the resource configuration")
	})

	t.Run("dataset queries keep the managed index and its document values", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		indexes := newResourceDataLocalIndexManagerMock(ctrl)
		rds := &resourceDataService{cs: mockCS, lim: indexes}
		resource := &interfaces.Resource{
			EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
			Enabled:          true,
			CatalogID:        "catalog-1",
			Category:         interfaces.ResourceCategoryDataset,
			LocalIndexName:   "vega-dataset-index-1",
			LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{
				{Name: "name", OriginalName: "source_name", Type: interfaces.DataType_String},
				{Name: "payload", Type: interfaces.DataType_Json},
			},
		}
		params := &interfaces.ResourceDataQueryParams{
			IgnoreLocalIndex: new(true), NeedTotal: true,
			FilterCondCfg: &interfaces.FilterCondCfg{
				Field:     "name",
				Operation: "==",
				ValueFrom: interfaces.ValueFrom_Const,
				Value:     "alice",
			},
		}
		wantRows := []map[string]any{{"name": "alice", "payload": map[string]any{"labels": []any{"active"}}}}

		mockCS.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true,
		}, nil)
		indexes.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, params).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource,
				gotParams *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				require.NotNil(t, gotParams.ActualFilterCond)
				assert.Equal(t, "==", gotParams.ActualFilterCond.GetOperation())
				equal, ok := gotParams.ActualFilterCond.(*filter_condition.EqualCond)
				require.True(t, ok)
				assert.Equal(t, "name", equal.Lfield.OriginalName)
				return &interfaces.ResourceDataQueryResult{Entries: wantRows, TotalCount: new(int64(1))}, nil
			})

		rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
		result, err := rds.QueryWithPaging(t.Context(), resource, params)
		require.NoError(t, err)
		assert.Equal(t, wantRows, result.Entries)
		assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, result.QuerySource)
		assert.Equal(t, new(int64(1)), result.TotalCount)
	})

	t.Run("query logical view validates sort before delegating", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockLVS := mock_interfaces.NewMockLogicalViewService(ctrl)
		registerMockLogicalViewService(t, mockLVS)
		rds := &resourceDataService{cs: mockCS}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "logic-view-1"},
			Enabled:        true,
			CatalogID:      "catalog-1",
			Category:       interfaces.ResourceCategoryLogicalView,
			SchemaDefinition: []*interfaces.Property{
				{Name: "name"},
			},
		}
		params := &interfaces.ResourceDataQueryParams{
			Sort:         []*interfaces.SortField{{Field: "name", Direction: "asc"}},
			OutputFields: []string{"name"},
		}
		wantRows := []map[string]any{{"name": "alice"}}

		invalid := *params
		invalid.Sort = []*interfaces.SortField{{Field: "name", Direction: "asc"}, {Field: "missing", Direction: "desc"}}
		result, err := rds.QuerySourcePage(t.Context(), resource, &invalid, nil, nil)
		assert.Nil(t, result)
		var failure *interfaces.ConditionBuildError
		require.ErrorAs(t, err, &failure)
		assert.ErrorContains(t, failure, `"missing"`)

		catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}
		mockCS.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
		mockLVS.EXPECT().QueryWithPaging(gomock.Any(), resource, params, nil).
			DoAndReturn(func(ctx context.Context, gotResource *interfaces.Resource,
				gotParams *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, []*interfaces.SortField{{Field: "name", Direction: "asc"}}, gotParams.Sort)
				assert.Equal(t, []string{"name"}, gotParams.OutputFields)
				return &interfaces.ResourceDataQueryResult{Entries: wantRows, TotalCount: new(int64(1)), Paging: &interfaces.PagingResponse{}}, nil
			})

		result, err = rds.QuerySourcePage(t.Context(), resource, params, nil, catalog)
		require.NoError(t, err)
		assert.Equal(t, wantRows, result.Entries)
		assert.Equal(t, new(int64(1)), result.TotalCount)
	})

	t.Run("query logical view passes the logical view service HTTP error through", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockLVS := mock_interfaces.NewMockLogicalViewService(ctrl)
		registerMockLogicalViewService(t, mockLVS)
		rds := &resourceDataService{cs: mockCS}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "logic-view-1"}, Enabled: true, CatalogID: "catalog-1",
			Category:         interfaces.ResourceCategoryLogicalView,
			SchemaDefinition: []*interfaces.Property{{Name: "body", Type: interfaces.DataType_Text}},
		}
		params := &interfaces.ResourceDataQueryParams{}
		downstream := httperrors.NewHTTPError(context.Background(), http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("text field body has no keyword feature; re-save the resource configuration")

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockLVS.EXPECT().QueryWithPaging(gomock.Any(), resource, gomock.Any(), nil).Return(nil, downstream)

		_, err := rds.queryWithCursor(context.Background(), resource, params, nil)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.ErrorDetails, "re-save the resource configuration")
	})
}

func TestNormalizeResourceValuesRespectOutputFields(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
		{Name: "id", Type: interfaces.DataType_Integer},
		{Name: "blob", Type: interfaces.DataType_Binary},
		{Name: "native_value", Type: interfaces.DataType_Other},
	}}
	params := &interfaces.ResourceDataQueryParams{OutputFields: []string{"id"}}

	sourceRows := []map[string]any{{"id": int64(1)}}
	normalizedSourceRows, err := normalizeBinaryQueryValues(sourceRows, resource, params)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"id": int64(1)}, normalizedSourceRows[0])

	indexedRows := normalizeIndexedUnavailableQueryValues([]map[string]any{{"id": int64(1)}}, resource, params)
	assert.Equal(t, map[string]any{"id": int64(1)}, indexedRows[0])
}

func TestNormalizeResourceValuesDoesNotAddFieldsToAggregateResults(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
		{Name: "blob", Type: interfaces.DataType_Binary},
		{Name: "native_value", Type: interfaces.DataType_Other},
	}}
	params := &interfaces.ResourceDataQueryParams{
		Aggregation: &interfaces.Aggregation{Property: "id", Aggr: "count"},
	}

	sourceRows := []map[string]any{{"__value": int64(1)}}
	normalizedSourceRows, err := normalizeBinaryQueryValues(sourceRows, resource, params)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"__value": int64(1)}, normalizedSourceRows[0])

	indexedRows := normalizeIndexedUnavailableQueryValues([]map[string]any{{"__value": int64(1)}}, resource, params)
	assert.Equal(t, map[string]any{"__value": int64(1)}, indexedRows[0])
}

func TestResourceDataServiceRejectsIndexAggregationCursor(t *testing.T) {
	ctrl := gomock.NewController(t)
	rds := &resourceDataService{}
	rds.rs = newQueryResourceServiceMock(ctrl, "index-1", 1)
	_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "index-1"},
		Enabled:          true,
		Category:         interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{{Name: "category"}},
	}, &interfaces.ResourceDataQueryParams{
		Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 10},
		Sort:   []*interfaces.SortField{{Field: "timestamp", Direction: "desc"}},
		GroupBy: []*interfaces.GroupByItem{
			{Property: "category"},
		},
	})
	require.Error(t, err)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
}

func TestResourceDataPaginationCategoryUsesPhysicalEngine(t *testing.T) {
	tests := []struct {
		name     string
		resource *interfaces.Resource
		want     string
	}{
		{name: "index", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryIndex}, want: interfaces.ResourceCategoryIndex},
		{name: "dataset", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryDataset}, want: interfaces.ResourceCategoryIndex},
		{name: "local index table", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index-1"}, want: interfaces.ResourceCategoryIndex},
		{name: "rds table", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryTable}, want: interfaces.ResourceCategoryTable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resourceDataPaginationCategory(tt.resource, &interfaces.ResourceDataQueryParams{}))
		})
	}
}

func TestResourceDataServiceRejectsOpenSearchCursorWithoutSort(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockCS := mock_interfaces.NewMockCatalogService(ctrl)
	rds := &resourceDataService{cs: mockCS, lim: newResourceDataLocalIndexManagerMock(ctrl)}
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
		Enabled:          true,
		CatalogID:        "catalog-1",
		Category:         interfaces.ResourceCategoryDataset,
		LocalIndexName:   "vega-dataset-index-1",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		SchemaDefinition: []*interfaces.Property{{Name: "id"}},
	}
	mockCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, nil)

	rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
	_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{
		Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
	})
	require.Error(t, err)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
}

func TestResourceDataServiceRejectsOpenSearchFirstPageWindowOverflow(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockCS := mock_interfaces.NewMockCatalogService(ctrl)
	rds := &resourceDataService{cs: mockCS, lim: newResourceDataLocalIndexManagerMock(ctrl)}
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
		Enabled:          true,
		CatalogID:        "catalog-1",
		Category:         interfaces.ResourceCategoryDataset,
		SchemaDefinition: []*interfaces.Property{{Name: "id"}},
	}
	mockCS.EXPECT().InternalGetByID(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, nil)

	rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
	_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(context.Background(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{
		Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: interfaces.MaxPageLimit, Limit: 1},
		Sort:   []*interfaces.SortField{{Field: "id", Direction: "asc"}},
	})
	require.Error(t, err)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
}

type streamTableConnector struct {
	*mock_interfaces.MockTableConnector
	*mock_interfaces.MockTableReadSessionConnector
}

func resourceDataCursorTestContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "cursor-user", Type: "user"})
}

func TestTableSourceCursorRetainsReadSession(t *testing.T) {
	for _, scenario := range []string{"normal", "catalog changed", "rate limited", "catalog temporarily unavailable", "credentials temporarily unavailable", "invalid data after reading", "connector disabled with invalid credentials", "connector disabled while rate limited", "connector entitlement denied"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cs := mock_interfaces.NewMockCatalogService(ctrl)
			cf := mock_interfaces.NewMockConnectorFactory(ctrl)
			rds := &resourceDataService{cs: cs, cf: cf}
			connectorDisabled := scenario == "connector disabled with invalid credentials" || scenario == "connector disabled while rate limited"
			if scenario == "rate limited" || scenario == "connector disabled while rate limited" {
				rds.cl = query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
					Enabled: true,
					Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: 1},
				})
			}
			resource := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "table-1"}, CatalogID: "catalog-1", Enabled: true, Category: interfaces.ResourceCategoryTable,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
			}
			if scenario == "invalid data after reading" {
				resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "payload", Type: interfaces.DataType_Binary})
			}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true, ConnectorType: "mysql", UpdateTime: 1}
			nextCatalog := *catalog
			if scenario == "catalog changed" {
				nextCatalog.UpdateTime++
			}
			base := mock_interfaces.NewMockTableConnector(ctrl)
			opener := mock_interfaces.NewMockTableReadSessionConnector(ctrl)
			connector := &streamTableConnector{base, opener}
			stream := mock_interfaces.NewMockQueryPageSession(ctrl)
			proxy := interfaces.AccountInfo{ID: "proxy", Type: interfaces.ProxyAccountTypeApp}
			readCtx := gomock.Cond(func(ctx context.Context) bool {
				account, ok := interfaces.ProxyAccountFromContext(ctx)
				return ctx.Done() == nil && ok && account == proxy
			})
			total := int64(9)
			columns := []interfaces.ColumnInfo{{Name: "id", Type: interfaces.DataType_Integer}}
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(connector, nil)
			gomock.InOrder(
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil),
				cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil),
				base.EXPECT().Connect(gomock.Any()).Return(nil),
				opener.EXPECT().OpenTableRead(readCtx, resource, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (interfaces.QueryPageSession, error) {
						assert.Equal(t, 7, params.Paging.Offset)
						assert.True(t, params.NeedTotal)
						return stream, nil
					}),
				stream.EXPECT().ReadTotal(readCtx).Return(&total, nil),
				stream.EXPECT().ReadPage(readCtx, 1).Return(&interfaces.QueryPage{
					Entries: []map[string]any{{"id": int64(8)}}, Columns: columns, TotalCount: &total, HasMore: true,
				}, nil),
			)
			if scenario == "catalog temporarily unavailable" {
				cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(nil, errors.New("catalog unavailable"))
			}
			reload := cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(&nextCatalog, nil)
			if scenario == "rate limited" {
				reload.Times(2)
				gomock.InOrder(
					cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), &nextCatalog).Return(&nextCatalog, nil),
				)
			}
			if scenario == "credentials temporarily unavailable" {
				reload.Times(2)
				credentialErr := httperrors.NewHTTPError(t.Context(), http.StatusBadRequest, verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted)
				gomock.InOrder(
					cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), &nextCatalog).Return(nil, credentialErr),
				)
			}
			if connectorDisabled {
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true})
			}
			if scenario == "connector entitlement denied" {
				cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Enabled: true, RequiredEdition: "professional"})
			}
			if scenario != "catalog changed" && !connectorDisabled && scenario != "connector entitlement denied" {
				lastRow := map[string]any{"id": int64(9)}
				if scenario == "invalid data after reading" {
					lastRow["payload"] = "not a byte length"
				}
				gomock.InOrder(
					cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(interfaces.ConnectorAvailability{Available: true, Enabled: true}),
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), gomock.Cond(func(snapshot *interfaces.Catalog) bool {
						return snapshot == &nextCatalog
					})).Return(&nextCatalog, nil),
					stream.EXPECT().ReadPage(readCtx, 1).Return(&interfaces.QueryPage{
						Entries: []map[string]any{lastRow}, Columns: columns, TotalCount: &total,
					}, nil),
					stream.EXPECT().Close().Return(nil),
					base.EXPECT().Close(gomock.Any()).Return(nil),
				)
			} else {
				gomock.InOrder(stream.EXPECT().Close().Return(nil), base.EXPECT().Close(gomock.Any()).Return(nil))
			}
			queries := 2
			if scenario != "normal" && scenario != "catalog changed" {
				queries = 3
			}
			rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, queries)
			ctx := interfaces.WithProxyAccount(resourceDataCursorTestContext(t.Context()), proxy)
			firstCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			first, err := rds.QueryWithPaging(firstCtx, resource, &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, Offset: 7}, NeedTotal: true,
				Sort: []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
			})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(8)}}, first.Entries)
			require.NotNil(t, first.Paging.NextCursor)
			assert.Equal(t, new(int64(9)), first.TotalCount)
			assert.Equal(t, columns, first.Columns)
			assert.True(t, first.IsSorted)
			cancel()
			next := &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
			}
			if scenario == "rate limited" {
				release, err := rds.cl.Acquire(query_control.AcquireParams{CatalogID: catalog.ID})
				require.NoError(t, err)
				_, limited := rds.QueryWithPaging(ctx, resource, next)
				release()
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, limited, &httpErr)
				assert.Equal(t, http.StatusTooManyRequests, httpErr.HTTPCode)
			}
			if scenario == "catalog temporarily unavailable" || scenario == "credentials temporarily unavailable" {
				_, unavailable := rds.QueryWithPaging(ctx, resource, next)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, unavailable, &httpErr)
				assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
			}
			if scenario == "connector disabled while rate limited" {
				release, err := rds.cl.Acquire(query_control.AcquireParams{CatalogID: catalog.ID})
				require.NoError(t, err)
				defer release()
			}
			second, err := rds.QueryWithPaging(ctx, resource, next)
			if connectorDisabled || scenario == "connector entitlement denied" {
				assert.Nil(t, second)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				if connectorDisabled {
					assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Connector_Disabled, httpErr.ErrorCode)
				} else {
					assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_Connector_EntitlementDenied, httpErr.ErrorCode)
				}
				_, expired := rds.QueryWithPaging(ctx, resource, next)
				require.ErrorAs(t, expired, &httpErr)
				assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
				return
			}
			if scenario == "catalog changed" {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, httpErr.ErrorCode)
				return
			}
			if scenario == "invalid data after reading" {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
				_, expired := rds.QueryWithPaging(ctx, resource, next)
				require.ErrorAs(t, expired, &httpErr)
				assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": int64(9)}}, second.Entries)
			assert.Equal(t, new(int64(9)), second.TotalCount)
			assert.Equal(t, columns, second.Columns)
			assert.True(t, second.IsSorted)
			assert.Nil(t, second.Paging.NextCursor)
		})
	}
}

type cursorIndexConnector struct {
	*mock_interfaces.MockIndexConnector
	*mock_interfaces.MockIndexReadSessionConnector
}

func TestIndexCursorRetainsReadSession(t *testing.T) {
	for _, tc := range []struct {
		name           string
		category       string
		availability   interfaces.ConnectorAvailability
		catalogChanged bool
		rateLimited    bool
		wantStatus     int
		wantCode       string
	}{
		{
			name:         "source index",
			category:     interfaces.ResourceCategoryIndex,
			availability: interfaces.ConnectorAvailability{Available: true, Enabled: true},
			wantStatus:   http.StatusNotFound,
		},
		{
			name:         "source index connector disabled",
			category:     interfaces.ResourceCategoryIndex,
			availability: interfaces.ConnectorAvailability{Available: true},
			wantStatus:   http.StatusConflict,
			wantCode:     verrors.VegaBackend_Connector_Disabled,
		},
		{
			name:         "source index connector disabled while rate limited",
			category:     interfaces.ResourceCategoryIndex,
			availability: interfaces.ConnectorAvailability{Available: true},
			rateLimited:  true,
			wantStatus:   http.StatusConflict,
			wantCode:     verrors.VegaBackend_Connector_Disabled,
		},
		{
			name:           "source index catalog changed while rate limited",
			category:       interfaces.ResourceCategoryIndex,
			catalogChanged: true,
			rateLimited:    true,
			wantStatus:     http.StatusConflict,
			wantCode:       verrors.VegaBackend_Query_CursorResourceChanged,
		},
		{
			name:         "source index connector entitlement denied",
			category:     interfaces.ResourceCategoryIndex,
			availability: interfaces.ConnectorAvailability{Enabled: true},
			wantStatus:   http.StatusForbidden,
			wantCode:     verrors.VegaBackend_Connector_EntitlementDenied,
		},
		{name: "table index", category: interfaces.ResourceCategoryTable, wantStatus: http.StatusNotFound},
		{name: "dataset index", category: interfaces.ResourceCategoryDataset, wantStatus: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cs := mock_interfaces.NewMockCatalogService(ctrl)
			cf := mock_interfaces.NewMockConnectorFactory(ctrl)
			manager := newResourceDataLocalIndexManagerMock(ctrl)
			stream := mock_interfaces.NewMockQueryPageSession(ctrl)
			rds := &resourceDataService{cs: cs, cf: cf, lim: manager}
			if tc.rateLimited {
				rds.cl = query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
					Enabled: true,
					Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: 1},
				})
			}
			resource := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, CatalogID: "catalog", Enabled: true, Category: tc.category,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
			}
			catalog := &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true, ConnectorType: "opensearch"}
			fromNativeIndex := tc.category == interfaces.ResourceCategoryIndex
			nextCatalog := *catalog
			if tc.catalogChanged {
				nextCatalog.UpdateTime++
			}
			initialCatalog := cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).Return(catalog, nil)
			cs.EXPECT().InternalGetByID(gomock.Any(), catalog.ID, false).After(initialCatalog).Return(&nextCatalog, nil)
			var open *gomock.Call
			if fromNativeIndex {
				cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
				resource.SourceIdentifier = "events"
				base := mock_interfaces.NewMockIndexConnector(ctrl)
				reader := mock_interfaces.NewMockIndexReadSessionConnector(ctrl)
				cf.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", gomock.Any()).
					Return(&cursorIndexConnector{base, reader}, nil)
				base.EXPECT().Connect(gomock.Any()).Return(nil)
				base.EXPECT().Close(gomock.Any()).Return(nil)
				open = reader.EXPECT().OpenIndexRead(gomock.Any(), "events", resource, gomock.Any(), 60*time.Second).Return(stream, nil)
			} else {
				resource.LocalIndexName = "events"
				resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
				open = manager.EXPECT().OpenDocumentRead(gomock.Any(), "events", resource, gomock.Any(), 60*time.Second).Return(stream, nil)
			}
			total := int64(2)
			calls := []any{
				open,
				stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
					Entries: []map[string]any{{"id": int64(1)}}, TotalCount: &total, HasMore: true,
				}, nil),
			}
			if fromNativeIndex && !tc.catalogChanged {
				calls = append(calls, cf.EXPECT().GetConnectorAvailability(catalog.ConnectorType).Return(tc.availability))
				if tc.availability.Available && tc.availability.Enabled {
					calls = append(calls, cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), &nextCatalog).Return(&nextCatalog, nil))
				}
			}
			if tc.wantStatus == http.StatusNotFound {
				calls = append(calls, stream.EXPECT().ReadPage(gomock.Any(), 1).Return(nil, interfaces.ErrQueryPageSessionExpired))
			}
			gomock.InOrder(append(calls, stream.EXPECT().Close().Return(nil))...)
			rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 3)
			ctx := interfaces.WithProxyAccount(resourceDataCursorTestContext(t.Context()), interfaces.AccountInfo{ID: "proxy", Type: "app"})
			first, err := rds.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 60}, NeedTotal: true,
				Sort: []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
			})
			require.NoError(t, err)
			require.NotNil(t, first.Paging.NextCursor)
			assert.Equal(t, new(int64(2)), first.TotalCount)
			next := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor}}
			if tc.rateLimited {
				release, err := rds.cl.Acquire(query_control.AcquireParams{CatalogID: catalog.ID})
				require.NoError(t, err)
				defer release()
			}
			page, err := rds.QueryWithPaging(ctx, resource, next)
			assert.Nil(t, page)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tc.wantStatus, httpErr.HTTPCode)
			if tc.wantCode != "" {
				assert.Equal(t, tc.wantCode, httpErr.ErrorCode)
			}
			_, err = rds.QueryWithPaging(ctx, resource, next)
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusNotFound, httpErr.HTTPCode)
		})
	}
}

func TestDatasetCursorUsesDocumentReadSession(t *testing.T) {
	for _, tc := range []struct {
		name               string
		initialStatus      string
		continuationStatus string
	}{
		{name: "becomes read only", continuationStatus: interfaces.ResourceLocalIndexStatusReadOnly},
		{name: "stale", initialStatus: interfaces.ResourceLocalIndexStatusStale, continuationStatus: interfaces.ResourceLocalIndexStatusStale},
		{name: "unavailable", initialStatus: interfaces.ResourceLocalIndexStatusUnavailable, continuationStatus: interfaces.ResourceLocalIndexStatusUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCS := mock_interfaces.NewMockCatalogService(ctrl)
			manager := newResourceDataLocalIndexManagerMock(ctrl)
			stream := mock_interfaces.NewMockQueryPageSession(ctrl)
			rds := &resourceDataService{cs: mockCS, lim: manager}
			resource := &interfaces.Resource{
				EntityMetadata:   interfaces.EntityMetadata{ID: "dataset-1"},
				Enabled:          true,
				CatalogID:        "catalog-1",
				Category:         interfaces.ResourceCategoryDataset,
				LocalIndexName:   "vega-dataset-index-1",
				LocalIndexStatus: tc.initialStatus,
				SchemaDefinition: []*interfaces.Property{{Name: "id"}},
			}
			params := &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
				Sort:   []*interfaces.SortField{{Field: "id", Direction: "asc"}},
			}
			mockCS.EXPECT().InternalGetByID(gomock.Any(), resource.CatalogID, false).Return(&interfaces.Catalog{
				EntityMetadata: interfaces.EntityMetadata{ID: resource.CatalogID}, Enabled: true,
			}, nil).Times(2)
			gomock.InOrder(
				manager.EXPECT().OpenDocumentRead(gomock.Any(), resource.LocalIndexName, resource, gomock.Any(), gomock.Any()).Return(stream, nil),
				stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": 1}}, HasMore: true}, nil),
				stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": 2}}}, nil),
				stream.EXPECT().Close().Return(nil),
			)

			rds.rs = newQueryResourceServiceMock(ctrl, resource.ID, 2)
			ctx := interfaces.WithProxyAccount(resourceDataCursorTestContext(t.Context()), interfaces.AccountInfo{ID: "proxy", Type: "app"})
			first, err := rds.QueryWithPaging(ctx, resource, params)
			require.NoError(t, err)
			assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, first.QuerySource)
			assert.Equal(t, []map[string]any{{"id": 1}}, first.Entries)
			require.NotNil(t, first.Paging.NextCursor)
			resource.LocalIndexStatus = tc.continuationStatus
			final, err := rds.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
				Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
			})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"id": 2}}, final.Entries)
			assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, final.QuerySource)
			assert.Nil(t, final.Paging.NextCursor)
		})
	}
}

func TestResourceDataServiceQuerySourcePage(t *testing.T) {
	ctrl := gomock.NewController(t)
	catalogs := mock_interfaces.NewMockCatalogService(ctrl)
	manager := newResourceDataLocalIndexManagerMock(ctrl)
	stream := mock_interfaces.NewMockQueryPageSession(ctrl)
	models := mock_interfaces.NewMockModelFactoryService(ctrl)
	service := &resourceDataService{cs: catalogs, lim: manager, mfs: models}
	catalog := &interfaces.Catalog{
		EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, Enabled: true, UpdateTime: 1,
	}
	dataset := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "dataset"}, CatalogID: catalog.ID,
		Category: interfaces.ResourceCategoryDataset, LocalIndexName: "documents",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		IndexConfig:      &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"},
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
			{Name: "state", Type: interfaces.DataType_String},
			{Name: "payload", Type: interfaces.DataType_Json},
			{Name: "title", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
				{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": float64(2)}},
			}},
		},
	}
	prepareParams := func() *interfaces.ResourceDataQueryParams {
		fixed := &interfaces.FilterCondCfg{
			Field: "state", Operation: "==", Value: "active", ValueFrom: interfaces.ValueFrom_Const,
		}
		search := &interfaces.FilterCondCfg{
			Field: "title", Operation: filter_condition.OperationKnnVector, Value: "query text", ValueFrom: interfaces.ValueFrom_Const,
		}
		return &interfaces.ResourceDataQueryParams{
			Paging:        interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
			Sort:          []*interfaces.SortField{{Field: "id", Direction: interfaces.ASC_DIRECTION}},
			FilterCondCfg: search, FixedFilterCondCfg: fixed, NeedTotal: true, OutputFields: []string{"id", "payload"},
		}
	}
	model := &interfaces.SmallModel{ModelID: "model"}
	vector := []float32{0.1, 0.2}
	models.EXPECT().GetModelByID(gomock.Any(), model.ModelID).Return(model, nil)
	models.EXPECT().GetVector(gomock.Any(), model, []string{"query text"}).Return([]*interfaces.VectorResp{{Vector: vector}}, nil)
	params := prepareParams()
	session := &interfaces.CursorSession{CatalogID: catalog.ID, KeepAliveSec: 60, PageLimit: 1}
	firstRows := []map[string]any{{"id": 1, "payload": map[string]any{"active": true}}}
	secondRows := []map[string]any{{"id": 2, "payload": []any{"closed", false}}}
	open := manager.EXPECT().OpenDocumentRead(gomock.Any(), "documents", dataset, gomock.Any(), time.Minute).
		DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource,
			got *interfaces.ResourceDataQueryParams, _ time.Duration) (interfaces.QueryPageSession, error) {
			assert.Equal(t, params.OutputFields, got.OutputFields)
			assert.Equal(t, params.Sort, got.Sort)
			assert.True(t, got.NeedTotal)
			bound, ok := got.FixedActualFilterCond.(*filter_condition.EqualCond)
			require.True(t, ok)
			assert.Equal(t, params.FixedFilterCondCfg, bound.Cfg)
			assert.Equal(t, "state", bound.Lfield.Name)
			combined, ok := got.ActualFilterCond.(*filter_condition.AndCond)
			require.True(t, ok)
			require.Len(t, combined.SubConds, 2)
			assert.Same(t, bound, combined.SubConds[0])
			search := got.FilterCondCfg
			assert.Equal(t, "title_vector", search.Field)
			assert.Equal(t, vector, search.Value)
			return stream, nil
		})
	gomock.InOrder(
		open,
		stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{
			Entries: firstRows, TotalCount: new(int64(2)), HasMore: true,
		}, nil),
		stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: secondRows}, nil),
	)

	first, err := service.QuerySourcePage(t.Context(), dataset, params, session, catalog)
	require.NoError(t, err)
	assert.Equal(t, firstRows, first.Entries)
	assert.Equal(t, new(int64(2)), first.TotalCount)
	assert.Same(t, stream, session.ReadSession)
	assert.True(t, first.HasMore)

	// 续页即使收到原始文本条件，也复用首屏解析后的快照。
	resume := prepareParams()
	second, err := service.QuerySourcePage(t.Context(), dataset, resume, session, catalog)
	require.NoError(t, err)
	assert.Equal(t, secondRows, second.Entries)
	assert.Equal(t, "query text", resume.FilterCondCfg.Value)
	assert.Equal(t, 2, session.PageOffset)
	assert.False(t, second.HasMore)

	catalog.UpdateTime++
	page, err := service.QuerySourcePage(t.Context(), dataset, prepareParams(), session, catalog)
	assert.Nil(t, page)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)
}

func TestResourceDataServiceQuerySourcePageNativeFixedVector(t *testing.T) {
	ctrl := gomock.NewController(t)
	catalogs := mock_interfaces.NewMockCatalogService(ctrl)
	models := mock_interfaces.NewMockModelFactoryService(ctrl)
	factory := mock_interfaces.NewMockConnectorFactory(ctrl)
	connector := mock_interfaces.NewMockIndexConnector(ctrl)
	service := &resourceDataService{cs: catalogs, cf: factory, mfs: models}

	model := &interfaces.SmallModel{ModelID: "embedding-model"}
	field := &interfaces.Property{Name: "similarity", OriginalName: "embedding", Type: interfaces.DataType_Vector}
	source := &interfaces.Resource{
		Category: interfaces.ResourceCategoryIndex, CatalogID: "catalog", SourceIdentifier: "physical-index",
		IndexConfig:      &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: model.ModelID},
		SchemaDefinition: []*interfaces.Property{field},
	}
	fixed := &interfaces.FilterCondCfg{
		Field: field.Name, Operation: filter_condition.OperationKnnVector,
		ValueFrom: interfaces.ValueFrom_Const, Value: "travel guide",
	}
	ctx := t.Context()
	actual, err := filter_condition.NewFilterCondition(ctx, fixed, map[string]*interfaces.Property{field.Name: field})
	require.NoError(t, err)
	params := &interfaces.ResourceDataQueryParams{
		Paging:             interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
		FixedFilterCondCfg: fixed, FixedActualFilterCond: actual,
	}
	vector := []float32{0.1, 0.2}
	rows := []map[string]any{{"similarity": vector}}
	storedConfig := interfaces.ConnectorConfig{"password": "ENC:fixture"}
	executionConfig := interfaces.ConnectorConfig{"password": "fixture"}
	catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch", ConnectorCfg: storedConfig}
	executionCatalog := *catalog
	executionCatalog.ConnectorCfg = executionConfig
	gomock.InOrder(
		catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(&executionCatalog, nil),
		models.EXPECT().GetModelByID(gomock.Any(), model.ModelID).Return(model, nil),
		models.EXPECT().GetVector(gomock.Any(), model, []string{"travel guide"}).
			Return([]*interfaces.VectorResp{{Vector: vector}}, nil),
		factory.EXPECT().CreateConnectorInstance(gomock.Any(), "opensearch", executionConfig).Return(connector, nil),
		connector.EXPECT().Connect(gomock.Any()).Return(nil),
		connector.EXPECT().ExecuteQuery(gomock.Any(), source.SourceIdentifier, source, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, query *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				dsl, err := (&opensearch.OpenSearchConnector{}).ConvertFilterCondition(query.ActualFilterCond, source.SchemaDefinition, nil)
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"knn": map[string]any{
					"embedding": map[string]any{"vector": vector, "k": 10},
				}}, dsl)
				return &interfaces.ResourceDataQueryResult{Entries: rows}, nil
			}),
		connector.EXPECT().Close(gomock.Any()).Return(nil),
	)
	result, err := service.QuerySourcePage(ctx, source, params, nil, catalog)
	require.NoError(t, err)
	assert.Equal(t, rows, result.Entries)
	assert.Equal(t, "ENC:fixture", catalog.ConnectorCfg["password"])
}

func TestResourceDataServiceQuerySourcePageNativeFixedVectorErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modelID string
	}{
		{name: "missing model configuration"},
		{name: "model service failure", modelID: "embedding-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			models := mock_interfaces.NewMockModelFactoryService(ctrl)
			factory := mock_interfaces.NewMockConnectorFactory(ctrl)
			service := &resourceDataService{cs: catalogs, cf: factory, mfs: models}
			field := &interfaces.Property{Name: "similarity", OriginalName: "embedding", Type: interfaces.DataType_Vector}
			source := &interfaces.Resource{
				Category: interfaces.ResourceCategoryIndex, CatalogID: "catalog", SourceIdentifier: "physical-index",
				IndexConfig:      &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: tc.modelID},
				SchemaDefinition: []*interfaces.Property{field},
			}
			fixed := &interfaces.FilterCondCfg{
				Field: field.Name, Operation: filter_condition.OperationKnnVector,
				ValueFrom: interfaces.ValueFrom_Const, Value: "travel guide",
			}
			params := &interfaces.ResourceDataQueryParams{
				Paging:             interfaces.PagingRequest{Mode: interfaces.PagingModeSingle, Limit: 1},
				FixedFilterCondCfg: fixed,
			}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "opensearch"}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			if tc.modelID != "" {
				models.EXPECT().GetModelByID(gomock.Any(), tc.modelID).Return(nil, errors.New("private model endpoint unavailable"))
			}

			result, err := service.QuerySourcePage(t.Context(), source, params, nil, catalog)
			require.Error(t, err)
			assert.Nil(t, result)
			if tc.modelID == "" {
				var stored *interfaces.StoredConditionBuildError
				require.ErrorAs(t, err, &stored)
				var cause *interfaces.ConditionBuildError
				assert.ErrorAs(t, stored.Cause, &cause)
			} else {
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusInternalServerError, failure.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_Resource_InternalError, failure.ErrorCode)
				assert.NotContains(t, failure.Error(), "private model endpoint")
			}
		})
	}
}

func TestQuerySourcePageCredentialFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  *httperrors.HTTPError
		status int
	}{
		{"invalid stored credentials", httperrors.NewHTTPError(t.Context(), http.StatusBadRequest,
			verrors.VegaBackend_Catalog_InvalidParameter_SensitiveFieldNotEncrypted), http.StatusInternalServerError},
		{"unavailable table connector", httperrors.NewHTTPError(t.Context(), http.StatusServiceUnavailable,
			verrors.VegaBackend_Resource_InternalError), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
			service := &resourceDataService{cs: catalogs, cf: connectors}
			catalog := &interfaces.Catalog{ID: "catalog", Enabled: true, ConnectorType: "mysql"}
			source := &interfaces.Resource{CatalogID: catalog.ID, Category: interfaces.ResourceCategoryTable}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).
				Return(nil, tc.cause.WithErrorDetails("private credential diagnostic"))

			page, err := service.QuerySourcePage(t.Context(), source, &interfaces.ResourceDataQueryParams{}, nil, catalog)
			assert.Nil(t, page)
			var failure *httperrors.HTTPError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.status, failure.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Resource_InternalError, failure.ErrorCode)
			assert.NotContains(t, failure.ErrorDetails, "private credential diagnostic")
		})
	}
}

func TestPrepareSourceSort(t *testing.T) {
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{
		{Name: "id"},
		{Name: "field_score", OriginalName: interfaces.FieldScore},
	}}
	id := &interfaces.SortField{Field: "id", Direction: interfaces.ASC_DIRECTION}
	score := &interfaces.SortField{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}
	businessScore := &interfaces.SortField{Field: "field_score", Direction: interfaces.DESC_DIRECTION}
	alias := &interfaces.SortField{Field: "total", Direction: interfaces.DESC_DIRECTION}
	value := &interfaces.SortField{Field: "__value", Direction: interfaces.DESC_DIRECTION}

	t.Run("keeps business sorting without changing requested sort", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{businessScore, score, id}}
		prepared, err := prepareSourceSort(resource, params)
		require.NoError(t, err)
		assert.Equal(t, []*interfaces.SortField{businessScore, id}, prepared.Sort)
		assert.Equal(t, []*interfaces.SortField{businessScore, score, id}, params.Sort)
	})

	t.Run("keeps a published legacy score field", func(t *testing.T) {
		legacy := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: interfaces.FieldScore}}}
		params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{score}}
		prepared, err := prepareSourceSort(legacy, params)
		require.NoError(t, err)
		assert.Equal(t, params.Sort, prepared.Sort)
	})

	t.Run("keeps aggregation alias, value reference and group key", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "total"},
			GroupBy:     []*interfaces.GroupByItem{{Property: "id"}},
			Sort:        []*interfaces.SortField{alias, value, id},
		}
		prepared, err := prepareSourceSort(resource, params)
		require.NoError(t, err)
		assert.Equal(t, params.Sort, prepared.Sort)
	})

	t.Run("only a detail query ignores an unpublished system score", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Having: &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0},
			Sort:   []*interfaces.SortField{score},
		}
		prepared, err := prepareSourceSort(resource, params)
		assert.Nil(t, prepared)
		assert.ErrorContains(t, err, `"_score"`)
	})

	t.Run("keeps implicit count ordering", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			GroupBy: []*interfaces.GroupByItem{{Property: "id"}},
			Having:  &interfaces.HavingClause{Field: "count(*)", Operation: ">", Value: 0},
			Sort:    []*interfaces.SortField{value},
		}
		prepared, err := prepareSourceSort(resource, params)
		require.NoError(t, err)
		assert.Equal(t, []*interfaces.SortField{value}, prepared.Sort)
	})

	t.Run("keeps native index metadata sort fields", func(t *testing.T) {
		index := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex}
		documentID := &interfaces.SortField{Field: interfaces.FieldID, Direction: interfaces.ASC_DIRECTION}
		params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{score, documentID}}
		prepared, err := prepareSourceSort(index, params)
		require.NoError(t, err)
		assert.Equal(t, []*interfaces.SortField{score, documentID}, prepared.Sort)
	})
}

func assertCatalogDisabledError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)

	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Catalog_IsDisabled, httpErr.ErrorCode)
}

// TestQueryClassifiesUnsupportedOperations 覆盖两个之前被抹平的分型点。
//
// 之前的形态是：executeSourceQuery 里判出的 400 被 query() 无条件重包成 500，而 fileset
// 分支根本没做判断——两处加起来，anyshare / mariadb 那几个连接器返回
// UnsupportedOperationError 的改动一点行为变化都没有，调用方拿到的仍是
// 「数据资源内部错误」，ontology-query 继续判成依赖故障。
type codedQueryError struct{ code int }

func (e *codedQueryError) Error() string { return "source database error" }
func (e *codedQueryError) Code() int     { return e.code }

func TestQueryClassifiesUnsupportedOperations(t *testing.T) {
	t.Run("temporal errors stay typed internally and become HTTP 400 publicly", func(t *testing.T) {
		for _, category := range []string{interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryTable} {
			for _, mode := range []interfaces.PagingMode{"internal", interfaces.PagingModeSingle, interfaces.PagingModeCursor} {
				for _, stored := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/mode=%s/stored=%v", category, mode, stored), func(t *testing.T) {
						ctrl := gomock.NewController(t)
						catalogs := mock_interfaces.NewMockCatalogService(ctrl)
						resources := mock_interfaces.NewMockResourceService(ctrl)
						resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, CatalogID: "catalog", Category: category, SourceIdentifier: "index",
							SchemaDefinition: []*interfaces.Property{{Name: "created", Type: interfaces.DataType_Datetime}}}
						catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "index"}
						if mode != "internal" {
							catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(catalog, nil)
						}
						if category == interfaces.ResourceCategoryIndex {
							catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
						}
						temporal := interfaces.NewTemporalRangeError("created", "date_nanos", 2147483647, "day")
						var cause error = temporal
						if stored {
							cause = interfaces.NewStoredConditionBuildError(cause)
						}
						wrapped := fmt.Errorf("private source: %w", cause)
						service := &resourceDataService{cs: catalogs, rs: resources}
						if category == interfaces.ResourceCategoryIndex {
							connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
							index := mock_interfaces.NewMockIndexConnector(ctrl)
							connectors.EXPECT().CreateConnectorInstance(gomock.Any(), "index", gomock.Any()).Return(index, nil)
							index.EXPECT().Connect(gomock.Any()).Return(nil)
							index.EXPECT().Close(gomock.Any()).Return(nil)
							index.EXPECT().ExecuteQuery(gomock.Any(), "index", resource, gomock.Any()).Return(nil, wrapped)
							service.cf = connectors
						} else {
							index := newResourceDataLocalIndexManagerMock(ctrl)
							resource.LocalIndexName = "index"
							resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
							if mode == interfaces.PagingModeCursor {
								index.EXPECT().OpenDocumentRead(gomock.Any(), "index", resource, gomock.Any(), gomock.Any()).Return(nil, wrapped)
							} else {
								index.EXPECT().ListDocuments(gomock.Any(), "index", resource, gomock.Any()).Return(nil, wrapped)
							}
							service.lim = index
						}
						params := &interfaces.ResourceDataQueryParams{}
						if mode != "internal" {
							params.Paging = interfaces.PagingRequest{Mode: mode, Limit: 1}
							params.Sort = []*interfaces.SortField{{Field: "created", Direction: "asc"}}
							resources.EXPECT().CheckResourcePermission(gomock.Any(), "resource", interfaces.OPERATION_TYPE_QUERY_DATA).Return(nil)
							result, err := service.QueryWithPaging(resourceDataCursorTestContext(t.Context()), resource, params)
							assert.Nil(t, result)
							var httpErr *httperrors.HTTPError
							require.ErrorAs(t, err, &httpErr)
							assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
							assert.Equal(t, verrors.VegaBackend_Resource_QueryTimeOutOfRange, httpErr.ErrorCode)
							assert.Equal(t, "created", httpErr.Metadata["field"])
							assert.NotContains(t, httpErr.Error(), "private source")
							return
						}
						page, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
						var rows []map[string]any
						var total *int64
						if page != nil {
							rows = page.Entries
							total = page.TotalCount
						}
						assert.Nil(t, rows)
						assert.Zero(t, total)
						var got *interfaces.TemporalRangeError
						require.ErrorAs(t, err, &got)
						assert.Same(t, temporal, got)
						var fixed *interfaces.StoredConditionBuildError
						assert.Equal(t, stored, errors.As(err, &fixed))
					})
				}
			}
		}
	})

	t.Run("cursor continuation uses its cached source channel for error mapping", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		connectors := mock_interfaces.NewMockConnectorFactory(ctrl)
		connector := mock_interfaces.NewMockTableConnector(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "mapper-cursor-table"}, CatalogID: "catalog", Enabled: true, Category: interfaces.ResourceCategoryTable,
			LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}}}
		expectSourceCatalog(catalogs, "catalog", &interfaces.Catalog{Enabled: true}, 2)
		connectors.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(connector, nil).Times(2)
		connector.EXPECT().Connect(gomock.Any()).Return(nil).Times(2)
		connector.EXPECT().Close(gomock.Any()).Return(nil).Times(2)
		gomock.InOrder(
			connector.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}, {"id": 2}}}, nil),
			connector.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).DoAndReturn(
				func(_ context.Context, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					require.NotNil(t, actual.IgnoreLocalIndex)
					assert.True(t, *actual.IgnoreLocalIndex)
					return nil, interfaces.NewConditionBuildError("invalid source query condition")
				}),
		)
		service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, resource.ID, 2), cs: catalogs, cf: connectors}
		ctx := interfaces.WithProxyAccount(context.WithValue(t.Context(), interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{ID: "mapper-cursor-owner"}), interfaces.AccountInfo{ID: "proxy", Type: "app"})
		ignore := true
		first, err := service.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
			IgnoreLocalIndex: &ignore, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
			Sort: []*interfaces.SortField{{Field: "id", Direction: "asc"}},
		})
		require.NoError(t, err)
		require.NotNil(t, first)
		require.NotNil(t, first.Paging.NextCursor)
		result, err := service.QueryWithPaging(ctx, resource, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Cursor: *first.Paging.NextCursor},
		})
		assert.Nil(t, result)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
	})
	newResource := func(category string) *interfaces.Resource {
		return &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Category: category, Enabled: true,
			SchemaDefinition: []*interfaces.Property{{Name: "name", Type: interfaces.DataType_String}},
		}
	}
	unsupported := interfaces.NewUnsupportedOperationError("regex", fmt.Errorf("the sql query channel does not support this operation"))

	t.Run("table connector unknown column becomes HTTP 400 without driver details", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryTable)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true, ConnectorType: "mariadb"}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), "mariadb", gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
			Return(nil, fmt.Errorf("execute source query: %w", interfaces.NewSourceQueryInvalidParameterError(
				interfaces.SourceQueryInvalidParameterUnknownColumn, errors.New("private driver column details"))))

		result, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		assert.Nil(t, result)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
		assert.NotContains(t, httpErr.Error(), "private driver column details")
	})

	t.Run("connector source permission error becomes HTTP 403", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryTable)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true, ConnectorType: "mariadb"}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), "mariadb", gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
			Return(nil, fmt.Errorf("execute source query: %w", interfaces.NewSourceReadForbiddenError(errors.New("source database error"))))

		result, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		assert.Nil(t, result)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_SourceReadForbidden, httpErr.ErrorCode)
		assert.NotContains(t, httpErr.Error(), "source database error")
	})

	t.Run("index connector source permission error becomes HTTP 403", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockIndexConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryIndex)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource.SourceIdentifier, resource, gomock.Any()).
			Return(nil, interfaces.NewSourceReadForbiddenError(errors.New("source database error")))

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_SourceReadForbidden, httpErr.ErrorCode)
	})

	t.Run("index condition build error becomes HTTP 400", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockIndexConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryIndex)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}
		cause := fmt.Errorf("failed to build filter query: %w", interfaces.NewConditionBuildError("text field body has no keyword feature"))

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource.SourceIdentifier, resource, gomock.Any()).Return(nil, cause)

		result, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		assert.Nil(t, result)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
		assert.Contains(t, httpErr.Error(), "text field body has no keyword feature")
	})

	t.Run("fileset connector source permission error becomes HTTP 403", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockFilesetConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryFileset)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
			Return(nil, interfaces.NewSourceReadForbiddenError(errors.New("source database error")))

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusForbidden, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_SourceReadForbidden, httpErr.ErrorCode)
	})

	t.Run("raw driver code is not classified by the service", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryTable)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true, ConnectorType: "test-table"}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), "test-table", gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(nil, &codedQueryError{258})

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	})

	t.Run("表分支的 400 不再被上层压成 500", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryTable)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).Return(nil, unsupported)

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		assertUnsupportedOperationHTTPError(t, err)
	})

	t.Run("fileset 分支也要分型", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockFilesetConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryFileset)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
			Return(nil, interfaces.NewUnsupportedOperationError("regex", fmt.Errorf("the fileset query channel does not support this operation")))

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		assertUnsupportedOperationHTTPError(t, err)
	})

	t.Run("真正的下游故障仍然是 500", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCS := mock_interfaces.NewMockCatalogService(ctrl)
		mockCF := mock_interfaces.NewMockConnectorFactory(ctrl)
		mockConn := mock_interfaces.NewMockTableConnector(ctrl)
		resource := newResource(interfaces.ResourceCategoryTable)
		resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
		rds := &resourceDataService{rs: resources, cs: mockCS, cf: mockCF}

		expectSourceCatalog(mockCS, "catalog-1", &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Enabled: true}, 1)
		mockCF.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(mockConn, nil)
		mockConn.EXPECT().Connect(gomock.Any()).Return(nil)
		mockConn.EXPECT().Close(gomock.Any()).Return(nil)
		mockConn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).
			Return(nil, errors.New("connection reset by peer"))

		_, err := rds.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, &interfaces.ResourceDataQueryParams{})
		var httpErr *httperrors.HTTPError
		require.True(t, errors.As(err, &httpErr), "want an HTTPError, got %v", err)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
	})
}

func assertUnsupportedOperationHTTPError(t *testing.T, err error) {
	t.Helper()
	var httpErr *httperrors.HTTPError
	require.True(t, errors.As(err, &httpErr), "want an HTTPError, got %v", err)
	assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode,
		"算子不支持是请求侧问题：包成 500 会让 ontology-query 判成依赖故障")
	assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
}

func TestResourceDataServiceQueryRejectsUnavailableIndexFields(t *testing.T) {
	for _, fieldType := range []string{interfaces.DataType_Json, interfaces.DataType_Binary, interfaces.DataType_Other} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stored=%v", fieldType, stored), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				cs := mock_interfaces.NewMockCatalogService(ctrl)
				lim := newResourceDataLocalIndexManagerMock(ctrl)
				catalog := &interfaces.Catalog{Enabled: true}
				service := &resourceDataService{cs: cs, lim: lim}
				resource := tableResource("index")
				resource.CatalogID = "catalog-1"
				resource.SchemaDefinition = []*interfaces.Property{{Name: "payload", Type: fieldType}}
				cfg := &interfaces.FilterCondCfg{Field: "payload", Operation: "exist"}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
				if stored {
					params.FilterCondCfg = nil
					params.FixedFilterCondCfg = cfg
				}
				rowsResult, err := service.QuerySourcePage(context.Background(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if rowsResult != nil {
					rows = rowsResult.Entries
					total = rowsResult.TotalCount
				}
				require.Nil(t, rows)
				assert.Zero(t, total)
				if stored {
					var storedErr *interfaces.StoredConditionBuildError
					require.ErrorAs(t, err, &storedErr)
					require.NotNil(t, storedErr.Cause)
					// 本地索引查询 schema 不含此类字段，但资源声明了它：报不可过滤而非字段不存在（#3365）。
					assert.Contains(t, storedErr.Cause.Error(), `"payload" is not filterable`)
					return
				}
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				if !stored {
					assert.Contains(t, httpErr.ErrorDetails, `"payload" is not filterable`)
				}
			})
		}
	}
}

func TestResourceDataServiceQueryLargeInteger(t *testing.T) {
	t.Run("large integer source ranges reach connector", func(t *testing.T) {
		for _, op := range []string{"range", "out_range", "between"} {
			ctrl := gomock.NewController(t)
			cs := mock_interfaces.NewMockCatalogService(ctrl)
			cf := mock_interfaces.NewMockConnectorFactory(ctrl)
			conn := mock_interfaces.NewMockTableConnector(ctrl)
			service := &resourceDataService{cs: cs, cf: cf}
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "large-resource"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
				LocalIndexName: "index", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				SchemaDefinition: []*interfaces.Property{{Name: "wide", Type: interfaces.DataType_LargeInteger, OriginalType: "LARGEINT"}}}
			ignore := true
			bounds := []any{"-170141183460469231731687303715884105728", "170141183460469231731687303715884105727"}
			params := &interfaces.ResourceDataQueryParams{IgnoreLocalIndex: &ignore, NeedTotal: true,
				FilterCondCfg: &interfaces.FilterCondCfg{Field: "wide", Operation: op, Value: bounds}}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "test-table"}
			cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), "test-table", gomock.Any()).Return(conn, nil)
			conn.EXPECT().Connect(gomock.Any()).Return(nil)
			conn.EXPECT().Close(gomock.Any()).Return(nil)
			conn.EXPECT().ExecuteQuery(gomock.Any(), resource, params).DoAndReturn(func(_ context.Context, _ *interfaces.Resource, prepared *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				require.NotNil(t, prepared.ActualFilterCond)
				assert.Equal(t, op, prepared.ActualFilterCond.GetOperation())
				assert.Equal(t, bounds, prepared.FilterCondCfg.Value)
				return &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"wide": bounds[1]}}, TotalCount: new(int64(1))}, nil
			})
			rowsResult, err := service.QuerySourcePage(context.Background(), resource, params, nil, catalog)
			var rows []map[string]any
			var total *int64
			if rowsResult != nil {
				rows = rowsResult.Entries
				total = rowsResult.TotalCount
			}
			require.NoError(t, err)
			assert.Equal(t, new(int64(1)), total)
			assert.Equal(t, bounds[1], rows[0]["wide"])
		}
	})
	for _, fieldType := range []string{interfaces.DataType_LargeInteger, interfaces.DataType_String} {
		for _, indexed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s indexed=%v", fieldType, indexed), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				cs := mock_interfaces.NewMockCatalogService(ctrl)
				cf := mock_interfaces.NewMockConnectorFactory(ctrl)
				lim := newResourceDataLocalIndexManagerMock(ctrl)
				service := &resourceDataService{cs: cs, cf: cf, lim: lim}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "wide", Type: fieldType, OriginalType: "VARCHAR", Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword}}}, {Name: "payload", Type: interfaces.DataType_Json}}}
				if fieldType == interfaces.DataType_LargeInteger {
					resource.SchemaDefinition[0].OriginalType = "LARGEINT"
				}
				if indexed {
					resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
					resource.LocalIndexName = "test-index"
				}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "wide", Operation: "eq", ValueFrom: "const", Value: "+00100"}}
				wantValue := "+00100"
				wantRows := []map[string]any{{"wide": "100", "payload": map[string]any{"id": json.Number("9007199254740993")}}}
				catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "test-table"}
				check := func(prepared *interfaces.ResourceDataQueryParams) {
					assert.Equal(t, wantValue, prepared.FilterCondCfg.Value)
					actual, ok := prepared.ActualFilterCond.(*filter_condition.EqualCond)
					require.True(t, ok)
					assert.Equal(t, wantValue, actual.Value)
					if fieldType == interfaces.DataType_LargeInteger && !indexed {
						assert.Equal(t, interfaces.DataType_LargeInteger, actual.Lfield.Type)
					} else {
						assert.Equal(t, interfaces.DataType_String, actual.Lfield.Type)
					}
				}
				if indexed {
					lim.EXPECT().ListDocuments(gomock.Any(), resource.LocalIndexName, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ *interfaces.Resource, prepared *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						var resultSearchAfter3 []any

						check(prepared)
						resultSearchAfter3 = []any{"100"}
						return &interfaces.ResourceDataQueryResult{Entries: wantRows, TotalCount: new(int64(1)), SearchAfter: resultSearchAfter3}, nil
					})
				} else {
					conn := mock_interfaces.NewMockTableConnector(ctrl)
					cs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
					cf.EXPECT().CreateConnectorInstance(gomock.Any(), "test-table", gomock.Any()).Return(conn, nil)
					conn.EXPECT().Connect(gomock.Any()).Return(nil)
					conn.EXPECT().Close(gomock.Any()).Return(nil)
					conn.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *interfaces.Resource, prepared *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
						check(prepared)
						return &interfaces.ResourceDataQueryResult{Entries: wantRows, TotalCount: new(int64(1))}, nil
					})
				}
				rowsResult19, err := service.QuerySourcePage(context.Background(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if rowsResult19 != nil {
					rows = rowsResult19.Entries
					total = rowsResult19.TotalCount
				}
				require.NoError(t, err)
				assert.Equal(t, new(int64(1)), total)
				assert.Equal(t, wantRows, rows)
				if fieldType == interfaces.DataType_LargeInteger {
					assert.Equal(t, "+00100", params.FilterCondCfg.Value)
				}
				if indexed {
					assert.Equal(t, []any{"100"}, rowsResult19.SearchAfter)
					assert.Empty(t, params.SearchAfter)
				}
			})
		}
	}
	t.Run("JSON content queries never execute", func(t *testing.T) {
		for _, cfg := range []*interfaces.FilterCondCfg{
			{Field: "payload.id", Operation: "eq", ValueFrom: "const", Value: "1"},
		} {
			ctrl := gomock.NewController(t)
			cs := mock_interfaces.NewMockCatalogService(ctrl)
			service := &resourceDataService{cs: cs, cf: mock_interfaces.NewMockConnectorFactory(ctrl), lim: newResourceDataLocalIndexManagerMock(ctrl)}
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "test-index", SchemaDefinition: []*interfaces.Property{{Name: "wide", Type: interfaces.DataType_LargeInteger, OriginalType: "LARGEINT"}, {Name: "payload", Type: interfaces.DataType_Json}}}
			catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "test-table"}
			rowsResult20, err := service.QuerySourcePage(context.Background(), resource, &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}, nil, catalog)
			var rows []map[string]any
			var total *int64
			if rowsResult20 != nil {
				rows = rowsResult20.Entries
				total = rowsResult20.TotalCount
			}
			assert.Nil(t, rows)
			assert.Zero(t, total)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		}
	})
}

func TestResourceDataServiceQueryJSON(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stored=%v", category, stored), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				cs := mock_interfaces.NewMockCatalogService(ctrl)
				service := &resourceDataService{cs: cs, cf: mock_interfaces.NewMockConnectorFactory(ctrl), lim: newResourceDataLocalIndexManagerMock(ctrl)}
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource-1"}, CatalogID: "catalog-1", Category: category, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "test-index", SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json}}}
				catalog := &interfaces.Catalog{Enabled: true, ConnectorType: "postgresql"}
				cfg := &interfaces.FilterCondCfg{Field: "payload.id", Operation: "eq", ValueFrom: "const", Value: "1"}
				params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
				if stored {
					params.FilterCondCfg = nil
					params.FixedFilterCondCfg = cfg
				}
				rowsResult, err := service.QuerySourcePage(context.Background(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if rowsResult != nil {
					rows = rowsResult.Entries
					total = rowsResult.TotalCount
				}
				assert.Nil(t, rows)
				assert.Zero(t, total)
				if stored {
					var storedErr *interfaces.StoredConditionBuildError
					require.ErrorAs(t, err, &storedErr)
					require.NotNil(t, storedErr.Cause)
					assert.Contains(t, storedErr.Cause.Error(), "not found")
					return
				}
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			})
		}
	}
}

func TestNormalizeBinaryQueryValuesPreservesUnavailable(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "blob", Type: interfaces.DataType_Binary}}}
	for _, mode := range []string{interfaces.BinaryModeMetadata, interfaces.BinaryModeContent} {
		t.Run(mode, func(t *testing.T) {
			unavailable := interfaces.ResourceValue{Mode: interfaces.ResourceValueModeUnavailable, Reason: interfaces.ResourceValueReasonNotRequested}
			entries := []map[string]any{{"blob": unavailable}, {"blob": nil}, {}}
			got, err := normalizeBinaryQueryValues(entries, resource, &interfaces.ResourceDataQueryParams{BinaryMode: &mode})
			require.NoError(t, err)
			assert.Equal(t, unavailable, got[0]["blob"])
			assert.Contains(t, got[1], "blob")
			assert.Nil(t, got[1]["blob"])
			assert.NotContains(t, got[2], "blob")
		})
	}
}

func TestResourceDataServiceQuerySourcePageVectorDimensions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		value      any
		downstream error
		status     int
	}{
		{"raw mismatch", []any{0.1, 0.2, 0.3}, nil, 400},
		{"matching raw vector", make([]float32, 1024), nil, 0},
		{"text vector", "query text", nil, 0},
		{"backend outage", make([]float32, 1024), errors.New("backend unavailable"), 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			index := newResourceDataLocalIndexManagerMock(ctrl)
			models := mock_interfaces.NewMockModelFactoryService(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": float64(1024)}}}}}}
			field := "title_vector"
			if _, text := tc.value.(string); text {
				field = "title"
				model := &interfaces.SmallModel{ModelID: "model"}
				models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
				models.EXPECT().GetVector(gomock.Any(), model, []string{"query text"}).Return([]*interfaces.VectorResp{{Vector: make([]float32, 1024)}}, nil)
			}
			cfg := &interfaces.FilterCondCfg{Field: field, Operation: filter_condition.OperationKnnVector, ValueFrom: interfaces.ValueFrom_Const, Value: tc.value}
			params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, Enabled: true}, nil)
			if tc.name != "raw mismatch" {
				index.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).Return(&interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"title": "example"}}, TotalCount: new(int64(1))}, tc.downstream)
			}
			resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
			service := &resourceDataService{rs: resources, cs: catalogs, lim: index, mfs: models}
			result, err := service.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, params)
			if tc.status == 0 {
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Nil(t, result.TotalCount)
				require.Len(t, result.Entries, 1)
				assert.Equal(t, "title_vector", cfg.Field)
				return
			}
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tc.status, httpErr.HTTPCode)
			assert.Nil(t, result)
			if tc.status == 400 {
				assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
				assert.Contains(t, httpErr.ErrorDetails, "3")
				assert.Contains(t, httpErr.ErrorDetails, "1024")
			}
		})
	}
}

func TestResourceDataServiceQuerySourcePageLegacyVectorDimensions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		text           bool
		backendFailure bool
	}{
		{"raw success", false, false}, {"text success", true, false},
		{"raw dimension failure", false, true}, {"model dimension failure", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			index := newResourceDataLocalIndexManagerMock(ctrl)
			models := mock_interfaces.NewMockModelFactoryService(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "resource"}, Enabled: true, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "title", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}}}}}
			cfg := &interfaces.FilterCondCfg{Field: "title_vector", Operation: filter_condition.OperationKnnVector, ValueFrom: interfaces.ValueFrom_Const, Value: make([]float32, 3)}
			if tc.text {
				cfg.Field = "title"
				cfg.Value = "query text"
				model := &interfaces.SmallModel{ModelID: "model"}
				models.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil)
				models.EXPECT().GetVector(gomock.Any(), model, []string{"query text"}).Return([]*interfaces.VectorResp{{Vector: make([]float32, 3)}}, nil)
			}
			params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
			catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog"}, Enabled: true}, nil)
			var backendErr error
			expectedRows := []map[string]any{{"title": "example"}}
			if tc.backendFailure {
				backendErr = errors.New("search failed: [400 Bad Request] Query vector has invalid dimension: 3. Dimension should be: 1024")
			}
			index.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).Return(&interfaces.ResourceDataQueryResult{Entries: expectedRows, TotalCount: new(int64(1))}, backendErr)
			resources := newQueryResourceServiceMock(ctrl, resource.ID, 1)
			service := &resourceDataService{rs: resources, cs: catalogs, lim: index, mfs: models}
			result, err := service.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, params)
			if !tc.backendFailure {
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, expectedRows, result.Entries)
				require.NotNil(t, result)
				assert.Nil(t, result.TotalCount)
				return
			}
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Resource_InternalError, httpErr.ErrorCode)
			assert.Nil(t, result)
		})
	}
}

func TestQuerySourcePageTemporalConfigurationErrors(t *testing.T) {
	if !testutil.RunInTimeZone(t, "invalid/zone") {
		return
	}
	for _, stored := range []bool{false, true} {
		ctrl := gomock.NewController(t)
		catalogs := mock_interfaces.NewMockCatalogService(ctrl)
		catalog := &interfaces.Catalog{Enabled: true}
		catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
		svc := &resourceDataService{cs: catalogs}
		field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
		source := &interfaces.Resource{CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{field}}
		cfg := &interfaces.FilterCondCfg{Field: "created", Operation: ">=", Value: "2026-10-19 00:00:00"}
		params := &interfaces.ResourceDataQueryParams{FilterCondCfg: cfg}
		if stored {
			params.FilterCondCfg = nil
			params.FixedFilterCondCfg = cfg
		}
		rowsResult, err := svc.QuerySourcePage(context.Background(), source, params, nil, catalog)
		var rows []map[string]any
		var total *int64
		if rowsResult != nil {
			rows = rowsResult.Entries
			total = rowsResult.TotalCount
		}
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusInternalServerError, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Resource_InternalError, httpErr.ErrorCode)
		assert.Nil(t, rows)
		assert.Zero(t, total)
	}
}

func TestQuerySourcePageRejectsInvalidTemporalValues(t *testing.T) {
	const value = "2026-10-19T00:00:00.1234567890Z"
	for _, tc := range []struct {
		name, fieldType string
		params          *interfaces.ResourceDataQueryParams
	}{
		{"timestamp filter precision", interfaces.DataType_Timestamp, &interfaces.ResourceDataQueryParams{FilterCondCfg: &interfaces.FilterCondCfg{Field: "created", Operation: ">=", Value: value}}},
		{"time filter precision", interfaces.DataType_Time, &interfaces.ResourceDataQueryParams{
			FilterCondCfg: &interfaces.FilterCondCfg{Field: "created", Operation: ">=", Value: "09:30:00.1234567890"},
		}},
		{"timestamp HAVING precision", interfaces.DataType_Timestamp, &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "max"},
			Having:      &interfaces.HavingClause{Field: "__value", Operation: ">=", Value: value},
		}},
		{"invalid calendar date", interfaces.DataType_Date, &interfaces.ResourceDataQueryParams{
			FilterCondCfg: &interfaces.FilterCondCfg{Field: "created", Operation: ">=", Value: "2025-02-29"},
		}},
		{"invalid calendar datetime", interfaces.DataType_Datetime, &interfaces.ResourceDataQueryParams{
			FilterCondCfg: &interfaces.FilterCondCfg{Field: "created", Operation: ">=", Value: "2025-02-29T12:00:00"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalogs := mock_interfaces.NewMockCatalogService(gomock.NewController(t))
			catalog := &interfaces.Catalog{Enabled: true}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			svc := &resourceDataService{cs: catalogs}
			source := &interfaces.Resource{CatalogID: "catalog", Category: interfaces.ResourceCategoryTable,
				SchemaDefinition: []*interfaces.Property{{Name: "created", Type: tc.fieldType}}}
			result, err := svc.QuerySourcePage(t.Context(), source, tc.params, nil, catalog)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Nil(t, result)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Resource_InvalidParameter, httpErr.ErrorCode)
			assert.Equal(t, interfaces.TemporalFormatErrorReason, httpErr.Metadata["reason"])
			assert.NotContains(t, httpErr.ErrorDetails, "or now")
			if tc.fieldType == interfaces.DataType_Date || tc.fieldType == interfaces.DataType_Datetime {
				assert.Contains(t, httpErr.ErrorDetails, "created")
			}
		})
	}
}

func TestQuerySourcePageHavingTemporalErrors(t *testing.T) {
	for _, tc := range []struct {
		name, zone string
		value      any
		status     int
	}{
		{"invalid calendar date", "UTC", "2026-02-30", http.StatusBadRequest},
		{"invalid array element", "UTC", []any{"2026-10-19T00:00:00Z", "bad"}, http.StatusBadRequest},
		{"server timezone", "invalid/zone", "2026-10-19 00:00:00", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, tc.zone) {
				return
			}
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			catalog := &interfaces.Catalog{Enabled: true}
			catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil)
			svc := &resourceDataService{cs: catalogs}
			field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
			source := &interfaces.Resource{CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{field}}
			params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "max"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: tc.value}}
			rowsResult, err := svc.QuerySourcePage(context.Background(), source, params, nil, catalog)
			var rows []map[string]any
			var total *int64
			if rowsResult != nil {
				rows = rowsResult.Entries
				total = rowsResult.TotalCount
			}
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tc.status, httpErr.HTTPCode)
			assert.Nil(t, rows)
			assert.Zero(t, total)
		})
	}
}

func TestResourceDataServiceQuerySourcePageKeywordLimit(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored=%v", stored), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			index := newResourceDataLocalIndexManagerMock(ctrl)
			catalog := &interfaces.Catalog{Enabled: true}
			if !stored {
				catalogs.EXPECT().InternalGetByID(gomock.Any(), "catalog", false).Return(catalog, nil)
			}
			resource := &interfaces.Resource{Enabled: true, CatalogID: "catalog", Category: interfaces.ResourceCategoryTable, LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable, LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "status", Type: interfaces.DataType_String}}}
			params := &interfaces.ResourceDataQueryParams{}
			var cause error = interfaces.NewKeywordLimitError("status", 256)
			if stored {
				cause = interfaces.NewStoredConditionBuildError(cause)
			}
			index.EXPECT().ListDocuments(gomock.Any(), "index", resource, params).Return(nil, fmt.Errorf("build: %w", cause))
			service := &resourceDataService{cs: catalogs, lim: index}
			if stored {
				page, err := service.QuerySourcePage(t.Context(), resource, params, nil, catalog)
				var rows []map[string]any
				var total *int64
				if page != nil {
					rows = page.Entries
					total = page.TotalCount
				}
				assert.Nil(t, rows)
				assert.Zero(t, total)
				require.ErrorIs(t, err, cause)
				return
			}
			service.rs = newQueryResourceServiceMock(ctrl, resource.ID, 1)
			result, err := service.QueryWithPaging(interfaces.WithProxyAccount(t.Context(), interfaces.AccountInfo{ID: "proxy", Type: "app"}), resource, params)
			assert.Nil(t, result)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, "VegaBackend.Resource.QueryValueExceedsKeywordLimit", httpErr.ErrorCode)
			assert.Equal(t, map[string]any{"field": "status", "limit": 256}, httpErr.Metadata)
			body, marshalErr := json.Marshal(httpErr.BaseError)
			require.NoError(t, marshalErr)
			assert.Contains(t, string(body), `"metadata":{"field":"status","limit":256}`)
		})
	}
}

func TestResourceDataSourceRejectsMismatchedConnectorBeforeConnect(t *testing.T) {
	ctrl := gomock.NewController(t)
	catalogs := mock_interfaces.NewMockCatalogService(ctrl)
	factory := mock_interfaces.NewMockConnectorFactory(ctrl)
	connector := mock_interfaces.NewMockIndexConnector(ctrl)
	catalog := &interfaces.Catalog{ID: "catalog", Enabled: true, ConnectorType: "fixture"}
	resource := &interfaces.Resource{ID: "table", CatalogID: catalog.ID, Category: interfaces.ResourceCategoryTable}
	gomock.InOrder(
		catalogs.EXPECT().PrepareCatalogForExecution(gomock.Any(), catalog).Return(catalog, nil),
		factory.EXPECT().CreateConnectorInstance(gomock.Any(), catalog.ConnectorType, catalog.ConnectorCfg).Return(connector, nil),
		connector.EXPECT().Close(gomock.Any()).Return(nil),
	)
	service := &resourceDataService{cs: catalogs, cf: factory}

	result, err := service.QuerySourcePage(t.Context(), resource, &interfaces.ResourceDataQueryParams{}, nil, catalog)

	assert.Nil(t, result)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, verrors.VegaBackend_Resource_InternalError_InvalidCategory, failure.ErrorCode)
}

func TestResourceDataPageRunnerAPI(t *testing.T) {
	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprintf("API extension available=%t", available), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := mock_interfaces.NewMockConnectorFactory(ctrl)
			factory.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			previous := resourcelogic.GetAPIResourceService()
			resourcelogic.SetAPIResourceService(nil)
			t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "api"}, CatalogID: "catalog", Category: interfaces.ResourceCategoryAPI}
			params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 2}}
			want := &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}}
			if available {
				extension := mock_interfaces.NewMockAPIResourceService(ctrl)
				resourcelogic.SetAPIResourceService(extension)
				extension.EXPECT().Query(gomock.Any(), resource, params).Return(want, nil).Times(1)
			}
			limiter := query_control.NewConcurrencyLimiter(query_control.ConcurrencyConfig{
				Enabled: true,
				Global:  query_control.GlobalConcurrencyConfig{MaxConcurrentQueries: 1},
			})
			service := &resourceDataService{cf: factory, cl: limiter}
			runner := &resourceDataPageRunner{service: service, res: resource}
			result, err := runner.ExecutePage(t.Context(), params, nil)
			release, permitErr := limiter.Acquire(query_control.AcquireParams{})
			require.NoError(t, permitErr)
			defer release()
			if available {
				require.NoError(t, err)
				assert.Same(t, want, result)
			} else {
				assert.Nil(t, result)
				var failure *httperrors.HTTPError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusNotImplemented, failure.HTTPCode)
			}
		})
	}
}

func TestResourceDataScoreRequiresBusinessProjection(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex} {
		t.Run(category, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			resource := &interfaces.Resource{ID: "orders", Category: category, Enabled: true, CatalogID: "catalog", SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
			service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, resource.ID, 1), cs: catalogs, cf: mock_interfaces.NewMockConnectorFactory(ctrl)}
			expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true}, 1)
			params := &interfaces.ResourceDataQueryParams{OutputFields: []string{interfaces.FieldScore}}
			result, err := service.QueryWithPaging(t.Context(), resource, params)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_NoQueryableFields, httpErr.ErrorCode)
			assert.Nil(t, result)
		})
	}
}

func TestTableSourceScoreSortAndProjection(t *testing.T) {
	for _, scenario := range []string{"score only", "mixed", "business score", "no sort"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ctx := resourceDataCursorTestContext(t.Context())
			catalogs := mock_interfaces.NewMockCatalogService(ctrl)
			factory := mock_interfaces.NewMockConnectorFactory(ctrl)
			source := mock_interfaces.NewMockTableConnector(ctrl)
			resource := &interfaces.Resource{ID: "orders", Category: interfaces.ResourceCategoryTable, Enabled: true, CatalogID: "catalog", SchemaDefinition: []*interfaces.Property{{Name: "id"}}}
			service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, resource.ID, 2), cs: catalogs, cf: factory}
			params := &interfaces.ResourceDataQueryParams{Sort: []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: "desc"}}, OutputFields: []string{interfaces.FieldScore, "id"}, Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}
			var wantSort []*interfaces.SortField
			wantFields := []string{"id"}
			wantRow := map[string]any{"id": 12}
			switch scenario {
			case "mixed":
				wantSort = []*interfaces.SortField{{Field: "id", Direction: "asc"}}
				params.Sort = append(params.Sort, wantSort...)
			case "business score":
				resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "field_score", OriginalName: interfaces.FieldScore})
				wantSort = []*interfaces.SortField{{Field: "field_score", Direction: "asc"}}
				params.Sort = append(params.Sort, wantSort...)
				params.OutputFields = []string{interfaces.FieldScore, "field_score"}
				wantFields = []string{"field_score"}
				wantRow = map[string]any{"field_score": 0.25}
			case "no sort":
				params.Sort = nil
			}
			expectSourceCatalog(catalogs, resource.CatalogID, &interfaces.Catalog{Enabled: true, ConnectorType: "mysql"}, 2)
			factory.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(source, nil).Times(2)
			source.EXPECT().Connect(gomock.Any()).Return(nil).Times(2)
			source.EXPECT().Close(gomock.Any()).Return(nil).Times(2)
			source.EXPECT().ExecuteQuery(gomock.Any(), resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
				assert.Equal(t, wantFields, actual.OutputFields)
				assert.ElementsMatch(t, wantSort, actual.Sort)
				entries := []map[string]any{wantRow}
				if actual.Paging.Offset == 0 {
					entries = append(entries, wantRow)
				}
				return &interfaces.ResourceDataQueryResult{Entries: entries}, nil
			}).Times(2)
			for i := 0; i < 2; i++ {
				page, err := service.QueryWithPaging(ctx, resource, params)
				require.NoError(t, err)
				assert.Equal(t, len(wantSort) > 0, page.IsSorted)
				assert.Equal(t, []map[string]any{wantRow}, page.Entries)
				assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)
				if i == 0 {
					require.NotNil(t, page.Paging.NextCursor)
					params = &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: *page.Paging.NextCursor}}
				}
			}
		})
	}
}

func TestResourceDataOwnIndexRouting(t *testing.T) {
	for _, target := range []string{"api", "query", "composite", "derived"} {
		t.Run(target, func(t *testing.T) {
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView, LogicalType: target, LocalIndexName: "published"}
			if target == "api" {
				resource.Category = interfaces.ResourceCategoryAPI
			}
			for _, status := range []string{interfaces.ResourceLocalIndexStatusAvailable, interfaces.ResourceLocalIndexStatusReadOnly, interfaces.ResourceLocalIndexStatusStale} {
				resource.LocalIndexStatus = status
				for _, bypass := range []*bool{nil, new(false), new(true)} {
					params := &interfaces.ResourceDataQueryParams{IgnoreLocalIndex: bypass}
					want, category := interfaces.ResourceQueryFromSource, resource.Category
					if target != "derived" && status != interfaces.ResourceLocalIndexStatusStale && (bypass == nil || !*bypass) {
						want, category = interfaces.ResourceQueryFromLocalIndex, interfaces.ResourceCategoryIndex
					}
					assert.Equal(t, want, resourceQuerySource(resource, params))
					assert.Equal(t, category, resourceDataPaginationCategory(resource, params))
				}
			}
		})
	}
}

func TestIndexedAPIUsesIndexValidation(t *testing.T) {
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryAPI, LocalIndexName: "published", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable}
	params := &interfaces.ResourceDataQueryParams{
		FilterCondition: map[string]any{"field": "title", "operation": "match", "value": "example"},
	}
	require.NoError(t, ValidateResourceDataRequest(t.Context(), params, resource))
	require.NotNil(t, params.FilterCondCfg)
	assert.Equal(t, "match", params.FilterCondCfg.Operation)
	assert.Positive(t, params.Paging.Limit)
}

func TestSQLViewSourceCursorDelegatesWhenIndexStatusChanges(t *testing.T) {
	for _, kind := range []string{"query", "composite"} {
		t.Run(kind, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			views := mock_interfaces.NewMockLogicalViewService(ctrl)
			registerMockLogicalViewService(t, views)
			view := &interfaces.Resource{
				ID: "view", Enabled: true, Category: interfaces.ResourceCategoryLogicalView, LogicalType: kind,
				SchemaDefinition: []*interfaces.Property{{Name: "id"}},
			}
			rds := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, view.ID, 2)}
			first := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}}
			next := "source-cursor"
			continuation := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: next}}
			rows := []map[string]any{{"id": 2}}
			gomock.InOrder(
				views.EXPECT().QueryWithPaging(gomock.Any(), view, first, nil).Return(&interfaces.ResourceDataQueryResult{
					Entries: []map[string]any{{"id": 1}}, Paging: &interfaces.PagingResponse{NextCursor: &next},
				}, nil),
				views.EXPECT().QueryWithPaging(gomock.Any(), view, continuation, nil).Return(&interfaces.ResourceDataQueryResult{Entries: rows}, nil),
			)
			ctx := resourceDataCursorTestContext(t.Context())
			page, err := rds.QueryWithPaging(ctx, view, first)
			require.NoError(t, err)
			require.NotNil(t, page.Paging.NextCursor)
			assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)

			view.LocalIndexName = "published-between-pages"
			view.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
			page, err = rds.QueryWithPaging(ctx, view, continuation)
			require.NoError(t, err)
			assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)
			assert.Equal(t, rows, page.Entries)
		})
	}
}

func TestResourceDataManagedIndexCatalogMissing(t *testing.T) {
	ctrl := gomock.NewController(t)
	ctx := t.Context()
	res := &interfaces.Resource{
		ID: "table", CatalogID: "missing", Category: interfaces.ResourceCategoryTable, Enabled: true,
		LocalIndexName: "published", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
	}
	catalogs := mock_interfaces.NewMockCatalogService(ctrl)
	catalogs.EXPECT().InternalGetByID(gomock.Any(), res.CatalogID, false).
		Return(nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Catalog_NotFound))
	service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, res.ID, 1), cs: catalogs}

	page, err := service.QueryWithPaging(ctx, res, &interfaces.ResourceDataQueryParams{})
	assert.Nil(t, page)
	var failure *httperrors.HTTPError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, http.StatusNotFound, failure.HTTPCode)
	assert.Equal(t, verrors.VegaBackend_Resource_CatalogNotFound, failure.ErrorCode)
}

func TestResourceDataOwnIndexExecution(t *testing.T) {
	for _, kind := range []string{"api", "query", "composite"} {
		for _, scenario := range []string{"single", "cursor", "temporal cursor with document ID", "index failure", "source", "no readable index", "index withdrawn", "index replaced"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				ctx := resourceDataCursorTestContext(t.Context())
				res := &interfaces.Resource{
					ID: "resource", CatalogID: "catalog", Enabled: true, Category: interfaces.ResourceCategoryLogicalView, LogicalType: kind,
					LocalIndexName: "published", LocalIndexStatus: interfaces.ResourceLocalIndexStatusReadOnly,
					SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
					IndexConfig:      &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"id"}},
				}
				api := mock_interfaces.NewMockAPIResourceService(ctrl)
				views := mock_interfaces.NewMockLogicalViewService(ctrl)
				if kind == "api" {
					res.Category = interfaces.ResourceCategoryAPI
					previous := resourcelogic.GetAPIResourceService()
					resourcelogic.SetAPIResourceService(api)
					t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
				} else {
					registerMockLogicalViewService(t, views)
				}
				params := &interfaces.ResourceDataQueryParams{
					Sort:         []*interfaces.SortField{{Field: "_score", Direction: interfaces.DESC_DIRECTION}},
					OutputFields: []string{"id", "_score"},
				}
				temporalCursor := scenario == "temporal cursor with document ID"
				if temporalCursor {
					res.SchemaDefinition[0].Type = interfaces.DataType_Timestamp
					params.Sort = []*interfaces.SortField{
						{Field: "id", Direction: interfaces.ASC_DIRECTION},
						{Field: interfaces.FieldID, Direction: interfaces.ASC_DIRECTION},
					}
				}
				pages := 1
				if scenario == "cursor" || temporalCursor || scenario == "index withdrawn" || scenario == "index replaced" {
					params.Paging = interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1}
					pages = 2
				}
				catalogs := mock_interfaces.NewMockCatalogService(ctrl)
				manager := newResourceDataLocalIndexManagerMock(ctrl)
				service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, res.ID, pages), cs: catalogs, lim: manager}
				rows := []map[string]any{{"id": 1, "_score": 0.9}}
				source := scenario == "source" || scenario == "no readable index"
				if !source {
					if kind != "api" {
						views.EXPECT().QueryWithPaging(gomock.Any(), res, gomock.Any(), gomock.Any()).
							DoAndReturn(func(ctx context.Context, res *interfaces.Resource, params *interfaces.ResourceDataQueryParams, _ *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
								return service.QueryLocalIndexWithPaging(ctx, res, params)
							}).Times(pages)
					}
					reads := pages
					if scenario == "index withdrawn" || scenario == "index replaced" {
						reads = 1
					}
					catalogs.EXPECT().InternalGetByID(gomock.Any(), res.CatalogID, false).
						Return(&interfaces.Catalog{ID: res.CatalogID, Enabled: true}, nil).Times(reads)
				}
				switch scenario {
				case "index failure":
					manager.EXPECT().ListDocuments(gomock.Any(), res.LocalIndexName, res, params).Return(nil, errors.New("index unavailable"))
				case "cursor", "temporal cursor with document ID", "index withdrawn", "index replaced":
					stream := mock_interfaces.NewMockQueryPageSession(ctrl)
					manager.EXPECT().OpenDocumentRead(gomock.Any(), res.LocalIndexName, res, gomock.Any(), gomock.Any()).Return(stream, nil)
					first := stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: rows, HasMore: true}, nil)
					if scenario == "cursor" || temporalCursor {
						stream.EXPECT().ReadPage(gomock.Any(), 1).Return(&interfaces.QueryPage{Entries: []map[string]any{{"id": 2, "_score": 0.5}}}, nil).After(first)
					}
					stream.EXPECT().Close().Return(nil)
				case "source", "no readable index":
					if scenario == "source" {
						params.IgnoreLocalIndex = new(true)
					} else {
						res.LocalIndexStatus = interfaces.ResourceLocalIndexStatusStale
					}
					page := &interfaces.ResourceDataQueryResult{Entries: []map[string]any{{"id": 1}}}
					if kind == "api" {
						api.EXPECT().Query(gomock.Any(), res, params).Return(page, nil)
					} else {
						views.EXPECT().QueryWithPaging(gomock.Any(), res, params, nil).Return(page, nil)
					}
				default:
					manager.EXPECT().ListDocuments(gomock.Any(), res.LocalIndexName, res, params).Return(&interfaces.ResourceDataQueryResult{Entries: rows, IsSorted: true}, nil)
				}
				page, err := service.QueryWithPaging(ctx, res, params)
				if scenario == "index failure" {
					require.Error(t, err)
					assert.Nil(t, page)
					return
				}
				require.NoError(t, err)
				if source {
					assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)
					assert.False(t, page.IsSorted)
					return
				}
				assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, page.QuerySource)
				assert.True(t, page.IsSorted)
				assert.Equal(t, rows, page.Entries)
				if scenario == "cursor" || temporalCursor || scenario == "index withdrawn" || scenario == "index replaced" {
					require.NotNil(t, page.Paging.NextCursor)
					switch scenario {
					case "index withdrawn":
						res.LocalIndexStatus = interfaces.ResourceLocalIndexStatusStale
					case "index replaced":
						res.LocalIndexName = "new-index"
					}
					page, err = service.QueryWithPaging(ctx, res, &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: *page.Paging.NextCursor}})
					if scenario != "cursor" && !temporalCursor {
						var failure *httperrors.HTTPError
						require.ErrorAs(t, err, &failure)
						assert.Equal(t, http.StatusConflict, failure.HTTPCode)
						assert.Equal(t, verrors.VegaBackend_Query_CursorResourceChanged, failure.ErrorCode)
						assert.Nil(t, page)
						return
					}
					require.NoError(t, err)
					assert.Equal(t, interfaces.ResourceQueryFromLocalIndex, page.QuerySource)
					assert.True(t, page.IsSorted)
					assert.Equal(t, []map[string]any{{"id": 2, "_score": 0.5}}, page.Entries)
				}
			})
		}
	}
}

func TestAPIIndexBuildReadsSource(t *testing.T) {
	for _, scenario := range []struct {
		name, mode string
		offsets    []int
		totals     []*int64
	}{
		{name: "single", offsets: []int{0}, totals: []*int64{new(int64(8))}},
		{name: "offset", mode: "offset", offsets: []int{0, 1, 2}, totals: []*int64{new(int64(0)), new(int64(9)), nil}},
		{name: "page", mode: "page", offsets: []int{0, 2, 4}, totals: []*int64{nil, new(int64(1)), new(int64(5))}},
		{name: "ordinary query", mode: "offset", offsets: []int{0, 1}, totals: []*int64{new(int64(2)), new(int64(3))}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			api := mock_interfaces.NewMockAPIResourceService(ctrl)
			previous := resourcelogic.GetAPIResourceService()
			resourcelogic.SetAPIResourceService(api)
			t.Cleanup(func() { resourcelogic.SetAPIResourceService(previous) })
			res := &interfaces.Resource{
				ID: "api", Category: interfaces.ResourceCategoryAPI, Enabled: true,
				LocalIndexName: "published", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
				SchemaDefinition: []*interfaces.Property{{Name: "id"}}, APIDefinition: &interfaces.APIDefinition{},
			}
			fullBuild := scenario.name != "ordinary query"
			params := &interfaces.ResourceDataQueryParams{
				FullIndexBuild: fullBuild, IgnoreLocalIndex: new(true), NeedTotal: true, OutputFields: []string{"id"},
				Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle},
			}
			if scenario.mode != "" {
				res.APIDefinition.PagingRule = &interfaces.APIPagingRule{Mode: scenario.mode, DefaultLimit: 2, MaxLimit: 2}
				if scenario.mode == "page" {
					res.APIDefinition.PagingRule.PageBase = new(1)
				}
				params.Paging.Mode = interfaces.PagingModeCursor
			}
			service := &resourceDataService{rs: newQueryResourceServiceMock(ctrl, res.ID, len(scenario.offsets))}
			ctx := resourceDataCursorTestContext(t.Context())
			for i, offset := range scenario.offsets {
				entries := []map[string]any{{"id": i + 1}}
				if scenario.mode == "" {
					entries = append(entries, map[string]any{"id": 2})
				}
				if fullBuild && scenario.mode != "" && i == len(scenario.offsets)-1 {
					entries = nil
				}
				api.EXPECT().Query(gomock.Any(), res, gomock.Any()).DoAndReturn(func(_ context.Context, _ *interfaces.Resource, actual *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
					assert.Equal(t, new(true), actual.IgnoreLocalIndex)
					assert.Equal(t, fullBuild, actual.FullIndexBuild)
					assert.Equal(t, interfaces.PagingModeSingle, actual.Paging.Mode)
					assert.Equal(t, []string{"id"}, actual.OutputFields)
					assert.Equal(t, offset, actual.Paging.Offset)
					return &interfaces.ResourceDataQueryResult{TotalCount: scenario.totals[i], Entries: entries}, nil
				})
				page, err := service.QueryWithPaging(ctx, res, params)
				require.NoError(t, err)
				assert.Equal(t, interfaces.ResourceQueryFromSource, page.QuerySource)
				assert.Equal(t, entries, page.Entries)
				if !fullBuild {
					assert.Equal(t, scenario.totals[0], page.TotalCount)
				}
				if i == len(scenario.offsets)-1 {
					assert.Nil(t, page.Paging.NextCursor)
				} else {
					require.NotNil(t, page.Paging.NextCursor)
					params = &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: *page.Paging.NextCursor}}
				}
			}
		})
	}
}
