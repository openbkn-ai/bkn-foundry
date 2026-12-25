// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/semantic_understanding_task"
)

// tableDiscoverItem represents a table discover item.
type tableDiscoverItem struct {
	resource        *interfaces.Resource
	tableMeta       *interfaces.TableMeta
	markAfterEnrich bool
	countOnly       bool
}

// discoverTableResources discovers table resources from a table connector.
// Step-by-step execution: 1. Obtain the list of table names 2. Create/update Resource 3. Complete the detailed metadata one by one
func (dtw *DiscoverTaskWorker) discoverTableResources(ctx context.Context,
	task *interfaces.DiscoverTask, catalog *interfaces.Catalog, connector interfaces.Connector,
	progress *discoverTaskReconcileProgress) (*interfaces.DiscoverResult, error) {

	tableConnector, ok := connector.(interfaces.TableConnector)
	if !ok {
		return nil, fmt.Errorf("connector does not support table discover")
	}

	// Step 1: Obtain the list of names
	sourceTables, err := tableConnector.ListTables(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list tables: %w", err)
	}
	if current, changed := progress.MarkSourceListed(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "source tables listed"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Discovered %d tables from source", len(sourceTables))

	// Step 2: Obtain the existing Resources
	existingResources, err := dtw.rs.InternalGetByCatalogID(ctx, catalog.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get existing resources: %w", err)
	}
	logger.Infof("Loaded %d existing resources for table discovery", len(existingResources))

	// Step 3: Compare and create/update Resources (basic information)
	result, items, err := dtw.reconcileTableResources(ctx, task, catalog, sourceTables, existingResources, tableConnector)
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile resources: %w", err)
	}
	if current, changed := progress.MarkResourcesReconciled(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "resources reconciled"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Reconciled %d table resources", len(items))

	// Step 4: Complete the detailed metadata one by one: Metadata collection is to supplement the metadata information of each table
	if err := dtw.enrichTableMetadata(ctx, task, tableConnector, items, result, progress); err != nil {
		return nil, fmt.Errorf("failed to enrich table metadata: %w", err)
	}
	if current, changed := progress.MarkMetadataEnriched(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "resource metadata enriched"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Enriched metadata for %d table resources", len(items))

	result.Message = formatDiscoverResultMessage(result)
	logger.Info(result.Message)

	return result, nil
}

// reconcileTableResources reconciles source tables with existing resources.
func (dtw *DiscoverTaskWorker) reconcileTableResources(ctx context.Context, task *interfaces.DiscoverTask,
	catalog *interfaces.Catalog, sourceTables []*interfaces.TableMeta, existingResources []*interfaces.Resource,
	connector interfaces.TableConnector) (*interfaces.DiscoverResult, []tableDiscoverItem, error) {

	actions := task.DiscoverActions

	result := &interfaces.DiscoverResult{
		CatalogID: catalog.ID,
	}

	// Used for returning Discover Items
	var items []tableDiscoverItem

	// Build a map of the existing resources (indexed by SourceIdentifier)
	existingMap := make(map[string]*interfaces.Resource)
	for _, r := range existingResources {
		if r.Category != interfaces.ResourceCategoryTable {
			continue
		}
		existingMap[r.SourceIdentifier] = r
	}

	// Handle newly added and retained resources, and record the source tables for missing detection.
	sourceMap := make(map[string]*interfaces.TableMeta)
	for _, table := range sourceTables {
		if dtw.stopped.Load() {
			return nil, nil, ErrWorkerManagerStopping
		}
		sourceIdentifier := connector.BuildSourceIdentifier(table)
		sourceMap[sourceIdentifier] = table

		if resource, ok := existingMap[sourceIdentifier]; ok {
			// Existing. Check the status
			if actions != nil && (actions.Refresh || actions.Count) {
				markAfterEnrich := actions.Refresh
				if actions.Refresh && resource.Status == interfaces.ResourceStatusStale {
					// Previously marked as stale, now reactivated
					if err := dtw.rs.UpdateStatus(ctx, resource.ID, interfaces.ResourceStatusActive, ""); err != nil {
						logger.Errorf("Failed to reactivate resource %s: %v", resource.ID, err)
					} else {
						dtw.markDiscover(ctx, resource.ID, interfaces.DiscoverStatusRestored)
						resource.Status = interfaces.ResourceStatusActive
						resource.LastDiscoverStatus = interfaces.DiscoverStatusRestored
						result.RestoredCount++
						markAfterEnrich = false
					}
				}
				items = append(items, tableDiscoverItem{
					resource:        resource,
					tableMeta:       table,
					markAfterEnrich: markAfterEnrich,
					countOnly:       !actions.Refresh,
				})
			}
		} else {
			// New resources - Only processed when the policy allows create
			if actions != nil && actions.Create {
				resource, err := dtw.createTableResource(ctx, catalog, table, sourceIdentifier)
				if err != nil {
					logger.Errorf("Failed to create resource %s: %v", sourceIdentifier, err)
				} else {
					dtw.markDiscover(ctx, resource.ID, interfaces.DiscoverStatusNew)
					resource.LastDiscoverStatus = interfaces.DiscoverStatusNew
					result.NewCount++
					items = append(items, tableDiscoverItem{
						resource:  resource,
						tableMeta: table,
					})
				}
			}
		}
	}

	// Handle deleted resources (marked as stale) - only handle when the policy allows mark_stale
	if actions != nil && actions.MarkStale {
		for sourceIdentifier, existing := range existingMap {
			if dtw.stopped.Load() {
				return nil, nil, ErrWorkerManagerStopping
			}
			if _, ok := sourceMap[sourceIdentifier]; !ok {
				dtw.markDiscover(ctx, existing.ID, interfaces.DiscoverStatusMissing)
				if existing.Status == interfaces.ResourceStatusActive {
					if err := dtw.rs.UpdateStatus(ctx, existing.ID, interfaces.ResourceStatusStale, ""); err != nil {
						logger.Errorf("Failed to mark resource %s as stale: %v", existing.ID, err)
					} else {
						result.StaleCount++
					}
				}
			}
		}
	}
	return result, items, nil
}

// createTableResource creates a new resource.
func (dtw *DiscoverTaskWorker) createTableResource(ctx context.Context, catalog *interfaces.Catalog,
	table *interfaces.TableMeta, sourceIdentifier string) (*interfaces.Resource, error) {

	req := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{
			Name:        table.Name,
			Description: table.Description,
		},
		CatalogID:        catalog.ID,
		Builtin:          &catalog.Builtin,
		Category:         interfaces.ResourceCategoryTable,
		Enabled:          true,
		Schema:           table.Schema,
		SourceIdentifier: sourceIdentifier,
	}
	resource, err := dtw.rs.InternalCreate(ctx, req)
	if err != nil {
		return nil, err
	}

	return resource, nil
}

// add details to the table metadata
// Parameter
//
//	-ctx: Context information, used to control the timeout and cancellation of requests
//	-tableConnector: A table connector used to obtain the metadata of a table
//	-items: List of table discovery items, including table metadata and resource information
//
// Return value:
//
//	-error: If an error occurs during processing, return an error message
func (dtw *DiscoverTaskWorker) enrichTableMetadata(ctx context.Context, task *interfaces.DiscoverTask,
	tableConnector interfaces.TableConnector, items []tableDiscoverItem, result *interfaces.DiscoverResult,
	progress *discoverTaskReconcileProgress) error {

	progress.SetMetadataTotal(len(items))

	// Traverse all tables to discover items
	for itemIndex, item := range items {
		if dtw.stopped.Load() {
			return ErrWorkerManagerStopping
		}
		table := item.tableMeta   // Obtain the table metadata
		resource := item.resource // Obtain resource information

		if item.countOnly {
			if err := dtw.enrichResourceTableRowCount(ctx, task, resource, tableConnector, result); err != nil {
				return err
			}
			if err := dtw.updateProgress(ctx, task.ID, 5+90*(itemIndex+1)/len(items), fmt.Sprintf("Exact count processed: %d/%d", itemIndex+1, len(items))); err != nil {
				return err
			}
			continue
		}
		// Obtain detailed metadata
		if err := tableConnector.GetTableMeta(ctx, table, task.ResourceID != ""); err != nil {
			// 首次探查失败也保留已知源身份，使单资源刷新能够重试。
			if len(resource.SourceMetadata) == 0 {
				data, marshalErr := jsoncodec.Marshal(table)
				if marshalErr != nil {
					return fmt.Errorf("serialize table metadata: %w", marshalErr)
				}
				sourceMetadata := make(map[string]any)
				if decodeErr := jsoncodec.Unmarshal(data, &sourceMetadata); decodeErr != nil {
					return fmt.Errorf("decode table metadata: %w", decodeErr)
				}
				resource.SourceMetadata = sourceMetadata
			}
			logger.Warnf("Failed to get metadata for table %s: %v", table.Name, err)
			resource.LastDiscoverStatus = interfaces.DiscoverStatusError
			resource.StatusMessage = fmt.Sprintf("discover metadata failed: %v", err)
			updateDiscoverResultForEnrichStatus(result, interfaces.DiscoverStatusError)
			expectedUpdateTime := resource.UpdateTime
			resource.Updater = task.Creator
			resource.UpdateTime = time.Now().UnixMilli()
			if updateErr := dtw.rs.InternalUpdateDiscoveryMetadata(ctx, nil, resource, expectedUpdateTime); updateErr != nil {
				logger.Errorf("Failed to update discover error for table %s: %v", table.Name, updateErr)
				return updateErr
			}
			if current, changed := progress.AdvanceMetadata(); changed {
				message := fmt.Sprintf("resource metadata enriched: %d/%d", progress.metadataProcessed, progress.metadataTotal)
				if err := dtw.updateProgress(ctx, task.ID, current, message); err != nil {
					return err
				}
			}
			continue
		}

		var exactCount *int64
		var countErr error
		if task.DiscoverActions != nil && task.DiscoverActions.Count {
			queryCtx, cancel := context.WithTimeout(ctx, resourceCountTimeout)
			count, err := tableConnector.CountRows(queryCtx, resource.SourceIdentifier)
			cancel()

			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			if err == nil && count < 0 {
				err = fmt.Errorf("invalid negative row count")
			}
			if err != nil {
				countErr = err
				logger.Warnf("Failed to count table %s during discovery: %v", table.Name, err)
			} else {
				exactCount = &count
			}
		}

		// Fill in the Resource metadata: schema_definition field
		resource.Schema = table.Schema
		existingProperties := propertiesByOriginalName(resource.SchemaDefinition)
		originalNames := make([]string, len(table.Columns))
		for i, column := range table.Columns {
			if column.Name == "" {
				return fmt.Errorf("table %q returned a column without a source name", table.Name)
			}
			originalNames[i] = column.Name
		}
		publicNames := resourcelogic.ResolveTablePublicPropertyNames(originalNames, existingProperties, resource.IndexConfig)

		var props []*interfaces.Property
		for _, column := range table.Columns {
			property := &interfaces.Property{
				Name:        publicNames[column.Name],
				DisplayName: column.Name,
				Type:        tableConnector.MapType(column.Type),
				Description: column.Description,

				OriginalName:        column.Name,
				OriginalType:        column.Type,
				OriginalDescription: column.Description,

				Filterable: column.Filterable,
			}
			if existing, ok := existingProperties[column.Name]; ok {
				property.DisplayName = existing.DisplayName
				property.Description = resolveSourceDescription(existing.Description, existing.OriginalDescription, column.Description)
				property.Features = existing.Features
				property.Attributes = maps.Clone(existing.Attributes)
			}
			var precisionAttributes map[string]any
			switch property.Type {
			case interfaces.DataType_Decimal:
				if column.NumPrecision > 0 {
					precisionAttributes = map[string]any{
						"precision": column.NumPrecision,
						"scale":     column.NumScale,
					}
				} else {
					delete(property.Attributes, "precision")
					delete(property.Attributes, "scale")
				}
			case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
				precisionAttributes = map[string]any{
					"datetime_precision": column.DatetimePrecision,
				}
			}
			if property.Attributes == nil {
				property.Attributes = precisionAttributes
			} else {
				maps.Copy(property.Attributes, precisionAttributes)
			}
			props = append(props, property)
		}
		updateDiscoveredFeatureReferences(existingProperties, props)
		resourcelogic.InitializeJSONIndexAttributes(props)
		resource.SchemaDefinition = props

		resource.Description = resolveSourceDescription(resource.Description, semantic_understanding_task.SourceOriginalDescription(resource.SourceMetadata), table.Description)

		// 源元数据完整保存 TableMeta，不保留旧的额外字段。
		data, err := jsoncodec.Marshal(table)
		if err != nil {
			return fmt.Errorf("serialize table metadata: %w", err)
		}
		sourceMetadata := make(map[string]any)
		if err := jsoncodec.Unmarshal(data, &sourceMetadata); err != nil {
			return fmt.Errorf("decode table metadata: %w", err)
		}
		resource.SourceMetadata = sourceMetadata
		observedAt := time.Now().UnixMilli()
		if exactCount != nil {
			resource.RowCount = exactCount
			resource.RowCountTime = &observedAt
		}

		discoverStatus := resource.LastDiscoverStatus
		if countErr != nil {
			discoverStatus = interfaces.DiscoverStatusError
			updateDiscoverResultForEnrichStatus(result, discoverStatus)
		} else if item.markAfterEnrich {
			discoverStatus = discoverStatusForSourceSchema(existingProperties, props)
			updateDiscoverResultForEnrichStatus(result, discoverStatus)
		}

		expectedUpdateTime := resource.UpdateTime
		// Update Resource
		resource.LastDiscoverStatus = discoverStatus
		resource.LastDiscoverTime = observedAt
		resource.StatusMessage = ""
		if countErr != nil {
			resource.StatusMessage = fmt.Sprintf("discover count failed: %v", countErr)
		}
		resource.Updater = task.Creator
		resource.UpdateTime = observedAt
		if err := dtw.saveDiscoveredResource(ctx, resource, expectedUpdateTime, exactCount, observedAt); err != nil {
			logger.Errorf("Failed to update metadata for table %s: %v", table.Name, err)
			return err
		}

		logger.Debugf("Enriched table %s: properties=%v, columns=%d, indices=%d, foreign_keys=%d", table.Name, table.Properties, len(table.Columns), len(table.Indices), len(table.ForeignKeys))
		if current, changed := progress.AdvanceMetadata(); changed {
			message := fmt.Sprintf("resource metadata enriched: %d/%d", progress.metadataProcessed, progress.metadataTotal)
			if err := dtw.updateProgress(ctx, task.ID, current, message); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveSourceDescription keeps a business description unless it is absent or still matches the previous source description.
func resolveSourceDescription(description, originalDescription, discoveredDescription string) string {
	if description == "" || description == originalDescription {
		return discoveredDescription
	}
	return description
}

// enrichResourceTableRowCount 采集并保存单个表的数量。
func (dtw *DiscoverTaskWorker) enrichResourceTableRowCount(ctx context.Context, task *interfaces.DiscoverTask, resource *interfaces.Resource, connector interfaces.TableConnector, result *interfaces.DiscoverResult) error {

	queryCtx, cancel := context.WithTimeout(ctx, resourceCountTimeout)
	count, err := connector.CountRows(queryCtx, resource.SourceIdentifier)
	cancel()

	if parentErr := ctx.Err(); parentErr != nil {
		return parentErr
	}
	if err != nil {
		if errors.Is(err, interfaces.ErrRowCountUnavailable) && task.ResourceID == "" {
			result.SkippedCount++
		} else {
			recordCountQueryFailure(result, resource, err)
		}
		logCountFailure(resource.ID, err)
		return nil
	}
	if count < 0 {
		recordCountQueryFailure(result, resource, errInvalidExactCount)
		logCountFailure(resource.ID, errInvalidExactCount)
		return nil
	}

	if err := dtw.rs.InternalUpdateRowCount(ctx, nil, resource, count, time.Now().UnixMilli()); err != nil {
		recordCountSaveFailure(result, resource)
		logCountFailure(resource.ID, err)
		return nil
	}
	result.UpdatedCount++
	return nil
}
