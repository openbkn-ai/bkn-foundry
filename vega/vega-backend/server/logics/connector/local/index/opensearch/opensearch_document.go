// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"uuid"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
)

const (
	defaultBulkRequestMaxBytes = 32 * 1024 * 1024
	bulkIndexField             = "_index"
)

type bulkRequestError struct {
	statusCode int
	detail     string
}

func (e *bulkRequestError) Error() string {
	return fmt.Sprintf("OpenSearch bulk request returned HTTP %d: %s", e.statusCode, e.detail)
}

// CreateDocuments 仅适配原始文档和创建结果，复用统一写入流程。
func (c *OpenSearchConnector) CreateDocuments(ctx context.Context, indexName string, documents []map[string]any) ([]string, error) {
	writes := make([]interfaces.DocumentWrite, len(documents))
	for i, document := range documents {
		id, _ := document[interfaces.FieldID].(string)
		if id == "" {
			// 首次写入可能成功但响应丢失，重试同一个 ID 才不会创建第二条文档。
			id = uuid.NewV7().String()
		}
		writes[i] = interfaces.DocumentWrite{ID: id, Document: document}
	}
	results, err := c.writeDocuments(ctx, indexName, writes, true)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(results))
	for i, result := range results {
		if result.Status < 200 || result.Status >= 300 || result.ID == "" {
			return nil, fmt.Errorf("create document failed with status %d", result.Status)
		}
		ids[i] = result.ID
	}
	return ids, nil
}

func (c *OpenSearchConnector) bulkMaxBytes() int {
	if c.bulkRequestMaxBytes > 0 {
		return c.bulkRequestMaxBytes
	}
	return defaultBulkRequestMaxBytes
}

// encodeBulkDocument 将 ID 写入 metadata，并从传入文档中删除 _id。
func encodeBulkDocument(indexName, id string, document map[string]any, maxBytes int) ([]byte, error) {
	if document == nil {
		return nil, errors.New("bulk document is required")
	}

	opMeta := map[string]string{bulkIndexField: indexName}
	if id != "" {
		opMeta[interfaces.FieldID] = id
	}
	delete(document, interfaces.FieldID)
	opBytes, err := jsoncodec.Marshal(map[string]any{"index": opMeta})
	if err != nil {
		return nil, fmt.Errorf("marshal bulk operation metadata: %w", err)
	}
	bodyBytes, err := jsoncodec.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("marshal bulk document: %w", err)
	}
	encoded := make([]byte, 0, len(opBytes)+len(bodyBytes)+2)
	encoded = append(encoded, opBytes...)
	encoded = append(encoded, '\n')
	encoded = append(encoded, bodyBytes...)
	encoded = append(encoded, '\n')
	if len(encoded) > maxBytes {
		return nil, fmt.Errorf("bulk document is %d bytes, exceeding the %d byte request limit", len(encoded), maxBytes)
	}
	return encoded, nil
}

// splitBulkDocumentsByBytes 返回左批最后一条文档的下标。
// 该下标属于左批，右批从下一条文档开始。优先选择字节数最接近总量一半的切点；
// 首条文档本身超过一半或最后一条文档导致右批为空时，选择能保证两批非空的切点。
// 调用方必须传入至少两条文档。
func splitBulkDocumentsByBytes(documents [][]byte) int {
	totalBytes := 0
	for _, document := range documents {
		totalBytes += len(document)
	}
	targetBytes := totalBytes / 2
	currentBytes := 0
	for i, document := range documents {
		if currentBytes+len(document) > targetBytes {
			if i == 0 {
				return 0
			}
			if i == len(documents)-1 {
				return i - 1
			}
			leftDistance := targetBytes - currentBytes
			rightDistance := currentBytes + len(document) - targetBytes
			if leftDistance <= rightDistance {
				return i - 1
			}
			return i
		}
		currentBytes += len(document)
	}
	return len(documents) - 2
}

func shouldSplitBulkRequest(err error) bool {
	var requestErr *bulkRequestError
	if !errors.As(err, &requestErr) {
		return false
	}
	if requestErr.statusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	return requestErr.statusCode == http.StatusTooManyRequests &&
		strings.Contains(strings.ToLower(requestErr.detail), "rejected_execution_exception")
}

// Get Document
func (c *OpenSearchConnector) GetDocument(ctx context.Context, indexName string, docID string) (map[string]any, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}

	req := opensearchapi.GetReq{
		Index: indexName,
		ID:    docID,
	}

	doc, err := c.client.Doc.Get(ctx, req)
	if err != nil {
		if raw := doc.Inspect().Response; raw != nil && raw.StatusCode == http.StatusNotFound {
			return nil, nil //nolint:nilnil // Nil result represents an expected absence condition.
		}
		return nil, fmt.Errorf("failed to get document: %w", err)
	}
	return documentSource(doc.GetResult)
}

func documentSource(doc opensearchapi.GetResult) (map[string]any, error) {
	var source map[string]any
	if len(doc.Source) == 0 {
		return nil, errors.New("document not found")
	}
	if err := jsoncodec.Unmarshal(doc.Source, &source); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("document not found")
	}
	source[interfaces.FieldID] = doc.ID
	return source, nil
}

// GetDocuments retrieves documents through OpenSearch _mget. The result keeps
// the input ID order and represents missing documents with nil entries.
func (c *OpenSearchConnector) GetDocuments(ctx context.Context, indexName string, docIDs []string) ([]map[string]any, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	body, err := jsoncodec.Marshal(map[string]any{"ids": docIDs})
	if err != nil {
		return nil, fmt.Errorf("marshal document IDs: %w", err)
	}
	req := opensearchapi.MGetReq{
		Index:      indexName,
		BodyReader: bytes.NewReader(body),
	}
	response, err := c.client.Doc.MGet(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to get documents: %w", err)
	}
	if len(response.Docs) != len(docIDs) {
		return nil, fmt.Errorf("multi-get returned %d documents for %d IDs", len(response.Docs), len(docIDs))
	}

	documents := make([]map[string]any, len(docIDs))
	for i, item := range response.Docs {
		if item.Type() == opensearchapi.MGetRespItemMultiGetErrorType {
			continue
		}
		document, err := item.GetResult()
		if err != nil {
			return nil, err
		}
		if !document.Found {
			continue
		}
		documents[i], err = documentSource(document)
		if err != nil {
			return nil, fmt.Errorf("multi-get document %q: %w", document.ID, err)
		}
	}
	return documents, nil
}

// Delete Document
func (c *OpenSearchConnector) DeleteDocument(ctx context.Context, indexName string, docID string) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	req := opensearchapi.DeleteReq{
		Index: indexName,
		ID:    docID,
	}

	_, err := c.client.Doc.Delete(ctx, req)
	return err
}

// Update Documents
func (c *OpenSearchConnector) UpsertDocuments(ctx context.Context, indexName string, updateRequests []map[string]any) ([]string, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}

	var bulkBody bytes.Buffer
	encoder := jsontext.NewEncoder(&bulkBody)
	submittedIDs := make([]string, 0, len(updateRequests))
	for _, updateReq := range updateRequests {
		docID, ok := updateReq["id"].(string)
		if !ok {
			continue
		}
		document := updateReq["document"]
		if document == nil {
			continue
		}

		metadata := map[string]map[string]string{
			"update": {
				bulkIndexField:     indexName,
				interfaces.FieldID: docID,
			},
		}
		if err := jsonv2.MarshalEncode(encoder, metadata); err != nil {
			return nil, err
		}

		// Write the document for the update operation and add the upsert function
		updateDoc := map[string]any{
			"doc":    document,
			"upsert": document, // When the document does not exist, use the entire Document as the new document
		}
		if err := jsonv2.MarshalEncode(encoder, updateDoc); err != nil {
			return nil, err
		}
		submittedIDs = append(submittedIDs, docID)
	}

	req := opensearchapi.BulkReq{
		Body:   &bulkBody,
		Params: &opensearchapi.BulkParams{Refresh: "true"},
	}

	response, err := c.client.Bulk(ctx, req)
	// A partial bulk failure still carries the successful document IDs.
	if _, partial := errors.AsType[*opensearchapi.PartialBulkError](err); err != nil && !partial {
		return nil, fmt.Errorf("failed to update documents: %w", err)
	}
	var successDocIDs []string
	var itemErr error
	for i, item := range response.Items {
		if i >= len(submittedIDs) {
			return successDocIDs, errors.New("OpenSearch bulk update returned more items than submitted documents")
		}
		if item.Update == nil || item.Update.Status == 0 {
			continue
		}
		if item.Update.Status < 400 {
			successDocIDs = append(successDocIDs, submittedIDs[i])
		} else if itemErr == nil {
			itemErr = fmt.Errorf("bulk update failed: HTTP %d", item.Update.Status)
			if cause := item.Update.Error; cause != nil {
				itemErr = fmt.Errorf("error type: %s, reason: %s", cause.Type, stringValue(cause.Reason))
			}
		}
	}
	return successDocIDs, itemErr
}

// Delete Documents
func (c *OpenSearchConnector) DeleteDocuments(ctx context.Context, indexName string, docIDs []string) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	var bulkBody bytes.Buffer
	encoder := jsontext.NewEncoder(&bulkBody)
	for _, docID := range docIDs {
		metadata := map[string]map[string]string{
			"delete": {
				bulkIndexField:     indexName,
				interfaces.FieldID: docID,
			},
		}
		if err := jsonv2.MarshalEncode(encoder, metadata); err != nil {
			return err
		}
	}

	req := opensearchapi.BulkReq{
		Body:   &bulkBody,
		Params: &opensearchapi.BulkParams{Refresh: "true"},
	}

	response, err := c.client.Bulk(ctx, req)
	if _, partial := errors.AsType[*opensearchapi.PartialBulkError](err); err != nil && !partial {
		return fmt.Errorf("failed to delete documents: %w", err)
	}
	if response.Errors {
		for _, item := range response.Items {
			if item.Delete != nil && item.Delete.Error != nil {
				cause := item.Delete.Error
				return fmt.Errorf("failed to delete document, error type: %s, reason: %s", cause.Type, stringValue(cause.Reason))
			}
		}
		return errors.New("bulk delete response contains failed operations")
	}
	return nil
}

// Delete Documents By Query
func (c *OpenSearchConnector) DeleteDocumentsByQuery(ctx context.Context, indexName string, params *interfaces.ResourceDataQueryParams, schemaDefinition []*interfaces.Property) (*interfaces.DeleteByQueryResult, error) {
	if params == nil || params.ActualFilterCond == nil {
		return nil, errors.New("delete-by-query requires a non-empty filter condition")
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}

	filterQuery, err := c.ConvertFilterCondition(params.ActualFilterCond, schemaDefinition, nil)
	if err != nil {
		return nil, err
	}
	if filterQuery == nil {
		return nil, errors.New("delete-by-query filter produced an empty query")
	}
	if isUnconditionalDeleteQuery(filterQuery) {
		return nil, errors.New("delete-by-query filter produced an unconditional query")
	}
	query := map[string]any{"query": filterQuery}

	queryBytes, err := jsoncodec.Marshal(query)
	if err != nil {
		return nil, err
	}

	req := opensearchapi.DeleteByQueryReq{
		Indices:    []string{indexName},
		BodyReader: bytes.NewReader(queryBytes),
		Params:     &opensearchapi.DeleteByQueryParams{Refresh: "true"},
	}

	// 重发删除查询会重新扫描匹配文档，且无法恢复首次请求的删除进度。
	cfg := *c.client.Client.GetConfig()
	cfg.DisableRetry = true
	client, err := opensearchapi.NewClient(opensearchapi.Config{Client: cfg})
	if err != nil {
		return nil, fmt.Errorf("initialize OpenSearch client for delete by query: %w", err)
	}
	defer func() { _ = client.Close() }()

	apiResponse, err := client.DeleteByQuery(ctx, &req)
	body := apiResponse.Body
	if err != nil {
		resp := apiResponse.Inspect().Response
		if resp == nil {
			return nil, err
		}
		// OpenSearch 可能在 HTTP 409 响应中返回已完成的删除进度。
		body = resp.RawBody()
	}

	var response struct {
		Deleted          *int64 `json:"deleted"`
		VersionConflicts *int64 `json:"version_conflicts"`
		TimedOut         *bool  `json:"timed_out"`
		Failures         *[]struct {
			Status int `json:"status"`
		} `json:"failures"`
	}
	if err := jsoncodec.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("invalid delete-by-query response: %w", err)
	}
	if response.Deleted == nil || response.VersionConflicts == nil || response.TimedOut == nil ||
		response.Failures == nil || *response.Deleted < 0 || *response.VersionConflicts < 0 {
		return nil, errors.New("incomplete delete-by-query response")
	}

	result := &interfaces.DeleteByQueryResult{
		Deleted:          *response.Deleted,
		VersionConflicts: *response.VersionConflicts,
		TimedOut:         *response.TimedOut,
		Failures:         make([]interfaces.DocumentWriteResult, 0, len(*response.Failures)),
	}
	for _, failure := range *response.Failures {
		if failure.Status < 400 || failure.Status > 599 {
			failure.Status = http.StatusInternalServerError
		}
		entry := interfaces.DocumentWriteResult{
			Status:    failure.Status,
			ErrorCode: interfaces.DocumentRejected,
		}
		switch {
		case failure.Status == 409:
			entry.ErrorCode = interfaces.DocumentConflict
		case failure.Status == 400 || failure.Status == 413 || failure.Status == 422:
			entry.ErrorCode = interfaces.DocumentInvalid
		case failure.Status == 408 || failure.Status == 429 || failure.Status >= 500:
			entry.ErrorCode = interfaces.DocumentUnavailable
			entry.Retryable = true
		}
		result.Failures = append(result.Failures, entry)
	}
	if err != nil || result.TimedOut || result.VersionConflicts > 0 || len(result.Failures) > 0 {
		return result, interfaces.NewDeleteByQueryIncompleteError(result)
	}

	return result, nil
}

func isUnconditionalDeleteQuery(query map[string]any) bool {
	if _, ok := query["match_all"]; ok {
		return true
	}
	booleanQuery, ok := query["bool"].(map[string]any)
	if !ok || len(booleanQuery) != 1 {
		return false
	}
	must, ok := booleanQuery["must"].([]map[string]any)
	return ok && len(must) == 0
}

// IndexDocuments 完整替换文档，按输入顺序逐条返回结果。
func (c *OpenSearchConnector) IndexDocuments(ctx context.Context, indexName string,
	documents []interfaces.DocumentWrite) ([]interfaces.DocumentWriteResult, error) {

	return c.writeDocuments(ctx, indexName, documents, false)
}

// writeDocuments 共用编码、拆批及响应处理；创建允许自动 ID，并保留失败即停止语义。
func (c *OpenSearchConnector) writeDocuments(ctx context.Context, indexName string,
	documents []interfaces.DocumentWrite, create bool) ([]interfaces.DocumentWriteResult, error) {
	if err := c.validateEpochMillisMappings(ctx, indexName, documents); err != nil {
		return nil, err
	}

	results := make([]interfaces.DocumentWriteResult, len(documents))
	encoded := make([][]byte, len(documents))
	validCount := 0
	for i, document := range documents {
		data, err := encodeBulkDocument(indexName, document.ID, document.Document, c.bulkMaxBytes())
		if err == nil && !create && document.ID == "" {
			err = errors.New("document id is required")
		}
		if err != nil {
			if create {
				return nil, err
			}
			results[i] = interfaces.DocumentWriteResult{ID: document.ID, Status: 400, ErrorCode: interfaces.DocumentInvalid}
			continue
		}
		encoded[i] = data
		validCount++
	}
	if validCount == 0 {
		return results, nil
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	for start := 0; start < len(documents); {
		end, size := start, 0
		for end < len(documents) && size+len(encoded[end]) <= c.bulkMaxBytes() {
			size += len(encoded[end])
			end++
		}
		chunk := make([][]byte, 0, end-start)
		writes := make([]interfaces.DocumentWrite, 0, end-start)
		positions := make([]int, 0, end-start)
		for i := start; i < end; i++ {
			if encoded[i] != nil {
				chunk = append(chunk, encoded[i])
				writes = append(writes, documents[i])
				positions = append(positions, i)
			}
		}
		if len(chunk) > 0 {
			stored := c.indexDocumentsChunk(ctx, indexName, writes, chunk, create)
			failed := false
			for i, position := range positions {
				results[position] = stored[i]
				if stored[i].Status < 200 || stored[i].Status >= 300 {
					failed = true
				}
			}
			if create && failed {
				return results, nil
			}
		}
		start = end
	}
	return results, nil
}

func (c *OpenSearchConnector) validateEpochMillisMappings(ctx context.Context, indexName string, documents []interfaces.DocumentWrite) error {
	fields := make(map[string]struct{})
	for _, document := range documents {
		collectYearLikeEpochFields(document.Document, "", fields)
	}
	if len(fields) == 0 {
		return nil
	}
	if err := c.Connect(ctx); err != nil {
		return err
	}
	meta := &interfaces.IndexMeta{Name: indexName}
	if err := c.fetchMappings(ctx, meta); err != nil {
		return err
	}
	for field := range fields {
		if meta.Mapping[field].Attributes["format"] != index.EpochMillisFormat {
			return fmt.Errorf("date field %q requires an explicit epoch_millis mapping for this timestamp", field)
		}
	}
	return nil
}

func collectYearLikeEpochFields(value any, field string, fields map[string]struct{}) {
	switch value := value.(type) {
	case index.YearLikeEpochMillis:
		fields[field] = struct{}{}
	case map[string]any:
		for key, child := range value {
			path := key
			if field != "" {
				path = field + "." + key
			}
			collectYearLikeEpochFields(child, path, fields)
		}
	case []any:
		for _, child := range value {
			collectYearLikeEpochFields(child, field, fields)
		}
	}
}

// indexDocumentsChunk 保留既有 413 / rejected_execution_exception 的单次拆批恢复。
func (c *OpenSearchConnector) indexDocumentsChunk(ctx context.Context, indexName string, documents []interfaces.DocumentWrite, encoded [][]byte, stopOnFailure bool) []interfaces.DocumentWriteResult {
	results, err := c.sendIndexBulkRequest(ctx, indexName, documents, encoded)
	if err == nil || len(encoded) < 2 || !shouldSplitBulkRequest(err) {
		return results
	}
	split := splitBulkDocumentsByBytes(encoded) + 1
	left, _ := c.sendIndexBulkRequest(ctx, indexName, documents[:split], encoded[:split])
	if stopOnFailure {
		for _, result := range left {
			if result.Status < 200 || result.Status >= 300 {
				return append(left, results[split:]...)
			}
		}
	}
	right, _ := c.sendIndexBulkRequest(ctx, indexName, documents[split:], encoded[split:])
	return append(left, right...)
}

// sendIndexBulkRequest 将请求未知状态和逐条响应分开处理，不公开源端错误细节。
func (c *OpenSearchConnector) sendIndexBulkRequest(ctx context.Context, indexName string, documents []interfaces.DocumentWrite, encoded [][]byte) (results []interfaces.DocumentWriteResult, err error) {
	// 在发送边界记录每次请求的失败，包含拆批后调用方不再上抛的错误。
	defer func() {
		if err != nil {
			logger.Errorf("OpenSearch bulk request failed: index=%q, documents=%d, error=%v", indexName, len(documents), err)
		}
	}()
	results = make([]interfaces.DocumentWriteResult, len(documents))
	var body bytes.Buffer
	for i, document := range documents {
		body.Write(encoded[i])
		results[i] = interfaces.DocumentWriteResult{ID: document.ID, Status: 503, ErrorCode: interfaces.DocumentOutcomeUnknown, Retryable: true}
	}
	request := opensearchapi.BulkReq{
		Body:   &body,
		Params: &opensearchapi.BulkParams{Refresh: "true"},
	}
	apiResponse, err := c.client.Bulk(ctx, request)
	if _, partial := errors.AsType[*opensearchapi.PartialBulkError](err); err != nil && !partial {
		response := apiResponse.Inspect().Response
		if response == nil {
			return results, err
		}
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			for i, document := range documents {
				results[i] = interfaces.DocumentWriteResult{ID: document.ID, Status: response.StatusCode, ErrorCode: interfaces.DocumentRejected}
			}
		}
		if response.StatusCode == 400 || response.StatusCode == 413 || response.StatusCode == 429 {
			for i, document := range documents {
				results[i] = interfaces.DocumentWriteResult{ID: document.ID, Status: response.StatusCode, ErrorCode: interfaces.DocumentInvalid}
				if response.StatusCode == 429 {
					results[i].ErrorCode = interfaces.DocumentUnavailable
					results[i].Retryable = true
				}
			}
		}
		return results, &bulkRequestError{statusCode: response.StatusCode, detail: err.Error()}
	}
	if len(apiResponse.Items) != len(documents) {
		return results, errors.New("bulk response item count does not match request")
	}
	for i, item := range apiResponse.Items {
		if item.Index == nil || stringValue(item.Index.ID) == "" || (documents[i].ID != "" && *item.Index.ID != documents[i].ID) || item.Index.Status < 200 || item.Index.Status > 599 {
			logger.Errorf("OpenSearch bulk response item is invalid: index=%q, id=%q, position=%d", indexName, documents[i].ID, i)
			continue
		}
		entry := interfaces.DocumentWriteResult{ID: *item.Index.ID, Status: item.Index.Status}
		switch {
		case entry.Status >= 200 && entry.Status < 300:
		case entry.Status == 409:
			entry.ErrorCode = interfaces.DocumentConflict
		case entry.Status == 400 || entry.Status == 413 || entry.Status == 422:
			entry.ErrorCode = interfaces.DocumentInvalid
		case entry.Status == 408 || entry.Status == 429 || entry.Status >= 500:
			entry.ErrorCode = interfaces.DocumentUnavailable
			entry.Retryable = true
		default:
			entry.ErrorCode = interfaces.DocumentRejected
		}
		if entry.Status >= 300 {
			errorType, reason := "", ""
			if item.Index.Error != nil {
				errorType, reason = item.Index.Error.Type, stringValue(item.Index.Error.Reason)
			}
			logger.Errorf("OpenSearch bulk document failed: index=%q, id=%q, status=%d, type=%q, reason=%q", indexName, entry.ID, entry.Status, errorType, reason)
		}
		results[i] = entry
	}
	return results, nil
}
