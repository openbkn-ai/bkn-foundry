// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	vmock "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/mock"
)

func TestStreamingBuildWorkerRun(t *testing.T) {
	t.Run("injects creator into downstream context", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bts := vmock.NewMockBuildTaskService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		lim := vmock.NewMockLocalIndexManager(ctrl)
		sh := &streamingBuildWorker{bts: bts, rs: rs, cs: cs, lim: lim}
		creator := interfaces.AccountInfo{ID: "u1", Type: "user"}

		task := &interfaces.BuildTask{
			ID: "t1", ResourceID: "r1", Status: interfaces.BuildTaskStatusPending, Creator: creator,
		}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1"}, nil)

		var gotAccount interfaces.AccountInfo
		var hasAccount bool
		cs.EXPECT().InternalGetByID(gomock.Any(), "c1", true).DoAndReturn(
			func(ctx context.Context, id string, withSensitiveFields bool) (*interfaces.Catalog, error) {
				gotAccount, hasAccount = workerAccountFromCtx(ctx)
				return nil, errors.New("forbidden")
			})

		err := sh.Run(context.Background(), task)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "get catalog failed")
		require.True(t, hasAccount)
		assert.Equal(t, creator, gotAccount)
	})

	t.Run("cancels task when resource was deleted", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bts := vmock.NewMockBuildTaskService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		worker := &streamingBuildWorker{bts: bts, rs: rs}

		task := &interfaces.BuildTask{
			ID: "t1", ResourceID: "r1", Status: interfaces.BuildTaskStatusPending,
		}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(nil, nil)
		bts.EXPECT().InternalMarkCancelled(gomock.Any(), nil, "t1", "resource deleted").Return(true, nil)

		require.NoError(t, worker.Run(context.Background(), task))
	})

	t.Run("missing table metadata fails before index or Kafka creation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bts := vmock.NewMockBuildTaskService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		cf := vmock.NewMockConnectorFactory(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(connector, nil)
		connector.EXPECT().DecodeTableMeta(gomock.Any()).Return(nil, errors.New("incomplete table metadata"))
		worker := &streamingBuildWorker{cf: cf, bts: bts, rs: rs, cs: cs, lim: vmock.NewMockLocalIndexManager(ctrl)}
		task := &interfaces.BuildTask{ID: "t1", ResourceID: "r1", Status: interfaces.BuildTaskStatusPending}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1", Category: interfaces.ResourceCategoryTable, SourceIdentifier: "`app`.`orders`"}, nil)
		cs.EXPECT().InternalGetByID(gomock.Any(), "c1", true).Return(&interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}, Enabled: true, ConnectorType: "mysql", ConnectorCfg: interfaces.ConnectorConfig{"databases": []string{"app"}}}, nil)
		bts.EXPECT().InternalMarkFailed(gomock.Any(), nil, "t1", "incomplete table metadata", nil).Return(true, nil)
		require.NoError(t, worker.Run(context.Background(), task))
	})

	t.Run("marks task failed for invalid streaming connector configuration", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		bts := vmock.NewMockBuildTaskService(ctrl)
		rs := vmock.NewMockResourceService(ctrl)
		cs := vmock.NewMockCatalogService(ctrl)
		sh := &streamingBuildWorker{bts: bts, rs: rs, cs: cs}

		task := &interfaces.BuildTask{
			ID: "t1", ResourceID: "r1", Status: interfaces.BuildTaskStatusPending,
		}
		rs.EXPECT().InternalGetByID(gomock.Any(), nil, "r1").Return(&interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, CatalogID: "c1"}, nil)
		cs.EXPECT().InternalGetByID(gomock.Any(), "c1", true).Return(&interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: "c1"},
			Enabled:        true,
			ConnectorType:  "postgresql",
			ConnectorCfg:   interfaces.ConnectorConfig{},
		}, nil)
		bts.EXPECT().InternalMarkFailed(gomock.Any(), nil, "t1", "PostgreSQL streaming build requires connector_config.database", nil).
			Return(true, nil)

		require.NoError(t, sh.Run(context.Background(), task))
	})
}

func TestStreamingDatabase(t *testing.T) {
	t.Run("returns PostgreSQL connection database", func(t *testing.T) {
		database, err := streamingDatabase(&interfaces.Catalog{
			ConnectorType: "postgresql",
			ConnectorCfg:  interfaces.ConnectorConfig{"database": "app"},
		})

		require.NoError(t, err)
		assert.Equal(t, "app", database)
	})

	t.Run("rejects PostgreSQL without connection database", func(t *testing.T) {
		_, err := streamingDatabase(&interfaces.Catalog{
			ConnectorType: "postgresql",
			ConnectorCfg:  interfaces.ConnectorConfig{},
		})

		require.ErrorContains(t, err, "connector_config.database")
	})

	t.Run("returns MySQL database include list from databases", func(t *testing.T) {
		database, err := streamingDatabase(&interfaces.Catalog{
			ConnectorType: "mysql",
			ConnectorCfg:  interfaces.ConnectorConfig{"databases": []any{"app", "analytics"}},
		})

		require.NoError(t, err)
		assert.Equal(t, "app,analytics", database)
	})

	t.Run("rejects MySQL instance-level catalog", func(t *testing.T) {
		_, err := streamingDatabase(&interfaces.Catalog{
			ConnectorType: "mysql",
			ConnectorCfg:  interfaces.ConnectorConfig{"databases": []any{}},
		})

		require.ErrorContains(t, err, "non-empty connector_config.databases")
	})
}

func TestGetKafkaKeyValuesUsesConfiguredDocumentIDFields(t *testing.T) {
	values, err := getKafkaKeyValues([]string{"id", "payload"}, map[string]any{
		"id":      1,
		"payload": map[string]any{"region": "cn"},
	}, []*interfaces.Property{{Name: "id", OriginalName: "id"}, {Name: "payload", OriginalName: "payload"}}, nil)

	require.NoError(t, err)
	assert.Equal(t, []interfaces.KeyValue{
		{Key: "id", Value: 1},
		{Key: "payload", Value: map[string]any{"region": "cn"}},
	}, values)
}

func TestProjectStreamingFieldsExcludesUnsupportedFields(t *testing.T) {
	document := projectStreamingFields(
		map[string]any{
			"id":         2,
			"title":      "created",
			"attachment": []byte("blob"),
			"metadata":   []string{"a", "b"},
		},
		buildIndexableSchema([]*interfaces.Property{
			{Name: "id", OriginalName: "id", Type: interfaces.DataType_Integer},
			{Name: "title", OriginalName: "title", Type: interfaces.DataType_String},
			{Name: "attachment", OriginalName: "attachment", Type: interfaces.DataType_Binary},
			{Name: "metadata", OriginalName: "metadata", Type: interfaces.DataType_Other},
		}),
	)

	assert.Equal(t, map[string]any{"id": 2, "title": "created"}, document)
}

func TestHandleCreateOperationExcludesUnsupportedFields(t *testing.T) {
	ctrl := gomock.NewController(t)
	lim := vmock.NewMockLocalIndexManager(ctrl)
	worker := &streamingBuildWorker{lim: lim}
	buildTask := &interfaces.BuildTask{
		IndexConfig: &interfaces.BuildTaskIndexConfig{
			IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"id"}},
		},
	}
	docID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 2}})
	require.NoError(t, err)
	lim.EXPECT().IndexDocuments(gomock.Any(), "index-1", []interfaces.DocumentWrite{{ID: docID, Document: map[string]any{"id": 2, "title": "created"}}}).DoAndReturn(successfulIndexDocuments)

	require.NoError(t, worker.handleCreateOperation(
		context.Background(),
		map[string]any{"id": 2},
		map[string]any{"id": 2, "title": "created", "attachment": []byte("blob"), "metadata": []string{"a", "b"}},
		"index-1",
		buildTask,
		&embeddingPipeline{},
		[]*interfaces.Property{{Name: "id", OriginalName: "id"}, {Name: "title", OriginalName: "title"}},
		nil))
}

func TestStreamingBuildUsesSourceColumnsForRenamedProperties(t *testing.T) {
	for _, documentKey := range []string{"id", "order_id"} {
		t.Run(documentKey, func(t *testing.T) {
			lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
			worker := &streamingBuildWorker{lim: lim}
			task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{
				IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{documentKey}},
			}}
			schema := []*interfaces.Property{
				{Name: documentKey, OriginalName: "id", Type: interfaces.DataType_Integer},
				{Name: "order_time", OriginalName: "source_time", Type: interfaces.DataType_Time},
				{Name: "order_label", OriginalName: "source_label", Type: interfaces.DataType_String},
				{Name: "order_payload", OriginalName: "source_payload", Type: interfaces.DataType_Json},
			}
			var eventSchema map[string]any
			require.NoError(t, jsoncodec.Unmarshal([]byte(`{"fields":[{"field":"after","fields":[
				{"field":"source_time","name":"io.debezium.time.MicroTime"},
				{"field":"order_time","name":"io.debezium.time.NanoTime"}
			]}]}`), &eventSchema))
			docID, err := generateDocumentID([]interfaces.KeyValue{{Key: documentKey, Value: 2}})
			require.NoError(t, err)
			lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: docID, Document: map[string]any{
				documentKey: 2, "order_time": "12:00:00.123456", "order_label": "first",
				"order_payload": map[string]any{"enabled": true},
			}}}).DoAndReturn(successfulIndexDocuments)
			after := map[string]any{"id": 2, "source_time": json.Number("43200123456"), "source_label": "first", "source_payload": `{"enabled":true}`}
			require.NoError(t, worker.handleCreateOperation(t.Context(), map[string]any{"id": 2}, after,
				"index", task, &embeddingPipeline{}, schema, eventSchema))
			assert.Equal(t, json.Number("43200123456"), after["source_time"])

			updatedID, err := generateDocumentID([]interfaces.KeyValue{{Key: documentKey, Value: 3}})
			require.NoError(t, err)
			gomock.InOrder(
				lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: updatedID, Document: map[string]any{
					documentKey: 3, "order_time": "12:00:00.123456", "order_label": "updated",
				}}}).DoAndReturn(successfulIndexDocuments),
				lim.EXPECT().DeleteDocument(gomock.Any(), "index", docID).Return(nil),
				lim.EXPECT().DeleteDocument(gomock.Any(), "index", updatedID).Return(nil),
			)
			updated := map[string]any{"id": 3, "source_time": json.Number("43200123456"), "source_label": "updated"}
			require.NoError(t, worker.handleUpdateOperation(t.Context(), map[string]any{"id": 2}, updated,
				"index", task, &embeddingPipeline{}, schema, eventSchema))
			require.NoError(t, worker.handleDeleteOperation(t.Context(), map[string]any{"id": 3}, "index", task, schema, eventSchema))
		})
	}
}

func TestStreamingBuildWritesDateKeysAsBatchDocumentIDs(t *testing.T) {
	lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
	worker := &streamingBuildWorker{lim: lim}
	task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{
		IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"trade_day"}},
	}}
	schema := []*interfaces.Property{
		{Name: "trade_day", OriginalName: "day", Type: interfaces.DataType_Date},
		{Name: "close", OriginalName: "close", Type: interfaces.DataType_String},
	}
	var eventSchema map[string]any
	require.NoError(t, jsoncodec.Unmarshal([]byte(`{"fields":[{"field":"after","fields":[
		{"field":"day","name":"io.debezium.time.Date"}
	]}]}`), &eventSchema))
	// 19723 and 19724 are Debezium epoch days for 2024-01-01 and 2024-01-02.
	firstID, err := generateDocumentID([]interfaces.KeyValue{{Key: "trade_day", Value: "2024-01-01"}})
	require.NoError(t, err)
	secondID, err := generateDocumentID([]interfaces.KeyValue{{Key: "trade_day", Value: "2024-01-02"}})
	require.NoError(t, err)
	gomock.InOrder(
		lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: firstID, Document: map[string]any{
			"trade_day": "2024-01-01", "close": "10.5",
		}}}).DoAndReturn(successfulIndexDocuments),
		lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: secondID, Document: map[string]any{
			"trade_day": "2024-01-02", "close": "11",
		}}}).DoAndReturn(successfulIndexDocuments),
		lim.EXPECT().DeleteDocument(gomock.Any(), "index", firstID).Return(nil),
		lim.EXPECT().DeleteDocument(gomock.Any(), "index", secondID).Return(nil),
	)

	require.NoError(t, worker.handleCreateOperation(t.Context(), map[string]any{"day": json.Number("19723")},
		map[string]any{"day": json.Number("19723"), "close": "10.5"}, "index", task, &embeddingPipeline{}, schema, eventSchema))
	require.NoError(t, worker.handleUpdateOperation(t.Context(), map[string]any{"day": json.Number("19723")},
		map[string]any{"day": json.Number("19724"), "close": "11"}, "index", task, &embeddingPipeline{}, schema, eventSchema))
	require.NoError(t, worker.handleDeleteOperation(t.Context(), map[string]any{"day": json.Number("19724")}, "index", task, schema, eventSchema))
}

func TestHandleUpdateOperationWritesReplacementBeforeDeletingOldDocument(t *testing.T) {
	ctrl := gomock.NewController(t)
	lim := vmock.NewMockLocalIndexManager(ctrl)
	worker := &streamingBuildWorker{lim: lim}
	buildTask := &interfaces.BuildTask{
		IndexConfig: &interfaces.BuildTaskIndexConfig{
			IndexConfigContract: interfaces.IndexConfigContract{
				PrimaryKeyFields:  []string{"id"},
				IncrementalFields: []string{"id"},
			},
		},
	}
	oldID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 1}})
	require.NoError(t, err)
	newID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 2}})
	require.NoError(t, err)

	gomock.InOrder(
		lim.EXPECT().IndexDocuments(gomock.Any(), "index-1", []interfaces.DocumentWrite{{ID: newID, Document: map[string]any{"id": 2, "title": "updated"}}}).Return([]interfaces.DocumentWriteResult{{ID: newID, Status: 201}}, nil),
		lim.EXPECT().DeleteDocument(gomock.Any(), "index-1", oldID).Return(nil),
	)

	require.NoError(t, worker.handleUpdateOperation(
		context.Background(),
		map[string]any{"id": 1},
		map[string]any{"id": 2, "title": "updated"},
		"index-1",
		buildTask,
		&embeddingPipeline{},
		[]*interfaces.Property{{Name: "id", OriginalName: "id"}, {Name: "title", OriginalName: "title"}},
		nil))
}

func TestHandleUpdateOperationExcludesUnsupportedFields(t *testing.T) {
	ctrl := gomock.NewController(t)
	lim := vmock.NewMockLocalIndexManager(ctrl)
	worker := &streamingBuildWorker{lim: lim}
	buildTask := &interfaces.BuildTask{
		IndexConfig: &interfaces.BuildTaskIndexConfig{
			IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"id"}},
		},
	}
	newID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 2}})
	require.NoError(t, err)
	oldID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 1}})
	require.NoError(t, err)

	gomock.InOrder(
		lim.EXPECT().IndexDocuments(gomock.Any(), "index-1", []interfaces.DocumentWrite{{ID: newID, Document: map[string]any{"id": 2}}}).DoAndReturn(successfulIndexDocuments),
		lim.EXPECT().DeleteDocument(gomock.Any(), "index-1", oldID).Return(nil),
	)

	require.NoError(t, worker.handleUpdateOperation(
		context.Background(),
		map[string]any{"id": 1},
		map[string]any{"id": 2, "attachment": []byte("blob"), "metadata": []string{"a", "b"}},
		"index-1",
		buildTask,
		&embeddingPipeline{},
		[]*interfaces.Property{{Name: "id", OriginalName: "id"}},
		nil))
}

func TestHandleUpdateOperationKeepsOldDocumentWhenReplacementWriteFails(t *testing.T) {
	for _, requestFailure := range []bool{true, false} {
		t.Run(fmt.Sprint(requestFailure), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			lim := vmock.NewMockLocalIndexManager(ctrl)
			worker := &streamingBuildWorker{lim: lim}
			buildTask := &interfaces.BuildTask{
				IndexConfig: &interfaces.BuildTaskIndexConfig{
					IndexConfigContract: interfaces.IndexConfigContract{
						PrimaryKeyFields:  []string{"id"},
						IncrementalFields: []string{"id"},
					},
				},
			}
			newID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 2}})
			require.NoError(t, err)

			if requestFailure {
				lim.EXPECT().IndexDocuments(gomock.Any(), "index-1", []interfaces.DocumentWrite{{ID: newID, Document: map[string]any{"id": 2}}}).Return(nil, errors.New("write failed"))
			} else {
				lim.EXPECT().IndexDocuments(gomock.Any(), "index-1", []interfaces.DocumentWrite{{ID: newID, Document: map[string]any{"id": 2}}}).Return([]interfaces.DocumentWriteResult{{ID: newID, Status: 503}}, nil)
			}

			err = worker.handleUpdateOperation(
				context.Background(),
				map[string]any{"id": 1},
				map[string]any{"id": 2},
				"index-1",
				buildTask,
				&embeddingPipeline{},
				[]*interfaces.Property{{Name: "id", OriginalName: "id"}},
				nil)
			if requestFailure {
				require.ErrorContains(t, err, "write failed")
			} else {
				require.ErrorContains(t, err, "failed with status 503")
			}
		})
	}
}

func TestBuildConnectorConfigUsesCaptureDatabase(t *testing.T) {
	worker := &streamingBuildWorker{appSetting: &common.AppSetting{}}

	t.Run("uses database include list for MySQL", func(t *testing.T) {
		config := worker.buildConnectorConfig("build-c1", &interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: "c1"},
			ConnectorType:  "mysql",
			ConnectorCfg:   interfaces.ConnectorConfig{},
		}, "app,analytics", "")

		assert.Equal(t, "app,analytics", config["config"].(map[string]any)["database.include.list"])
	})

	t.Run("uses connection database for PostgreSQL", func(t *testing.T) {
		config := worker.buildConnectorConfig("build-c1", &interfaces.Catalog{
			EntityMetadata: interfaces.EntityMetadata{ID: "c1"},
			ConnectorType:  "postgresql",
			ConnectorCfg:   interfaces.ConnectorConfig{},
		}, "app", "")

		assert.Equal(t, "app", config["config"].(map[string]any)["database.dbname"])
	})
}

func TestStreamingHandlersNormalizeDocuments(t *testing.T) {
	t.Run("CDC schema decodes calendar days and clock units on create and update", func(t *testing.T) {
		for _, operation := range []string{"create", "update"} {
			for _, tc := range []struct{ logicalType, raw, want string }{
				{"io.debezium.time.MicroTime", "43200123456", "12:00:00.123456"},
				{"io.debezium.time.Time", "43200123", "12:00:00.123"},
				{"io.debezium.time.NanoTime", "43200123456789", "12:00:00.123456789"},
			} {
				t.Run(operation+"/"+tc.logicalType, func(t *testing.T) {
					var event map[string]any
					require.NoError(t, jsoncodec.Unmarshal([]byte(`{"schema":{"fields":[{"field":"before","fields":[{"field":"clock","name":"unknown"}]},{"field":"after","fields":[{"field":"clock","name":"`+tc.logicalType+`"},{"field":"day","name":"io.debezium.time.Date"}]}]},"payload":{"after":{"id":2,"clock":`+tc.raw+`,"day":20745}}}`), &event))
					after := event["payload"].(map[string]any)["after"].(map[string]any)
					lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
					worker := &streamingBuildWorker{lim: lim}
					task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"id"}}}}
					id, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: json.Number("2")}})
					require.NoError(t, err)
					lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: id, Document: map[string]any{"id": json.Number("2"), "clock": tc.want, "day": "2026-10-19"}}}).DoAndReturn(successfulIndexDocuments)
					fields := []*interfaces.Property{
						{Name: "id", OriginalName: "id"},
						{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time},
						{Name: "day", OriginalName: "day", Type: interfaces.DataType_Date},
					}
					if operation == "create" {
						err = worker.handleCreateOperation(context.Background(), map[string]any{"id": json.Number("2")}, after, "index", task, &embeddingPipeline{}, fields, event["schema"])
					} else {
						err = worker.handleUpdateOperation(context.Background(), map[string]any{"id": json.Number("2")}, after, "index", task, &embeddingPipeline{}, fields, event["schema"])
					}
					require.NoError(t, err)
					assert.Equal(t, json.Number(tc.raw), after["clock"])
					assert.Equal(t, json.Number("20745"), after["day"])
				})
			}
		}
	})
	for _, operation := range []string{"create", "update"} {
		for _, tc := range []struct {
			name      string
			value     any
			want      any
			invalid   bool
			fieldType string
		}{
			{"object array", `{"items":[{"id":9007199254740993}]}`, map[string]any{"items": []any{map[string]any{"id": json.Number("9007199254740993")}}}, false, interfaces.DataType_Json},
			{"scalar array", []byte(`{"items":["a","b"]}`), map[string]any{"items": []any{"a", "b"}}, false, interfaces.DataType_Json},
			{"scalar root", `"value"`, "value", false, interfaces.DataType_Json},
			{"JSON null", `null`, nil, false, interfaces.DataType_Json},
			{"SQL NULL", nil, nil, false, interfaces.DataType_Json},
			{"string null", `"null"`, "null", false, interfaces.DataType_Json},
			{"empty JSON string", `""`, "", false, interfaces.DataType_Json},
			{"empty source text", "", "", false, interfaces.DataType_Json},
			{"invalid", `{`, nil, true, interfaces.DataType_Json},
			{"time string", "12:00:00.100000", "12:00:00.1", false, interfaces.DataType_Time},
			{"time bytes", []byte("12:00:00.100000"), "12:00:00.1", false, interfaces.DataType_Time},
			{"time duration", "24:00:00", "24:00:00", false, interfaces.DataType_Time},
			{"time negative duration", "-01:00:00", "-01:00:00", false, interfaces.DataType_Time},
			{"time numeric without schema", json.Number("43200123456"), json.Number("43200123456"), false, interfaces.DataType_Time},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
				worker := &streamingBuildWorker{lim: lim}
				task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"id"}}}}
				schema := []*interfaces.Property{{Name: "id", OriginalName: "id"}, {Name: "payload", OriginalName: "payload", Type: tc.fieldType}}
				after := map[string]any{"id": 2, "payload": tc.value}
				if !tc.invalid {
					docID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 2}})
					require.NoError(t, err)
					lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: docID, Document: map[string]any{"id": 2, "payload": tc.want}}}).DoAndReturn(successfulIndexDocuments)
					if operation == "update" {
						oldID, err := generateDocumentID([]interfaces.KeyValue{{Key: "id", Value: 1}})
						require.NoError(t, err)
						lim.EXPECT().DeleteDocument(gomock.Any(), "index", oldID).Return(nil)
					}
				}
				var err error
				if operation == "create" {
					err = worker.handleCreateOperation(context.Background(), map[string]any{"id": 2}, after, "index", task, &embeddingPipeline{}, schema, nil)
				} else {
					err = worker.handleUpdateOperation(context.Background(), map[string]any{"id": 1}, after, "index", task, &embeddingPipeline{}, schema, nil)
				}
				if tc.invalid {
					require.ErrorContains(t, err, `field "payload"`)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.value, after["payload"])
			})
		}
	}
	t.Run("time primary key keeps its source document identity", func(t *testing.T) {
		lim := vmock.NewMockLocalIndexManager(gomock.NewController(t))
		worker := &streamingBuildWorker{lim: lim}
		task := &interfaces.BuildTask{IndexConfig: &interfaces.BuildTaskIndexConfig{IndexConfigContract: interfaces.IndexConfigContract{PrimaryKeyFields: []string{"clock"}}}}
		id, err := generateDocumentID([]interfaces.KeyValue{{Key: "clock", Value: "12:00:00.100"}})
		require.NoError(t, err)
		lim.EXPECT().IndexDocuments(gomock.Any(), "index", []interfaces.DocumentWrite{{ID: id, Document: map[string]any{"clock": "12:00:00.1"}}}).DoAndReturn(successfulIndexDocuments)
		after := map[string]any{"clock": "12:00:00.100"}
		schema := []*interfaces.Property{{Name: "clock", OriginalName: "clock", Type: interfaces.DataType_Time}}
		require.NoError(t, worker.handleUpdateOperation(context.Background(), map[string]any{"clock": "12:00:00.100"}, after, "index", task, &embeddingPipeline{}, schema, nil))
		assert.Equal(t, "12:00:00.100", after["clock"])
	})
}

func TestStreamingBuildWorkerExecuteBuild(t *testing.T) {

	t.Run("uses connector original name for Kafka topic", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		ka := vmock.NewMockKafkaAccess(ctrl)
		worker := &streamingBuildWorker{kafkaAccess: ka}
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{ID: "r1"}, SourceIdentifier: "`app`.`orders`"}
		ka.EXPECT().CreateTopic(gomock.Any(), interfaces.BuildTopicPrefix+"-c1.app.orders").Return(errors.New("topic creation failed"))
		err := worker.executeBuild(context.Background(), &interfaces.Catalog{EntityMetadata: interfaces.EntityMetadata{ID: "c1"}}, resource, &interfaces.BuildTask{ID: "t1"}, "index", "app", "app.orders")
		require.ErrorContains(t, err, "topic creation failed")
	})
}

func TestStreamingBuildWorkerBuildTableName(t *testing.T) {
	t.Run("legacy metadata builds CDC name without writing back", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cf := vmock.NewMockConnectorFactory(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(connector, nil)
		resource := &interfaces.Resource{EntityMetadata: interfaces.EntityMetadata{Name: "business name"}, Schema: "app", SourceIdentifier: "`app`.`orders`", SourceMetadata: map[string]any{"schema": "app", "original_name": "app.orders", "original_description": "comment"}}
		connector.EXPECT().DecodeTableMeta(resource.SourceMetadata).Return(&interfaces.TableMeta{Name: "orders", Schema: "app", Database: "app", Description: "comment"}, nil)
		connector.EXPECT().BuildOriginalName(&interfaces.TableMeta{Name: "orders", Schema: "app", Database: "app", Description: "comment"}).Return("app.orders")
		got, err := (&streamingBuildWorker{cf: cf}).buildTableName(context.Background(), &interfaces.Catalog{ConnectorType: "mysql"}, resource)
		require.NoError(t, err)
		assert.Equal(t, "app.orders", got)
		assert.Equal(t, map[string]any{"schema": "app", "original_name": "app.orders", "original_description": "comment"}, resource.SourceMetadata)
	})

	for _, tc := range []struct {
		name, connectorType, database, schema, want string
	}{
		{"MySQL", "mysql", "app", "app", "app.orders"},
		{"PostgreSQL", "postgresql", "app", "sales", "sales.orders"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			cf := vmock.NewMockConnectorFactory(ctrl)
			connector := vmock.NewMockTableConnector(ctrl)
			catalog := &interfaces.Catalog{ConnectorType: tc.connectorType}
			resource := &interfaces.Resource{SourceIdentifier: "quoted SQL reference", SourceMetadata: map[string]any{"name": "orders", "database": tc.database, "schema": tc.schema}}
			cf.EXPECT().CreateConnectorInstance(gomock.Any(), tc.connectorType, catalog.ConnectorCfg).Return(connector, nil)
			connector.EXPECT().DecodeTableMeta(resource.SourceMetadata).Return(&interfaces.TableMeta{Name: "orders", Database: tc.database, Schema: tc.schema}, nil)
			connector.EXPECT().BuildOriginalName(&interfaces.TableMeta{Name: "orders", Database: tc.database, Schema: tc.schema}).Return(tc.want)
			got, err := (&streamingBuildWorker{cf: cf}).buildTableName(context.Background(), catalog, resource)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, resource.SourceMetadata, "original_name")
		})
	}
	t.Run("connector creation failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cf := vmock.NewMockConnectorFactory(ctrl)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), "mysql", gomock.Any()).Return(nil, errors.New("connector unavailable"))
		got, err := (&streamingBuildWorker{cf: cf}).buildTableName(context.Background(), &interfaces.Catalog{ConnectorType: "mysql"},
			&interfaces.Resource{SourceMetadata: map[string]any{"database": "app", "name": "orders"}})
		require.ErrorContains(t, err, "connector unavailable")
		assert.Empty(t, got)
	})
	t.Run("invalid metadata rejects SQL identifier fallback", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cf := vmock.NewMockConnectorFactory(ctrl)
		connector := vmock.NewMockTableConnector(ctrl)
		cf.EXPECT().CreateConnectorInstance(gomock.Any(), gomock.Any(), gomock.Any()).Return(connector, nil)
		connector.EXPECT().DecodeTableMeta(map[string]any{"name": 7, "schema": "app"}).Return(nil, errors.New("decode table metadata"))
		got, err := (&streamingBuildWorker{cf: cf}).buildTableName(context.Background(), &interfaces.Catalog{},
			&interfaces.Resource{SourceIdentifier: "app.orders", SourceMetadata: map[string]any{"name": 7, "schema": "app"}})
		require.ErrorContains(t, err, "decode table metadata")
		assert.Empty(t, got)
	})
}

func TestDebeziumAfterLogicalTypes(t *testing.T) {
	for _, schema := range []any{nil, "unknown", map[string]any{}, map[string]any{"fields": []any{nil, "unknown", map[string]any{"field": "before", "fields": []any{map[string]any{"field": "clock", "name": "io.debezium.time.MicroTime"}}}}}} {
		assert.Empty(t, debeziumAfterLogicalTypes(schema))
	}
	schema := map[string]any{"fields": []any{map[string]any{"field": "after", "fields": []any{nil, map[string]any{"field": "clock", "name": "io.debezium.time.MicroTime"}, map[string]any{"field": "untyped"}, map[string]any{"name": "io.debezium.time.Date"}}}}}
	assert.Equal(t, map[string]string{"clock": "io.debezium.time.MicroTime"}, debeziumAfterLogicalTypes(schema))
}
