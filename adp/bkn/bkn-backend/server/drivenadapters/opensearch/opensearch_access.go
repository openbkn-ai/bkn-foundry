// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
	attr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

var (
	osAccessOnce sync.Once
	osAccess     interfaces.OpenSearchAccess
	//osAddress    string
)

type openSearchAccess struct {
	appSetting *common.AppSetting
	client     *opensearchapi.Client
}

func NewOpenSearchAccess(appSetting *common.AppSetting) interfaces.OpenSearchAccess {
	osAccessOnce.Do(func() {
		osAccess = &openSearchAccess{
			appSetting: appSetting,
			client:     rest.NewOpenSearchClient(appSetting.OpenSearchSetting),
		}
	})

	return osAccess
}

func (o *openSearchAccess) PutIndexTemplate(ctx context.Context, indexTemplateName string, body any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "PutIndexTemplate")
	defer span.End()

	span.SetAttributes(attr.Key("index_template_name").String(indexTemplateName))

	// Encode body as JSON bytes.
	bodyBytes, err := jsoncodec.Marshal(body)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal index template body failed")
		return fmt.Errorf("failed to marshal index template body: %w", err)
	}

	// Create the index-template request.
	req := opensearchapi.IndicesPutIndexTemplateReq{
		Name:       indexTemplateName,
		BodyReader: bytes.NewBuffer(bodyBytes),
	}

	// Execute the index-template request.
	_, err = o.client.Indices.PutIndexTemplate(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, "Put index template failed")
		return fmt.Errorf("failed to put index template %s: %w", indexTemplateName, err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// CreateIndex creates an index with the specified name and configuration.
// It creates an OpenSearch index from the provided index name and body configuration.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Name of the index to create.
//   - body: Index configuration, including settings and mappings.
//
// Returns nil on success or the underlying error on failure.
func (o *openSearchAccess) CreateIndex(ctx context.Context, indexName string, body any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CreateIndex")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode body as JSON bytes.
	bodyBytes, err := jsoncodec.Marshal(body)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal index body failed")
		return fmt.Errorf("failed to marshal index body: %w", err)
	}

	// Create the index request.
	req := opensearchapi.IndicesCreateReq{
		Index:      indexName,
		BodyReader: bytes.NewBuffer(bodyBytes),
	}

	// Execute the index request.
	_, err = o.client.Indices.Create(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, "Create index failed")
		return fmt.Errorf("failed to create index %s: %w", indexName, err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// IndexExists checks whether the specified index exists.
// It checks whether the index already exists in OpenSearch.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Name of the index to check.
//
// Returns true when the index exists, false when it does not, or false with an error on failure.
// Example:
//
//	exists, err := client.IndexExists(ctx, "my-index")
//	if err != nil {
//	    // Handle the error.
//	}
//	if exists {
//	    // The index exists; creation can be skipped.
//	} else {
//	    // The index does not exist and must be created.
//	}
func (o *openSearchAccess) IndexExists(ctx context.Context, indexName string) (bool, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "IndexExists")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Create the index-existence request.
	req := opensearchapi.IndicesExistsReq{
		Indices: []string{indexName},
	}

	// Execute the request.
	res, err := o.client.Indices.Exists(ctx, &req)
	if res == nil {
		span.SetStatus(codes.Error, "Check index existence failed")
		return false, fmt.Errorf("failed to check index existence: %w", err)
	}

	// Determine index existence from the response status code.
	// 200 - index exists.
	// 404 - index does not exist.
	// Other status codes - error.
	switch res.StatusCode {
	case http.StatusOK:
		span.SetStatus(codes.Ok, "")
		return true, nil
	case http.StatusNotFound:
		span.SetStatus(codes.Ok, "")
		return false, nil
	default:
		span.SetStatus(codes.Error, "Check index existence response error")
		return false, fmt.Errorf("check index existence failed: %s, %s", res.Status(), res.String())
	}
}

func (o *openSearchAccess) DeleteIndex(ctx context.Context, indexName string) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteIndex")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Create the delete-index request.
	req := opensearchapi.IndicesDeleteReq{
		Indices: []string{indexName},
	}

	// Execute the delete-index request.
	_, err := o.client.Indices.Delete(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Delete index failed")
		return fmt.Errorf("failed to delete index %s: %w", indexName, err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// InsertData writes data to an index with the specified document ID.
// It inserts one document into the specified OpenSearch index.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Target index name.
//   - id: Unique document identifier.
//   - data: Document data to insert; any serializable struct or map.
//
// Returns nil on success or the underlying error on failure.
// The index is refreshed after insertion so data is immediately searchable.
func (o *openSearchAccess) InsertData(ctx context.Context, indexName string, docID string, data any) error {

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "InsertData")
	defer span.End()

	span.SetAttributes(
		attr.Key("index_name").String(indexName),
		attr.Key("doc_id").String(docID))

	// Encode data as JSON.
	jsonData, err := jsoncodec.Marshal(data)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal data failed")
		return fmt.Errorf("failed to marshal data: %w", err)
	}

	// Create the index request with the document ID.
	req := opensearchapi.IndexReq{
		Index:  indexName,
		ID:     docID,
		Body:   bytes.NewReader(jsonData),
		Params: &opensearchapi.IndexParams{Refresh: "true"},
	}

	// Execute the request.
	_, err = o.client.Doc.Index(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, "Insert data failed")
		return fmt.Errorf("failed to insert data with ID: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// BulkInsertData writes data to an index in batches.
// It efficiently inserts multiple documents into the specified OpenSearch index.
// The bulk API significantly improves large-volume insertion throughput over individual inserts.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Target index name.
//   - dataList: Document data list; every item must contain an "id" field as its document ID.
//
// Returns nil on success or the underlying error on failure.
// The index is refreshed after insertion so data is immediately searchable.
// Performance: keep each bulk insertion within a reasonable document count, such as 1000-5000.
// Example:
//
//	dataList := []any{
//	  map[string]any{"id": "doc1", "title": "document 1"},
//	  map[string]any{"id": "doc2", "title": "document 2"},
//	}
func (o *openSearchAccess) BulkInsertData(ctx context.Context, indexName string, dataList []any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "BulkInsertData")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	if len(dataList) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	var buf bytes.Buffer

	for _, data := range dataList {
		// Prepare metadata.
		meta := map[string]any{
			"index": map[string]any{
				"_index": indexName,
				"_id":    data.(map[string]any)[interfaces.OBJECT_ID],
			},
		}

		// Write the metadata line.
		metaJSON, err := jsoncodec.Marshal(meta)
		if err != nil {
			span.SetStatus(codes.Error, "Marshal bulk metadata failed")
			return fmt.Errorf("failed to marshal bulk metadata: %w", err)
		}
		buf.Write(metaJSON)
		buf.WriteByte('\n')

		// Write the data line.
		dataJSON, err := jsoncodec.Marshal(data)
		if err != nil {
			span.SetStatus(codes.Error, "Marshal bulk data failed")
			return fmt.Errorf("failed to marshal bulk data: %w", err)
		}
		buf.Write(dataJSON)
		buf.WriteByte('\n')
	}

	// Create the bulk request.
	req := opensearchapi.BulkReq{
		Body:   &buf,
		Params: &opensearchapi.BulkParams{Refresh: "true"},
	}

	// Execute the request.
	_, err := o.client.Bulk(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, "Bulk insert data failed")
		return fmt.Errorf("failed to bulk insert data: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// SearchData searches data in the specified index.
// It searches the specified index using the provided query.
// It supports complex query DSL, including full-text search, filters, and aggregations.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Name of the index to search.
//   - query: Query condition in any valid OpenSearch query-DSL structure.
//
// Returns complete documents in a result list or an error on failure.
// Example:
//
//	query := map[string]any{
//	  "query": map[string]any{
//	    "match": map[string]any{"title": "search keyword"},
//	  },
//	}
func (o *openSearchAccess) SearchData(ctx context.Context, indexName string, query any) ([]interfaces.Hit, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "SearchData")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode the query as JSON.
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal query failed")
		return nil, fmt.Errorf("failed to marshal query: %w", err)
	}
	logger.Debug(string(queryJSON))

	// Create the search request.
	req := opensearchapi.SearchReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(queryJSON),
	}

	// Execute the request.
	res, err := o.client.Search(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Search data failed")
		return nil, fmt.Errorf("failed to search data: %w", err)
	}
	var searchResult struct {
		Hits struct {
			Hits []struct {
				Source map[string]any `json:"_source"`
				Sort   []any          `json:"sort"`
				Score  float64        `json:"_score"`
			} `json:"hits"`
		} `json:"hits"`
	}

	if err := json.NewDecoder(res.RawBody()).Decode(&searchResult); err != nil {
		span.SetStatus(codes.Error, "Decode search response failed")
		return nil, fmt.Errorf("failed to decode search response: %w", err)
	}

	// Extract search results.
	results := make([]interfaces.Hit, 0, len(searchResult.Hits.Hits))
	for _, hit := range searchResult.Hits.Hits {
		results = append(results, hit)
	}

	span.SetStatus(codes.Ok, "")
	return results, nil
}

// DeleteData deletes one document from the specified index.
// It deletes one document from the specified index by document ID.
// A missing document (404) is not treated as an error.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Target index name.
//   - id: Document ID to delete.
//
// Returns nil on success or the underlying error on failure.
// The index is refreshed after deletion so the result is immediately visible.
func (o *openSearchAccess) DeleteData(ctx context.Context, indexName string, docID string) error {

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteData")
	defer span.End()

	span.SetAttributes(
		attr.Key("index_name").String(indexName),
		attr.Key("doc_id").String(docID))

	req := opensearchapi.DeleteReq{
		Index:  indexName,
		ID:     docID,
		Params: &opensearchapi.DeleteParams{Refresh: "true"},
	}

	res, err := o.client.Doc.Delete(ctx, req)
	if err != nil {
		if raw := res.Inspect().Response; raw != nil && raw.StatusCode == http.StatusNotFound {
			return nil
		}
		span.SetStatus(codes.Error, "Delete data failed")
		return fmt.Errorf("failed to delete data %s from index %s: %w", docID, indexName, err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// BulkDeleteData deletes data from an index in batches.
// It efficiently deletes multiple documents from the specified index.
// The bulk API significantly improves large-volume deletion throughput.
// Parameters:
//   - ctx: Context that controls the request lifecycle.
//   - indexName: Target index name.
//   - idList: List of document IDs to delete.
//
// Returns nil on success or the underlying error on failure.
// The index is refreshed after deletion so the result is immediately visible.
// Performance: keep each bulk deletion within a reasonable document count, such as 1000-5000.
// Fault tolerance: a missing document for one ID does not affect deletion of other documents.
func (o *openSearchAccess) BulkDeleteData(ctx context.Context, indexName string, docIDs []string) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "BulkDeleteData")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	if len(docIDs) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil // Return immediately for an empty list to avoid an unnecessary network request.
	}

	var buf bytes.Buffer

	// Build the bulk-delete request, with delete metadata on each line.
	for _, docID := range docIDs {
		// Create delete-operation metadata.
		action := map[string]any{
			"delete": map[string]any{
				"_index": indexName,
				"_id":    docID,
			},
		}

		// Write the operation metadata line.
		actionBytes, err := jsoncodec.Marshal(action)
		if err != nil {
			span.SetStatus(codes.Error, "Marshal delete action failed")
			return fmt.Errorf("failed to marshal delete action: %w", err)
		}
		buf.Write(actionBytes)
		buf.WriteByte('\n')
	}

	// Create the bulk request and refresh immediately so deletions are visible.
	req := opensearchapi.BulkReq{
		Body:   &buf,
		Params: &opensearchapi.BulkParams{Refresh: "true"},
	}

	// Execute the bulk-delete request.
	// BulkDeleteData reports request-level failures.
	_, err := o.client.Bulk(ctx, req)
	if _, partial := errors.AsType[*opensearchapi.PartialBulkError](err); err != nil && !partial {
		span.SetStatus(codes.Error, "Bulk delete data failed")
		return fmt.Errorf("failed to bulk delete data: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func (o *openSearchAccess) Count(ctx context.Context, indexName string, query any) ([]byte, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "Count")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode the query as JSON.
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal query failed")
		return nil, fmt.Errorf("failed to marshal query: %w", err)
	}

	// Create the search request.
	req := opensearchapi.CountReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(queryJSON),
		Params:     &opensearchapi.CountParams{IgnoreUnavailable: new(true)},
	}

	// Execute the request.
	res, err := o.client.Count(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Count failed")
		return nil, fmt.Errorf("failed to Count: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return res.Inspect().Response.RawBody(), nil
}

func (o *openSearchAccess) GetIndexStats(ctx context.Context, indexName string) (*interfaces.IndexStats, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetIndexStats")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	req := opensearchapi.IndicesStatsReq{
		Indices: []string{indexName},
		Metric: []string{
			"docs",
			"store",
		},
	}

	res, err := o.client.Indices.Stats(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Get index stats failed")
		return nil, fmt.Errorf("failed to GetIndexStats: %w", err)
	}
	var stats interfaces.IndexStats
	if docs := res.All.Total.Docs; docs != nil {
		stats.DocCount = docs.Count
	}
	if store := res.All.Total.Store; store != nil {
		stats.StorageSize = store.SizeInBytes
	}
	span.SetStatus(codes.Ok, "")
	return &stats, nil
}

func (o *openSearchAccess) Refresh(ctx context.Context, indexName string) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "Refresh")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	req := opensearchapi.IndicesRefreshReq{
		Indices: []string{indexName},
	}

	_, err := o.client.Indices.Refresh(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Refresh failed")
		return fmt.Errorf("failed to refresh index: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func (o *openSearchAccess) DeleteByQuery(ctx context.Context, indexName string, query any) error {

	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteByQuery")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode the query as JSON.
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
		span.SetStatus(codes.Error, "Marshal query failed")
		return fmt.Errorf("failed to marshal query: %w", err)
	}

	// Create the delete request.
	req := opensearchapi.DeleteByQueryReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(queryJSON),
	}

	// Execute the request.
	_, err = o.client.DeleteByQuery(ctx, &req)
	if err != nil {
		span.SetStatus(codes.Error, "Delete by query failed")
		return fmt.Errorf("failed to DeleteByQuery: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}
