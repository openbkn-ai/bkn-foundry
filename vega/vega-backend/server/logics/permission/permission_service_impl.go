// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package permission

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	mqclient "github.com/openbkn-ai/bkn-foundry/comm-go/mq"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"go.opentelemetry.io/otel/attribute"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics"
)

type PermissionServiceImpl struct {
	appSetting *common.AppSetting
	mqClient   mqclient.OpenBKNMQClient
	pa         interfaces.PermissionAccess
}

func NewPermissionServiceImpl(appSetting *common.AppSetting) interfaces.PermissionService {
	mqSetting := appSetting.MQSetting
	client, err := mqclient.NewOpenBKNMQClient(mqSetting.MQHost, mqSetting.MQPort,
		mqSetting.MQHost, mqSetting.MQPort, mqSetting.MQType,
		mqclient.UserInfo(mqSetting.Auth.Username, mqSetting.Auth.Password),
		mqclient.AuthMechanism(mqSetting.Auth.Mechanism),
	)
	if err != nil {
		logger.Fatal("failed to create a openbkn mq client:", err)
	}
	return &PermissionServiceImpl{
		appSetting: appSetting,
		mqClient:   client,
		pa:         logics.PA,
	}
}

func (ps *PermissionServiceImpl) CheckPermission(ctx context.Context, resource interfaces.PermissionResource, ops []string) error {
	requirements := make([]interfaces.PermissionRequirement, 0, len(ops))
	for _, operation := range ops {
		requirements = append(requirements, interfaces.PermissionRequirement{Resource: resource, Operation: operation})
	}
	return ps.RequirePermissions(ctx, requirements)
}

func (ps *PermissionServiceImpl) CheckPermissions(ctx context.Context,
	requirements []interfaces.PermissionRequirement) ([]interfaces.PermissionCheckResult, error) {
	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	if accountInfo.ID == "" || accountInfo.Type == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("Access denied: missing account ID or type")
	}
	if len(requirements) == 0 {
		return []interfaces.PermissionCheckResult{}, nil
	}

	response, err := ps.pa.CheckPermissions(ctx, interfaces.PermissionChecksRequest{
		AccessorID: accountInfo.ID,
		Checks:     requirements,
	})
	if err != nil {
		return nil, permissionFailure(ctx, "CheckPermissions", verrors.VegaBackend_InternalError_CheckPermissionFailed, err)
	}
	return response.Results, nil
}

func (ps *PermissionServiceImpl) RequirePermissions(ctx context.Context,
	requirements []interfaces.PermissionRequirement) error {
	results, err := ps.CheckPermissions(ctx, requirements)
	if err != nil {
		return err
	}
	for _, result := range results {
		if result.Allowed {
			continue
		}
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails(fmt.Sprintf("Access denied: insufficient permissions for %s on %s:%s",
				result.Operation, result.ResourceType, result.ResourceID))
	}
	return nil
}

func (ps *PermissionServiceImpl) UpsertResourceParents(ctx context.Context, resourceType, parentType string,
	items []interfaces.PermissionResourceParent) error {
	if len(items) == 0 {
		return nil
	}
	if err := ps.pa.UpsertResourceParents(ctx, resourceType, parentType, items); err != nil {
		return permissionFailure(ctx, "UpsertResourceParents", verrors.VegaBackend_InternalError_CreateResourcesFailed, err)
	}
	return nil
}

func (ps *PermissionServiceImpl) DeleteResourceParents(ctx context.Context, resourceType string, resourceIDs []string) error {
	if len(resourceIDs) == 0 {
		return nil
	}
	if err := ps.pa.DeleteResourceParents(ctx, resourceType, resourceIDs); err != nil {
		return permissionFailure(ctx, "DeleteResourceParents", verrors.VegaBackend_InternalError_DeleteResourcesFailed, err)
	}
	return nil
}

func (ps *PermissionServiceImpl) GetResourceParents(ctx context.Context, resourceType string,
	resourceIDs []string) (map[string]interfaces.PermissionResourceParent, error) {
	if len(resourceIDs) == 0 {
		return map[string]interfaces.PermissionResourceParent{}, nil
	}
	items, err := ps.pa.GetResourceParents(ctx, resourceType, resourceIDs)
	if err != nil {
		return nil, permissionFailure(ctx, "GetResourceParents", verrors.VegaBackend_InternalError_FilterResourcesFailed, err)
	}
	return items, nil
}

func (ps *PermissionServiceImpl) CreateResources(ctx context.Context, resources []interfaces.PermissionResource, ops []string) error {
	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	if accountInfo.ID == "" || accountInfo.Type == "" {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("Access denied: missing account ID or type")
	}

	allowOps := []interfaces.PermissionOperation{}
	for _, op := range ops {
		allowOps = append(allowOps, interfaces.PermissionOperation{
			Operation: op,
		})
	}

	policies := []interfaces.PermissionPolicy{}
	for _, resource := range resources {
		policies = append(policies, interfaces.PermissionPolicy{
			Accessor: interfaces.PermissionAccessor{
				Type: accountInfo.Type,
				ID:   accountInfo.ID,
			},
			Resource: resource,
			Operations: interfaces.PermissionPolicyOps{
				Allow: allowOps,
				Deny:  []interfaces.PermissionOperation{},
			},
		})
	}

	err := ps.pa.CreateResources(ctx, policies)
	if err != nil {
		return permissionFailure(ctx, "CreateResources", verrors.VegaBackend_InternalError_CreateResourcesFailed, err)
	}
	return nil
}

func (ps *PermissionServiceImpl) DeleteResources(ctx context.Context, resourceType string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	resources := []interfaces.PermissionResource{}
	for _, id := range ids {
		resources = append(resources, interfaces.PermissionResource{
			Type: resourceType,
			ID:   id,
		})
	}

	err := ps.pa.DeleteResources(ctx, resources)
	if err != nil {
		return permissionFailure(ctx, "DeleteResources", verrors.VegaBackend_InternalError_DeleteResourcesFailed, err)
	}
	return nil
}

func (ps *PermissionServiceImpl) UpdateResource(ctx context.Context, resource interfaces.PermissionResource) error {
	bytes, err := jsoncodec.Marshal(resource)
	if err != nil {
		return permissionFailure(ctx, "Encode permission resource", verrors.VegaBackend_InternalError_MarshalDataFailed, err)
	}

	err = ps.mqClient.Pub(interfaces.AUTHORIZATION_RESOURCE_NAME_MODIFY, bytes)
	if err != nil {
		return permissionFailure(ctx, "Publish permission resource update", verrors.VegaBackend_InternalError_UpdateResourceFailed, err)
	}

	return nil
}

func (ps *PermissionServiceImpl) FilterVisibleResources(ctx context.Context, resourceType string, ids []string,
	visibilityOperations []string, visibilityMatch string) (map[string]interfaces.PermissionResourceOps, error) {
	return ps.filterResources(ctx, resourceType, ids, visibilityOperations, visibilityMatch, false)
}

func (ps *PermissionServiceImpl) FilterVisibleResourcesWithOperations(ctx context.Context, resourceType string,
	ids []string, visibilityOperations []string, visibilityMatch string) (map[string]interfaces.PermissionResourceOps, error) {
	return ps.filterResources(ctx, resourceType, ids, visibilityOperations, visibilityMatch, true)
}

func (ps *PermissionServiceImpl) filterResources(ctx context.Context, resourceType string, ids []string,
	visibilityOperations []string, visibilityMatch string,
	includeOperations bool) (map[string]interfaces.PermissionResourceOps, error) {
	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	if accountInfo.ID == "" || accountInfo.Type == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails("Access denied: missing account ID or type")
	}

	if len(ids) == 0 {
		return map[string]interfaces.PermissionResourceOps{}, nil
	}

	resources := []interfaces.PermissionResource{}
	for _, id := range ids {
		resources = append(resources, interfaces.PermissionResource{
			ID:   id,
			Type: resourceType,
		})
	}

	matchResouces, err := ps.pa.FilterResources(ctx, interfaces.PermissionResourcesFilter{
		Accessor: interfaces.PermissionAccessor{
			ID:   accountInfo.ID,
			Type: accountInfo.Type,
		},
		Resources:         resources,
		Operations:        visibilityOperations,
		VisibilityMatch:   visibilityMatch,
		IncludeOperations: includeOperations,
	})
	if err != nil {
		return nil, permissionFailure(ctx, "FilterResources", verrors.VegaBackend_InternalError_FilterResourcesFailed, err)
	}

	idMap := map[string]interfaces.PermissionResourceOps{}
	for _, resourceOps := range matchResouces {
		idMap[resourceOps.ResourceID] = resourceOps
	}

	return idMap, nil
}

func permissionFailure(ctx context.Context, operation, code string, err error) *httperrors.HTTPError {
	var statusErr interface{ HTTPStatusCode() int }
	var dnsErr *net.DNSError
	var requestErr *url.Error
	var cause string
	switch {
	case errors.As(err, &statusErr):
		cause = fmt.Sprintf("upstream HTTP %d", statusErr.HTTPStatusCode())
	case errors.Is(err, context.DeadlineExceeded):
		cause = "dependency request timed out"
	case errors.Is(err, context.Canceled):
		cause = "dependency request canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		cause = "dependency connection refused"
	case errors.As(err, &dnsErr):
		cause = "dependency DNS lookup failed"
	case errors.As(err, &requestErr):
		cause = "dependency transport failure"
	case errors.Is(err, io.ErrUnexpectedEOF):
		cause = "dependency response body truncated"
	case errors.Is(err, interfaces.ErrInvalidSafeResponse):
		cause = "invalid bkn-safe response"
	default:
		message := err.Error()
		cause = fmt.Sprintf("dependency error type: %T, error_hash=sha256:%x, error_length=%d",
			err, sha256.Sum256([]byte(message)), len(message))
	}
	httpErr := httperrors.NewHTTPError(ctx, http.StatusInternalServerError, code).WithErrorDetails(map[string]any{})
	otellog.LogError(ctx, operation+" failed", httpErr, attribute.String("cause", cause))
	return httpErr
}
