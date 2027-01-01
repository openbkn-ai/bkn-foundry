// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTimeZone(t *testing.T) {
	for _, tt := range []struct {
		name   string
		zone   string
		offset int
	}{
		{"+00:00", "UTC", 0},
		{"-00:00", "UTC", 0},
		{" UTC ", "UTC", 0},
		{"+08:00", "+08:00", 8 * 3600},
		{"+05:45", "+05:45", 5*3600 + 45*60},
		{"-05:30", "-05:30", -(5*3600 + 30*60)},
		{"+23:59", "+23:59", 23*3600 + 59*60},
		{"Asia/Shanghai", "Asia/Shanghai", 8 * 3600},
	} {
		t.Run(tt.name, func(t *testing.T) {
			location, err := ParseTimeZone(tt.name)
			require.NoError(t, err)
			require.NotNil(t, location)
			assert.Equal(t, tt.zone, location.String())
			_, offset := time.Date(2026, time.January, 2, 12, 0, 0, 0, location).Zone()
			assert.Equal(t, tt.offset, offset)
		})
	}
	for _, name := range []string{"", " ", "Local", " Local ", "SYSTEM", "+01:60", "+8:00", "-5:30", "+0800", "+24:00", "+08-00", "Invalid/Zone"} {
		location, err := ParseTimeZone(name)
		require.Error(t, err, name)
		assert.Nil(t, location)
	}
}

func TestValidateServerTimeZone(t *testing.T) {
	for _, zone := range []string{"UTC", "Asia/Shanghai"} {
		t.Run(zone, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, zone) {
				return
			}
			require.NoError(t, ValidateServerTimeZone())
			assert.Equal(t, zone, ServerTimeZone())
		})
	}
	t.Run("rejects a mismatch with the initialized local time zone", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Asia/Shanghai") {
			return
		}
		require.Equal(t, "Asia/Shanghai", time.Local.String())
		t.Setenv("TZ", "UTC")
		require.ErrorContains(t, ValidateServerTimeZone(), "TZ must be a loadable named time zone")
	})
}
