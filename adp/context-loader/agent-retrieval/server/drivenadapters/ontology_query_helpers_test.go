// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package drivenadapters

import (
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
)

// asHTTPError unwraps err into the rendered HTTP error the caller would see.
func asHTTPError(t *testing.T, err error) *httperrors.HTTPError {
	t.Helper()
	var he *httperrors.HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("expected *httperrors.HTTPError, got %T: %v", err, err)
	}
	if renderErr := he.Render(); renderErr != nil {
		t.Fatal(renderErr)
	}
	return he
}
