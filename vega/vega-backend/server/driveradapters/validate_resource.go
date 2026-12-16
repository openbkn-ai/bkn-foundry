// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

// ValidateCreateResourceRequest 统一校验创建请求及当前允许手动创建的资源类别。
func ValidateCreateResourceRequest(ctx context.Context, req *interfaces.CreateResourceRequest) error {
	if err := validateResourceRequestBase(ctx, req.EntityMetadata); err != nil {
		return err
	}
	if err := validateCreateResourceCategory(ctx, req.Category); err != nil {
		return err
	}
	if err := validateResourceCatalogID(ctx, req.CatalogID); err != nil {
		return err
	}
	if err := resourcelogic.ValidateResourceCreateSchema(ctx, req); err != nil {
		return err
	}
	if req.Category == interfaces.ResourceCategoryAPI && (req.APIEffectType != interfaces.APIEffectRead || req.APIDefinition == nil || len(req.SchemaDefinition) == 0) {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("API resource creation requires api_effect_type=read, api_definition and non-empty schema_definition")
	}
	return nil
}

// ValidateUpdateResourceRequest validates the path and the editable Resource metadata.
func ValidateUpdateResourceRequest(ctx context.Context, req *interfaces.UpdateResourceRequest, pathID string) error {
	if req.ID == "" {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails("id is required in the request body")
	}
	if req.ID != pathID {
		return httperrors.NewHTTPError(ctx, http.StatusConflict, verrors.VegaBackend_InvalidParameter_ID).
			WithErrorDetails(fmt.Sprintf("path id %q != body id %q", pathID, req.ID))
	}
	if err := validateResourceRequestBase(ctx, req.EntityMetadata); err != nil {
		return err
	}
	return validateExpectedUpdateTime(ctx, req.ExpectedUpdateTime)
}

func validateResourceCatalogID(ctx context.Context, catalogID string) error {
	if strings.TrimSpace(catalogID) == "" {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_CatalogID)
	}
	return nil
}

func validateResourceRequestBase(ctx context.Context, metadata interfaces.EntityMetadata) error {
	if err := validateID(ctx, metadata.ID); err != nil {
		return err
	}
	if err := validateName(ctx, metadata.Name); err != nil {
		return err
	}
	if err := ValidateTags(ctx, metadata.Tags); err != nil {
		return err
	}
	if err := validateDescription(ctx, metadata.Description); err != nil {
		return err
	}
	return nil
}

func ValidateResourceListQueryParams(ctx context.Context, params interfaces.ResourcesQueryParams) error {
	if err := validateResourceCategoryQueryParam(ctx, params.Category); err != nil {
		return err
	}
	if err := validateResourceStatusQueryParam(ctx, params.Status); err != nil {
		return err
	}
	return validateResourceDiscoverStatusQueryParam(ctx, params.LastDiscoverStatus)
}

// validateCreateResourceCategory enforces the business boundary that only
// dataset、logical_view 和兼容 Catalog 下的 api 可经 REST API 手动创建。
// Other categories must be produced by a discover task.
func validateCreateResourceCategory(ctx context.Context, category string) error {
	switch category {
	case interfaces.ResourceCategoryDataset,
		interfaces.ResourceCategoryLogicalView,
		interfaces.ResourceCategoryAPI:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_CategoryNotCreatable).
			WithErrorDetails(fmt.Sprintf("category %q cannot be created via API; only 'dataset', 'logical_view' and 'api' are allowed, other categories must be created via discover task", category))
	}
}

func validateResourceCategoryQueryParam(ctx context.Context, category string) error {
	if category == "" {
		return nil
	}

	switch category {
	case interfaces.ResourceCategoryTable,
		interfaces.ResourceCategoryFile,
		interfaces.ResourceCategoryFileset,
		interfaces.ResourceCategoryAPI,
		interfaces.ResourceCategoryMetric,
		interfaces.ResourceCategoryTopic,
		interfaces.ResourceCategoryIndex,
		interfaces.ResourceCategoryLogicalView,
		interfaces.ResourceCategoryDataset:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("invalid category: %s", category))
	}
}

func validateResourceStatusQueryParam(ctx context.Context, status string) error {
	if status == "" {
		return nil
	}

	switch status {
	case interfaces.ResourceStatusActive,
		interfaces.ResourceStatusDeprecated,
		interfaces.ResourceStatusStale:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("invalid status: %s", status))
	}
}

func validateResourceDiscoverStatusQueryParam(ctx context.Context, status string) error {
	if status == "" {
		return nil
	}

	switch status {
	case interfaces.DiscoverStatusError,
		interfaces.DiscoverStatusMissing,
		interfaces.DiscoverStatusNew,
		interfaces.DiscoverStatusRestored,
		interfaces.DiscoverStatusUnchanged,
		interfaces.DiscoverStatusUpdated:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("invalid last_discover_status: %s", status))
	}
}
