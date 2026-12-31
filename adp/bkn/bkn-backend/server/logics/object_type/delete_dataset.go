// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

// Deleting an object type keeps its Dataset, unless the request asks to delete that too (#3847).

// GetBoundDataset is the Dataset the object type is bound to, or nil. A Dataset that a kind of the
// object type keeps is left out: the kind decides what becomes of it.
func (ots *objectTypeService) GetBoundDataset(ctx context.Context, knID, branch, otID string) (*interfaces.BoundDataset, error) {
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, []string{otID}); err != nil {
		return nil, err
	}
	if err := ots.ps.CheckPermission(ctx, interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otID),
		[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL}); err != nil {
		return nil, err
	}
	objectType, err := ots.ota.GetObjectTypeByID(ctx, nil, knID, branch, otID)
	if err != nil {
		return nil, logics.PreserveHTTPError(ctx, err, berrors.BknBackend_ObjectType_InternalError_GetObjectTypeByIDFailed)
	}
	if !hasData(objectType) || logics.KeepsResource(objectType) {
		return nil, nil
	}
	lookup := ots.fetchObjectTypeResources(ctx, []*interfaces.ObjectType{objectType})[objectType.DataSource.ID]
	resource, err := lookup.resourceFor(objectType)
	if err != nil && !interfaces.IsVegaForbidden(err) {
		logger.Errorf("Read the data of object type %s of network %s failed: %s", otID, knID, err.Error())
		return nil, httperrors.NewHTTPError(ctx, http.StatusBadGateway, berrors.BknBackend_ObjectType_InternalError).
			WithErrorDetails(newDatasetText(ctx, "DeleteDatasetReadFailed", map[string]any{"objectType": objectType.OTName}))
	}
	if resource == nil || resource.Category != interfaces.ResourceCategoryDataset {
		return nil, nil
	}

	usages, err := ots.dataResourceUsages(ctx, resource.ID, func(usage *interfaces.DataResourceUsage) bool {
		return usage.Kind == interfaces.MODULE_TYPE_OBJECT_TYPE && usage.KNID == knID && usage.Branch == branch && usage.ID == otID
	})
	if err != nil {
		return nil, err
	}
	dataset := &interfaces.BoundDataset{ID: resource.ID, Name: resource.Name, Usages: usages}
	// Read with the network's proxy account, the Dataset is one the caller has no permission on.
	readByCaller := lookup.proxyChildren == nil
	if readByCaller {
		dataset.CatalogID, dataset.RowCount = resource.CatalogID, resource.RowCount
		if catalog, err := ots.vbs.GetCatalogByID(ctx, resource.CatalogID); err != nil {
			logger.Warnf("Read catalog %s of Dataset %s failed: %s", resource.CatalogID, resource.ID, err.Error())
		} else if catalog != nil {
			dataset.CatalogName = catalog.Name
		}
	}
	switch {
	case resource.Builtin:
		dataset.KeptReason = interfaces.DatasetKeptPlatformData
	case !readByCaller || !slices.Contains(resource.Operations, interfaces.OPERATION_TYPE_DELETE):
		dataset.KeptReason = interfaces.DatasetKeptForbidden
	case len(usages.Entries) > 0 || usages.HasHidden:
		dataset.KeptReason = interfaces.DatasetKeptInUse
	default:
		dataset.Deletable = true
	}
	return dataset, nil
}

// DatasetToDelete refuses to delete an object type together with a Dataset that has to stay.
func (ots *objectTypeService) DatasetToDelete(ctx context.Context, knID, branch, otID string) (*interfaces.BoundDataset, error) {
	dataset, err := ots.GetBoundDataset(ctx, knID, branch, otID)
	if err != nil {
		return nil, err
	}
	if dataset == nil {
		return nil, newDatasetInvalid(ctx, "DeleteDatasetNone", nil)
	}
	if dataset.Deletable {
		return dataset, nil
	}
	status, key, args := http.StatusConflict, "", map[string]any{"dataset": dataset.Name}
	switch dataset.KeptReason {
	case interfaces.DatasetKeptForbidden:
		status, key = http.StatusForbidden, "DeleteDatasetForbidden"
	case interfaces.DatasetKeptPlatformData:
		key = "DeleteDatasetPlatformData"
	default:
		key = "DeleteDatasetInUseHidden"
		if users := usageNames(dataset.Usages.Entries); users != "" {
			key, args["users"] = "DeleteDatasetInUse", users
		}
	}
	return nil, httperrors.NewHTTPError(ctx, status, berrors.BknBackend_ObjectType_DatasetNotDeletable).
		WithErrorDetails(newDatasetText(ctx, key, args))
}

// usageNames lists usages for a message, as "network / object type (version)".
func usageNames(usages []*interfaces.DataResourceUsage) string {
	names := make([]string, 0, len(usages))
	for _, usage := range usages {
		name := usage.KNName + " / " + usage.Name
		if usage.Branch != interfaces.MAIN_BRANCH {
			name += " (" + usage.Branch + ")"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// DeleteUnusedDataset deletes the Dataset of an object type that has just been deleted. The object
// type stays deleted whatever happens here, so a Dataset that is kept is an answer, not an error.
func (ots *objectTypeService) DeleteUnusedDataset(ctx context.Context, dataset *interfaces.BoundDataset) *interfaces.DeletedDataset {
	result := &interfaces.DeletedDataset{ID: dataset.ID, Name: dataset.Name}
	// Another save may have bound the Dataset since it was looked at.
	usages, err := ots.storedUsages(ctx, dataset.ID)
	if err == nil && len(usages) > 0 {
		result.KeptReason = interfaces.DatasetKeptInUse
		return result
	}
	if err == nil {
		err = ots.vbs.DeleteResource(ctx, dataset.ID)
	}
	if err != nil && vegaStatus(err) != http.StatusNotFound {
		logger.Errorf("Delete Dataset %s of a deleted object type failed: %s", dataset.ID, err.Error())
		result.KeptReason = interfaces.DatasetKeptFailed
		return result
	}
	result.Deleted = true
	return result
}

// GetDataResourceUsages lists who uses a data resource, for the person about to delete it.
func (ots *objectTypeService) GetDataResourceUsages(ctx context.Context, resourceID string) (*interfaces.DataResourceUsages, error) {
	return ots.dataResourceUsages(ctx, resourceID, func(*interfaces.DataResourceUsage) bool { return false })
}

func (ots *objectTypeService) storedUsages(ctx context.Context, resourceID string) ([]*interfaces.DataResourceUsage, error) {
	objectTypes, err := ots.ota.ListDataResourceUsages(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	relationTypes, err := ots.nr.RTA.ListDataResourceUsages(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	return append(objectTypes, relationTypes...), nil
}

// dataResourceUsages are the stored usages without those of leaveOut, as far as the caller may see them.
func (ots *objectTypeService) dataResourceUsages(ctx context.Context, resourceID string,
	leaveOut func(*interfaces.DataResourceUsage) bool) (*interfaces.DataResourceUsages, error) {
	failed := func(err error) error {
		logger.Errorf("List the usages of data resource %s failed: %s", resourceID, err.Error())
		return logics.PreserveHTTPError(ctx, err, berrors.BknBackend_ObjectType_InternalError)
	}
	stored, err := ots.storedUsages(ctx, resourceID)
	if err != nil {
		return nil, failed(err)
	}
	stored = slices.DeleteFunc(stored, leaveOut)

	operations := map[string]map[string]interfaces.PermissionResourceOps{}
	for _, kind := range []string{interfaces.RESOURCE_TYPE_OBJECT_TYPE, interfaces.RESOURCE_TYPE_RELATION_TYPE} {
		var ids []string
		for _, usage := range stored {
			if usage.Kind == kind && permission.ValidateKNChildAuthorizationIDs(ctx, usage.KNID, []string{usage.ID}) == nil {
				ids = append(ids, interfaces.KNChildResourceID(usage.KNID, usage.ID))
			}
		}
		if len(ids) == 0 {
			continue
		}
		slices.Sort(ids)
		if operations[kind], err = permission.FilterKNChildResourceIDsWithAnyOperation(ctx, ots.ps, kind, slices.Compact(ids)); err != nil {
			return nil, failed(err)
		}
	}

	result := &interfaces.DataResourceUsages{Entries: []*interfaces.DataResourceUsage{}}
	var knIDs []string
	for _, usage := range stored {
		allowed, visible := operations[usage.Kind][interfaces.KNChildResourceID(usage.KNID, usage.ID)]
		// A draft is shown only to those who may change it.
		if !visible || usage.Branch == interfaces.DRAFT_BRANCH && !slices.Contains(allowed.Operations, interfaces.OPERATION_TYPE_MODIFY) {
			result.HasHidden = true
			continue
		}
		result.Entries = append(result.Entries, usage)
		knIDs = append(knIDs, usage.KNID)
	}
	if len(knIDs) == 0 {
		return result, nil
	}
	slices.Sort(knIDs)
	networks, err := ots.kna.GetKNNamesByIDs(ctx, slices.Compact(knIDs), interfaces.MAIN_BRANCH)
	if err != nil {
		return nil, failed(err)
	}
	names := make(map[string]string, len(networks))
	for _, network := range networks {
		names[network.ID] = network.Name
	}
	for _, usage := range result.Entries {
		usage.KNName = names[usage.KNID]
	}
	return result, nil
}
