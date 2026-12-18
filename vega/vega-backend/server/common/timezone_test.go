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

func TestServerTimeZone(t *testing.T) {
	t.Run("默认 UTC", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "") {
			return
		}
		assert.Equal(t, "UTC", ServerTimeZone())
		location, err := ServerLocation()
		require.NoError(t, err)
		assert.Same(t, time.UTC, location)
	})
}

func TestServerLocation(t *testing.T) {
	t.Run("有效配置只解析一次", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, " Asia/Shanghai ") {
			return
		}
		assert.Equal(t, "Asia/Shanghai", ServerTimeZone())
		location, err := ServerLocation()
		require.NoError(t, err)
		assert.Equal(t, "Asia/Shanghai", location.String())

		repeatedLocation, err := ServerLocation()
		require.NoError(t, err)
		assert.Same(t, location, repeatedLocation)
	})

	t.Run("保留配置错误", func(t *testing.T) {
		if !testutil.RunInTimeZone(t, "Invalid/Zone") {
			return
		}
		location, err := ServerLocation()
		require.Error(t, err)
		assert.Nil(t, location)
		assert.Equal(t, "Invalid/Zone", ServerTimeZone())

		repeatedLocation, repeatedErr := ServerLocation()
		assert.Nil(t, repeatedLocation)
		assert.ErrorIs(t, repeatedErr, err)
	})
}
