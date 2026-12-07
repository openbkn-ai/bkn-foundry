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
	"encoding/json/jsontext"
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

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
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
		return fmt.Errorf("failed to create index %s: %w", indexName, err)
	}
	return nil
}

// PutMapping adds fields to the mapping of an existing index. body is the mapping, for
// example {"properties": {"field": {"type": "keyword"}}}.
func (o *openSearchAccess) PutMapping(ctx context.Context, indexName string, body any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "PutMapping")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	bodyBytes, err := jsoncodec.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal mapping body: %w", err)
	}

	req := opensearchapi.IndicesPutMappingReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewBuffer(bodyBytes),
	}
	_, err = o.client.Indices.PutMapping(ctx, &req)
	if err != nil {
		return fmt.Errorf("failed to put mapping of index %s: %w", indexName, err)
	}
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
		return false, fmt.Errorf("failed to check index existence: %w", err)
	}

	// Determine index existence from the response status code.
	// 200 - index exists.
	// 404 - index does not exist.
	// Other status codes - error.
	switch res.StatusCode {
	case 200:
		return true, nil
	case 404:
		return false, nil
	default:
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
		return fmt.Errorf("failed to delete index %s: %w", indexName, err)
	}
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
		return fmt.Errorf("failed to insert data with ID: %w", err)
	}
	return nil
}

// updateRetryOnConflict bounds how often OpenSearch re-applies an update that raced with
// another write to the same document.
const updateRetryOnConflict = 3

// UpdateData applies a partial update ({"doc": ...} or {"script": ...}) to one document.
// OpenSearch applies it to the latest version of the document and retries on version
// conflicts, so concurrent writers never overwrite each other's fields. The index is
// refreshed so the change is immediately searchable, matching InsertData.
func (o *openSearchAccess) UpdateData(ctx context.Context, indexName string, docID string, body any) (string, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "UpdateData")
	defer span.End()

	span.SetAttributes(
		attr.Key("index_name").String(indexName),
		attr.Key("doc_id").String(docID))

	bodyBytes, err := jsoncodec.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("failed to marshal update body: %w", err)
	}

	retryOnConflict := updateRetryOnConflict
	req := opensearchapi.UpdateReq{
		Index:      indexName,
		ID:         docID,
		BodyReader: bytes.NewReader(bodyBytes),
		Params: &opensearchapi.UpdateParams{
			Refresh:         "true",
			RetryOnConflict: retryOnConflict,
		},
	}

	res, err := o.client.Doc.Update(ctx, req)
	if err != nil {
		if raw := res.Inspect().Response; raw != nil && raw.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("update data %s in index %s: %w", docID, indexName, interfaces.ErrDocumentNotFound)
		}
		return "", fmt.Errorf("failed to update data %s in index %s: %w", docID, indexName, err)
	}
	return string(res.Result), nil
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
//	map[string]interface{}{"id": "doc1", "title": "Document 1"},
//	map[string]interface{}{"id": "doc2", "title": "Document 2"},
//	}
func (o *openSearchAccess) BulkInsertData(ctx context.Context, indexName string, dataList []any) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "BulkInsertData")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	if len(dataList) == 0 {
		return nil
	}

	var buf bytes.Buffer

	for _, data := range dataList {
		// Prepare metadata.
		meta := map[string]any{
			"index": map[string]any{
				"_index": indexName,
				"_id":    data.(map[string]any)["__id"],
			},
		}

		// Write the metadata line.
		metaJSON, err := jsoncodec.Marshal(meta)
		if err != nil {
			return fmt.Errorf("failed to marshal bulk metadata: %w", err)
		}
		buf.Write(metaJSON)
		buf.WriteByte('\n')

		// Write the data line.
		dataJSON, err := jsoncodec.Marshal(data)
		if err != nil {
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
		return fmt.Errorf("failed to bulk insert data: %w", err)
	}
	return nil
}

// BulkIndexDocuments indexes documents under their explicit IDs in one bulk request.
// Writing the same ID again replaces the document, so a retried batch is idempotent. Unlike
// BulkInsertData the ID is not copied into the stored source. The call returns once the
// documents are searchable (refresh=wait_for) without forcing a refresh of its own, so many
// writers sharing one index do not each trigger a refresh.
func (o *openSearchAccess) BulkIndexDocuments(ctx context.Context, indexName string, docs []interfaces.BulkDocument) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "BulkIndexDocuments")
	defer span.End()

	span.SetAttributes(
		attr.Key("index_name").String(indexName),
		attr.Key("doc_count").Int(len(docs)))

	if len(docs) == 0 {
		return nil
	}

	var buf bytes.Buffer
	for _, doc := range docs {
		meta, err := jsoncodec.Marshal(map[string]any{
			"index": map[string]any{"_index": indexName, "_id": doc.ID},
		})
		if err != nil {
			return fmt.Errorf("failed to marshal bulk metadata: %w", err)
		}
		body, err := jsoncodec.Marshal(doc.Body)
		if err != nil {
			return fmt.Errorf("failed to marshal bulk document %s: %w", doc.ID, err)
		}
		buf.Write(meta)
		buf.WriteByte('\n')
		buf.Write(body)
		buf.WriteByte('\n')
	}

	req := opensearchapi.BulkReq{
		Body:   &buf,
		Params: &opensearchapi.BulkParams{Refresh: "wait_for"},
	}
	if _, err := o.client.Bulk(ctx, req); err != nil {
		return fmt.Errorf("failed to bulk index documents: %w", err)
	}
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
//	query := map[string]interface{}{
//	  "query": map[string]interface{}{
//	"match": map[string]interface{}{"title": "search keyword"},
//	  },
//	}
func (o *openSearchAccess) SearchData(ctx context.Context, indexName string, query any) ([]interfaces.Hit, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "SearchData")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode the query as JSON.
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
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
		return nil, fmt.Errorf("failed to search data: %w", err)
	}
	var searchResult struct {
		Hits struct {
			Hits []struct {
				Source map[string]interface{} `json:"_source"`
				Sort   []any                  `json:"sort"`
				Score  float64                `json:"_score"`
			} `json:"hits"`
		} `json:"hits"`
	}

	if err := jsoncodec.UnmarshalDecode(jsontext.NewDecoder(res.RawBody()), &searchResult); err != nil {
		return nil, fmt.Errorf("failed to decode search response: %w", err)
	}

	// Extract search results.
	results := make([]interfaces.Hit, 0, len(searchResult.Hits.Hits))
	for _, hit := range searchResult.Hits.Hits {
		results = append(results, hit)
	}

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
		return fmt.Errorf("failed to delete data %s from index %s: %w", docID, indexName, err)
	}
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
		return nil // Return immediately for an empty list to avoid an unnecessary network request.
	}

	var buf bytes.Buffer

	// Build the bulk-delete request, with delete metadata on each line.
	for _, docID := range docIDs {
		// Create delete-operation metadata.
		action := map[string]interface{}{
			"delete": map[string]interface{}{
				"_index": indexName,
				"_id":    docID,
			},
		}

		// Write the operation metadata line.
		actionBytes, err := jsoncodec.Marshal(action)
		if err != nil {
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
		return fmt.Errorf("failed to bulk delete data: %w", err)
	}
	return nil
}

// DeleteByQuery deletes every document matching query in indexName (a name or a wildcard
// pattern). Version conflicts with concurrent writers are skipped rather than failing the
// request, a missing index deletes nothing, and the index is refreshed afterwards.
func (o *openSearchAccess) DeleteByQuery(ctx context.Context, indexName string, query any) (int64, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteByQuery")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal delete query: %w", err)
	}

	req := opensearchapi.DeleteByQueryReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(queryJSON),
		Params: &opensearchapi.DeleteByQueryParams{
			AllowNoIndices:    new(true),
			IgnoreUnavailable: new(true),
			Conflicts:         "proceed",
			Refresh:           "true",
		},
	}
	res, err := o.client.DeleteByQuery(ctx, &req)
	if err != nil {
		if raw := res.Inspect().Response; raw != nil && raw.StatusCode == http.StatusNotFound {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to delete by query in %s: %w", indexName, err)
	}
	var result struct {
		Deleted  int64             `json:"deleted"`
		Failures []json.RawMessage `json:"failures"`
	}
	if err := jsoncodec.Unmarshal(res.Body, &result); err != nil {
		return 0, fmt.Errorf("failed to decode delete by query response: %w", err)
	}
	if len(result.Failures) > 0 {
		return result.Deleted, fmt.Errorf("delete by query in %s reported %d failures: %s", indexName, len(result.Failures), result.Failures[0])
	}
	span.SetAttributes(attr.Key("deleted").Int64(result.Deleted))
	return result.Deleted, nil
}

func (o *openSearchAccess) Count(ctx context.Context, indexName string, query any) ([]byte, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "Count")
	defer span.End()

	span.SetAttributes(attr.Key("index_name").String(indexName))

	// Encode the query as JSON.
	queryJSON, err := jsoncodec.Marshal(query)
	if err != nil {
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
		return nil, fmt.Errorf("failed to Count: %w", err)
	}
	return res.Inspect().Response.RawBody(), nil
}
