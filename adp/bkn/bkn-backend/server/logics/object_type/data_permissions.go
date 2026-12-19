// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// EnrichDataPermissionModels uses the same resource metadata as object queries
// and the published mapping endpoint. Raw persisted mappings may omit field
// types. IndexStatus is only populated by response-time enrichment.
func (ots *objectTypeService) EnrichDataPermissionModels(ctx context.Context, objects []*interfaces.ObjectType) error {
	pending := make([]*interfaces.ObjectType, 0, len(objects))
	for _, object := range objects {
		if object != nil && object.IndexStatus == nil && object.DataSource != nil &&
			object.DataSource.Type == interfaces.DATA_SOURCE_TYPE_RESOURCE && object.DataSource.ID != "" {
			pending = append(pending, object)
		}
	}
	resources := ots.fetchObjectTypeResources(ctx, pending)
	for _, object := range pending {
		if err := ots.processObjectTypeDetails(ctx, object, resources); err != nil {
			return err
		}
	}
	return nil
}

// visiblePropertiesForModel applies the same combined decision to public
// metadata. Controlled objects must not go through the split property endpoint.
func (ots *objectTypeService) visiblePropertiesForModel(ctx context.Context, knID string, object *interfaces.ObjectType, names []string) ([]string, error) {
	resolver, combined := ots.ps.(queryinterfaces.DataPermissionsService)
	account, human := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if !combined || !human || (account.Type != interfaces.ACCESSOR_TYPE_USER && account.Type != "realname") {
		return ots.ps.FilterVisiblePropertyAccess(ctx, interfaces.KNChildResourceID(knID, object.OTID), names)
	}
	running, err := logics.ResolvePublishedBranch(ctx, knID, interfaces.KNBranchRequest{Branch: interfaces.MAIN_BRANCH})
	if err != nil {
		return nil, metadataDecisionError(ctx, err)
	}
	branch := object.Branch
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	version := ""
	if branch == running.Branch {
		if err := ots.EnrichDataPermissionModels(ctx, []*interfaces.ObjectType{object}); err != nil {
			return nil, metadataDecisionError(ctx, err)
		}
		raw, err := json.Marshal(object)
		if err != nil {
			return nil, metadataDecisionError(ctx, err)
		}
		var model queryinterfaces.ObjectType
		if err := json.Unmarshal(raw, &model); err != nil {
			return nil, metadataDecisionError(ctx, err)
		}
		token := ""
		if running.Versioned {
			token = running.Branch
		}
		version, err = queryinterfaces.DataPolicyModelVersionForToken(token, model)
		if err != nil {
			return nil, metadataDecisionError(ctx, err)
		}
	}
	properties := make([]string, 0, len(object.DataProperties))
	for _, property := range object.DataProperties {
		if property != nil {
			properties = append(properties, property.Name)
		}
	}
	ref := interfaces.KNChildResourceID(knID, object.OTID)
	response, err := resolver.ResolveDataPermissions(ctx, []queryinterfaces.DataPermissionsRequestItem{{
		PropertyLevelsRequestItem: queryinterfaces.PropertyLevelsRequestItem{ObjectTypeRef: ref, Properties: properties},
		ModelVersion:              version,
	}}, "")
	if err != nil {
		return nil, metadataDecisionError(ctx, err)
	}
	if len(response.Entries) != 1 || response.Entries[0].ObjectTypeRef != ref {
		return nil, metadataDecisionError(ctx, fmt.Errorf("incomplete metadata permission decision"))
	}
	visible := make(map[string]bool, len(properties))
	for _, property := range response.Entries[0].Properties {
		visible[property.Name] = property.Level != queryinterfaces.PropertyAccessNone
	}
	result := make([]string, 0, len(names))
	for _, name := range names {
		if visible[name] {
			result = append(result, name)
		}
	}
	return result, nil
}

func metadataDecisionError(ctx context.Context, err error) error {
	var typed *httperrors.HTTPError
	if errors.As(err, &typed) {
		return typed
	}
	return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable, berrors.BknBackend_InternalError_CheckPermissionFailed).WithErrorDetails("object metadata permission decision unavailable")
}
