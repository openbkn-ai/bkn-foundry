// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestIndexConfigFingerprint(t *testing.T) {
	t.Run("uses JSON v2 for normalized contracts", func(t *testing.T) {
		contract := interfaces.IndexConfigContract{
			PrimaryKeyFields: []string{"id"},
			Fields: []interfaces.IndexConfigFieldContract{{
				Name: "text",
				Type: "string",
				Features: []interfaces.IndexConfigFeatureContract{{
					Type:   "fulltext",
					Config: json.RawMessage(`{ "z": "<>&", "n": 12.5000 }`),
				}},
			}},
		}
		fingerprint, err := IndexConfigFingerprint(contract)
		require.NoError(t, err)
		const encoded = `{"primary_key_fields":["id"],"incremental_fields":[],"fields":[{"name":"text","original_name":"","original_type":"","type":"string","features":[{"name":"","feature_type":"fulltext","ref_property":"","config":{"n":12.5000,"z":"<>&"}}]}]}`
		assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(encoded))), fingerprint)
		contract.Fields[0].Features[0].Config = json.RawMessage(`{"n":12.5000,"z":"<>&"}`)
		reordered, err := IndexConfigFingerprint(contract)
		require.NoError(t, err)
		assert.Equal(t, fingerprint, reordered)
	})
	t.Run("corrupt source columns cannot produce a fingerprint from fallback declarations", func(t *testing.T) {
		resource := &interfaces.Resource{SourceMetadata: map[string]any{"columns": "invalid metadata"}, SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, OriginalType: "decimal(12,2)"}}}
		contract, err := BuildIndexConfigContract(resource)
		require.Error(t, err)
		assert.Zero(t, contract)
		fingerprint, err := ResourceIndexConfigFingerprint(resource)
		require.Error(t, err)
		assert.Empty(t, fingerprint)
		assert.Nil(t, resource.SchemaDefinition[0].Attributes)
	})
	t.Run("decimal metadata changes invalidate snapshots without including unrelated source metadata", func(t *testing.T) {
		resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{Name: "amount", OriginalName: "AMOUNT", Type: interfaces.DataType_Decimal, OriginalType: "numeric"}}, SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "AMOUNT", NumPrecision: 12, NumScale: 2}}}}
		contract, err := BuildIndexConfigContract(resource)
		require.NoError(t, err)
		original, err := IndexConfigFingerprint(contract)
		require.NoError(t, err)
		legacy := contract
		legacy.Fields = append([]interfaces.IndexConfigFieldContract(nil), contract.Fields...)
		legacy.Fields[0].Decimal = nil
		old, err := IndexConfigFingerprint(legacy)
		require.NoError(t, err)
		assert.NotEqual(t, original, old)
		snapshot := &interfaces.BuildTaskIndexConfig{IndexConfigContract: contract}
		fromSnapshot, err := BuildTaskIndexConfigFingerprint(snapshot)
		require.NoError(t, err)
		assert.Equal(t, original, fromSnapshot)
		for _, column := range []interfaces.TableColumnMeta{{Name: "AMOUNT", NumPrecision: 12, NumScale: 3}, {Name: "AMOUNT", NumPrecision: 13, NumScale: 2}} {
			resource.SourceMetadata["columns"] = []interfaces.TableColumnMeta{column}
			changed, err := ResourceIndexConfigFingerprint(resource)
			require.NoError(t, err)
			assert.NotEqual(t, original, changed)
		}
		cloned := cloneIndexConfigContract(contract)
		cloned.Fields[0].Decimal.Scale = 4
		assert.Equal(t, 2, contract.Fields[0].Decimal.Scale)
	})
	t.Run("source index text subfields stay outside the managed contract", func(t *testing.T) {
		res := &interfaces.Resource{Category: interfaces.ResourceCategoryIndex, SchemaDefinition: nativeIndexFeatureTestSchema()}
		field := res.SchemaDefinition[0]
		field.Features = append(field.Features, interfaces.PropertyFeature{
			FeatureName: "business_search", FeatureType: interfaces.PropertyFeatureType_Fulltext,
			Config: map[string]any{"analyzer": "standard"},
		})
		contract, err := BuildIndexConfigContract(res)
		require.NoError(t, err)
		require.Len(t, contract.Fields[0].Features, 1)
		assert.Equal(t, "business_search", contract.Fields[0].Features[0].Name)
		original, err := IndexConfigFingerprint(contract)
		require.NoError(t, err)

		field.Features[2].Config["analyzer"] = "refreshed_source_analyzer"
		refreshed, err := ResourceIndexConfigFingerprint(res)
		require.NoError(t, err)
		assert.Equal(t, original, refreshed)

		field.Features[len(field.Features)-1].FeatureName = "search"
		_, err = ResourceIndexConfigFingerprint(res)
		require.ErrorContains(t, err, `more than one feature named "search"`)
	})
	base := fingerprintTestResource(false)
	contract, err := BuildIndexConfigContract(base)
	require.NoError(t, err)
	fingerprint, err := IndexConfigFingerprint(contract)
	require.NoError(t, err)
	assert.Len(t, fingerprint, 64)

	reordered := fingerprintTestResource(true)
	reordered.SourceMetadata = map[string]any{"changed": true}
	reordered.Description = "display-only change"
	reordered.SchemaDefinition[0].DisplayName = "display-only field change"
	reordered.SchemaDefinition[0].Features[0].Description = "display-only feature change"
	reorderedContract, err := BuildIndexConfigContract(reordered)
	require.NoError(t, err)
	reorderedFingerprint, err := IndexConfigFingerprint(reorderedContract)
	require.NoError(t, err)
	assert.Equal(t, fingerprint, reorderedFingerprint)

	changes := []struct {
		name   string
		mutate func(*interfaces.Resource)
	}{
		{"field name", func(resource *interfaces.Resource) { resource.SchemaDefinition[0].Name = "renamed" }},
		{"field original name", func(resource *interfaces.Resource) { resource.SchemaDefinition[0].OriginalName = "renamed_id" }},
		{"field original type", func(resource *interfaces.Resource) { resource.SchemaDefinition[0].OriginalType = "integer" }},
		{"field type", func(resource *interfaces.Resource) { resource.SchemaDefinition[0].Type = interfaces.DataType_String }},
		{"feature ref property", func(resource *interfaces.Resource) { resource.SchemaDefinition[1].Features[0].RefProperty = "summary" }},
		{"feature mapping config", func(resource *interfaces.Resource) {
			resource.SchemaDefinition[1].Features[1].Config["ignore_above"] = 512
		}},
		{"effective analyzer", func(resource *interfaces.Resource) { resource.IndexConfig.DefaultFulltextAnalyzer = "english" }},
		{"effective model ID", func(resource *interfaces.Resource) { resource.IndexConfig.DefaultEmbeddingModel = "model-b" }},
		{"incremental field order", func(resource *interfaces.Resource) {
			resource.IndexConfig.IncrementalFields = []string{"id", "created_at"}
		}},
		{"field added", func(resource *interfaces.Resource) {
			resource.SchemaDefinition = append(resource.SchemaDefinition, &interfaces.Property{Name: "extra", Type: interfaces.DataType_String})
		}},
	}

	for _, tt := range changes {
		t.Run(tt.name, func(t *testing.T) {
			changed := fingerprintTestResource(false)
			tt.mutate(changed)
			changedContract, err := BuildIndexConfigContract(changed)
			require.NoError(t, err)
			changedFingerprint, err := IndexConfigFingerprint(changedContract)
			require.NoError(t, err)
			assert.NotEqual(t, fingerprint, changedFingerprint)
		})
	}

	t.Run("self ref_property is normalized", func(t *testing.T) {
		selfReferenced := fingerprintTestResource(false)
		selfReferenced.SchemaDefinition[1].Features[0].RefProperty = selfReferenced.SchemaDefinition[1].Name
		selfContract, err := BuildIndexConfigContract(selfReferenced)
		require.NoError(t, err)
		selfFingerprint, err := IndexConfigFingerprint(selfContract)
		require.NoError(t, err)
		assert.Equal(t, fingerprint, selfFingerprint)
	})

	t.Run("unused default changes do not affect explicit feature overrides", func(t *testing.T) {
		explicit := fingerprintTestResource(false)
		explicit.SchemaDefinition[1].Features[0].Config["embedding_model"] = "feature-model"
		explicit.SchemaDefinition[1].Features[2].Config["analyzer"] = "feature-analyzer"
		first, err := ResourceIndexConfigFingerprint(explicit)
		require.NoError(t, err)

		explicit.IndexConfig.DefaultEmbeddingModel = "unused-model"
		explicit.IndexConfig.DefaultFulltextAnalyzer = "unused-analyzer"
		second, err := ResourceIndexConfigFingerprint(explicit)
		require.NoError(t, err)
		assert.Equal(t, first, second)
	})

	t.Run("invalid resource fails closed", func(t *testing.T) {
		_, err := BuildIndexConfigContract(nil)
		assert.Error(t, err)

		invalid := fingerprintTestResource(false)
		invalid.SchemaDefinition = append(invalid.SchemaDefinition, nil)
		_, err = BuildIndexConfigContract(invalid)
		assert.Error(t, err)

		duplicate := fingerprintTestResource(false)
		duplicate.SchemaDefinition = append(duplicate.SchemaDefinition, &interfaces.Property{Name: "id", Type: interfaces.DataType_Integer})
		_, err = BuildIndexConfigContract(duplicate)
		assert.Error(t, err)
	})
}

func TestBuildTaskIndexConfigFingerprintMatchesResourceSnapshot(t *testing.T) {
	resource := fingerprintTestResource(false)
	fields, err := SnapshotBuildTaskIndexConfigFields(resource)
	require.NoError(t, err)

	taskFingerprint, err := BuildTaskIndexConfigFingerprint(&interfaces.BuildTaskIndexConfig{
		IndexConfigContract: interfaces.IndexConfigContract{
			PrimaryKeyFields:  append([]string(nil), resource.IndexConfig.PrimaryKeyFields...),
			IncrementalFields: append([]string(nil), resource.IndexConfig.IncrementalFields...),
			Fields:            fields,
		},
	})
	require.NoError(t, err)
	resourceFingerprint, err := ResourceIndexConfigFingerprint(resource)
	require.NoError(t, err)
	assert.Equal(t, resourceFingerprint, taskFingerprint)

	resource.SchemaDefinition[1].OriginalType = "text"
	changedFingerprint, err := ResourceIndexConfigFingerprint(resource)
	require.NoError(t, err)
	assert.NotEqual(t, taskFingerprint, changedFingerprint)
}

func TestBuildTaskIndexConfigFingerprintSupportsUpgradedSnapshot(t *testing.T) {
	resource := fingerprintTestResource(false)
	resource.SchemaDefinition[1].Features[1].Config["normalizer"] = map[string]any{
		"type": "custom", "filters": []any{"<>&"},
	}
	encodedSchema, err := json.Marshal(resource.SchemaDefinition)
	require.NoError(t, err)
	var fields []interfaces.IndexConfigFieldContract
	require.NoError(t, json.Unmarshal(encodedSchema, &fields))

	taskFingerprint, err := BuildTaskIndexConfigFingerprint(&interfaces.BuildTaskIndexConfig{
		IndexConfigContract: interfaces.IndexConfigContract{
			PrimaryKeyFields:  append([]string(nil), resource.IndexConfig.PrimaryKeyFields...),
			IncrementalFields: append([]string(nil), resource.IndexConfig.IncrementalFields...),
			Fields:            fields,
		},
		Features: map[string]interfaces.BuildTaskFieldIndexFeature{
			"title": {
				Vector:   &interfaces.SmallModel{ModelID: "model-a"},
				Fulltext: &interfaces.BuildTaskFulltextConfig{Analyzer: "standard"},
			},
		},
	})
	require.NoError(t, err)
	resourceFingerprint, err := ResourceIndexConfigFingerprint(resource)
	require.NoError(t, err)
	assert.Equal(t, resourceFingerprint, taskFingerprint)
}

func TestReferencedVectorFeatureDoesNotOwnEffectiveConfig(t *testing.T) {
	resource := &interfaces.Resource{
		SchemaDefinition: []*interfaces.Property{
			{
				Name: "content",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
					RefProperty: "embedding",
				}},
			},
			{
				Name: "embedding",
				Type: interfaces.DataType_Vector,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
					Config: map[string]any{
						"embedding_model": "target-model",
						"dimension":       3,
					},
				}},
			},
		},
		IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "default-model"},
	}

	fields, err := SnapshotBuildTaskIndexConfigFields(resource)
	require.NoError(t, err)
	require.Len(t, fields[0].Features, 1)
	assert.Empty(t, fields[0].Features[0].Config)

	resourceContract, err := BuildIndexConfigContract(resource)
	require.NoError(t, err)
	resourceFingerprint, err := ResourceIndexConfigFingerprint(resource)
	require.NoError(t, err)
	taskConfig := &interfaces.BuildTaskIndexConfig{
		IndexConfigContract: interfaces.IndexConfigContract{
			PrimaryKeyFields:  append([]string{}, resourceContract.PrimaryKeyFields...),
			IncrementalFields: append([]string{}, resourceContract.IncrementalFields...),
			Fields:            fields,
		},
		Features: map[string]interfaces.BuildTaskFieldIndexFeature{
			"embedding": {Vector: &interfaces.SmallModel{ModelID: "target-model", EmbeddingDim: 3}},
		},
	}
	taskContract, err := BuildTaskIndexConfigContract(taskConfig)
	require.NoError(t, err)
	assert.Equal(t, resourceContract, taskContract)

	taskFingerprint, err := BuildTaskIndexConfigFingerprint(taskConfig)
	require.NoError(t, err)
	assert.Equal(t, resourceFingerprint, taskFingerprint)
}

func fingerprintTestResource(reordered bool) *interfaces.Resource {
	id := &interfaces.Property{
		Name:         "id",
		OriginalName: "customer_id",
		OriginalType: "bigint",
		Type:         interfaces.DataType_Integer,
	}
	title := &interfaces.Property{
		Name:         "title",
		OriginalName: "customer_title",
		OriginalType: "varchar",
		Type:         interfaces.DataType_String,
		Features: []interfaces.PropertyFeature{
			{
				FeatureName: "title_vector",
				FeatureType: interfaces.PropertyFeatureType_Vector,
				RefProperty: "",
				Config:      map[string]any{},
			},
			{
				FeatureName: "title_keyword",
				FeatureType: interfaces.PropertyFeatureType_Keyword,
				Config: map[string]any{
					"ignore_above": 256,
					"normalizer":   map[string]any{"type": "custom", "filters": []any{"lowercase"}},
				},
			},
			{
				FeatureName: "title_fulltext",
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
				Config:      map[string]any{},
			},
		},
	}
	createdAt := &interfaces.Property{
		Name:         "created_at",
		OriginalName: "created_at",
		OriginalType: "timestamp",
		Type:         interfaces.DataType_Timestamp,
	}

	if reordered {
		title.Features[0], title.Features[2] = title.Features[2], title.Features[0]
		title.Features[1].Config = map[string]any{
			"normalizer":   map[string]any{"filters": []any{"lowercase"}, "type": "custom"},
			"ignore_above": 256,
		}
		return &interfaces.Resource{
			SchemaDefinition: []*interfaces.Property{title, createdAt, id},
			IndexConfig: &interfaces.ResourceIndexConfig{
				PrimaryKeyFields:        []string{"id"},
				IncrementalFields:       []string{"created_at", "id"},
				DefaultFulltextAnalyzer: "standard",
				DefaultEmbeddingModel:   "model-a",
			},
		}
	}

	return &interfaces.Resource{
		SchemaDefinition: []*interfaces.Property{id, title, createdAt},
		IndexConfig: &interfaces.ResourceIndexConfig{
			PrimaryKeyFields:        []string{"id"},
			IncrementalFields:       []string{"created_at", "id"},
			DefaultFulltextAnalyzer: "standard",
			DefaultEmbeddingModel:   "model-a",
		},
	}
}
