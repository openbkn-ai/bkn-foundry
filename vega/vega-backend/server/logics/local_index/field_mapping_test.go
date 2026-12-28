// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0. See the LICENSE file in the project root for details.

package local_index

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func buildTestIndexMappings(schema []*interfaces.Property) (map[string]any, error) {
	prepared, err := PrepareIndexSchema(&interfaces.Resource{SchemaDefinition: schema})
	if err != nil {
		return nil, err
	}
	return renderNewIndexMappings(prepared)
}

func TestBuildFieldMappings(t *testing.T) {
	t.Run("uses declared dataset precision and defaults to milliseconds", func(t *testing.T) {
		resource := &interfaces.Resource{
			Category: interfaces.ResourceCategoryDataset,
			SchemaDefinition: []*interfaces.Property{
				{Name: "default", Type: interfaces.DataType_Datetime},
				{Name: "millis", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"datetime_precision": json.Number("3")}},
				{Name: "micros", Type: interfaces.DataType_Datetime, Attributes: map[string]any{
					"datetime_precision": json.Number("6"),
					"format":             "strict_date_optional_time",
				}},
				{Name: "nanos", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"datetime_precision": json.Number("9")}},
			},
		}
		schema, err := PrepareIndexSchema(resource)
		require.NoError(t, err)
		mapping, err := renderNewIndexMappings(schema)
		require.NoError(t, err)
		date := map[string]any{"type": "date", "format": "strict_date_optional_time"}
		nanos := map[string]any{"type": "date_nanos", "format": "strict_date_optional_time_nanos"}
		assert.Equal(t, map[string]any{"default": date, "millis": date, "micros": nanos, "nanos": nanos}, mapping)
	})

	t.Run("sets explicit calendar formats for managed fields", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{Name: "day", Type: interfaces.DataType_Date},
			{Name: "created_at", Type: interfaces.DataType_Datetime, Attributes: map[string]any{"format": "yyyy/MM/dd HH:mm:ss"}},
			{Name: "updated_at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": "epoch_second"}},
			{Name: "clock", Type: interfaces.DataType_Time},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"day":        map[string]any{"type": "date", "format": "strict_date"},
			"created_at": map[string]any{"type": "date", "format": "strict_date_optional_time"},
			"updated_at": map[string]any{"type": "date", "format": "strict_date_optional_time"},
			"clock":      map[string]any{"type": "keyword"},
		}, properties)
	})

	t.Run("builds dates from scanned fractional-second precision", func(t *testing.T) {
		schema := []*interfaces.Property{
			{Name: "seconds", OriginalName: "source_seconds", Type: interfaces.DataType_Timestamp},
			{Name: "millis", OriginalName: "source_millis", Type: interfaces.DataType_Datetime},
			{Name: "four_digits", OriginalName: "source_four_digits", Type: interfaces.DataType_Timestamp},
			{Name: "micros", OriginalName: "source_micros", Type: interfaces.DataType_Datetime},
			{Name: "nanos", OriginalName: "source_nanos", Type: interfaces.DataType_Timestamp},
			{Name: "day", OriginalName: "source_day", Type: interfaces.DataType_Date},
		}
		resource := &interfaces.Resource{
			Category: interfaces.ResourceCategoryTable, SchemaDefinition: schema,
			SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{
				{Name: "source_seconds", DatetimePrecision: 0},
				{Name: "source_millis", DatetimePrecision: 3},
				{Name: "source_four_digits", DatetimePrecision: 4},
				{Name: "source_micros", DatetimePrecision: 6},
				{Name: "source_nanos", DatetimePrecision: 9},
				{Name: "source_day", DatetimePrecision: 9},
			}},
		}
		prepared, err := PrepareIndexSchema(resource)
		require.NoError(t, err)
		fields, err := renderNewIndexMappings(prepared)
		require.NoError(t, err)
		date := map[string]any{"type": "date", "format": "strict_date_optional_time"}
		day := map[string]any{"type": "date", "format": "strict_date"}
		nanos := map[string]any{"type": "date_nanos", "format": "strict_date_optional_time_nanos"}
		assert.Equal(t, map[string]any{"seconds": date, "millis": date, "four_digits": nanos, "micros": nanos, "nanos": nanos, "day": day}, fields)
	})

	t.Run("integer encoding cannot be overridden by features", func(t *testing.T) {
		for _, config := range []map[string]any{{"scaling_factor": nil}, {"scaling_factor": 1}, {"type": "scaled_float"}, {"coerce": true}, {"ignore_malformed": true}, {"null_value": 0}} {
			mapping, err := buildTestIndexMappings([]*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 2, "scale": -3}, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: config}}}})
			var failure *interfaces.DecimalIndexError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, "unsafe_mapping_override", failure.Reason)
			assert.Nil(t, mapping)
		}
	})

	t.Run("features cannot override decimal safety", func(t *testing.T) {
		for _, config := range []map[string]any{{"scaling_factor": 1e18}, {"type": "double"}, {"ignore_malformed": true}, {"null_value": 0}} {
			mapping, err := buildTestIndexMappings([]*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Keyword, Config: config}}}})
			var failure *interfaces.DecimalIndexError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, "unsafe_mapping_override", failure.Reason)
			assert.Nil(t, mapping)
		}
	})
	t.Run("decimal mapping uses declared scale and rejects unknown precision", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			attributes map[string]any
			factor     float64
		}{
			{name: "amount", attributes: map[string]any{"precision": 12, "scale": 2}, factor: 100},
			{name: "numeric", attributes: map[string]any{"precision": 15, "scale": 4}, factor: 10000},
			{name: "dataset", attributes: map[string]any{"precision": 12, "scale": 2}, factor: 100},
			{name: "integer decimal", attributes: map[string]any{"precision": 15, "scale": 0}, factor: 1},
			{name: "negative scale", attributes: map[string]any{"precision": 2, "scale": -3}, factor: 1},
			{name: "unknown"},
			{name: "wide declared precision", attributes: map[string]any{"precision": 38, "scale": 18}, factor: 1e18},
			{name: "wide precision with cents", attributes: map[string]any{"precision": 38, "scale": 2}, factor: 100},
			{name: "largest finite factor", attributes: map[string]any{"precision": 1000, "scale": 308}, factor: 1e308},
			{name: "non finite factor", attributes: map[string]any{"precision": 1000, "scale": 309}},
			{name: "scale exceeds precision", attributes: map[string]any{"precision": 3, "scale": 5}, factor: 1e5},
			{name: "dataset scale exceeds precision", attributes: map[string]any{"precision": 3, "scale": 5}, factor: 1e5},
			{name: "invalid precision", attributes: map[string]any{"precision": 0, "scale": 13}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				properties, err := buildTestIndexMappings([]*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: tc.attributes}})
				if tc.factor == 0 {
					require.Error(t, err)
					assert.Nil(t, properties)
					return
				}
				require.NoError(t, err)
				if tc.factor == 1 {
					assert.Equal(t, map[string]any{"type": "long", "coerce": false}, properties["amount"])
				} else {
					assert.Equal(t, map[string]any{"type": "scaled_float", "scaling_factor": tc.factor}, properties["amount"])
				}
			})
		}
	})
	t.Run("original type alone does not declare decimal precision", func(t *testing.T) {
		mapping, err := buildTestIndexMappings([]*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, OriginalType: "decimal(12,2)"}})
		var failure *interfaces.DecimalIndexError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, "missing_precision_scale", failure.Reason)
		assert.Nil(t, mapping)
	})
	t.Run("maps resource types and user-defined feature fields", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
			{Name: "wide", Type: interfaces.DataType_LargeInteger},
			{Name: "unsigned_id", Type: interfaces.DataType_UnsignedInteger},
			{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}},
			{Name: "payload", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
			{Name: "location", Type: interfaces.DataType_Point},
			{Name: "embedding", Type: interfaces.DataType_Vector, Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
				Config:      map[string]any{"dimension": 3, "embedding_model": "model-1"},
			}}},
			{Name: "title", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{
				{FeatureName: "user-defined-keyword-name", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 128}},
				{FeatureName: "user-defined-fulltext-name", FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "standard"}},
			}},
			{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{
				{FeatureName: "user-defined-keyword-name", FeatureType: interfaces.PropertyFeatureType_Keyword, Config: map[string]any{"ignore_above": 256}},
				{FeatureName: "user-defined-fulltext-name", FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: map[string]any{"analyzer": "hanlp_index"}},
				{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 768, "embedding_model": "model-2"}},
			}},
			{Name: "summary", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
				RefProperty: "embedding",
				Config:      map[string]any{"dimension": 3, "embedding_model": "model-1"},
			}}},
		})

		require.NoError(t, err)
		assert.Equal(t, map[string]any{"type": "long"}, properties["id"])
		assert.Equal(t, map[string]any{"type": "keyword"}, properties["wide"])
		assert.Equal(t, map[string]any{"type": "unsigned_long"}, properties["unsigned_id"])
		assert.Equal(t, map[string]any{"type": "object", "enabled": false}, properties["payload"])
		assert.Equal(t, map[string]any{"type": "geo_point"}, properties["location"])
		assert.Equal(t, 100.0, properties["amount"].(map[string]any)["scaling_factor"])
		wantVectorMethod := map[string]any{
			"name":       "hnsw",
			"engine":     "lucene",
			"space_type": "cosinesimil",
			"parameters": map[string]any{"ef_construction": 256, "m": 48},
		}
		assert.Equal(t, map[string]any{"type": "knn_vector", "dimension": 3, "method": wantVectorMethod}, properties["embedding"])

		title := properties["title"].(map[string]any)
		assert.Equal(t, "keyword", title["type"])
		assert.Equal(t, 128, title["ignore_above"])
		assert.Equal(t, map[string]any{"type": "text", "analyzer": "standard"}, title["fields"].(map[string]any)["user-defined-fulltext-name"])
		body := properties["body"].(map[string]any)
		assert.Equal(t, "text", body["type"])
		assert.Equal(t, "hanlp_index", body["analyzer"])
		assert.Equal(t, map[string]any{"type": "keyword", "ignore_above": 256}, body["fields"].(map[string]any)["user-defined-keyword-name"])
		assert.Equal(t, map[string]any{"type": "knn_vector", "dimension": 768, "method": wantVectorMethod}, properties["body_vector"])
		assert.NotContains(t, properties, "summary_vector")
		assert.NotContains(t, properties, "embedding_vector")
	})

	t.Run("inherits the index analyzer when the saved override is empty", func(t *testing.T) {
		config := map[string]any{"analyzer": "", "search_analyzer": "standard"}
		feature := interfaces.PropertyFeature{FeatureName: "fulltext", FeatureType: interfaces.PropertyFeatureType_Fulltext, Config: config}
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{Name: "title", Type: interfaces.DataType_String, Features: []interfaces.PropertyFeature{feature}},
			{Name: "body", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{feature}},
		})
		require.NoError(t, err)
		title := properties["title"].(map[string]any)
		assert.Equal(t, map[string]any{"type": "text", "search_analyzer": "standard"}, title["fields"].(map[string]any)["fulltext"])
		assert.Equal(t, map[string]any{"type": "text", "search_analyzer": "standard"}, properties["body"])
		assert.Equal(t, map[string]any{"analyzer": "", "search_analyzer": "standard"}, config)
	})

	t.Run("preserves JSON enabled attributes without adding defaults", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{Name: "legacy", Type: interfaces.DataType_Json},
			{Name: "enabled", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": true}},
			{Name: "disabled", Type: interfaces.DataType_Json, Attributes: map[string]any{"enabled": false}},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"type": "object"}, properties["legacy"])
		assert.Equal(t, map[string]any{"type": "object", "enabled": true}, properties["enabled"])
		assert.Equal(t, map[string]any{"type": "object", "enabled": false}, properties["disabled"])
	})

	t.Run("creates fulltext subfield without feature config", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{{
			Name: "title",
			Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
			}},
		}})

		require.NoError(t, err)
		title := properties["title"].(map[string]any)
		assert.Equal(t, map[string]any{"type": "text"}, title["fields"].(map[string]any)["fulltext"])
	})

	t.Run("creates keyword subfield without feature config", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{{
			Name: "body",
			Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Keyword,
			}},
		}})

		require.NoError(t, err)
		body := properties["body"].(map[string]any)
		assert.Equal(t, map[string]any{"type": "keyword"}, body["fields"].(map[string]any)["keyword"])
	})

	t.Run("normalizes qualified feature names to subfield names", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{
				Name: "title",
				Type: interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "title.analyzed",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			},
			{
				Name: "body",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "body.raw",
					FeatureType: interfaces.PropertyFeatureType_Keyword,
				}},
			},
		})

		require.NoError(t, err)
		titleFields := properties["title"].(map[string]any)["fields"].(map[string]any)
		assert.Contains(t, titleFields, "analyzed")
		assert.NotContains(t, titleFields, "title.analyzed")
		bodyFields := properties["body"].(map[string]any)["fields"].(map[string]any)
		assert.Contains(t, bodyFields, "raw")
		assert.NotContains(t, bodyFields, "body.raw")
	})

	t.Run("uses property name when original name differs", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{
				Name:         "title",
				OriginalName: "source_title",
				Type:         interfaces.DataType_String,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "title.analyzed",
					FeatureType: interfaces.PropertyFeatureType_Fulltext,
				}},
			},
			{
				Name:         "body",
				OriginalName: "source_body",
				Type:         interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureName: "body.raw",
					FeatureType: interfaces.PropertyFeatureType_Keyword,
				}},
			},
		})

		require.NoError(t, err)
		assert.Contains(t, properties["title"].(map[string]any)["fields"].(map[string]any), "analyzed")
		assert.Contains(t, properties["body"].(map[string]any)["fields"].(map[string]any), "raw")
	})

	t.Run("rejects unsupported resource type", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{{Name: "raw", Type: interfaces.DataType_Other, OriginalType: "_text"}})

		require.Error(t, err)
		assert.Nil(t, properties)
		assert.ErrorContains(t, err, "unsupported schema field")
	})

	t.Run("rejects unsupported configured feature", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{{
			Name: "name",
			Type: interfaces.DataType_String,
			Features: []interfaces.PropertyFeature{{
				FeatureType: "unsupported",
				Config:      map[string]any{"x": true},
			}},
		}})

		require.Error(t, err)
		assert.Nil(t, properties)
		assert.ErrorContains(t, err, "unsupported feature type")
	})

	t.Run("rejects unresolved generated vector dimension", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{{
			Name: "content",
			Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{
				FeatureType: interfaces.PropertyFeatureType_Vector,
			}},
		}})

		require.Error(t, err)
		assert.Nil(t, properties)
		assert.ErrorContains(t, err, "has no resolved dimension")
	})

	t.Run("rejects generated vector field collision", func(t *testing.T) {
		properties, err := buildTestIndexMappings([]*interfaces.Property{
			{
				Name: "content",
				Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
					Config:      map[string]any{"dimension": 768},
				}},
			},
			{Name: "content_vector", Type: interfaces.DataType_String},
		})

		require.Error(t, err)
		assert.Nil(t, properties)
		assert.ErrorContains(t, err, `generated vector field "content_vector" conflicts with declared field`)
	})
}

func TestPrepareIndexSchema(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryDataset,
		SchemaDefinition: []*interfaces.Property{
			{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}},
			{Name: "at", Type: interfaces.DataType_Timestamp},
		},
		SourceMetadata: map[string]any{"columns": "not table metadata"},
	}
	schema, err := PrepareIndexSchema(resource)
	require.NoError(t, err)
	require.Len(t, schema, 2)
	assert.Equal(t, map[string]any{"precision": 12, "scale": 2, "scaling_factor": float64(100)}, schema[0].Attributes)
	assert.Equal(t, "scaled_float", schema[0].OriginalType)
	assert.Equal(t, interfaces.DataType_Decimal, schema[0].Type)
	assert.Equal(t, map[string]any{"format": "strict_date_optional_time"}, schema[1].Attributes)
	assert.Equal(t, "date", schema[1].OriginalType)
	assert.Empty(t, resource.SchemaDefinition[1].Attributes)
}

func TestTableSchemaWithColumnPrecision(t *testing.T) {
	resource := &interfaces.Resource{
		Category:         interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}},
		SourceMetadata:   map[string]any{"columns": "invalid column metadata"},
	}
	schema, err := tableSchemaWithColumnPrecision(resource)
	require.ErrorContains(t, err, "invalid stored source column metadata")
	assert.Nil(t, schema)
}

func TestPrepareIndexSchemaCopiesScannedPrecision(t *testing.T) {
	amount := &interfaces.Property{Name: "amount", OriginalName: "source_amount", Type: interfaces.DataType_Decimal,
		Attributes: map[string]any{"label": "Amount"}}
	updatedAt := &interfaces.Property{Name: "at", OriginalName: "source_at", Type: interfaces.DataType_Timestamp,
		OriginalType: "timestamp with time zone"}
	createdAt := &interfaces.Property{Name: "created", OriginalName: "source_created", Type: interfaces.DataType_Datetime}
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{amount, updatedAt, createdAt},
		SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{
			{Name: "source_amount", NumPrecision: 12, NumScale: 2},
			{Name: "source_at", DatetimePrecision: 9},
			{Name: "source_created", DatetimePrecision: 6},
		}},
	}
	schema, err := PrepareIndexSchema(resource)
	require.NoError(t, err)
	require.Len(t, schema, 3)
	assert.Equal(t, map[string]any{"label": "Amount", "precision": 12, "scale": 2, "scaling_factor": float64(100)}, schema[0].Attributes)
	assert.Equal(t, 9, schema[1].Attributes["datetime_precision"])
	assert.Equal(t, 6, schema[2].Attributes["datetime_precision"])
	assert.Equal(t, "date_nanos", schema[1].OriginalType)
	assert.Equal(t, "date_nanos", schema[2].OriginalType)
	assert.Equal(t, "timestamp with time zone", updatedAt.OriginalType)
	assert.Equal(t, map[string]any{"label": "Amount"}, amount.Attributes)
	assert.Nil(t, updatedAt.Attributes)
}

func TestPrepareIndexSchemaUsesSavedDatetimeAndSourceDecimalPrecision(t *testing.T) {
	resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{
		{Name: "at", OriginalName: "source_at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"datetime_precision": 0}},
		{Name: "amount", OriginalName: "source_amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}},
	}, SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{
		{Name: "source_at", DatetimePrecision: 6},
		{Name: "source_amount", NumPrecision: 12, NumScale: 0},
	}}}
	schema, err := PrepareIndexSchema(resource)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"datetime_precision": 0, "format": "strict_date_optional_time"}, schema[0].Attributes)
	assert.Equal(t, "date", schema[0].OriginalType)
	assert.Equal(t, "long", schema[1].OriginalType)
	assert.Equal(t, map[string]any{"precision": 12, "scale": 0, "coerce": false}, schema[1].Attributes)
}

func TestCursorPrimaryKeyFieldsIncludesTemporalFields(t *testing.T) {
	keys := []string{"device", "observed"}
	resource := &interfaces.Resource{
		IndexConfig: &interfaces.ResourceIndexConfig{PrimaryKeyFields: keys},
		SchemaDefinition: []*interfaces.Property{
			{Name: "device", Type: interfaces.DataType_String},
			{Name: "observed", Type: interfaces.DataType_Date},
		},
	}
	assert.Equal(t, keys, CursorPrimaryKeyFields(resource))
	for _, dataType := range []string{interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
		resource.SchemaDefinition[1].Type = dataType
		assert.Equal(t, keys, CursorPrimaryKeyFields(resource), dataType)
	}
}
