// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package dataset

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestPrepareDocument(t *testing.T) {
	t.Run("writes date strings without using the deployment timezone", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
			{Name: "day", Type: interfaces.DataType_Date},
			{Name: "site.metrics.day", Type: interfaces.DataType_Date},
		}}
		valid := map[string]any{
			"day":          []any{"2024-02-29", nil},
			"site.metrics": []any{nil, map[string]any{"day": "2026-10-14"}, map[string]any{"label": "missing date"}},
			"extra":        "not a declared date",
		}
		document, _, err := prepareDocument(t.Context(), resource, valid)
		require.NoError(t, err)
		encoded, err := jsoncodec.Marshal(document)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"day":["2024-02-29",null],
			"site.metrics":[null,{"day":"2026-10-14"},{"label":"missing date"}],
			"extra":"not a declared date"
		}`, string(encoded))
		assert.Equal(t, []any{"2024-02-29", nil}, valid["day"])

		for _, tc := range []struct {
			name  string
			input map[string]any
			field string
		}{
			{"invalid calendar day", map[string]any{"day": "2025-02-29"}, "day"},
			{"short month", map[string]any{"day": "2026-1-14"}, "day"},
			{"year zero", map[string]any{"day": "0000-01-01"}, "day"},
			{"datetime string", map[string]any{"day": "2026-10-14T00:00:00Z"}, "day"},
			{"epoch milliseconds", map[string]any{"day": json.Number("1791936000000")}, "day"},
			{"dotted key", map[string]any{"site.metrics.day": false}, "site.metrics.day"},
			{"dotted object inside array", map[string]any{"site.metrics": []any{map[string]any{"day": "2026-10-14"}, map[string]any{"day": []any{nil, "2026-10-32"}}}}, "site.metrics.day"},
			{"nested date alongside literal dotted key", map[string]any{"site.metrics.day": "2026-10-14", "site": map[string]any{"metrics": map[string]any{"day": 123}}}, "site.metrics.day"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc, _, err := prepareDocument(t.Context(), resource, tc.input)
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, tc.field, httpErr.Metadata["FieldName"])
				assert.Contains(t, httpErr.ErrorDetails, "YYYY-MM-DD")
				assert.Nil(t, doc)
			})
		}
	})

	t.Run("datetime fields use UTC strings without mutating input", func(t *testing.T) {
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{
			{Name: "created_at", Type: interfaces.DataType_Datetime},
			{Name: "recorded_at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": "epoch_millis"}},
			{Name: "observed_at", Type: interfaces.DataType_Timestamp},
			{Name: "site.metrics.at", Type: interfaces.DataType_Datetime},
			{Name: "label", Type: interfaces.DataType_String},
		}}
		measurements := []any{map[string]any{"at": "2024-01-01T00:00:00.987654Z", "label": "2024-01-01T00:00:01Z"}, map[string]any{"value": 42}}
		observed := []any{"2024-01-01T00:00:00.120000Z", "2024-01-01T00:00:00.456789-05:00", nil, "2024-01-01T00:00:00Z"}
		original := map[string]any{
			"created_at":      "2026-11-04T13:14:15.123456+08:00",
			"recorded_at":     "2024-01-01T00:00:00Z",
			"observed_at":     observed,
			"site.metrics.at": "2024-01-01T00:00:00.123456Z",
			"site.metrics":    measurements,
			"site":            map[string]any{"metrics": map[string]any{"at": "2024-01-01T00:00:00.456789Z"}},
			"label":           "2024-01-01T00:00:00Z",
		}
		document, _, err := prepareDocument(t.Context(), resource, original)
		require.NoError(t, err)
		encoded, err := jsoncodec.Marshal(document)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"created_at":"2026-11-04T05:14:15.123456Z",
			"recorded_at":"2024-01-01T00:00:00Z",
			"observed_at":["2024-01-01T00:00:00.12Z","2024-01-01T05:00:00.456789Z",null,"2024-01-01T00:00:00Z"],
			"site.metrics.at":"2024-01-01T00:00:00.123456Z",
			"site.metrics":[{"at":"2024-01-01T00:00:00.987654Z","label":"2024-01-01T00:00:01Z"},{"value":42}],
			"site":{"metrics":{"at":"2024-01-01T00:00:00.456789Z"}},
			"label":"2024-01-01T00:00:00Z"
		}`, string(encoded))
		assert.Equal(t, "2026-11-04T13:14:15.123456+08:00", original["created_at"])
		assert.Equal(t, "2024-01-01T00:00:00Z", original["recorded_at"])
		assert.Equal(t, "2024-01-01T00:00:00.120000Z", observed[0])
		assert.Equal(t, "2024-01-01T00:00:00.987654Z", measurements[0].(map[string]any)["at"])
	})

	t.Run("checks the declared nanosecond field range before indexing", func(t *testing.T) {
		resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
			{Name: "at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{
				"datetime_precision": json.Number("9"), "format": "strict_date_optional_time_nanos",
			}},
		}}
		for _, value := range []string{"1969-12-31T23:59:59.999999999Z", "2262-04-11T23:47:16.854775808Z"} {
			_, _, err := prepareDocument(t.Context(), resource, map[string]any{"at": value})
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, "at", httpErr.Metadata["FieldName"])
			assert.Contains(t, httpErr.ErrorDetails, "outside the OpenSearch date_nanos range")
		}
		document, _, err := prepareDocument(t.Context(), resource, map[string]any{"at": "2026-11-04T13:14:15.123456789+08:00"})
		require.NoError(t, err)
		assert.Equal(t, "2026-11-04T05:14:15.123456789Z", document["at"])
	})

	t.Run("rejects invalid datetime values before indexing", func(t *testing.T) {
		const valid = "2026-11-04T13:14:15.123456+08:00"
		resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
			{Name: "site.metrics.at", Type: interfaces.DataType_Timestamp, Attributes: map[string]any{"format": "epoch_millis"}},
		}}
		for _, tc := range []struct {
			name  string
			value any
		}{
			{"short numeric year", json.Number("2026")},
			{"fractional epoch", json.Number("1760445296123.0")},
			{"numeric string", "1704067200456"},
			{"calendar date", "2026-11-04"},
			{"no time zone", "2026-11-04T13:14:15"},
			{"space separator", "2026-11-04 13:14:15Z"},
			{"single-digit hour", "2026-11-04T3:14:15Z"},
			{"invalid offset", "2026-11-04T13:14:15+00:60"},
			{"invalid fraction", "2026-11-04T13:14:15.1234567890Z"},
			{"out of range UTC year", "0001-01-01T00:00:00+08:00"},
			{"object", map[string]any{"value": valid}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				document, _, err := prepareDocument(t.Context(), resource, map[string]any{
					"site.metrics.at": valid,
					"site.metrics":    map[string]any{"other": valid},
					"site": map[string]any{"metrics": []any{nil, map[string]any{
						"at": []any{valid, tc.value},
					}}},
				})
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Equal(t, "site.metrics.at", httpErr.Metadata["FieldName"])
				assert.Contains(t, httpErr.ErrorDetails, "RFC3339")
				assert.Nil(t, document)
			})
		}
	})

	t.Run("scale may exceed precision without accepting out of range values", func(t *testing.T) {
		resource := &interfaces.Resource{LocalIndexName: "index", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 3, "scale": 5}}}}
		for _, value := range []string{"0.00123", "0.01234", "0.001234"} {
			original := map[string]any{"amount": value}
			document, pending, err := prepareDocument(context.Background(), resource, original)
			if value == "0.00123" {
				require.NoError(t, err)
				assert.Equal(t, value, document["amount"])
			} else {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Nil(t, document)
			}
			assert.Empty(t, pending)
			assert.Equal(t, value, original["amount"])
		}
	})

	t.Run("integer decimal encoding preserves the source document", func(t *testing.T) {
		resource := &interfaces.Resource{LocalIndexName: "index", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 38, "scale": 0}}}}
		original := map[string]any{"amount": "9007199254740993"}
		encoded, pending, err := prepareDocument(context.Background(), resource, original)
		require.NoError(t, err)
		assert.Equal(t, int64(9007199254740993), encoded["amount"])
		assert.Equal(t, "9007199254740993", original["amount"])
		assert.Empty(t, pending)
	})

	res := &interfaces.Resource{LocalIndexName: "index", Category: interfaces.ResourceCategoryDataset, SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}}}}
	for _, tc := range []struct {
		value string
		valid bool
	}{{"13052.52", true}, {"-123456.78", true}, {"10.00", true}, {"10000000000.00", false}, {"1.234", false}} {
		t.Run(tc.value, func(t *testing.T) {
			original := map[string]any{"amount": tc.value}
			document, pending, err := prepareDocument(context.Background(), res, original)
			if tc.valid {
				require.NoError(t, err)
				assert.Equal(t, original, document)
				assert.Empty(t, pending)
			} else {
				var httpErr *httperrors.HTTPError
				require.ErrorAs(t, err, &httpErr)
				assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
				assert.Nil(t, document)
				assert.Empty(t, pending)
			}
			assert.Equal(t, tc.value, original["amount"])
		})
	}
}

func TestMaterializeDocument(t *testing.T) {
	resource := &interfaces.Resource{
		LocalIndexName: "vega-dataset-index",
		IndexConfig:    &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "embedding-1"},
		SchemaDefinition: []*interfaces.Property{{
			Name: "content", Type: interfaces.DataType_Text,
			Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": json.Number("2")}}},
		}},
	}

	t.Run("generates a missing derived vector before writing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{mfs: mfs}
		// The write path uses the dimension persisted in the Resource schema,
		// rather than resolving it again from the model registry.
		model := &interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 99}
		mfs.EXPECT().GetModelByID(gomock.Any(), "embedding-1").Return(model, nil)
		mfs.EXPECT().GetVector(gomock.Any(), model, []string{"hello"}).Return([]*interfaces.VectorResp{{Vector: []float32{0.1, 0.2}}}, nil)

		input := map[string]any{"content": "hello"}
		document, err := ds.materializeDocument(context.Background(), resource, input)

		require.NoError(t, err)
		assert.Equal(t, "hello", document["content"])
		assert.Equal(t, []float32{0.1, 0.2}, document["content_vector"])
		assert.NotContains(t, input, "content_vector")
	})

	t.Run("uses an explicit derived vector without inference", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{mfs: mfs}

		document, err := ds.materializeDocument(context.Background(), resource, map[string]any{"content_vector": []any{0.1, 0.2}})

		require.NoError(t, err)
		assert.Equal(t, []any{0.1, 0.2}, document["content_vector"])
	})

	t.Run("accepts an explicit derived vector decoded with precise JSON", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{mfs: mfs}
		var input map[string]any
		require.NoError(t, jsoncodec.UnmarshalDecode(jsontext.NewDecoder(strings.NewReader(`{"content_vector":[0.1,0.2]}`)), &input))

		document, err := ds.materializeDocument(context.Background(), resource, input)

		require.NoError(t, err)
		assert.Equal(t, []any{json.Number("0.1"), json.Number("0.2")}, document["content_vector"])
	})

	t.Run("accepts a vector field decoded with precise JSON", func(t *testing.T) {
		resource := &interfaces.Resource{
			Builtin:        true,
			LocalIndexName: "vega-dataset-index",
			SchemaDefinition: []*interfaces.Property{{
				Name: "_vector", Type: interfaces.DataType_Vector,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": float64(2)}}},
			}},
		}
		var input map[string]any
		require.NoError(t, jsoncodec.UnmarshalDecode(jsontext.NewDecoder(strings.NewReader(`{"_vector":[0.1,0.2]}`)), &input))

		document, err := (&datasetService{}).materializeDocument(context.Background(), resource, input)

		require.NoError(t, err)
		assert.Equal(t, []any{json.Number("0.1"), json.Number("0.2")}, document["_vector"])
	})

	for _, tc := range []struct {
		name    string
		field   string
		builtin bool
		schema  []*interfaces.Property
	}{
		{name: "undeclared built-in vector", field: "_vector", builtin: true},
		{name: "legacy reserved vector in ordinary dataset", field: "_vector", schema: []*interfaces.Property{{Name: "_vector", Type: interfaces.DataType_Vector}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := &interfaces.Resource{LocalIndexName: "index", Builtin: tc.builtin, SchemaDefinition: tc.schema}
			document, err := (&datasetService{}).materializeDocument(t.Context(), resource, map[string]any{tc.field: []float32{0.1}})
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, tc.field, httpErr.Metadata["FieldName"])
			assert.Nil(t, document)
		})
	}

	t.Run("preserves a declared dotted field and nested JSON keys", func(t *testing.T) {
		resource := &interfaces.Resource{LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{
			{Name: "data_properties.name", Type: interfaces.DataType_String},
			{Name: "payload", Type: interfaces.DataType_Json},
		}}
		input := map[string]any{"data_properties.name": "A", "payload": map[string]any{"extra": true}}
		document, err := (&datasetService{}).materializeDocument(t.Context(), resource, input)
		require.NoError(t, err)
		assert.Equal(t, input, document)
	})

	t.Run("does not write when inference fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		ds := &datasetService{mfs: mfs}
		model := &interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 2}
		mfs.EXPECT().GetModelByID(gomock.Any(), "embedding-1").Return(model, nil)
		mfs.EXPECT().GetVector(gomock.Any(), model, []string{"hello"}).Return(nil, errors.New("inference unavailable"))

		input := map[string]any{"content": "hello"}
		_, err := ds.materializeDocument(context.Background(), resource, input)

		require.Error(t, err)
		assert.ErrorContains(t, err, "inference unavailable")
		assert.NotContains(t, input, "content_vector")
	})

	t.Run("rejects a legacy vector feature without a persisted dimension", func(t *testing.T) {
		legacy := &interfaces.Resource{
			LocalIndexName: "vega-dataset-index",
			SchemaDefinition: []*interfaces.Property{{
				Name: "content", Type: interfaces.DataType_Text,
				Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}},
			}},
		}

		_, err := (&datasetService{}).materializeDocument(context.Background(), legacy, map[string]any{"content": "hello"})

		require.ErrorContains(t, err, "no valid dimension")
	})
}

func TestMaterializeDocuments(t *testing.T) {
	for _, builtin := range []bool{false, true} {
		t.Run(fmt.Sprintf("preserves extra fields in a document (built-in: %t)", builtin), func(t *testing.T) {
			resource := &interfaces.Resource{
				LocalIndexName: "index", Category: interfaces.ResourceCategoryDataset, Builtin: builtin,
				SchemaDefinition: []*interfaces.Property{
					{Name: "data_properties.name", OriginalName: "data_properties.name", Type: interfaces.DataType_String},
					{Name: "data_properties.amount", OriginalName: "data_properties.amount", Type: interfaces.DataType_Decimal,
						Attributes: map[string]any{"precision": 18, "scale": 0}},
				},
			}
			input := map[string]any{
				"color": "blue",
				"data_properties": []any{map[string]any{
					"name": "amount", "amount": "9007199254740993",
					"mask_rule": map[string]any{"kind": "fixed", "replacement": "*"},
				}},
				"title_vector": []any{1, 2},
			}
			result, err := (&datasetService{}).materializeDocument(t.Context(), resource, input)
			require.NoError(t, err)
			assert.Equal(t, input, result)
		})
	}

	t.Run("invalid decimal batch fails before any downstream request", func(t *testing.T) {
		manager := vmock.NewMockLocalIndexManager(gomock.NewController(t))
		service := &datasetService{lim: manager}
		resource := &interfaces.Resource{LocalIndexName: "index", SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, Attributes: map[string]any{"precision": 12, "scale": 2}}}}
		result, err := service.materializeDocuments(context.Background(), resource, []map[string]any{{"amount": "13052.52"}, {"amount": "1.234"}})
		require.Error(t, err)
		assert.Nil(t, result)
	})

	for i, id := range []any{nil, 123, "", " \t", strings.Repeat("a", 513), strings.Repeat("界", 171), string([]byte{0xff})} {
		t.Run(fmt.Sprintf("invalid ID %d", i), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mfs := vmock.NewMockModelFactoryService(ctrl)
			resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
			results, err := (&datasetService{mfs: mfs}).materializeDocuments(context.Background(), resource, []map[string]any{{"_id": "valid", "content": "hello"}, {"_id": id}})
			require.Error(t, err)
			assert.Nil(t, results)
		})
	}
	for _, tc := range []struct {
		name                string
		modelErr, vectorErr error
	}{
		{name: "batches inference"}, {name: "registry failure", modelErr: errors.New("secret registry detail")}, {name: "inference failure", vectorErr: errors.New("secret model detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mfs := vmock.NewMockModelFactoryService(ctrl)
			resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 2}}}}}}
			model := &interfaces.SmallModel{ModelID: "model"}
			mfs.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, tc.modelErr).Times(1)
			if tc.modelErr == nil {
				mfs.EXPECT().GetVector(gomock.Any(), model, []string{"one", "two"}).Return([]*interfaces.VectorResp{{Vector: []float32{1, 2}}, {Vector: []float32{3, 4}}}, tc.vectorErr).Times(1)
			}
			inputs := []map[string]any{{"_id": "first", "content": "one"}, {"_id": "second", "content": "two"}, {"_id": "explicit", "content_vector": []float32{5, 6}}}

			results, err := (&datasetService{mfs: mfs}).materializeDocuments(context.Background(), resource, inputs)
			if tc.modelErr != nil || tc.vectorErr != nil {
				require.Error(t, err)
				assert.Nil(t, results)
				if tc.modelErr != nil {
					assert.ErrorIs(t, err, tc.modelErr)
				} else {
					assert.ErrorIs(t, err, tc.vectorErr)
				}
			} else {
				require.NoError(t, err)
				require.Len(t, results, 3)
				assert.Equal(t, "first", results[0].ID)
				assert.Equal(t, "second", results[1].ID)
				assert.Equal(t, "explicit", results[2].ID)
				for i, result := range results {
					assert.NotContains(t, result.Document, "_id")
					assert.Equal(t, result.ID, inputs[i]["_id"])
				}
				assert.Equal(t, []float32{1, 2}, results[0].Document["content_vector"])
				assert.Equal(t, []float32{3, 4}, results[1].Document["content_vector"])
				assert.Equal(t, []float32{5, 6}, results[2].Document["content_vector"])
			}
			assert.NotContains(t, inputs[0], "content_vector")
		})
	}
	t.Run("bounds inference calls and keeps document association", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mfs := vmock.NewMockModelFactoryService(ctrl)
		model := &interfaces.SmallModel{ModelID: "model"}
		resource := &interfaces.Resource{LocalIndexName: "index", IndexConfig: &interfaces.ResourceIndexConfig{DefaultEmbeddingModel: "model"}, SchemaDefinition: []*interfaces.Property{{Name: "content", Type: interfaces.DataType_Text, Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector, Config: map[string]any{"dimension": 1}}}}}}
		mfs.EXPECT().GetModelByID(gomock.Any(), "model").Return(model, nil).Times(1)
		calls := 0
		mfs.EXPECT().GetVector(gomock.Any(), model, gomock.Any()).DoAndReturn(func(_ context.Context, _ *interfaces.SmallModel, words []string) ([]*interfaces.VectorResp, error) {
			calls++
			assert.LessOrEqual(t, len(words), 128)
			result := make([]*interfaces.VectorResp, len(words))
			for i, word := range words {
				value, err := strconv.Atoi(word)
				require.NoError(t, err)
				result[i] = &interfaces.VectorResp{Vector: []float32{float32(value)}}
			}
			return result, nil
		}).Times(2)
		inputs := make([]map[string]any, 129)
		for i := range inputs {
			inputs[i] = map[string]any{"_id": strconv.Itoa(i), "content": strconv.Itoa(i)}
		}
		results, err := (&datasetService{mfs: mfs}).materializeDocuments(context.Background(), resource, inputs)
		assert.Equal(t, 2, calls)
		require.NoError(t, err)
		for i := range inputs {
			assert.Equal(t, strconv.Itoa(i), results[i].ID)
			assert.NotContains(t, results[i].Document, "_id")
			assert.Equal(t, []float32{float32(i)}, results[i].Document["content_vector"])
		}
	})

}
