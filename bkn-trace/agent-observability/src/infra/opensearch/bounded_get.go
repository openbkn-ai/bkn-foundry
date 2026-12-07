// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

var ErrResponseReadBudget = errors.New("opensearch response read budget exceeded")
var ErrInvalidReadBudget = errors.New("opensearch read budget must be positive and below MaxInt64")

// GetDocumentBounded reads at most maxResponseBytes plus one probe byte from the
// final response, including non-success responses. ReadBytes counts the decoded
// bytes read by this method. It closes the final body without draining it.
func (c *Client) GetDocumentBounded(ctx context.Context, index, documentID string, maxResponseBytes int64, sourceExcludes ...string) (Document, int64, error) {
	if maxResponseBytes <= 0 || maxResponseBytes == math.MaxInt64 {
		return Document{}, 0, ErrInvalidReadBudget
	}
	request := opensearchapi.GetReq{
		Index: strings.TrimLeft(index, "/"), ID: documentID,
		Params: &opensearchapi.GetParams{SourceExcludes: sourceExcludes},
	}
	resp, err := c.stream(ctx, http.MethodGet, request)
	if err != nil {
		return Document{}, 0, fmt.Errorf("execute bounded opensearch get request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	readBytes := int64(len(body))
	if readBytes > maxResponseBytes {
		// A large error body is still an upstream failure, not proof that
		// immutable artifact content exceeds the inspection budget.
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return Document{}, readBytes, errors.Join(ErrResponseReadBudget, &StatusError{Operation: "bounded get", StatusCode: resp.StatusCode})
		}
		return Document{}, readBytes, ErrResponseReadBudget
	}
	if err != nil {
		return Document{}, readBytes, fmt.Errorf("read bounded opensearch get response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return Document{}, readBytes, ErrDocumentNotFound
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// The response can contain source data. Status is sufficient for diagnostics.
		return Document{}, readBytes, &StatusError{Operation: "bounded get", StatusCode: resp.StatusCode}
	}
	var response struct {
		Source      json.RawMessage `json:"_source"`
		Version     int64           `json:"_version"`
		SeqNo       int64           `json:"_seq_no"`
		PrimaryTerm int64           `json:"_primary_term"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return Document{}, readBytes, fmt.Errorf("decode bounded opensearch get response: %w", err)
	}
	return Document{Version: response.Version, Source: response.Source, SeqNo: response.SeqNo, PrimaryTerm: response.PrimaryTerm}, readBytes, nil
}
