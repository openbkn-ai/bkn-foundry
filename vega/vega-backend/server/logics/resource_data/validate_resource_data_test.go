// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource_data

import (
	"context"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

func TestValidateResourceFilterFields(t *testing.T) {
	fields := map[string]*interfaces.Property{
		"tenant": {Name: "tenant", Type: interfaces.DataType_String, Filterable: new(false)},
		"title":  {Name: "title", Type: interfaces.DataType_String, Filterable: new(false)},
	}
	params := &interfaces.ResourceDataQueryParams{
		FixedFilterCondCfg: &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationOr,
			SubConds: []*interfaces.FilterCondCfg{
				{Field: "tenant", Operation: filter_condition.OperationEqual, Value: "team"},
			},
		},
		FilterCondCfg: &interfaces.FilterCondCfg{Field: "title", Operation: filter_condition.OperationMatch, Value: "hello"},
	}

	var stored *interfaces.StoredConditionBuildError
	require.ErrorAs(t, validateResourceFilterFields(params, fields), &stored)
	require.ErrorContains(t, stored.Cause, `field "tenant" is not filterable`)

	fields["tenant"].Filterable = new(true)
	err := validateResourceFilterFields(params, fields)
	require.ErrorContains(t, err, `field "title" is not filterable`)
	require.NotErrorAs(t, err, &stored)
}

func TestValidateResourceDataRequestWithOnlyOtherFields(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "__value", Type: interfaces.DataType_Other},
		},
	}

	t.Run("default projection has no queryable fields", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{}
		var failure *httperrors.HTTPError
		require.ErrorAs(t, ValidateResourceDataRequest(t.Context(), params, resource), &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_NoQueryableFields, failure.ErrorCode)
	})

	t.Run("count rows does not need a queryable field", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count"},
		}
		require.NoError(t, ValidateResourceDataRequest(t.Context(), params, resource))
		assert.Empty(t, params.OutputFields)
	})

	t.Run("aggregate sort resolves __value to the custom result alias", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count", Alias: "row_count"},
			Sort:        []*interfaces.SortField{{Field: "__value", Direction: interfaces.ASC_DIRECTION}},
		}
		require.NoError(t, ValidateResourceDataRequest(t.Context(), params, resource))
		assert.Equal(t, "__value", params.Sort[0].Field)
	})

	t.Run("detail sort rejects the other field named __value", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Sort: []*interfaces.SortField{{Field: "__value", Direction: interfaces.ASC_DIRECTION}},
		}
		var failure *httperrors.HTTPError
		require.ErrorAs(t, ValidateResourceDataRequest(t.Context(), params, resource), &failure)
		assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
		assert.Contains(t, failure.ErrorDetails, `field "__value" cannot be sorted`)
	})
}

func TestValidateResourceDataRequestRejectsExplicitlyFilterableOtherField(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryLogicalView} {
		t.Run(category, func(t *testing.T) {
			other := &interfaces.Property{Name: "opaque", Type: interfaces.DataType_Other, Filterable: new(true)}
			resource := &interfaces.Resource{
				Category: category,
				SchemaDefinition: []*interfaces.Property{
					{Name: "id", Type: interfaces.DataType_Integer},
					other,
				},
			}
			params := &interfaces.ResourceDataQueryParams{
				FilterCondition: map[string]any{"field": "opaque", "operation": filter_condition.OperationEqual, "value": "x"},
			}
			var failure *httperrors.HTTPError
			require.ErrorAs(t, ValidateResourceDataRequest(t.Context(), params, resource), &failure)
			assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, failure.ErrorCode)
			assert.Contains(t, failure.ErrorDetails, `field "opaque" is not filterable`)
			assert.True(t, other.EffectiveFilterable())
		})
	}
}

func TestValidateResourceDataRequestCalendarGroupFields(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryDataset, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryTable} {
		for _, tc := range []struct {
			fieldType string
			valid     bool
		}{
			{interfaces.DataType_Date, true},
			{interfaces.DataType_Datetime, true},
			{interfaces.DataType_Timestamp, true},
			{interfaces.DataType_String, false},
			{interfaces.DataType_Text, false},
			{interfaces.DataType_Integer, false},
			{interfaces.DataType_Time, false},
		} {
			t.Run(category+"/"+tc.fieldType, func(t *testing.T) {
				resource := &interfaces.Resource{Category: category, SchemaDefinition: []*interfaces.Property{
					{Name: "field", Type: tc.fieldType},
				}}
				group := &interfaces.GroupByItem{Property: "field", CalendarInterval: interfaces.CALENDAR_UNIT_WEEK}
				params := &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{group}}
				err := ValidateResourceDataRequest(t.Context(), params, resource)
				if tc.valid {
					require.NoError(t, err)
				} else {
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_InvalidParameter_CalendarInterval, httpErr.ErrorCode)
					assert.Contains(t, httpErr.ErrorDetails, `"field"`)
				}

				group.CalendarInterval = ""
				require.NoError(t, ValidateResourceDataRequest(t.Context(), params, resource))
			})
		}
	}
}

func TestValidateResourceDataQueryParams(t *testing.T) {
	ctx := context.Background()
	t.Run("API pagination preserves Resource defaults and upper bounds", func(t *testing.T) {
		for _, mode := range []interfaces.PagingMode{interfaces.PagingModeSingle} {
			for _, limit := range []int{0, 10001} {
				params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: mode, Limit: limit}}
				require.NoError(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI))
				assert.Equal(t, limit, params.Paging.Limit)
				assert.Equal(t, interfaces.Format_Original, params.Format)
				assert.Equal(t, new(interfaces.BinaryModeMetadata), params.BinaryMode)
			}
		}
	})
	t.Run("API accepts native cursor paging and an opaque continuation", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor}}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI))
		assert.Zero(t, params.Paging.Limit)
		params = &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: "opaque"}, NeedTotal: true}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI))
		assert.False(t, params.NeedTotal)
		params.Paging.Limit = 1
		require.Error(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI))
		params = &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: "invalid"}}
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI), &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Query_InvalidParameter, httpErr.ErrorCode)
	})

	t.Run("API preserves all sort fields for the ignored-sort warning", func(t *testing.T) {
		sorts := []*interfaces.SortField{nil, {Field: "id", Direction: "invalid"}}
		params := &interfaces.ResourceDataQueryParams{Sort: sorts}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryAPI))
		assert.Equal(t, sorts, params.Sort)
		require.Error(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable))
	})

	t.Run("sets defaults for minimal query", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{}

		err := ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable)

		require.NoError(t, err)
		assert.Equal(t, interfaces.Format_Original, params.Format)
		assert.Equal(t, interfaces.DefaultPageLimit, params.Paging.Limit)
		require.NotNil(t, params.BinaryMode)
		assert.Equal(t, interfaces.BinaryModeMetadata, *params.BinaryMode)
	})

	t.Run("ignores deprecated top-level pagination fields", func(t *testing.T) {
		var params interfaces.ResourceDataQueryParams
		require.NoError(t, jsoncodec.Unmarshal([]byte(`{"limit":10000,"offset":10}`), &params))

		err := ValidateResourceDataQueryParams(ctx, &params, interfaces.ResourceCategoryTable)

		require.NoError(t, err)
		assert.Equal(t, interfaces.PagingModeSingle, params.Paging.Mode)
		assert.Equal(t, interfaces.DefaultPageLimit, params.Paging.Limit)
		assert.Zero(t, params.Paging.Offset)
	})

	t.Run("accepts valid flat query with filter and aggregation", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Format: interfaces.Format_Flat,
			Paging: interfaces.PagingRequest{Limit: 20},
			Sort: []*interfaces.SortField{
				{Field: "name", Direction: interfaces.ASC_DIRECTION},
			},
			FilterCondition: map[string]any{
				"field":      "name",
				"operation":  filter_condition.OperationEqual,
				"value":      "alice",
				"value_from": interfaces.ValueFrom_Const,
			},
			Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "avg"},
			GroupBy: []*interfaces.GroupByItem{
				{Property: "created_at", CalendarInterval: interfaces.CALENDAR_UNIT_DAY},
			},
			Having: &interfaces.HavingClause{Field: "__value", Operation: ">=", Value: float64(10)},
		}

		err := ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable)

		require.NoError(t, err)
		require.NotNil(t, params.FilterCondCfg)
		assert.Equal(t, "name", params.FilterCondCfg.Field)
	})

	t.Run("normalizes precise before interval for connectors", func(t *testing.T) {
		var params interfaces.ResourceDataQueryParams
		require.NoError(t, jsoncodec.Unmarshal([]byte(`{
			"filter_condition": {
				"field": "created_at",
				"operation": "before",
				"value_from": "const",
				"value": [30, "day"]
			}
		}`), &params))

		require.NoError(t, ValidateResourceDataQueryParams(ctx, &params, interfaces.ResourceCategoryTable))
		require.NotNil(t, params.FilterCondCfg)
		assert.Equal(t, int64(30), params.FilterCondCfg.Value.([]any)[0])
	})

	t.Run("accepts initial cursor paging and a cursor-only continuation", func(t *testing.T) {
		initial := &interfaces.ResourceDataQueryParams{
			Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Offset: 50, Limit: interfaces.MinPageLimit},
		}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, initial, interfaces.ResourceCategoryTable))
		assert.Equal(t, 50, initial.Paging.Offset)

		continuation := &interfaces.ResourceDataQueryParams{
			Paging:    interfaces.PagingRequest{Cursor: "opaque-cursor"},
			NeedTotal: true,
		}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, continuation, interfaces.ResourceCategoryTable))
		assert.Zero(t, continuation.Paging.Offset)
		assert.Zero(t, continuation.Paging.Limit)
		assert.False(t, continuation.NeedTotal)
	})

	t.Run("rejects cursor keep alive below minimum", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{
			Mode: interfaces.PagingModeCursor, Limit: 1, KeepAliveSec: 59,
		}}
		require.Error(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable))
	})

	t.Run("accepts cursor without an explicit limit", func(t *testing.T) {
		for _, tc := range []struct {
			category string
			limit    int
		}{
			{category: interfaces.ResourceCategoryTable, limit: interfaces.MaxPageLimit},
			{category: interfaces.ResourceCategoryAPI},
		} {
			t.Run(tc.category, func(t *testing.T) {
				params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{
					Mode: interfaces.PagingModeCursor,
				}}
				require.NoError(t, ValidateResourceDataQueryParams(ctx, params, tc.category))
				assert.Equal(t, tc.limit, params.Paging.Limit)
			})
		}
	})

	t.Run("ignores keep alive below minimum for single paging", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{
			Mode: interfaces.PagingModeSingle, KeepAliveSec: 1,
		}}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable))
	})

	t.Run("rejects query fields on cursor continuation", func(t *testing.T) {
		for name, params := range map[string]*interfaces.ResourceDataQueryParams{
			"filter": {
				Paging:          interfaces.PagingRequest{Cursor: "opaque-cursor"},
				FilterCondition: map[string]any{"field": "name", "operation": "==", "value": "alice"},
			},
			"sort": {
				Paging: interfaces.PagingRequest{Cursor: "opaque-cursor"},
				Sort:   []*interfaces.SortField{{Field: "name", Direction: "asc"}},
			},
			"aggregation": {
				Paging:      interfaces.PagingRequest{Cursor: "opaque-cursor"},
				Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "sum"},
			},
			"binary mode": {
				Paging:     interfaces.PagingRequest{Cursor: "opaque-cursor"},
				BinaryMode: stringPtr(interfaces.BinaryModeContent),
			},
			"ignore local index": {
				Paging:           interfaces.PagingRequest{Cursor: "opaque-cursor"},
				IgnoreLocalIndex: boolPtr(false),
			},
		} {
			t.Run(name, func(t *testing.T) {
				require.Error(t, ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable))
			})
		}
	})

	t.Run("returns errors for invalid parameters", func(t *testing.T) {
		tests := []struct {
			name   string
			params *interfaces.ResourceDataQueryParams
		}{
			{name: "invalid format", params: &interfaces.ResourceDataQueryParams{Format: "csv", Paging: interfaces.PagingRequest{Limit: 10}}},
			{name: "negative offset", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Offset: -1, Limit: 10}}},
			{name: "cursor continuation has first-page fields", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Cursor: "opaque-cursor", Limit: 10}}},
			{name: "cursor size is negative", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: -1}}},
			{name: "invalid sort direction", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, Sort: []*interfaces.SortField{{Field: "name", Direction: "up"}}}},
			{name: "missing filter operation", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "name"}}},
			{name: "unsupported filter operation", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "name", "operation": "bad"}}},
			{name: "filter operation needs field name", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"operation": filter_condition.OperationEqual, "value": "alice"}}},
			{name: "filter operation needs value", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "name", "operation": filter_condition.OperationEqual}}},
			{name: "single value operation rejects array", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "name", "operation": filter_condition.OperationEqual, "value": []any{"a"}}}},
			{name: "fixed array operation needs array", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "age", "operation": filter_condition.OperationRange, "value": 1}}},
			{name: "fixed array operation needs required length", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "age", "operation": filter_condition.OperationRange, "value": []any{1}}}},
			{name: "non sub condition operation rejects sub conditions", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"field": "name", "operation": filter_condition.OperationEqual, "value": "a", "sub_conditions": []any{map[string]any{"operation": filter_condition.OperationTrue, "field": "active"}}}}},
			{name: "too many sub conditions", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Limit: 10}, FilterCondition: map[string]any{"operation": filter_condition.OperationAnd, "sub_conditions": manyFilterConditions()}}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.Error(t, ValidateResourceDataQueryParams(ctx, tt.params, interfaces.ResourceCategoryTable))
			})
		}
	})
}

func TestValidateBinaryMode(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, validateBinaryMode(ctx, nil))
	for _, mode := range []string{interfaces.BinaryModeMetadata, interfaces.BinaryModeContent} {
		require.NoError(t, validateBinaryMode(ctx, &mode))
	}
	mode := "raw"
	err := validateBinaryMode(ctx, &mode)
	require.Error(t, err)
	assert.ErrorContains(t, err, "binary_mode must be either metadata or content")
}

func stringPtr(value string) *string {
	return &value
}

func boolPtr(value bool) *bool {
	return &value
}

func TestValidateFormat(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts known formats", func(t *testing.T) {
		require.NoError(t, validateFormat(ctx, interfaces.Format_Original))
		require.NoError(t, validateFormat(ctx, interfaces.Format_Flat))
	})

	t.Run("rejects unknown format", func(t *testing.T) {
		require.Error(t, validateFormat(ctx, "csv"))
	})
}

func TestValidatePaginationParams(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts boundary values", func(t *testing.T) {
		require.NoError(t, validatePaginationParams(ctx, 0, interfaces.MIN_LIMIT))
		require.NoError(t, validatePaginationParams(ctx, 0, interfaces.MAX_SEARCH_SIZE))
		require.NoError(t, validatePaginationParams(ctx, interfaces.MAX_SEARCH_SIZE, 1))
	})

	t.Run("rejects invalid values", func(t *testing.T) {
		require.Error(t, validatePaginationParams(ctx, -1, 10))
		require.Error(t, validatePaginationParams(ctx, 0, 0))
		require.Error(t, validatePaginationParams(ctx, 0, interfaces.MAX_SEARCH_SIZE+1))
	})
}

func TestValidateSortFields(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts asc and desc", func(t *testing.T) {
		require.NoError(t, validateSortFields(ctx, []*interfaces.SortField{
			{Field: "name", Direction: interfaces.ASC_DIRECTION},
			{Field: "age", Direction: interfaces.DESC_DIRECTION},
		}))
	})

	t.Run("normalizes direction case", func(t *testing.T) {
		sortFields := []*interfaces.SortField{{Field: "name", Direction: "dEsC"}}
		require.NoError(t, validateSortFields(ctx, sortFields))
		require.Equal(t, interfaces.DESC_DIRECTION, sortFields[0].Direction)
	})

	t.Run("rejects unknown direction", func(t *testing.T) {
		require.Error(t, validateSortFields(ctx, []*interfaces.SortField{{Field: "name", Direction: "up"}}))
	})
}

func TestValidateFilterCondCfg(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts nil and empty condition", func(t *testing.T) {
		require.NoError(t, validateFilterCondCfg(ctx, nil))
		require.NoError(t, validateFilterCondCfg(ctx, &interfaces.FilterCondCfg{}))
	})

	t.Run("accepts nested condition", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{
			Operation: filter_condition.OperationAnd,
			SubConds: []*interfaces.FilterCondCfg{
				{Field: "name", Operation: filter_condition.OperationEqual, Value: "alice"},
			},
		}

		require.NoError(t, validateFilterCondCfg(ctx, cfg))
		assert.Equal(t, interfaces.ValueFrom_Const, cfg.SubConds[0].ValueFrom)
	})

	t.Run("rejects unsupported value source before querying", func(t *testing.T) {
		cfg := &interfaces.FilterCondCfg{Field: "age", Operation: filter_condition.OperationGt,
			ValueFrom: "unknown", Value: 1}
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, validateFilterCondCfg(ctx, cfg), &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_InvalidParameter_FilterConditionValueFrom, httpErr.ErrorCode)
	})
}

func TestIsAggregateQuery(t *testing.T) {
	t.Run("detects aggregate query markers", func(t *testing.T) {
		assert.False(t, isAggregateQuery(&interfaces.ResourceDataQueryParams{}))
		assert.True(t, isAggregateQuery(&interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{}}))
		assert.True(t, isAggregateQuery(&interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "category"}}}))
		assert.True(t, isAggregateQuery(&interfaces.ResourceDataQueryParams{Having: &interfaces.HavingClause{}}))
	})
}

func TestValidateCalendarInterval(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts supported intervals", func(t *testing.T) {
		for _, interval := range []string{
			interfaces.CALENDAR_UNIT_MINUTE,
			interfaces.CALENDAR_UNIT_HOUR,
			interfaces.CALENDAR_UNIT_DAY,
			interfaces.CALENDAR_UNIT_WEEK,
			interfaces.CALENDAR_UNIT_MONTH,
			interfaces.CALENDAR_UNIT_QUARTER,
			interfaces.CALENDAR_UNIT_YEAR,
		} {
			require.NoError(t, validateCalendarInterval(ctx, interval))
		}
	})

	t.Run("rejects unsupported interval", func(t *testing.T) {
		require.Error(t, validateCalendarInterval(ctx, "fortnight"))
	})
}

func TestValidateAggregateParams(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts valid aggregation", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "sum"},
			GroupBy:     []*interfaces.GroupByItem{{Property: "created_at", CalendarInterval: interfaces.CALENDAR_UNIT_MONTH}},
			Having:      &interfaces.HavingClause{Field: "__value", Operation: ">", Value: float64(10)},
		}

		require.NoError(t, validateAggregateParams(ctx, params))
	})

	t.Run("only count accepts a wildcard property", func(t *testing.T) {
		for _, aggr := range []string{"count_distinct", "sum", "avg", "min", "max"} {
			t.Run(aggr, func(t *testing.T) {
				params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "*", Aggr: aggr}}
				err := ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, verrors.VegaBackend_InvalidParameter_Aggregation, httpErr.ErrorCode)
				assert.ErrorContains(t, err, "only supports count")
			})
		}
		require.NoError(t, ValidateResourceDataQueryParams(ctx, &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count"},
		}, interfaces.ResourceCategoryTable))
	})
	t.Run("returns errors for invalid aggregate options", func(t *testing.T) {
		tests := []struct {
			name   string
			params *interfaces.ResourceDataQueryParams
		}{
			{name: "empty aggregation property", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "sum"}}},
			{name: "unsupported aggregation function", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "median"}}},
			{name: "empty group by property", params: &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{}}}},
			{name: "invalid calendar interval", params: &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "created_at", CalendarInterval: "fortnight"}}}},
			{name: "having without aggregation", params: &interfaces.ResourceDataQueryParams{Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: 1}}},
			{name: "invalid having field", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "sum"}, Having: &interfaces.HavingClause{Field: "score", Operation: ">", Value: 1}}},
			{name: "invalid having operation", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "sum"}, Having: &interfaces.HavingClause{Field: "__value", Operation: "like", Value: 1}}},
			{name: "empty having value", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "score", Aggr: "sum"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">"}}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.Error(t, validateAggregateParams(ctx, tt.params))
			})
		}
	})

	t.Run("validates HAVING array values before query execution", func(t *testing.T) {
		for _, operation := range []string{"in", "not_in", "range", "out_range"} {
			for _, tc := range []struct {
				name  string
				value any
				valid bool
			}{
				{"scalar", 1, false},
				{"string", "1,2", false},
				{"object", map[string]any{"value": 1}, false},
				{"null", nil, false},
				{"nil array", []any(nil), false},
				{"empty array", []any{}, false},
				{"empty string array", []string{}, false},
				{"one element", []any{1}, operation == "in" || operation == "not_in"},
				{"two elements", []any{1, 2}, true},
				{"two strings", []string{"1", "2"}, true},
				{"three elements", []any{1, 2, 3}, operation == "in" || operation == "not_in"},
			} {
				t.Run(operation+"/"+tc.name, func(t *testing.T) {
					params := &interfaces.ResourceDataQueryParams{Having: &interfaces.HavingClause{Field: "count(*)", Operation: operation, Value: tc.value}}
					err := ValidateResourceDataQueryParams(ctx, params, interfaces.ResourceCategoryTable)
					if tc.valid {
						require.NoError(t, err)
						assert.Equal(t, tc.value, params.Having.Value)
						return
					}
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_InvalidParameter_Having, httpErr.ErrorCode)
				})
			}
		}
	})

	t.Run("HAVING comparisons require scalar JSON values", func(t *testing.T) {
		for _, operation := range []string{"==", "!=", ">", ">=", "<", "<="} {
			for _, tc := range []struct {
				name, value string
				valid       bool
			}{
				{"array", `[1,2]`, false},
				{"empty array", `[]`, false},
				{"object", `{"value":1}`, false},
				{"empty object", `{}`, false},
				{"null", `null`, false},
				{"zero", `0`, true},
				{"negative number", `-1.5`, true},
				{"precise integer", `170141183460469231731687303715884105727`, true},
				{"string", `"09"`, true},
				{"boolean", `false`, true},
			} {
				t.Run(operation+"/"+tc.name, func(t *testing.T) {
					var params interfaces.ResourceDataQueryParams
					payload := `{"having":{"field":"count(*)","operation":"` + operation + `","value":` + tc.value + `}}`
					require.NoError(t, jsoncodec.Unmarshal([]byte(payload), &params))
					err := ValidateResourceDataQueryParams(ctx, &params, interfaces.ResourceCategoryTable)
					if tc.valid {
						require.NoError(t, err)
						return
					}
					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, err, &httpErr)
					assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					assert.Equal(t, verrors.VegaBackend_InvalidParameter_Having, httpErr.ErrorCode)
				})
			}
		}
	})
	t.Run("HAVING comparisons reject typed string arrays", func(t *testing.T) {
		for _, value := range []any{[]string{"1", "2"}, []string(nil), []string{}} {
			err := ValidateResourceDataQueryParams(ctx, &interfaces.ResourceDataQueryParams{Having: &interfaces.HavingClause{Field: "count(*)", Operation: "==", Value: value}}, interfaces.ResourceCategoryTable)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_InvalidParameter_Having, httpErr.ErrorCode)
		}
	})

	t.Run("allows count star having without aggregation", func(t *testing.T) {
		params := &interfaces.ResourceDataQueryParams{
			Having: &interfaces.HavingClause{Field: "count(*)", Operation: ">=", Value: float64(1)},
		}

		require.NoError(t, validateAggregateParams(ctx, params))
	})
}

func manyFilterConditions() []any {
	out := make([]any, interfaces.MaxSubCondition+1)
	for i := range out {
		out[i] = map[string]any{"field": "active", "operation": filter_condition.OperationTrue}
	}
	return out
}
