// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resource

import (
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestValidateResourceUpdateSchemaRenamedPropertyReference(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex} {
		t.Run(category, func(t *testing.T) {
			stored := &interfaces.Resource{Category: category, SchemaDefinition: []*interfaces.Property{
				{
					Name: "message", OriginalName: "message", Type: interfaces.DataType_Text,
					Features: []interfaces.PropertyFeature{{
						FeatureType: interfaces.PropertyFeatureType_Fulltext, RefProperty: "old_label",
					}},
				},
				{Name: "old_label", OriginalName: "source_label", Type: interfaces.DataType_Text},
			}}
			req := &interfaces.UpdateResourceRequest{SchemaDefinition: []*interfaces.Property{
				{
					Name: "message", OriginalName: "message", Type: interfaces.DataType_Text,
					Features: []interfaces.PropertyFeature{{
						FeatureType: interfaces.PropertyFeatureType_Fulltext, RefProperty: "old_label",
					}},
				},
				{Name: "label", OriginalName: "source_label", Type: interfaces.DataType_Text},
			}}

			err := validateResourceUpdateSchema(t.Context(), stored, req)
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureRef)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, "message", httpErr.Metadata["FieldName"])

			req.SchemaDefinition[0].Features[0].RefProperty = "label"
			require.NoError(t, validateResourceUpdateSchema(t.Context(), stored, req))
			assert.Equal(t, "label", req.SchemaDefinition[0].Features[0].RefProperty)
		})
	}
}

func TestResourceServiceUpdateSchemaValidation(t *testing.T) {
	t.Run("preserves the Dataset schema on a metadata-only update", func(t *testing.T) {
		rs, access, permissions, datasets, _, catalogs, _ := newTestService(t)
		expectResourceServiceTransaction(t, rs, true)
		const id = "dataset"
		field := &interfaces.Property{Name: "id", Type: interfaces.DataType_Integer, Filterable: new(false)}
		stored := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   id,
				Name: "original",
			}, CatalogID: "catalog", Category: interfaces.ResourceCategoryDataset,
			UpdateTime: 2, SchemaDefinition: []*interfaces.Property{field},
		}
		req := &interfaces.UpdateResourceRequest{EntityMetadata: interfaces.EntityMetadata{ID: id, Name: "renamed"}, ExpectedUpdateTime: 2}

		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		access.EXPECT().GetByID(gomock.Any(), nil, id).Return(stored, nil)
		catalogs.EXPECT().CheckExistByID(gomock.Any(), stored.CatalogID).Return(true, nil)
		access.EXPECT().Update(gomock.Any(), gomock.Not(nil), stored, int64(2)).Return(int64(1), nil)
		datasets.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)

		require.NoError(t, rs.Update(t.Context(), req))
		assert.Equal(t, "renamed", stored.Name)
		assert.Equal(t, []*interfaces.Property{field}, stored.SchemaDefinition)
	})

	t.Run("fills empty Dataset original names when saving the schema", func(t *testing.T) {
		rs, access, permissions, datasets, _, catalogs, _ := newTestService(t)
		const id = "dataset"
		const version int64 = 2
		stored := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{ID: id, Name: "documents"},
			CatalogID:      "catalog", Category: interfaces.ResourceCategoryDataset, UpdateTime: version,
			LocalIndexName: "index-1", LocalIndexStatus: interfaces.ResourceLocalIndexStatusAvailable,
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", Type: interfaces.DataType_Integer, Filterable: new(false)},
				{Name: "legacy.path", Type: interfaces.DataType_Integer, Filterable: new(false)},
			},
		}
		req := &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: id, Name: stored.Name}, ExpectedUpdateTime: version,
			SchemaDefinition: []*interfaces.Property{
				{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer, Filterable: new(false)},
				{Name: "legacy.path", Type: interfaces.DataType_Integer, Filterable: new(false)},
			},
		}

		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		access.EXPECT().GetByID(gomock.Any(), nil, id).Return(stored, nil)
		catalogs.EXPECT().CheckExistByID(gomock.Any(), stored.CatalogID).Return(true, nil)
		expectResourceServiceTransaction(t, rs, true)
		access.EXPECT().Update(gomock.Any(), gomock.Not(nil), stored, version).Return(int64(1), nil)
		datasets.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)

		require.NoError(t, rs.Update(t.Context(), req))
		assert.Equal(t, "id", stored.SchemaDefinition[0].OriginalName)
		assert.Equal(t, "legacy.path", stored.SchemaDefinition[1].OriginalName)
		assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, stored.LocalIndexStatus)
	})

	for _, tc := range []struct {
		name   string
		schema []*interfaces.Property
		code   string
	}{
		{
			name:   "empty schema",
			schema: []*interfaces.Property{},
			code:   verrors.VegaBackend_Dataset_InvalidParameter_SchemaDefinition,
		},
		{
			name: "unsupported field type",
			schema: []*interfaces.Property{{
				Name: "content", Type: interfaces.DataType_Binary, Filterable: new(false),
			}},
			code: verrors.VegaBackend_Dataset_InvalidParameter_FieldType,
		},
		{
			name: "original name different from the public name",
			schema: []*interfaces.Property{{
				Name: "id", OriginalName: "different", Type: interfaces.DataType_Integer, Filterable: new(false),
			}},
			code: verrors.VegaBackend_InvalidParameter_RequestBody,
		},
		{
			name: "unknown feature type",
			schema: []*interfaces.Property{{
				Name: "title", Type: interfaces.DataType_Text, Filterable: new(false),
				Features: []interfaces.PropertyFeature{{FeatureName: "search", FeatureType: "unknown"}},
			}},
			code: verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureType,
		},
		{
			name: "reference feature",
			schema: []*interfaces.Property{
				{Name: "title", Type: interfaces.DataType_Text, Filterable: new(false), Features: []interfaces.PropertyFeature{
					{FeatureType: interfaces.PropertyFeatureType_Keyword, RefProperty: "title_keyword"},
				}},
				{Name: "title_keyword", Type: interfaces.DataType_String, Filterable: new(false)},
			},
			code: verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureRef,
		},
	} {
		t.Run("rejects Dataset "+tc.name+" before writing", func(t *testing.T) {
			rs, access, permissions, datasets, _, _, _ := newTestService(t)
			const id = "dataset"
			const version int64 = 2
			stored := &interfaces.Resource{
				EntityMetadata: interfaces.EntityMetadata{
					ID:   id,
					Name: "original",
				}, CatalogID: "catalog", Category: interfaces.ResourceCategoryDataset,
				UpdateTime: version,
			}
			req := &interfaces.UpdateResourceRequest{
				EntityMetadata: interfaces.EntityMetadata{ID: id, Name: "renamed"}, ExpectedUpdateTime: version, SchemaDefinition: tc.schema,
			}
			permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			access.EXPECT().GetByID(gomock.Any(), nil, id).Return(stored, nil)
			access.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			datasets.EXPECT().Update(gomock.Any(), gomock.Any()).Times(0)

			failure := requireResourceHTTPError(t, rs.Update(t.Context(), req), tc.code)
			assert.Equal(t, http.StatusBadRequest, failure.HTTPCode)
			assert.Equal(t, "original", stored.Name)
			assert.Equal(t, version, stored.UpdateTime)
		})
	}

	t.Run("validates the definition using the saved logical view type before preparing or writing", func(t *testing.T) {
		rs, access, permissions, _, _, _, _ := newTestService(t)
		views := vmock.NewMockLogicalViewService(gomock.NewController(t))
		previous := GetLogicalViewService()
		SetLogicalViewService(views)
		t.Cleanup(func() { SetLogicalViewService(previous) })
		const id = "view"
		const storedDefinition = `{"source_resource_id":"orders"}`
		stored := &interfaces.Resource{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   id,
				Name: "orders",
			}, CatalogID: "catalog", Category: interfaces.ResourceCategoryLogicalView,
			LogicType: "derived", LogicDefinitionStr: storedDefinition, UpdateTime: 2,
		}
		req := &interfaces.UpdateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{ID: id, Name: "renamed"}, ExpectedUpdateTime: 2, LogicalViewDefinition: []any{},
		}
		draft := &interfaces.CreateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{
				ID:   id,
				Name: req.Name,
			}, CatalogID: "catalog", Category: interfaces.ResourceCategoryLogicalView,
			LogicalType: "derived", LogicalViewDefinition: req.LogicalViewDefinition,
		}
		failure := httperrors.NewHTTPError(t.Context(), http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter)
		permissions.EXPECT().CheckPermission(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		access.EXPECT().GetByID(gomock.Any(), nil, id).Return(stored, nil)
		views.EXPECT().ValidateRequest(gomock.Any(), draft).Return(failure)
		views.EXPECT().Prepare(gomock.Any(), gomock.Any()).Times(0)
		access.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		require.ErrorIs(t, rs.Update(t.Context(), req), failure)
		assert.Equal(t, "orders", stored.Name)
		assert.Equal(t, storedDefinition, stored.LogicDefinitionStr)
	})
}

func TestValidateDatasetPropertyNames(t *testing.T) {
	for _, tc := range []struct {
		label     string
		name      string
		original  string
		builtin   bool
		hasStored bool
		allowed   bool
	}{
		{label: "valid custom name", name: "field_2", allowed: true},
		{label: "nonempty different original name", name: "field_2", original: "source"},
		{label: "ordinary Dataset cannot use built-in vector", name: "_vector"},
		{label: "built-in Dataset can use vector", name: "_vector", builtin: true, allowed: true},
		{label: "new dotted name equals the request's original name", name: "a.b", original: "a.b"},
		{label: "existing original dotted name survives", name: "a.b", original: "a.b", hasStored: true, allowed: true},
		{label: "legacy dotted name cannot change its binding", name: "a.b", original: "a.c", hasStored: true},
		{label: "no exemption for a different punctuation", name: "a-b", original: "a-b", hasStored: true},
		{label: "no exemption for reserved score", name: "_score", original: "_score"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var stored []*interfaces.Property
			if tc.hasStored {
				stored = []*interfaces.Property{{Name: tc.name, OriginalName: tc.name}}
			}
			requested := []*interfaces.Property{
				{Name: tc.name, OriginalName: tc.original},
			}
			err := validateDatasetPropertyNames(t.Context(), stored, requested, tc.builtin)
			if tc.allowed {
				require.NoError(t, err)
				assert.Equal(t, tc.name, requested[0].OriginalName)
				return
			}
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, tc.name, httpErr.Metadata["FieldName"])
		})
	}
}
