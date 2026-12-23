// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

func TestNormalizeDocumentDatetimeField(t *testing.T) {
	t.Run("normalizes literal and nested paths for the same field", func(t *testing.T) {
		details := map[string]any{"at": "2024-01-01T00:00:01.123456Z"}
		document := map[string]any{
			"details.at": "2024-01-01T00:00:00.987654Z",
			"details":    details,
		}
		NormalizeDocumentDatetimeField(document, "details.at", "")
		encoded, err := jsoncodec.Marshal(document)
		require.NoError(t, err)
		assert.JSONEq(t, `{"details.at":"2024-01-01T00:00:00.987Z","details":{"at":"2024-01-01T00:00:01.123Z"}}`, string(encoded))
		assert.Equal(t, "2024-01-01T00:00:01.123456Z", details["at"])
	})

	t.Run("resolves dotted object prefixes inside arrays without mutating input", func(t *testing.T) {
		measurements := []any{nil, map[string]any{
			"memory.stats": map[string]any{"at": int64(1760445296123), "label": "peak"},
		}}
		document := map[string]any{"site.metrics": measurements}
		NormalizeDocumentDatetimeField(document, "site.metrics.memory.stats.at", "")
		encoded, err := jsoncodec.Marshal(document)
		require.NoError(t, err)
		assert.JSONEq(t, `{"site.metrics":[null,{"memory.stats":{"at":"2025-10-14T12:34:56.123Z","label":"peak"}}]}`, string(encoded))
		assert.Equal(t, []any{nil, map[string]any{
			"memory.stats": map[string]any{"at": int64(1760445296123), "label": "peak"},
		}}, measurements)
	})

	t.Run("missing and non-object branches do not create fields", func(t *testing.T) {
		details := []any{nil, "text", map[string]any{"label": "value"}}
		document := map[string]any{"details": details}
		NormalizeDocumentDatetimeField(document, "details.at", "")
		assert.Equal(t, map[string]any{"details": details}, document)
	})
}
