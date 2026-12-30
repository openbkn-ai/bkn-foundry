// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package resource

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestValidateResourceCreateSchemaFeatureConfig(t *testing.T) {
	for _, tc := range []struct {
		name, featureType string
		config            map[string]any
		wantError         string
	}{
		{name: "keyword length", featureType: "keyword", config: map[string]any{"ignore_above": 32}},
		{name: "fulltext analyzer", featureType: "fulltext", config: map[string]any{"analyzer": "standard"}},
		{name: "vector model and dimension", featureType: "vector", config: map[string]any{"embedding_model": "model", "dimension": 768}},
		{name: "keyword mapping override", featureType: "keyword", config: map[string]any{"doc_values": false}, wantError: "doc_values"},
		{name: "key from another feature", featureType: "fulltext", config: map[string]any{"ignore_above": 32}, wantError: "ignore_above"},
		{name: "invalid analyzer value", featureType: "fulltext", config: map[string]any{"analyzer": nil}, wantError: "analyzer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &interfaces.CreateResourceRequest{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
				{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
					{FeatureName: "search", FeatureType: tc.featureType, Config: tc.config},
				}},
			}}
			err := ValidateResourceCreateSchema(t.Context(), req)
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Contains(t, httpErr.ErrorDetails, tc.wantError)
		})
	}
}

func TestValidateResourceUpdateSchemaFeatureConfig(t *testing.T) {
	for _, tc := range []struct {
		name, category, featureType string
		before, after               map[string]any
		wantError                   string
	}{
		{name: "round trip native config", category: interfaces.ResourceCategoryIndex, featureType: "keyword",
			before: map[string]any{"doc_values": false, "ignore_above": 32},
			after:  map[string]any{"doc_values": false, "ignore_above": json.Number("32")}},
		{name: "changes a readonly key", category: interfaces.ResourceCategoryIndex, featureType: "keyword",
			before: map[string]any{"doc_values": false}, after: map[string]any{"doc_values": true}, wantError: "doc_values"},
		{name: "omits a readonly key", category: interfaces.ResourceCategoryIndex, featureType: "keyword",
			before: map[string]any{"doc_values": false}, wantError: "doc_values"},
		{name: "nulls a readonly key", category: interfaces.ResourceCategoryIndex, featureType: "keyword",
			before: map[string]any{"doc_values": false}, after: map[string]any{"doc_values": nil}, wantError: "doc_values"},
		{name: "omits an editable key", category: interfaces.ResourceCategoryDataset, featureType: "fulltext",
			before: map[string]any{"analyzer": "standard"}, wantError: "analyzer"},
		{name: "explicitly inherits the default", category: interfaces.ResourceCategoryDataset, featureType: "fulltext",
			before: map[string]any{"analyzer": "standard"}, after: map[string]any{"analyzer": ""}},
		{name: "revalidates an unchanged editable value", category: interfaces.ResourceCategoryDataset, featureType: "fulltext",
			before: map[string]any{"analyzer": 42}, after: map[string]any{"analyzer": 42}, wantError: "analyzer"},
		{name: "preserves a native analyzer", category: interfaces.ResourceCategoryIndex, featureType: "fulltext",
			before: map[string]any{"analyzer": "custom_source_analyzer"}, after: map[string]any{"analyzer": "custom_source_analyzer"}},
		{name: "keeps legacy values and edits a supported key", category: interfaces.ResourceCategoryTable, featureType: "keyword",
			before: map[string]any{"ignore_above": 32, "legacy": []any{6, "value"}},
			after:  map[string]any{"ignore_above": 64, "legacy": []any{json.Number("6"), "value"}}},
		{name: "adds a key outside the allowlist", category: interfaces.ResourceCategoryTable, featureType: "keyword",
			before: map[string]any{"ignore_above": 32},
			after:  map[string]any{"ignore_above": 32, "normalizer": "lowercase"}, wantError: "normalizer"},
		{name: "omits the model-derived dimension", category: interfaces.ResourceCategoryDataset, featureType: "vector",
			before: map[string]any{"embedding_model": "old-model", "dimension": 512}, after: map[string]any{"embedding_model": "new-model"}},
		{name: "submits the new model dimension on a native index", category: interfaces.ResourceCategoryIndex, featureType: "vector",
			before: map[string]any{"embedding_model": "old-model", "dimension": 512},
			after:  map[string]any{"embedding_model": "new-model", "dimension": 768}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := func(config map[string]any) *interfaces.Property {
				return &interfaces.Property{Name: "body", OriginalName: "body", Type: interfaces.DataType_Text,
					Features: []interfaces.PropertyFeature{{FeatureType: tc.featureType, FeatureName: "search", Config: config}}}
			}
			stored := &interfaces.Resource{Category: tc.category, SchemaDefinition: []*interfaces.Property{field(tc.before)}}
			req := &interfaces.UpdateResourceRequest{SchemaDefinition: []*interfaces.Property{field(tc.after)}}
			err := validateResourceUpdateSchema(t.Context(), stored, req)
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Contains(t, httpErr.ErrorDetails, tc.wantError)
		})
	}
}

func nativeIndexFeatureTestSchema() []*interfaces.Property {
	return []*interfaces.Property{{
		Name: "title", OriginalName: "title", Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{
			{FeatureName: "raw", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true, Config: map[string]any{"doc_values": false}},
			{FeatureName: "folded", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true, Config: map[string]any{"doc_values": true, "ignore_above": 10000}},
			{FeatureName: "search", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsNative: true, Config: map[string]any{"analyzer": "source_custom"}},
			{FeatureName: "search_folded", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsNative: true, Config: map[string]any{"analyzer": "source_custom_folded"}},
		},
	}}
}

func TestValidateResourceUpdateSchemaNativeIndexFeatures(t *testing.T) {
	for _, test := range []struct {
		name       string
		edit       func(*interfaces.Property)
		wantCode   string
		wantDetail string
	}{
		{name: "round trips distinct source configs and restores persisted flags", edit: func(field *interfaces.Property) {
			field.Features[0], field.Features[1] = field.Features[1], field.Features[0]
			field.Features[0].IsNative = false
		}},
		{name: "rejects changing the second mapping to the first", edit: func(field *interfaces.Property) {
			field.Features[1].Config["doc_values"] = false
		}, wantCode: verrors.VegaBackend_InvalidParameter_RequestBody, wantDetail: `config key "doc_values" cannot be set or changed`},
		{name: "rejects omitting a native key", edit: func(field *interfaces.Property) {
			delete(field.Features[1].Config, "ignore_above")
		}, wantCode: verrors.VegaBackend_InvalidParameter_RequestBody, wantDetail: `config key "ignore_above" must be included`},
		{name: "rejects taking source config to a new subfield name", edit: func(field *interfaces.Property) {
			field.Features[1].FeatureName = "new_keyword"
		}, wantCode: verrors.VegaBackend_InvalidParameter_RequestBody, wantDetail: `config key "doc_values" cannot be set or changed`},
		{name: "rejects taking source config to a new field binding", edit: func(field *interfaces.Property) {
			field.OriginalName = "other_title"
		}, wantCode: verrors.VegaBackend_InvalidParameter_RequestBody, wantDetail: `config key "doc_values" cannot be set or changed`},
		{name: "rejects reusing a native name", edit: func(field *interfaces.Property) {
			field.Features = append(field.Features, field.Features[0])
		}, wantCode: verrors.VegaBackend_Dataset_Duplicated_FieldFeatureName, wantDetail: "raw"},
		{name: "native flag cannot bypass the business feature limit", edit: func(field *interfaces.Property) {
			field.Features = append(field.Features,
				interfaces.PropertyFeature{FeatureName: "business", FeatureType: interfaces.PropertyFeatureType_Keyword},
				interfaces.PropertyFeature{FeatureName: "other", FeatureType: interfaces.PropertyFeatureType_Keyword, IsNative: true},
			)
		}, wantCode: verrors.VegaBackend_Resource_Duplicated_FieldFeatureType, wantDetail: `more than one "keyword" feature`},
	} {
		t.Run(test.name, func(t *testing.T) {
			stored := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: nativeIndexFeatureTestSchema()}
			req := &interfaces.UpdateResourceRequest{SchemaDefinition: nativeIndexFeatureTestSchema()}
			test.edit(req.SchemaDefinition[0])

			err := validateResourceUpdateSchema(t.Context(), stored, req)
			if test.wantCode != "" {
				httpErr := requireResourceHTTPError(t, err, test.wantCode)
				assert.Contains(t, httpErr.ErrorDetails, test.wantDetail)
				return
			}
			require.NoError(t, err)
			assert.True(t, req.SchemaDefinition[0].Features[0].IsNative)
		})
	}
}

func TestValidateResourceUpdateSchemaNativeDefaultFeatureNames(t *testing.T) {
	stored := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: nativeIndexFeatureTestSchema()}
	stored.SchemaDefinition[0].Features[0].FeatureName = interfaces.LocalIndexKeywordSubfieldName
	stored.SchemaDefinition[0].Features[2].FeatureName = interfaces.LocalIndexFulltextSubfieldName
	req := &interfaces.UpdateResourceRequest{SchemaDefinition: nativeIndexFeatureTestSchema()}
	req.SchemaDefinition[0].Features[0].FeatureName = ""
	req.SchemaDefinition[0].Features[2].FeatureName = ""

	require.NoError(t, validateResourceUpdateSchema(t.Context(), stored, req))
	assert.Equal(t, stored.SchemaDefinition[0].Features, req.SchemaDefinition[0].Features)
}

func TestValidateResourceUpdateSchemaRenamesIndexVectorFeature(t *testing.T) {
	stored := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{{
		Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector,
		Features: []interfaces.PropertyFeature{{
			FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
			Config: map[string]any{"embedding_model": "model", "space_type": "l2"},
		}},
	}}}
	field := *stored.SchemaDefinition[0]
	field.Features = append([]interfaces.PropertyFeature(nil), field.Features...)
	field.Features[0].FeatureName = "renamed"
	req := &interfaces.UpdateResourceRequest{SchemaDefinition: []*interfaces.Property{&field}}

	require.NoError(t, validateResourceUpdateSchema(t.Context(), stored, req))
	assert.Equal(t, stored.SchemaDefinition[0].Features[0].Config, field.Features[0].Config)
}

func TestValidateResourceUpdateSchemaNativeVector(t *testing.T) {
	for _, tt := range []struct {
		name       string
		original   string
		sent       any
		wantErr    bool
		wantNative bool
		wantDim    bool
	}{
		{name: "strips legacy dimension on round trip", original: "knn_vector", sent: json.Number("512")},
		{name: "strips a matching physical dimension", original: "knn_vector", sent: json.Number("768")},
		{name: "rejects source dimension override", original: "knn_vector", sent: json.Number("1024"), wantErr: true},
		{name: "preserves existing alias behavior", original: "alias", sent: json.Number("768"), wantNative: true, wantDim: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			field := func(dimension any) *interfaces.Property {
				return &interfaces.Property{
					Name: "embedding", OriginalName: "embedding", Type: interfaces.DataType_Vector, OriginalType: tt.original,
					Attributes: map[string]any{"dimension": 768},
					Features: []interfaces.PropertyFeature{{
						FeatureName: "vector", FeatureType: interfaces.PropertyFeatureType_Vector, IsNative: true,
						Config: map[string]any{"embedding_model": "model", "dimension": dimension},
					}},
				}
			}
			old := field(512)
			stored := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: []*interfaces.Property{old}}
			next := field(tt.sent)
			req := &interfaces.UpdateResourceRequest{SchemaDefinition: []*interfaces.Property{next}}
			err := validateResourceUpdateSchema(t.Context(), stored, req)
			if tt.wantErr {
				httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
				assert.Contains(t, httpErr.ErrorDetails, "dimension")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantNative, next.Features[0].IsNative)
			_, hasDimension := next.Features[0].Config["dimension"]
			assert.Equal(t, tt.wantDim, hasDimension)
			assert.Equal(t, 768, next.Attributes["dimension"])
			assert.Equal(t, 512, old.Features[0].Config["dimension"])
		})
	}
}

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
		datasets.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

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
		datasets.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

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
			datasets.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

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
		views.EXPECT().Prepare(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
		access.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		require.ErrorIs(t, rs.Update(t.Context(), req), failure)
		assert.Equal(t, "orders", stored.Name)
		assert.Equal(t, storedDefinition, stored.LogicDefinitionStr)
	})
}

func TestValidateIndexSource(t *testing.T) {
	api, view := GetAPIResourceService(), GetLogicalViewService()
	SetAPIResourceService(nil)
	SetLogicalViewService(nil)
	t.Cleanup(func() { SetAPIResourceService(api); SetLogicalViewService(view) })
	for _, r := range []*interfaces.Resource{{Category: interfaces.ResourceCategoryAPI}, {Category: interfaces.ResourceCategoryLogicalView, LogicalType: "query"}} {
		require.Error(t, ValidateIndexSource(t.Context(), r))
	}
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
		{label: "ordinary Dataset accepts a new dotted field", name: "a.b_2", original: "a.b_2", allowed: true},
		{label: "built-in Dataset fills original name for a new dotted field", name: "a.B_2.c", builtin: true, allowed: true},
		{label: "maximum length counts the entire path", name: strings.Repeat("a", 253) + ".b", allowed: true},
		{label: "path exceeds maximum length", name: strings.Repeat("a", 254) + ".b"},
		{label: "empty segment", name: "a..b"},
		{label: "empty first segment", name: ".a"},
		{label: "empty last segment", name: "a."},
		{label: "segment starts with a digit", name: "a.1b"},
		{label: "new dotted name cannot use invalid punctuation", name: "a-b.c"},
		{label: "existing dotted name with invalid punctuation survives", name: "a-b.c", original: "a-b.c", hasStored: true, allowed: true},
		{label: "legacy dotted name cannot change its binding", name: "a-b.c", original: "a-b.d", hasStored: true},
		{label: "no exemption for a different punctuation", name: "a-b", original: "a-b", hasStored: true},
		{label: "no exemption for reserved ID", name: "_id", original: "_id", builtin: true},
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
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, tc.name, httpErr.Metadata["FieldName"])
		})
	}

	for _, tc := range []struct {
		label      string
		stored     []*interfaces.Property
		properties []*interfaces.Property
		conflict   string
		reason     string
	}{
		{
			label: "new paths can share implicit object ancestors",
			properties: []*interfaces.Property{
				{Name: "a.b.c", Type: interfaces.DataType_Integer},
				{Name: "a.b.d", Type: interfaces.DataType_Integer},
				{Name: "a.bc", Type: interfaces.DataType_String},
			},
		},
		{
			label: "new JSON field cannot be an explicit object ancestor",
			properties: []*interfaces.Property{
				{Name: "a.b", Type: interfaces.DataType_Integer},
				{Name: "a", Type: interfaces.DataType_Json},
			},
			conflict: "a.b",
			reason:   `object path "a" is already declared as a field`,
		},
		{
			label: "nested scalar field cannot be an ancestor",
			properties: []*interfaces.Property{
				{Name: "a.b.c", Type: interfaces.DataType_Integer},
				{Name: "a.b", Type: interfaces.DataType_String},
			},
			conflict: "a.b.c",
			reason:   `object path "a.b" is already declared as a field`,
		},
		{
			label: "top-level scalar field cannot be an ancestor",
			properties: []*interfaces.Property{
				{Name: "a", Type: interfaces.DataType_String},
				{Name: "a.b.c", Type: interfaces.DataType_Integer},
			},
			conflict: "a.b.c",
			reason:   `object path "a" is already declared as a field`,
		},
		{
			label: "update cannot add a field under an existing disabled JSON field",
			stored: []*interfaces.Property{
				{Name: "a", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
			},
			properties: []*interfaces.Property{
				{Name: "a", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
				{Name: "a.b.c", Type: interfaces.DataType_Integer},
			},
			conflict: "a.b.c",
			reason:   `object path "a" is already declared as a field`,
		},
		{
			label: "update can retain fields under an existing disabled JSON field",
			stored: []*interfaces.Property{
				{Name: "a", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
				{Name: "a.b", Type: interfaces.DataType_Integer},
			},
			properties: []*interfaces.Property{
				{Name: "a", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
				{Name: "a.b", Type: interfaces.DataType_Integer},
			},
		},
		{
			label: "update cannot add a parent for an existing child",
			stored: []*interfaces.Property{
				{Name: "a.b", Type: interfaces.DataType_Integer},
			},
			properties: []*interfaces.Property{
				{Name: "a.b", Type: interfaces.DataType_Integer},
				{Name: "a", Type: interfaces.DataType_Json},
			},
			conflict: "a.b",
			reason:   `object path "a" is already declared as a field`,
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			err := validateDatasetPropertyNames(t.Context(), tc.stored, tc.properties, false)
			if tc.conflict == "" {
				require.NoError(t, err)
				for _, prop := range tc.properties {
					assert.Equal(t, prop.Name, prop.OriginalName)
				}
				return
			}
			httpErr := requireResourceHTTPError(t, err, verrors.VegaBackend_InvalidParameter_RequestBody)
			assert.Equal(t, tc.conflict, httpErr.Metadata["FieldName"])
			assert.Contains(t, httpErr.ErrorDetails, tc.reason)
		})
	}
}
