// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permission

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	permissionaccess "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/drivenadapters/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

type dataPermissionsService struct {
	access interfaces.DataPermissionsAccess
}

func NewDataPermissionsService(settings *common.AppSetting) interfaces.DataPermissionsService {
	return &dataPermissionsService{access: permissionaccess.NewDataPermissionsAccess(settings)}
}

func (s *dataPermissionsService) ResolveDataPermissions(ctx context.Context, items []interfaces.DataPermissionsRequestItem, expected string) (interfaces.DataPermissionsResponse, error) {
	caller, ok := interfaces.RowFilterCallerFromContext(ctx)
	if !ok || !rowFilterUserSubject(caller.Type) {
		return interfaces.DataPermissionsResponse{}, permissionDenied(ctx, "data permission caller is missing or not a user")
	}
	if s == nil || s.access == nil {
		return interfaces.DataPermissionsResponse{}, permissionUnavailable(ctx, fmt.Errorf("data permission access is not configured"))
	}
	response, err := s.access.ResolveDataPermissions(ctx, interfaces.DataPermissionsRequest{
		AccessorID: caller.ID, Items: items, ExpectedDecisionDigest: expected,
	})
	if err != nil {
		var conflict *permissionaccess.DataPermissionConflictError
		if errors.As(err, &conflict) {
			return interfaces.DataPermissionsResponse{}, httperrors.NewHTTPError(ctx, http.StatusConflict, httperrors.PublicError_Conflict).
				WithErrorDetails(conflict.Error())
		}
		return interfaces.DataPermissionsResponse{}, permissionUnavailable(ctx, err)
	}
	if err := ValidateDataPermissions(items, response); err != nil {
		return interfaces.DataPermissionsResponse{}, permissionUnavailable(ctx, err)
	}
	return response, nil
}

func ValidateDataPermissions(items []interfaces.DataPermissionsRequestItem, response interfaces.DataPermissionsResponse) error {
	if strings.TrimSpace(response.DecisionDigest) == "" || len(items) != len(response.Entries) {
		return fmt.Errorf("data permission response shape mismatch")
	}
	for i, entry := range response.Entries {
		item := items[i]
		if err := validateRowFilterResponse([]string{item.ObjectTypeRef}, []interfaces.RowFilterDecisionEntry{entry.RowFilterDecisionEntry}); err != nil {
			return err
		}
		if err := validatePropertyLevelResponse([]interfaces.PropertyLevelsRequestItem{item.PropertyLevelsRequestItem}, []interfaces.PropertyLevelsDecisionEntry{{
			ObjectTypeRef: entry.ObjectTypeRef, Properties: entry.Properties,
		}}); err != nil {
			return err
		}
		if !entry.BaseLevel.Valid() {
			return fmt.Errorf("invalid data permission base level")
		}
		if control := entry.Control; control != nil {
			if control.ObjectTypeRef != item.ObjectTypeRef || (!control.RowManaged && !control.ColumnManaged) ||
				control.Revision == "" || control.ModelVersion == "" || control.ModelVersion != item.ModelVersion {
				return fmt.Errorf("invalid data permission control")
			}
		}
	}
	return nil
}
