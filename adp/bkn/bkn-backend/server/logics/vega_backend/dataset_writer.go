// Copyright openbkn.ai

package vega_backend

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

const ImportDatasetWriteConcurrency = 4

type datasetWriteExecutorKey struct{}

var conceptDatasetTimestampFields = [...]string{"create_time", "update_time"}

// NewDatasetDocument builds a Vega concept document from a BKN model.
func NewDatasetDocument(id string, value any) (interfaces.DatasetDocument, error) {
	body, err := jsoncodec.Marshal(value)
	if err != nil {
		return interfaces.DatasetDocument{}, err
	}
	var document map[string]any
	if err := jsoncodec.Unmarshal(body, &document); err != nil {
		return interfaces.DatasetDocument{}, err
	}
	if err := formatConceptDatasetTimestamps(document); err != nil {
		return interfaces.DatasetDocument{}, err
	}
	document["_id"] = id
	return interfaces.DatasetDocument{ID: id, Document: document}, nil
}

// formatConceptDatasetTimestamps formats the model's millisecond timestamps in the deployment time zone.
func formatConceptDatasetTimestamps(document map[string]any) error {
	location, err := time.LoadLocation(strings.TrimSpace(os.Getenv("TZ")))
	if err != nil {
		return fmt.Errorf("load deployment time zone: %w", err)
	}
	for _, field := range conceptDatasetTimestampFields {
		value := document[field]
		if value == nil {
			continue
		}
		number, _ := value.(json.Number)
		millis, err := number.Int64()
		if err != nil {
			return fmt.Errorf("concept dataset field %q must be integer epoch milliseconds", field)
		}
		instant := time.UnixMilli(millis).In(location)
		year, utcYear := instant.Year(), instant.UTC().Year()
		if year < 1 || year > 9999 || utcYear < 1 || utcYear > 9999 {
			return fmt.Errorf("concept dataset field %q is outside the RFC3339 year range", field)
		}
		document[field] = instant.Format(time.RFC3339Nano)
	}
	return nil
}

// WithDatasetWriteConcurrency enables bounded writes for a batch. Import
// stages run sequentially, so no cross-stage semaphore is necessary.
func WithDatasetWriteConcurrency(ctx context.Context, concurrency int) context.Context {
	if concurrency < 1 {
		concurrency = 1
	}
	return context.WithValue(ctx, datasetWriteExecutorKey{}, concurrency)
}
