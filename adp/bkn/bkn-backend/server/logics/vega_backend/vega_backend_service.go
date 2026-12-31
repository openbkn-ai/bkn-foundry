// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package vega_backend

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

var (
	vbServiceOnce     sync.Once
	vbServiceInstance interfaces.VegaBackendService
)

type vegaBackendService struct {
	appSetting *common.AppSetting
	vba        interfaces.VegaBackendAccess
}

// NewVegaBackendService creates the vega-backend service used by BKN business logic.
func NewVegaBackendService(appSetting *common.AppSetting, vba interfaces.VegaBackendAccess) interfaces.VegaBackendService {
	vbServiceOnce.Do(func() {
		vbServiceInstance = &vegaBackendService{
			appSetting: appSetting,
			vba:        vba,
		}
	})
	return vbServiceInstance
}

func (vbs *vegaBackendService) GetCatalogByID(ctx context.Context, id string) (*interfaces.Catalog, error) {
	return vbs.vba.GetCatalogByID(ctx, id)
}

func (vbs *vegaBackendService) CreateCatalog(ctx context.Context, req *interfaces.CatalogRequest) (*interfaces.Catalog, error) {
	return vbs.vba.CreateCatalog(ctx, req)
}

func (vbs *vegaBackendService) ListLogicalCatalogs(ctx context.Context) ([]*interfaces.Catalog, error) {
	return vbs.vba.ListLogicalCatalogs(ctx)
}

func (vbs *vegaBackendService) DeleteCatalog(ctx context.Context, id string) error {
	return vbs.vba.DeleteCatalog(ctx, id)
}

func (vbs *vegaBackendService) ListDatasets(ctx context.Context) ([]*interfaces.VegaResource, error) {
	return vbs.vba.ListDatasets(ctx)
}

func (vbs *vegaBackendService) GetResourceByID(ctx context.Context, id string) (*interfaces.VegaResource, error) {
	return vbs.vba.GetResourceByID(ctx, id)
}

func (vbs *vegaBackendService) GetResourcesByIDs(ctx context.Context, ids []string, isProxyReq bool) ([]*interfaces.VegaResource, error) {
	return vbs.vba.GetResourcesByIDs(ctx, ids, isProxyReq)
}

func (vbs *vegaBackendService) GetResourceSchema(ctx context.Context, id, operation string, isProxyReq bool) (*interfaces.VegaResource, error) {
	return vbs.vba.GetResourceSchema(ctx, id, operation, isProxyReq)
}

func (vbs *vegaBackendService) HasResourceNamed(ctx context.Context, catalogID, name string) (bool, error) {
	return vbs.vba.HasResourceNamed(ctx, catalogID, name)
}

func (vbs *vegaBackendService) CreateResource(ctx context.Context, req *interfaces.VegaResource) error {
	return vbs.vba.CreateResource(ctx, req)
}

func (vbs *vegaBackendService) DeleteResource(ctx context.Context, id string) error {
	return vbs.vba.DeleteResource(ctx, id)
}

func (vbs *vegaBackendService) QueryResourceData(ctx context.Context, resourceID string, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	return vbs.vba.QueryResourceData(ctx, resourceID, params, false)
}

// QueryConceptDatasetData reads the BKN concept index using its system proxy.
func (vbs *vegaBackendService) QueryConceptDatasetData(ctx context.Context, params *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
	response, err := vbs.vba.QueryResourceData(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, params, true)
	if err != nil || response == nil {
		return response, err
	}
	// Vega serializes date fields as RFC3339. BKN concept models use integer milliseconds.
	for _, entry := range response.Entries {
		for _, field := range conceptDatasetTimestampFields {
			value := entry[field]
			if value == nil {
				continue
			}
			text, _ := value.(string)
			instant, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				return nil, fmt.Errorf("concept dataset field %q must be an RFC3339 string", field)
			}
			entry[field] = instant.UnixMilli()
		}
	}
	return response, nil
}

func (vbs *vegaBackendService) WriteDatasetDocument(ctx context.Context, datasetID string, document interfaces.DatasetDocument) error {
	return vbs.vba.WriteDatasetDocument(ctx, datasetID, document.ID, document.Document, false)
}

// WriteConceptDatasetDocument writes one document to the BKN concept index using its system proxy.
func (vbs *vegaBackendService) WriteConceptDatasetDocument(ctx context.Context, document interfaces.DatasetDocument) error {
	return vbs.vba.WriteDatasetDocument(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, document.ID, document.Document, true)
}

func (vbs *vegaBackendService) DeleteDatasetDocumentByID(ctx context.Context, datasetID, docID string) error {
	return vbs.vba.DeleteDatasetDocumentByID(ctx, datasetID, docID, false)
}

func (vbs *vegaBackendService) DeleteDatasetDocumentsByQuery(ctx context.Context, datasetID string, filterCondition map[string]any) error {
	return vbs.vba.DeleteDatasetDocumentsByQuery(ctx, datasetID, filterCondition, false)
}

// WriteDatasetDocuments writes a batch under the caller's identity.
func (vbs *vegaBackendService) WriteDatasetDocuments(ctx context.Context, datasetID string, documents []interfaces.DatasetDocument) error {
	return vbs.writeDatasetDocuments(ctx, datasetID, documents, false)
}

// WriteConceptDatasetDocuments writes a batch to the BKN concept index using its system proxy.
func (vbs *vegaBackendService) WriteConceptDatasetDocuments(ctx context.Context, documents []interfaces.DatasetDocument) error {
	return vbs.writeDatasetDocuments(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, documents, true)
}

// DeleteConceptDatasetDocumentByID deletes a BKN concept index document using its system proxy.
func (vbs *vegaBackendService) DeleteConceptDatasetDocumentByID(ctx context.Context, docID string) error {
	return vbs.vba.DeleteDatasetDocumentByID(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, docID, true)
}

// DeleteConceptDatasetDocumentsByIDs deletes a batch of BKN concept documents using its system proxy.
func (vbs *vegaBackendService) DeleteConceptDatasetDocumentsByIDs(ctx context.Context, docIDs []string) error {
	return vbs.vba.DeleteDatasetDocumentsByIDs(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, docIDs, true)
}

// DeleteConceptDatasetDocumentsByQuery deletes matching BKN concept index documents using its system proxy.
func (vbs *vegaBackendService) DeleteConceptDatasetDocumentsByQuery(ctx context.Context, filterCondition map[string]any) error {
	return vbs.vba.DeleteDatasetDocumentsByQuery(interfaces.WithConceptDatasetProxy(ctx), interfaces.BKN_DATASET_ID, filterCondition, true)
}

func (vbs *vegaBackendService) writeDatasetDocuments(ctx context.Context,
	datasetID string, documents []interfaces.DatasetDocument, isProxyReq bool) error {
	if len(documents) == 0 {
		return nil
	}
	concurrency, concurrent := ctx.Value(datasetWriteExecutorKey{}).(int)
	if !concurrent || len(documents) == 1 {
		for _, document := range documents {
			TrackDatasetWriteAttempt(ctx, datasetID, document.ID)
			if err := vbs.vba.WriteDatasetDocument(ctx, datasetID, document.ID, document.Document, isProxyReq); err != nil {
				return err
			}
		}
		return nil
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan interfaces.DatasetDocument)
	workerCount := min(concurrency, len(documents))
	var workers sync.WaitGroup
	var firstError error
	var errorOnce sync.Once
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for document := range jobs {
				TrackDatasetWriteAttempt(ctx, datasetID, document.ID)
				err := vbs.vba.WriteDatasetDocument(workerCtx, datasetID, document.ID, document.Document, isProxyReq)
				if err != nil {
					errorOnce.Do(func() {
						firstError = err
						cancel()
					})
					return
				}
			}
		}()
	}

dispatch:
	for _, document := range documents {
		select {
		case jobs <- document:
		case <-workerCtx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	if firstError != nil {
		return firstError
	}
	return ctx.Err()
}
