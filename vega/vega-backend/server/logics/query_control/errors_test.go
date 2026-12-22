// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package query_control

import (
	"context"
	"net/http"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCursorSessionCreateError(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		err     error
		details string
	}{
		{"account", errCursorAccountLimitReached, "per-account cursor session limit reached"},
		{"global", errCursorSessionLimitReached, "global cursor session limit reached"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := cursorSessionCreateError(context.Background(), testCase.err)
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, err, &httpErr)
			assert.Equal(t, http.StatusTooManyRequests, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Query_CursorSessionLimitExceeded, httpErr.ErrorCode)
			assert.Equal(t, testCase.details, httpErr.ErrorDetails)
		})
	}
}

func assertHTTPError(t *testing.T, err error, status int) {
	t.Helper()
	require.Error(t, err)

	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, status, httpErr.HTTPCode)
}
