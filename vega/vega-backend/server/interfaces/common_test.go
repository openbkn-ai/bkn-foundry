// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEntityMetadataJSON(t *testing.T) {
	metadata := EntityMetadata{
		ID:          "example-id",
		Name:        "Example",
		Tags:        []string{"example"},
		Description: "Example description",
	}
	models := map[string]any{
		"resource":         Resource{EntityMetadata: metadata},
		"resource summary": ResourceSummary{EntityMetadata: metadata},
		"catalog":          Catalog{EntityMetadata: metadata},
		"catalog summary":  CatalogSummary{EntityMetadata: metadata},
	}
	for name, model := range models {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(model)
			require.NoError(t, err)

			var payload map[string]any
			require.NoError(t, json.Unmarshal(data, &payload))
			assert.Equal(t, "example-id", payload["id"])
			assert.Equal(t, "Example", payload["name"])
			assert.Equal(t, []any{"example"}, payload["tags"])
			assert.Equal(t, "Example description", payload["description"])
			assert.NotContains(t, payload, "EntityMetadata")
			assert.NotContains(t, payload, "entity_metadata")
		})
	}
}

func TestIsBuiltinAdmin(t *testing.T) {
	assert.False(t, IsBuiltinAdmin(context.Background()))

	userCtx := context.WithValue(context.Background(), ACCOUNT_INFO_KEY, AccountInfo{ID: "user-1"})
	assert.False(t, IsBuiltinAdmin(userCtx))

	adminCtx := context.WithValue(context.Background(), ACCOUNT_INFO_KEY, AccountInfo{ID: ADMIN_ACCOUNT_ID})
	assert.True(t, IsBuiltinAdmin(adminCtx))
}
