// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRawQueryContractValidate(t *testing.T) {
	tests := []struct {
		name    string
		request RawQueryContract
		wantErr string
	}{
		{
			name: "SQL request",
			request: RawQueryContract{
				Query:       "SELECT * FROM {{orders}}",
				QueryFormat: QueryFormatSQL,
			},
		},
		{
			name: "sql cursor request",
			request: RawQueryContract{
				Query:       "SELECT * FROM {{orders}}",
				QueryFormat: QueryFormatSQL,
				Paging: PagingRequest{
					Mode:  PagingModeCursor,
					Limit: 100,
				},
			},
		},

		{
			name: "cursor first page accepts offset",
			request: RawQueryContract{
				Query:       "SELECT * FROM {{orders}}",
				QueryFormat: QueryFormatSQL,
				Paging: PagingRequest{
					Mode:   PagingModeCursor,
					Limit:  MinPageLimit,
					Offset: 20,
				},
			},
		},
		{
			name: "opensearch DSL",
			request: RawQueryContract{
				Query:       map[string]any{"resource_id": "resource-1"},
				QueryFormat: QueryFormatDSL,
			},
		},
		{
			name: "opensearch DSL cursor",
			request: RawQueryContract{
				Query:       map[string]any{"resource_id": "resource-1", "sort": []any{"timestamp"}},
				QueryFormat: QueryFormatDSL,
				Paging:      PagingRequest{Mode: PagingModeCursor, Limit: MinPageLimit},
			},
		},
		{
			name: "cursor continuation",
			request: RawQueryContract{
				Paging: PagingRequest{Cursor: "opaque-token"},
			},
		},
		{
			name: "single first page accepts offset",
			request: RawQueryContract{
				Query:       "SELECT * FROM {{orders}}",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeSingle, Offset: 20},
			},
		},
		{
			name: "rejects missing query format",
			request: RawQueryContract{
				Query: "SELECT 1",
			},
			wantErr: "query_format",
		},
		{
			name: "rejects cursor without page size",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeCursor},
			},
			wantErr: "paging.limit is required",
		},
		{
			name: "rejects fields on continuation",
			request: RawQueryContract{
				Query: "SELECT 1",
				Paging: PagingRequest{
					Cursor: "opaque-token",
				},
			},
			wantErr: "only paging.cursor",
		},
		{
			name: "rejects offset on continuation",
			request: RawQueryContract{
				Paging: PagingRequest{Cursor: "opaque-token", Offset: 1},
			},
			wantErr: "only paging.cursor",
		},
		{
			name: "rejects cursor keep alive below minimum",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging: PagingRequest{
					Mode:         PagingModeCursor,
					Limit:        MinPageLimit,
					KeepAliveSec: 59,
				},
			},
			wantErr: "paging.keep_alive_sec",
		},
		{
			name: "rejects excessive cursor keep alive",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging: PagingRequest{
					Mode:         PagingModeCursor,
					Limit:        MinPageLimit,
					KeepAliveSec: MaxCursorKeepAliveSec + 1,
				},
			},
			wantErr: "paging.keep_alive_sec",
		},
		{
			name: "rejects negative single limit",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeSingle, Limit: -1},
			},
			wantErr: "paging.limit",
		},
		{
			name: "rejects oversized single limit",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeSingle, Limit: MaxPageLimit + 1},
			},
			wantErr: "paging.limit",
		},
		{
			name: "rejects opensearch result window overflow",
			request: RawQueryContract{
				Query:       map[string]any{"resource_id": "resource-1"},
				QueryFormat: QueryFormatDSL,
				Paging:      PagingRequest{Mode: PagingModeSingle, Offset: MaxPageLimit - 5, Limit: 10},
			},
			wantErr: "paging.offset + paging.limit",
		},
		{
			name: "allows sql beyond opensearch result window",
			request: RawQueryContract{
				Query:       "SELECT * FROM {{orders}}",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeSingle, Offset: MaxPageLimit, Limit: 10},
			},
		},
		{
			name: "ignores keep alive for single paging",
			request: RawQueryContract{
				Query:       "SELECT 1",
				QueryFormat: QueryFormatSQL,
				Paging:      PagingRequest{Mode: PagingModeSingle, KeepAliveSec: 1},
			},
		},
		{
			name: "accepts client search after for DSL cursor because execution drops it",
			request: RawQueryContract{
				Query:       map[string]any{"resource_id": "resource-1", "sort": []any{"timestamp"}, "search_after": []any{"cursor"}},
				QueryFormat: QueryFormatDSL,
				Paging:      PagingRequest{Mode: PagingModeCursor, Limit: MinPageLimit},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.request.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestRawQueryRequestJSON(t *testing.T) {
	for _, request := range []RawQueryRequest{
		{Query: "SELECT id FROM {{orders}}", QueryFormat: QueryFormatSQL},
		{Query: map[string]any{"resource_id": "orders", "query": map[string]any{"match_all": map[string]any{}}}, QueryFormat: QueryFormatDSL},
	} {
		t.Run(string(request.QueryFormat), func(t *testing.T) {
			encoded, err := jsoncodec.Marshal(request)
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, jsoncodec.Unmarshal(encoded, &body))
			assert.Equal(t, string(request.QueryFormat), body["query_format"])
			assert.Contains(t, body, "query")
			assert.NotContains(t, body, "input_dialect")
			assert.NotContains(t, body, "ExpectedSQLSource")
			assert.NotContains(t, body, "expected_sql_source")
			assert.NotContains(t, body, "resource_data_resource_id")
			assert.NotContains(t, body, "resource_data_update_time")
		})
	}
}

func TestResourceDataQueryResultDoesNotExposeLegacyPagingState(t *testing.T) {
	response := ResourceDataQueryResult{
		SearchAfter: []any{"internal"},
	}
	encoded, err := jsoncodec.Marshal(response)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "has_more")
	assert.NotContains(t, string(encoded), "query_id")
	assert.NotContains(t, string(encoded), "search_after")
	assert.NotContains(t, string(encoded), "offset")
	assert.NotContains(t, string(encoded), "need_total")
}

func TestResourceDataQueryResultOptionalTotalCount(t *testing.T) {
	withoutTotal, err := jsoncodec.Marshal(ResourceDataQueryResult{})
	require.NoError(t, err)
	assert.NotContains(t, string(withoutTotal), "total_count")

	totalCount := int64(0)
	withTotal, err := jsoncodec.Marshal(ResourceDataQueryResult{TotalCount: &totalCount})
	require.NoError(t, err)
	assert.Contains(t, string(withTotal), `"total_count":0`)
}

func TestPagingRequestIgnoresRemovedSizeField(t *testing.T) {
	var request PagingRequest
	err := jsoncodec.Unmarshal([]byte(`{"size": 10}`), &request)
	require.NoError(t, err)
	assert.Zero(t, request.Limit)

	err = jsoncodec.Unmarshal([]byte(`{"limit": 10}`), &request)
	require.NoError(t, err)
	assert.Equal(t, 10, request.Limit)
}

func TestRawQueryRequestRejectsContinuationTimeout(t *testing.T) {
	err := RawQueryRequest{
		QueryTimeoutSec: 60,
		Paging:          PagingRequest{Cursor: "opaque-token"},
	}.ValidateContract()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "query_timeout_sec")
}
