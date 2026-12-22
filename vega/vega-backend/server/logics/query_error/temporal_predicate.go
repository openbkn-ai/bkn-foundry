// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package query_error

import (
	"context"
	"errors"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// TemporalFormatHTTPError exposes the supported date format and precision.
func TemporalFormatHTTPError(ctx context.Context, err error, invalidParameterCode string) *httperrors.HTTPError {
	var format *interfaces.TemporalFormatError
	if !errors.As(err, &format) {
		return nil
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, invalidParameterCode).
		WithErrorDetails(format.Error()).WithMetadata(map[string]any{
		"reason": interfaces.TemporalFormatErrorReason,
	})
}
