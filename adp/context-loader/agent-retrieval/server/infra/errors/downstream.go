// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package errors

import (
	"errors"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// DownstreamError is a downstream service's standard error envelope, returned to
// the caller as-is: the downstream status, error_code, description, error_details
// and metadata. Both REST and MCP render Envelope, so a tool error has one shape.
//
// Unwrap returns Legacy, the wrapped *httperrors.HTTPError this service used to
// return for the same failure, so in-process classifiers that match on it
// (permission guidance, run_cypher failure stages, status checks) keep working.
type DownstreamError struct {
	HTTPCode int
	Envelope httperrors.BaseError
	Legacy   *httperrors.HTTPError
}

// NewDownstreamError returns the downstream failure when body is the standard
// error envelope (non-empty error_code). Otherwise it returns nil and the caller
// keeps its generic dependency error.
func NewDownstreamError(httpCode int, body []byte, legacy *httperrors.HTTPError) *DownstreamError {
	var envelope httperrors.BaseError
	if len(body) == 0 || jsoncodec.Unmarshal(body, &envelope) != nil || envelope.ErrorCode == "" {
		return nil
	}
	return &DownstreamError{HTTPCode: httpCode, Envelope: envelope, Legacy: legacy}
}

// Error is the JSON error envelope, the same text a REST caller receives.
func (e *DownstreamError) Error() string {
	text, err := jsoncodec.MarshalString(e.Envelope)
	if err != nil {
		return e.Envelope.ErrorCode
	}
	return text
}

func (e *DownstreamError) Unwrap() error {
	if e.Legacy == nil {
		return nil
	}
	return e.Legacy
}

// AsDownstreamError finds a DownstreamError in err's chain.
func AsDownstreamError(err error) (*DownstreamError, bool) {
	var downstream *DownstreamError
	if errors.As(err, &downstream) && downstream != nil {
		return downstream, true
	}
	return nil, false
}
