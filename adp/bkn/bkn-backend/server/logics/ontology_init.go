// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package logics

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/model_factory"
)

func Init(ctx context.Context, appSetting *common.AppSetting, vbs interfaces.VegaBackendService) error {
	logger.Info("Init BKN Dataset Start")

	var vectorDim = 768 // default dimension
	var defaultEmbeddingModel string

	mfs := model_factory.NewModelFactoryService(appSetting, MFA)

	// Check if small model is enabled
	if appSetting.ServerSetting.DefaultSmallModelEnabled {
		smallModel, err := mfs.GetDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel err:%v", err)
			return err
		}
		if smallModel == nil {
			logger.Errorf("GetDefaultModel return nil")
			return errors.New("GetDefaultModel return nil")
		}
		vectorDim = smallModel.EmbeddingDim
		defaultEmbeddingModel = smallModel.ModelID
		logger.Infof("Small model enabled, vector dimension: %d", vectorDim)
	}

	// Bootstrap runs as the built-in administrator for the fixed BKN catalog and dataset.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID: interfaces.ADMIN_ACCOUNT_ID, Type: interfaces.ADMIN_ACCOUNT_TYPE,
	})
	catalog, err := vbs.GetCatalogByID(ctx, interfaces.BKN_CATALOG_ID)
	if err != nil {
		logger.Errorf("GetCatalogByID err:%v", err)
		return err
	}

	if catalog == nil {
		// Create catalog
		logger.Infof("Catalog %s not found, creating...", interfaces.BKN_CATALOG_NAME)
		catalog, err = vbs.CreateCatalog(ctx, bknCatalogRequest())
		if err != nil {
			logger.Errorf("CreateCatalog err:%v", err)
			return err
		}
		logger.Infof("Catalog %s created successfully, ID: %s", interfaces.BKN_CATALOG_NAME, catalog.ID)
	} else {
		logger.Infof("Catalog %s found, ID: %s", interfaces.BKN_CATALOG_NAME, catalog.ID)
	}

	// Get dataset
	dataset, err := vbs.GetResourceByID(ctx, interfaces.BKN_DATASET_ID)
	if err != nil {
		logger.Errorf("GetResourceByID err:%v", err)
		return err
	}

	// Get schema definition
	expectedSchema := interfaces.GetBKNConceptSchemaDefinition(vectorDim, appSetting.ServerSetting.DefaultSmallModelEnabled)

	if dataset == nil {
		// Create dataset
		logger.Infof("Dataset %s not found, creating...", interfaces.BKN_DATASET_NAME)

		dataset = bknConceptDatasetRequest(expectedSchema, defaultEmbeddingModel)
		err = vbs.CreateResource(ctx, dataset)
		if err != nil {
			logger.Errorf("CreateResource err:%v", err)
			return err
		}
		logger.Infof("Dataset %s created successfully, ID: %s", interfaces.BKN_DATASET_NAME, interfaces.BKN_DATASET_ID)
	} else {
		logger.Infof("Dataset %s found, ID: %s", interfaces.BKN_DATASET_NAME, dataset.ID)
		if reason := datasetRebuildReason(dataset, expectedSchema, defaultEmbeddingModel); reason != "" {
			logger.Infof("Dataset needs rebuilding (%s), deleting and recreating dataset...", reason)
			// Delete dataset
			err = vbs.DeleteResource(ctx, dataset.ID)
			if err != nil {
				logger.Errorf("DeleteResource err:%v", err)
				return err
			}

			// Create dataset again
			dataset = bknConceptDatasetRequest(expectedSchema, defaultEmbeddingModel)
			err = vbs.CreateResource(ctx, dataset)
			if err != nil {
				logger.Errorf("CreateResource err:%v", err)
				return err
			}
			logger.Infof("Dataset %s recreated successfully, ID: %s", interfaces.BKN_DATASET_NAME, interfaces.BKN_DATASET_ID)
		} else {
			logger.Infof("Dataset definition matches and its index is usable, no need to recreate dataset")
		}
	}

	logger.Info("Init BKN Dataset Success")
	return nil
}

func sameDefaultEmbeddingModel(indexConfig *interfaces.VegaResourceIndexConfig, expectedModelID string) bool {
	if indexConfig == nil {
		return expectedModelID == ""
	}
	return indexConfig.DefaultEmbeddingModel == expectedModelID
}

// bknConceptDatasetRequest builds an independent resource request for the BKN
// concept dataset. A vector schema requires Vega to resolve an embedding model
// at creation time, so propagate the model selected by BKN instead of allowing
// Vega to fall back to its legacy "embedding" model name.
func bknConceptDatasetRequest(schema []*interfaces.Property, defaultEmbeddingModel string) *interfaces.VegaResource {
	request := *interfaces.BKN_CONCEPT_DATASET
	request.SchemaDefinition = schema
	request.IndexConfig = &interfaces.VegaResourceIndexConfig{
		DefaultFulltextAnalyzer: "standard",
		DefaultEmbeddingModel:   defaultEmbeddingModel,
	}
	return &request
}

// bknCatalogRequest builds the create request for the BKN logical namespace catalog.
// Enabled MUST be true: a logical catalog has no connector/connectivity gate, and if
// it is created disabled, BKN search/query fails with VegaBackend.Catalog.IsDisabled
// because bkn-backend never enables it afterward (issue #7).
func bknCatalogRequest() *interfaces.CatalogRequest {
	return &interfaces.CatalogRequest{
		ID:          interfaces.BKN_CATALOG_ID,
		Name:        interfaces.BKN_CATALOG_NAME,
		Description: "BKN的逻辑命名空间",
		Tags:        []string{"BKN", "概念索引"},
		Enabled:     true,
		// Built-in catalogs are visible and operable only by the built-in administrator.
		Builtin: true,
	}
}

// deepCompareSchemas compares two Property arrays deeply
func deepCompareSchemas(schema1, schema2 []*interfaces.Property) bool {
	if len(schema1) != len(schema2) {
		return false
	}

	// Create a map for schema2 for efficient lookup
	schema2Map := make(map[string]*interfaces.Property)
	for _, prop := range schema2 {
		schema2Map[prop.Name] = prop
	}

	// Compare each property in schema1
	for _, prop1 := range schema1 {
		prop2, exists := schema2Map[prop1.Name]
		if !exists {
			return false
		}

		if !compareProperty(prop1, prop2) {
			return false
		}
	}

	return true
}

// compareProperty compares two Property objects
func compareProperty(p1, p2 *interfaces.Property) bool {
	if p1.Name != p2.Name {
		return false
	}
	if p1.Type != p2.Type {
		return false
	}
	if p1.DisplayName != p2.DisplayName {
		return false
	}
	if p1.Description != p2.Description {
		return false
	}

	// Compare Features
	if len(p1.Features) != len(p2.Features) {
		return false
	}

	// Create a map for p2.Features
	features2Map := make(map[string]*interfaces.PropertyFeature)
	for i := range p2.Features {
		features2Map[p2.Features[i].FeatureName] = &p2.Features[i]
	}

	// Compare each feature in p1.Features
	for _, feat1 := range p1.Features {
		feat2, exists := features2Map[feat1.FeatureName]
		if !exists {
			return false
		}

		if !comparePropertyFeature(&feat1, feat2) {
			return false
		}
	}

	return true
}

// comparePropertyFeature compares two PropertyFeature objects
func comparePropertyFeature(f1, f2 *interfaces.PropertyFeature) bool {
	if f1.FeatureName != f2.FeatureName {
		return false
	}
	if f1.FeatureType != f2.FeatureType {
		return false
	}
	if f1.RefProperty != f2.RefProperty {
		return false
	}
	if f1.IsDefault != f2.IsDefault {
		return false
	}
	if f1.IsNative != f2.IsNative {
		return false
	}

	config1, config2 := f1.Config, f2.Config
	if f1.FeatureType == interfaces.FieldFeatureType_Vector {
		// BKN used to send a method that Vega ignored when building the concept index.
		config1, config2 = maps.Clone(config1), maps.Clone(config2)
		delete(config1, "method")
		delete(config2, "method")
	}
	if len(config1) != len(config2) {
		return false
	}
	for k, v1 := range config1 {
		v2, exists := config2[k]
		if !exists {
			return false
		}
		// Simple comparison - for complex types, may need deeper comparison
		if fmt.Sprintf("%v", v1) != fmt.Sprintf("%v", v2) {
			return false
		}
	}

	return true
}

// datasetRebuildReason says why an adopted concept dataset cannot be used as it stands, or "" when
// it can.
//
// The schema and embedding model comparisons are the historical ones: vega interprets
// DefaultEmbeddingModel as a model ID, so a stored model name has to force a rebuild even when the
// schema is unchanged.
//
// The two index checks are the ones that were missing. A dataset row can outlive the index behind
// it: vega clears the managed index name and marks it unavailable whenever a schema update is
// classified as build-related. The row then still matches on schema and model, so adoption used to
// accept it and every concept write afterwards failed with 400 "dataset resource has no available
// local index" — permanently, because nothing here questioned the row again. Recovery meant a human
// deleting the resource by hand, which first meant knowing this mechanism exists.
func datasetRebuildReason(dataset *interfaces.VegaResource, expectedSchema []*interfaces.Property,
	defaultEmbeddingModel string) string {
	if dataset == nil {
		return "resource is missing"
	}
	if strings.TrimSpace(dataset.LocalIndexName) == "" {
		return "dataset has no managed index"
	}
	if dataset.LocalIndexStatus == interfaces.ResourceLocalIndexStatusUnavailable {
		return "managed index is unavailable"
	}
	// "stale" is deliberately not a reason. It means the index exists and no longer matches a
	// build-relevant change — vega keeps the index name, and the write path only requires a name,
	// so documents still land. Rebuilding would delete every concept document to fix an index that
	// is merely behind, which is the opposite of what this function is for. It does cost retrieval:
	// VegaResourceIndexCaps reports no capabilities while a resource is stale, so the ranking
	// degrades until the index is rebuilt through vega's own path. That is a narrower loss than
	// deleting the data, and it is vega's maintenance concern rather than something to repair by
	// dropping the resource here.
	if !deepCompareSchemas(expectedSchema, dataset.SchemaDefinition) {
		return "schema changed"
	}
	if !sameDefaultEmbeddingModel(dataset.IndexConfig, defaultEmbeddingModel) {
		return "embedding model changed"
	}
	return ""
}
