// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table/postgresql"
)

func TestDiscoverTaskReconcileProgress(t *testing.T) {
	t.Run("advances once for each percentage change", func(t *testing.T) {
		progress := &discoverTaskReconcileProgress{}
		current, changed := progress.MarkSourceListed()
		assert.Equal(t, 5, current)
		assert.True(t, changed)
		current, changed = progress.MarkResourcesReconciled()
		assert.Equal(t, 20, current)
		assert.True(t, changed)
		progress.SetMetadataTotal(3)
		current, changed = progress.AdvanceMetadata()
		assert.Equal(t, 45, current)
		assert.True(t, changed)
		current, changed = progress.AdvanceMetadata()
		assert.Equal(t, 70, current)
		assert.True(t, changed)
		current, changed = progress.AdvanceMetadata()
		assert.Equal(t, 95, current)
		assert.True(t, changed)
	})

	t.Run("completes an empty reconciliation", func(t *testing.T) {
		progress := &discoverTaskReconcileProgress{}
		progress.MarkSourceListed()
		current, changed := progress.MarkResourcesReconciled()
		assert.Equal(t, 20, current)
		assert.True(t, changed)
	})
}

func TestReconcileTableResources(t *testing.T) {
	t.Run("marks new table resource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		created := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "users", Status: interfaces.ResourceStatusActive}
		rs.EXPECT().Create(gomock.Any(), gomock.Any()).Times(0)
		rs.EXPECT().InternalCreate(gomock.Any(), gomock.AssignableToTypeOf(&interfaces.CreateResourceRequest{})).
			DoAndReturn(func(_ context.Context, req *interfaces.CreateResourceRequest) (*interfaces.Resource, error) {
				assert.Empty(t, req.SchemaDefinition)
				require.NotNil(t, req.Builtin)
				assert.True(t, *req.Builtin)
				assert.Equal(t, "users", req.Name)
				assert.Equal(t, "app", req.Schema)
				assert.Equal(t, "source comment", req.Description)
				assert.Empty(t, req.SourceMetadata)
				return created, nil
			})
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusNew).Return(nil)
		connector.EXPECT().BuildSourceIdentifier(gomock.Any()).Return("users").AnyTimes()
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		result, items, err := dh.reconcileTableResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat1"}, Builtin: true},
			[]*interfaces.TableMeta{{Name: "users", Schema: "app", Database: "app", Description: "source comment"}}, nil, connector)

		require.NoError(t, err)
		assert.Equal(t, 1, result.NewCount)
		require.Len(t, items, 1)
		assert.False(t, items[0].markAfterEnrich)
	})

	t.Run("refreshes missing status when already stale", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusMissing).Return(nil)
		connector.EXPECT().BuildSourceIdentifier(gomock.Any()).Return("users").AnyTimes()
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		result, _, err := dh.reconcileTableResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat1"}}, nil,
			[]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "users", Category: interfaces.ResourceCategoryTable, Status: interfaces.ResourceStatusStale}}, connector)

		require.NoError(t, err)
		assert.Zero(t, result.StaleCount)
	})

	t.Run("quoted reference matches existing resource ID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		worker := &DiscoverTaskWorker{rs: rs}
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)
		reference := "`sales.eu`.`order.items`"
		connector.EXPECT().BuildSourceIdentifier(gomock.Any()).Return(reference)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "stable-id"}, Category: interfaces.ResourceCategoryTable, SourceIdentifier: reference, Status: interfaces.ResourceStatusActive}
		table := &interfaces.TableMeta{Database: "sales.eu", Schema: "sales.eu", Name: "order.items"}
		result, items, err := worker.reconcileTableResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}}, []*interfaces.TableMeta{table}, []*interfaces.Resource{resource}, connector)
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.Same(t, resource, items[0].resource)
		assert.Equal(t, "stable-id", items[0].resource.ID)
		assert.Zero(t, result.NewCount)
		assert.Zero(t, result.StaleCount)
	})

	t.Run("does not disable user-disabled resource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusMissing).Return(nil)
		rs.EXPECT().UpdateStatus(gomock.Any(), "r1", interfaces.ResourceStatusStale, "").Return(nil)
		connector.EXPECT().BuildSourceIdentifier(gomock.Any()).Return("users").AnyTimes()
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		result, _, err := dh.reconcileTableResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat1"}}, nil,
			[]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "users", Category: interfaces.ResourceCategoryTable, Enabled: false, Status: interfaces.ResourceStatusActive}}, connector)

		require.NoError(t, err)
		assert.Equal(t, 1, result.StaleCount)
	})

	t.Run("marks restored stale table", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		rs.EXPECT().UpdateStatus(gomock.Any(), "r1", interfaces.ResourceStatusActive, "").Return(nil)
		rs.EXPECT().UpdateDiscoverStatus(gomock.Any(), "r1", interfaces.DiscoverStatusRestored).Return(nil)
		connector.EXPECT().BuildSourceIdentifier(gomock.Any()).Return("users").AnyTimes()
		actions := interfaces.ActionsFromDiscoverStrategy(interfaces.DiscoverStrategyFullSync)

		result, items, err := dh.reconcileTableResources(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &actions}, &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "cat1"}},
			[]*interfaces.TableMeta{{Name: "users"}},
			[]*interfaces.Resource{{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "users", Category: interfaces.ResourceCategoryTable, Status: interfaces.ResourceStatusStale}}, connector)

		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.False(t, items[0].markAfterEnrich)
		assert.Equal(t, 1, result.RestoredCount)
		assert.Zero(t, result.UnchangedCount)
	})
}

func TestEnrichTableMetadataContinuesWhenOneTableFails(t *testing.T) {
	t.Run("continues when one table fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		dh := &DiscoverTaskWorker{rs: rs}
		inaccessible := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "public.no_access", LastDiscoverStatus: interfaces.DiscoverStatusNew}
		accessible := &interfaces.Resource{
			EntityMetadata:     interfaces.EntityMetadata{ID: "r2"},
			SourceIdentifier:   `"public"."erp_material"`,
			LastDiscoverStatus: interfaces.DiscoverStatusNew,
			StatusMessage:      "discover metadata failed: table metadata not found or inaccessible: public.erp_material",
			SourceMetadata:     map[string]any{"original_name": "public.erp_material"},
		}
		connector := vmock.NewMockTableConnector(ctrl)
		connector.EXPECT().
			GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "no_access", Schema: "public"}, false).
			Return(errors.New("permission denied"))
		connector.EXPECT().
			GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "erp_material", Schema: "public"}, false).
			DoAndReturn(func(_ context.Context, table *interfaces.TableMeta, _ bool) error {
				table.Columns = []interfaces.TableColumnMeta{{Name: "id", Type: "int4"}}
				return nil
			})
		connector.EXPECT().MapType("int4").Return("int4")
		rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) error {
				assert.Equal(t, "r1", resource.ID)
				meta, err := (&postgresql.PostgresqlConnector{}).DecodeTableMeta(resource.SourceMetadata)
				require.NoError(t, err)
				assert.Equal(t, "no_access", meta.Name)
				assert.Equal(t, "public", meta.Schema)
				assert.NotContains(t, resource.SourceMetadata, "original_name")
				assert.Equal(t, interfaces.DiscoverStatusError, resource.LastDiscoverStatus)
				assert.NotEmpty(t, resource.StatusMessage)
				return nil
			})
		rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, resource *interfaces.Resource, _ int64) error {
				assert.Equal(t, "r2", resource.ID)
				require.Len(t, resource.SchemaDefinition, 1)
				assert.Equal(t, "id", resource.SchemaDefinition[0].Name)
				assert.NotContains(t, resource.SourceMetadata, "original_name")
				assert.Empty(t, resource.StatusMessage)
				return nil
			})

		result := &interfaces.DiscoverResult{}
		err := dh.enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{
			{resource: inaccessible, tableMeta: &interfaces.TableMeta{Name: "no_access", Schema: "public"}},
			{resource: accessible, tableMeta: &interfaces.TableMeta{Name: "erp_material", Schema: "public"}},
		}, result, &discoverTaskReconcileProgress{lastProgress: 95})

		require.NoError(t, err)
		assert.Equal(t, 1, result.FailedCount)
	})
}

func TestEnrichTableMetadataPreservesBusinessMetadata(t *testing.T) {
	t.Run("retargets a feature when repairing its referenced public name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		storedLabel := &interfaces.Property{
			Name: "label", OriginalName: "label", Type: interfaces.DataType_String, OriginalType: "varchar",
			Features: []interfaces.PropertyFeature{
				{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "_score"},
				{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext},
			},
		}
		resource := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: "r1"},
			Category:       interfaces.ResourceCategoryTable,
			IndexConfig:    &interfaces.ResourceIndexConfig{PrimaryKeyFields: []string{"_score"}},
			SchemaDefinition: []*interfaces.Property{
				storedLabel,
				{Name: "_score", OriginalName: "_score", Type: interfaces.DataType_String, OriginalType: "varchar"},
			},
		}
		table := &interfaces.TableMeta{Name: "orders", Columns: []interfaces.TableColumnMeta{
			{Name: "label", Type: "varchar"},
			{Name: "_score", Type: "varchar"},
		}}
		connector.EXPECT().GetTableMeta(gomock.Any(), table, false).Return(nil)
		connector.EXPECT().MapType("varchar").Return(interfaces.DataType_String).Times(2)
		rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, int64(0)).
			DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
				assert.Equal(t, interfaces.DiscoverStatusUnchanged, saved.LastDiscoverStatus)
				assert.Equal(t, []string{"_score"}, saved.IndexConfig.PrimaryKeyFields)
				require.Len(t, saved.SchemaDefinition, 2)
				label, score := saved.SchemaDefinition[0], saved.SchemaDefinition[1]
				assert.Equal(t, "label", label.Name)
				assert.Equal(t, "field_score", score.Name)
				assert.Equal(t, "_score", score.OriginalName)
				assert.Equal(t, []interfaces.PropertyFeature{
					{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "field_score"},
					{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext},
				}, label.Features)
				assert.NoError(t, validateBuildTaskSchemaFeatures(interfaces.ResourceCategoryTable, saved.SchemaDefinition))
				assert.Equal(t, "_score", storedLabel.Features[0].RefProperty)
				return nil
			})
		require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
			[]tableDiscoverItem{{resource: resource, tableMeta: table, markAfterEnrich: true}}, &interfaces.DiscoverResult{},
			&discoverTaskReconcileProgress{lastProgress: 95}))
	})

	t.Run("does not preserve a previous type default as a stored override", func(t *testing.T) {
		for _, nextType := range []string{interfaces.DataType_Binary, interfaces.DataType_Integer} {
			t.Run(nextType, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				rs := vmock.NewMockResourceService(ctrl)
				connector := vmock.NewMockTableConnector(ctrl)
				nextDefault := (&interfaces.Property{Type: nextType}).EffectiveFilterable()
				previousType := interfaces.DataType_Integer
				if nextType == interfaces.DataType_Integer {
					previousType = interfaces.DataType_Binary
				}
				// Internal reads complete the historical missing flag for the old type.
				property := &interfaces.Property{Name: "field", Type: previousType}
				property.SetDefaultFilterable()
				resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SchemaDefinition: []*interfaces.Property{property}}
				table := &interfaces.TableMeta{Name: "orders"}
				connector.EXPECT().GetTableMeta(gomock.Any(), table, false).DoAndReturn(
					func(_ context.Context, metadata *interfaces.TableMeta, _ bool) error {
						metadata.Columns = []interfaces.TableColumnMeta{{Name: "field", Type: "new_source_type", Filterable: &nextDefault}}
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
				require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
					[]tableDiscoverItem{{resource: resource, tableMeta: table}}, &interfaces.DiscoverResult{},
					&discoverTaskReconcileProgress{lastProgress: 95}))
			})
		}
	})

	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{
			ID:          "r1",
			Description: "人工资源说明",
		},
		SourceIdentifier: "public.departments",
		SourceMetadata: map[string]any{
			"description":          "旧源端表注释",
			"original_description": "遗留源端表注释",
			"original_name":        "public.departments",
			"legacy_extra":         "obsolete",
			"primary_keys":         []string{"obsolete_column"},
			"indices":              []interfaces.TableIndexMeta{{Name: "obsolete_index"}},
			"foreign_keys":         []interfaces.TableForeignKeyMeta{{}},
			"properties":           map[string]any{"row_count": int64(42), "row_count_time": int64(100)},
		},
		SchemaDefinition: []*interfaces.Property{
			{
				Name:                "department_id",
				OriginalName:        "department_id",
				DisplayName:         "部门ID",
				Description:         "部门的唯一标识",
				Type:                "integer",
				OriginalDescription: "旧源端注释",
				Features: []interfaces.PropertyFeature{{
					FeatureName: "fulltext",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			},
			{Name: "obsolete_column", DisplayName: "已删除字段", Type: interfaces.DataType_String},
		},
	}
	connector := vmock.NewMockTableConnector(ctrl)
	connector.EXPECT().
		GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "departments", Schema: "public"}, false).
		DoAndReturn(func(_ context.Context, table *interfaces.TableMeta, _ bool) error {
			table.Description = "最新源端表注释"
			table.Properties = map[string]any{"estimated_row_count": int64(99)}
			table.Columns = []interfaces.TableColumnMeta{
				{Name: "department_id", Type: "varchar", Description: "源端最新部门编号注释"},
				{Name: "department_name", Type: "varchar", Description: "部门名称"},
			}
			return nil
		})
	connector.EXPECT().MapType("varchar").Return(interfaces.DataType_String).Times(2)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			assert.Equal(t, "人工资源说明", updated.Description)
			assert.Positive(t, updated.LastDiscoverTime)
			assert.Equal(t, map[string]any{"estimated_row_count": json.Number("99")}, updated.SourceMetadata["properties"])
			assert.Equal(t, "", updated.SourceMetadata["database"])
			assert.Equal(t, "public", updated.SourceMetadata["schema"])
			assert.Equal(t, "departments", updated.SourceMetadata["name"])
			assert.NotContains(t, updated.SourceMetadata, "original_name")
			assert.NotContains(t, updated.SourceMetadata, "table_meta")
			assert.NotContains(t, updated.SourceMetadata, "legacy_extra")
			assert.NotContains(t, updated.SourceMetadata, "original_description")
			assert.Empty(t, updated.SourceMetadata["primary_keys"])
			assert.Empty(t, updated.SourceMetadata["indices"])
			assert.Empty(t, updated.SourceMetadata["foreign_keys"])
			assert.Equal(t, "最新源端表注释", updated.SourceMetadata["description"])
			require.Len(t, updated.SchemaDefinition, 2)

			existing := updated.SchemaDefinition[0]
			assert.Equal(t, "department_id", existing.Name)
			assert.Equal(t, "department_id", existing.OriginalName)
			assert.Equal(t, "部门ID", existing.DisplayName)
			assert.Equal(t, "部门的唯一标识", existing.Description)
			assert.Equal(t, interfaces.DataType_String, existing.Type)
			assert.Equal(t, "varchar", existing.OriginalType)
			assert.Equal(t, "源端最新部门编号注释", existing.OriginalDescription)
			assert.Equal(t, []interfaces.PropertyFeature{{
				FeatureName: "fulltext",
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
			}}, existing.Features)

			added := updated.SchemaDefinition[1]
			assert.Equal(t, "department_name", added.Name)
			assert.Equal(t, "department_name", added.OriginalName)
			assert.Equal(t, "department_name", added.DisplayName)
			assert.Equal(t, "部门名称", added.Description)
			assert.Equal(t, "部门名称", added.OriginalDescription)
			return nil
		})

	err := dh.enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{{
		resource: resource,
		tableMeta: &interfaces.TableMeta{
			Name: "departments", Schema: "public",
		},
	}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
}

func TestEnrichTableMetadataKeepsKnownIndexKeyBindings(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockTableConnector(ctrl)
	table := &interfaces.TableMeta{Name: "orders", Columns: []interfaces.TableColumnMeta{
		{Name: "source_id", Type: "int4"},
		{Name: "id", Type: "int4"},
		{Name: "revision", Type: "int4"},
		{Name: "field_id", Type: "int4"},
		{Name: "field_score", Type: "int4"},
	}}
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "r1"},
		Category:       interfaces.ResourceCategoryTable,
		IndexConfig: &interfaces.ResourceIndexConfig{
			PrimaryKeyFields: []string{"id", "field_id"}, IncrementalFields: []string{"revision", "field_score"},
		},
		SchemaDefinition: []*interfaces.Property{
			{Name: "source_id", OriginalName: "source_id", Type: interfaces.DataType_Integer, OriginalType: "int4"},
			{Name: "field_id", OriginalName: "_id", Type: interfaces.DataType_Integer, OriginalType: "int4"},
			{Name: "field_score", OriginalName: "_score", Type: interfaces.DataType_Integer, OriginalType: "int4"},
		},
	}
	connector.EXPECT().GetTableMeta(gomock.Any(), table, false).Return(nil).Times(2)
	connector.EXPECT().MapType("int4").Return(interfaces.DataType_Integer).Times(10)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
			assert.Equal(t, []string{"id", "field_id"}, saved.IndexConfig.PrimaryKeyFields)
			assert.Equal(t, []string{"revision", "field_score"}, saved.IndexConfig.IncrementalFields)
			publicNames := make(map[string]string, len(saved.SchemaDefinition))
			for _, field := range saved.SchemaDefinition {
				publicNames[field.OriginalName] = field.Name
			}
			assert.Equal(t, map[string]string{
				"source_id":   "source_id",
				"id":          "id",
				"revision":    "revision",
				"field_id":    "field_id_2",
				"field_score": "field_score_2",
			}, publicNames)
			return nil
		}).Times(2)

	worker := &DiscoverTaskWorker{rs: rs}
	for range 2 {
		require.NoError(t, worker.enrichTableMetadata(t.Context(), &interfaces.DiscoverTask{}, connector,
			[]tableDiscoverItem{{resource: resource, tableMeta: table, markAfterEnrich: true}}, &interfaces.DiscoverResult{},
			&discoverTaskReconcileProgress{lastProgress: 95}))
	}
}

func TestEnrichTableMetadataUsesNormalizedEnumType(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "public.orders"}
	connector := vmock.NewMockTableConnector(ctrl)
	connector.EXPECT().
		GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "orders", Schema: "public"}, false).
		DoAndReturn(func(_ context.Context, table *interfaces.TableMeta, _ bool) error {
			table.Columns = []interfaces.TableColumnMeta{{
				Name: "status", Type: "enum", AliasType: "order_status",
			}}
			return nil
		})
	connector.EXPECT().MapType("enum").Return(interfaces.DataType_String)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			require.Len(t, updated.SchemaDefinition, 1)
			assert.Equal(t, interfaces.DataType_String, updated.SchemaDefinition[0].Type)
			assert.Equal(t, "enum", updated.SchemaDefinition[0].OriginalType)
			return nil
		})

	err := dh.enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{{
		resource:  resource,
		tableMeta: &interfaces.TableMeta{Name: "orders", Schema: "public"},
	}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
}

func TestEnrichTableMetadataSynchronizesSourceDescriptions(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	dh := &DiscoverTaskWorker{rs: rs}
	resource := &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{
			ID:          "r1",
			Description: "旧源端表注释",
		},
		SourceIdentifier: "public.departments",
		SourceMetadata: map[string]any{
			"description": "旧源端表注释",
		},
		SchemaDefinition: []*interfaces.Property{
			{Name: "empty_description", OriginalName: "empty_description", Description: "", OriginalDescription: ""},
			{Name: "source_description", OriginalName: "source_description", Description: "旧源端字段注释", OriginalDescription: "旧源端字段注释"},
			{Name: "business_description", OriginalName: "business_description", Description: "人工字段说明", OriginalDescription: "旧源端字段注释"},
		},
	}
	connector := vmock.NewMockTableConnector(ctrl)
	connector.EXPECT().
		GetTableMeta(gomock.Any(), &interfaces.TableMeta{Name: "departments", Schema: "public"}, false).
		DoAndReturn(func(_ context.Context, table *interfaces.TableMeta, _ bool) error {
			table.Description = "最新源端表注释"
			table.Columns = []interfaces.TableColumnMeta{
				{Name: "empty_description", Type: "varchar", Description: "最新空字段注释"},
				{Name: "source_description", Type: "varchar", Description: "最新源端字段注释"},
				{Name: "business_description", Type: "varchar", Description: "最新源端字段注释"},
			}
			return nil
		})
	connector.EXPECT().MapType("varchar").Return(interfaces.DataType_String).Times(3)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, gomock.AssignableToTypeOf(&interfaces.Resource{}), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *sql.Tx, updated *interfaces.Resource, _ int64) error {
			assert.Equal(t, "最新源端表注释", updated.Description)
			assert.Equal(t, "最新源端表注释", updated.SourceMetadata["description"])
			require.Len(t, updated.SchemaDefinition, 3)
			assert.Equal(t, "最新空字段注释", updated.SchemaDefinition[0].Description)
			assert.Equal(t, "最新源端字段注释", updated.SchemaDefinition[1].Description)
			assert.Equal(t, "人工字段说明", updated.SchemaDefinition[2].Description)
			for _, property := range updated.SchemaDefinition {
				assert.NotEmpty(t, property.OriginalDescription)
			}
			return nil
		})

	err := dh.enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{{
		resource: resource,
		tableMeta: &interfaces.TableMeta{
			Name: "departments", Schema: "public",
		},
	}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})

	require.NoError(t, err)
}

func TestResolveSourceDescription(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		description           string
		originalDescription   string
		discoveredDescription string
		want                  string
	}{
		{name: "empty business description", description: "", originalDescription: "旧源端注释", discoveredDescription: "新源端注释", want: "新源端注释"},
		{name: "unchanged source description", description: "旧源端注释", originalDescription: "旧源端注释", discoveredDescription: "新源端注释", want: "新源端注释"},
		{name: "manual business description", description: "人工说明", originalDescription: "旧源端注释", discoveredDescription: "新源端注释", want: "人工说明"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveSourceDescription(tc.description, tc.originalDescription, tc.discoveredDescription))
		})
	}
}

func TestEnrichTableMetadataComparesHistoricalSnapshot(t *testing.T) {
	numericFields := []string{"char_max_len", "num_precision", "num_scale", "datetime_precision"}
	for _, tc := range []struct {
		name             string
		emptyCollections bool
		nestedColumns    bool
		omitNumericZeros bool
		changeColumn     bool
		changeType       bool
		missingBinding   bool
		renamePublicName bool
		wantStatus       string
		wantUpdated      int
		wantUnchanged    int
	}{
		{name: "omitted numeric zeros become explicit", emptyCollections: true, omitNumericZeros: true, wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "stored numeric zeros remain unchanged", emptyCollections: true, wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "null top-level containers become empty", wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "null nested column lists become empty", emptyCollections: true, nestedColumns: true, wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "public name repair with unchanged source", emptyCollections: true, renamePublicName: true, wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "changed column precision", emptyCollections: true, changeColumn: true, wantStatus: interfaces.DiscoverStatusUnchanged, wantUnchanged: 1},
		{name: "changed source type", emptyCollections: true, changeType: true, wantStatus: interfaces.DiscoverStatusUpdated, wantUpdated: 1},
		{name: "rediscovers field without a stored source binding", emptyCollections: true, missingBinding: true, wantStatus: interfaces.DiscoverStatusUpdated, wantUpdated: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalName := "id"
			if tc.renamePublicName {
				originalName = "_id"
			}
			table := &interfaces.TableMeta{
				Name: "orders", Columns: []interfaces.TableColumnMeta{{Name: originalName, Type: "int4"}},
			}
			if tc.emptyCollections {
				table.Properties = map[string]any{}
				table.PKs = []string{}
				table.Indices = []interfaces.TableIndexMeta{}
				table.ForeignKeys = []interfaces.TableForeignKeyMeta{}
			}
			if tc.nestedColumns {
				table.Indices = []interfaces.TableIndexMeta{{Name: "by_id"}}
				table.ForeignKeys = []interfaces.TableForeignKeyMeta{{Name: "owner", RefTable: "owners"}}
			}
			legacyJSON, err := json.Marshal(table) // Encode nil collections as historical nulls.
			require.NoError(t, err)
			var legacyMetadata map[string]any
			require.NoError(t, jsoncodec.Unmarshal(legacyJSON, &legacyMetadata))
			legacyColumn := legacyMetadata["columns"].([]any)[0].(map[string]any)
			for _, field := range numericFields {
				if tc.omitNumericZeros {
					delete(legacyColumn, field)
				} else {
					legacyColumn[field] = json.Number("0")
				}
			}
			legacyJSON, err = json.Marshal(legacyMetadata)
			require.NoError(t, err)
			resource := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, Category: interfaces.ResourceCategoryTable, SourceIdentifier: "orders", SourceMetadata: legacyMetadata,
			}
			storedField := &interfaces.Property{
				Name: originalName, OriginalName: originalName, Type: interfaces.DataType_Integer, OriginalType: "int4",
				DisplayName: "Saved label",
			}
			resource.SchemaDefinition = []*interfaces.Property{storedField}
			if tc.missingBinding {
				storedField.OriginalName = ""
			}
			if tc.changeType {
				table.Columns[0].Type = "int8"
			}
			if tc.changeColumn {
				table.Columns[0].NumPrecision++
			}

			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			connector.EXPECT().GetTableMeta(gomock.Any(), table, false).Return(nil)
			connector.EXPECT().MapType(table.Columns[0].Type).Return(interfaces.DataType_Integer)
			var savedMetadata map[string]any
			rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, int64(0)).
				DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
					assert.Equal(t, tc.wantStatus, saved.LastDiscoverStatus)
					require.Len(t, saved.SchemaDefinition, 1)
					field := saved.SchemaDefinition[0]
					assert.Equal(t, originalName, field.OriginalName)
					if tc.renamePublicName {
						assert.Equal(t, "field_id", field.Name)
					}
					if tc.missingBinding {
						assert.Equal(t, "id", field.DisplayName)
					}
					savedMetadata = saved.SourceMetadata
					return nil
				})
			result := &interfaces.DiscoverResult{}
			task := &interfaces.DiscoverTask{DiscoverActions: &interfaces.DiscoverActions{Refresh: true}}
			items := []tableDiscoverItem{{resource: resource, tableMeta: table, markAfterEnrich: true}}
			require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(t.Context(), task, connector, items,
				result, &discoverTaskReconcileProgress{lastProgress: 95}))

			assert.Equal(t, tc.wantUpdated, result.UpdatedCount)
			assert.Equal(t, tc.wantUnchanged, result.UnchangedCount)
			require.NotNil(t, savedMetadata)
			assert.Equal(t, map[string]any{}, savedMetadata["properties"])
			assert.Equal(t, []any{}, savedMetadata["primary_keys"])
			column := savedMetadata["columns"].([]any)[0].(map[string]any)
			for _, field := range numericFields {
				want := json.Number("0")
				if field == "num_precision" && tc.changeColumn {
					want = "1"
				}
				assert.Equal(t, want, column[field], field)
			}
			if tc.nestedColumns {
				assert.Equal(t, []any{}, savedMetadata["indices"].([]any)[0].(map[string]any)["columns"])
				key := savedMetadata["foreign_keys"].([]any)[0].(map[string]any)
				assert.Equal(t, []any{}, key["columns"])
				assert.Equal(t, []any{}, key["ref_columns"])
			} else {
				assert.Equal(t, []any{}, savedMetadata["indices"])
				assert.Equal(t, []any{}, savedMetadata["foreign_keys"])
			}
			var originalMetadata map[string]any
			require.NoError(t, jsoncodec.Unmarshal(legacyJSON, &originalMetadata))
			assert.Equal(t, originalMetadata, legacyMetadata)
		})
	}
}

func TestEnrichTableMetadataCountFailure(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		existing, negative, saveFailure bool
	}{
		{name: "new table count timeout retains retry metadata"},
		{name: "existing table retains previous count", existing: true},
		{name: "negative count retains retry metadata", negative: true},
		{name: "metadata save failure is propagated", saveFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "Business Orders", Description: "Business description"}, SourceIdentifier: `"sales"."orders"`, UpdateTime: 20}
			oldCount, oldTime := int64(7), int64(10)
			if tc.existing {
				resource.RowCount, resource.RowCountTime = &oldCount, &oldTime
				resource.SourceMetadata = map[string]any{"name": "orders", "schema": "sales", "description": "old comment"}
			}
			table := &interfaces.TableMeta{Name: "orders", Schema: "sales", Database: "app"}
			connector.EXPECT().GetTableMeta(gomock.Any(), table, false).DoAndReturn(func(_ context.Context, meta *interfaces.TableMeta, _ bool) error {
				meta.Description = "new comment"
				meta.Columns = []interfaces.TableColumnMeta{{Name: "id", Type: "int4"}}
				return nil
			})
			if tc.negative {
				connector.EXPECT().CountRows(gomock.Any(), resource.SourceIdentifier).Return(int64(-1), nil)
			} else {
				connector.EXPECT().CountRows(gomock.Any(), resource.SourceIdentifier).Return(int64(0), context.DeadlineExceeded)
			}
			connector.EXPECT().MapType("int4").Return(interfaces.DataType_Integer)
			rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, int64(20)).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
				assert.Equal(t, "Business Orders", saved.Name)
				assert.Equal(t, "Business description", saved.Description)
				assert.Equal(t, interfaces.DiscoverStatusError, saved.LastDiscoverStatus)
				assert.Contains(t, saved.StatusMessage, "count")
				assert.Positive(t, saved.LastDiscoverTime)
				require.Len(t, saved.SchemaDefinition, 1)
				assert.Equal(t, "id", saved.SchemaDefinition[0].Name)
				meta, err := (&postgresql.PostgresqlConnector{}).DecodeTableMeta(saved.SourceMetadata)
				require.NoError(t, err)
				assert.Equal(t, "orders", meta.Name)
				assert.Equal(t, "sales", meta.Schema)
				assert.Equal(t, "new comment", meta.Description)
				if tc.existing {
					require.NotNil(t, saved.RowCount)
					require.NotNil(t, saved.RowCountTime)
					assert.Equal(t, oldCount, *saved.RowCount)
					assert.Equal(t, oldTime, *saved.RowCountTime)
				} else {
					assert.Nil(t, saved.RowCount)
					assert.Nil(t, saved.RowCountTime)
				}
				if tc.saveFailure {
					return errors.New("save failed")
				}
				return nil
			})
			result := &interfaces.DiscoverResult{}
			err := (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{DiscoverActions: &interfaces.DiscoverActions{Count: true}}, connector, []tableDiscoverItem{{resource: resource, tableMeta: table, markAfterEnrich: tc.existing}}, result, &discoverTaskReconcileProgress{lastProgress: 95})
			if tc.saveFailure {
				require.ErrorContains(t, err, "save failed")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, 1, result.FailedCount)
			assert.Zero(t, result.UpdatedCount)
		})
	}
}

func TestEnrichTableMetadataPreservesQualifiedSourceAndLargeInteger(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockTableConnector(ctrl)
	worker := &DiscoverTaskWorker{rs: rs}
	reference := "`hive`.`sales.eu`.`order.items`"
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: reference, SchemaDefinition: []*interfaces.Property{{Name: "payload", OriginalName: "payload", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": true}}, {Name: "wide", OriginalName: "wide", Type: interfaces.DataType_LargeInteger, OriginalType: "LARGEINT", Features: []interfaces.PropertyFeature{{FeatureName: "keyword", FeatureType: interfaces.PropertyFeatureType_Keyword, IsDefault: true}}}}}
	table := &interfaces.TableMeta{SourceCatalog: "hive", Database: "sales.eu", Schema: "sales.eu", Name: "order.items"}
	connector.EXPECT().GetTableMeta(gomock.Any(), table, false).DoAndReturn(func(_ context.Context, meta *interfaces.TableMeta, _ bool) error {
		meta.Columns = []interfaces.TableColumnMeta{{Name: "wide", Type: "LARGEINT"}, {Name: "payload", Type: "JSON"}, {Name: "new_payload", Type: "JSON"}}
		return nil
	})
	connector.EXPECT().MapType("LARGEINT").Return(interfaces.DataType_LargeInteger)
	connector.EXPECT().MapType("JSON").Return(interfaces.DataType_Json).Times(2)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
		assert.Equal(t, reference, saved.SourceIdentifier)
		assert.Equal(t, "hive", saved.SourceMetadata["source_catalog"])
		assert.Equal(t, "sales.eu", saved.SourceMetadata["database"])
		assert.Equal(t, "order.items", saved.SourceMetadata["name"])
		require.Len(t, saved.SchemaDefinition, 3)
		assert.Equal(t, false, saved.SchemaDefinition[1].Attributes["enabled"])
		assert.Equal(t, false, saved.SchemaDefinition[2].Attributes["enabled"])
		assert.Equal(t, interfaces.DataType_LargeInteger, saved.SchemaDefinition[0].Type)
		require.Len(t, saved.SchemaDefinition[0].Features, 1)
		assert.Equal(t, interfaces.PropertyFeatureType_Keyword, saved.SchemaDefinition[0].Features[0].FeatureType)
		require.NoError(t, validateBuildTaskSchemaFeatures(interfaces.ResourceCategoryTable, saved.SchemaDefinition))
		assert.Equal(t, "LARGEINT", saved.SchemaDefinition[0].OriginalType)
		return nil
	})
	err := worker.enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{{resource: resource, tableMeta: table}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})
	require.NoError(t, err)
}

func TestEnrichTableMetadataJSON(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockTableConnector(ctrl)
	resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SchemaDefinition: []*interfaces.Property{{Name: "payload", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": true}}}}
	table := &interfaces.TableMeta{Name: "orders", Schema: "public"}
	connector.EXPECT().GetTableMeta(gomock.Any(), table, false).DoAndReturn(func(_ context.Context, meta *interfaces.TableMeta, _ bool) error {
		meta.Columns = []interfaces.TableColumnMeta{{Name: "payload", Type: "jsonb"}, {Name: "added", Type: "jsonb"}}
		return nil
	})
	connector.EXPECT().MapType("jsonb").Return(interfaces.DataType_Json).Times(2)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
		require.Len(t, saved.SchemaDefinition, 2)
		for _, prop := range saved.SchemaDefinition {
			assert.Equal(t, false, prop.Attributes["enabled"])
		}
		return nil
	})
	err := (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(context.Background(), &interfaces.DiscoverTask{}, connector, []tableDiscoverItem{{resource: resource, tableMeta: table}}, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95})
	require.NoError(t, err)
}

func TestEnrichTableMetadataPersistsFieldPrecision(t *testing.T) {
	ctrl := gomock.NewController(t)
	rs := vmock.NewMockResourceService(ctrl)
	connector := vmock.NewMockTableConnector(ctrl)
	previous := &interfaces.Property{Name: "opened_at", OriginalName: "opened_at", Type: interfaces.DataType_Timestamp,
		Attributes: map[string]any{"datetime_precision": 3, "format": "strict_date_optional_time", "label": "Opened"}}
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{previous}}
	table := &interfaces.TableMeta{Name: "orders", Schema: "public", Columns: []interfaces.TableColumnMeta{
		{Name: "amount", Type: "numeric", NumPrecision: 18, NumScale: -2},
		{Name: "opened_at", Type: "timestamp", DatetimePrecision: 6},
		{Name: "closed_at", Type: "timestamp", DatetimePrecision: 0},
		{Name: "business_day", Type: "date"},
	}}
	connector.EXPECT().GetTableMeta(gomock.Any(), table, false).Return(nil)
	connector.EXPECT().MapType("numeric").Return(interfaces.DataType_Decimal)
	connector.EXPECT().MapType("timestamp").Return(interfaces.DataType_Timestamp).Times(2)
	connector.EXPECT().MapType("date").Return(interfaces.DataType_Date)
	rs.EXPECT().InternalUpdateDiscoveryMetadata(gomock.Any(), nil, resource, gomock.Any()).DoAndReturn(func(_ context.Context, _ *sql.Tx, saved *interfaces.Resource, _ int64) error {
		require.Len(t, saved.SchemaDefinition, 4)
		assert.Equal(t, map[string]any{"precision": 18, "scale": -2}, saved.SchemaDefinition[0].Attributes)
		assert.Equal(t, map[string]any{"datetime_precision": 6, "format": "strict_date_optional_time", "label": "Opened"}, saved.SchemaDefinition[1].Attributes)
		assert.Equal(t, map[string]any{"datetime_precision": 0}, saved.SchemaDefinition[2].Attributes)
		assert.Empty(t, saved.SchemaDefinition[3].Attributes)
		return nil
	})
	items := []tableDiscoverItem{{resource: resource, tableMeta: table}}
	require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichTableMetadata(t.Context(), &interfaces.DiscoverTask{}, connector, items, &interfaces.DiscoverResult{}, &discoverTaskReconcileProgress{lastProgress: 95}))
	assert.Equal(t, 3, previous.Attributes["datetime_precision"])
}

func TestDiscoverTaskWorkerEnrichResourceTableRowCount(t *testing.T) {
	for _, tc := range []struct {
		name              string
		batch             bool
		skipped           int
		count             int64
		countErr, saveErr error
		code              string
	}{
		{name: "source memory limit", countErr: fmt.Errorf("read row count: %w", interfaces.NewSourceMemoryLimitError(&testCountDiagnosticError{cause: errors.New("[MEM_ALLOC_FAILED] private-value")})), code: "source_memory_limit"},
		{name: "timeout", countErr: context.DeadlineExceeded, code: "timeout"},
		{name: "unknown source failure", countErr: errors.New("mysql://user:private-value@source.invalid/db"), code: "count_failed"},
		{name: "save failure", count: 5, saveErr: errors.New("database private-value"), code: "save_failed"},
		{name: "negative count", count: -1, code: "invalid_count"},
		{name: "unsupported single resource", countErr: interfaces.ErrRowCountUnavailable, code: "count_unavailable"},
		{name: "unsupported batch resource is skipped", batch: true, countErr: interfaces.ErrRowCountUnavailable, skipped: 1},
		{name: "batch save failure is not skipped", batch: true, count: 5, saveErr: interfaces.ErrRowCountUnavailable, code: "save_failed"},
		{name: "empty table", count: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed *observer.ObservedLogs
			if tc.name == "source memory limit" {
				core, logs := observer.New(zap.WarnLevel)
				observed = logs
				sharedLogger := logger.GetLogger()
				original := *sharedLogger
				*sharedLogger = *zap.New(core).Sugar()
				t.Cleanup(func() { *sharedLogger = original })
			}
			ctrl := gomock.NewController(t)
			rs := vmock.NewMockResourceService(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			oldCount, oldTime := int64(7), int64(10)
			resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1", Name: "Orders"}, SourceIdentifier: "orders", RowCount: &oldCount, RowCountTime: &oldTime}
			connector.EXPECT().CountRows(gomock.Any(), "orders").Return(tc.count, tc.countErr)
			if tc.countErr == nil && tc.count >= 0 {
				rs.EXPECT().InternalUpdateRowCount(gomock.Any(), nil, resource, tc.count, gomock.Any()).Return(tc.saveErr)
			}
			result := &interfaces.DiscoverResult{}
			task := &interfaces.DiscoverTask{ResourceID: "r1"}
			if tc.batch {
				task.ResourceID = ""
			}
			require.NoError(t, (&DiscoverTaskWorker{rs: rs}).enrichResourceTableRowCount(context.Background(), task, resource, connector, result))
			assert.Equal(t, tc.skipped, result.SkippedCount)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(encoded, &payload))
			if tc.skipped > 0 {
				assert.Zero(t, result.UpdatedCount)
				assert.Zero(t, result.FailedCount)
				assert.NotContains(t, payload, "failures")
				return
			}
			if tc.code == "" {
				assert.Equal(t, 1, result.UpdatedCount)
				assert.Zero(t, result.FailedCount)
				assert.NotContains(t, payload, "failures")
				return
			}
			assert.Equal(t, 1, result.FailedCount)
			assert.Zero(t, result.UpdatedCount)
			require.Contains(t, payload, "failures")
			failures := payload["failures"].([]any)
			require.Len(t, failures, 1)
			failure := failures[0].(map[string]any)
			assert.Equal(t, "r1", failure["resource_id"])
			assert.Equal(t, "Orders", failure["resource_name"])
			assert.NotContains(t, failure, "stage")
			assert.Equal(t, tc.code, failure["code"])
			assert.NotEmpty(t, failure["message"])
			assert.NotContains(t, string(encoded), "private-value")
			if observed != nil {
				require.Len(t, observed.All(), 1)
				message := observed.All()[0].Message
				assert.Contains(t, message, "resource_id=r1")
				assert.Contains(t, message, "[MEM_ALLOC_FAILED] private-value")
				assert.NotContains(t, tc.countErr.Error(), "private-value")
			}
			assert.Equal(t, int64(7), *resource.RowCount)
			assert.Equal(t, int64(10), *resource.RowCountTime)
		})
	}
}

// testCountDiagnosticError 模拟连接器对外安全、但可解包取得原始诊断的错误。
type testCountDiagnosticError struct{ cause error }

func (e *testCountDiagnosticError) Error() string { return "source query failed" }
func (e *testCountDiagnosticError) Unwrap() error { return e.cause }
