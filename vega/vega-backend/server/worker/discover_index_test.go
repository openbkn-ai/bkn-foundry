// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

func TestOpenSearchSubFieldFeatures(t *testing.T) {
	t.Run("maps opensearch sub field types to features", func(t *testing.T) {
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, osSubFieldTypeToFeatureType("keyword"))
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, osSubFieldTypeToFeatureType("constant_keyword"))
		assert.Empty(t, osSubFieldTypeToFeatureType("wildcard"))
		assert.Empty(t, osSubFieldTypeToFeatureType("icu_collation_keyword"))
		assert.Equal(t, interfaces.PropertyFeatureType_Fulltext, osSubFieldTypeToFeatureType("match_only_text"))
		assert.Empty(t, osSubFieldTypeToFeatureType("dense_vector"))
		assert.Equal(t, interfaces.PropertyFeatureType_Fulltext, osSubFieldTypeToFeatureType("text"))
		assert.Equal(t, interfaces.PropertyFeatureType_Vector, osSubFieldTypeToFeatureType("knn_vector"))
		assert.Empty(t, osSubFieldTypeToFeatureType("object"))
	})

	t.Run("keeps raw keyword when specialized subfields precede it", func(t *testing.T) {
		features := buildSubFieldFeatures("title", []interfaces.IndexSubFieldMeta{
			{Name: "de", Type: "icu_collation_keyword"},
			{Name: "grep", Type: "wildcard"},
			{Name: "raw", Type: "keyword", Attributes: map[string]any{"ignore_above": 256}},
		})
		require.Len(t, features, 1)
		assert.Equal(t, "raw", features[0].FeatureName)
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, features[0].FeatureType)
		assert.Equal(t, map[string]any{"ignore_above": 256}, features[0].Config)
	})

	t.Run("builds supported sub field features", func(t *testing.T) {
		features := buildSubFieldFeatures("title", []interfaces.IndexSubFieldMeta{
			{Name: "keyword", Type: "keyword", Attributes: map[string]any{"ignore_above": 256}},
			{Name: "text", Type: "text", Attributes: map[string]any{"analyzer": "ik_max_word"}},
			{Name: "raw_object", Type: "object"},
		})

		require.Len(t, features, 2)
		assert.Equal(t, "keyword", features[0].FeatureName)
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, features[0].FeatureType)
		assert.Equal(t, map[string]any{"ignore_above": 256}, features[0].Config)
		assert.Equal(t, "text", features[1].FeatureName)
		assert.Equal(t, interfaces.PropertyFeatureType_Fulltext, features[1].FeatureType)
	})
}

func TestReconcileIndexResources(t *testing.T) {
	t.Run("creates new index resource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)
		created := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "idx-a", Category: interfaces.ResourceCategoryIndex}

		rs.EXPECT().Create(gomock.Any(), gomock.Any()).Times(0)
		rs.EXPECT().InternalCreate(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.CreateResourceRequest{})).
			DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
				assert.Empty(t, req.SchemaDefinition)
				assert.Equal(t, "catalog-1", req.CatalogID)
				require.NotNil(t, req.Builtin)
				assert.True(t, *req.Builtin)
				assert.Equal(t, "idx-a", req.Name)
				assert.Equal(t, interfaces.ResourceCategoryIndex, req.Category)
				assert.Equal(t, "idx-a", req.SourceIdentifier)
				return created, nil
			})
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusNew).Return(nil)

		result, items, err := dh.reconcileIndexResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}, Builtin: true},
			[]*interfaces.IndexMeta{{Name: "idx-a"}}, nil)

		require.NoError(t, err)
		assert.Equal(t, 1, result.NewCount)
		require.Len(t, items, 1)
		assert.Equal(t, "idx-a", items[0].indexMeta.Name)
		assert.Equal(t, interfaces.DiscoverStatusNew, items[0].resource.LastDiscoverStatus)
	})

	t.Run("restores stale existing index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		rs.EXPECT().UpdateStatus(gomock.Any(), "r1", interfaces.ResourceStatusActive, "").Return(nil)
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusRestored).Return(nil)

		result, items, err := dh.reconcileIndexResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}},
			[]*interfaces.IndexMeta{{Name: "idx-a"}},
			[]*interfaces.Resource{{
				EntityMetadata:   interfaces.EntityMetadata{ID: "r1"},
				SourceIdentifier: "idx-a",
				Category:         interfaces.ResourceCategoryIndex,
				Status:           interfaces.ResourceStatusStale,
			}})

		require.NoError(t, err)
		assert.Equal(t, 1, result.RestoredCount)
		require.Len(t, items, 1)
		assert.False(t, items[0].markAfterEnrich)
		assert.Equal(t, interfaces.ResourceStatusActive, items[0].resource.Status)
	})

	t.Run("marks missing active index as stale", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusMissing).Return(nil)
		rs.EXPECT().UpdateStatus(gomock.Any(), "r1", interfaces.ResourceStatusStale, "").Return(nil)

		result, items, err := dh.reconcileIndexResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "catalog-1"}},
			nil,
			[]*interfaces.Resource{{
				EntityMetadata:   interfaces.EntityMetadata{ID: "r1"},
				SourceIdentifier: "idx-a",
				Category:         interfaces.ResourceCategoryIndex,
				Enabled:          true,
				Status:           interfaces.ResourceStatusActive,
			}})

		require.NoError(t, err)
		assert.Equal(t, 1, result.StaleCount)
		assert.Empty(t, items)
	})
}

func TestEnrichIndexMetadataContinuesWhenOneIndexFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	inaccessible := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "unavailable", LastDiscoverStatus: interfaces.DiscoverStatusNew}
	accessible := &interfaces.Resource{
		EntityMetadata:     interfaces.EntityMetadata{ID: "r2"},
		SourceIdentifier:   "products",
		LastDiscoverStatus: interfaces.DiscoverStatusNew,
		StatusMessage:      "discover metadata failed: previous failure",
		SourceMetadata:     map[string]any{"original_name": "products"},
	}
	connector := vmock.NewMockIndexConnector(ctrl)
	connector.EXPECT().
		GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "unavailable"}).
		Return(errors.New("permission denied"))
	connector.EXPECT().
		GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "products"}).
		DoAndReturn(func(_ context.Context, index *interfaces.IndexMeta) error {
			index.Mapping = map[string]interfaces.IndexFieldMeta{
				"id": {Name: "id", Type: "long"},
			}
			return nil
		})
	connector.EXPECT().MapType("long").Return(interfaces.DataType_Integer)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) error {
			assert.Equal(t, "r1", resource.ID)
			assert.Equal(t, interfaces.DiscoverStatusError, resource.LastDiscoverStatus)
			assert.NotEmpty(t, resource.StatusMessage)
			return nil
		})
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) error {
			assert.Equal(t, "r2", resource.ID)
			require.Len(t, resource.SchemaDefinition, 1)
			assert.Equal(t, "id", resource.SchemaDefinition[0].Name)
			assert.Equal(t, interfaces.DataType_Integer, resource.SchemaDefinition[0].Type)
			assert.Empty(t, resource.StatusMessage)
			return nil
		})

	result := &interfaces.DiscoverResult{}
	err := dh.enrichIndexMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []indexDiscoverItem{
		{resource: inaccessible, indexMeta: &interfaces.IndexMeta{Name: "unavailable"}},
		{resource: accessible, indexMeta: &interfaces.IndexMeta{Name: "products"}},
	}, result, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
	assert.Equal(t, 1, result.FailedCount)
}

func TestEnrichIndexMetadataPreservesBusinessMetadata(t *testing.T) {
	t.Run("does not preserve a previous type default as a stored override", func(t *testing.T) {
		for _, nextType := range []string{interfaces.DataType_Binary, interfaces.DataType_Integer} {
			t.Run(nextType, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				rs := vmock.NewMockResourceService(ctrl)
				connector := vmock.NewMockIndexConnector(ctrl)
				nextDefault := (&interfaces.Property{Type: nextType}).EffectiveFilterable()
				previousType := interfaces.DataType_Integer
				if nextType == interfaces.DataType_Integer {
					previousType = interfaces.DataType_Binary
				}
				property := &interfaces.Property{Name: "field", Type: previousType}
				property.SetDefaultFilterable()
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SchemaDefinition: []*interfaces.Property{property}}
				index := &interfaces.IndexMeta{Name: "orders"}
				connector.EXPECT().GetIndexMeta(gomock.Any(), index).DoAndReturn(
					func(_ context.Context, metadata *interfaces.IndexMeta) error {
						metadata.Mapping = map[string]interfaces.IndexFieldMeta{
							"field": {Name: "field", Type: "new_source_type", Filterable: &nextDefault},
						}
						return nil
					})
				connector.EXPECT().MapType("new_source_type").Return(nextType)
				rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) error {
						require.Len(t, got.SchemaDefinition, 1)
						assert.Equal(t, nextType, got.SchemaDefinition[0].Type)
						require.NotNil(t, got.SchemaDefinition[0].Filterable)
						assert.Equal(t, nextDefault, *got.SchemaDefinition[0].Filterable)
						return nil
					})
				require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichIndexMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
					[]indexDiscoverItem{{resource: resource, indexMeta: index}}, &interfaces.DiscoverResult{},
					&discoverTaskReconcileProgress{lastProgress: 95}))
			})
		}
	})

	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "r1"},
		SourceIdentifier: "products",
		SchemaDefinition: []*interfaces.Property{{
			Name:         "title",
			OriginalName: "title",
			DisplayName:  "商品标题",
			Description:  "人工字段说明",
			Features: []interfaces.PropertyFeature{{
				FeatureName: "fulltext",
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
			}, {
				FeatureName: "title.legacy",
				FeatureType: interfaces.PropertyFeatureType_Keyword,
				IsNative:    true,
			}},
		}},
	}
	connector := vmock.NewMockIndexConnector(ctrl)
	connector.EXPECT().
		GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "products"}).
		DoAndReturn(func(_ context.Context, index *interfaces.IndexMeta) error {
			index.Mapping = map[string]interfaces.IndexFieldMeta{
				"title": {
					Name:       "title",
					Type:       "text",
					Attributes: map[string]any{"type": "text", "analyzer": "standard"},
					SubFields: []interfaces.IndexSubFieldMeta{{
						Name:       "keyword",
						Type:       "keyword",
						Attributes: map[string]any{"ignore_above": 256, "doc_values": false},
					}},
				},
			}
			return nil
		})
	connector.EXPECT().MapType("text").Return(interfaces.DataType_Text)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			require.Len(t, updated.SchemaDefinition, 1)
			field := updated.SchemaDefinition[0]
			assert.Equal(t, "title", field.Name)
			assert.Equal(t, "title", field.OriginalName)
			assert.Equal(t, "商品标题", field.DisplayName)
			assert.Equal(t, "人工字段说明", field.Description)
			assert.Equal(t, interfaces.DataType_Text, field.Type)
			assert.Equal(t, "text", field.OriginalType)
			assert.Equal(t, map[string]any{"analyzer": "standard"}, field.Attributes)
			fields, err := index.FieldMetadata(updated)
			require.NoError(t, err)
			require.Len(t, fields["title"].SubFields, 1)
			assert.Equal(t, false, fields["title"].SubFields[0].Attributes["doc_values"])
			assert.Equal(t, []interfaces.PropertyFeature{{
				FeatureName: "fulltext",
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
			}, {
				FeatureName: "keyword",
				DisplayName: "keyword",
				FeatureType: interfaces.PropertyFeatureType_Keyword,
				IsNative:    true,
				Config:      map[string]any{"ignore_above": 256, "doc_values": false},
			}}, field.Features)
			return nil
		})

	err := dh.enrichIndexMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []indexDiscoverItem{{
		resource:  resource,
		indexMeta: &interfaces.IndexMeta{Name: "products"},
	}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
}

func TestEnrichIndexMetadataSynchronizesFieldDescriptions(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{
			ID:          "r1",
			Description: "人工索引说明",
		},
		SourceMetadata: map[string]any{
			"description":          "",
			"original_description": "legacy comment",
			"original_name":        "legacy-name",
		},
		SchemaDefinition: []*interfaces.Property{
			{Name: "empty", OriginalName: "empty", Description: ""},
			{Name: "source", OriginalName: "source", Description: "旧字段说明", OriginalDescription: "旧字段说明"},
			{Name: "manual", OriginalName: "manual", Description: "人工字段说明", OriginalDescription: "旧字段说明"},
		},
	}
	connector := vmock.NewMockIndexConnector(ctrl)
	connector.EXPECT().
		GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "products"}).
		DoAndReturn(func(_ context.Context, index *interfaces.IndexMeta) error {
			index.MappingMeta = map[string]any{"description": "新 mapping 说明", "owner": "search-team"}
			index.ObjectFields = []string{"payload"}
			index.Mapping = map[string]interfaces.IndexFieldMeta{
				"empty":  {Name: "empty", Type: "keyword", Description: "新字段说明"},
				"source": {Name: "source", Type: "keyword", Description: "新字段说明"},
				"manual": {Name: "manual", Type: "keyword", Description: "新字段说明"},
			}
			return nil
		})
	connector.EXPECT().MapType("keyword").Return(interfaces.DataType_String).Times(3)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			assert.Equal(t, "人工索引说明", updated.Description)
			assert.Equal(t, "", updated.SourceMetadata["description"])
			assert.NotContains(t, updated.SourceMetadata, "original_description")
			assert.NotContains(t, updated.SourceMetadata, "original_name")
			assert.Equal(t, map[string]any{"description": "新 mapping 说明", "owner": "search-team"}, updated.SourceMetadata["mapping_meta"])
			assert.Equal(t, []any{"payload"}, updated.SourceMetadata["object_fields"])
			fields := make(map[string]*interfaces.Property, len(updated.SchemaDefinition))
			for _, field := range updated.SchemaDefinition {
				fields[field.Name] = field
			}
			assert.NotContains(t, fields, "payload")
			assert.Equal(t, "新字段说明", fields["empty"].Description)
			assert.Equal(t, "新字段说明", fields["source"].Description)
			assert.Equal(t, "新字段说明", fields["source"].OriginalDescription)
			assert.Equal(t, "人工字段说明", fields["manual"].Description)
			assert.Equal(t, "新字段说明", fields["manual"].OriginalDescription)
			return nil
		})

	err := dh.enrichIndexMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []indexDiscoverItem{{
		resource:  resource,
		indexMeta: &interfaces.IndexMeta{Name: "products"},
	}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
}

func TestEnrichIndexMetadataPreservesPhysicalVectorBindings(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockIndexConnector(ctrl)
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "index-1"},
		Category:         interfaces.ResourceCategoryIndex,
		SourceIdentifier: "documents",
		SchemaDefinition: []*interfaces.Property{
			{
				Name: "profile.embedding", OriginalName: "profile.embedding", Type: interfaces.DataType_Vector, OriginalType: "knn_vector",
				Attributes: map[string]any{"dimension": 512},
				Features: []interfaces.PropertyFeature{{
					FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
					Config: map[string]any{"embedding_model": "model-1", "dimension": 512},
				}},
			},
			{
				Name: "owned_vector", OriginalName: "owned_vector", Type: interfaces.DataType_Vector, OriginalType: "knn_vector",
				Features: []interfaces.PropertyFeature{{
					FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": ""},
				}},
			},
			{
				Name: "title", OriginalName: "title", Type: interfaces.DataType_Text, OriginalType: "text",
				Features: []interfaces.PropertyFeature{{
					FeatureName: "encoded", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
					Config: map[string]any{"dimension": 256},
				}},
			},
		},
	}
	connector.EXPECT().GetIndexMeta(gomock.Any(), &interfaces.IndexMeta{Name: "documents"}).
		DoAndReturn(func(_ context.Context, metadata *interfaces.IndexMeta) error {
			metadata.Mapping = map[string]interfaces.IndexFieldMeta{
				"profile.embedding": {Name: "profile.embedding", Type: "knn_vector", Attributes: map[string]any{"dimension": 768}},
				"owned_vector":      {Name: "owned_vector", Type: "knn_vector", Attributes: map[string]any{"dimension": 512}},
				"title": {Name: "title", Type: "text", SubFields: []interfaces.IndexSubFieldMeta{{
					Name: "encoded", Type: "knn_vector", Attributes: map[string]any{"dimension": 384},
				}}},
			}
			return nil
		})
	connector.EXPECT().MapType("knn_vector").Return(interfaces.DataType_Vector).Times(2)
	connector.EXPECT().MapType("text").Return(interfaces.DataType_Text)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, got *interfaces.Resource, _ int64) error {
			require.Len(t, got.SchemaDefinition, 3)
			owned, binding, title := got.SchemaDefinition[0], got.SchemaDefinition[1], got.SchemaDefinition[2]
			assert.Equal(t, []interfaces.PropertyFeature{{
				FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": ""},
			}}, owned.Features)
			assert.Equal(t, 768, binding.Attributes["dimension"])
			assert.Equal(t, []interfaces.PropertyFeature{{
				FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"embedding_model": "model-1"},
			}}, binding.Features)
			assert.Equal(t, []interfaces.PropertyFeature{{
				FeatureName: "encoded", DisplayName: "encoded", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
				Config: map[string]any{"dimension": 384},
			}}, title.Features)
			return nil
		})

	require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichIndexMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
		[]indexDiscoverItem{{resource: resource, indexMeta: &interfaces.IndexMeta{Name: "documents"}}},
		&interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95}))
}

func TestEnrichIndexMetadataPreservesNativeKeywordConfigAndAliases(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockIndexConnector(ctrl)
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}
	connector.EXPECT().GetIndexMeta(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, index *interfaces.IndexMeta) error {
			index.Mapping = map[string]interfaces.IndexFieldMeta{
				"age_alias": {Type: "alias", ResolvedType: "long",
					Attributes: map[string]any{"type": "alias", "path": "profile.age"}},
				"code": {
					Type:       "keyword",
					Attributes: map[string]any{"type": "keyword", "ignore_above": 256},
					SubFields: []interfaces.IndexSubFieldMeta{
						{Name: "search", Type: "match_only_text", Attributes: map[string]any{"analyzer": "standard"}},
						{Name: "short", Type: "keyword", Attributes: map[string]any{"ignore_above": 8}},
					},
				},
				"code_alias": {Type: "alias", ResolvedType: "keyword",
					Attributes: map[string]any{"type": "alias", "path": "code"}},
			}
			return nil
		})
	connector.EXPECT().MapType("long").Return(interfaces.DataType_Integer)
	connector.EXPECT().MapType("keyword").Return(interfaces.DataType_String).Times(2)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			require.Len(t, updated.SchemaDefinition, 3)
			ageAlias := updated.SchemaDefinition[0]
			assert.Equal(t, interfaces.DataType_Integer, ageAlias.Type)
			assert.Equal(t, "alias", ageAlias.OriginalType)
			assert.Equal(t, "age_alias", ageAlias.Name)
			assert.Equal(t, "age_alias", ageAlias.OriginalName)
			assert.Equal(t, map[string]any{"path": "profile.age"}, ageAlias.Attributes)

			code := updated.SchemaDefinition[1]
			assert.Equal(t, "code", code.Name)
			assert.Equal(t, interfaces.DataType_String, code.Type)
			assert.Equal(t, "keyword", code.OriginalType)
			assert.Equal(t, map[string]any{"ignore_above": 256}, code.Attributes)
			assert.Equal(t, []interfaces.PropertyFeature{
				{
					FeatureName: "search", DisplayName: "search", FeatureType: interfaces.PropertyFeatureType_Fulltext,
					IsNative: true, Config: map[string]any{"analyzer": "standard"},
				},
				{
					FeatureName: "short", DisplayName: "short", FeatureType: interfaces.PropertyFeatureType_Keyword,
					IsNative: true, Config: map[string]any{"ignore_above": 8},
				},
			}, code.Features)

			codeAlias := updated.SchemaDefinition[2]
			assert.Equal(t, "code_alias", codeAlias.Name)
			assert.Equal(t, interfaces.DataType_String, codeAlias.Type)
			assert.Equal(t, "alias", codeAlias.OriginalType)
			assert.Equal(t, map[string]any{"path": "code"}, codeAlias.Attributes)
			assert.Empty(t, codeAlias.Features)
			return nil
		})
	worker := &DiscoverTaskWorker{rs: rs}
	err := worker.enrichIndexMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
		[]indexDiscoverItem{{resource: resource, indexMeta: &interfaces.IndexMeta{Name: "products"}}},
		&interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})
	require.NoError(t, err)
}

func TestEnrichIndexMetadataReservesMissingFeatureTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockIndexConnector(ctrl)
	index := &interfaces.IndexMeta{Name: "products", Mapping: map[string]interfaces.IndexFieldMeta{
		"label":         {Name: "label", Type: "keyword"},
		"field_score":   {Name: "field_score", Type: "keyword"},
		"field_score_2": {Name: "field_score_2", Type: "keyword"},
	}}
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "r1"},
		Category:       interfaces.ResourceCategoryIndex,
		SchemaDefinition: []*interfaces.Property{
			{Name: "field_score", OriginalName: "_score", Type: interfaces.DataType_String, OriginalType: "keyword"},
			{
				Name: "label", OriginalName: "label", Type: interfaces.DataType_String, OriginalType: "keyword",
				Features: []interfaces.PropertyFeature{
					{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "field_score"},
				},
			},
		},
	}
	connector.EXPECT().GetIndexMeta(gomock.Any(), index).Return(nil).Times(2)
	connector.EXPECT().MapType("keyword").Return(interfaces.DataType_String).Times(6)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
			require.Len(t, saved.SchemaDefinition, 3)
			assert.Equal(t, "field_score_3", saved.SchemaDefinition[0].Name)
			assert.Equal(t, "field_score_2", saved.SchemaDefinition[1].Name)
			label := saved.SchemaDefinition[2]
			assert.Equal(t, "label", label.Name)
			require.Len(t, label.Features, 1)
			assert.Equal(t, "field_score", label.Features[0].RefProperty)
			require.Error(t, validateBuildTaskSchemaFeatures(interfaces.ResourceCategoryIndex, saved.SchemaDefinition))
			return nil
		}).Times(2)

	worker := &DiscoverTaskWorker{rs: rs}
	for range 2 {
		require.NoError(t, worker.enrichIndexMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
			[]indexDiscoverItem{{resource: resource, indexMeta: index, markAfterEnrich: true}}, &interfaces.DiscoverResult{},
			&discoverTaskReconcileProgress{lastProgress: 95}))
	}
}

func TestEnrichIndexMetadataKeepsUnchangedStatusWhenRepairingPublicName(t *testing.T) {
	index := &interfaces.IndexMeta{
		Name:         "products",
		ObjectFields: []string{"field_score"},
		Mapping: map[string]interfaces.IndexFieldMeta{
			"label":  {Name: "label", Type: "keyword", SubFields: []interfaces.IndexSubFieldMeta{{Name: "label.text", Type: "text"}}},
			"_score": {Name: "_score", Type: "keyword"},
		},
	}
	snapshot, err := jsoncodec.Marshal(index)
	require.NoError(t, err)
	var metadata map[string]any
	require.NoError(t, jsoncodec.Unmarshal(snapshot, &metadata))
	index.Description = "New source description"
	resource := &interfaces.Resource{
		EntityMetadata:   interfaces.EntityMetadata{ID: "r1"},
		Category:         interfaces.ResourceCategoryIndex,
		SourceIdentifier: index.Name,
		SourceMetadata:   metadata,
		SchemaDefinition: []*interfaces.Property{
			{
				Name: "label", OriginalName: "label", Type: interfaces.DataType_String, OriginalType: "keyword",
				Features: []interfaces.PropertyFeature{
					{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "_score"},
				},
			},
			{Name: "_score", OriginalName: "_score", Type: interfaces.DataType_String, OriginalType: "keyword"},
		},
	}
	storedLabel := resource.SchemaDefinition[0]
	ctrl := gomock.NewController(t)
	connector := vmock.NewMockIndexConnector(ctrl)
	connector.EXPECT().GetIndexMeta(gomock.Any(), index).Return(nil)
	connector.EXPECT().MapType("keyword").Return(interfaces.DataType_String).Times(2)
	rs := vmock.NewMockResourceService(ctrl)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, int64(0)).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
			assert.Equal(t, interfaces.DiscoverStatusUnchanged, saved.LastDiscoverStatus)
			assert.Equal(t, "New source description", saved.SourceMetadata["description"])
			require.Len(t, saved.SchemaDefinition, 2)
			score, label := saved.SchemaDefinition[0], saved.SchemaDefinition[1]
			assert.Equal(t, "label", label.Name)
			assert.Equal(t, "field_score_2", score.Name)
			assert.Equal(t, "_score", score.OriginalName)
			assert.Equal(t, []interfaces.PropertyFeature{
				{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "field_score_2"},
				{FeatureName: "label.text", DisplayName: "label.text", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsNative: true},
			}, label.Features)
			assert.NoError(t, validateBuildTaskSchemaFeatures(interfaces.ResourceCategoryIndex, saved.SchemaDefinition))
			assert.Equal(t, "_score", storedLabel.Features[0].RefProperty)
			return nil
		})

	result := &interfaces.DiscoverResult{}
	worker := &DiscoverTaskWorker{rs: rs}
	task := &interfaces.DiscoverTask{DiscoverActions: &interfaces.DiscoverActions{Refresh: true}}
	items := []indexDiscoverItem{{resource: resource, indexMeta: index, markAfterEnrich: true}}
	require.NoError(t, worker.enrichIndexMetadata(t.Context(), task, connector, items, result,
		&discoverTaskReconcileProgress{lastProgress: 95}))
	assert.Equal(t, 1, result.UnchangedCount)
	assert.Zero(t, result.UpdatedCount)
}

func TestDiscoverTaskWorkerEnrichResourceIndexRowCount(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		single                   bool
		count                    int64
		countErr, saveErr        error
		failed, skipped, updated int
		code                     string
	}{
		{name: "query failure does not save", countErr: context.DeadlineExceeded, failed: 1, code: "timeout"},
		{name: "unsupported batch resource is skipped", countErr: interfaces.ErrRowCountUnavailable, skipped: 1},
		{name: "unsupported single resource fails", single: true, countErr: interfaces.ErrRowCountUnavailable, failed: 1, code: "count_unavailable"},
		{name: "negative count does not save", count: -1, failed: 1, code: "invalid_count"},
		{name: "save failure is not skipped", count: 4, saveErr: interfaces.ErrRowCountUnavailable, failed: 1, code: "save_failed"},
		{name: "save failure", count: 4, saveErr: errors.New("write failed"), failed: 1, code: "save_failed"},
		{name: "empty index is successfully saved", updated: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			connector := vmock.NewMockIndexConnector(ctrl)
			rs := vmock.NewMockResourceService(ctrl)
			oldCount, oldTime := int64(9), int64(10)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "Products"}, RowCount: &oldCount, RowCountTime: &oldTime}
			meta := &interfaces.IndexMeta{Name: "products"}
			task := &interfaces.DiscoverTask{}
			if tc.single {
				task.ResourceID = resource.ID
			}
			connector.EXPECT().CountRows(gomock.Any(), meta).Return(tc.count, tc.countErr)
			if tc.countErr == nil && tc.count >= 0 {
				rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resource, tc.count, gomock.Any()).Return(tc.saveErr)
			}
			result := &interfaces.DiscoverResult{}
			err := (&DiscoverTaskWorker{rs: rs}).enrichResourceIndexRowCount(context.Background(), task, resource, connector, meta, result)
			require.NoError(t, err)
			assert.Equal(t, tc.failed, result.FailedCount)
			assert.Equal(t, tc.skipped, result.SkippedCount)
			assert.Equal(t, tc.updated, result.UpdatedCount)
			require.Len(t, result.Failures, tc.failed)
			if tc.failed > 0 {
				assert.Equal(t, tc.code, result.Failures[0].Code)
				assert.Equal(t, resource.ID, result.Failures[0].ResourceID)
				assert.Equal(t, oldCount, *resource.RowCount)
				assert.Equal(t, oldTime, *resource.RowCountTime)
			}
		})
	}
}
