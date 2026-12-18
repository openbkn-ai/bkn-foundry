// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCalendarValue(t *testing.T) {
	t.Run("使用部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		parsed, recognized, err := ParseCalendarValue("2026-08-13 09:30:00")
		require.NoError(t, err)
		assert.True(t, recognized)
		assert.Equal(t, "2026-08-13T09:30:00+08:00", parsed.Time.Format(time.RFC3339))

		_, recognized, err = ParseCalendarValue("2026-02-30")
		assert.True(t, recognized)
		assert.ErrorIs(t, err, errInvalidCalendar)

		_, recognized, err = ParseCalendarValue("1704067200000.5")
		assert.True(t, recognized)
		assert.ErrorIs(t, err, errInvalidCalendar)
	})

	t.Run("无效部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		_, recognized, err := ParseCalendarValue("2026-08-13 09:30:00")
		assert.False(t, recognized)
		assert.ErrorAs(t, err, new(*interfaces.ServerTimeZoneError))
	})

	t.Run("DATE retains its calendar day", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Pacific/Apia") {
			return
		}
		parsed, recognized, err := ParseCalendarValue("2011-12-30")
		require.NoError(t, err)
		assert.True(t, recognized)
		assert.True(t, parsed.DateOnly)
		assert.Equal(t, "2011-12-30", parsed.WallClockText())
	})
}

func TestFormatCalendarResult(t *testing.T) {
	t.Run("使用部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		native := time.Date(2024, time.February, 1, 9, 30, 0, 123456789, time.FixedZone("", 0))

		for _, test := range []struct {
			name      string
			value     any
			wallClock bool
			want      string
		}{
			{name: "literal offset", value: "2024-01-31T21:00:00.123456789Z", want: "2024-02-01T05:00:00.123456789+08:00"},
			{name: "explicit offset in wall clock text", value: "2024-01-31T21:00:00.123456789Z", wallClock: true, want: "2024-02-01T05:00:00.123456789+08:00"},
			{name: "wall clock text", value: []byte("2024-02-01 05:00:00.123456789"), want: "2024-02-01T05:00:00.123456789+08:00"},
			{name: "native wall clock", value: native, wallClock: true, want: "2024-02-01T09:30:00.123456789+08:00"},
			{name: "native absolute time", value: native, want: "2024-02-01T17:30:00.123456789+08:00"},
			{name: "integer epoch", value: json.Number("-1"), want: "1970-01-01T07:59:59.999+08:00"},
			{name: "eight digit epoch string", value: "20240101", want: "1970-01-01T13:37:20.101+08:00"},
			{name: "date without time", value: "2024-02-01"},
			{name: "fractional epoch", value: json.Number("1704067200000.5")},
			{name: "unrepresentable epoch", value: json.Number("9223372036854775807")},
		} {
			t.Run(test.name, func(t *testing.T) {
				got, err := FormatCalendarResult(test.value, test.wallClock)
				if test.want == "" {
					assert.ErrorIs(t, err, errInvalidCalendar)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, test.want, got)
			})
		}
	})

	t.Run("nonexistent wall clock", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		skipped := time.Date(2026, time.March, 8, 2, 30, 0, 123456000, time.UTC)
		for _, value := range []any{skipped, "2026-03-08 02:30:00.123456", []byte("2026-03-08T02:30:00.123456")} {
			got, err := FormatCalendarResult(value, true)
			assert.NoError(t, err, "%T", value)
			assert.Equal(t, "2026-03-08T02:30:00.123456", got, "%T", value)
		}

		got, err := FormatCalendarResult(skipped, false)
		require.NoError(t, err)
		assert.Equal(t, "2026-03-07T21:30:00.123456-05:00", got)

		location, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		want, err := time.ParseInLocation("2006-01-02T15:04:05", "2026-03-08T02:30:00.123456", location)
		require.NoError(t, err)
		parsed, recognized, err := ParseCalendarValue("2026-03-08T02:30:00.123456")
		assert.True(t, recognized)
		require.NoError(t, err)
		assert.True(t, want.Equal(parsed.Time))
	})

	t.Run("无效部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		got, err := FormatCalendarResult("2026-08-13 09:30:00", false)
		assert.Empty(t, got)
		assert.ErrorAs(t, err, new(*interfaces.ServerTimeZoneError))
	})
}
