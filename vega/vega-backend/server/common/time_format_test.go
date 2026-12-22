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

func TestDatetimeKeyText(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	for _, test := range []struct {
		name  string
		value any
		want  string
		ok    bool
	}{
		// 驱动以 UTC 承载 PostgreSQL timestamp 的墙上时间，不能换到部署时区。
		{name: "native wall clock carried as UTC", value: time.Date(2024, 1, 2, 3, 4, 5, 120000000, time.UTC), want: "2024-01-02 03:04:05.12", ok: true},
		{name: "native wall clock in server zone", value: time.Date(2024, 1, 2, 3, 4, 5, 0, time.FixedZone("CST", 8*3600)), want: "2024-01-02 03:04:05", ok: true},
		{name: "space separated text", value: "2024-01-02 03:04:05.000", want: "2024-01-02 03:04:05", ok: true},
		{name: "T separated text", value: []byte("2024-01-02T03:04:05.123456"), want: "2024-01-02 03:04:05.123456", ok: true},
		{name: "server zone offset", value: "2024-01-02T03:04:05+08:00", want: "2024-01-02 03:04:05", ok: true},
		{name: "UTC offset converts to server zone", value: "2024-01-01T19:04:05Z", want: "2024-01-02 03:04:05", ok: true},
		{name: "date only", value: "2024-01-02"},
		{name: "comma fraction", value: "2024-01-02 03:04:05,5"},
		{name: "beyond nanoseconds", value: "2024-01-02 03:04:05.1234567891"},
		{name: "invalid month", value: "2024-13-02 03:04:05"},
		{name: "number", value: int64(1704164645000)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := DatetimeKeyText(test.value)
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.want, got)
		})
	}
}
