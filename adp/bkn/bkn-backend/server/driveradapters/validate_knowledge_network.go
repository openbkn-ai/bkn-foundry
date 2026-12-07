// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"net/http"
	"strings"

	libCommon "github.com/openbkn-ai/bkn-foundry/comm-go/common"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// validateKnowledgeNetwork validates required knowledge network fields.
func ValidateKN(ctx context.Context, kn *interfaces.KN) error {
	// Validate the ID.
	err := validateID(ctx, kn.KNID)
	if err != nil {
		return err
	}

	// Trim and validate the model name.
	kn.KNName = strings.TrimSpace(kn.KNName)
	err = validateObjectName(ctx, kn.KNName, interfaces.MODULE_TYPE_KN)
	if err != nil {
		return err
	}

	// Validate tags when provided.
	err = ValidateTags(ctx, kn.Tags)
	if err != nil {
		return err
	}

	// Trim tags and remove duplicates.
	kn.Tags = libCommon.TagSliceTransform(kn.Tags)

	// Validate that the branch is not empty.
	if kn.Branch == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.KnowledgeNetwork.InvalidParameter.Detail.BranchRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_NullParameter_Branch).
			WithErrorDetails(localizedText)
	}

	return nil
}

