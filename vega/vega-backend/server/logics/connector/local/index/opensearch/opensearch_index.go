// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"bytes"
	"context"
	"fmt"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// Create index
func (c *OpenSearchConnector) CreateIndex(ctx context.Context, indexName string, properties map[string]any, mappingMeta map[string]string, strictMapping bool) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	exist, err := c.indexExist(ctx, indexName)
	if err != nil {
		return err
	}
	// index exist
	if exist {
		return fmt.Errorf("index %s already exist", indexName)
	}

	mappings := map[string]any{
		"properties": properties,
	}
	if strictMapping {
		mappings["dynamic"] = "strict"
	}
	if len(mappingMeta) > 0 {
		mappings["_meta"] = mappingMeta
	}

	indexSettings := map[string]any{
		"knn": true,
	}

	settings := map[string]any{
		"index": indexSettings,
	}

	config := map[string]any{
		"settings": settings,
		"mappings": mappings,
	}

	data, err := jsoncodec.Marshal(config)
	if err != nil {
		return err
	}
	createReq := opensearchapi.IndicesCreateReq{
		Index:      indexName,
		BodyReader: bytes.NewReader(data),
	}

	_, err = c.client.Indices.Create(ctx, createReq)
	return err
}

// Update index.
func (c *OpenSearchConnector) UpdateIndex(ctx context.Context, indexName string, properties map[string]any) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	exist, err := c.indexExist(ctx, indexName)
	if err != nil {
		return err
	}
	// index not exist
	if !exist {
		return fmt.Errorf("index %s not exist", indexName)
	}
	// Build the properties mapping
	mappings := map[string]any{
		"properties": properties,
	}

	// Build a JSON string
	data, err := jsoncodec.Marshal(mappings)
	if err != nil {
		return err
	}
	updateReq := opensearchapi.IndicesPutMappingReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(data),
	}
	_, err = c.client.Indices.PutMapping(ctx, &updateReq)
	return err
}

// Delete a Dataset.
func (c *OpenSearchConnector) DeleteIndex(ctx context.Context, indexName string) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	exist, err := c.CheckIndexExist(ctx, indexName)
	if err != nil {
		return err
	}
	// index not exist
	if !exist {
		return nil
	}

	deleteReq := opensearchapi.IndicesDeleteReq{
		Indices: []string{indexName},
	}

	_, err = c.client.Indices.Delete(ctx, &deleteReq)
	return err
}

// Check Index Exist
func (c *OpenSearchConnector) CheckIndexExist(ctx context.Context, indexName string) (bool, error) {
	if err := c.Connect(ctx); err != nil {
		return false, err
	}

	return c.indexExist(ctx, indexName)
}

// index exist
func (c *OpenSearchConnector) indexExist(ctx context.Context, indexName string) (bool, error) {
	existsReq := opensearchapi.IndicesExistsReq{
		Indices: []string{indexName},
	}

	existsResp, err := c.client.Indices.Exists(ctx, &existsReq)
	if existsResp == nil {
		return false, err
	}

	return existsResp.StatusCode == 200, nil
}
