// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package worker provides background workers for VEGA Manager.
package worker

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/build_task"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/catalog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/dataset"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	model_factory "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

// getServerID generates a unique server ID based on the connector name
func getServerID(connectorName string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(connectorName))
	return h.Sum32()
}

// getServerName generates a server name based on the hostname hash
func getServerName(hostname string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(hostname))
	return fmt.Sprintf("vega-%d", h.Sum32())
}

// streamingBuildWorker handles build tasks.
type streamingBuildWorker struct {
	appSetting  *common.AppSetting
	bts         interfaces.BuildTaskService
	cs          interfaces.CatalogService
	cf          interfaces.ConnectorFactory
	httpClient  rest.HTTPClient
	kafkaAccess interfaces.KafkaAccess
	lim         interfaces.LocalIndexManager
	mfs         interfaces.ModelFactoryService
	rs          interfaces.ResourceService
	stopped     *atomic.Bool
}

var errStreamingDocumentWrite = errors.New("write streaming document")

func (sbw *streamingBuildWorker) isStopping() bool {
	return sbw.stopped != nil && sbw.stopped.Load()
}

// NewStreamingBuildWorker creates a new build worker.
func NewStreamingBuildWorker(appSetting *common.AppSetting) *streamingBuildWorker {
	lim := local_index.NewLocalIndexManager(appSetting)
	rs := resource.NewResourceService(appSetting, dataset.NewDatasetService(appSetting))
	return &streamingBuildWorker{
		appSetting:  appSetting,
		bts:         build_task.NewBuildTaskService(appSetting, rs),
		cs:          catalog.NewCatalogService(appSetting),
		cf:          factory.NewConnectorFactory(appSetting),
		httpClient:  common.NewHTTPClient(),
		kafkaAccess: logics.KA,
		lim:         lim,
		mfs:         model_factory.NewModelFactoryService(appSetting),
		rs:          rs,
	}
}

// Run executes one persisted streaming build task already claimed by the database producer.
func (sbw *streamingBuildWorker) Run(ctx context.Context, buildTaskInfo *interfaces.BuildTask) error {
	if buildTaskInfo == nil {
		return nil
	}
	taskID := buildTaskInfo.ID
	logger.Infof("Starting streaming build task: %s", taskID)
	// Asynchronous tasks have no original request context and perform downstream permission checks as the task creator
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, buildTaskInfo.Creator)

	resourceID := buildTaskInfo.ResourceID
	logger.Infof("Starting build for task: %s, resource: %s", taskID, resourceID)

	// Get resource info
	resource, err := sbw.rs.InternalGetByID(ctx, nil, resourceID)
	if err != nil {
		logger.Errorf("Failed to get resource for task %s: %v", taskID, err)
		return err
	}
	if resource == nil {
		logger.Errorf("Resource not found for task %s, resourceID: %s", taskID, resourceID)
		if err := cancelBuildTaskForDeletedParent(ctx, sbw.bts, taskID, "resource deleted"); err != nil {
			return fmt.Errorf("update build task status failed: %w", err)
		}
		// Resource not found, return nil to  stop the task
		return nil
	}

	// Get catalog for MySQL connection
	catalog, err := sbw.cs.InternalGetByID(ctx, resource.CatalogID, true)
	if err != nil {
		if isNotFoundError(err) {
			if updateErr := cancelBuildTaskForDeletedParent(ctx, sbw.bts, buildTaskInfo.ID, "catalog deleted"); updateErr != nil {
				return fmt.Errorf("update build task status failed: %w", updateErr)
			}
			return nil
		}
		return fmt.Errorf("get catalog failed: %w", err)
	}
	if !catalog.Enabled {
		logger.Errorf("Catalog is disabled for task %s, catalogID: %s", buildTaskInfo.ID, resource.CatalogID)
		_, err = sbw.bts.InternalMarkFailed(ctx, nil, buildTaskInfo.ID, "catalog is disabled", nil)
		if err != nil {
			return fmt.Errorf("update build task status failed: %w", err)
		}
		return nil
	}
	if catalog.ConnectorType != "mysql" && catalog.ConnectorType != "postgresql" {
		logger.Errorf("Streaming build only supports MySQL and PostgreSQL connectors. Unsupported connector type: %s", catalog.ConnectorType)
		_, err = sbw.bts.InternalMarkFailed(ctx, nil, buildTaskInfo.ID, "unsupported connector type", nil)
		if err != nil {
			return fmt.Errorf("update build task status failed: %w", err)
		}
		// Catalog not found, return nil to stop the task
		return nil
	}

	database, err := streamingDatabase(catalog)
	if err != nil {
		logger.Errorf("Invalid streaming connector configuration for task %s: %v", taskID, err)
		if _, updateErr := sbw.bts.InternalMarkFailed(ctx, nil, taskID, err.Error(), nil); updateErr != nil {
			return fmt.Errorf("update build task status failed: %w", updateErr)
		}
		return nil
	}

	tableName, err := sbw.buildTableName(ctx, catalog, resource)
	if err != nil {
		if _, updateErr := sbw.bts.InternalMarkFailed(ctx, nil, taskID, err.Error(), nil); updateErr != nil {
			return fmt.Errorf("update build task status failed: %w", updateErr)
		}
		return nil
	}

	indexName := buildIndexName(resource.ID, buildTaskInfo.ID)
	targetSchema, err := createManagedLocalIndex(ctx, sbw.lim, indexName, buildTaskInfo, resource)
	if err != nil {
		return fmt.Errorf("create local index failed: %w", err)
	}
	// Execute build
	err = sbw.executeBuild(ctx, catalog, resource, buildTaskInfo, indexName, database, tableName, buildTemporalFields(targetSchema))
	if err != nil {
		_, _ = sbw.bts.InternalMarkFailed(ctx, nil, taskID, err.Error(), nil)
		return err
	}

	logger.Infof("Build stopped for task: %s, resource: %s", taskID, resourceID)
	return nil
}

// executeBuild executes the build logic
func (sbw *streamingBuildWorker) executeBuild(ctx context.Context, catalog *interfaces.Catalog, resource *interfaces.Resource,
	buildTaskInfo *interfaces.BuildTask, indexName string, database string, tableName string, temporalFields []*interfaces.Property) error {
	// Use the connector name as the Kafka topic prefix
	topic := fmt.Sprintf("%s-%s.%s", interfaces.BuildTopicPrefix, catalog.ID, tableName)
	groupID := fmt.Sprintf("%s-%s", interfaces.BuildTopicPrefix, resource.ID)

	// Create Kafka topic if it doesn't exist
	if err := sbw.kafkaAccess.CreateTopic(ctx, topic); err != nil {
		return fmt.Errorf("failed to create Kafka topic %s: %w", topic, err)
	}

	// Create Kafka reader
	reader, err := sbw.kafkaAccess.NewReader(ctx, topic, groupID)
	if err != nil {
		return fmt.Errorf("failed to create Kafka reader for topic %s: %w", topic, err)
	}
	defer sbw.kafkaAccess.CloseReader(reader)

	logger.Infof("Started Kafka subscription for topic %s with group ID %s", topic, groupID)

	pipeline := &embeddingPipeline{mfs: sbw.mfs}
	schema := buildIndexableSchema(resource.SchemaDefinition)

	err = sbw.createKafkaConnector(ctx, catalog, resource, database, tableName)
	if err != nil {
		return fmt.Errorf("create kafka connector failed: %w", err)
	}

	retryInterval := interfaces.BUILD_TASK_RETRY_INTERVAL * time.Second
	updatedIndexName := false
	lastUpdateTime := time.Now()
	syncedCount := buildTaskInfo.SyncedCount
	// Message processing loop
	for {
		if sbw.isStopping() {
			return ErrWorkerManagerStopping
		}
		// Check task status before each batch
		taskStatus, err := sbw.bts.InternalGetStatusByID(ctx, buildTaskInfo.ID)
		if err != nil {
			logger.Errorf("Failed to get task status: %v", err)
			time.Sleep(retryInterval)
			continue
		}
		if taskStatus == interfaces.BuildTaskStatusFailed ||
			taskStatus == interfaces.BuildTaskStatusStopped ||
			taskStatus == interfaces.BuildTaskStatusCompleted {
			logger.Infof("Task %s is %s, stop streaming", buildTaskInfo.ID, taskStatus)
			return nil
		}

		// A streaming connector is shared by the catalog. Before a stopped or
		// cancelled task exits, stop it only when no running task still uses it.
		if taskStatus == interfaces.BuildTaskStatusStopping ||
			taskStatus == interfaces.BuildTaskStatusCancelled {
			needStop, err := sbw.checkConnectorNeedToStop(ctx, catalog.ID)
			if err != nil {
				logger.Errorf("Failed to check connector need to stop: %v", err)
				if taskStatus == interfaces.BuildTaskStatusCancelled {
					return nil
				}
				time.Sleep(retryInterval)
				continue
			}
			if needStop {
				_, _, _ = sbw.httpClient.Put(ctx, fmt.Sprintf("%s/%s/stop",
					fmt.Sprintf("%s://%s:%d/connectors", sbw.appSetting.KafkaConnectSetting.Protocol, sbw.appSetting.KafkaConnectSetting.Host, sbw.appSetting.KafkaConnectSetting.Port),
					fmt.Sprintf("%s-%s", interfaces.BuildTopicPrefix, catalog.ID)),
					map[string]string{interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON},
					map[string]interface{}{})
			}
			if taskStatus == interfaces.BuildTaskStatusCancelled {
				logger.Infof("Task %s is cancelled, exiting...", buildTaskInfo.ID)
				return nil
			}
			logger.Infof("Task %s is stopping, exiting...", buildTaskInfo.ID)
			progress := interfaces.BuildTaskProgress{SyncedCount: &syncedCount}
			if _, err = sbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses); err != nil {
				return fmt.Errorf("update build task progress failed: %w", err)
			}
			_, err = sbw.bts.InternalMarkStopped(ctx, nil, buildTaskInfo.ID, nil)
			if err != nil {
				return fmt.Errorf("update build task status failed: %w", err)
			}

			return nil
		}

		select {
		case <-ctx.Done():
			logger.Infof("Kafka subscription context canceled, exiting")
			progress := interfaces.BuildTaskProgress{SyncedCount: &syncedCount}
			_, err = sbw.bts.InternalSetProgress(context.Background(), nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses)
			if err != nil {
				return fmt.Errorf("update build task status failed: %w", err)
			}
			return ctx.Err()
		default:
			// Read message from Kafka
			// Create a context with a timeout to prevent ReadMessage from constantly blocking
			timeoutCtx, cancel := context.WithTimeout(ctx, retryInterval)
			msg, err := sbw.kafkaAccess.ReadMessage(timeoutCtx, reader)
			cancel()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					// If it times out, check if the task status needs to be updated
					if syncedCount > buildTaskInfo.SyncedCount && time.Since(lastUpdateTime) > retryInterval {
						progress := interfaces.BuildTaskProgress{SyncedCount: &syncedCount}
						_, _ = sbw.bts.InternalSetProgress(ctx, nil, buildTaskInfo.ID, progress, runningOrStoppingStatuses)
						buildTaskInfo.SyncedCount = syncedCount
						lastUpdateTime = time.Now()
					}
				} else {
					logger.Errorf("Streaming task Failed to read message from Kafka: %v", err)
					time.Sleep(retryInterval)
				}
				continue
			}
			// Print the basic information and content of the message
			//logger.Debugf("Received message: key=%s, value=%s", string(msg.Key), string(msg.Value))

			// Parse Kafka message to extract data
			var keyMap map[string]any
			var valueMap map[string]any

			// Check if message value is empty
			if len(msg.Value) == 0 {
				logger.Debugf("Empty message value, skipping processing")
				// Commit the message to avoid reprocessing
				if err := sbw.kafkaAccess.CommitMessages(ctx, reader, msg); err != nil {
					logger.Errorf("Failed to commit message: %v", err)
				}
				continue
			}

			if err := jsoncodec.Unmarshal(msg.Key, &keyMap); err != nil {
				logger.Errorf("Failed to unmarshal message key: %v", err)
				time.Sleep(retryInterval)
				continue
			} else if err := jsoncodec.Unmarshal(msg.Value, &valueMap); err != nil {
				logger.Errorf("Failed to unmarshal message value: %v", err)
				time.Sleep(retryInterval)
				continue
			}
			// Extract data from the message
			if payload, ok := valueMap["payload"].(map[string]any); ok {
				op := payload["op"].(string)
				after, _ := payload["after"].(map[string]any)

				// Determine operation type
				switch op {
				case "r", "c":
					if err := sbw.handleCreateOperation(ctx, keyMap, after, indexName, buildTaskInfo, pipeline, schema, temporalFields, valueMap["schema"]); err != nil {
						if !errors.Is(err, errStreamingDocumentWrite) || errors.Is(err, errPermanentIndexWrite) {
							return err
						}
						logger.Errorf("Failed to handle streaming create operation: %v", err)
						time.Sleep(retryInterval)
						continue
					}
				case "u":
					// Update operation
					if err := sbw.handleUpdateOperation(ctx, keyMap, after, indexName, buildTaskInfo, pipeline, schema, temporalFields, valueMap["schema"]); err != nil {
						if errors.Is(err, errPermanentIndexWrite) {
							return err
						}
						logger.Errorf("Failed to handle update operation: %v", err)
						time.Sleep(retryInterval)
						continue
					}
				case "d":
					// Delete operation
					if err := sbw.handleDeleteOperation(ctx, keyMap, indexName, buildTaskInfo, schema); err != nil {
						logger.Errorf("Failed to handle delete operation: %v", err)
						time.Sleep(retryInterval)
						continue
					}
				default:
					logger.Errorf("Unknown operation type: %s", op)
					time.Sleep(retryInterval)
					continue
				}

				if !updatedIndexName && op != "r" {
					// Full snapshot is completed, update index name in resource
					if err := updateResourceIndexName(ctx, resource, sbw.rs, indexName); err != nil {
						logger.Errorf("Failed to update resource index name: %v", err)
					} else {
						updatedIndexName = true
					}
				}
			}

			// Commit the message
			if err := sbw.kafkaAccess.CommitMessages(ctx, reader, msg); err != nil {
				logger.Errorf("Failed to commit message: %v", err)
			}
			syncedCount++
		}
	}
}

// createKafkaConnector creates a Kafka connector for the build task
func (sbw *streamingBuildWorker) createKafkaConnector(ctx context.Context, catalog *interfaces.Catalog, _ *interfaces.Resource, database string, tableName string) error {
	// get connector
	kafkaConnectSetting := sbw.appSetting.KafkaConnectSetting
	// The connector name is bound to the catalog. Under the catalog, multiple resources share one connector, each subscribing to the topic of its own table
	connectorName := fmt.Sprintf("%s-%s", interfaces.BuildTopicPrefix, catalog.ID)
	connectorUrl := fmt.Sprintf("%s://%s:%d/connectors", kafkaConnectSetting.Protocol, kafkaConnectSetting.Host, kafkaConnectSetting.Port)

	headers := map[string]string{
		interfaces.CONTENT_TYPE_NAME: interfaces.CONTENT_TYPE_JSON,
	}
	respCode, _, err := sbw.httpClient.Get(ctx, fmt.Sprintf("%s/%s", connectorUrl, connectorName), nil, headers)
	if err != nil {
		return fmt.Errorf("failed to get kafka connector: %w", err)
	}
	switch respCode {
	case http.StatusNotFound:
		connectorBody := sbw.buildConnectorConfig(connectorName, catalog, database, tableName)
		respCode, respBody, err := sbw.httpClient.Post(ctx, connectorUrl, headers, connectorBody)
		if err != nil {
			return fmt.Errorf("failed to create kafka connector: %w", err)
		}
		if respCode != http.StatusCreated {
			return fmt.Errorf("create kafka connector %s failed, status code: %d, body: %v", connectorName, respCode, respBody)
		}

		logger.Infof("Create kafka connector %s success", connectorName)
	case http.StatusOK:
		// Connector found
		/*config := respBody.(map[string]any)["config"].(map[string]any)
		tableIncludeList, ok := config["table.include.list"].(string)
		if !ok {
			return fmt.Errorf("Invalid table.include.list type: %T", config["table.include.list"])
		}
		table_lists := strings.Split(tableIncludeList, ",")
		tableExist := false
		for _, table := range table_lists {
			if strings.TrimSpace(table) == tableName {
				tableExist = true
				break
			}
		}
		if !tableExist {
			// update kafka connector config
			newTableList := tableIncludeList
			if newTableList != "" {
				newTableList += ","
			}
			newTableList += tableName
			config["table.include.list"] = newTableList
			_, _, err = sbw.httpClient.Put(ctx, fmt.Sprintf("%s/%s/config", connectorUrl, connectorName), headers, config)
			if err != nil {
				return fmt.Errorf("Failed to update kafka connector config: %w", err)
			}
			logger.Infof("Updated kafka connector config to include table: %s", tableName)
		}*/
		// check kafka connector status
		_, respBody, err := sbw.httpClient.Get(ctx, fmt.Sprintf("%s/%s/status", connectorUrl, connectorName), nil, headers)
		if err != nil {
			return fmt.Errorf("failed to get kafka connector status: %w", err)
		}
		// Type assertion for respBody
		if statusBody, ok := respBody.(map[string]any); ok {
			// Type assertion for connector field
			if connector, ok := statusBody["connector"].(map[string]any); ok {
				if state, ok := connector["state"].(string); ok && state != "RUNNING" {
					_, _, err = sbw.httpClient.Put(ctx, fmt.Sprintf("%s/%s/resume", connectorUrl, connectorName), headers, map[string]interface{}{})
					if err != nil {
						return fmt.Errorf("failed to resume kafka connector: %w", err)
					}
				}
			}
		}
	}
	return nil
}

// buildConnectorConfig builds the connector configuration
func (sbw *streamingBuildWorker) buildConnectorConfig(connectorName string, catalog *interfaces.Catalog, database string, _ string) map[string]any {
	// Connector not found, create connector
	mqSetting := sbw.appSetting.MQSetting
	connectorBody := map[string]any{
		"name": connectorName,
		"config": map[string]any{
			"connector.class":   interfaces.ConnectorClassMapping[catalog.ConnectorType],
			"tasks.max":         "1",
			"database.hostname": catalog.ConnectorCfg["host"],
			"database.port":     catalog.ConnectorCfg["port"],
			"database.user":     catalog.ConnectorCfg["username"],
			"database.password": catalog.ConnectorCfg["password"],
			// "column.include.list": ?,
			"schema.history.internal.kafka.bootstrap.servers": fmt.Sprintf("%s:%d", mqSetting.MQHost, mqSetting.MQPort),
			"schema.history.internal.kafka.topic":             fmt.Sprintf("%s-schema-changes", interfaces.BuildTopicPrefix),
			"include.schema.changes":                          "true",
			"topic.prefix":                                    fmt.Sprintf("%s-%s", interfaces.BuildTopicPrefix, catalog.ID),
			// "table.include.list": tableName,
			// Do not set table.include.list for a catalog-level shared connector: resources added later
			// would otherwise miss their initial full snapshot.
			// "snapshot.mode": "when_needed",
		},
	}

	if mqSetting.Auth.Mechanism != "" && mqSetting.Auth.Username != "" && mqSetting.Auth.Password != "" {
		jaasConfig := fmt.Sprintf("org.apache.kafka.common.security.plain.PlainLoginModule required username=\"%s\" password=\"%s\";", mqSetting.Auth.Username, mqSetting.Auth.Password)
		connectorBody["config"].(map[string]any)["schema.history.internal.consumer.security.protocol"] = "SASL_PLAINTEXT"
		connectorBody["config"].(map[string]any)["schema.history.internal.consumer.sasl.mechanism"] = mqSetting.Auth.Mechanism
		connectorBody["config"].(map[string]any)["schema.history.internal.consumer.sasl.jaas.config"] = jaasConfig
		connectorBody["config"].(map[string]any)["schema.history.internal.producer.security.protocol"] = "SASL_PLAINTEXT"
		connectorBody["config"].(map[string]any)["schema.history.internal.producer.sasl.mechanism"] = mqSetting.Auth.Mechanism
		connectorBody["config"].(map[string]any)["schema.history.internal.producer.sasl.jaas.config"] = jaasConfig
	}
	switch catalog.ConnectorType {
	case "mysql":
		connectorBody["config"].(map[string]any)["database.server.id"] = fmt.Sprintf("%d", getServerID(connectorName))
		connectorBody["config"].(map[string]any)["database.server.name"] = getServerName(fmt.Sprintf("%v", catalog.ConnectorCfg["host"]))
		connectorBody["config"].(map[string]any)["database.include.list"] = database
		connectorBody["config"].(map[string]any)["schema.history.internal.store.only.captured.databases.ddl"] = true
		//connectorBody["config"].(map[string]any)["schema.history.internal.store.only.captured.tables.ddl"] = true
	case "postgresql":
		connectorBody["config"].(map[string]any)["database.dbname"] = database
		//connectorBody["config"].(map[string]any)["schema.include.list"] = "public" // It is generally not used. table.include.list contains schema information
		connectorBody["config"].(map[string]any)["plugin.name"] = "pgoutput"
	}

	return connectorBody
}

// streamingDatabase returns the Debezium capture database configuration for a catalog.
func streamingDatabase(catalog *interfaces.Catalog) (string, error) {
	switch catalog.ConnectorType {
	case "postgresql":
		database, ok := catalog.ConnectorCfg["database"].(string)
		if !ok || strings.TrimSpace(database) == "" {
			return "", fmt.Errorf("PostgreSQL streaming build requires connector_config.database")
		}
		return database, nil
	case "mysql":
		value, ok := catalog.ConnectorCfg["databases"]
		if !ok {
			return "", fmt.Errorf("MySQL streaming build requires a non-empty connector_config.databases")
		}

		var databases []string
		switch configuredDatabases := value.(type) {
		case []string:
			databases = configuredDatabases
		case []any:
			databases = make([]string, 0, len(configuredDatabases))
			for _, configuredDatabase := range configuredDatabases {
				database, ok := configuredDatabase.(string)
				if !ok {
					return "", fmt.Errorf("MySQL streaming build requires connector_config.databases to contain only strings")
				}
				databases = append(databases, database)
			}
		default:
			return "", fmt.Errorf("MySQL streaming build requires connector_config.databases to be an array")
		}

		if len(databases) == 0 {
			return "", fmt.Errorf("MySQL streaming build requires a non-empty connector_config.databases")
		}
		for _, database := range databases {
			if strings.TrimSpace(database) == "" {
				return "", fmt.Errorf("MySQL streaming build requires connector_config.databases without empty values")
			}
		}
		return strings.Join(databases, ","), nil
	default:
		return "", fmt.Errorf("unsupported streaming connector type: %s", catalog.ConnectorType)
	}
}

func (sbw *streamingBuildWorker) handleCreateOperation(ctx context.Context, keyMap, after map[string]any, indexName string,
	buildTaskInfo *interfaces.BuildTask, pipeline *embeddingPipeline, schema, temporalFields []*interfaces.Property, messageSchema any) error {
	document := projectStreamingFields(after, schema)
	if err := normalizeCDCDocumentFields(document, schema, messageSchema); err != nil {
		return fmt.Errorf("normalize streaming document: %w", err)
	}
	kafkaKeyValues, err := getKafkaKeyValues(buildTaskInfo.IndexConfig.PrimaryKeyFields, keyMap, schema)
	if err != nil {
		return fmt.Errorf("extract Kafka key values: %w", err)
	}
	docID, err := generateDocumentID(kafkaKeyValues)
	if err != nil {
		return fmt.Errorf("generate streaming document ID: %w", err)
	}
	if buildTaskHasEmbedding(buildTaskInfo) {
		if err := pipeline.enrich(ctx, map[string]map[string]any{docID: document}, buildTaskEmbeddingConfig(buildTaskInfo)); err != nil {
			return fmt.Errorf("vectorize streaming document: %w", err)
		}
	}
	if err := indexBuildDocuments(ctx, sbw.lim, indexName, map[string]map[string]any{docID: document}, temporalFields); err != nil {
		return fmt.Errorf("%w: %w", errStreamingDocumentWrite, err)
	}
	return nil
}

// handleUpdateOperation handles update operations.
func (sbw *streamingBuildWorker) handleUpdateOperation(ctx context.Context, keyMap, after map[string]any, indexName string,
	buildTaskInfo *interfaces.BuildTask, pipeline *embeddingPipeline, schema, temporalFields []*interfaces.Property, messageSchema any) error {
	documentIDFields := buildTaskInfo.IndexConfig.PrimaryKeyFields
	kafkaKeyValues, err := getKafkaKeyValues(documentIDFields, keyMap, schema)
	if err != nil {
		return fmt.Errorf("extract Kafka key values: %w", err)
	}
	oldDocID, err := generateDocumentID(kafkaKeyValues)
	if err != nil {
		return fmt.Errorf("generate old document ID: %w", err)
	}

	// Create updated document from the after data
	document := projectStreamingFields(after, schema)

	newKeyValues, err := extractKeyValues(documentIDFields, document)
	if err != nil {
		return fmt.Errorf("generate new document key values: %w", err)
	}
	newDocID, err := generateDocumentID(newKeyValues)
	if err != nil {
		return fmt.Errorf("generate new document ID: %w", err)
	}
	if err := normalizeCDCDocumentFields(document, schema, messageSchema); err != nil {
		return fmt.Errorf("normalize streaming document: %w", err)
	}
	if buildTaskHasEmbedding(buildTaskInfo) {
		if err := pipeline.enrich(ctx, map[string]map[string]any{newDocID: document}, buildTaskEmbeddingConfig(buildTaskInfo)); err != nil {
			return fmt.Errorf("vectorize updated document: %w", err)
		}
	}
	err = indexBuildDocuments(ctx, sbw.lim, indexName, map[string]map[string]any{newDocID: document}, temporalFields)
	if err != nil {
		return fmt.Errorf("failed to update document in local index: %w", err)
	}
	if newDocID != oldDocID {
		if err := sbw.lim.DeleteDocument(ctx, indexName, oldDocID); err != nil {
			return fmt.Errorf("failed to delete old document in local index: %w", err)
		}
	}

	return nil
}

// projectStreamingFields 将物理列名转换为构建索引使用的公开名。
func projectStreamingFields(document map[string]any, schema []*interfaces.Property) map[string]any {
	if document == nil {
		return nil
	}
	projected := make(map[string]any, min(len(document), len(schema)))
	for _, property := range schema {
		if value, exists := document[property.OriginalName]; exists {
			projected[property.Name] = value
		}
	}
	return projected
}

// handleDeleteOperation handles deletion operations.
func (sbw *streamingBuildWorker) handleDeleteOperation(ctx context.Context, keyMap map[string]any, indexName string, buildTaskInfo *interfaces.BuildTask, schema []*interfaces.Property) error {
	kafkaKeyValues, err := getKafkaKeyValues(buildTaskInfo.IndexConfig.PrimaryKeyFields, keyMap, schema)
	if err != nil {
		return fmt.Errorf("extract Kafka key values: %w", err)
	}
	oldDocID, err := generateDocumentID(kafkaKeyValues)
	if err != nil {
		return fmt.Errorf("generate old document ID: %w", err)
	}

	// Delete documents by query
	if err := sbw.lim.DeleteDocument(ctx, indexName, oldDocID); err != nil {
		return fmt.Errorf("failed to delete document in local index: %w", err)
	}

	return nil
}

// check connector need to be stop
func (sbw *streamingBuildWorker) checkConnectorNeedToStop(ctx context.Context, catalogID string) (bool, error) {
	tasks, err := sbw.bts.InternalGetByCatalogID(ctx, catalogID)
	if err != nil {
		return false, fmt.Errorf("failed to get tasks: %w", err)
	}
	for _, task := range tasks {
		if task.Status == interfaces.BuildTaskStatusRunning {
			return false, nil
		}
	}
	return true, nil
}

// getKafkaKeyValues 按任务主键的公开名和顺序生成与批量构建一致的主键元组。
func getKafkaKeyValues(documentIDFields []string, keyMap map[string]any, schema []*interfaces.Property) ([]interfaces.KeyValue, error) {
	return extractKeyValues(documentIDFields, projectStreamingFields(keyMap, schema))
}

// buildTableName 由连接器根据原始表元数据生成 CDC 名称，不连接源数据库。
func (sbw *streamingBuildWorker) buildTableName(ctx context.Context, catalog *interfaces.Catalog, resource *interfaces.Resource) (string, error) {
	connector, err := sbw.cf.CreateConnectorInstance(ctx, catalog.ConnectorType, catalog.ConnectorCfg)
	if err != nil {
		return "", fmt.Errorf("create streaming table connector: %w", err)
	}
	tableConnector, ok := connector.(interfaces.TableConnector)
	if !ok {
		return "", fmt.Errorf("connector does not support streaming table names")
	}
	meta, err := tableConnector.DecodeTableMeta(resource.SourceMetadata)
	if err != nil {
		return "", err
	}
	return tableConnector.BuildOriginalName(meta), nil
}

// normalizeCDCDocumentFields 根据 CDC 消息声明的逻辑类型规范化索引文档。
func normalizeCDCDocumentFields(document map[string]any, properties []*interfaces.Property, messageSchema any) error {
	logicalTypes := debeziumAfterLogicalTypes(messageSchema)
	for _, property := range properties {
		if property == nil {
			continue
		}
		value := document[property.Name]
		if value == nil {
			continue
		}
		switch property.Type {
		case interfaces.DataType_Date, interfaces.DataType_Time:
			document[property.Name] = normalizeCDCDateOrTime(property.Type, value, logicalTypes[property.OriginalName])
		case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
			document[property.Name] = normalizeCDCTimestamp(value, logicalTypes[property.OriginalName])
		case interfaces.DataType_Json:
			normalized, err := normalizeJSONValue(value)
			if err != nil {
				return fmt.Errorf("JSON field %q: %w", property.Name, err)
			}
			document[property.Name] = normalized
		}
	}
	return nil
}

// debeziumAfterLogicalTypes 读取 after 字段的逻辑类型，避免从数字大小推断 CDC 时间单位。
func debeziumAfterLogicalTypes(schema any) map[string]string {
	root, _ := schema.(map[string]any)
	fields, _ := root["fields"].([]any)
	result := make(map[string]string)
	for _, raw := range fields {
		field, _ := raw.(map[string]any)
		if field["field"] != "after" {
			continue
		}
		children, _ := field["fields"].([]any)
		for _, child := range children {
			column, _ := child.(map[string]any)
			name, _ := column["field"].(string)
			logicalType, _ := column["name"].(string)
			if name != "" && logicalType != "" {
				result[name] = logicalType
			}
		}
	}
	return result
}
