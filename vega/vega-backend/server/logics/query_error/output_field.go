// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE for the full text.

package query_error

import (
	"context"
	"errors"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// OutputFieldHTTPError maps a public field binding or projection error to its HTTP error code.
func OutputFieldHTTPError(ctx context.Context, err error) *httperrors.HTTPError {
	var output *interfaces.OutputFieldError
	if !errors.As(err, &output) {
		return nil
	}
	code := verrors.VegaBackend_Query_InvalidParameter_OutputField
	switch output.Reason {
	case interfaces.OutputFieldUnsupported:
		code = verrors.VegaBackend_Query_UnsupportedOutputField
	case interfaces.OutputFieldNoneQueryable:
		code = verrors.VegaBackend_Query_NoQueryableFields
	case interfaces.OutputFieldAliasConflict:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(output.Error()).WithMetadata(map[string]any{"reason": string(output.Reason)})
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, code).WithErrorDetails(output.Error())
}
