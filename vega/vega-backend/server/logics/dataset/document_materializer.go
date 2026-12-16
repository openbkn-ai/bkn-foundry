// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package dataset

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/query/query_error"
)

type pendingEmbedding struct {
	modelID   string
	field     string
	text      string
	dimension int
}

func (ds *datasetService) materializeDocument(ctx context.Context, res *interfaces.Resource, document map[string]any) (map[string]any, error) {
	documents, err := ds.materializeDocuments(ctx, res, []map[string]any{document})
	if err != nil {
		return nil, err
	}
	return documents[0].Document, nil
}

func prepareDocument(ctx context.Context, res *interfaces.Resource, document map[string]any) (map[string]any, []pendingEmbedding, error) {
	encoded, err := local_index.EncodeDecimalDocument(res, document)
	if err != nil {
		return nil, nil, query_error.DecimalIndexHTTPError(ctx, err)
	}
	result := encoded
	delete(result, interfaces.FieldID)

	pending := []pendingEmbedding{}

	for _, prop := range res.SchemaDefinition {
		// Persisted schemas never contain nil properties. Keep this guard for
		// internal callers that construct Resource values directly.
		if prop == nil {
			continue
		}
		for _, feature := range prop.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector {
				continue
			}
			dimension, err := vectorFeatureDimension(feature.Config, prop.Name)
			if err != nil {
				return nil, nil, invalidDocumentError(ctx, err.Error())
			}
			if prop.Type == interfaces.DataType_Vector {
				if value, exists := result[prop.Name]; exists {
					if err := validateVector(value, dimension, prop.Name); err != nil {
						return nil, nil, invalidDocumentError(ctx, err.Error())
					}
				}
				continue
			}
			outputField, generated := derivedVectorField(prop, feature)
			if !generated {
				continue
			}
			if value, exists := result[outputField]; exists {
				// An explicit vector wins over inference, but validate it before it
				// reaches OpenSearch.
				if err := validateVector(value, dimension, outputField); err != nil {
					return nil, nil, invalidDocumentError(ctx, err.Error())
				}
				continue
			}
			if text, ok := result[prop.Name].(string); ok && strings.TrimSpace(text) != "" {
				modelID, _ := feature.Config["embedding_model"].(string)
				if modelID == "" {
					if res.IndexConfig != nil {
						modelID = res.IndexConfig.DefaultEmbeddingModel
					}
				}
				pending = append(pending, pendingEmbedding{modelID: modelID, field: outputField, text: text, dimension: dimension})
			}
		}
	}

	return result, pending, nil
}

func writableDocumentFields(res *interfaces.Resource) map[string]struct{} {
	fields := make(map[string]struct{}, len(res.SchemaDefinition)+1)
	fields[interfaces.FieldID] = struct{}{}
	for _, prop := range res.SchemaDefinition {
		if prop == nil || prop.Name == interfaces.FieldVector && !res.Builtin {
			continue
		}
		fields[prop.Name] = struct{}{}
		for _, feature := range prop.Features {
			if name, generated := derivedVectorField(prop, feature); generated {
				fields[name] = struct{}{}
			}
		}
	}
	return fields
}

func derivedVectorField(prop *interfaces.Property, feature interfaces.PropertyFeature) (string, bool) {
	if feature.FeatureType != interfaces.PropertyFeatureType_Vector || feature.RefProperty != "" {
		return "", false
	}
	if prop.Type == interfaces.DataType_String || prop.Type == interfaces.DataType_Text {
		return local_index.VectorFieldName(prop.Name), true
	}
	return "", false
}

// materializeDocuments 按模型聚合推理，任一文档失败即整体返回错误。
func (ds *datasetService) materializeDocuments(ctx context.Context,
	res *interfaces.Resource, documents []map[string]any) ([]interfaces.DocumentWrite, error) {
	results := make([]interfaces.DocumentWrite, len(documents))
	if len(documents) == 0 {
		return results, nil
	}
	if res == nil || strings.TrimSpace(res.LocalIndexName) == "" {
		return nil, invalidDocumentError(ctx, "dataset resource has no available local index")
	}
	writableFields := writableDocumentFields(res)
	type embeddingTarget struct {
		document int
		pendingEmbedding
	}
	pending := map[string][]embeddingTarget{}
	modelOrder := []string{}
	for i, document := range documents {
		if document == nil {
			return nil, invalidDocumentError(ctx, "document is required")
		}
		if value, exists := document[interfaces.FieldID]; exists {
			id, ok := value.(string)
			if !ok || strings.TrimSpace(id) == "" || len(id) > 512 || !utf8.ValidString(id) {
				return nil, invalidDocumentError(ctx, "document id must be a non-blank valid UTF-8 string of at most 512 bytes")
			}
		}
		for name := range document {
			if _, allowed := writableFields[name]; !allowed {
				return nil, invalidDocumentError(ctx, fmt.Sprintf("field %q is not declared as a writable field in the dataset schema", name)).
					WithMetadata(map[string]any{"FieldName": name})
			}
		}
		result, requests, err := prepareDocument(ctx, res, document)
		if err != nil {
			return nil, err
		}
		id, _ := document[interfaces.FieldID].(string)
		results[i] = interfaces.DocumentWrite{ID: id, Document: result}

		for _, request := range requests {
			if _, exists := pending[request.modelID]; !exists {
				modelOrder = append(modelOrder, request.modelID)
			}
			pending[request.modelID] = append(pending[request.modelID], embeddingTarget{i, request})
		}
	}
	for _, modelID := range modelOrder {
		requests := pending[modelID]
		model, err := ds.mfs.GetModelByID(ctx, modelID)
		if err != nil {
			return nil, fmt.Errorf("get embedding model %q: %w", modelID, err)
		}
		// 模型调用单独限制批量大小，不随 HTTP 文档数无限增长。
		const embeddingBatchSize = 128
		for start := 0; start < len(requests); start += embeddingBatchSize {
			end := min(start+embeddingBatchSize, len(requests))
			chunk := requests[start:end]
			words := make([]string, len(chunk))
			for i, request := range chunk {
				words[i] = request.text
			}
			vectors, err := ds.mfs.GetVector(ctx, model, words)
			if err == nil && len(vectors) != len(chunk) {
				err = fmt.Errorf("returned %d vectors for %d fields", len(vectors), len(chunk))
			}
			if err != nil {
				return nil, fmt.Errorf("generate embeddings for model %q: %w", modelID, err)
			}
			for i, vector := range vectors {
				request := chunk[i]
				if vector == nil {
					return nil, fmt.Errorf("embedding model %q returned an empty vector", modelID)
				}
				if err := validateVector(vector.Vector, request.dimension, request.field); err != nil {
					return nil, fmt.Errorf("embedding model %q returned invalid vector: %w", modelID, err)
				}
				results[request.document].Document[request.field] = vector.Vector
			}
		}
	}
	return results, nil
}

// vectorFeatureDimension validates persisted schema data before it controls
// document processing. Legacy rows may predate the dimension field entirely.
func vectorFeatureDimension(config map[string]any, field string) (int, error) {
	value, ok := config["dimension"]
	if !ok {
		return 0, fmt.Errorf("vector feature for field %q has no valid dimension", field)
	}
	dimension, ok := common.NumberAsInt64(value)
	if !ok || dimension <= 0 || int64(int(dimension)) != dimension {
		return 0, fmt.Errorf("vector feature for field %q has no valid dimension", field)
	}
	return int(dimension), nil
}

// validateVector protects OpenSearch from invalid caller input or an invalid
// model-service response. The expected dimension itself is already guaranteed
// by the persisted Resource schema.
func validateVector(value any, dimension int, field string) error {
	vector, ok := value.([]float32)
	if !ok {
		values, ok := value.([]any)
		if !ok {
			return fmt.Errorf("vector field %q must be an array", field)
		}
		vector = make([]float32, len(values))
		for i, value := range values {
			number, ok := vectorElementNumber(value)
			if !ok {
				return fmt.Errorf("vector field %q contains a non-numeric value", field)
			}
			if math.IsNaN(number) || math.IsInf(number, 0) {
				return fmt.Errorf("vector field %q contains a non-finite number", field)
			}
			vector[i] = float32(number)
		}
	}
	if len(vector) != dimension {
		return fmt.Errorf("vector field %q has dimension %d, expected %d", field, len(vector), dimension)
	}
	for _, number := range vector {
		if math.IsNaN(float64(number)) || math.IsInf(float64(number), 0) {
			return fmt.Errorf("vector field %q contains a non-finite number", field)
		}
	}
	return nil
}

// vectorElementNumber accepts values produced by precise JSON decoding and by
// internal callers before they are converted to the local index representation.
func vectorElementNumber(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case float32:
		return float64(number), true
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	case int:
		return float64(number), true
	case int8:
		return float64(number), true
	case int16:
		return float64(number), true
	case int32:
		return float64(number), true
	case int64:
		return float64(number), true
	case uint:
		return float64(number), true
	case uint8:
		return float64(number), true
	case uint16:
		return float64(number), true
	case uint32:
		return float64(number), true
	case uint64:
		return float64(number), true
	default:
		return 0, false
	}
}

func invalidDocumentError(ctx context.Context, details string) *httperrors.HTTPError {
	return httperrors.NewHTTPError(ctx, 400, verrors.VegaBackend_InvalidParameter_RequestBody).WithErrorDetails(details)
}
