// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/testutil"
)

func TestBootRejectsInvalidTimeZone(t *testing.T) {
	for _, test := range []struct {
		name string
		zone string
		want string
	}{
		{name: "empty", want: "TZ is required"},
		{name: "blank", zone: "  ", want: "leading or trailing whitespace"},
		{name: "surrounding whitespace", zone: " Asia/Shanghai ", want: "leading or trailing whitespace"},
		{name: "local alias", zone: "Local", want: "TZ must be a loadable named time zone"},
		{name: "fixed offset", zone: "+08:00", want: "TZ must be a loadable named time zone"},
		{name: "unknown name", zone: "Invalid/Zone", want: "TZ must be a loadable named time zone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if !testutil.RunInTimeZone(t, test.zone) {
				return
			}
			app, err := Boot(Options{})
			require.ErrorContains(t, err, test.want)
			require.Nil(t, app)
		})
	}
}
