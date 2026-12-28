// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package index

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestFormatDatetimeMillis(t *testing.T) {
	t.Run("recognizes calendar text and signed epoch values", func(t *testing.T) {
		values := []any{[]byte("2024-01-01T13:14:15.123456789"), "2024-02", json.Number("-1")}
		formatted := FormatDatetimeMillis(values, "").([]any)
		assert.Equal(t, 123456789, formatted[0].(common.MillisTime).Nanosecond())
		encoded, err := jsoncodec.Marshal(formatted)
		require.NoError(t, err)
		assert.JSONEq(t, `["2024-01-01T13:14:15.123Z","2024-02-01T00:00:00Z","1969-12-31T23:59:59.999Z"]`, string(encoded))
		assert.Equal(t, []byte("2024-01-01T13:14:15.123456789"), values[0])
	})

	t.Run("applies the default mapping format order to stored and incoming values", func(t *testing.T) {
		values := []any{"2026", json.Number("2026"), json.Number("2026.0"), json.Number("1760445296123.0"), json.Number("-1.5"), "1234567890"}
		formatted := FormatDatetimeMillis(values, "")
		assert.Equal(t, formatted, FormatDatetimeMillis(values, defaultDateFormat))
		read := make([]any, len(values))
		property := &interfaces.Property{Type: interfaces.DataType_Datetime}
		for i, value := range values {
			var err error
			read[i], err = FormatTemporalResultValue(value, property, time.UTC)
			require.NoError(t, err)
		}
		const expected = `["2026-01-01T00:00:00Z","2026-01-01T00:00:00Z","1970-01-01T00:00:02.026Z","2025-10-14T12:34:56.123Z","1969-12-31T23:59:59.998Z","1970-01-15T06:56:07.89Z"]`
		encoded, err := jsoncodec.Marshal(formatted)
		require.NoError(t, err)
		assert.JSONEq(t, expected, string(encoded))
		encoded, err = jsoncodec.Marshal(read)
		require.NoError(t, err)
		assert.JSONEq(t, `["2026-01-01T00:00:00Z","2026-01-01T00:00:00Z","1970-01-01T00:00:02.026Z","2025-10-14T12:34:56.123Z","1969-12-31T23:59:59.9985Z","1970-01-15T06:56:07.89Z"]`, string(encoded))
	})

	t.Run("accepts a space separator only through a declared format", func(t *testing.T) {
		value := []byte("2024-01-01 13:14:15.123456789")
		assert.Equal(t, value, FormatDatetimeMillis(value, ""))
		instant, ok := FormatDatetimeMillis(value, "yyyy-MM-dd HH:mm:ss.SSSSSSSSS").(common.MillisTime)
		require.True(t, ok)
		assert.Equal(t, "2024-01-01T13:14:15.123Z", instant.Format(common.RFC3339FixedMillisLayout))
	})

	t.Run("uses the declared format to disambiguate text", func(t *testing.T) {
		value := "20240101"
		converted := FormatDatetimeMillis(value, "yyyyMMdd||epoch_millis")
		instant, ok := converted.(common.MillisTime)
		require.True(t, ok)
		assert.Equal(t, "2024-01-01T00:00:00.000Z", instant.Format(common.RFC3339FixedMillisLayout))
		assert.Equal(t, value, FormatDatetimeMillis(value, "ddMMyyyy||epoch_millis"))
	})

	t.Run("uses the declared epoch unit for text and numbers", func(t *testing.T) {
		for _, value := range []any{"1704067200", json.Number("1704067200")} {
			converted := FormatDatetimeMillis(value, "epoch_second")
			instant, ok := converted.(common.MillisTime)
			require.True(t, ok)
			assert.Equal(t, "2024-01-01T00:00:00.000Z", instant.Format(common.RFC3339FixedMillisLayout))
		}
	})

	t.Run("preserves unsupported representations", func(t *testing.T) {
		for _, value := range []any{
			nil, []any(nil), "", json.Number("1.1234567"), json.Number("1e3"),
			"2024-01-01T00:00:00.1234567890Z", json.Number("9223372036854775807"),
		} {
			assert.Equal(t, value, FormatDatetimeMillis(value, ""))
		}
	})
}
