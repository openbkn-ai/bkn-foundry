// Copyright openbkn.ai

package vega_backend

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

const ImportDatasetWriteConcurrency = 4

type datasetWriteExecutorKey struct{}

// NewDatasetDocument retains the established map payload sent to Vega.
func NewDatasetDocument(id string, value any) (interfaces.DatasetDocument, error) {
	body, err := jsoncodec.Marshal(value)
	if err != nil {
		return interfaces.DatasetDocument{}, err
	}
	var document map[string]any
	if err := jsoncodec.Unmarshal(body, &document); err != nil {
		return interfaces.DatasetDocument{}, err
	}
	document["_id"] = id
	return interfaces.DatasetDocument{ID: id, Document: document}, nil
}

// WithDatasetWriteConcurrency enables bounded writes for a batch. Import
// stages run sequentially, so no cross-stage semaphore is necessary.
func WithDatasetWriteConcurrency(ctx context.Context, concurrency int) context.Context {
	if concurrency < 1 {
		concurrency = 1
	}
	return context.WithValue(ctx, datasetWriteExecutorKey{}, concurrency)
}
