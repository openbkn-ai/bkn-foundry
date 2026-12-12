// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

// ScanFrozenSpans walks a bounded page at a time in a stable scroll snapshot.
// The callback may remove verified versions without changing the scan window.
func (c *Client) ScanFrozenSpans(ctx context.Context, index string, query []byte, visit func([]byte) error) error {
	const keepAlive = 2 * time.Minute
	raw, err := c.pointInTimeRequest(ctx, http.MethodPost, opensearchapi.SearchReq{
		Indices: []string{index}, BodyReader: bytes.NewReader(query),
		Params: &opensearchapi.SearchParams{Scroll: keepAlive, AllowPartialSearchResults: new(false)},
	})
	if err != nil {
		return err
	}
	var scrollID string
	defer func() {
		if scrollID == "" {
			return
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = c.pointInTimeRequest(closeCtx, http.MethodDelete, opensearchapi.ClearScrollReq{Body: &opensearchapi.ClearScrollBody{ScrollID: new(opensearchapi.NewScrollIDsFromArray([]string{scrollID}))}})
	}()
	for {
		var page struct {
			ScrollID string `json:"_scroll_id"`
			TimedOut *bool  `json:"timed_out"`
			Shards   *struct {
				Failed *int `json:"failed"`
			} `json:"_shards"`
			Hits *struct {
				Items *[]json.RawMessage `json:"hits"`
			} `json:"hits"`
		}
		if json.Unmarshal(raw, &page) != nil {
			return errors.New("invalid cold Span scan page")
		}
		if page.ScrollID != "" {
			scrollID = page.ScrollID
		}
		if scrollID == "" || page.TimedOut == nil || *page.TimedOut || page.Shards == nil || page.Shards.Failed == nil || *page.Shards.Failed != 0 || page.Hits == nil || page.Hits.Items == nil {
			return errors.New("incomplete cold Span scan page")
		}
		if len(*page.Hits.Items) == 0 {
			return nil
		}
		if err = visit(raw); err != nil {
			return err
		}
		raw, err = c.pointInTimeRequest(ctx, http.MethodPost, opensearchapi.ScrollReq{Body: &opensearchapi.ScrollBody{ScrollID: &scrollID}, Params: &opensearchapi.ScrollParams{Scroll: keepAlive}})
		if err != nil {
			return err
		}
	}
}
