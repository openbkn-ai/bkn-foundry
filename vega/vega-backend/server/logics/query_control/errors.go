// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package query_control

import (
	"context"
	"errors"
	"net/http"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

var errCursorSessionLimitReached = errors.New("cursor session limit reached")
var errCursorAccountLimitReached = errors.New("account cursor session limit reached")
var errCursorSessionAlreadyRegistered = errors.New("cursor session is already registered")
var errCursorSessionBusy = errors.New("cursor session is busy")
var errCursorSessionNotFound = errors.New("cursor session not found")
var errCursorSessionForbidden = errors.New("cursor session belongs to another account")

func cursorSessionCreateError(ctx context.Context, err error) error {
	if errors.Is(err, errCursorSessionForbidden) {
		return cursorOwnerMismatch(ctx)
	}
	if errors.Is(err, errCursorAccountLimitReached) {
		return httperrors.NewHTTPError(ctx, http.StatusTooManyRequests, verrors.VegaBackend_Query_CursorSessionLimitExceeded).
			WithErrorDetails("per-account cursor session limit reached")
	}
	if errors.Is(err, errCursorSessionLimitReached) {
		return httperrors.NewHTTPError(ctx, http.StatusTooManyRequests, verrors.VegaBackend_Query_CursorSessionLimitExceeded).
			WithErrorDetails("global cursor session limit reached")
	}
	return err
}

func queryCursorAcquisitionResult(ctx context.Context, session *interfaces.CursorSession, err error) (*interfaces.CursorSession, error) {
	switch {
	case errors.Is(err, errCursorSessionForbidden):
		return nil, cursorOwnerMismatch(ctx)
	case errors.Is(err, errCursorSessionBusy):
		return session, cursorInUseError(ctx)
	case err != nil:
		return nil, CursorNotFoundError(ctx)
	default:
		return session, nil
	}
}

func sourceCursorInvalidationError(err error) bool {
	var failure *httperrors.HTTPError
	return errors.As(err, &failure) && (failure.HTTPCode == http.StatusForbidden || failure.HTTPCode == http.StatusNotFound || failure.HTTPCode == http.StatusConflict || failure.ErrorCode == verrors.VegaBackend_Query_MultiCatalogNotSupported)
}

func cursorOwnerMismatch(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusForbidden, verrors.VegaBackend_Query_InvalidParameter).
		WithErrorDetails("cursor does not belong to the current account")
}

func cursorInUseError(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorInUse).
		WithErrorDetails("cursor is in use, please retry later")
}

// CursorNotFoundError reports a cursor that cannot be resumed.
func CursorNotFoundError(ctx context.Context) error {
	return httperrors.NewHTTPError(ctx, http.StatusNotFound, verrors.VegaBackend_Query_InvalidParameter).
		WithErrorDetails("cursor not found or expired")
}

func cursorResourceChangedError(ctx context.Context, details string) error {
	return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_Query_CursorResourceChanged).
		WithErrorDetails(details)
}
