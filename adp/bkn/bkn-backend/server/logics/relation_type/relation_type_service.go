// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package relation_type

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/codes"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/batchindex"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

var (
	rtServiceOnce sync.Once
	rtService     interfaces.RelationTypeService
)

type relationTypeService struct {
	appSetting *common.AppSetting
	db         *sql.DB
	cga        interfaces.ConceptGroupAccess
	mfs        interfaces.ModelFactoryService
	ots        interfaces.ObjectTypeService
	ps         interfaces.PermissionService
	nr         *logics.NetworkRelations
	rta        interfaces.RelationTypeAccess
	ums        interfaces.UserMgmtService
	vbs        interfaces.VegaBackendService
}

func NewRelationTypeService(appSetting *common.AppSetting) interfaces.RelationTypeService {
	rtServiceOnce.Do(func() {
		rtService = &relationTypeService{
			appSetting: appSetting,
			db:         logics.DB,
			cga:        logics.CGA,
			mfs:        model_factory.NewModelFactoryService(appSetting, logics.MFA),
			ots:        object_type.NewObjectTypeService(appSetting),
			ps:         permission.NewPermissionService(appSetting),
			nr:         logics.NewNetworkRelations(),
			rta:        logics.RTA,
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			vbs:        vega_backend.NewVegaBackendService(appSetting, logics.VBA),
		}
	})
	return rtService
}

func (rts *relationTypeService) CheckRelationTypeExistByID(ctx context.Context, knID string, branch string, rtID string) (string, bool, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("校验关系类[%s]的存在性", rtID))
	defer span.End()

	rtName, exist, err := rts.rta.CheckRelationTypeExistByID(ctx, knID, branch, rtID)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("按ID[%s]获取关系类失败", rtID), err)
		return "", exist, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_CheckRelationTypeIfExistFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return rtName, exist, nil
}

func (rts *relationTypeService) CreateRelationTypes(ctx context.Context, tx *sql.Tx,
	relationTypes []*interfaces.RelationType, mode string, strictMode bool) (ids []string, err error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Create relation type")
	defer span.End()
	ctx, parentTracker, trackerOwner := permission.WithResourceParentTracker(ctx)
	defer func() {
		if trackerOwner && err != nil {
			_ = parentTracker.Cleanup(ctx, rts.ps)
		}
	}()

	// 0. Begin the transaction.
	if tx == nil {
		tx, err = rts.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if len(relationTypes) > 0 {
			if err = logics.GuardDefinitionWrite(ctx, tx, relationTypes[0].KNID, relationTypes[0].Branch, false); err != nil {
				_ = tx.Rollback()
				return []string{}, err
			}
		}
		// 0.1 On failure.
		defer func() {
			switch err {
			case nil:
				// Commit the transaction.
				err = tx.Commit()
				if err != nil {
					otellog.LogError(ctx, "CreateRelationType Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, "CreateRelationType Transaction Commit Success")
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "CreateRelationType Transaction Rollback Error", err)
				}
			}
		}()
	}

	currentTime := time.Now().UnixMilli()
	for _, relationType := range relationTypes {
		relationType.RTID, err = permission.PrepareKNChildResourceID(ctx, relationType.RTID)
		if err != nil {
			return nil, err
		}
		if err = permission.ValidateKNChildAuthorizationIDs(ctx, relationType.KNID, []string{relationType.RTID}); err != nil {
			return nil, err
		}

		accountInfo := interfaces.AccountInfo{}
		if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
			accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
		}
		relationType.Creator = accountInfo
		relationType.Updater = accountInfo

		relationType.CreateTime = currentTime
		relationType.UpdateTime = currentTime

		// Validate existence when source or target object type IDs are provided.
		err = rts.validateDependency(ctx, tx, relationType, strictMode, nil)
		if err != nil {
			return []string{}, err
		}
		if err = validateDeclarations(ctx, relationType); err != nil {
			return []string{}, err
		}

		bknRel := logics.ToBKNRelationType(relationType)
		relationType.BKNRawContent = bknsdk.SerializeRelationType(bknRel)
	}

	if len(relationTypes) > 0 {
		if err = rts.refuseKindRelations(ctx, relationTypes[0].KNID, relationTypes[0].Branch, relationTypes, nil); err != nil {
			return []string{}, err
		}
	}
	createRelationTypes, updateRelationTypes, err := rts.handleRelationTypeImportMode(ctx, mode, relationTypes)
	if err != nil {
		return []string{}, err
	}
	if !permission.KNImportPermissionPrechecked(ctx) {
		if len(createRelationTypes) > 0 {
			if err = rts.ps.CheckPermission(ctx, interfaces.PermissionResource{
				Type: interfaces.RESOURCE_TYPE_KN,
				ID:   relationTypes[0].KNID,
			}, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
				return []string{}, err
			}
		}
		updateIDs := make([]string, 0, len(updateRelationTypes))
		for _, relationType := range updateRelationTypes {
			updateIDs = append(updateIDs, relationType.RTID)
		}
		if err = permission.CheckKNChildBatchPermission(ctx, rts.ps,
			interfaces.RESOURCE_TYPE_RELATION_TYPE, relationTypes[0].KNID, updateIDs,
			interfaces.OPERATION_TYPE_MODIFY); err != nil {
			return []string{}, err
		}
	}
	// After the permission check: the refusal lists stored declarations, which only a caller allowed
	// to modify these relation types may see.
	if err = rts.checkOverwriteKeepsDeclarations(ctx, updateRelationTypes, false); err != nil {
		return []string{}, err
	}
	if err = rts.nr.SaveRefusal(ctx, relationTypes[0].KNID, relationTypes[0].Branch,
		logics.SavedDefinitions{RelationTypes: append(append([]*interfaces.RelationType{}, createRelationTypes...), updateRelationTypes...)},
		berrors.BknBackend_RelationType_InvalidParameter_Declarations, berrors.BknBackend_RelationType_InternalError); err != nil {
		return []string{}, err
	}

	// 1. Create the model.
	rtIDs := make([]string, 0, len(createRelationTypes))
	for _, relationType := range createRelationTypes {
		rtIDs = append(rtIDs, relationType.RTID)
	}
	if len(createRelationTypes) == 1 {
		err = rts.rta.CreateRelationType(ctx, tx, createRelationTypes[0])
		if err != nil {
			logger.Errorf("CreateRelationType error: %s", err.Error())
			span.SetStatus(codes.Error, "创建关系类失败")
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).
				WithErrorDetails(err.Error())
		}
	} else if len(createRelationTypes) > 1 {
		err = rts.rta.CreateRelationTypes(ctx, tx, createRelationTypes)
		if err != nil {
			logger.Errorf("CreateRelationTypes error: %s", err.Error())
			span.SetStatus(codes.Error, "Batch create relation types failed")
			if _, duplicate := common.DatabaseUniqueConstraint(err); duplicate {
				return []string{}, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_RelationType_RelationTypeIDExisted).
					WithErrorDetails("One or more relation type IDs already exist")
			}
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).
				WithErrorDetails(err.Error())
		}
	}
	parentItems := interfaces.KNChildResourceParents(relationTypes[0].KNID, rtIDs)
	if err = rts.ps.UpsertResourceParents(ctx, interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.RESOURCE_TYPE_KN, parentItems); err != nil {
		return []string{}, err
	}
	permission.TrackResourceParents(ctx, interfaces.RESOURCE_TYPE_RELATION_TYPE,
		interfaces.RESOURCE_TYPE_KN, parentItems)

	// Update. Modify on these relation types was checked above, or by the trusted caller that marked
	// the save prechecked, such as an event class saving its own system relation (#3462).
	if len(updateRelationTypes) == 1 {
		err = rts.updateRelationType(ctx, tx, updateRelationTypes[0], strictMode, false, true)
		if err != nil {
			return []string{}, err
		}
	} else if len(updateRelationTypes) > 1 {
		err = rts.rta.UpdateRelationTypes(ctx, tx, updateRelationTypes)
		if err != nil {
			logger.Errorf("UpdateRelationTypes error: %s", err.Error())
			span.SetStatus(codes.Error, "Batch update relation types failed")
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).
				WithErrorDetails(err.Error())
		}
	}

	insetRelationTypes := createRelationTypes
	insetRelationTypes = append(insetRelationTypes, updateRelationTypes...)
	err = rts.InsertDatasetData(ctx, insetRelationTypes)
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "关系类索引写入失败")
		return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return rtIDs, nil
}

// CheckOverwriteDeclarations lists what an overwrite import of relationTypes would clear, and
// records the definitions it would write for the network check, before the import writes anything.
// See the object type service.
func (rts *relationTypeService) CheckOverwriteDeclarations(ctx context.Context, knID string, branch string,
	relationTypes []*interfaces.RelationType, mode string) error {
	if len(relationTypes) == 0 {
		return nil
	}
	for _, relationType := range relationTypes {
		relationType.KNID = knID
		relationType.Branch = branch
	}
	creates, updates, err := rts.handleRelationTypeImportMode(ctx, mode, relationTypes)
	if err != nil {
		return err
	}
	if err = rts.checkOverwriteKeepsDeclarations(ctx, updates, !permission.KNImportPermissionPrechecked(ctx)); err != nil {
		return err
	}
	_, err = rts.nr.CheckSave(ctx, knID, branch,
		logics.SavedDefinitions{RelationTypes: append(append([]*interfaces.RelationType{}, creates...), updates...)})
	return err
}

// ValidateRelationTypes authorizes the validation request and checks dependency
// existence without writing to the database.
func (rts *relationTypeService) ValidateRelationTypes(ctx context.Context, knID string, branch string,
	relationTypes []*interfaces.RelationType, strictMode bool, batch *interfaces.BatchIDIndex, mode string) error {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ValidateRelationTypes")
	defer span.End()

	if len(relationTypes) == 0 {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	var err error
	if !permission.DependencyValidationPermissionPrechecked(ctx) {
		err = rts.ps.CheckPermission(ctx, interfaces.PermissionResource{
			Type: interfaces.RESOURCE_TYPE_KN,
			ID:   knID,
		}, []string{interfaces.OPERATION_TYPE_MODIFY})
		if err != nil {
			return err
		}
	}
	ctx = permission.WithDependencyValidationPermissionPrechecked(ctx)
	creates, updates, err := rts.handleRelationTypeImportMode(ctx, mode, relationTypes)
	if err != nil {
		return err
	}
	if err = rts.checkOverwriteKeepsDeclarations(ctx, updates, !permission.KNImportPermissionPrechecked(ctx)); err != nil {
		return err
	}

	for _, relationType := range relationTypes {
		relationType.KNID = knID
		relationType.Branch = branch
		err = rts.validateDependency(ctx, nil, relationType, strictMode, batch)
		if err != nil {
			return err
		}
		if err = validateDeclarations(ctx, relationType); err != nil {
			return err
		}
	}

	if err = rts.nr.SaveRefusal(ctx, knID, branch,
		logics.SavedDefinitions{RelationTypes: append(append([]*interfaces.RelationType{}, creates...), updates...)},
		berrors.BknBackend_RelationType_InvalidParameter_Declarations, berrors.BknBackend_RelationType_InternalError); err != nil {
		return err
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (rts *relationTypeService) ListRelationTypes(ctx context.Context,
	query interfaces.RelationTypesQueryParams) ([]*interfaces.RelationType, int, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "查询关系类列表")
	defer span.End()

	// Fall back to the main branch when branch is empty. Relation type lookup does this already, but source and target name lookup does not.
	// An empty branch would match f_branch = empty and return no rows, leaving SourceObjectType and TargetObjectType empty.
	if query.Branch == "" {
		query.Branch = interfaces.MAIN_BRANCH
	}
	listQuery := query
	listQuery.Offset = 0
	listQuery.Limit = -1
	relationTypes, err := rts.rta.ListRelationTypes(ctx, listQuery)
	if err != nil {
		logger.Errorf("ListRelationTypes error: %s", err.Error())
		span.SetStatus(codes.Error, "List relation types error")

		return []*interfaces.RelationType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}
	if interfaces.IsAuthorizationResourceCatalog(ctx) {
		total := len(relationTypes)
		return permission.PaginateKNChildCandidates(relationTypes, query.Offset, query.Limit), total, nil
	}

	// Filter by the relation types themselves, then by their endpoints, and page only after both:
	// total_count and every page have to count what the caller can actually see.
	var operationMap map[string]interfaces.PermissionResourceOps
	relationTypes, _, operationMap, err = permission.FilterAndPaginateKNChildrenWithOperations(ctx, rts.ps,
		interfaces.RESOURCE_TYPE_RELATION_TYPE, query.KNID, relationTypes,
		func(relationType *interfaces.RelationType) string { return relationType.RTID }, 0, -1)
	if err != nil {
		return []*interfaces.RelationType{}, 0, err
	}
	relationTypes, err = rts.withVisibleEndpoints(ctx, query.KNID, relationTypes)
	if err != nil {
		return []*interfaces.RelationType{}, 0, err
	}
	total := len(relationTypes)
	relationTypes = permission.PaginateKNChildCandidates(relationTypes, query.Offset, query.Limit)
	for _, relationType := range relationTypes {
		relationType.Operations = operationMap[interfaces.KNChildResourceID(query.KNID, relationType.RTID)].Operations
	}
	if len(relationTypes) == 0 {
		span.SetStatus(codes.Ok, "")
		return relationTypes, total, nil
	}

	if !interfaces.IsObjectReferenceEnrichmentDeferred(ctx) {
		objectTypeIDs := make([]string, 0, len(relationTypes)*2)
		for _, relationType := range relationTypes {
			objectTypeIDs = append(objectTypeIDs, relationType.SourceObjectTypeID, relationType.TargetObjectTypeID)
		}

		objectTypeMap, err := rts.ots.GetObjectTypesMapByIDs(ctx, query.KNID, query.Branch,
			common.DuplicateSlice(objectTypeIDs), false)
		if err != nil {
			return []*interfaces.RelationType{}, 0, err
		}

		// Populate source and target object type names for the current relation type page.
		for _, relationType := range relationTypes {
			sourceObj := objectTypeMap[relationType.SourceObjectTypeID]
			targetObj := objectTypeMap[relationType.TargetObjectTypeID]

			if sourceObj != nil {
				relationType.SourceObjectType = interfaces.SimpleObjectType{
					OTID:   relationType.SourceObjectTypeID,
					OTName: sourceObj.OTName,
					Icon:   sourceObj.Icon,
					Color:  sourceObj.Color,
				}
			}
			if targetObj != nil {
				relationType.TargetObjectType = interfaces.SimpleObjectType{
					OTID:   relationType.TargetObjectTypeID,
					OTName: targetObj.OTName,
					Icon:   targetObj.Icon,
					Color:  targetObj.Color,
				}
			}
		}
	}

	if !interfaces.IsAccountNameEnrichmentDeferred(ctx) {
		accountInfos := make([]*interfaces.AccountInfo, 0, len(relationTypes)*2)
		for _, relationType := range relationTypes {
			accountInfos = append(accountInfos, &relationType.Creator, &relationType.Updater)
		}

		err = rts.ums.GetAccountNames(ctx, accountInfos)
		if err != nil {
			span.SetStatus(codes.Error, "GetAccountNames error")

			return []*interfaces.RelationType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
		}
	}

	span.SetStatus(codes.Ok, "")
	return relationTypes, total, nil
}

func (rts *relationTypeService) GetRelationTypesByIDs(ctx context.Context, knID string, branch string, rtIDs []string) ([]*interfaces.RelationType, error) {
	// Get relation types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询关系类[%v]信息", rtIDs))
	defer span.End()

	rtIDs = common.DuplicateSlice(rtIDs)
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, rtIDs); err != nil {
		return nil, err
	}
	metricExecution := permission.IsMetricExecutionModelRead(ctx)
	if metricExecution {
		if err := permission.CheckKNChildBatchPermission(ctx, rts.ps, interfaces.RESOURCE_TYPE_RELATION_TYPE,
			knID, rtIDs, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
			return nil, err
		}
	}
	var err error

	// De-duplicate IDs before querying.
	rtIDs = common.DuplicateSlice(rtIDs)

	// Get basic model information.
	relationTypes, err := rts.rta.GetRelationTypesByIDs(ctx, knID, branch, rtIDs)
	if err != nil {
		logger.Errorf("GetRelationTypesByRTIDs error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get relation types[%v] error: %v", rtIDs, err))

		return []*interfaces.RelationType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_GetRelationTypesByIDsFailed).
			WithErrorDetails(err.Error())
	}

	if len(relationTypes) != len(rtIDs) {
		errStr := fmt.Sprintf("Exists any relation types not found, expect relation type nums is [%d], actual relation types num is [%d]", len(rtIDs), len(relationTypes))
		logger.Errorf(errStr)
		span.SetStatus(codes.Error, errStr)

		return []*interfaces.RelationType{}, httperrors.NewHTTPError(ctx, http.StatusNotFound,
			berrors.BknBackend_RelationType_RelationTypeNotFound).WithErrorDetails(errStr)
	}
	switch {
	case metricExecution:
		// The query_data check above authorizes the internal model read.
	case len(rtIDs) == 1:
		operations, err := permission.GetKNChildOperations(ctx, rts.ps,
			interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, rtIDs[0])
		if err != nil {
			return nil, err
		}
		relationTypes[0].Operations = operations
	default:
		if err = permission.CheckKNChildBatchPermission(ctx, rts.ps,
			interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, rtIDs, interfaces.OPERATION_TYPE_VIEW_DETAIL); err != nil {
			return nil, err
		}
	}
	// All or nothing, like the permission check above: a relation type whose endpoint the caller
	// holds nothing on is not readable, so asking for it by id is refused.
	visibleRelationTypes, err := rts.withVisibleEndpoints(ctx, knID, relationTypes)
	if err != nil {
		return nil, err
	}
	if len(visibleRelationTypes) != len(relationTypes) {
		return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	}

	// Retrieve source and target object type names.
	for _, relationType := range relationTypes {
		// Retrieve source and target object type names.
		objectTypeMap, err := rts.ots.GetObjectTypesMapByIDs(ctx, knID, branch,
			[]string{relationType.SourceObjectTypeID, relationType.TargetObjectTypeID}, true)
		if err != nil {
			return []*interfaces.RelationType{}, err
		}

		sourceObj := objectTypeMap[relationType.SourceObjectTypeID]
		targetObj := objectTypeMap[relationType.TargetObjectTypeID]

		// Resolve mapped field display names.
		switch relationType.Type {
		case interfaces.RELATION_TYPE_DIRECT:
			// Continue when neither is present.
			if sourceObj == nil && targetObj == nil {
				continue
			}

			// Source properties come from the source object type. Only data properties are bound, so build a data property map.
			// Add display names to source fields in mappings.
			for k, m := range relationType.MappingRules.([]interfaces.Mapping) {
				if sourceObj != nil {
					relationType.SourceObjectType = interfaces.SimpleObjectType{
						OTID:   relationType.SourceObjectTypeID,
						OTName: sourceObj.OTName,
						Icon:   sourceObj.Icon,
						Color:  sourceObj.Color,
					}
					// Add display names to source fields in mappings.
					relationType.MappingRules.([]interfaces.Mapping)[k].SourceProp.DisplayName = sourceObj.PropertyMap[m.SourceProp.Name]
				}
				if targetObj != nil {
					relationType.TargetObjectType = interfaces.SimpleObjectType{
						OTID:   relationType.TargetObjectTypeID,
						OTName: targetObj.OTName,
						Icon:   targetObj.Icon,
						Color:  targetObj.Color,
					}
					// Add display names to target fields in mappings.
					relationType.MappingRules.([]interfaces.Mapping)[k].TargetProp.DisplayName = targetObj.PropertyMap[m.TargetProp.Name]
				}
			}

		case interfaces.RELATION_TYPE_INDIRECT:
			mappingRules := relationType.MappingRules.(*interfaces.InDirectMapping)
			var propertiesMap map[string]*interfaces.Property
			if mappingRules.BackingDataSource != nil && mappingRules.BackingDataSource.ID != "" {
				if mappingRules.BackingDataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
					return []*interfaces.RelationType{}, logics.UnsupportedRelationBackingDataSourceError(ctx, relationType.RTID, mappingRules.BackingDataSource.Type)
				}
				res, err := rts.vbs.GetResourceByID(ctx, mappingRules.BackingDataSource.ID)
				if err != nil || res == nil {
					otellog.LogWarn(ctx, fmt.Sprintf("Relation type [%s]'s backing vega Resource %s not found, error: %v", relationType.RTID, mappingRules.BackingDataSource.ID, err))
					if sourceObj == nil && targetObj == nil {
						continue
					}
				} else {
					mappingRules.BackingDataSource.Name = res.Name
					propertiesMap = logics.VegaResourceSchemaToPropertiesMap(res)
				}
			}

			for k, m := range mappingRules.SourceMappingRules {
				if sourceObj != nil {
					relationType.SourceObjectType = interfaces.SimpleObjectType{OTID: relationType.SourceObjectTypeID, OTName: sourceObj.OTName, Icon: sourceObj.Icon, Color: sourceObj.Color}
					mappingRules.SourceMappingRules[k].SourceProp.DisplayName = sourceObj.PropertyMap[m.SourceProp.Name]
				}
				if propertiesMap != nil {
					if property, ok := propertiesMap[m.TargetProp.Name]; ok && property != nil {
						mappingRules.SourceMappingRules[k].TargetProp.DisplayName = property.DisplayName
					}
				}
			}
			for k, m := range mappingRules.TargetMappingRules {
				if propertiesMap != nil {
					if property, ok := propertiesMap[m.SourceProp.Name]; ok && property != nil {
						mappingRules.TargetMappingRules[k].SourceProp.DisplayName = property.DisplayName
					}
				}
				if targetObj != nil {
					relationType.TargetObjectType = interfaces.SimpleObjectType{OTID: relationType.TargetObjectTypeID, OTName: targetObj.OTName, Icon: targetObj.Icon, Color: targetObj.Color}
					mappingRules.TargetMappingRules[k].TargetProp.DisplayName = targetObj.PropertyMap[m.TargetProp.Name]
				}
			}

		case interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN:
			if sourceObj != nil {
				relationType.SourceObjectType = interfaces.SimpleObjectType{
					OTID:   relationType.SourceObjectTypeID,
					OTName: sourceObj.OTName,
					Icon:   sourceObj.Icon,
					Color:  sourceObj.Color,
				}
			}
			if targetObj != nil {
				relationType.TargetObjectType = interfaces.SimpleObjectType{
					OTID:   relationType.TargetObjectTypeID,
					OTName: targetObj.OTName,
					Icon:   targetObj.Icon,
					Color:  targetObj.Color,
				}
			}
		}
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(relationTypes)*2)
	for _, relationType := range relationTypes {
		accountInfos = append(accountInfos, &relationType.Creator, &relationType.Updater)
	}

	err = rts.ums.GetAccountNames(ctx, accountInfos)
	if err != nil {
		span.SetStatus(codes.Error, "GetAccountNames error")

		return []*interfaces.RelationType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return relationTypes, nil
}

// Update relation types.
// UpdateRelationType is an interactive update: it keeps the stored declarations its request leaves
// out.
func (rts *relationTypeService) UpdateRelationType(ctx context.Context, tx *sql.Tx, relationType *interfaces.RelationType, strictMode bool) error {
	if err := rts.refuseKindRelations(ctx, relationType.KNID, relationType.Branch,
		[]*interfaces.RelationType{relationType}, nil); err != nil {
		return err
	}
	return rts.updateRelationType(ctx, tx, relationType, strictMode, true, false)
}

// updateRelationType saves a relation type over the stored one. keepStoredDeclarations is set for an
// interactive update; an overwrite import takes its file as the whole state. modifyChecked is set
// when the caller has already checked modify on the relation type, so it is not checked again
// here: CreateRelationTypes checks its updates as a batch, or skips them for a save its trusted
// caller already authorized.
func (rts *relationTypeService) updateRelationType(ctx context.Context, tx *sql.Tx,
	relationType *interfaces.RelationType, strictMode bool, keepStoredDeclarations bool, modifyChecked bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update relation type")
	defer span.End()

	if err := permission.ValidateKNChildAuthorizationIDs(ctx, relationType.KNID, []string{relationType.RTID}); err != nil {
		return err
	}
	_, exists, err := rts.CheckRelationTypeExistByID(ctx, relationType.KNID, relationType.Branch, relationType.RTID)
	if err != nil {
		return err
	}
	if !exists {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_RelationType_RelationTypeNotFound)
	}
	if !modifyChecked {
		resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_RELATION_TYPE,
			relationType.KNID, relationType.RTID)
		if err = rts.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
			return err
		}
	}
	if keepStoredDeclarations {
		stored, err := rts.rta.GetRelationTypeByID(ctx, relationType.KNID, relationType.Branch, relationType.RTID)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_GetRelationTypesByIDsFailed).
				WithErrorDetails(err.Error())
		}
		relationType.KeepUndeclared(stored)
	}
	if err = validateDeclarations(ctx, relationType); err != nil {
		return err
	}
	// An overwrite import checks in CreateRelationTypes, with the rest of its save.
	if keepStoredDeclarations {
		if err = rts.nr.SaveRefusal(ctx, relationType.KNID, relationType.Branch,
			logics.SavedDefinitions{RelationTypes: []*interfaces.RelationType{relationType}},
			berrors.BknBackend_RelationType_InvalidParameter_Declarations, berrors.BknBackend_RelationType_InternalError); err != nil {
			return err
		}
	}

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	relationType.Updater = accountInfo

	currentTime := time.Now().UnixMilli() // Relation type update_time uses an integer type.
	relationType.UpdateTime = currentTime

	bknRel := logics.ToBKNRelationType(relationType)
	relationType.BKNRawContent = bknsdk.SerializeRelationType(bknRel)

	if tx == nil {
		// 0. Begin the transaction.
		tx, err = rts.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if err = logics.GuardDefinitionWrite(ctx, tx, relationType.KNID, relationType.Branch, false); err != nil {
			_ = tx.Rollback()
			return err
		}
		// 0.1 On failure.
		defer func() {
			switch err {
			case nil:
				// Commit the transaction.
				err = tx.Commit()
				if err != nil {
					otellog.LogError(ctx, "UpdateRelationType Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, fmt.Sprintf("UpdateRelationType Transaction Commit Success: %s", relationType.RTName))
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "UpdateRelationType Transaction Rollback Error", err)
				}
			}
		}()
	}
	if err = logics.CheckDefinitionRevision(ctx, tx, interfaces.RevisionKindRelationType, relationType.KNID, relationType.Branch, relationType.RTID); err != nil {
		return err
	}

	// Validate source and target object type existence when present, controlled by strict_mode.
	err = rts.validateDependency(ctx, tx, relationType, strictMode, nil)
	if err != nil {
		return err
	}

	// Update model information.
	err = rts.rta.UpdateRelationType(ctx, tx, relationType)
	if err != nil {
		logger.Errorf("relationType error: %s", err.Error())
		span.SetStatus(codes.Error, "修改关系类失败")

		if errors.Is(err, common.ErrRowNotFound) {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound,
				berrors.BknBackend_RelationType_RelationTypeNotFound).WithErrorDetails(err.Error())
		}
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).
			WithErrorDetails(err.Error())
	}

	err = rts.InsertDatasetData(ctx, []*interfaces.RelationType{relationType})
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "关系类索引写入失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (rts *relationTypeService) DeleteRelationTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, rtIDs []string) (err error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete relation types")
	defer span.End()
	if tx == nil {
		var cleanupTracker *permission.AuthorizationCleanupTracker
		var trackerOwner bool
		ctx, cleanupTracker, trackerOwner = permission.WithAuthorizationCleanupTracker(ctx)
		defer func() {
			if trackerOwner && err == nil {
				err = cleanupTracker.Cleanup(ctx, rts.ps)
			}
		}()
	}

	rtIDs = common.DuplicateSlice(rtIDs)
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, rtIDs); err != nil {
		return err
	}
	if err := rts.refuseKindRelations(ctx, knID, branch, nil, rtIDs); err != nil {
		return err
	}
	if len(rtIDs) == 1 {
		_, exists, err := rts.CheckRelationTypeExistByID(ctx, knID, branch, rtIDs[0])
		if err != nil {
			return err
		}
		if !exists {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_RelationType_RelationTypeNotFound)
		}
		resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, rtIDs[0])
		if err := rts.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_DELETE}); err != nil {
			return err
		}
	} else {
		relationTypes, err := rts.rta.GetRelationTypesByIDs(ctx, knID, branch, rtIDs)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_GetRelationTypesByIDsFailed).WithErrorDetails(err.Error())
		}
		if len(relationTypes) != len(rtIDs) {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_RelationType_RelationTypeNotFound)
		}
		if err := permission.CheckKNChildBatchPermission(ctx, rts.ps,
			interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, rtIDs, interfaces.OPERATION_TYPE_DELETE); err != nil {
			return err
		}
	}
	// A definition another one still refers to stays: deleting it would leave the reference dangling.
	if err := rts.nr.DeleteRefusal(ctx, knID, branch, interfaces.RESOURCE_TYPE_RELATION_TYPE, rtIDs,
		berrors.BknBackend_RelationType_StillReferenced, berrors.BknBackend_RelationType_InternalError); err != nil {
		return err
	}
	if tx == nil {
		// 0. Begin the transaction.
		tx, err = rts.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if err = logics.GuardDefinitionWrite(ctx, tx, knID, branch, false); err != nil {
			_ = tx.Rollback()
			return err
		}
		// 0.1 On failure.
		defer func() {
			switch err {
			case nil:
				// Commit the transaction.
				err = tx.Commit()
				if err != nil {
					otellog.LogError(ctx, "DeleteRelationTypes Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, fmt.Sprintf("DeleteRelationTypes Transaction Commit Success: kn_id:%s,ot_ids:%v", knID, rtIDs))
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "DeleteRelationTypes Transaction Rollback Error", rollbackErr)
				}
			}
		}()
	}
	if err = logics.CheckDefinitionRevision(ctx, tx, interfaces.RevisionKindRelationType, knID, branch, rtIDs...); err != nil {
		return err
	}

	// Delete metric models.
	rowsAffect, err := rts.rta.DeleteRelationTypesByIDs(ctx, tx, knID, branch, rtIDs)
	if err != nil {
		logger.Errorf("DeleteRelationTypes error: %s", err.Error())
		span.SetStatus(codes.Error, "删除关系类失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}

	logger.Infof("DeleteRelationTypes: Rows affected is %v, request delete RTIDs is %v!", rowsAffect, len(rtIDs))
	if rowsAffect != int64(len(rtIDs)) {
		otellog.LogWarn(ctx, fmt.Sprintf("Delete relation types number %v not equal requerst relation types number %v!", rowsAffect, len(rtIDs)))
	}

	for _, rtID := range rtIDs {
		docid := interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_RELATION_TYPE, rtID, branch)
		err = rts.vbs.DeleteDatasetDocumentByID(ctx, interfaces.BKN_DATASET_ID, docid)
		if err != nil {
			logger.Errorf("DeleteDatasetDocumentByID error: %s", err.Error())
			span.SetStatus(codes.Error, "删除关系类概念索引失败")

			// Vega returns ordinary errors. Normalize them to HTTPError before propagating.
			// Otherwise handler type assertions panic before headers are written and the gateway reports 502.
			var httpErr *httperrors.HTTPError
			if errors.As(err, &httpErr) {
				return httpErr
			}
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
		}
	}
	permission.TrackKNChildAuthorizationCleanup(ctx,
		interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, branch, rtIDs)

	span.SetStatus(codes.Ok, "")
	return nil
}

// Internal API. Deletes all relation types by business knowledge network ID without permission checks; tx is required.
func (rts *relationTypeService) DeleteRelationTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete relation types by kn_id")
	defer span.End()

	if tx == nil {
		otellog.LogError(ctx, "missing transaction", nil)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_MissingTransaction).
			WithErrorDetails("missing transaction")
	}
	rtIDs, err := rts.rta.GetRelationTypeIDsByKnID(ctx, knID, branch)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}

	// Delete metric models.
	rowsAffect, err := rts.rta.DeleteRelationTypesByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteRelationTypesByKnID error: %s", err.Error())
		span.SetStatus(codes.Error, "删除关系类失败")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}

	logger.Infof("DeleteRelationTypesByKnID success, the kn_id is [%s], branch is [%s], rowsAffect is [%d]",
		knID, branch, rowsAffect)
	permission.TrackKNChildAuthorizationCleanup(ctx,
		interfaces.RESOURCE_TYPE_RELATION_TYPE, knID, branch, rtIDs)
	span.SetStatus(codes.Ok, "")
	return nil
}

func (rts *relationTypeService) handleRelationTypeImportMode(ctx context.Context, mode string,
	relationTypes []*interfaces.RelationType) ([]*interfaces.RelationType, []*interfaces.RelationType, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "relation type import mode logic")
	defer span.End()

	creates := []*interfaces.RelationType{}
	updates := []*interfaces.RelationType{}
	var err error
	existingIDs := make(map[string]struct{})
	if len(relationTypes) > 1 {
		knID, branch := relationTypes[0].KNID, relationTypes[0].Branch
		requestedIDs := make([]string, 0, len(relationTypes))
		for _, relationType := range relationTypes {
			if relationType.KNID != knID || relationType.Branch != branch {
				return nil, nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_RelationType_InvalidParameter)
			}
			requestedIDs = append(requestedIDs, relationType.RTID)
		}
		ids, err := rts.rta.GetRelationTypeIDsByIDs(ctx, knID, branch, requestedIDs)
		if err != nil {
			otellog.LogError(ctx, fmt.Sprintf("Batch query relation type IDs in knowledge network [%s] failed", knID), err)
			return creates, updates, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError_CheckRelationTypeIfExistFailed).
				WithErrorDetails(err.Error())
		}
		for _, id := range ids {
			existingIDs[id] = struct{}{}
		}
	}

	// 3. When the submitted model ID is not empty, validate conflicts with existing model IDs.
	for _, relationType := range relationTypes {
		creates = append(creates, relationType)
		var idExist bool
		if len(relationTypes) == 1 {
			_, idExist, err = rts.CheckRelationTypeExistByID(ctx, relationType.KNID, relationType.Branch, relationType.RTID)
			if err != nil {
				return creates, updates, err
			}
		} else {
			_, idExist = existingIDs[relationType.RTID]
		}

		// Handle mode: ignore removes it from results, overwrite updates it, and normal returns an error.
		if idExist {
			switch mode {
			case interfaces.ImportMode_Normal:
				errDetails := fmt.Sprintf("The relation type with id [%s] already exists!", relationType.RTID)
				logger.Error(errDetails)
				span.SetStatus(codes.Error, errDetails)
				return creates, updates, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_RelationType_RelationTypeIDExisted).
					WithErrorDetails(errDetails)

			case interfaces.ImportMode_Ignore:
				// Skip when the ID exists and remove it from the create array.
				creates = creates[:len(creates)-1]

			case interfaces.ImportMode_Overwrite:
				// Overwrite when the ID exists, remove it from create, and add it to update.
				creates = creates[:len(creates)-1]
				updates = append(updates, relationType)
			}
		}
	}
	span.SetStatus(codes.Ok, "")
	return creates, updates, nil
}

func (rts *relationTypeService) InsertDatasetData(ctx context.Context, relationTypes []*interfaces.RelationType) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "关系类索引写入")
	defer span.End()

	// Write the relation type index.
	if len(relationTypes) == 0 {
		return nil
	}

	if rts.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, relationType := range relationTypes {
			arr := []string{relationType.RTName}
			// Declarations come right after the name; without them the text is what it was.
			if relationType.ReverseName != "" {
				arr = append(arr, relationType.ReverseName)
			}
			arr = append(arr, relationType.Aliases...)
			arr = append(arr, relationType.Tags...)
			arr = append(arr, relationType.Comment, relationType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := rts.mfs.GetDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			span.SetStatus(codes.Error, "获取默认模型失败")
			return err
		}
		vectors, err := rts.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			span.SetStatus(codes.Error, "获取关系类向量失败")
			return err
		}

		if len(vectors) != len(relationTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(relationTypes), len(vectors))
			span.SetStatus(codes.Error, "获取关系类向量失败")
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(relationTypes), len(vectors))
		}

		for i, relationType := range relationTypes {
			relationType.Vector = vectors[i].Vector
		}
	}

	documents := make([]vega_backend.DatasetDocument, 0, len(relationTypes))
	for _, relationType := range relationTypes {
		docid := interfaces.GenerateConceptDocuemtnID(relationType.KNID, interfaces.MODULE_TYPE_RELATION_TYPE,
			relationType.RTID, relationType.Branch)
		relationType.ModuleType = interfaces.MODULE_TYPE_RELATION_TYPE

		document, err := vega_backend.NewDatasetDocument(docid, relationType)
		if err != nil {
			return err
		}
		interfaces.IndexLifecycleStatus(document.Document)
		if err := interfaces.EncodeIndexedConstraints(document.Document); err != nil {
			return err
		}
		documents = append(documents, document)
	}
	if err := vega_backend.WriteDatasetDocuments(ctx, rts.vbs, interfaces.BKN_DATASET_ID, documents); err != nil {
		logger.Errorf("WriteDatasetDocument error: %s", err.Error())
		span.SetStatus(codes.Error, "关系类概念索引写入失败")
		return err
	}

	return nil
}

func (rts *relationTypeService) SearchRelationTypes(ctx context.Context,
	query *interfaces.ConceptsQuery) (interfaces.RelationTypes, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "业务知识网络关系类检索")
	defer span.End()

	response := interfaces.RelationTypes{}
	var err error

	candidateIDs, err := rts.GetRelationTypeIDsByKnID(ctx, query.KNID, query.Branch)
	if err != nil {
		return response, err
	}
	visibleIDs, err := permission.FilterKNChildIDs(ctx, rts.ps,
		interfaces.RESOURCE_TYPE_RELATION_TYPE, query.KNID, candidateIDs,
		interfaces.OPERATION_TYPE_VIEW_DETAIL)
	if err != nil {
		return response, err
	}
	visibleIDs, err = rts.withVisibleEndpointIDs(ctx, query.KNID, query.Branch, visibleIDs)
	if err != nil {
		return response, err
	}
	if len(visibleIDs) == 0 {
		return response, nil
	}

	// Convert conditions to dataset filter conditions.
	var filterCondition map[string]any
	if query.ActualCondition != nil {
		filterCondition, err = cond.ConvertCondCfgToFilterCondition(ctx, query.ActualCondition,
			interfaces.CONCPET_QUERY_FIELD,
			func(ctx context.Context, word string) ([]*cond.VectorResp, error) {
				if !rts.appSetting.ServerSetting.DefaultSmallModelEnabled {
					err = errors.New(cond.DEFAULT_SMALL_MODEL_ENABLED_FALSE_ERROR)
					span.SetStatus(codes.Error, err.Error())
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_RelationType_InternalError).
						WithErrorDetails(err.Error())
				}
				dftModel, err := rts.mfs.GetDefaultModel(ctx)
				if err != nil {
					logger.Errorf("GetDefaultModel error: %s", err.Error())
					span.SetStatus(codes.Error, "获取默认模型失败")
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_RelationType_InternalError).
						WithErrorDetails(err.Error())
				}
				result, err := rts.mfs.GetVector(ctx, dftModel, []string{word})
				if err != nil {
					logger.Errorf("GetVector error: %s", err.Error())
					span.SetStatus(codes.Error, "获取业务知识网络向量失败")
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_RelationType_InternalError).
						WithErrorDetails(err.Error())
				}
				return result, nil
			})
		if err != nil {
			logger.Errorf("convert relation type condition to filter condition failed: %v", err)
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ConditionDecodeFailed", nil)
			if renderErr != nil {
				logger.Errorf("localized service message failed: %v", renderErr)
			}
			return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_RelationType_InvalidParameter_ConceptCondition).
				WithErrorDetails(localizedText)
		}
	}
	filterCondition = permission.RestrictDatasetFilterToIDs(filterCondition, visibleIDs)

	// 1. Get relation types in the groups.
	rtIDMap := map[string]bool{} // Object type IDs in the groups
	rtIDs := []string{}          // Object types can overlap between groups, so de-duplicate object type IDs.
	if len(query.ConceptGroups) > 0 {
		// Validate groups by retrieving them by ID.
		cgCnt, err := rts.cga.GetConceptGroupsTotal(ctx, interfaces.ConceptGroupsQueryParams{
			KNID:   query.KNID,
			Branch: query.Branch,
			CGIDs:  query.ConceptGroups,
		})
		if err != nil {
			logger.Errorf("GetConceptGroupsTotal in knowledge network[%s] error: %s", query.KNID, err.Error())
			span.SetStatus(codes.Error, fmt.Sprintf("GetConceptGroupsTotal in knowledge network[%s], error: %v", query.KNID, err))

			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
		}
		if cgCnt == 0 {
			errStr := fmt.Sprintf("all concept group not found, expect concept group nums is [%d], actual concept group num is [%d]",
				cgCnt, len(query.ConceptGroups))
			logger.Errorf(errStr)

			// Return 404 when all requested concept groups are missing.
			return response, httperrors.NewHTTPError(ctx, http.StatusNotFound,
				berrors.BknBackend_ConceptGroup_ConceptGroupNotFound).
				WithErrorDetails(errStr)
		}
		// Find relation type IDs in requested groups within the current business knowledge network.
		rtIDArr, err := rts.cga.GetRelationTypeIDsFromConceptGroupRelation(ctx, interfaces.ConceptGroupRelationsQueryParams{
			KNID:        query.KNID,
			Branch:      query.Branch,
			ConceptType: interfaces.MODULE_TYPE_OBJECT_TYPE, // Concept type in the concept-to-group relation
			CGIDs:       query.ConceptGroups,
		})
		if err != nil {
			errStr := fmt.Sprintf("GetRelationTypeIDsFromConceptGroupRelation failed, kn_id:[%s],branch:[%s],cg_ids:[%v], error: %v",
				query.KNID, query.Branch, query.ConceptGroups, err)
			logger.Errorf(errStr)
			span.SetStatus(codes.Error, errStr)
			span.End()

			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).WithErrorDetails(errStr)
		}
		// Return empty when the concept groups contain no relation types.
		if len(rtIDArr) == 0 {
			return response, nil
		}

		for _, rtID := range rtIDArr {
			if !rtIDMap[rtID] {
				rtIDMap[rtID] = true
				rtIDs = append(rtIDs, rtID)
			}
		}
		// The groups' members are a scope as well: a knn picks its neighbours among them.
		filterCondition = permission.ScopeKnnToIDs(filterCondition, rtIDs)
	}

	// Decide whether to query the total based on NeedTotal.
	if query.NeedTotal {
		if len(rtIDMap) == 0 {
			// Search directly when no group is specified and read the total from dataset results.
			params := &interfaces.ResourceDataQueryParams{
				FilterCondition: filterCondition,
				Paging: interfaces.ResourceDataPagingRequest{
					Mode:  "single",
					Limit: 1, // Query one entry to obtain the total count.
				},
				NeedTotal: true,
			}
			datasetResp, err := rts.vbs.QueryResourceData(ctx, interfaces.BKN_DATASET_ID, params)
			if err != nil {
				logger.Errorf("QueryDatasetData error: %s", err.Error())
				span.SetStatus(codes.Error, "业务知识网络关系类检索查询总数失败")
				return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
					berrors.BknBackend_RelationType_InternalError).
					WithErrorDetails(err.Error())
			}
			response.TotalCount = datasetResp.TotalCount
		} else {
			// Query the matching total within specified groups.
			total, err := rts.GetTotalWithLargeRTIDs(ctx, filterCondition, rtIDs)
			if err != nil {
				return response, err
			}
			response.TotalCount = total
		}
	}

	// 4. Iterate until enough entries are collected or no more data exists.
	relationTypes := []*interfaces.RelationType{}
	var totalFilteredCount int64 = 0
	sort := query.Sort
	if len(sort) == 0 {
		sort = []*interfaces.SortParams{{Field: "id", Direction: "asc"}}
	}
	cursor := query.Cursor
	var nextCursor *string
	limit := query.Limit
	if limit == 0 {
		limit = interfaces.ConceptQueryLimit
	}

	for {
		paging := interfaces.ResourceDataPagingRequest{Mode: "cursor", Limit: limit}
		if cursor != "" {
			paging = interfaces.ResourceDataPagingRequest{Cursor: cursor}
		}
		// Call the dataset query.
		params := &interfaces.ResourceDataQueryParams{
			FilterCondition: filterCondition,
			Paging:          paging,
			NeedTotal:       true,
			Sort:            sort,
		}
		datasetResp, err := rts.vbs.QueryResourceData(ctx, interfaces.BKN_DATASET_ID, params)
		if err != nil {
			logger.Errorf("QueryResourceData error: %s", err.Error())
			span.SetStatus(codes.Error, "业务知识网络关系类检索查询失败")
			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_RelationType_InternalError).
				WithErrorDetails(err.Error())
		}

		// Stop when no data remains.
		if len(datasetResp.Entries) == 0 {
			break
		}

		// 5. Process query results.
		for _, entry := range datasetResp.Entries {
			if err := interfaces.DecodeIndexedConstraints(entry); err != nil {
				return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
					berrors.BknBackend_InternalError_UnMarshalDataFailed).WithErrorDetails(err.Error())
			}
			// Convert to a relation type struct.
			jsonByte, err := json.Marshal(entry)
			if err != nil {
				return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_InternalError_MarshalDataFailed).
					WithErrorDetails(fmt.Sprintf("failed to Marshal dataset entry, %s", err.Error()))
			}
			var relationType interfaces.RelationType
			err = json.Unmarshal(jsonByte, &relationType)
			if err != nil {
				return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_InternalError_UnMarshalDataFailed).
					WithErrorDetails(fmt.Sprintf("failed to Unmarshal dataset entry to Relation Type, %s", err.Error()))
			}

			// Add the relation type when no group is specified or it belongs to the group.
			if len(rtIDMap) == 0 || rtIDMap[relationType.RTID] {
				// Extract _score when present.
				if scoreVal, ok := entry["_score"]; ok {
					if score, err := common.AnyToFloat64(scoreVal); err == nil {
						relationType.Score = &score
					}
				}
				relationType.Vector = nil
				relationTypes = append(relationTypes, &relationType)
				totalFilteredCount++

				// Stop when enough entries have been collected.
				if len(relationTypes) >= query.Limit && query.Limit > 0 {
					break
				}
			}
		}
		nextCursor = nil
		if datasetResp.Paging != nil {
			nextCursor = datasetResp.Paging.NextCursor
		}

		if query.Limit > 0 && len(relationTypes) >= query.Limit {
			break
		}
		if nextCursor == nil {
			break
		}
		cursor = *nextCursor
	}

	response.Entries = relationTypes
	response.NextCursor = nextCursor
	return response, nil
}

func (rts *relationTypeService) GetTotal(ctx context.Context, filterCondition map[string]any) (*int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "logic layer: search relation type total ")
	defer span.End()

	params := &interfaces.ResourceDataQueryParams{
		FilterCondition: filterCondition,
		Paging: interfaces.ResourceDataPagingRequest{
			Mode:  "single",
			Limit: 1, // Query one entry to obtain the total count.
		},
		NeedTotal: true,
	}
	datasetResp, err := rts.vbs.QueryResourceData(ctx, interfaces.BKN_DATASET_ID, params)
	if err != nil {
		span.SetStatus(codes.Error, "Search total documents count failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_RelationType_InternalError).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")

	if datasetResp == nil {
		return nil, nil
	}
	return datasetResp.TotalCount, nil
}

// Internal call without permission checks.
func (rts *relationTypeService) GetRelationTypeIDsByKnID(ctx context.Context, knID string, branch string) ([]string, error) {
	// Get relation types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("按kn_id[%s]获取关系类IDs", knID))
	defer span.End()

	// Get basic object type information.
	rtIDs, err := rts.rta.GetRelationTypeIDsByKnID(ctx, knID, branch)
	if err != nil {
		logger.Errorf("GetRelationTypeIDsByKnID error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get relation type ids by kn_id[%s] error: %v", knID, err))

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError_GetRelationTypesByIDsFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return rtIDs, nil
}

// GetAllRelationTypesByKnID reads every relation type of one network branch, unfiltered.
// Internal call without permission checks: the caller applies its own.
func (rts *relationTypeService) GetAllRelationTypesByKnID(ctx context.Context, knID string, branch string) ([]*interfaces.RelationType, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("Get all relation types of knowledge network [%s]", knID))
	defer span.End()

	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	relationTypes, err := rts.rta.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{
		PaginationQueryParameters: interfaces.PaginationQueryParameters{Limit: -1},
		KNID:                      knID,
		Branch:                    branch,
	})
	if err != nil {
		logger.Errorf("GetAllRelationTypesByKnID error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get all relation types by kn_id[%s] error: %v", knID, err))

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_RelationType_InternalError).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return relationTypes, nil
}

// Query in batches.
func (rts *relationTypeService) GetTotalWithLargeRTIDs(ctx context.Context,
	filterCondition map[string]any,
	rtIDs []string) (*int64, error) {

	total := int64(0)
	for i := 0; i < len(rtIDs); i += interfaces.GET_TOTAL_CONCEPTID_BATCH_SIZE {
		end := i + interfaces.GET_TOTAL_CONCEPTID_BATCH_SIZE
		if end > len(rtIDs) {
			end = len(rtIDs)
		}

		batchIDs := rtIDs[i:end]
		batchTotal, err := rts.GetTotalWithRTIDs(ctx, filterCondition, batchIDs)
		if err != nil || batchTotal == nil {
			return nil, err
		}

		total += *batchTotal
	}

	return &total, nil
}

// Query the total count for specified relation type IDs.
func (rts *relationTypeService) GetTotalWithRTIDs(ctx context.Context,
	filterCondition map[string]any,
	rtIDs []string) (*int64, error) {

	// Build a filter condition containing the relation type ID filter.
	rtIDCondition := map[string]any{
		"field":      "id",
		"operation":  "in",
		"value":      rtIDs,
		"value_from": "const",
	}

	var combinedCondition map[string]any
	if filterCondition == nil {
		combinedCondition = rtIDCondition
	} else {
		combinedCondition = map[string]any{
			"operation": "and",
			"sub_conditions": []map[string]any{
				filterCondition,
				rtIDCondition,
			},
		}
	}

	return rts.GetTotal(ctx, combinedCondition)
}

// Validate object types and data views referenced by relation types.
func (rts *relationTypeService) validateDependency(ctx context.Context, tx *sql.Tx, relationType *interfaces.RelationType,
	strictMode bool, batch *interfaces.BatchIDIndex) error {

	if !strictMode {
		return nil
	}
	resolveOT := func(otID string) (*interfaces.ObjectType, error) {
		if otID == "" {
			return nil, nil
		}
		if batch != nil && batchindex.HasObjectTypeID(otID, batch) {
			// Read from the batch when BatchIDIndex is provided and the object type ID exists in that batch.
			ot := batch.ObjectTypes[otID]
			if ot == nil {
				return nil, nil
			}
			// Ensure the object type has data properties and build propertyMap.
			batchindex.EnsureObjectTypePropertyMap(ot)
			if len(ot.PropertyMap) == 0 {
				// Empty means the batch contains only an ID without data properties. Skip storage lookup and reduce mapping-rule validation.
				return nil, nil
			}
			return ot, nil
		}
		// GetObjectTypeByID does not populate PropertyMap (json:"-"); build from DataProperties for mapping checks.
		ot, err := rts.ots.GetObjectTypeByID(ctx, tx, relationType.KNID, relationType.Branch, otID)
		if err != nil {
			return nil, err
		}
		if ot != nil {
			batchindex.EnsureObjectTypePropertyMap(ot)
		}
		return ot, nil
	}

	var sourceObjectType *interfaces.ObjectType
	var targetObjectType *interfaces.ObjectType
	var err error
	if relationType.SourceObjectTypeID != "" {
		sourceObjectType, err = resolveOT(relationType.SourceObjectTypeID)
		if err != nil {
			return err
		}
	}
	if relationType.TargetObjectTypeID != "" {
		targetObjectType, err = resolveOT(relationType.TargetObjectTypeID)
		if err != nil {
			return err
		}
	}
	// Validate source and target object type properties when mapping rules are present.
	if relationType.MappingRules != nil {
		switch relationType.Type {
		case interfaces.RELATION_TYPE_DIRECT:
			directMappingRules := relationType.MappingRules.([]interfaces.Mapping)
			for _, mapping := range directMappingRules {
				if sourceObjectType != nil {
					// Check that source properties exist in source object type data properties.
					if _, exist := sourceObjectType.PropertyMap[mapping.SourceProp.Name]; !exist {
						localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.SourcePropertyNotFound", map[string]any{"property": mapping.SourceProp.Name, "objectType": sourceObjectType.OTName})
						if renderErr != nil {
							logger.Errorf("localized message rendering failed: %v", renderErr)
						}
						return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
					}
				}

				if targetObjectType != nil {
					// Check that target properties exist in target object type data properties.
					if _, exist := targetObjectType.PropertyMap[mapping.TargetProp.Name]; !exist {
						localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.TargetPropertyNotFound", map[string]any{"property": mapping.TargetProp.Name, "objectType": targetObjectType.OTName})
						if renderErr != nil {
							logger.Errorf("localized message rendering failed: %v", renderErr)
						}
						return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
					}
				}
			}
		case interfaces.RELATION_TYPE_INDIRECT:
			mappingRules := relationType.MappingRules.(*interfaces.InDirectMapping)
			if mappingRules.BackingDataSource == nil {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingDataSourceRequired", nil)
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).
					WithErrorDetails(localizedText)
			}
			if mappingRules.BackingDataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
				return logics.UnsupportedRelationBackingDataSourceError(ctx, relationType.RTID, mappingRules.BackingDataSource.Type)
			}
			lookupCtx := interfaces.WithDependencyBindingScope(ctx, relationType.KNID,
				interfaces.MODULE_TYPE_RELATION_TYPE, relationType.RTID)
			_, controlledLookup := interfaces.VerifiedDependencyAccount(lookupCtx, "resource", mappingRules.BackingDataSource.ID,
				interfaces.OPERATION_TYPE_QUERY_DATA)
			res, err := rts.vbs.GetResourceSchema(lookupCtx, mappingRules.BackingDataSource.ID,
				interfaces.OPERATION_TYPE_QUERY_DATA)
			if err != nil {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingDataSourceNotFound", map[string]any{"resource": mappingRules.BackingDataSource.ID})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				invalidErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).
					WithErrorDetails(localizedText)
				return logics.MapDependencyError(ctx, err, !controlledLookup, invalidErr,
					berrors.BknBackend_RelationType_InternalError)
			}
			if res == nil {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingDataSourceNotFound", map[string]any{"resource": mappingRules.BackingDataSource.ID})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).
					WithErrorDetails(localizedText)
			}
			propertiesMap := logics.VegaResourceSchemaToPropertiesMap(res)
			for _, mapping := range mappingRules.SourceMappingRules {
				if sourceObjectType != nil {
					if _, exists := sourceObjectType.PropertyMap[mapping.SourceProp.Name]; !exists {
						localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.SourcePropertyNotFound", map[string]any{"property": mapping.SourceProp.Name, "objectType": sourceObjectType.OTName})
						if renderErr != nil {
							logger.Errorf("localized message rendering failed: %v", renderErr)
						}
						return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
					}
				}
				if _, exists := propertiesMap[mapping.TargetProp.Name]; !exists {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingPropertyNotFound", map[string]any{"property": mapping.TargetProp.Name, "resource": res.Name})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
				}
			}
			for _, mapping := range mappingRules.TargetMappingRules {
				if _, exists := propertiesMap[mapping.SourceProp.Name]; !exists {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingPropertyNotFound", map[string]any{"property": mapping.SourceProp.Name, "resource": res.Name})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
				}
				if targetObjectType != nil {
					if _, exists := targetObjectType.PropertyMap[mapping.TargetProp.Name]; !exists {
						localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.TargetPropertyNotFound", map[string]any{"property": mapping.TargetProp.Name, "objectType": targetObjectType.OTName})
						if renderErr != nil {
							logger.Errorf("localized message rendering failed: %v", renderErr)
						}
						return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
					}
				}
			}
			// A relation property reads a column of the backing resource, as the mapping rules do;
			// one kept from before a change of resource may name a column it no longer has.
			for _, property := range mappingRules.Properties {
				if property == nil || property.MappedField == nil || property.MappedField.Name == "" {
					continue
				}
				if _, exists := propertiesMap[property.MappedField.Name]; !exists {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.BackingPropertyNotFound", map[string]any{"property": property.MappedField.Name, "resource": res.Name})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).WithErrorDetails(localizedText)
				}
			}
		case interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN:
			rules := relationType.MappingRules.(*interfaces.FilteredCrossJoinMapping)
			if sourceObjectType != nil && rules.SourceCondition != nil {
				if _, err := cond.NewCondition(ctx, rules.SourceCondition, cond.CUSTOM, objectTypeToCondFieldsMap(sourceObjectType)); err != nil {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.SourceConditionInvalid", nil)
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).
						WithErrorDetails(localizedText)
				}
			}
			if targetObjectType != nil && rules.TargetCondition != nil {
				if _, err := cond.NewCondition(ctx, rules.TargetCondition, cond.CUSTOM, objectTypeToCondFieldsMap(targetObjectType)); err != nil {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.RelationType.InvalidParameter.Detail.TargetConditionInvalid", nil)
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_RelationType_InvalidParameter).
						WithErrorDetails(localizedText)
				}
			}
		}
	}
	return nil
}

func objectTypeToCondFieldsMap(ot *interfaces.ObjectType) map[string]*cond.ViewField {
	m := make(map[string]*cond.ViewField)
	if ot == nil {
		return m
	}
	for _, dp := range ot.DataProperties {
		if dp == nil {
			continue
		}
		m[dp.Name] = &cond.ViewField{
			Name:         dp.Name,
			Type:         dp.Type,
			DisplayName:  dp.DisplayName,
			OriginalName: dp.Name,
		}
	}
	return m
}
