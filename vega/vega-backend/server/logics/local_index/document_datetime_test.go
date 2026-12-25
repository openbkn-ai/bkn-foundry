// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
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

func TestEncodeDocumentTemporalField(t *testing.T) {
	t.Run("encodes dates and instants in nested and literal paths", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/Los_Angeles") {
			return
		}
		instant := common.MillisTime{Time: time.Unix(0, -1).UTC()}
		buckets := []any{map[string]any{"day": "2026-03-08", "at": []any{instant, nil}}, nil}
		document := map[string]any{"details": buckets, "details.day": "2026-03-09"}
		require.NoError(t, EncodeDocumentTemporalField(document, &interfaces.Property{Name: "details.day", Type: interfaces.DataType_Date}))
		require.NoError(t, EncodeDocumentTemporalField(document, &interfaces.Property{Name: "details.at", Type: interfaces.DataType_Timestamp}))
		encoded, err := jsoncodec.Marshal(document)
		require.NoError(t, err)
		assert.JSONEq(t, `{"details":[{"day":"2026-03-08","at":["1969-12-31T23:59:59.999999999Z",null]},null],"details.day":"2026-03-09"}`, string(encoded))
		assert.Equal(t, []any{map[string]any{"day": "2026-03-08", "at": []any{instant, nil}}, nil}, buckets)
	})

	t.Run("rejects a numeric source value with an unknown timestamp unit", func(t *testing.T) {
		document := map[string]any{"at": json.Number("1704067200123456")}
		require.Error(t, EncodeDocumentTemporalField(document, &interfaces.Property{Name: "at", Type: interfaces.DataType_Datetime}))
		assert.Equal(t, json.Number("1704067200123456"), document["at"])
	})
}
