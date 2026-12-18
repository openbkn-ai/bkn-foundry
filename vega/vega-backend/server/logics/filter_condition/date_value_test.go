// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package filter_condition

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTemporalValue(t *testing.T) {
	t.Run("date comparisons preserve the clock for datetime input", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		dateOnly, err := ParseTemporalValue(interfaces.DataType_Date, "2026-10-19")
		require.NoError(t, err)
		assert.Equal(t, "2026-10-19", dateOnly)

		instant, err := ParseTemporalValue(interfaces.DataType_Date, "2026-10-18 20:00:00.123456789Z")
		require.NoError(t, err)
		require.IsType(t, time.Time{}, instant)
		assert.Equal(t, "2026-10-19T04:00:00.123456789+08:00", instant.(time.Time).Format(time.RFC3339Nano))
	})

	t.Run("equivalent clocks have one canonical representation", func(t *testing.T) {
		for _, value := range []any{"12:00:00.1", "12:00:00.100", "12:00:00.100000000", time.Date(2026, 10, 19, 12, 0, 0, 100000000, time.UTC)} {
			got, err := ParseTemporalValue(interfaces.DataType_Time, value)
			require.NoError(t, err)
			assert.Equal(t, "12:00:00.1", got)
		}
	})
	t.Run("fractional precision", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		for _, kind := range []string{interfaces.DataType_Datetime, interfaces.DataType_Time} {
			prefixes := []string{"14:30:00"}
			suffixes := []string{""}
			if kind == interfaces.DataType_Datetime {
				prefixes = []string{"2026-10-19 14:30:00", "2026-10-19T14:30:00", "2026-10-19T14:30:00", "2026-10-19T14:30:00"}
				suffixes = []string{"", "+08:00", "Z", ""}
			}
			for i, prefix := range prefixes {
				for _, fraction := range []string{"", ".1", ".12", ".123", ".1234", ".0000", ".12345", ".123456", ".1234567", ".12345678", ".123456789"} {
					parsed, err := ParseTemporalValue(kind, prefix+fraction+suffixes[i])
					require.NoError(t, err)
					if kind == interfaces.DataType_Time {
						clock, err := time.Parse(common.TimeLayout, prefix+fraction)
						require.NoError(t, err)
						assert.Equal(t, clock.Format(common.TimeLayout), parsed)
					} else {
						want, parseErr := time.Parse(common.TimeLayout, "14:30:00"+fraction)
						require.NoError(t, parseErr)
						assert.Equal(t, want.Nanosecond(), parsed.(time.Time).Nanosecond())
					}
				}
				for _, fraction := range []string{".1234567891", ".0000000000"} {
					parsed, err := ParseTemporalValue(kind, prefix+fraction+suffixes[i])
					require.ErrorContains(t, err, "9 fractional digits")
					assert.Nil(t, parsed)
					var temporalErr *interfaces.TemporalFormatError
					require.ErrorAs(t, err, &temporalErr)
				}
			}
		}
	})

	midnight := time.Date(2026, 10, 18, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, fieldType, zone string
		value                 any
		want                  time.Time
	}{
		{"local datetime", "datetime", "Asia/Shanghai", "2026-10-19 00:00:00", midnight},
		{"date-only datetime", "datetime", "Asia/Shanghai", "2026-10-19", midnight},
		{"UTC datetime", "datetime", "UTC", "2026-10-19 00:00:00", midnight.Add(8 * time.Hour)},
		{"fractional seconds", "datetime", "Asia/Shanghai", "2026-10-19 00:00:00.123", midnight.Add(123 * time.Millisecond)},
		{"T local datetime", "datetime", "Asia/Shanghai", "2026-10-19T00:00:00", midnight},
		{"T local nanoseconds", "datetime", "Asia/Shanghai", "2026-10-19T00:00:00.123456789", midnight.Add(123456789 * time.Nanosecond)},
		{"explicit offset", "datetime", "UTC", "2026-10-19T00:00:00+08:00", midnight},
		{"UTC offset", "datetime", "Asia/Shanghai", "2026-10-18T16:00:00Z", midnight},
		{"milliseconds", "datetime", "UTC", midnight.UnixMilli(), midnight},
		{"float milliseconds", "datetime", "UTC", float64(midnight.UnixMilli()), midnight},
		{"JSON milliseconds", "datetime", "UTC", json.Number("1792339200000"), midnight},
		{"string milliseconds", "datetime", "UTC", "1792339200000", midnight},
		{"native time", "datetime", "UTC", midnight, midnight},
		{"epoch zero", "datetime", "UTC", 0, time.UnixMilli(0)},
		{"negative epoch", "datetime", "UTC", -1, time.UnixMilli(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, tc.zone) {
				return
			}
			got, err := ParseTemporalValue(tc.fieldType, tc.value)
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(got.(time.Time)), "want %v, got %v", tc.want, got)
			assert.Equal(t, tc.want.Nanosecond(), got.(time.Time).Nanosecond())
		})
	}
	t.Run("invalid datetime values", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "UTC") {
			return
		}
		for _, value := range []any{"2026-10-19T00:00:00+24:00", "2026-10-19T00:00:00+08:60", json.Number("9007199254740993.0"), "9223372036854775808", "20261019", "2026-02-30 00:00:00", "2026-02-30T00:00:00", "", nil, true, 1.5, math.Inf(1), math.NaN(), uint64(math.MaxUint64), []any{1}, json.Number("9223372036854775808")} {
			got, err := ParseTemporalValue(interfaces.DataType_Datetime, value)
			require.Error(t, err, "value: %v", value)
			if got != nil {
				assert.True(t, got.(time.Time).IsZero())
			}
			assert.Contains(t, err.Error(), "invalid datetime")
		}
	})
	t.Run("daylight saving time gap", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "America/New_York") {
			return
		}
		location, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		want, err := time.ParseInLocation(time.DateTime, "2026-03-08 02:30:00", location)
		require.NoError(t, err)
		got, err := ParseTemporalValue(interfaces.DataType_Datetime, "2026-03-08 02:30:00")
		require.NoError(t, err)
		assert.True(t, want.Equal(got.(time.Time)))
	})

	t.Run("invalid deployment time zone", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "invalid/zone") {
			return
		}
		_, err := ParseTemporalValue(interfaces.DataType_Datetime, "2026-10-19 00:00:00")
		require.ErrorContains(t, err, "server time zone")
	})
}

func TestValidateHavingTemporalValues(t *testing.T) {
	t.Run("timestamp accepts calendar text and integer epoch milliseconds", func(t *testing.T) {
		fields := map[string]*interfaces.Property{"created": {Name: "created", Type: interfaces.DataType_Timestamp}}
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "max"},
			Having:      &interfaces.HavingClause{Field: "__value", Operation: ">=", Value: "2026-10-19T00:00:00.1234567890Z"},
		}
		var temporalErr *interfaces.TemporalFormatError
		require.ErrorAs(t, ValidateHavingTemporalValues(params, fields), &temporalErr)
		for _, value := range []any{"2026-10-19T00:00:00.123456789Z", "2026-10-19T00:00:00,123456000Z", "1792339200000", " +001 ", json.Number("1792339200000")} {
			params.Having.Value = value
			require.NoError(t, ValidateHavingTemporalValues(params, fields))
			assert.Equal(t, value, params.Having.Value)
		}
		for _, value := range []any{"soon", "NaN", "0x1p10", "1_000", "1e999", true,
			"1704067200000.5", "1792339200000.0000000000", " +001.25e3 ", json.Number("1704067200000.5"), json.Number("1e3"), 1.5} {
			params.Having.Value = value
			require.ErrorAs(t, ValidateHavingTemporalValues(params, fields), &temporalErr)
		}
	})

	t.Run("validate datetime formats", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		field := &interfaces.Property{Name: "created", Type: interfaces.DataType_Datetime}
		fields := map[string]*interfaces.Property{"created": field}
		params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "min"}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-10-19"}}
		require.NoError(t, ValidateHavingTemporalValues(params, fields))
		params.Having.Value = []any{"2026-10-19 00:00:00", "2026-02-30"}
		require.ErrorContains(t, ValidateHavingTemporalValues(params, fields), "invalid datetime")
		params.Having.Value = "2026-10-19 00:00:00.123456789"
		require.NoError(t, ValidateHavingTemporalValues(params, fields))
		assert.Equal(t, "2026-10-19 00:00:00.123456789", params.Having.Value)
	})
	t.Run("invalid deployment time zone", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "invalid/zone") {
			return
		}
		fields := map[string]*interfaces.Property{"created": {Name: "created", Type: interfaces.DataType_Datetime}}
		params := &interfaces.ResourceDataQueryParams{
			Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "min"},
			Having:      &interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-10-19 00:00:00.123456789"},
		}
		var zoneErr *interfaces.ServerTimeZoneError
		require.ErrorAs(t, ValidateHavingTemporalValues(params, fields), &zoneErr)
	})

	t.Run("validate fractional precision", func(t *testing.T) {
		fields := map[string]*interfaces.Property{"created": {Name: "created", Type: interfaces.DataType_Datetime}}
		for _, aggr := range []string{"min", "max"} {
			params := &interfaces.ResourceDataQueryParams{Aggregation: &interfaces.Aggregation{Property: "created", Aggr: aggr}, Having: &interfaces.HavingClause{Field: "__value", Operation: ">", Value: "2026-10-19T00:00:00.1234567891Z"}}
			require.ErrorContains(t, ValidateHavingTemporalValues(params, fields), "9 fractional digits")
			params.Having.Value = []any{"2026-10-19T00:00:00.123Z", "2026-10-19T00:00:00.0000000000Z"}
			require.ErrorContains(t, ValidateHavingTemporalValues(params, fields), "9 fractional digits")
			params.Having.Value = "2026-10-19T00:00:00.123456789Z"
			require.NoError(t, ValidateHavingTemporalValues(params, fields))
			params.Having.Field = "count(*)"
			params.Having.Value = 1.123456
			require.NoError(t, ValidateHavingTemporalValues(params, fields))
		}
		require.NoError(t, ValidateHavingTemporalValues(&interfaces.ResourceDataQueryParams{}, fields))
	})
}

func TestNormalizeHavingTemporalValues(t *testing.T) {
	if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
		return
	}
	for _, fieldType := range []string{interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp} {
		t.Run(fieldType, func(t *testing.T) {
			values := []string{"2026-10-19", "2026-10-19T04:00:00.123456000"}
			params := &interfaces.ResourceDataQueryParams{
				Aggregation: &interfaces.Aggregation{Property: "created", Aggr: "max"},
				Having:      &interfaces.HavingClause{Field: "__value", Operation: "range", Value: values},
			}
			fields := map[string]*interfaces.Property{"created": {Name: "created", Type: fieldType}}
			normalized, err := NormalizeHavingTemporalValues(params, fields)
			require.NoError(t, err)
			require.NotSame(t, params, normalized)
			assert.Equal(t, values, params.Having.Value)
			got := normalized.Having.Value.([]any)
			require.Len(t, got, 2)
			operand, recognized, err := CalendarSQLValue(got[1])
			require.NoError(t, err)
			require.True(t, recognized)
			temporal, ok := operand.(*sb.TemporalLiteral)
			require.True(t, ok)
			assert.Equal(t, values[1], temporal.WallClockText())
			rebuilt, err := NormalizeHavingTemporalValues(normalized, fields)
			require.NoError(t, err)
			assert.Equal(t, normalized.Having.Value, rebuilt.Having.Value)

			params.Having.Value = []string{values[0], "now"}
			_, err = NormalizeHavingTemporalValues(params, fields)
			require.ErrorAs(t, err, new(*interfaces.TemporalFormatError))
			params.Having.Value = " NOW "
			_, err = NormalizeHavingTemporalValues(params, fields)
			require.ErrorAs(t, err, new(*interfaces.TemporalFormatError))
		})
	}
}
