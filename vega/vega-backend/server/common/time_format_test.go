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

func TestMillisTimeMarshalJSON(t *testing.T) {
	location := time.FixedZone("", 20700)
	for _, tc := range []struct {
		name  string
		nanos int
		want  string
	}{
		{name: "whole second", nanos: 0, want: `"2026-01-02T03:04:05+05:45"`},
		{name: "sub-millisecond", nanos: 999999, want: `"2026-01-02T03:04:05+05:45"`},
		{name: "trailing zero", nanos: 120999999, want: `"2026-01-02T03:04:05.12+05:45"`},
		{name: "three digits", nanos: 123456789, want: `"2026-01-02T03:04:05.123+05:45"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := MillisTime{Time: time.Date(2026, 1, 2, 3, 4, 5, tc.nanos, location)}
			raw, err := json.Marshal(value)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(raw))
			assert.Equal(t, tc.nanos, value.Nanosecond())
		})
	}
}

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

func TestInterpretWallClock(t *testing.T) {
	t.Run("使用部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		native := time.Date(2024, time.February, 1, 9, 30, 0, 123456789, time.UTC)
		got, err := InterpretWallClock(native)
		require.NoError(t, err)
		assert.Equal(t, "2024-02-01T09:30:00.123456789+08:00", got.Format(time.RFC3339Nano))
	})

	t.Run("wall clock follows time.Date across an offset change", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		skipped := time.Date(2026, time.March, 8, 2, 30, 0, 123456000, time.UTC)
		location, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		want := time.Date(2026, time.March, 8, 2, 30, 0, 123456000, location)
		got, err := InterpretWallClock(skipped)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("a native value already in the deployment zone retains its instant", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		location, err := ServerLocation()
		require.NoError(t, err)
		first := time.Date(2026, time.November, 1, 5, 30, 0, 123456789, time.UTC).In(location)
		second := first.Add(time.Hour)
		require.Equal(t, first.Format(DatetimeLayout), second.Format(DatetimeLayout))
		for _, value := range []time.Time{first, second} {
			got, err := InterpretWallClock(value)
			require.NoError(t, err)
			assert.Equal(t, value, got)
		}
	})

	t.Run("无效部署时区", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		got, err := InterpretWallClock(time.Date(2026, time.August, 13, 9, 30, 0, 0, time.UTC))
		assert.True(t, got.IsZero())
		assert.ErrorAs(t, err, new(*interfaces.ServerTimeZoneError))
	})
}

func TestTimeInServerLocation(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	native := time.Date(2024, time.February, 1, 9, 30, 0, 123456789, time.UTC)
	got, err := TimeInServerLocation(native)
	require.NoError(t, err)
	assert.True(t, got.Equal(native))
	assert.Equal(t, "2024-02-01T17:30:00.123456789+08:00", got.Format(time.RFC3339Nano))

	_, err = TimeInServerLocation(time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC))
	assert.ErrorIs(t, err, errInvalidCalendar)
}
