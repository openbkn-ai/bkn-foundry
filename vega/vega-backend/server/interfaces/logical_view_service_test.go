// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeQueryLogicalViewDefinition(t *testing.T) {
	t.Run("保留原始格式、查询和直接来源", func(t *testing.T) {
		query := map[string]any{"match_all": map[string]any{}}
		raw := map[string]any{
			"query_format":        "future-format",
			"query":               query,
			"source_resource_ids": []string{"orders"},
		}

		definition, err := DecodeQueryLogicalViewDefinition(raw)
		require.NoError(t, err)
		assert.Equal(t, QueryFormat("future-format"), definition.QueryFormat)
		assert.Equal(t, query, definition.Query)
		assert.Equal(t, []string{"orders"}, definition.SourceResourceIDs)

		typed, err := DecodeQueryLogicalViewDefinition(definition)
		require.NoError(t, err)
		assert.Same(t, definition, typed)
	})

	for _, tc := range []struct {
		name  string
		raw   map[string]any
		field string
	}{
		{"缺少格式", map[string]any{"query": "SELECT id"}, "query_format"},
		{"空白格式", map[string]any{"query_format": " \t", "query": "SELECT id"}, "query_format"},
		{"缺少查询", map[string]any{"query_format": "sql"}, "query"},
		{"空查询", map[string]any{"query_format": "sql", "query": nil}, "query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition, err := DecodeQueryLogicalViewDefinition(tc.raw)
			require.ErrorContains(t, err, tc.field)
			assert.Nil(t, definition)
		})
	}
}

func TestDecodeQueryLogicalViewDraft(t *testing.T) {
	t.Run("忽略草稿来源并保留格式载荷", func(t *testing.T) {
		query := map[string]any{"match_all": map[string]any{}}
		for _, dependencies := range []any{[]string{"forged"}, map[string]any{"malformed": true}} {
			definition, err := DecodeQueryLogicalViewDraft(map[string]any{
				"query_format":        "dsl",
				"query":               query,
				"source_resource_ids": dependencies,
			})
			require.NoError(t, err)
			assert.Equal(t, QueryFormatDSL, definition.QueryFormat)
			assert.Equal(t, query, definition.Query)
			assert.Nil(t, definition.SourceResourceIDs)
		}
	})

	t.Run("保留查询格式自己的载荷校验", func(t *testing.T) {
		definition, err := DecodeQueryLogicalViewDraft(map[string]any{
			"query_format": "sql",
			"query":        "",
		})
		require.NoError(t, err)
		assert.Equal(t, "", definition.Query)
	})

	t.Run("拒绝空查询字段", func(t *testing.T) {
		definition, err := DecodeQueryLogicalViewDraft(map[string]any{
			"query_format": "dsl",
			"query":        nil,
		})
		require.ErrorContains(t, err, "query")
		assert.Nil(t, definition)
	})
}
