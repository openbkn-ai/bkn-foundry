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
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/semantic_understanding_task"
)

// indexDiscoverItem represents an index discover item.
type indexDiscoverItem struct {
	resource        *interfaces.Resource
	indexMeta       *interfaces.IndexMeta
	markAfterEnrich bool
	countOnly       bool
}

func (dtw *DiscoverTaskWorker) discoverIndexResources(ctx context.Context,
	task *interfaces.DiscoverTask, catalog *interfaces.Catalog, connector interfaces.Connector,
	progress *discoverTaskReconcileProgress) (*interfaces.DiscoverResult, error) {

	indexConnector, ok := connector.(interfaces.IndexConnector)
	if !ok {
		return nil, fmt.Errorf("connector does not support index discover")
	}

	sourceIndices, err := indexConnector.ListIndexes(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list indices: %w", err)
	}
	if current, changed := progress.MarkSourceListed(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "source indices listed"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Discovered %d indices from source", len(sourceIndices))

	existingResources, err := dtw.rs.InternalGetByCatalogID(ctx, catalog.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get existing resources: %w", err)
	}
	logger.Infof("Loaded %d existing resources for index discovery", len(existingResources))

	result, items, err := dtw.reconcileIndexResources(ctx, task, catalog, sourceIndices, existingResources)
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile resources: %w", err)
	}
	if current, changed := progress.MarkResourcesReconciled(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "resources reconciled"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Reconciled %d index resources", len(items))

	if err := dtw.enrichIndexMetadata(ctx, task, indexConnector, items, result, progress); err != nil {
		return nil, fmt.Errorf("failed to enrich index metadata: %w", err)
	}
	if current, changed := progress.MarkMetadataEnriched(); changed {
		if err := dtw.updateProgress(ctx, task.ID, current, "resource metadata enriched"); err != nil {
			return nil, err
		}
	}
	logger.Infof("Enriched metadata for %d index resources", len(items))

	result.Message = formatDiscoverResultMessage(result)
	logger.Info(result.Message)

	return result, nil
}

func (dtw *DiscoverTaskWorker) reconcileIndexResources(ctx context.Context,
	task *interfaces.DiscoverTask, catalog *interfaces.Catalog, sourceIndices []*interfaces.IndexMeta,
	existingResources []*interfaces.Resource) (*interfaces.DiscoverResult, []indexDiscoverItem, error) {

	actions := task.DiscoverActions

	result := &interfaces.DiscoverResult{
		CatalogID: catalog.ID,
	}

	var items []indexDiscoverItem

	existingMap := make(map[string]*interfaces.Resource)
	for _, r := range existingResources {
		if r.Category != interfaces.ResourceCategoryIndex {
			continue
		}
		existingMap[r.SourceIdentifier] = r
	}

	sourceMap := make(map[string]*interfaces.IndexMeta)
	for _, idx := range sourceIndices {
		sourceMap[idx.Name] = idx
	}

	for _, idx := range sourceIndices {
		if dtw.stopped.Load() {
			return nil, nil, ErrWorkerManagerStopping
		}
		sourceIdentifier := idx.Name

		if resource, ok := existingMap[sourceIdentifier]; ok {
			if actions != nil && (actions.Refresh || actions.Count) {
				markAfterEnrich := actions.Refresh
				if actions.Refresh && resource.Status == interfaces.ResourceStatusStale {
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
				items = append(items, indexDiscoverItem{
					resource:        resource,
					indexMeta:       idx,
					markAfterEnrich: markAfterEnrich,
					countOnly:       !actions.Refresh,
				})
			}
		} else {
			if actions != nil && actions.Create {
				resource, err := dtw.createIndexResource(ctx, catalog, idx)
				if err != nil {
					logger.Errorf("Failed to create resource %s: %v", sourceIdentifier, err)
				} else {
					dtw.markDiscover(ctx, resource.ID, interfaces.DiscoverStatusNew)
					resource.LastDiscoverStatus = interfaces.DiscoverStatusNew
					result.NewCount++
					items = append(items, indexDiscoverItem{
						resource:  resource,
						indexMeta: idx,
					})
				}
			}
		}
	}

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

// createIndexResource creates a new resource for an index.
func (dtw *DiscoverTaskWorker) createIndexResource(ctx context.Context,
	catalog *interfaces.Catalog, index *interfaces.IndexMeta) (*interfaces.Resource, error) {

	req := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{
			Name:        index.Name,
			Description: index.Description,
		},
		CatalogID:        catalog.ID,
		Builtin:          &catalog.Builtin,
		Category:         interfaces.ResourceCategoryIndex,
		Enabled:          true,
		SourceIdentifier: index.Name,
	}
	resource, err := dtw.rs.InternalCreate(ctx, req)
	if err != nil {
		return nil, err
	}

	return resource, nil
}

// enrichIndexMetadata refreshes source metadata while preserving business metadata.
func (dtw *DiscoverTaskWorker) enrichIndexMetadata(ctx context.Context, task *interfaces.DiscoverTask,
	indexConnector interfaces.IndexConnector, items []indexDiscoverItem, result *interfaces.DiscoverResult,
	progress *discoverTaskReconcileProgress) error {

	progress.SetMetadataTotal(len(items))

	for itemIndex, item := range items {
		if dtw.stopped.Load() {
			return ErrWorkerManagerStopping
		}
		idx := item.indexMeta
		resource := item.resource

		if item.countOnly {
			if err := dtw.enrichResourceIndexRowCount(ctx, task, resource, indexConnector, idx, result); err != nil {
				return err
			}
			if err := dtw.updateProgress(ctx, task.ID, 5+90*(itemIndex+1)/len(items), fmt.Sprintf("Exact count processed: %d/%d", itemIndex+1, len(items))); err != nil {
				return err
			}
			continue
		}

		if err := indexConnector.GetIndexMeta(ctx, idx); err != nil {
			logger.Warnf("Failed to get metadata for index %s: %v", idx.Name, err)
			resource.LastDiscoverStatus = interfaces.DiscoverStatusError
			resource.StatusMessage = fmt.Sprintf("discover metadata failed: %v", err)
			updateDiscoverResultForEnrichStatus(result, interfaces.DiscoverStatusError)
			expectedUpdateTime := resource.UpdateTime
			resource.Updater = task.Creator
			resource.UpdateTime = time.Now().UnixMilli()
			if updateErr := dtw.rs.InternalUpdateDiscoveryMetadata(ctx, nil, resource, expectedUpdateTime); updateErr != nil {
				logger.Errorf("Failed to update discover error for index %s: %v", idx.Name, updateErr)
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
		if task.DiscoverActions != nil && task.DiscoverActions.Count {
			queryCtx, cancel := context.WithTimeout(ctx, resourceCountTimeout)
			count, err := indexConnector.CountRows(queryCtx, idx)
			cancel()
			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			if err == nil && count < 0 {
				err = fmt.Errorf("invalid negative row count")
			}
			if err != nil {
				result.FailedCount++
				logger.Warnf("Failed to count index %s during discovery: %v", idx.Name, err)
				if current, changed := progress.AdvanceMetadata(); changed {
					if err := dtw.updateProgress(ctx, task.ID, current, fmt.Sprintf("resource metadata enriched: %d/%d", progress.metadataProcessed, progress.metadataTotal)); err != nil {
						return err
					}
				}
				continue
			}
			exactCount = &count
		}

		existingProperties := propertiesByOriginalName(resource.SchemaDefinition)
		originalNames := slices.Sorted(maps.Keys(idx.Mapping))
		publicNames := resourcelogic.ResolveIndexPublicPropertyNames(originalNames, existingProperties, idx.ObjectFields)

		var props []*interfaces.Property
		for _, originalName := range originalNames {
			if originalName == "" {
				return fmt.Errorf("index %q returned a field without a source name", idx.Name)
			}
			field := idx.Mapping[originalName]
			delete(field.Attributes, "type")
			nativeType := field.Type
			if field.ResolvedType != "" {
				nativeType = field.ResolvedType
			}

			property := &interfaces.Property{
				Name:        publicNames[originalName],
				DisplayName: originalName,
				Type:        indexConnector.MapType(nativeType),
				Description: field.Description,

				OriginalName:        originalName,
				OriginalType:        field.Type,
				OriginalDescription: field.Description,
				Attributes:          field.Attributes,
				Features:            buildSubFieldFeatures(originalName, field.SubFields),

				Filterable: field.Filterable,
			}
			if existing, ok := existingProperties[originalName]; ok {
				property.DisplayName = existing.DisplayName
				property.Description = resolveSourceDescription(existing.Description, existing.OriginalDescription, field.Description)
				property.Features = mergeIndexFeatures(existing, property)
			}
			props = append(props, property)
		}
		updateDiscoveredFeatureReferences(existingProperties, props)
		resource.SchemaDefinition = props

		resource.Description = resolveSourceDescription(resource.Description, semantic_understanding_task.SourceOriginalDescription(resource.SourceMetadata), idx.Description)

		// SourceMetadata stores the complete source IndexMeta without additional fields.
		data, err := jsoncodec.Marshal(idx)
		if err != nil {
			return fmt.Errorf("serialize index metadata: %w", err)
		}
		sourceMetadata := make(map[string]any)
		if err := jsoncodec.Unmarshal(data, &sourceMetadata); err != nil {
			return fmt.Errorf("decode index metadata: %w", err)
		}
		resource.SourceMetadata = sourceMetadata

		observedAt := time.Now().UnixMilli()
		if exactCount != nil {
			resource.RowCount = exactCount
			resource.RowCountTime = &observedAt
		}

		discoverStatus := resource.LastDiscoverStatus
		if item.markAfterEnrich {
			discoverStatus = discoverStatusForSourceSchema(existingProperties, props)
			updateDiscoverResultForEnrichStatus(result, discoverStatus)
		}

		resource.LastDiscoverStatus = discoverStatus
		resource.LastDiscoverTime = observedAt
		resource.StatusMessage = ""
		expectedUpdateTime := resource.UpdateTime
		resource.Updater = task.Creator
		resource.UpdateTime = observedAt
		if err := dtw.saveDiscoveredResource(ctx, resource, expectedUpdateTime, exactCount, observedAt); err != nil {
			logger.Errorf("Failed to update metadata for index %s: %v", idx.Name, err)
			return err
		}

		logger.Debugf("Enriched index %s: fields=%d", idx.Name, len(props))
		if current, changed := progress.AdvanceMetadata(); changed {
			message := fmt.Sprintf("resource metadata enriched: %d/%d", progress.metadataProcessed, progress.metadataTotal)
			if err := dtw.updateProgress(ctx, task.ID, current, message); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergeIndexFeatures preserves business features and refreshes native features from the source mapping.
func mergeIndexFeatures(existing, discovered *interfaces.Property) []interfaces.PropertyFeature {
	features := make([]interfaces.PropertyFeature, 0, len(existing.Features)+len(discovered.Features))
	physicalVector := resourcelogic.IsPhysicalIndexVector(existing) && resourcelogic.IsPhysicalIndexVector(discovered)
	for _, feature := range existing.Features {
		vectorBinding := physicalVector && feature.FeatureType == interfaces.PropertyFeatureType_Vector &&
			(feature.RefProperty == "" || feature.RefProperty == existing.Name)
		if feature.IsNative {
			// 旧客户端曾把物理向量字段的模型绑定误标为探查特征。源端多字段仍按新 mapping 刷新。
			_, hasModelBinding := feature.Config["embedding_model"].(string)
			if !vectorBinding || !hasModelBinding || slices.ContainsFunc(discovered.Features, func(native interfaces.PropertyFeature) bool {
				return native.FeatureType == feature.FeatureType && native.FeatureName == feature.FeatureName
			}) {
				continue
			}
			feature.IsNative = false
		}
		if _, copiedDimension := feature.Config["dimension"]; vectorBinding && copiedDimension {
			feature.Config = maps.Clone(feature.Config)
			delete(feature.Config, "dimension")
		}
		features = append(features, feature)
	}
	features = append(features, discovered.Features...)
	if len(features) == 0 {
		return nil
	}
	return features
}

// osSubFieldTypeToFeatureType maps supported OpenSearch multi-field types to VEGA feature types.
func osSubFieldTypeToFeatureType(osType string) string {
	switch osType {
	case "keyword", "constant_keyword":
		return interfaces.PropertyFeatureType_Keyword
	case "text", "match_only_text":
		return interfaces.PropertyFeatureType_Fulltext
	case "knn_vector":
		return interfaces.PropertyFeatureType_Vector
	default:
		return ""
	}
}

// buildSubFieldFeatures converts OpenSearch multi-fields to VEGA property features.
func buildSubFieldFeatures(parentName string, subFields []interfaces.IndexSubFieldMeta) []interfaces.PropertyFeature {
	if len(subFields) == 0 {
		return nil
	}
	features := make([]interfaces.PropertyFeature, 0, len(subFields))
	for _, sub := range subFields {
		featureType := osSubFieldTypeToFeatureType(sub.Type)
		if featureType == "" {
			logger.Warnf("Skip unsupported opensearch sub-field type: parent=%s sub=%s type=%s", parentName, sub.Name, sub.Type)
			continue
		}
		features = append(features, interfaces.PropertyFeature{
			FeatureName: sub.Name,
			DisplayName: sub.Name,
			FeatureType: featureType,
			IsNative:    true,
			Config:      sub.Attributes,
		})
	}
	if len(features) == 0 {
		return nil
	}
	return features
}

// enrichResourceIndexRowCount 采集并保存单个索引的数量。
func (dtw *DiscoverTaskWorker) enrichResourceIndexRowCount(ctx context.Context,
	task *interfaces.DiscoverTask, resource *interfaces.Resource, connector interfaces.IndexConnector,
	meta *interfaces.IndexMeta, result *interfaces.DiscoverResult) error {

	queryCtx, cancel := context.WithTimeout(ctx, resourceCountTimeout)
	count, err := connector.CountRows(queryCtx, meta)
	cancel()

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
