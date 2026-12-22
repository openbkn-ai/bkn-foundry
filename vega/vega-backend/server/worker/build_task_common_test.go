// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestParseBuildIndexName(t *testing.T) {
	resourceID, taskID, ok := parseBuildIndexName("vega-build-resource-task")
	assert.True(t, ok)
	assert.Equal(t, "resource", resourceID)
	assert.Equal(t, "task", taskID)

	for _, name := range []string{"foreign-resource-task", "vega-build-resource-task-extra", "vega-build-resource-"} {
		_, _, ok := parseBuildIndexName(name)
		assert.False(t, ok, name)
	}
}

func TestUpdateResourceIndexName(t *testing.T) {
	t.Run("updates empty old index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}}

		rs.EXPECT().InternalUpdateLocalIndexName(gomock.Any(), nil, "r1", "new-index").DoAndReturn(func(_ context.Context, _ *sql.Tx, id, indexName string) error {
			assert.Equal(t, "r1", id)
			assert.Equal(t, "new-index", indexName)
			return nil
		})

		require.NoError(t, updateResourceIndexName(context.Background(), resource, rs, "new-index"))
	})

	t.Run("skips unchanged index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, LocalIndexName: "same-index"}

		require.NoError(t, updateResourceIndexName(context.Background(), resource, rs, "same-index"))
	})

	t.Run("keeps old index after update failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, LocalIndexName: "old-index"}

		rs.EXPECT().InternalUpdateLocalIndexName(gomock.Any(), nil, "r1", "new-index").DoAndReturn(func(_ context.Context, _ *sql.Tx, id, indexName string) error {
			assert.Equal(t, "r1", id)
			assert.Equal(t, "new-index", indexName)
			return errors.New("update failed")
		})

		err := updateResourceIndexName(context.Background(), resource, rs, "new-index")

		require.Error(t, err)
		assert.Equal(t, "old-index", resource.LocalIndexName)
	})
}

func TestGenerateDocumentID(t *testing.T) {
	t.Run("preserves existing IDs for exact and escaped keys", func(t *testing.T) {
		id, err := generateDocumentID([]interfaces.KeyValue{
			{Key: "code", Value: "<&\u2028"},
			{Key: "id", Value: json.Number("18446744073709551615")},
		})
		require.NoError(t, err)
		assert.Equal(t, "a4a155bcfe38f3ad1283501a4700b5192446bd50967f49226bfeff8aac9e09c1", id)
	})
	keys := []interfaces.KeyValue{{Key: "customer_id", Value: "customer-1"}, {Key: "id", Value: 42}}

	docID, err := generateDocumentID(keys)
	require.NoError(t, err)
	assert.Len(t, docID, 64)

	sameDocID, err := generateDocumentID(keys)
	require.NoError(t, err)
	assert.Equal(t, docID, sameDocID)

	reorderedDocID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 42}, {Key: "customer_id", Value: "customer-1"}})
	require.NoError(t, err)
	assert.NotEqual(t, docID, reorderedDocID)

	documentKeys, err := extractKeyValues([]string{"customer_id", "id"}, map[string]any{"customer_id": "customer-2", "id": 99})
	require.NoError(t, err)
	docID, err = generateDocumentID(documentKeys)
	require.NoError(t, err)
	assert.Len(t, docID, 64)

	first, err := generateDocumentID([]interfaces.KeyValue{{Key: "customer_id", Value: "a-b"}, {Key: "id", Value: "c"}})
	require.NoError(t, err)
	second, err := generateDocumentID([]interfaces.KeyValue{{Key: "customer_id", Value: "a"}, {Key: "id", Value: "b-c"}})
	require.NoError(t, err)
	assert.NotEqual(t, first, second)

	_, err = extractKeyValues([]string{"customer_id", "id"}, map[string]any{"customer_id": "customer-2"})
	require.ErrorContains(t, err, `build key field "id" is missing`)
}

func TestCanonicalizeTemporalKeys(t *testing.T) {
	schema := []*interfaces.Property{
		{Name: "trade_day", OriginalName: "source_day", Type: interfaces.DataType_Date},
		{Name: "booked_at", OriginalName: "booked_at", Type: interfaces.DataType_Datetime},
		{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer},
	}
	dateID := func(t *testing.T, value any, sourceTypes map[string]string) string {
		t.Helper()
		keys := []interfaces.KeyValue{{Key: "trade_day", Value: value}, {Key: "id", Value: int64(7)}}
		canonicalizeTemporalKeys(keys, schema, sourceTypes)
		id, err := generateDocumentID(keys)
		require.NoError(t, err)
		return id
	}

	t.Run("one calendar day gives one document ID from every source", func(t *testing.T) {
		want, err := generateDocumentID([]interfaces.KeyValue{{Key: "trade_day", Value: "2024-01-01"}, {Key: "id", Value: int64(7)}})
		require.NoError(t, err)
		for name, tc := range map[string]struct {
			value       any
			sourceTypes map[string]string
		}{
			"API or request text": {value: "2024-01-01"},
			"driver value":        {value: time.Date(2024, 1, 1, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))},
			"checkpoint RFC3339":  {value: "2024-01-01T00:00:00+08:00"},
			"driver bytes":        {value: []byte("2024-01-01")},
			"Debezium epoch days": {value: json.Number("19723"), sourceTypes: map[string]string{"source_day": "io.debezium.time.Date"}},
			"Kafka Connect date":  {value: 19723, sourceTypes: map[string]string{"source_day": "org.apache.kafka.connect.data.Date"}},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, want, dateID(t, tc.value, tc.sourceTypes))
			})
		}
	})

	t.Run("other key types keep their existing document IDs", func(t *testing.T) {
		keys := []interfaces.KeyValue{{Key: "id", Value: int64(7)}, {Key: "unknown", Value: "2024-01-01T00:00:00Z"}}
		canonicalizeTemporalKeys(keys, schema, nil)
		assert.Equal(t, []interfaces.KeyValue{{Key: "id", Value: int64(7)}, {Key: "unknown", Value: "2024-01-01T00:00:00Z"}}, keys)
	})

	t.Run("day numbers without a CDC date type are not guessed", func(t *testing.T) {
		keys := []interfaces.KeyValue{{Key: "trade_day", Value: json.Number("19723")}}
		canonicalizeTemporalKeys(keys, schema, nil)
		assert.Equal(t, json.Number("19723"), keys[0].Value)
	})
}

func TestCanonicalizeDatetimeKeys(t *testing.T) {
	// 部署时区不是 UTC 时，以 UTC 承载的墙上时间也不能被换算。
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	schema := []*interfaces.Property{
		{Name: "booked_at", OriginalName: "booked_src", Type: interfaces.DataType_Datetime},
		{Name: "posted_at", OriginalName: "posted_at", Type: interfaces.DataType_Timestamp},
	}
	keyID := func(t *testing.T, field string, value any, sourceTypes map[string]string) string {
		t.Helper()
		keys := []interfaces.KeyValue{{Key: field, Value: value}}
		canonicalizeTemporalKeys(keys, schema, sourceTypes)
		id, err := generateDocumentID(keys)
		require.NoError(t, err)
		return id
	}
	cst := time.FixedZone("CST", 8*3600)
	logical := func(name string) map[string]string { return map[string]string{"booked_src": name} }

	t.Run("one wall clock gives one document ID from every source", func(t *testing.T) {
		want, err := generateDocumentID([]interfaces.KeyValue{{Key: "booked_at", Value: "2024-01-02 03:04:05.12"}})
		require.NoError(t, err)
		for name, tc := range map[string]struct {
			value       any
			sourceTypes map[string]string
		}{
			"MySQL DATETIME driver value":      {value: time.Date(2024, 1, 2, 3, 4, 5, 120000000, cst)},
			"PostgreSQL timestamp UTC carrier": {value: time.Date(2024, 1, 2, 3, 4, 5, 120000000, time.UTC)},
			"keys request text":                {value: "2024-01-02 03:04:05.120000"},
			"query result in server zone":      {value: "2024-01-02T03:04:05.12+08:00"},
			"same instant in UTC":              {value: "2024-01-01T19:04:05.12Z"},
			"Debezium Timestamp":               {value: json.Number("1704164645120"), sourceTypes: logical("io.debezium.time.Timestamp")},
			"Debezium MicroTimestamp":          {value: json.Number("1704164645120000"), sourceTypes: logical("io.debezium.time.MicroTimestamp")},
			"Debezium NanoTimestamp":           {value: int64(1704164645120000000), sourceTypes: logical("io.debezium.time.NanoTimestamp")},
			"Kafka Connect Timestamp":          {value: int64(1704164645120), sourceTypes: logical("org.apache.kafka.connect.data.Timestamp")},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, want, keyID(t, "booked_at", tc.value, tc.sourceTypes))
			})
		}
	})

	t.Run("fractional precision does not change the identity", func(t *testing.T) {
		whole := keyID(t, "posted_at", time.Date(2024, 1, 2, 3, 4, 5, 0, cst), nil)
		assert.Equal(t, whole, keyID(t, "posted_at", "2024-01-02 03:04:05.000000", nil))
		assert.Equal(t, whole, keyID(t, "posted_at", "2024-01-02T03:04:05", nil))
		assert.NotEqual(t, whole, keyID(t, "posted_at", "2024-01-02 03:04:05.000001", nil))
	})

	t.Run("numbers without a CDC timestamp type are not guessed", func(t *testing.T) {
		keys := []interfaces.KeyValue{{Key: "booked_at", Value: json.Number("1704164645120")}}
		canonicalizeTemporalKeys(keys, schema, nil)
		assert.Equal(t, json.Number("1704164645120"), keys[0].Value)
	})
}

func TestDatetimeDocumentValuesMatchSourceReads(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	schema := []*interfaces.Property{
		{Name: "booked_at", OriginalName: "booked_src", OriginalType: "timestamp", Type: interfaces.DataType_Timestamp},
		{Name: "paid_at", OriginalName: "paid_at", OriginalType: "timestamptz", Type: interfaces.DataType_Timestamp},
	}
	pgWallClock := func(nativeType string) bool { return nativeType == "timestamp" }

	t.Run("batch rows anchor zone-less values in the server zone", func(t *testing.T) {
		paid := time.Date(2024, 1, 1, 19, 4, 5, 0, time.UTC)
		doc := map[string]any{"booked_at": time.Date(2024, 1, 2, 3, 4, 5, 120000000, time.UTC), "paid_at": paid}
		require.NoError(t, anchorWallClockDatetimes(doc, schema, pgWallClock))
		assert.Equal(t, "2024-01-02T03:04:05.12+08:00", doc["booked_at"])
		assert.Equal(t, paid, doc["paid_at"], "zoned instants keep their value")
	})

	t.Run("without a connector the document is unchanged", func(t *testing.T) {
		native := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		doc := map[string]any{"booked_at": native}
		require.NoError(t, anchorWallClockDatetimes(doc, schema, nil))
		assert.Equal(t, native, doc["booked_at"])
	})

	t.Run("driver values without a CDC logical type are left to the connector", func(t *testing.T) {
		zoned := time.Date(2024, 1, 1, 19, 4, 5, 0, time.UTC)
		doc := map[string]any{"paid_at": zoned}
		require.NoError(t, normalizeBuildDocumentFields(doc, schema, nil))
		assert.Equal(t, zoned, doc["paid_at"], "a zoned instant must not be reread as a wall clock")
	})

	t.Run("CDC timestamps are wall clocks in the server zone", func(t *testing.T) {
		doc := map[string]any{"booked_at": json.Number("1704164645120000"), "paid_at": "2024-01-01T19:04:05Z"}
		sourceTypes := map[string]string{"booked_src": "io.debezium.time.MicroTimestamp", "paid_at": "io.debezium.time.ZonedTimestamp"}
		require.NoError(t, normalizeBuildDocumentFields(doc, schema, sourceTypes))
		assert.Equal(t, "2024-01-02T03:04:05.12+08:00", doc["booked_at"])
		assert.Equal(t, "2024-01-01T19:04:05Z", doc["paid_at"])
	})
}

func TestNormalizeBuildDocumentFields(t *testing.T) {
	t.Run("calendar dates keep source days and durations remain source values", func(t *testing.T) {
		native := time.Date(2026, 10, 19, 0, 0, 0, 0, time.FixedZone("test", 8*3600))
		doc := map[string]any{"day": native}
		require.NoError(t, normalizeBuildDocumentFields(doc, []*interfaces.Property{{Name: "day", Type: interfaces.DataType_Date}}, nil))
		assert.Equal(t, "2026-10-19", doc["day"])
		for _, value := range []any{"100:00:00", "-01:02:03.400000", json.Number("43200123456")} {
			doc := map[string]any{"clock": value}
			require.NoError(t, normalizeBuildDocumentFields(doc, []*interfaces.Property{{Name: "clock", Type: interfaces.DataType_Time}}, nil))
			assert.Equal(t, value, doc["clock"])
		}
	})
	t.Run("normalizes source clocks and preserves other fields", func(t *testing.T) {
		for _, input := range []any{"12:00:00.100000", []byte("12:00:00.100"), time.Date(2026, 10, 19, 12, 0, 0, 100000000, time.UTC)} {
			doc := map[string]any{"clock": input, "label": "12:00:00.100", "empty": nil}
			require.NoError(t, normalizeBuildDocumentFields(doc, []*interfaces.Property{{Name: "clock", Type: interfaces.DataType_Time}, {Name: "label", Type: interfaces.DataType_String}, {Name: "empty", Type: interfaces.DataType_Time}, {Name: "missing", Type: interfaces.DataType_Time}}, nil))
			assert.Equal(t, "12:00:00.1", doc["clock"])
			assert.Equal(t, "12:00:00.100", doc["label"])
			assert.Nil(t, doc["empty"])
			assert.NotContains(t, doc, "missing")
		}
	})
	schema := []*interfaces.Property{
		{Name: "payload", Type: interfaces.DataType_Json},
		{Name: "name", Type: interfaces.DataType_String},
	}

	t.Run("normalizes nulls and preserves string contents through storage and preview", func(t *testing.T) {
		for _, tc := range []struct{ source, stored, preview any }{
			{nil, nil, nil}, {"null", nil, nil}, {[]byte("null"), nil, nil},
			{`"null"`, "null", "null"}, {`""`, "", ""}, {"", "", ""},
			{`"scalar"`, "scalar", "scalar"}, {`42`, json.Number("42"), "42"},
		} {
			document := map[string]any{"payload": tc.source}
			require.NoError(t, normalizeBuildDocumentFields(document, schema, nil))
			assert.Equal(t, tc.stored, document["payload"])
			encoded, err := json.Marshal(document)
			require.NoError(t, err)
			var stored map[string]any
			require.NoError(t, jsoncodec.Unmarshal(encoded, &stored))
			assert.Contains(t, stored, "payload")
			preview, err := common.JSONQueryValueText(stored["payload"])
			require.NoError(t, err)
			assert.Equal(t, tc.preview, preview)
		}
	})

	t.Run("normalizes objects JSON text bytes null and empty values", func(t *testing.T) {
		document := map[string]any{
			"object":  map[string]any{"region": "cn"},
			"payload": `{"region":"cn"}`,
			"name":    "unchanged",
		}
		schemaWithValues := append([]*interfaces.Property{}, schema...)
		schemaWithValues = append(schemaWithValues,
			&interfaces.Property{Name: "object", Type: interfaces.DataType_Json},
			&interfaces.Property{Name: "bytes", Type: interfaces.DataType_Json},
			&interfaces.Property{Name: "null_value", Type: interfaces.DataType_Json},
			&interfaces.Property{Name: "empty_value", Type: interfaces.DataType_Json},
		)
		document["bytes"] = []byte(`{"tier":2}`)
		document["null_value"] = "null"
		document["empty_value"] = "  "

		require.NoError(t, normalizeBuildDocumentFields(document, schemaWithValues, nil))
		assert.Equal(t, map[string]any{"region": "cn"}, document["object"])
		assert.Equal(t, map[string]any{"region": "cn"}, document["payload"])
		assert.Equal(t, map[string]any{"tier": json.Number("2")}, document["bytes"])
		assert.Nil(t, document["null_value"])
		assert.Equal(t, "  ", document["empty_value"])
		assert.Equal(t, "unchanged", document["name"])
	})

	t.Run("preserves heterogeneous nested values and all JSON roots", func(t *testing.T) {
		for _, text := range []string{`{"items":[{"sku":"BOX-01","count":2}]}`, `{"items":["SENSOR-A","SENSOR-B"]}`, `{"items":[]}`, `{"items":null}`, `[{"id":9007199254740993}]`, `"value"`, `true`, `42`, `null`} {
			t.Run(text, func(t *testing.T) {
				doc := map[string]any{"payload": text}
				require.NoError(t, normalizeBuildDocumentFields(doc, schema, nil))
				encoded, err := json.Marshal(doc["payload"])
				require.NoError(t, err)
				assert.JSONEq(t, text, string(encoded))
				if text == `[{"id":9007199254740993}]` {
					assert.Contains(t, string(encoded), "9007199254740993")
				}
			})
		}
		values := []any{map[string]any{"items": []any{"a", map[string]any{"sku": "b"}}}, []any{1, true}, true, int64(9007199254740993)}
		for _, value := range values {
			doc := map[string]any{"payload": value}
			require.NoError(t, normalizeBuildDocumentFields(doc, schema, nil))
			assert.Equal(t, value, doc["payload"])
		}
	})

	for name, value := range map[string]any{
		"invalid JSON":         `{`,
		"unsupported Go value": make(chan int),
	} {
		t.Run(name, func(t *testing.T) {
			document := map[string]any{"payload": value}

			err := normalizeBuildDocumentFields(document, schema, nil)

			require.Error(t, err)
			assert.ErrorContains(t, err, `JSON field "payload"`)
		})
	}
}

func TestPrepareFullBuildIndex(t *testing.T) {
	t.Run("empty mark rebuild deletes existing task index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		resource := workerTestResource()
		amount := &interfaces.Property{Name: "amount", Type: interfaces.DataType_Decimal, OriginalType: "decimal(12,2)"}
		resource.SchemaDefinition = append(resource.SchemaDefinition, amount)
		task := workerTestFullTask(t, resource)
		indexName := buildIndexName(resource.ID, task.ID)

		lim.EXPECT().CheckIndexExist(gomock.Any(), indexName).Return(true, nil)
		lim.EXPECT().DeleteIndex(gomock.Any(), indexName).Return(nil)
		var createdSchema []*interfaces.Property
		lim.EXPECT().CreateIndex(gomock.Any(), indexName, gomock.Any(), gomock.Any(), true).DoAndReturn(
			func(_ context.Context, _ string, schema []*interfaces.Property, _ map[string]string, _ bool) error {
				createdSchema = schema
				return nil
			},
		)

		schema, err := recreateManagedLocalIndex(context.Background(), lim, indexName, task, resource)
		require.NoError(t, err)
		require.Len(t, schema, 2)
		assert.Same(t, createdSchema[1], schema[1])
		assert.Equal(t, map[string]any{"precision": 12, "scale": 2}, schema[1].Attributes)
		assert.Nil(t, amount.Attributes)
	})

	t.Run("nonempty mark cannot resume a missing task index", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		indexName := buildIndexName("r1", "t1")
		lim.EXPECT().CheckIndexExist(gomock.Any(), indexName).Return(false, nil)

		err := requireManagedLocalIndex(context.Background(), lim, indexName)
		require.ErrorContains(t, err, "cannot resume full build")
	})
}

func TestBuildLocalIndexSchemaBackfillsLegacyVectorDimensionFromTaskSnapshot(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{{
		Name: "content", Type: interfaces.DataType_Text,
		Features: []interfaces.PropertyFeature{{FeatureType: interfaces.PropertyFeatureType_Vector}},
	}}}
	task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{Features: map[string]interfaces.BuildTaskFieldIndexFeature{
		"content": {Vector: &interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 3}},
	}}}

	schema, err := buildLocalIndexSchema(task, resource)

	require.NoError(t, err)
	assert.Equal(t, float64(3), schema[0].Features[0].Config["dimension"])
	assert.Nil(t, resource.SchemaDefinition[0].Features[0].Config)
}

func TestBuildLocalIndexSchemaKeepsReferencingVectorFeatureConfigEmpty(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable,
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
					Config:      map[string]any{"dimension": 3},
				}},
			},
		},
	}
	task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{Features: map[string]interfaces.BuildTaskFieldIndexFeature{
		"embedding": {Vector: &interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 3}},
	}}}

	schema, err := buildLocalIndexSchema(task, resource)

	require.NoError(t, err)
	assert.Nil(t, schema[0].Features[0].Config)
	assert.Equal(t, 3, schema[1].Features[0].Config["dimension"])
}

func TestBuildLocalIndexSchemaRejectsReferencedVectorWithoutPersistedDimension(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable,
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
				}},
			},
		},
	}
	task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{Features: map[string]interfaces.BuildTaskFieldIndexFeature{
		"embedding": {Vector: &interfaces.SmallModel{ModelID: "embedding-1", EmbeddingDim: 3}},
	}}}

	_, err := buildLocalIndexSchema(task, resource)

	require.Error(t, err)
	assert.ErrorContains(t, err, `referenced vector field "embedding" must define its own positive integer dimension`)
}

func TestBuildLocalIndexSchemaExcludesBinaryAndOtherFields(t *testing.T) {
	resource := &interfaces.Resource{SchemaDefinition: []*interfaces.Property{
		{Name: "id", Type: interfaces.DataType_Integer},
		{Name: "attachment", Type: interfaces.DataType_Binary},
		{Name: "metadata", Type: interfaces.DataType_Other},
	}}

	schema, err := buildLocalIndexSchema(&interfaces.BuildTask{}, resource)

	require.NoError(t, err)
	require.Len(t, schema, 1)
	assert.Equal(t, "id", schema[0].Name)
	assert.Equal(t, []string{"id"}, buildIndexableFieldNames(resource.SchemaDefinition))
}

func TestBuildLocalIndexSchemaDisablesJSONOnCopy(t *testing.T) {
	t.Run("corrupt columns do not produce a local index schema", func(t *testing.T) {
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SourceMetadata: map[string]any{"columns": "invalid metadata"}, SchemaDefinition: []*interfaces.Property{{Name: "amount", Type: interfaces.DataType_Decimal, OriginalType: "decimal(12,2)"}}}
		schema, err := buildLocalIndexSchema(&interfaces.BuildTask{}, resource)
		require.Error(t, err)
		assert.Nil(t, schema)
		assert.Nil(t, resource.SchemaDefinition[0].Attributes)
	})
	t.Run("decimal uses authoritative source metadata on the copy", func(t *testing.T) {
		resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{{Name: "amount", OriginalName: "AMOUNT", OriginalType: "numeric", Type: interfaces.DataType_Decimal}}, SourceMetadata: map[string]any{"columns": []interfaces.TableColumnMeta{{Name: "AMOUNT", NumPrecision: 12, NumScale: 2}}}}
		schema, err := buildLocalIndexSchema(&interfaces.BuildTask{}, resource)
		require.NoError(t, err)
		assert.Equal(t, 12, schema[0].Attributes["precision"])
		assert.Equal(t, 2, schema[0].Attributes["scale"])
		assert.Nil(t, resource.SchemaDefinition[0].Attributes)
	})
	for _, attributes := range []map[string]any{nil, {"enabled": true, "source": "jsonb"}} {
		t.Run(fmt.Sprintf("source attributes %v", attributes), func(t *testing.T) {
			resource := &interfaces.Resource{Category: interfaces.ResourceCategoryTable, SchemaDefinition: []*interfaces.Property{
				{Name: "payload", Type: interfaces.DataType_Json, Attributes: attributes},
			}}
			schema, err := buildLocalIndexSchema(&interfaces.BuildTask{}, resource)
			require.NoError(t, err)
			require.Len(t, schema, 1)
			assert.Equal(t, false, schema[0].Attributes["enabled"])
			assert.Equal(t, attributes, resource.SchemaDefinition[0].Attributes)
			if attributes != nil {
				assert.Equal(t, "jsonb", schema[0].Attributes["source"])
			}
		})
	}
}

func TestBuildLocalIndexSchemaRetainsFeatureTypeValidationForExcludedFields(t *testing.T) {
	resource := &interfaces.Resource{
		Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
			{Name: "attachment", Type: interfaces.DataType_Binary, Features: []interfaces.PropertyFeature{
				{FeatureType: interfaces.PropertyFeatureType_Fulltext},
			}},
		},
	}

	_, err := buildLocalIndexSchema(&interfaces.BuildTask{}, resource)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `resource schema field "attachment" type "binary" does not support feature type "fulltext"`)
}

func TestCompleteFullBuildTask(t *testing.T) {
	t.Run("completes task and resource update atomically", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ts := vmock.NewMockBuildTaskService(ctrl)
		resource := workerTestResource()
		resource.LocalIndexName = "old-index"
		task := workerTestFullTask(t, resource)
		mark := `{"mode":"batch","cursor":[{"key":"id","value":10}]}`

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		oldDB := logics.DB
		logics.DB = db
		defer func() { logics.DB = oldDB }()

		mock.ExpectBegin()
		txMatcher := gomock.AssignableToTypeOf(&sql.Tx{})
		rs.EXPECT().InternalGetByID(gomock.Any(), txMatcher, "r1").Return(resource, nil)
		rs.EXPECT().InternalPublishLocalIndex(gomock.Any(), txMatcher, "r1", "new-index", mark, resource.UpdateTime).Return(true, nil)
		ts.EXPECT().InternalMarkCompleted(gomock.Any(), txMatcher, "t1").Return(true, nil)
		mock.ExpectCommit()
		ts.EXPECT().InternalNotifyFinished(gomock.Any(), "t1")

		err = (&batchBuildWorker{rs: rs, bts: ts}).completeFullBuildTask(context.Background(), resource, task, "new-index", mark)

		require.NoError(t, err)
		assert.Equal(t, interfaces.ResourceLocalIndexStatusAvailable, resource.LocalIndexStatus)
		assert.Equal(t, "new-index", resource.LocalIndexName)
		assert.Equal(t, mark, resource.SyncMark)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("finishes concurrent stop request", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ts := vmock.NewMockBuildTaskService(ctrl)
		resource := workerTestResource()
		resource.LocalIndexName = "old-index"
		task := workerTestFullTask(t, resource)
		mark := `{"mode":"batch","cursor":[]}`

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		oldDB := logics.DB
		logics.DB = db
		defer func() { logics.DB = oldDB }()

		mock.ExpectBegin()
		txMatcher := gomock.AssignableToTypeOf(&sql.Tx{})
		rs.EXPECT().InternalGetByID(gomock.Any(), txMatcher, "r1").Return(resource, nil)
		rs.EXPECT().InternalPublishLocalIndex(gomock.Any(), txMatcher, "r1", "new-index", mark, resource.UpdateTime).Return(true, nil)
		ts.EXPECT().InternalMarkCompleted(gomock.Any(), txMatcher, "t1").Return(false, nil)
		mock.ExpectRollback()
		ts.EXPECT().InternalMarkStopped(gomock.Any(), nil, "t1", nil).Return(true, nil)

		err = (&batchBuildWorker{rs: rs, bts: ts}).completeFullBuildTask(context.Background(), resource, task, "new-index", mark)

		require.NoError(t, err)
		assert.Equal(t, "old-index", resource.LocalIndexName)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("does not write stale resource snapshot when build completes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ts := vmock.NewMockBuildTaskService(ctrl)
		staleBuildResource := workerTestResource()
		staleBuildResource.Description = "old description"
		current := workerTestResource()
		current.Description = "new description"
		current.UpdateTime = 42
		task := workerTestFullTask(t, current)
		mark := `{"mode":"batch","cursor":[]}`

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		oldDB := logics.DB
		logics.DB = db
		defer func() { logics.DB = oldDB }()

		mock.ExpectBegin()
		txMatcher := gomock.AssignableToTypeOf(&sql.Tx{})
		rs.EXPECT().InternalGetByID(gomock.Any(), txMatcher, "r1").Return(current, nil)
		rs.EXPECT().InternalPublishLocalIndex(gomock.Any(), txMatcher, "r1", "new-index", mark, current.UpdateTime).Return(true, nil)
		ts.EXPECT().InternalMarkCompleted(gomock.Any(), txMatcher, "build-task-1").Return(true, nil)
		mock.ExpectCommit()
		ts.EXPECT().InternalNotifyFinished(gomock.Any(), "build-task-1")

		task.ID = "build-task-1"
		require.NoError(t, (&batchBuildWorker{rs: rs, bts: ts}).completeFullBuildTask(
			context.Background(), staleBuildResource, task, "new-index", mark))
		assert.Equal(t, "new-index", staleBuildResource.LocalIndexName)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("marks task failed when resource index config changed", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ts := vmock.NewMockBuildTaskService(ctrl)
		resource := workerTestResource()
		task := workerTestFullTask(t, resource)
		resource.IndexConfig.IncrementalFields = []string{"updated_at"}
		resource.SchemaDefinition = []*interfaces.Property{{Name: "updated_at", Type: interfaces.DataType_Timestamp}}

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		oldDB := logics.DB
		logics.DB = db
		defer func() { logics.DB = oldDB }()

		mock.ExpectBegin()
		txMatcher := gomock.AssignableToTypeOf(&sql.Tx{})
		rs.EXPECT().InternalGetByID(gomock.Any(), txMatcher, "r1").Return(resource, nil)
		ts.EXPECT().InternalMarkFailed(gomock.Any(), txMatcher, "t1", gomock.Any(), []string{interfaces.BuildTaskStatusRunning}).Return(true, nil)
		mock.ExpectCommit()
		ts.EXPECT().InternalNotifyFinished(gomock.Any(), "t1")

		err = (&batchBuildWorker{rs: rs, bts: ts}).completeFullBuildTask(
			context.Background(), resource, task, "new-index", `{"mode":"batch","cursor":[]}`)

		require.ErrorIs(t, err, errBuildTaskMarkedFailed)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rolls back if discovery changes the resource before publication", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		rs := vmock.NewMockResourceService(ctrl)
		ts := vmock.NewMockBuildTaskService(ctrl)
		resource := workerTestResource()
		resource.UpdateTime = 42
		resource.LocalIndexStatus = interfaces.ResourceLocalIndexStatusReadOnly
		resource.LocalIndexName = "old-index"
		task := workerTestFullTask(t, resource)
		mark := `{"mode":"batch","cursor":[]}`

		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		oldDB := logics.DB
		logics.DB = db
		t.Cleanup(func() {
			logics.DB = oldDB
			_ = db.Close()
		})
		mock.ExpectBegin()
		mock.ExpectRollback()
		txMatcher := gomock.AssignableToTypeOf(&sql.Tx{})
		gomock.InOrder(
			rs.EXPECT().InternalGetByID(gomock.Any(), txMatcher, resource.ID).Return(resource, nil),
			rs.EXPECT().InternalPublishLocalIndex(gomock.Any(), txMatcher, resource.ID,
				"new-index", mark, resource.UpdateTime).Return(false, nil),
		)

		err = (&batchBuildWorker{rs: rs, bts: ts}).completeFullBuildTask(t.Context(), resource, task, "new-index", mark)

		require.ErrorContains(t, err, "resource changed")
		assert.Equal(t, interfaces.ResourceLocalIndexStatusReadOnly, resource.LocalIndexStatus)
		assert.Equal(t, "old-index", resource.LocalIndexName)
		assert.Empty(t, resource.SyncMark)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func workerTestResource() *interfaces.Resource {
	return &interfaces.Resource{
		EntityMetadata: interfaces.EntityMetadata{ID: "r1"},
		Category:       interfaces.ResourceCategoryTable,
		IndexConfig: &interfaces.ResourceIndexConfig{
			PrimaryKeyFields:  []string{"id"},
			IncrementalFields: []string{"id"},
		},
		SchemaDefinition: []*interfaces.Property{
			{Name: "id", Type: interfaces.DataType_Integer},
		},
	}
}

func workerTestFullTask(t *testing.T, resource *interfaces.Resource) *interfaces.BuildTask {
	t.Helper()
	fields, err := resourcelogic.SnapshotBuildTaskIndexConfigFields(resource)
	require.NoError(t, err)
	return &interfaces.BuildTask{
		ID:          "t1",
		ResourceID:  resource.ID,
		Mode:        interfaces.BuildTaskModeBatch,
		ExecuteType: interfaces.BuildTaskExecuteTypeFull,
		IndexName:   buildIndexName(resource.ID, "t1"),
		IndexConfig: &interfaces.BuildTaskIndexConfig{
			IndexConfigContract: interfaces.IndexConfigContract{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"id"},
				Fields:            fields,
			},
		},
	}
}

// successfulIndexDocuments 为构建测试返回与请求逐条对应的成功响应。
func successfulIndexDocuments(_ context.Context, _ string, documents []interfaces.DocumentWrite) ([]interfaces.DocumentWriteResult, error) {
	results := make([]interfaces.DocumentWriteResult, len(documents))
	for i, document := range documents {
		results[i] = interfaces.DocumentWriteResult{ID: document.ID, Status: 201}
	}
	return results, nil
}

func TestIndexBuildDocuments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []interfaces.DocumentWriteResult
		err     error
		ok      bool
	}{
		{"success", []interfaces.DocumentWriteResult{{ID: "doc", Status: 201}}, nil, true},
		{"partial failure", []interfaces.DocumentWriteResult{{ID: "doc", Status: 429}}, nil, false},
		{"unknown outcome", []interfaces.DocumentWriteResult{{ID: "doc", Status: 503, ErrorCode: interfaces.DocumentOutcomeUnknown, Retryable: true}}, nil, false},
		{"missing result", nil, nil, false},
		{"mismatched ID", []interfaces.DocumentWriteResult{{ID: "other", Status: 201}}, nil, false},
		{"request error", nil, errors.New("index unavailable"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
			lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: "doc", Document: map[string]any{"content": "hello"}}}).Return(tc.results, tc.err)
			err := indexBuildDocuments(context.Background(), lim, "index", map[string]map[string]any{"doc": {"content": "hello"}})
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if tc.err != nil {
					assert.ErrorIs(t, err, tc.err)
				}
			}
		})
	}
}
