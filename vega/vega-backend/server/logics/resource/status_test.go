// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestHasAvailableLocalIndex(t *testing.T) {
	assert.False(t, HasAvailableLocalIndex(nil))
	assert.True(t, HasAvailableLocalIndex(&interfaces.Resource{
		LocalIndexName:   "vega-build-abc",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusReadOnly,
	}))
	assert.False(t, HasAvailableLocalIndex(&interfaces.Resource{
		LocalIndexName:   "vega-build-abc",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusStale,
	}))
	assert.False(t, HasAvailableLocalIndex(&interfaces.Resource{
		LocalIndexName:   "vega-build-abc",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusUnavailable,
	}))
	assert.False(t, HasAvailableLocalIndex(&interfaces.Resource{
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
	}))
	assert.True(t, HasAvailableLocalIndex(&interfaces.Resource{
		LocalIndexName:   "vega-build-abc",
		LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
	}))
}

func TestHasWritableLocalIndex(t *testing.T) {
	resource := &interfaces.Resource{LocalIndexName: "vega-build-abc"}
	for _, status := range []string{interfaces.ResourceLocalIndexStatusReadOnly,
		interfaces.ResourceLocalIndexStatusStale, interfaces.ResourceLocalIndexStatusUnavailable} {
		resource.LocalIndexStatus = status
		assert.False(t, HasWritableLocalIndex(resource), status)
	}
	resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusAvailable
	assert.True(t, HasWritableLocalIndex(resource))
	resource.LocalIndexName = ""
	assert.False(t, HasWritableLocalIndex(resource))
}

func TestSupportsIndexBuild(t *testing.T) {
	for _, tc := range []struct {
		name             string
		resource         *interfaces.Resource
		full             bool
		incremental      bool
		keys             bool
		readResourceData bool
	}{
		{name: "table", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryTable}, full: true, incremental: true, keys: true},
		{name: "api", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryAPI}, full: true, readResourceData: true},
		{name: "query", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query"}, full: true, readResourceData: true},
		{name: "composite", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView, LogicType: "composite"}, full: true, readResourceData: true},
		{name: "derived", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryLogicalView, LogicalType: "derived"}},
		{name: "index", resource: &interfaces.Resource{Category: interfaces.ResourceCategoryIndex}},
		{name: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.full, SupportsIndexBuild(tc.resource, interfaces.BuildTaskExecuteTypeFull))
			assert.Equal(t, tc.incremental, SupportsIndexBuild(tc.resource, interfaces.BuildTaskExecuteTypeIncremental))
			assert.Equal(t, tc.keys, SupportsIndexBuild(tc.resource, interfaces.BuildTaskExecuteTypeKeys))
			assert.False(t, SupportsIndexBuild(tc.resource, "unknown"))
			assert.Equal(t, tc.readResourceData, UsesResourceDataForIndexBuild(tc.resource))
		})
	}
}

func TestShouldIgnoreLocalIndex(t *testing.T) {
	for _, tc := range []struct {
		name        string
		category    string
		logicalType string
		params      *interfaces.ResourceDataQueryParams
		want        bool
	}{
		{name: "no query", category: interfaces.ResourceCategoryTable},
		{name: "ordinary table query", category: interfaces.ResourceCategoryTable, params: &interfaces.ResourceDataQueryParams{}},
		{name: "explicit bypass", category: interfaces.ResourceCategoryTable, params: &interfaces.ResourceDataQueryParams{IgnoreLocalIndex: new(true)}, want: true},
		{name: "exact table", category: interfaces.ResourceCategoryTable, params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count_distinct", AllowApproximate: new(false)}}, want: true},
		{name: "exact query view", category: interfaces.ResourceCategoryLogicalView, logicalType: "query", params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count_distinct", AllowApproximate: new(false)}}, want: true},
		{
			name: "query view count star", category: interfaces.ResourceCategoryLogicalView, logicalType: "query", want: true,
			params: &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: "*", Aggr: "count"},
			},
		},
		{
			name: "sorted composite aggregation cursor", category: interfaces.ResourceCategoryLogicalView, logicalType: "composite", want: true,
			params: &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: "amount", Aggr: "sum", Alias: "total"},
				GroupBy:     []*interfaces.GroupByItem{{Property: "region"}},
				Sort:        []*interfaces.SortField{{Field: "total", Direction: "DESC"}},
				Paging:      interfaces.PagingRequest{Mode: interfaces.PagingModeCursor, Limit: 1},
			},
		},
		{
			name: "query view grouping without a metric", category: interfaces.ResourceCategoryLogicalView, logicalType: "query", want: true,
			params: &interfaces.ResourceDataQueryParams{GroupBy: []*interfaces.GroupByItem{{Property: "region"}}},
		},
		{name: "api exact also supports the index", category: interfaces.ResourceCategoryAPI, params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count_distinct", AllowApproximate: new(false)}}},
		{name: "unsorted API cursor", category: interfaces.ResourceCategoryAPI, params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor}}, want: true},
		{name: "unsorted composite cursor", category: interfaces.ResourceCategoryLogicalView, logicalType: "composite", params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor}}, want: true},
		{name: "unsorted API single page", category: interfaces.ResourceCategoryAPI, params: &interfaces.ResourceDataQueryParams{Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeSingle}}},
		{name: "index has no separate source", category: interfaces.ResourceCategoryIndex, params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count_distinct", AllowApproximate: new(false)}}},
		{name: "dataset has no separate source", category: interfaces.ResourceCategoryDataset, params: &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Aggr: "count_distinct", AllowApproximate: new(false)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ShouldIgnoreLocalIndex(&interfaces.Resource{Category: tc.category, LogicalType: tc.logicalType}, tc.params))
		})
	}
}

func TestShouldIgnoreLocalIndexForCursorWithoutSortablePrimaryKey(t *testing.T) {
	params := &interfaces.ResourceDataQueryParams{
		Paging: interfaces.PagingRequest{Mode: interfaces.PagingModeCursor},
		Sort:   []*interfaces.SortField{{Field: interfaces.FieldScore, Direction: interfaces.DESC_DIRECTION}},
	}
	for _, tc := range []struct {
		name     string
		property *interfaces.Property
		want     bool
		withID   bool
	}{
		{name: "no configured primary key", want: true},
		{name: "explicit document ID provides a unique sort without a primary key", withID: true},
		{name: "millisecond timestamp is sortable but may tie", property: &interfaces.Property{Name: "observed", Type: interfaces.DataType_Timestamp}, want: true},
		{name: "document ID breaks timestamp ties", property: &interfaces.Property{Name: "observed", Type: interfaces.DataType_Timestamp}, withID: true},
		{name: "a public field named _id may shadow the document ID", property: &interfaces.Property{Name: interfaces.FieldID, Type: interfaces.DataType_Timestamp}, withID: true, want: true},
		{name: "numeric primary key", property: &interfaces.Property{Name: "id", Type: interfaces.DataType_Integer}},
		{name: "string primary key", property: &interfaces.Property{Name: "id", Type: interfaces.DataType_String}},
		{
			name: "string key with ignore_above", want: true,
			property: &interfaces.Property{
				Name: "id", Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 5},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, category := range []string{interfaces.ResourceCategoryAPI, interfaces.ResourceCategoryLogicalView} {
				res := &interfaces.Resource{Category: category, LogicalType: "query"}
				request := *params
				if tc.property != nil {
					res.IndexConfig = &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{tc.property.Name}}
					res.SchemaDefinition = []*interfaces.Property{tc.property}
				}
				if tc.withID {
					request.Sort = []*interfaces.SortField{{Field: interfaces.FieldID, Direction: interfaces.ASC_DIRECTION}}
				}
				assert.Equal(t, tc.want, ShouldIgnoreLocalIndex(res, &request), category)
			}
		})
	}
}

func TestEnsureResourceQueryable(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name        string
		resource    *interfaces.Resource
		wantWarn    bool
		wantErr     bool
		wantErrCode string
	}{
		{name: "nil resource passes", resource: nil},
		{
			name:     "active passes silently",
			resource: &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		},
		{
			name:     "deprecated warns",
			resource: &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "n1"}, Enabled: true, Status: interfaces.ResourceStatusDeprecated, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
			wantWarn: true,
		},
		{
			name:        "disabled blocks",
			resource:    &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Enabled: false},
			wantErr:     true,
			wantErrCode: verrors.VegaBackend_Resource_NotQueryable,
		},
		{
			name:        "stale blocks",
			resource:    &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Status: interfaces.ResourceStatusStale},
			wantErr:     true,
			wantErrCode: verrors.VegaBackend_Resource_NotQueryable,
		},
		{
			name: "stale takes precedence over missing",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "r1"},
				Enabled:            true,
				Status:             interfaces.ResourceStatusStale,
				LastDiscoverStatus: interfaces.DiscoverStatusMissing,
				SchemaDefinition:   []*interfaces.Property{{Name: "id"}},
			},
			wantErr:     true,
			wantErrCode: verrors.VegaBackend_Resource_NotQueryable,
		},
		{
			name: "disabled takes precedence over missing",
			resource: &interfaces.Resource{
				EntityMetadata:     interfaces.EntityMetadata{ID: "r1"},
				Enabled:            false,
				Status:             interfaces.ResourceStatusActive,
				LastDiscoverStatus: interfaces.DiscoverStatusMissing,
				SchemaDefinition:   []*interfaces.Property{{Name: "id"}},
			},
			wantErr:     true,
			wantErrCode: verrors.VegaBackend_Resource_NotQueryable,
		},
		{
			name:     "unknown status passes (forward compat)",
			resource: &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Enabled: true, Status: "unknown_future_status", SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := EnsureResourceQueryable(ctx, tc.resource)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				var he *httperrors.HTTPError
				if !errors.As(err, &he) {
					t.Fatalf("expected *httperrors.HTTPError, got %T", err)
				}
				if he.HTTPCode != http.StatusConflict {
					t.Errorf("expected status 409, got %d", he.HTTPCode)
				}
				if he.ErrorCode != tc.wantErrCode {
					t.Errorf("expected error code %q, got %q", tc.wantErrCode, he.ErrorCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantWarn && w == "" {
				t.Errorf("expected warning, got empty")
			}
			if !tc.wantWarn && w != "" {
				t.Errorf("expected no warning, got %q", w)
			}
		})
	}
}

func TestEnsureResourcesQueryable(t *testing.T) {
	ctx := context.Background()

	t.Run("all active produces no warnings", func(t *testing.T) {
		ws, err := EnsureResourcesQueryable(ctx, []*interfaces.Resource{
			{EntityMetadata: interfaces.EntityMetadata{ID: "a"}, Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
			{EntityMetadata: interfaces.EntityMetadata{ID: "b"}, Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ws) != 0 {
			t.Errorf("expected no warnings, got %v", ws)
		}
	})

	t.Run("mixed active + deprecated returns deprecated warning", func(t *testing.T) {
		ws, err := EnsureResourcesQueryable(ctx, []*interfaces.Resource{
			{EntityMetadata: interfaces.EntityMetadata{ID: "a"}, Enabled: true, Status: interfaces.ResourceStatusActive, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
			{EntityMetadata: interfaces.EntityMetadata{ID: "b", Name: "n"}, Enabled: true, Status: interfaces.ResourceStatusDeprecated, SchemaDefinition: []*interfaces.Property{{Name: "id"}}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ws) != 1 {
			t.Fatalf("expected 1 warning, got %d (%v)", len(ws), ws)
		}
	})

	t.Run("any disabled in slice fails fast", func(t *testing.T) {
		_, err := EnsureResourcesQueryable(ctx, []*interfaces.Resource{
			{EntityMetadata: interfaces.EntityMetadata{ID: "a"}, Enabled: true, Status: interfaces.ResourceStatusActive},
			{EntityMetadata: interfaces.EntityMetadata{ID: "b"}, Enabled: false, Status: interfaces.ResourceStatusActive},
			{EntityMetadata: interfaces.EntityMetadata{ID: "c"}, Enabled: true, Status: interfaces.ResourceStatusActive},
		})
		if err == nil {
			t.Fatal("expected error from disabled resource")
		}
	})

	t.Run("stale also blocks", func(t *testing.T) {
		_, err := EnsureResourcesQueryable(ctx, []*interfaces.Resource{
			{EntityMetadata: interfaces.EntityMetadata{ID: "a"}, Status: interfaces.ResourceStatusStale},
		})
		if err == nil {
			t.Fatal("expected error from stale resource")
		}
	})
}
