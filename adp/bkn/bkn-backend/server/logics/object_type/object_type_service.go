// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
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
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

var (
	otServiceOnce sync.Once
	otService     interfaces.ObjectTypeService
)

type objectTypeService struct {
	appSetting *common.AppSetting
	db         *sql.DB
	cga        interfaces.ConceptGroupAccess
	kna        interfaces.KNAccess
	mfs        interfaces.ModelFactoryService
	nr         *logics.NetworkRelations
	ota        interfaces.ObjectTypeAccess
	ps         interfaces.PermissionService
	vta        interfaces.ValueTypeAccess
	ums        interfaces.UserMgmtService
	vbs        interfaces.VegaBackendService
	// kpr overrides the registered knowledge-network proxy resolver; tests set it directly.
	kpr interfaces.KNProxyBindingResolver
	// cqs overrides the registered Cypher query service; tests set it directly.
	cqs interfaces.CypherQueryService
}

// registeredKNProxyResolver holds the knowledge-network service, which owns the proxy mapping.
// That service depends on this package, so it registers itself once it is built rather than
// being passed to NewObjectTypeService.
var registeredKNProxyResolver struct {
	sync.RWMutex
	resolver interfaces.KNProxyBindingResolver
}

// RegisterKNProxyBindingResolver makes the knowledge-network proxy available to object type
// enrichment. Without it, a resource the caller may not read directly is left unread, as before.
func RegisterKNProxyBindingResolver(resolver interfaces.KNProxyBindingResolver) {
	registeredKNProxyResolver.Lock()
	defer registeredKNProxyResolver.Unlock()
	registeredKNProxyResolver.resolver = resolver
}

func (ots *objectTypeService) knProxyResolver() interfaces.KNProxyBindingResolver {
	if ots.kpr != nil {
		return ots.kpr
	}
	registeredKNProxyResolver.RLock()
	defer registeredKNProxyResolver.RUnlock()
	return registeredKNProxyResolver.resolver
}

func NewObjectTypeService(appSetting *common.AppSetting) interfaces.ObjectTypeService {
	otServiceOnce.Do(func() {
		otService = &objectTypeService{
			appSetting: appSetting,
			db:         logics.DB,
			cga:        logics.CGA,
			kna:        logics.KNA,
			mfs:        model_factory.NewModelFactoryService(appSetting, logics.MFA),
			nr:         logics.NewNetworkRelations(),
			ota:        logics.OTA,
			vta:        logics.VTA,
			ps:         permission.NewPermissionService(appSetting),
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			vbs:        vega_backend.NewVegaBackendService(appSetting, logics.VBA),
		}
	})
	return otService
}

// validateObjectTypeStrictExternalDeps checks backing Vega resources and logic property references.
func (ots *objectTypeService) validateObjectTypeStrictExternalDeps(ctx context.Context, objectType *interfaces.ObjectType) error {
	// A resource a kind keeps is made by the platform, which the kind checks: the caller has no
	// permission of their own on it to look it up with.
	if objectType.DataSource != nil && objectType.DataSource.ID != "" && !logics.KeepsResource(objectType) {
		switch objectType.DataSource.Type {
		case interfaces.DATA_SOURCE_TYPE_RESOURCE:
			lookupCtx := interfaces.WithDependencyBindingScope(ctx, objectType.KNID,
				interfaces.MODULE_TYPE_OBJECT_TYPE, objectType.OTID)
			res, controlledLookup, err := logics.ReadDependencyResourceSchema(lookupCtx, ots.vbs,
				objectType.DataSource.ID, interfaces.OPERATION_TYPE_VIEW_DETAIL)
			if kind, _ := logics.DependencyErrorKind(err); kind == interfaces.DependencyForbidden &&
				!controlledLookup && objectType.OTID != "" &&
				ots.canReadMappingSchemaByProxy(ctx, objectType.KNID, objectType.Branch) {
				// A mapping edit can validate its saved binding through the same schema read as
				// the editor. A proposed replacement still needs the caller's own resource access.
				if stored, bindingErr := ots.mappingObjectType(ctx, objectType.KNID, objectType.Branch, objectType.OTID); bindingErr == nil &&
					stored.DataSource.ID == objectType.DataSource.ID {
					if schema, proxyErr := ots.readMappingSchemaByProxy(ctx, stored); proxyErr == nil {
						res, err = schema, nil
					}
				}
			}
			if err != nil {
				detailKey := "ResourceLookupFailed"
				if kind, ok := logics.DependencyErrorKind(err); ok && kind == interfaces.DependencyNotFound {
					detailKey = "ResourceNotFound"
				}
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail."+detailKey, map[string]any{
					"objectType": objectType.OTName, "resource": objectType.DataSource.ID,
				})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				invalidErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
				return logics.MapDependencyError(ctx, err, !controlledLookup, invalidErr,
					berrors.BknBackend_ObjectType_InternalError)
			}
			if res == nil {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.ResourceNotFound", map[string]any{"objectType": objectType.OTName, "resource": objectType.DataSource.ID})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
			}
			if err := missingMappedFieldsError(ctx, objectType, res, objectType.DataProperties); err != nil {
				return err
			}
		default:
			return logics.UnsupportedObjectTypeDataSourceError(ctx, objectType.OTID, objectType.DataSource.Type)
		}
	}
	// The shape of a logic property (type, data_source, parameters) is validated in
	// driveradapters.ValidateObjectType; its statement is run with explain here.
	for _, lp := range objectType.LogicProperties {
		if lp.Type != interfaces.LOGIC_PROPERTY_TYPE_CYPHER {
			continue
		}
		if lp.DataSource == nil {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyDataSourceRequired", map[string]any{"objectType": objectType.OTName, "property": lp.Name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
		}
		if err := ots.validateLogicPropertyStatement(ctx, objectType, lp); err != nil {
			return err
		}
	}
	return nil
}

func (ots *objectTypeService) CheckObjectTypeExistByID(ctx context.Context,
	knID string, branch string, otID string) (string, bool, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("校验对象类[%s]的存在性", otID))
	defer span.End()

	otName, exist, err := ots.ota.CheckObjectTypeExistByID(ctx, knID, branch, otID)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("在业务知识网络[%s]下按ID[%s]获取对象类失败", knID, otID), err)
		return "", exist, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return otName, exist, nil
}

func (ots *objectTypeService) CheckObjectTypeExistByName(ctx context.Context,
	knID string, branch string, otName string) (string, bool, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("校验对象类[%s]的存在性", otName))
	defer span.End()

	otID, exist, err := ots.ota.CheckObjectTypeExistByName(ctx, knID, branch, otName)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("在业务知识网络[%s]下按名称[%s]获取对象类失败", knID, otName), err)
		return "", exist, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return otID, exist, nil
}

// missingMappedFieldsError refuses properties mapped to a field the resource does not have,
// listing each as property (field): a misspelt name or one whose case differs saves, then
// every read of the property fails at the data source (#3516). A resource whose fields
// cannot tell (logics.MappingFields) refuses nothing.
func missingMappedFieldsError(ctx context.Context, objectType *interfaces.ObjectType,
	resource *interfaces.VegaResource, properties []*interfaces.DataProperty) error {
	missing := logics.MissingMappedFields(properties, logics.MappingFields(resource))
	if len(missing) == 0 {
		return nil
	}
	names := make([]string, len(missing))
	for i, property := range missing {
		names[i] = fmt.Sprintf("%s (%s)", property.Name, property.MappedField.Name)
	}
	localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx),
		"BknBackend.ObjectType.InvalidParameter.Detail.MappedFieldsMissing", map[string]any{
			"objectType": objectType.OTName, "resource": resource.Name, "properties": strings.Join(names, ", "),
		})
	if renderErr != nil {
		logger.Errorf("localized message rendering failed: %v", renderErr)
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
		WithErrorDetails(localizedText)
}

func (ots *objectTypeService) CreateObjectTypes(ctx context.Context, tx *sql.Tx,
	objectTypes []*interfaces.ObjectType, mode string, needCreateConceptGroupRelation bool, strictMode bool) (ids []string, err error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Create object type")
	defer span.End()
	ctx, parentTracker, trackerOwner := permission.WithResourceParentTracker(ctx)
	defer func() {
		if trackerOwner && err != nil {
			_ = parentTracker.Cleanup(ctx, ots.ps)
		}
	}()

	if err = refuseUnmadeDatasets(ctx, objectTypes...); err != nil {
		return nil, err
	}
	currentTime := time.Now().UnixMilli()
	storedKinds, err := ots.prepareSavedKinds(ctx, objectTypes, mode)
	if err != nil {
		return nil, err
	}
	for _, objectType := range objectTypes {
		objectType.OTID, err = permission.PrepareKNChildResourceID(ctx, objectType.OTID)
		if err != nil {
			return nil, err
		}
		if err = permission.ValidateKNChildAuthorizationIDs(ctx, objectType.KNID, []string{objectType.OTID}); err != nil {
			return nil, err
		}
		// An ignore import leaves an existing object type as it is.
		if stored := storedKinds[objectType.OTID]; stored == nil || mode != interfaces.ImportMode_Ignore {
			if err = prepareKinds(ctx, objectType, stored); err != nil {
				return nil, err
			}
		}

		accountInfo := interfaces.AccountInfo{}
		if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
			accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
		}
		objectType.Creator = accountInfo
		objectType.Updater = accountInfo

		objectType.CreateTime = currentTime
		objectType.UpdateTime = currentTime

		if err := validateDeclarations(ctx, objectType); err != nil {
			return []string{}, err
		}
		if err := ots.checkNetworkDeclarations(ctx, objectType); err != nil {
			return []string{}, err
		}
		if strictMode {
			if err := ots.validateObjectTypeStrictExternalDeps(ctx, objectType); err != nil {
				return []string{}, err
			}
		}

		bknObj := logics.ToBKNObjectType(objectType)
		objectType.BKNRawContent = bknsdk.SerializeObjectType(bknObj)
	}

	// 0. Begin the transaction.
	if tx == nil {
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if len(objectTypes) > 0 {
			if err = logics.GuardDefinitionWrite(ctx, tx, objectTypes[0].KNID, objectTypes[0].Branch, false); err != nil {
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
					otellog.LogError(ctx, "CreateObjectType Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, "CreateObjectType Transaction Commit Success")
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "CreateObjectType Transaction Rollback Error", err)
				}
			}
		}()
	}

	createObjectTypes, updateObjectTypes, err := ots.handleObjectTypeImportMode(ctx, mode, objectTypes)
	if err != nil {
		return []string{}, err
	}
	if !permission.KNImportPermissionPrechecked(ctx) {
		if len(createObjectTypes) > 0 {
			if err = ots.ps.CheckPermission(ctx, interfaces.PermissionResource{
				Type: interfaces.RESOURCE_TYPE_KN,
				ID:   objectTypes[0].KNID,
			}, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
				return []string{}, err
			}
		}
		updateIDs := make([]string, 0, len(updateObjectTypes))
		for _, objectType := range updateObjectTypes {
			updateIDs = append(updateIDs, objectType.OTID)
		}
		if err = permission.CheckKNChildBatchPermission(ctx, ots.ps,
			interfaces.RESOURCE_TYPE_OBJECT_TYPE, objectTypes[0].KNID, updateIDs,
			interfaces.OPERATION_TYPE_MODIFY); err != nil {
			return []string{}, err
		}
	}
	// After the permission check: the refusal lists stored declarations, which only a caller allowed
	// to modify these object types may see.
	if err = ots.checkOverwriteKeepsDeclarations(ctx, tx, updateObjectTypes, false); err != nil {
		return []string{}, err
	}
	// Only what this save writes counts: an object type ignore skips keeps its stored name and aliases.
	if err = ots.checkAliasNames(ctx, objectTypes[0].KNID, objectTypes[0].Branch,
		append(append([]*interfaces.ObjectType{}, createObjectTypes...), updateObjectTypes...)); err != nil {
		return []string{}, err
	}
	if err = ots.nr.SaveRefusal(ctx, objectTypes[0].KNID, objectTypes[0].Branch,
		logics.SavedDefinitions{ObjectTypes: append(append([]*interfaces.ObjectType{}, createObjectTypes...), updateObjectTypes...)},
		berrors.BknBackend_ObjectType_InvalidParameter_Declarations, berrors.BknBackend_ObjectType_InternalError); err != nil {
		return []string{}, err
	}

	// Create.
	otIDs := make([]string, 0, len(createObjectTypes))
	for _, objectType := range createObjectTypes {
		otIDs = append(otIDs, objectType.OTID)
	}
	if len(createObjectTypes) == 1 {
		err = ots.ota.CreateObjectType(ctx, tx, createObjectTypes[0])
		if err != nil {
			logger.Errorf("CreateObjectType error: %s", err.Error())
			span.SetStatus(codes.Error, "创建对象类失败")

			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(err.Error())
		}
		err = ots.ota.CreateObjectTypeStatus(ctx, tx, createObjectTypes[0])
		if err != nil {
			logger.Errorf("CreateObjectTypeStatus error: %s", err.Error())
			span.SetStatus(codes.Error, "创建对象类状态失败")

			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(err.Error())
		}
	} else if len(createObjectTypes) > 1 {
		err = ots.ota.CreateObjectTypes(ctx, tx, createObjectTypes)
		if err != nil {
			logger.Errorf("CreateObjectTypes error: %s", err.Error())
			span.SetStatus(codes.Error, "Batch create object types failed")
			if constraint, duplicate := common.DatabaseUniqueConstraint(err); duplicate {
				if strings.Contains(constraint, "name") {
					return []string{}, httperrors.NewHTTPError(ctx, http.StatusForbidden,
						berrors.BknBackend_ObjectType_ObjectTypeNameExisted).
						WithErrorDetails("One or more object type names already exist")
				}
				return []string{}, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_ObjectType_ObjectTypeIDExisted).
					WithErrorDetails("One or more object type IDs already exist")
			}
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(err.Error())
		}
		err = ots.ota.CreateObjectTypeStatuses(ctx, tx, createObjectTypes)
		if err != nil {
			logger.Errorf("CreateObjectTypeStatuses error: %s", err.Error())
			span.SetStatus(codes.Error, "Batch create object type statuses failed")
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(err.Error())
		}
	}
	for _, objectType := range createObjectTypes {
		// Create object type-to-group relationships as needed.
		if needCreateConceptGroupRelation {
			// Create missing object type-to-group relationships after retrieving existing bindings.
			if len(objectType.ConceptGroups) > 0 {
				err = ots.handleGroupRelations(ctx, tx, objectType, currentTime, strictMode)
				if err != nil {
					span.SetStatus(codes.Error, "处理对象类与分组的关系失败")
					return []string{}, err
				}
			}
		}
	}
	parentItems := interfaces.KNChildResourceParents(objectTypes[0].KNID, otIDs)
	if err = ots.ps.UpsertResourceParents(ctx, interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.RESOURCE_TYPE_KN, parentItems); err != nil {
		return []string{}, err
	}
	permission.TrackResourceParents(ctx, interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		interfaces.RESOURCE_TYPE_KN, parentItems)

	// Update.
	if len(updateObjectTypes) == 1 {
		err = ots.updateObjectType(ctx, tx, updateObjectTypes[0], strictMode,
			needCreateConceptGroupRelation, false)
		if err != nil {
			return []string{}, err
		}
	} else if len(updateObjectTypes) > 1 {
		if err = ots.refuseBoundMeanwhile(ctx, tx, updateObjectTypes...); err != nil {
			return []string{}, err
		}
		err = ots.ota.UpdateObjectTypes(ctx, tx, updateObjectTypes)
		if err != nil {
			logger.Errorf("UpdateObjectTypes error: %s", err.Error())
			span.SetStatus(codes.Error, "Batch update object types failed")
			return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(err.Error())
		}
		if needCreateConceptGroupRelation {
			for _, objectType := range updateObjectTypes {
				if err = ots.syncObjectGroups(ctx, tx, *objectType, currentTime, strictMode); err != nil {
					return []string{}, err
				}
			}
		}
	}

	insetObjectTypes := createObjectTypes
	insetObjectTypes = append(insetObjectTypes, updateObjectTypes...)
	if err = savedKinds(ctx, tx, insetObjectTypes, storedKinds); err != nil {
		return []string{}, err
	}
	err = ots.InsertDatasetData(ctx, insetObjectTypes)
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "对象类索引写入失败")

		return []string{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return otIDs, nil
}

// CheckOverwriteDeclarations lists what an overwrite import of objectTypes would clear, and records
// the definitions it would write for the network check, before the import writes anything: an
// import refuses once, for every kind of definition together, and its writes reach beyond the
// transaction, so a refusal must come before the first of them.
func (ots *objectTypeService) CheckOverwriteDeclarations(ctx context.Context, knID string, branch string,
	objectTypes []*interfaces.ObjectType, mode string) error {
	if len(objectTypes) == 0 {
		return nil
	}
	for _, objectType := range objectTypes {
		objectType.KNID = knID
		objectType.Branch = branch
	}
	creates, updates, err := ots.handleObjectTypeImportMode(ctx, mode, objectTypes)
	if err != nil {
		return err
	}
	if err = ots.checkOverwriteKeepsDeclarations(ctx, nil, updates, !permission.KNImportPermissionPrechecked(ctx)); err != nil {
		return err
	}
	_, err = ots.nr.CheckSave(ctx, knID, branch,
		logics.SavedDefinitions{ObjectTypes: append(append([]*interfaces.ObjectType{}, creates...), updates...)})
	return err
}

// ValidateObjectTypes authorizes the validation request and checks dependency
// existence without writing to the database.
func (ots *objectTypeService) ValidateObjectTypes(ctx context.Context, knID string, branch string,
	objectTypes []*interfaces.ObjectType, strictMode bool, batch *interfaces.BatchIDIndex, mode string) error {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ValidateObjectTypes")
	defer span.End()

	if len(objectTypes) == 0 {
		return nil
	}

	var err error
	if !permission.DependencyValidationPermissionPrechecked(ctx) {
		err = ots.ps.CheckPermission(ctx, interfaces.PermissionResource{
			Type: interfaces.RESOURCE_TYPE_KN,
			ID:   knID,
		}, []string{interfaces.OPERATION_TYPE_MODIFY})
		if err != nil {
			return err
		}
	}
	ctx = permission.WithDependencyValidationPermissionPrechecked(ctx)

	creates, updates, err := ots.handleObjectTypeImportMode(ctx, mode, objectTypes)
	if err != nil {
		return err
	}
	// Validation has checked modify on the network only; the object types being overwritten are
	// checked before their declarations are listed.
	if err = ots.checkOverwriteKeepsDeclarations(ctx, nil, updates, !permission.KNImportPermissionPrechecked(ctx)); err != nil {
		return err
	}
	// Only what the import would write counts: an object type ignore skips keeps its stored name and
	// aliases.
	if err = ots.checkAliasNames(ctx, knID, branch, append(append([]*interfaces.ObjectType{}, creates...), updates...)); err != nil {
		return err
	}

	storedKinds, err := ots.prepareSavedKinds(ctx, objectTypes, mode)
	if err != nil {
		return err
	}
	for _, objectType := range objectTypes {
		objectType.KNID = knID
		objectType.Branch = branch
		if stored := storedKinds[objectType.OTID]; stored == nil || mode != interfaces.ImportMode_Ignore {
			if err := prepareKinds(ctx, objectType, stored); err != nil {
				return err
			}
		}
		if err := validateDeclarations(ctx, objectType); err != nil {
			return err
		}
		if err := ots.checkNetworkDeclarations(ctx, objectType); err != nil {
			return err
		}
		if strictMode {
			if err := ots.validateObjectTypeStrictExternalDeps(ctx, objectType); err != nil {
				return err
			}

			// Validate concept groups. Same-batch group IDs are treated as pending creation and skip storage lookup.
			if len(objectType.ConceptGroups) > 0 {
				cgIDs := []string{}
				for _, cg := range objectType.ConceptGroups {
					cgIDs = append(cgIDs, cg.CGID)
				}
				cgIDs = common.DuplicateSlice(cgIDs)

				var needDBLookup []string
				for _, id := range cgIDs {
					if batch != nil && batchindex.HasConceptGroupID(id, batch) {
						continue
					}
					needDBLookup = append(needDBLookup, id)
				}
				if len(needDBLookup) == 0 {
					continue
				}

				tx, err := ots.db.Begin()
				if err != nil {
					return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
						WithErrorDetails(err.Error())
				}
				defer func() { _ = tx.Rollback() }()

				conceptGroups, err := ots.cga.GetConceptGroupsByIDs(ctx, tx, knID, branch, needDBLookup)
				if err != nil {
					return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_ObjectType_InternalError).
						WithErrorDetails(fmt.Sprintf("GetConceptGroupsByIDs failed: %s", err.Error()))
				}
				if len(conceptGroups) != len(needDBLookup) {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.ConceptGroupsNotFound", map[string]any{"expected": len(needDBLookup), "actual": len(conceptGroups)})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
				}
			}
		}
	}

	if err = ots.nr.SaveRefusal(ctx, knID, branch,
		logics.SavedDefinitions{ObjectTypes: append(append([]*interfaces.ObjectType{}, creates...), updates...)},
		berrors.BknBackend_ObjectType_InvalidParameter_Declarations, berrors.BknBackend_ObjectType_InternalError); err != nil {
		return err
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (ots *objectTypeService) ListObjectTypes(ctx context.Context, tx *sql.Tx,
	query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, int, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "查询对象类列表")
	defer span.End()
	// Keep the read transaction scoped to the database operation. Permission and account
	// lookups are remote calls and must not hold a database connection while they run.
	var err error
	ownedTx := tx == nil
	if tx == nil {
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
	}

	listQuery := query
	listQuery.Offset = 0
	listQuery.Limit = -1
	objectTypes, err := ots.ota.ListObjectTypes(ctx, tx, listQuery)
	if err != nil {
		if ownedTx {
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				otellog.LogError(ctx, "ListObjectTypes Transaction Rollback Error", rollbackErr)
			}
		}
		logger.Errorf("ListObjectTypes error: %s", err.Error())
		span.SetStatus(codes.Error, "List object types error")

		return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	if ownedTx {
		if err := tx.Commit(); err != nil {
			otellog.LogError(ctx, "ListObjectTypes Transaction Commit Failed", err)
			return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
		}
		otellog.LogDebug(ctx, "ListObjectTypes Transaction Commit Success")
	}
	if interfaces.IsAuthorizationResourceCatalog(ctx) {
		total := len(objectTypes)
		return permission.PaginateKNChildCandidates(objectTypes, query.Offset, query.Limit), total, nil
	}

	var operationMap map[string]interfaces.PermissionResourceOps
	objectTypes, total, operationMap, err := permission.FilterAndPaginateKNChildrenWithOperations(ctx, ots.ps,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, query.KNID, objectTypes,
		func(objectType *interfaces.ObjectType) string { return objectType.OTID }, query.Offset, query.Limit)
	if err != nil {
		return []*interfaces.ObjectType{}, 0, err
	}
	for _, objectType := range objectTypes {
		objectType.Operations = operationMap[interfaces.KNChildResourceID(query.KNID, objectType.OTID)].Operations
	}
	if len(objectTypes) == 0 {
		span.SetStatus(codes.Ok, "")
		return objectTypes, total, nil
	}

	if !interfaces.IsAccountNameEnrichmentDeferred(ctx) {
		accountInfos := make([]*interfaces.AccountInfo, 0, len(objectTypes)*2)
		for _, objectType := range objectTypes {
			accountInfos = append(accountInfos, &objectType.Creator, &objectType.Updater)
		}

		err = ots.ums.GetAccountNames(ctx, accountInfos)
		if err != nil {
			span.SetStatus(codes.Error, "GetAccountNames error")

			return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
		}
	}

	// The object-type workspace needs the current resource index projection. Keep the lightweight
	// authorization-resource picker free of this extra resource read.
	if !interfaces.IsAuthorizationResourceCatalog(ctx) {
		if err = ots.enrichObjectTypes(ctx, objectTypes); err != nil {
			return []*interfaces.ObjectType{}, 0, err
		}
	}

	// Object type groups are intentionally omitted from this response.
	// otGroups, err := ots.cga.GetConceptGroupsByOTIDs(ctx, tx, interfaces.ConceptGroupRelationsQueryParams{
	// 	KNID:   query.KNID,
	// 	Branch: query.Branch,
	// 	OTIDs:  otIDs,
	// })
	// if err != nil {
	// 	span.SetStatus(codes.Error, "GetConceptGroupsByOTIDs error")

	// 	return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
	// 		berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	// }

	// View information and mapped field display names are intentionally omitted.
	// for _, objectType := range objectTypes {
	// 	// Get view field display names.
	// 	if objectType.DataSource != nil && objectType.DataSource.ID != "" {
	// 		dataView, err := ots.dva.GetDataViewByID(ctx, objectType.DataSource.ID)
	// 		if err != nil {
	// 			return []*interfaces.ObjectType{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
	// 				berrors.BknBackend_ObjectType_InternalError_GetDataViewByIDFailed).
	// 				WithErrorDetails(err.Error())
	// 		}
	// 		if dataView == nil {
	// 			otellog.LogWarn(ctx, fmt.Sprintf("Object type [%s]'s Data view %s not found", objectType.OTID, objectType.DataSource.ID))
	// 		} else {
	// 			objectType.DataSource.Name = dataView.ViewName
	// 			// Resolve data-property mapped field display names.
	// 			for j, prop := range objectType.DataProperties {
	// 				// Resolve the field display name only when it is present.
	// 				if prop.MappedField != nil {
	// 					if field, exists := dataView.FieldsMap[prop.MappedField.Name]; exists {
	// 						objectType.DataProperties[j].MappedField.DisplayName = field.DisplayName
	// 						objectType.DataProperties[j].MappedField.Type = field.Type
	// 					}
	// 				}
	// 				// Return supported operators for string properties.
	// 				objectType.DataProperties[j].ConditionOperations = ots.processConditionOperations(objectType, prop, dataView)
	// 			}
	// 		}
	// 	}

	// 	// Add group information to object types.
	// 	objectType.ConceptGroups = otGroups[objectType.OTID]
	// }

	span.SetStatus(codes.Ok, "")
	return objectTypes, total, nil
}

// ListObjectTypeSummaries performs authorization before storage count and
// pagination, then projects operations only for the returned page.
func (ots *objectTypeService) ListObjectTypeSummaries(ctx context.Context, tx *sql.Tx,
	query interfaces.ObjectTypesQueryParams) ([]*interfaces.ObjectType, int, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "List object type summaries")
	defer span.End()

	pageQuery := query
	if !interfaces.IsAuthorizationResourceCatalog(ctx) {
		scope, err := ots.ps.ListAccessibleResources(ctx, interfaces.RESOURCE_TYPE_OBJECT_TYPE,
			interfaces.OPERATION_TYPE_VIEW_DETAIL)
		if err != nil {
			return nil, 0, err
		}
		if scope.RequiresCandidateFilter {
			candidateQuery := query
			candidateQuery.Offset = 0
			candidateQuery.Limit = -1
			candidates, err := ots.ota.ListObjectTypeSummaries(ctx, tx, candidateQuery)
			if err != nil {
				return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
					berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
			}
			visible, err := ots.filterObjectTypeSummaryOperations(ctx, query.KNID, candidates)
			if err != nil {
				return nil, 0, err
			}
			total := len(visible)
			start := min(max(query.Offset, 0), total)
			end := total
			if query.Limit > 0 {
				end = min(start+query.Limit, total)
			}
			page := visible[start:end]
			if err := ots.loadObjectTypeSummaryAccounts(ctx, page); err != nil {
				return nil, 0, err
			}
			ots.enrichObjectTypeIndexStatuses(ctx, page)
			span.SetStatus(codes.Ok, "")
			return page, total, nil
		}
		if !scope.Unrestricted {
			visible := make(map[string]struct{}, len(scope.ResourceIDs))
			visibleIDs := make([]string, 0, len(scope.ResourceIDs))
			for _, resourceID := range scope.ResourceIDs {
				if childID, ok := interfaces.KNChildIDFromResourceID(query.KNID, resourceID); ok {
					if _, exists := visible[childID]; exists {
						continue
					}
					visible[childID] = struct{}{}
					visibleIDs = append(visibleIDs, childID)
				}
			}
			ids := make([]string, 0, len(visible))
			if query.OTIDS == nil {
				ids = append(ids, visibleIDs...)
			} else {
				for _, id := range query.OTIDS {
					if _, ok := visible[id]; ok {
						ids = append(ids, id)
					}
				}
			}
			pageQuery.OTIDS = ids
		}
	}

	total, err := ots.ota.GetObjectTypesTotal(ctx, pageQuery)
	if err != nil {
		return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	items, err := ots.ota.ListObjectTypeSummaries(ctx, tx, pageQuery)
	if err != nil {
		return nil, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	if interfaces.IsAuthorizationResourceCatalog(ctx) || len(items) == 0 {
		return items, total, nil
	}
	visibleItems, err := ots.filterObjectTypeSummaryOperations(ctx, query.KNID, items)
	if err != nil {
		return nil, 0, err
	}
	if err := ots.loadObjectTypeSummaryAccounts(ctx, visibleItems); err != nil {
		return nil, 0, err
	}
	ots.enrichObjectTypeIndexStatuses(ctx, visibleItems)
	span.SetStatus(codes.Ok, "")
	return visibleItems, total, nil
}

func (ots *objectTypeService) filterObjectTypeSummaryOperations(ctx context.Context, knID string,
	items []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	childIDs := make([]string, 0, len(items))
	for _, item := range items {
		childIDs = append(childIDs, item.OTID)
	}
	operations, err := permission.FilterKNChildResourceIDsWithOperations(ctx, ots.ps,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, interfaces.KNChildResourceIDs(knID, childIDs),
		interfaces.OPERATION_TYPE_VIEW_DETAIL)
	if err != nil {
		return nil, err
	}
	visibleItems := make([]*interfaces.ObjectType, 0, len(items))
	for _, item := range items {
		resourceID := interfaces.KNChildResourceID(knID, item.OTID)
		resourceOps, ok := operations[resourceID]
		if !ok {
			continue
		}
		item.Operations = resourceOps.Operations
		visibleItems = append(visibleItems, item)
	}
	return visibleItems, nil
}

func (ots *objectTypeService) loadObjectTypeSummaryAccounts(ctx context.Context,
	items []*interfaces.ObjectType) error {
	accountInfos := make([]*interfaces.AccountInfo, 0, len(items)*2)
	for _, item := range items {
		accountInfos = append(accountInfos, &item.Creator, &item.Updater)
	}
	if len(accountInfos) == 0 {
		return nil
	}
	if err := ots.ums.GetAccountNames(ctx, accountInfos); err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	return nil
}

// GetObjectTypeMappingSchema reads only the saved resource binding and projects its fields for mapping.
func (ots *objectTypeService) GetObjectTypeMappingSchema(ctx context.Context, knID, branch, otID string) (*interfaces.ObjectTypeMappingSchema, error) {
	bound, err := ots.mappingObjectType(ctx, knID, branch, otID)
	if err != nil {
		return nil, err
	}
	resource, err := ots.vbs.GetResourceSchema(ctx, bound.DataSource.ID, interfaces.OPERATION_TYPE_VIEW_DETAIL, false)
	userScoped := true
	if kind, _ := logics.DependencyErrorKind(err); kind == interfaces.DependencyForbidden {
		resource, err = ots.readMappingSchemaByProxy(ctx, bound)
		userScoped = false
	}
	notFound := httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound).
		WithErrorDetails("bound resource schema not found")
	if err != nil {
		return nil, logics.MapDependencyError(ctx, err, userScoped, notFound, berrors.BknBackend_ObjectType_InternalError)
	}
	if resource == nil {
		return nil, notFound
	}
	fields := make([]interfaces.ObjectTypeMappingField, 0, len(resource.SchemaDefinition))
	for _, field := range resource.SchemaDefinition {
		if field != nil {
			fields = append(fields, interfaces.ObjectTypeMappingField{
				Name: field.Name, Type: field.Type, DisplayName: field.DisplayName, Description: field.Description,
			})
		}
	}
	return &interfaces.ObjectTypeMappingSchema{ResourceID: bound.DataSource.ID, Fields: fields}, nil
}

func (ots *objectTypeService) mappingObjectType(ctx context.Context, knID, branch, otID string) (*interfaces.ObjectType, error) {
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, []string{otID}); err != nil {
		return nil, err
	}
	resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otID)
	if err := ots.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL, interfaces.OPERATION_TYPE_MODIFY}); err != nil {
		return nil, err
	}
	bound, err := ots.ota.GetObjectTypeByID(ctx, nil, knID, branch, otID)
	if err != nil {
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) {
			return nil, httpErr
		}
		common.LogSafeError(ctx, "Load object type mapping binding failed", err)
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_ObjectType_InternalError)
	}
	if bound == nil || bound.DataSource == nil || bound.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE || bound.DataSource.ID == "" {
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound).
			WithErrorDetails("object type has no bound resource")
	}
	return bound, nil
}

func (ots *objectTypeService) canReadMappingSchemaByProxy(ctx context.Context, knID, branch string) bool {
	caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	return caller.ID != "" && caller.Type != "" && ots.knProxyResolver() != nil &&
		(branch == interfaces.DRAFT_BRANCH || logics.ProxyCoversBranch(ctx, knID, branch))
}

func (ots *objectTypeService) readMappingSchemaByProxy(ctx context.Context, bound *interfaces.ObjectType) (*interfaces.VegaResource, error) {
	denied := httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
		WithErrorDetails("no published proxy grant for this object type and resource")
	if !ots.canReadMappingSchemaByProxy(ctx, bound.KNID, bound.Branch) {
		return nil, denied
	}
	// Drafts can reuse only the exact binding already in the synchronized published snapshot.
	binding := interfaces.KNProxyBinding{
		ChildType:  interfaces.MODULE_TYPE_OBJECT_TYPE,
		ChildID:    bound.OTID,
		TargetType: proxyTargetTypeResource,
		TargetID:   bound.DataSource.ID,
		Operation:  interfaces.OPERATION_TYPE_VIEW_DETAIL,
	}
	mapping, resolved, err := ots.knProxyResolver().ResolveKNProxyBindings(ctx, bound.KNID, []interfaces.KNProxyBinding{binding})
	if err != nil {
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) && (httpErr.ErrorCode == berrors.BknBackend_KnowledgeNetwork_ProxyMappingNotFound ||
			httpErr.ErrorCode == berrors.BknBackend_KnowledgeNetwork_ProxyDisabled) {
			return nil, denied
		}
		return nil, err
	}
	if mapping == nil || mapping.KNID != bound.KNID || strings.TrimSpace(mapping.ProxyAccountID) == "" ||
		mapping.ProxyAccountType != interfaces.KNProxyAccountTypeApp ||
		!slices.ContainsFunc(resolved, func(candidate interfaces.KNProxyBinding) bool {
			return proxyBindingKey(candidate) == proxyBindingKey(binding)
		}) {
		return nil, denied
	}
	proxy := interfaces.AccountInfo{ID: mapping.ProxyAccountID, Type: mapping.ProxyAccountType}
	proxyCtx := interfaces.WithProxyAccount(ctx, proxy)
	resource, err := ots.vbs.GetResourceSchema(proxyCtx, binding.TargetID, binding.Operation, true)
	caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	logger.Infof("KN proxy mapping schema read: caller_id=%s kn_id=%s object_type_id=%s proxy_account_id=%s resource_id=%s error=%s",
		caller.ID, bound.KNID, bound.OTID, proxy.ID, binding.TargetID, common.SafeErrorSummary(err))
	return resource, err
}

func (ots *objectTypeService) GetObjectTypesByIDs(ctx context.Context, tx *sql.Tx,
	knID string, branch string, otIDs []string) ([]*interfaces.ObjectType, error) {
	// Get object types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询对象类[%s]信息", otIDs))
	defer span.End()

	otIDs = common.DuplicateSlice(otIDs)
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, otIDs); err != nil {
		return nil, err
	}
	metricExecution := permission.IsMetricExecutionModelRead(ctx)
	if metricExecution {
		if err := permission.CheckKNChildBatchPermission(ctx, ots.ps, interfaces.RESOURCE_TYPE_OBJECT_TYPE,
			knID, otIDs, interfaces.OPERATION_TYPE_QUERY_DATA); err != nil {
			return nil, err
		}
	}
	var err error

	// 0. Begin the transaction.
	if tx == nil {
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return []*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		// 0.1 On failure.
		defer func() {
			switch err {
			case nil:
				// Commit the transaction.
				err = tx.Commit()
				if err != nil {
					otellog.LogError(ctx, "GetObjectTypes Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, "GetObjectTypes Transaction Commit Success")
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "GetObjectTypes Transaction Rollback Error", err)
				}
			}
		}()
	}

	// De-duplicate IDs before querying.
	otIDs = common.DuplicateSlice(otIDs)

	// Get basic object type information.
	objectTypes, err := ots.ota.GetObjectTypesByIDs(ctx, tx, knID, branch, otIDs)
	if err != nil {
		logger.Errorf("GetObjectTypesByObjectTypeIDs error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get object types[%s] error: %v", otIDs, err))

		return []*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
	}

	if len(objectTypes) != len(otIDs) {
		errStr := fmt.Sprintf("Exists any object types not found, expect object types nums is [%d], actual object types num is [%d]", len(otIDs), len(objectTypes))
		logger.Errorf(errStr)
		span.SetStatus(codes.Error, errStr)

		return []*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusNotFound,
			berrors.BknBackend_ObjectType_ObjectTypeNotFound).WithErrorDetails(errStr)
	}
	switch {
	case metricExecution:
		// The query_data check above authorizes the internal model read.
	case len(otIDs) == 1:
		operations, err := permission.GetKNChildOperations(ctx, ots.ps,
			interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otIDs[0])
		if err != nil {
			return nil, err
		}
		objectTypes[0].Operations = operations
	default:
		if err = permission.CheckKNChildBatchPermission(ctx, ots.ps,
			interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otIDs, interfaces.OPERATION_TYPE_VIEW_DETAIL); err != nil {
			return nil, err
		}
	}

	// Get object type groups.
	otGroups, err := ots.cga.GetConceptGroupsByOTIDs(ctx, tx, interfaces.ConceptGroupRelationsQueryParams{
		KNID:   knID,
		Branch: branch,
		OTIDs:  otIDs,
	})
	if err != nil {
		span.SetStatus(codes.Error, "GetConceptGroupsByOTIDs error")

		return []*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	// Process the data source and operators.
	err = ots.enrichObjectTypes(ctx, objectTypes)
	if err != nil {
		return []*interfaces.ObjectType{}, err
	}
	for _, objectType := range objectTypes {
		// Add group information to object types.
		objectType.ConceptGroups = otGroups[objectType.OTID]
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(objectTypes)*2)
	for _, objectType := range objectTypes {
		accountInfos = append(accountInfos, &objectType.Creator, &objectType.Updater)
	}

	err = ots.ums.GetAccountNames(ctx, accountInfos)
	if err != nil {
		span.SetStatus(codes.Error, "GetAccountNames error")

		return []*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return objectTypes, nil
}

// FilterObjectTypesForRead projects object metadata through the caller's property-level
// decisions. It intentionally runs only at public response boundaries so internal services
// retain complete models for trusted dependency resolution.
func (ots *objectTypeService) FilterObjectTypesForRead(ctx context.Context, knID string,
	objectTypes []*interfaces.ObjectType) ([]*interfaces.ObjectType, error) {
	filtered := make([]*interfaces.ObjectType, 0, len(objectTypes))
	for _, objectType := range objectTypes {
		if objectType == nil {
			continue
		}
		properties := make([]string, 0, len(objectType.DataProperties))
		for _, property := range objectType.DataProperties {
			if property != nil {
				properties = append(properties, property.Name)
			}
		}
		visibleProperties, err := ots.ps.FilterVisiblePropertyAccess(ctx,
			interfaces.KNChildResourceID(knID, objectType.OTID), properties)
		if err != nil {
			return nil, err
		}
		visible := make(map[string]struct{}, len(visibleProperties))
		for _, property := range visibleProperties {
			visible[property] = struct{}{}
		}
		filtered = append(filtered, filterObjectTypeForRead(objectType, visible))
	}
	return filtered, nil
}

func filterObjectTypeForRead(objectType *interfaces.ObjectType,
	visible map[string]struct{}) *interfaces.ObjectType {
	filtered := *objectType
	filtered.DataProperties = make([]*interfaces.DataProperty, 0, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		if property == nil {
			continue
		}
		if _, allowed := visible[property.Name]; allowed {
			filtered.DataProperties = append(filtered.DataProperties, property)
		}
	}
	filtered.PrimaryKeys = filterVisiblePropertyNames(objectType.PrimaryKeys, visible)
	if _, allowed := visible[objectType.DisplayKey]; !allowed {
		filtered.DisplayKey = ""
	}
	if _, allowed := visible[objectType.IncrementalKey]; !allowed {
		filtered.IncrementalKey = ""
	}
	if objectType.Status != nil {
		status := *objectType.Status
		if _, allowed := visible[status.IncrementalKey]; !allowed {
			status.IncrementalKey = ""
		}
		filtered.Status = &status
	}
	filtered.LogicProperties = make([]*interfaces.LogicProperty, 0, len(objectType.LogicProperties))
	for _, property := range objectType.LogicProperties {
		if logicPropertyVisible(property, visible) {
			filtered.LogicProperties = append(filtered.LogicProperties, property)
		}
	}
	filtered.PropertyMap = make(map[string]string, len(filtered.DataProperties))
	for _, property := range filtered.DataProperties {
		filtered.PropertyMap[property.Name] = property.DisplayName
	}
	return &filtered
}

func filterVisiblePropertyNames(properties []string, visible map[string]struct{}) []string {
	filtered := make([]string, 0, len(properties))
	for _, property := range properties {
		if _, allowed := visible[property]; allowed {
			filtered = append(filtered, property)
		}
	}
	return filtered
}

// LogicPropertyVisible is the rule public reads use to decide whether a logic
// property may be shown, given the data properties the caller may see. Other
// packages that answer about properties -- Cypher's schema -- use it too, so
// what one hides the other does not reveal.
func LogicPropertyVisible(property *interfaces.LogicProperty, visible map[string]struct{}) bool {
	return logicPropertyVisible(property, visible)
}

func logicPropertyVisible(property *interfaces.LogicProperty, visible map[string]struct{}) bool {
	if property == nil {
		return false
	}
	for _, parameter := range property.Parameters {
		if parameter.ValueFrom != interfaces.VALUE_FROM_PROPERTY {
			continue
		}
		name, ok := parameter.Value.(string)
		if !ok {
			return false
		}
		if _, allowed := visible[name]; !allowed {
			return false
		}
	}
	for _, dimension := range property.AnalysisDims {
		if _, allowed := visible[dimension.Name]; !allowed {
			return false
		}
	}
	return true
}

func (ots *objectTypeService) GetObjectTypeSampleData(ctx context.Context,
	knID string, branch string, otID string, query interfaces.ObjectTypeSampleDataQueryParams) (*interfaces.ObjectTypeSampleData, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "query object type sample data")
	defer span.End()

	if query.Limit <= 0 {
		query.Limit = 20
	}
	if query.Limit > 100 {
		query.Limit = 100
	}
	if query.Offset < 0 {
		query.Offset = 0
	}

	objectTypes, err := ots.GetObjectTypesByIDs(ctx, nil, knID, branch, []string{otID})
	if err != nil {
		return nil, err
	}
	if len(objectTypes) == 0 || objectTypes[0] == nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.ObjectTypeNotFound", map[string]any{"objectTypeID": otID})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound,
			berrors.BknBackend_ObjectType_ObjectTypeNotFound).WithErrorDetails(localizedText)
	}

	objectType := objectTypes[0]
	result := &interfaces.ObjectTypeSampleData{
		Columns: []*interfaces.ObjectTypeSampleDataColumn{},
		Entries: []map[string]any{},
		Name:    objectType.OTName,
	}
	if objectType.DataSource == nil || strings.TrimSpace(objectType.DataSource.ID) == "" {
		return result, nil
	}

	fieldMappings := []struct {
		sourceField  string
		propertyName string
	}{}
	outputFields := []string{}
	for _, prop := range objectType.DataProperties {
		if prop == nil || strings.TrimSpace(prop.Name) == "" {
			continue
		}

		title := prop.DisplayName
		if title == "" {
			title = prop.Name
		}
		result.Columns = append(result.Columns, &interfaces.ObjectTypeSampleDataColumn{
			DataIndex: prop.Name,
			Title:     title,
		})

		sourceField := prop.Name
		if prop.MappedField != nil && strings.TrimSpace(prop.MappedField.Name) != "" {
			sourceField = prop.MappedField.Name
		}
		fieldMappings = append(fieldMappings, struct {
			sourceField  string
			propertyName string
		}{
			sourceField:  sourceField,
			propertyName: prop.Name,
		})
		outputFields = append(outputFields, sourceField)
	}

	dsType := objectType.DataSource.Type

	var datasetResp *interfaces.DatasetQueryResponse
	switch dsType {
	case interfaces.DATA_SOURCE_TYPE_RESOURCE:
		datasetResp, err = ots.vbs.QueryResourceData(ctx, objectType.DataSource.ID, &interfaces.ResourceDataQueryParams{
			Paging: interfaces.ResourceDataPagingRequest{
				Mode:   "single",
				Limit:  query.Limit,
				Offset: query.Offset,
			},
			NeedTotal:    query.NeedTotal,
			OutputFields: outputFields,
		})
	default:
		return nil, logics.UnsupportedObjectTypeDataSourceError(ctx, objectType.OTID, dsType)
	}
	if err != nil {
		common.LogSafeError(ctx, "Query object type sample data failed", err)
		span.SetStatus(codes.Error, "query object type sample data failed")
		var parameterErr *interfaces.VegaResourceQueryParameterError
		if errors.As(err, &parameterErr) {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(parameterErr.PublicDetails)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails("object type sample data query failed")
	}
	if datasetResp == nil {
		return result, nil
	}

	for _, entry := range datasetResp.Entries {
		row := map[string]any{}
		for _, mapping := range fieldMappings {
			row[mapping.propertyName] = entry[mapping.sourceField]
		}
		result.Entries = append(result.Entries, row)
	}
	result.TotalCount = datasetResp.TotalCount
	span.SetStatus(codes.Ok, "")
	return result, nil
}

// Update object types.
// UpdateObjectType is the interactive update. A data property of the request keeps the stored
// declarations it leaves out, so an old client that edits a display name does not clear them; an
// import overwrite goes through CreateObjectTypes, where the file is the whole state.
func (ots *objectTypeService) UpdateObjectType(ctx context.Context, tx *sql.Tx, objectType *interfaces.ObjectType, strictMode bool) error {
	return ots.updateObjectType(ctx, tx, objectType, strictMode, true, true)
}

// updateObjectType saves an object type over the stored one. keepStoredDeclarations is set for an
// interactive update, which keeps the stored declarations its request leaves out.
func (ots *objectTypeService) updateObjectType(ctx context.Context, tx *sql.Tx,
	objectType *interfaces.ObjectType, strictMode bool, syncConceptGroupRelations bool, keepStoredDeclarations bool) error {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update object type")
	defer span.End()

	if err := refuseUnmadeDatasets(ctx, objectType); err != nil {
		return err
	}
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, objectType.KNID, []string{objectType.OTID}); err != nil {
		return err
	}
	_, exists, err := ots.CheckObjectTypeExistByID(ctx, objectType.KNID, objectType.Branch, objectType.OTID)
	if err != nil {
		return err
	}
	if !exists {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
	}
	resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		objectType.KNID, objectType.OTID)
	err = ots.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_MODIFY})
	if err != nil {
		return err
	}
	if err := ots.refuseBoundMeanwhile(ctx, tx, objectType); err != nil {
		return err
	}
	var storedForKinds *interfaces.ObjectType
	if keepStoredDeclarations {
		stored, err := ots.ota.GetObjectTypeByID(ctx, tx, objectType.KNID, objectType.Branch, objectType.OTID)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_ObjectType_InternalError_GetObjectTypeByIDFailed).
				WithErrorDetails(err.Error())
		}
		storedForKinds = stored
		keepUndeclared(objectType, stored)
		// An overwrite import prepares the kinds in CreateObjectTypes.
		if err := prepareKinds(ctx, objectType, stored); err != nil {
			return err
		}
	}

	if err := validateDeclarations(ctx, objectType); err != nil {
		return err
	}
	if err := ots.checkNetworkDeclarations(ctx, objectType); err != nil {
		return err
	}
	if err := ots.checkAliasNames(ctx, objectType.KNID, objectType.Branch, []*interfaces.ObjectType{objectType}); err != nil {
		return err
	}
	// An overwrite import checks in CreateObjectTypes, with the rest of its save.
	if keepStoredDeclarations {
		if err := ots.nr.SaveRefusal(ctx, objectType.KNID, objectType.Branch,
			logics.SavedDefinitions{ObjectTypes: []*interfaces.ObjectType{objectType}},
			berrors.BknBackend_ObjectType_InvalidParameter_Declarations, berrors.BknBackend_ObjectType_InternalError); err != nil {
			return err
		}
	}
	if strictMode {
		if err := ots.validateObjectTypeStrictExternalDeps(ctx, objectType); err != nil {
			return err
		}
	}

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	objectType.Updater = accountInfo

	currentTime := time.Now().UnixMilli() // Object type update_time uses an integer type.
	objectType.UpdateTime = currentTime

	bknObj := logics.ToBKNObjectType(objectType)
	objectType.BKNRawContent = bknsdk.SerializeObjectType(bknObj)

	if tx == nil {
		// 0. Begin the transaction.
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if err = logics.GuardDefinitionWrite(ctx, tx, objectType.KNID, objectType.Branch, false); err != nil {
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
					otellog.LogError(ctx, "UpdateObjectType Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, fmt.Sprintf("UpdateObjectType Transaction Commit Success: %s", objectType.OTName))
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "UpdateObjectType Transaction Rollback Error", rollbackErr)
				}
			}
		}()
	}
	if err = logics.CheckDefinitionRevision(ctx, tx, interfaces.RevisionKindObjectType, objectType.KNID, objectType.Branch, objectType.OTID); err != nil {
		return err
	}

	// Update model information.
	err = ots.ota.UpdateObjectType(ctx, tx, objectType)
	if err != nil {
		logger.Errorf("UpdateObjectType error: %s", err.Error())
		span.SetStatus(codes.Error, "修改对象类失败")

		return objectTypeUpdateError(ctx, err)
	}
	// Standalone object updates retain full-replacement group semantics. Whole-network import
	// defers relationships to its normalized additive membership plan.
	if syncConceptGroupRelations {
		if err := ots.syncObjectGroups(ctx, tx, *objectType, currentTime, strictMode); err != nil {
			return err
		}
	}
	// An overwrite import keeps what the kinds make in CreateObjectTypes, with the rest of its save.
	if keepStoredDeclarations {
		if err = savedKinds(ctx, tx, []*interfaces.ObjectType{objectType},
			map[string]*interfaces.ObjectType{objectType.OTID: storedForKinds}); err != nil {
			return err
		}
	}

	err = ots.InsertDatasetData(ctx, []*interfaces.ObjectType{objectType})
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "对象类索引写入失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// Update object type data properties.
func (ots *objectTypeService) UpdateDataProperties(ctx context.Context,
	objectType *interfaces.ObjectType, dataProperties []*interfaces.DataProperty, strictMode bool) error {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update object type")
	defer span.End()

	if err := permission.ValidateKNChildAuthorizationIDs(ctx, objectType.KNID, []string{objectType.OTID}); err != nil {
		return err
	}
	resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE,
		objectType.KNID, objectType.OTID)
	err := ots.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_MODIFY})
	if err != nil {
		return err
	}
	// The only kind there is, event, keeps the properties of its object types.
	if len(objectType.Kinds) > 0 {
		return invalidKinds(ctx, "the platform keeps the data properties of object type %s, which is of kinds %v",
			objectType.OTID, objectType.Kinds)
	}

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	objectType.Updater = accountInfo
	currentTime := time.Now().UnixMilli() // Object type update_time uses an integer type.
	objectType.UpdateTime = currentTime

	propMap := map[string]int{}
	for idx, prop := range objectType.DataProperties {
		propMap[prop.Name] = idx
	}
	for _, prop := range dataProperties {
		if idx, ok := propMap[prop.Name]; ok {
			// An interactive update: the stored declarations the request leaves out are kept.
			prop.KeepUndeclared(objectType.DataProperties[idx])
			objectType.DataProperties[idx] = prop // Update an existing data property.
		} else {
			objectType.DataProperties = append(objectType.DataProperties, prop) // Add a new data property.
		}
	}
	if err := validateDeclarations(ctx, objectType); err != nil {
		return err
	}
	if err := ots.checkNetworkDeclarations(ctx, objectType); err != nil {
		return err
	}
	if strictMode {
		if err := ots.checkUpdatedMappedFields(ctx, objectType, dataProperties); err != nil {
			return err
		}
	}

	bknObj := logics.ToBKNObjectType(objectType)
	objectType.BKNRawContent = bknsdk.SerializeObjectType(bknObj)

	// 0. Begin the transaction.
	var tx *sql.Tx
	tx, err = ots.db.Begin()
	if err != nil {
		otellog.LogError(ctx, "Begin transaction error", err)

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
			WithErrorDetails(err.Error())
	}
	if err = logics.GuardDefinitionWrite(ctx, tx, objectType.KNID, objectType.Branch, false); err != nil {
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
				otellog.LogError(ctx, "UpdateObjectType Transaction Commit Failed", err)
				return
			}
			otellog.LogDebug(ctx, fmt.Sprintf("UpdateObjectType Transaction Commit Success: %s", objectType.OTName))
		default:
			rollbackErr := tx.Rollback()
			if rollbackErr != nil {
				otellog.LogError(ctx, "UpdateObjectType Transaction Rollback Error", rollbackErr)
			}
		}
	}()
	if err = logics.CheckDefinitionRevision(ctx, tx, interfaces.RevisionKindObjectType, objectType.KNID, objectType.Branch, objectType.OTID); err != nil {
		return err
	}

	// Update model information.
	err = ots.ota.UpdateDataProperties(ctx, tx, objectType)
	if err != nil {
		logger.Errorf("UpdateObjectType error: %s", err.Error())
		span.SetStatus(codes.Error, "修改对象类失败")

		return objectTypeUpdateError(ctx, err)
	}

	err = ots.InsertDatasetData(ctx, []*interfaces.ObjectType{objectType})
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "对象类索引写入失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// checkUpdatedMappedFields refuses the updated properties mapped to a field the bound
// resource does not have. Only those are checked: another property whose mapping went
// stale is the detail's to show, and must not block this update. The resource is read as
// strict validation reads it; a failed read leaves the check out, as the update does not
// depend on it otherwise.
func (ots *objectTypeService) checkUpdatedMappedFields(ctx context.Context, objectType *interfaces.ObjectType,
	updated []*interfaces.DataProperty) error {
	if objectType.DataSource == nil || objectType.DataSource.ID == "" ||
		objectType.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE || logics.KeepsResource(objectType) {
		return nil
	}
	lookupCtx := interfaces.WithDependencyBindingScope(ctx, objectType.KNID,
		interfaces.MODULE_TYPE_OBJECT_TYPE, objectType.OTID)
	resource, _, err := logics.ReadDependencyResourceSchema(lookupCtx, ots.vbs,
		objectType.DataSource.ID, interfaces.OPERATION_TYPE_VIEW_DETAIL)
	if err != nil || resource == nil {
		otellog.LogWarn(ctx, fmt.Sprintf("Object type [%s]'s mapped fields were not checked: its resource %s could not be read",
			objectType.OTID, objectType.DataSource.ID))
		return nil
	}
	return missingMappedFieldsError(ctx, objectType, resource, updated)
}

func (ots *objectTypeService) DeleteObjectTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) (err error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete object types")
	defer span.End()
	if tx == nil {
		var cleanupTracker *permission.AuthorizationCleanupTracker
		var trackerOwner bool
		ctx, cleanupTracker, trackerOwner = permission.WithAuthorizationCleanupTracker(ctx)
		defer func() {
			if trackerOwner && err == nil {
				err = cleanupTracker.Cleanup(ctx, ots.ps)
			}
		}()
	}

	otIDs = common.DuplicateSlice(otIDs)
	if err := permission.ValidateKNChildAuthorizationIDs(ctx, knID, otIDs); err != nil {
		return err
	}
	if len(otIDs) == 1 {
		_, exists, err := ots.CheckObjectTypeExistByID(ctx, knID, branch, otIDs[0])
		if err != nil {
			return err
		}
		if !exists {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		}
		resource := interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otIDs[0])
		if err := ots.ps.CheckPermission(ctx, resource, []string{interfaces.OPERATION_TYPE_DELETE}); err != nil {
			return err
		}
	} else {
		objectTypes, err := ots.ota.GetObjectTypesByIDs(ctx, tx, knID, branch, otIDs)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
		}
		if len(objectTypes) != len(otIDs) {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound)
		}
		if err := permission.CheckKNChildBatchPermission(ctx, ots.ps,
			interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, otIDs, interfaces.OPERATION_TYPE_DELETE); err != nil {
			return err
		}
	}
	// A definition another one still refers to stays: deleting it would leave the reference dangling.
	if err := ots.nr.DeleteRefusal(ctx, knID, branch, interfaces.RESOURCE_TYPE_OBJECT_TYPE, otIDs,
		berrors.BknBackend_ObjectType_StillReferenced, berrors.BknBackend_ObjectType_InternalError); err != nil {
		return err
	}
	// The object types of a kind are handed to it before they go.
	var deleting []*interfaces.ObjectType
	if logics.AnyObjectTypeKind() {
		deleting, err = ots.ota.GetObjectTypesByIDs(ctx, tx, knID, branch, otIDs)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
		}
	}
	if tx == nil {
		// 0. Begin the transaction.
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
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
					otellog.LogError(ctx, "DeleteObjectTypes Transaction Commit Failed", err)
				}
				otellog.LogDebug(ctx, fmt.Sprintf("DeleteObjectTypes Transaction Commit Success: kn_id:%s,ot_ids:%v", knID, otIDs))
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "DeleteObjectTypes Transaction Rollback Error", rollbackErr)
				}
			}
		}()
	}
	if err = logics.CheckDefinitionRevision(ctx, tx, interfaces.RevisionKindObjectType, knID, branch, otIDs...); err != nil {
		return err
	}
	if err = deletingKinds(ctx, tx, deleting); err != nil {
		return err
	}

	// Delete object types.
	rowsAffect, err := ots.ota.DeleteObjectTypesByIDs(ctx, tx, knID, branch, otIDs)
	if err != nil {
		logger.Errorf("DeleteObjectTypes error: %s", err.Error())
		span.SetStatus(codes.Error, "删除对象类失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}
	logger.Infof("DeleteObjectTypes: Rows affected is %v, request delete ObjectTypeIDs is %v!", rowsAffect, len(otIDs))
	if rowsAffect != int64(len(otIDs)) {
		otellog.LogWarn(ctx, fmt.Sprintf("Delete object types number %v not equal requerst object types number %v!", rowsAffect, len(otIDs)))
	}

	rowsAffect, err = ots.ota.DeleteObjectTypeStatusByIDs(ctx, tx, knID, branch, otIDs)
	if err != nil {
		logger.Errorf("DeleteObjectTypeStatusByIDs error: %s", err.Error())
		span.SetStatus(codes.Error, "删除对象类状态失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	// Record the deleted count in an info log.
	logger.Infof("DeleteObjectTypeStatusByIDs success, the kn_id is [%s], branch is [%s], ot_ids is [%v], rowsAffect is [%d]",
		knID, branch, otIDs, rowsAffect)

	for _, otID := range otIDs {
		docid := interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_OBJECT_TYPE, otID, branch)
		err = ots.vbs.DeleteConceptDatasetDocumentByID(ctx, docid)
		if err != nil {
			logger.Errorf("DeleteDatasetDocumentByID error: %s", err.Error())
			span.SetStatus(codes.Error, "删除对象类概念索引失败")
			return conceptIndexDeleteError(ctx, err)
		}
	}
	if err = DeletePropertyIndex(ctx, ots.vbs, knID, branch, otIDs); err != nil {
		logger.Errorf("DeletePropertyIndex error: %s", err.Error())
		span.SetStatus(codes.Error, "Delete property index failed")
		return conceptIndexDeleteError(ctx, err)
	}

	// Delete this object relations from the concept-to-group relation table.
	// Delete object type-to-group bindings.
	rowsAffect, err = ots.cga.DeleteObjectTypesFromGroup(ctx, tx, interfaces.ConceptGroupRelationsQueryParams{
		KNID:        knID,
		Branch:      branch,
		ConceptType: interfaces.MODULE_TYPE_OBJECT_TYPE,
		OTIDs:       otIDs,
	})
	if err != nil {
		errStr := fmt.Sprintf("DeleteObjectTypesFromGroup failed, the kn_id is [%s], branch is [%s], ot_ids is [%v], error is [%s]",
			knID, "branch", otIDs, err.Error())
		logger.Errorf(errStr)

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).
			WithErrorDetails(errStr)
	}
	// Record the deleted count in an info log.
	logger.Infof("DeleteObjectTypesFromGroup success, the kn_id is [%s], branch is [%s], ot_ids is [%v], rowsAffect is [%d]",
		knID, branch, otIDs, rowsAffect)
	permission.TrackKNChildAuthorizationCleanup(ctx,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, branch, otIDs)

	span.SetStatus(codes.Ok, "")
	return nil
}

// Internal method. Deletes object types and status without permission checks; tx is required.
func (ots *objectTypeService) DeleteObjectTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete object types")
	defer span.End()

	if tx == nil {
		otellog.LogError(ctx, "missing transaction", nil)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
			WithErrorDetails("missing transaction")
	}
	otIDs, err := ots.ota.GetObjectTypeIDsByKnID(ctx, knID, branch)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	// Delete object types.
	rowsAffect, err := ots.ota.DeleteObjectTypesByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteObjectTypes error: %s", err.Error())
		span.SetStatus(codes.Error, "删除对象类失败")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	logger.Infof("DeleteObjectTypes: Rows affected is %v!", rowsAffect)
	rowsAffect, err = ots.ota.DeleteObjectTypeStatusByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteObjectTypeStatusByIDs error: %s", err.Error())
		span.SetStatus(codes.Error, "删除对象类状态失败")
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	// Record the deleted count in an info log.
	logger.Infof("DeleteObjectTypesByKnID success, the kn_id is [%s], branch is [%s], rowsAffect is [%d]",
		knID, branch, rowsAffect)
	permission.TrackKNChildAuthorizationCleanup(ctx,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, knID, branch, otIDs)
	span.SetStatus(codes.Ok, "")
	return nil
}

func (ots *objectTypeService) handleObjectTypeImportMode(ctx context.Context, mode string,
	objectTypes []*interfaces.ObjectType) ([]*interfaces.ObjectType, []*interfaces.ObjectType, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "object type import mode logic")
	defer span.End()

	creates := []*interfaces.ObjectType{}
	updates := []*interfaces.ObjectType{}
	var err error
	existingNamesByID := map[string]string{}
	existingIDsByName := map[string]string{}
	if len(objectTypes) > 1 {
		knID, branch := objectTypes[0].KNID, objectTypes[0].Branch
		ids := make([]string, 0, len(objectTypes))
		names := make([]string, 0, len(objectTypes))
		for _, objectType := range objectTypes {
			if objectType.KNID != knID || objectType.Branch != branch {
				return nil, nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_ObjectType_InvalidParameter)
			}
			ids = append(ids, objectType.OTID)
			names = append(names, objectType.OTName)
		}
		existing, err := ots.ota.GetObjectTypeIdentitiesByIDsOrNames(ctx, knID, branch, ids, names)
		if err != nil {
			otellog.LogError(ctx, fmt.Sprintf("Batch query object type IDs in knowledge network [%s] failed", knID), err)
			return creates, updates, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_CheckObjectTypeIfExistFailed).
				WithErrorDetails(err.Error())
		}
		for _, objectType := range existing {
			existingNamesByID[objectType.OTID] = objectType.OTName
			existingIDsByName[objectType.OTName] = objectType.OTID
		}
	}

	// 3. When the submitted model ID is not empty, validate conflicts with existing model IDs.
	for _, objectType := range objectTypes {
		creates = append(creates, objectType)
		var idExist, nameExist bool
		var existID string
		if len(objectTypes) == 1 {
			_, idExist, err = ots.CheckObjectTypeExistByID(ctx, objectType.KNID, objectType.Branch, objectType.OTID)
			if err != nil {
				return creates, updates, err
			}

			// Validate conflicts between the request and existing model names.
			existID, nameExist, err = ots.CheckObjectTypeExistByName(ctx, objectType.KNID, objectType.Branch, objectType.OTName)
			if err != nil {
				return creates, updates, err
			}
		} else {
			_, idExist = existingNamesByID[objectType.OTID]
			existID, nameExist = existingIDsByName[objectType.OTName]
		}

		// Handle mode: ignore removes it from results, overwrite updates it, and normal returns an error.
		if idExist || nameExist {
			switch mode {
			case interfaces.ImportMode_Normal:
				if idExist {
					errDetails := fmt.Sprintf("The object type with id [%s] already exists!", objectType.OTID)
					logger.Error(errDetails)
					span.SetStatus(codes.Error, errDetails)
					return creates, updates, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
						berrors.BknBackend_ObjectType_ObjectTypeIDExisted).
						WithErrorDetails(errDetails)
				}

				if nameExist {
					errDetails := fmt.Sprintf("object type name '%s' already exists", objectType.OTName)
					logger.Error(errDetails)
					span.SetStatus(codes.Error, errDetails)
					return creates, updates, httperrors.NewHTTPError(ctx, http.StatusForbidden,
						berrors.BknBackend_ObjectType_ObjectTypeNameExisted).
						WithErrorDetails(errDetails)
				}

			case interfaces.ImportMode_Ignore:
				// Skip duplicates.
				// Remove from the create array.
				creates = creates[:len(creates)-1]
			case interfaces.ImportMode_Overwrite:
				if idExist && nameExist {
					// Return an error when both ID and name exist but the named view has a different ID.
					if existID != objectType.OTID {
						errDetails := fmt.Sprintf("ObjectType ID '%s' and name '%s' already exist, but the exist object type id is '%s'",
							objectType.OTID, objectType.OTName, existID)
						logger.Error(errDetails)
						span.SetStatus(codes.Error, errDetails)
						return creates, updates, httperrors.NewHTTPError(ctx, http.StatusForbidden,
							berrors.BknBackend_ObjectType_ObjectTypeNameExisted).
							WithErrorDetails(errDetails)
					} else {
						// Overwrite when ID, name, and metric name exist and the named model ID matches the current model ID.
						// Remove from the create array and add to the update array.
						creates = creates[:len(creates)-1]
						updates = append(updates, objectType)
					}
				}

				// Overwrite when the ID exists and the name does not.
				if idExist && !nameExist {
					// Remove from the create array and add to the update array.
					creates = creates[:len(creates)-1]
					updates = append(updates, objectType)
				}

				// Return an error when the ID does not exist but the name exists.
				if !idExist && nameExist {
					errDetails := fmt.Sprintf("ObjectType ID '%s' does not exist, but name '%s' already exists",
						objectType.OTID, objectType.OTName)
					logger.Error(errDetails)
					span.SetStatus(codes.Error, errDetails)
					return creates, updates, httperrors.NewHTTPError(ctx, http.StatusForbidden,
						berrors.BknBackend_ObjectType_ObjectTypeNameExisted).
						WithErrorDetails(errDetails)
				}

				// Create when ID, name, and metric name do not exist.
				// if !idExist && !nameExist {}
			}
		}
	}
	span.SetStatus(codes.Ok, "")
	return creates, updates, nil
}

// GetObjectTypesMapByIDs resolves object metadata for an already-authorized
// relation or action response. It deliberately performs no independent object
// permission check: callers expose only the simple object reference and mapped
// property display names required to render the authorized parent resource.
func (ots *objectTypeService) GetObjectTypesMapByIDs(ctx context.Context, knID string,
	branch string, otIDs []string, needPropMap bool) (map[string]*interfaces.ObjectType, error) {
	// Get object types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询对象类[%v]信息", otIDs))
	defer span.End()

	// De-duplicate IDs before querying.
	otIDs = common.DuplicateSlice(otIDs)

	// Get basic model information.
	objectTypeArr, err := ots.ota.GetObjectTypesByIDs(ctx, nil, knID, branch, otIDs)
	if err != nil {
		logger.Errorf("GetObjectTypesByObjectTypeIDs error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get object type[%v] error: %v", otIDs, err))
		return map[string]*interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).
			WithErrorDetails(err.Error())
	}

	objectTypeMap := map[string]*interfaces.ObjectType{}
	for _, object := range objectTypeArr {
		if needPropMap {
			propMap := map[string]string{}
			for _, prop := range object.DataProperties {
				propMap[prop.Name] = prop.DisplayName
			}
			object.PropertyMap = propMap
		}
		objectTypeMap[object.OTID] = object
	}

	span.SetStatus(codes.Ok, "")
	return objectTypeMap, nil
}

func (ots *objectTypeService) InsertDatasetData(ctx context.Context, objectTypes []*interfaces.ObjectType) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "对象类索引写入")
	defer span.End()

	if len(objectTypes) == 0 {
		return nil
	}

	if ots.appSetting.ServerSetting.DefaultSmallModelEnabled {
		words := []string{}
		for _, objectType := range objectTypes {
			arr := []string{objectType.OTName}
			// Aliases follow the name; without them the text is as before.
			arr = append(arr, objectType.Aliases...)
			arr = append(arr, objectType.Tags...)
			arr = append(arr, objectType.Comment, objectType.BKNRawContent)
			word := strings.Join(arr, "\n")
			words = append(words, word)
		}

		dftModel, err := ots.mfs.GetDefaultModel(ctx)
		if err != nil {
			logger.Errorf("GetDefaultModel error: %s", err.Error())
			span.SetStatus(codes.Error, "获取默认模型失败")
			return err
		}
		vectors, err := ots.mfs.GetVector(ctx, dftModel, words)
		if err != nil {
			logger.Errorf("GetVector error: %s", err.Error())
			span.SetStatus(codes.Error, "获取业务知识网络向量失败")
			return err
		}

		if len(vectors) != len(objectTypes) {
			logger.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(objectTypes), len(vectors))
			span.SetStatus(codes.Error, "获取业务知识网络向量失败")
			return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]", len(objectTypes), len(vectors))
		}

		for i, objectType := range objectTypes {
			objectType.Vector = vectors[i].Vector
		}
	}

	documents := make([]interfaces.DatasetDocument, 0, len(objectTypes))
	for _, objectType := range objectTypes {
		docid := interfaces.GenerateConceptDocuemtnID(objectType.KNID, interfaces.MODULE_TYPE_OBJECT_TYPE,
			objectType.OTID, objectType.Branch)
		objectType.ModuleType = interfaces.MODULE_TYPE_OBJECT_TYPE

		document, err := vega_backend.NewDatasetDocument(docid, objectType)
		if err != nil {
			logger.Errorf("Failed to build object type index document: %s", err.Error())
			span.SetStatus(codes.Error, "Serialize object type index failed")
			return err
		}
		delete(document.Document, "data_source_metadata_unavailable")
		delete(document.Document, "writable")
		delete(document.Document, "read_only_reason")
		interfaces.IndexLifecycleStatus(document.Document)
		if err := interfaces.EncodeIndexedConstraints(document.Document); err != nil {
			return err
		}
		if properties, ok := document.Document["logic_properties"].([]any); ok {
			for _, property := range properties {
				if value, ok := property.(map[string]any); ok {
					if parameters, exists := value["parameters"]; exists {
						encoded, err := jsoncodec.Marshal(parameters)
						if err != nil {
							return err
						}
						value["parameters"] = string(encoded)
					}
				}
			}
		}
		documents = append(documents, document)
	}
	if err := ots.vbs.WriteConceptDatasetDocuments(ctx, documents); err != nil {
		logger.Errorf("WriteDatasetDocument error: %s", err.Error())
		span.SetStatus(codes.Error, "对象类概念索引写入失败")
		return err
	}
	// Property documents only narrow what search_schema gives in full, and the concept syncer
	// rewrites the ones that are missing or stale, so failing to write them does not fail the
	// object type write.
	if err := WritePropertyIndex(ctx, ots.vbs, ots.propertyEmbedder(), objectTypes); err != nil {
		logger.Warnf("WritePropertyIndex error, left to the concept syncer: %s", err.Error())
	}

	return nil
}

// propertyEmbedder embeds property documents with the default small model, or is nil when it is
// not enabled.
func (ots *objectTypeService) propertyEmbedder() EmbedFunc {
	if !ots.appSetting.ServerSetting.DefaultSmallModelEnabled {
		return nil
	}
	return func(ctx context.Context, texts []string) ([]*cond.VectorResp, error) {
		model, err := ots.mfs.GetDefaultModel(ctx)
		if err != nil {
			return nil, err
		}
		return ots.mfs.GetVector(ctx, model, texts)
	}
}

// type vectorFunc func(ctx context.Context, words []string) ([]cond.VectorResp, error)

func (ots *objectTypeService) SearchObjectTypes(ctx context.Context,
	query *interfaces.ConceptsQuery) (interfaces.ObjectTypes, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "业务知识网络对象类检索")
	defer span.End()

	response := interfaces.ObjectTypes{}
	var err error

	candidateIDs, err := ots.GetObjectTypeIDsByKnID(ctx, query.KNID, query.Branch)
	if err != nil {
		return response, err
	}
	visibleIDs, err := permission.FilterKNChildIDs(ctx, ots.ps,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, query.KNID, candidateIDs,
		interfaces.OPERATION_TYPE_VIEW_DETAIL)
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
				if !ots.appSetting.ServerSetting.DefaultSmallModelEnabled {
					err = errors.New(cond.DEFAULT_SMALL_MODEL_ENABLED_FALSE_ERROR)
					span.SetStatus(codes.Error, err.Error())
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_ObjectType_InternalError).
						WithErrorDetails(err.Error())
				}
				dftModel, err := ots.mfs.GetDefaultModel(ctx)
				if err != nil {
					logger.Errorf("GetDefaultModel error: %s", err.Error())
					span.SetStatus(codes.Error, "获取默认模型失败")
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_ObjectType_InternalError).
						WithErrorDetails(err.Error())
				}
				result, err := ots.mfs.GetVector(ctx, dftModel, []string{word})
				if err != nil {
					logger.Errorf("GetVector error: %s", err.Error())
					span.SetStatus(codes.Error, "获取业务知识网络向量失败")
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_ObjectType_InternalError).
						WithErrorDetails(err.Error())
				}
				return result, nil
			})
		if err != nil {
			logger.Errorf("convert object type condition to filter condition failed: %v", err)
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ConditionDecodeFailed", nil)
			if renderErr != nil {
				logger.Errorf("localized service message failed: %v", renderErr)
			}
			return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_InvalidParameter_ConceptCondition).
				WithErrorDetails(localizedText)
		}
	}
	filterCondition = permission.RestrictDatasetFilterToIDs(filterCondition, visibleIDs)

	// 1. Get object types in the groups.
	otIDMap := map[string]bool{} // Object type IDs in the groups
	otIDs := []string{}          // Object types can overlap between groups, so de-duplicate object type IDs.
	if len(query.ConceptGroups) > 0 {
		// Validate groups by retrieving them by ID.
		cgCnt, err := ots.cga.GetConceptGroupsTotal(ctx, interfaces.ConceptGroupsQueryParams{
			KNID:   query.KNID,
			Branch: query.Branch,
			CGIDs:  query.ConceptGroups,
		})
		if err != nil {
			logger.Errorf("GetConceptGroupsTotal in knowledge network[%s] error: %s", query.KNID, err.Error())
			span.SetStatus(codes.Error, fmt.Sprintf("GetConceptGroupsTotal in knowledge network[%s], error: %v", query.KNID, err))

			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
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

		// Find object type IDs in requested groups within the current business knowledge network.
		otIDArr, err := ots.cga.GetConceptIDsByConceptGroupIDs(ctx, query.KNID,
			query.Branch, query.ConceptGroups, interfaces.MODULE_TYPE_OBJECT_TYPE)
		if err != nil {
			errStr := fmt.Sprintf("GetConceptIDsByConceptGroupIDs failed, kn_id:[%s],branch:[%s],cg_ids:[%v], error: %v",
				query.KNID, query.Branch, query.ConceptGroups, err)
			logger.Errorf(errStr)
			span.SetStatus(codes.Error, errStr)
			span.End()

			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
		}

		// Return empty when the concept groups contain no object types.
		if len(otIDArr) == 0 {
			return response, nil
		}

		for _, otID := range otIDArr {
			if !otIDMap[otID] {
				otIDMap[otID] = true
				otIDs = append(otIDs, otID)
			}
		}
		// The groups' members are a scope as well: a knn picks its neighbours among them.
		filterCondition = permission.ScopeKnnToIDs(filterCondition, otIDs)
	}

	// Decide whether to query the total based on NeedTotal.
	if query.NeedTotal {
		if len(otIDMap) == 0 {
			// Query the total count.
			params := &interfaces.ResourceDataQueryParams{
				FilterCondition: filterCondition,
				Paging: interfaces.ResourceDataPagingRequest{
					Mode:  "single",
					Limit: 1, // Query one entry to obtain the total count.
				},
				NeedTotal: true,
			}
			datasetResp, err := ots.vbs.QueryConceptDatasetData(ctx, params)
			if err != nil {
				logger.Errorf("QueryDatasetData error: %s", err.Error())
				span.SetStatus(codes.Error, "业务知识网络对象类检索查询总数失败")
				return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
					berrors.BknBackend_ObjectType_InternalError).
					WithErrorDetails(err.Error())
			}
			response.TotalCount = datasetResp.TotalCount
		} else {
			// Query the matching total within specified groups.
			total, err := ots.GetTotalWithLargeOTIDs(ctx, filterCondition, otIDs)
			if err != nil {
				return response, err
			}
			response.TotalCount = total
		}
	}

	// 4. Iterate until enough entries are collected or no more data exists.
	objectTypes := []*interfaces.ObjectType{}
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
			NeedTotal:       false,
			Sort:            sort,
		}
		datasetResp, err := ots.vbs.QueryConceptDatasetData(ctx, params)
		if err != nil {
			logger.Errorf("QueryResourceData error: %s", err.Error())
			span.SetStatus(codes.Error, "业务知识网络对象类检索查询失败")
			return response, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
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
			// Deserialize logic_properties[].parameters from JSON string
			if logicProps, exists := entry["logic_properties"]; exists {
				if logicPropsArr, ok := logicProps.([]any); ok {
					for _, lp := range logicPropsArr {
						if lpMap, ok := lp.(map[string]any); ok {
							if paramsStr, exists := lpMap["parameters"]; exists {
								if paramsStrStr, ok := paramsStr.(string); ok && paramsStrStr != "" {
									var params []interfaces.Parameter
									if err := jsoncodec.Unmarshal([]byte(paramsStrStr), &params); err != nil {
										logger.Errorf("Failed to unmarshal object_type logic_properties parameters: %s", err.Error())
										return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
											berrors.BknBackend_InternalError_UnMarshalDataFailed).
											WithErrorDetails(fmt.Sprintf("failed to Unmarshal logic_properties parameters, %s", err.Error()))
									}
									lpMap["parameters"] = params
								}
							}
						}
					}
				}
			}

			// Convert to an object type struct.
			jsonByte, err := json.Marshal(entry)
			if err != nil {
				return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_InternalError_MarshalDataFailed).
					WithErrorDetails(fmt.Sprintf("failed to Marshal dataset entry, %s", err.Error()))
			}
			var objectType interfaces.ObjectType
			err = json.Unmarshal(jsonByte, &objectType)
			if err != nil {
				return response, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_InternalError_UnMarshalDataFailed).
					WithErrorDetails(fmt.Sprintf("failed to Unmarshal dataset entry to Object Type, %s", err.Error()))
			}

			// Add the object type when no group is specified or it belongs to the group.
			if len(otIDMap) == 0 || otIDMap[objectType.OTID] {
				// Data source and operators are processed once the page loop is done, so that
				// resources are read once per search rather than once per hit.
				// Extract _score when present.
				if scoreVal, ok := entry["_score"]; ok {
					if score, err := common.AnyToFloat64(scoreVal); err == nil {
						objectType.Score = &score
					}
				}
				objectType.Vector = nil

				objectTypes = append(objectTypes, &objectType)
				totalFilteredCount++

				// Stop when enough entries have been collected.
				if len(objectTypes) >= query.Limit && query.Limit > 0 {
					break
				}
			}
		}

		nextCursor = nil
		if datasetResp.Paging != nil {
			nextCursor = datasetResp.Paging.NextCursor
		}

		if query.Limit > 0 && len(objectTypes) >= query.Limit {
			break
		}
		if nextCursor == nil {
			break
		}
		cursor = *nextCursor
	}

	// Process the data source and operators.
	if err := ots.enrichObjectTypes(ctx, objectTypes); err != nil {
		return response, err
	}

	response.Entries = objectTypes
	response.NextCursor = nextCursor
	span.SetStatus(codes.Ok, "")
	return response, nil
}

// vegaResourceBatchSize caps how many resource ids go into one batch read, keeping the request path short.
const vegaResourceBatchSize = 100

// proxyTargetTypeResource is the target type of a resource binding in the proxy projection.
const proxyTargetTypeResource = "resource"

type vegaResourceLookup struct {
	resource *interfaces.VegaResource
	err      error
	// proxyChildren is set when the resource was read as a knowledge network's managed proxy account
	// after Vega refused it to the caller. Only the object types listed here, whose binding BKN
	// resolved against the published model, may use it; any other keeps err.
	proxyChildren map[string]struct{}
}

// resourceFor returns the resource read for the given object type, or why there is none.
func (lookup vegaResourceLookup) resourceFor(objectType *interfaces.ObjectType) (*interfaces.VegaResource, error) {
	if lookup.proxyChildren == nil {
		return lookup.resource, lookup.err
	}
	if _, ok := lookup.proxyChildren[proxyChildKey(objectType.KNID, objectType.Branch, objectType.OTID)]; ok {
		return lookup.resource, nil
	}
	return nil, lookup.err
}

func proxyChildKey(knID, branch, objectTypeID string) string {
	return strings.Join([]string{knID, branch, objectTypeID}, "\x00")
}

// fetchObjectTypeResources reads the Vega resource behind each resource-bound object type, once per
// resource and in batches.
//
// Reading them one object type at a time was most of the latency of object type search and batch
// detail. Each read costs Vega an authorization decision, and bkn-safe answers those one at a time
// (~90ms each on a real deployment, no faster when issued concurrently), while a batch read is
// authorized in a single decision: 14 resources took 1.3s one by one and 0.1s as one batch.
//
// Vega refuses a whole batch when the caller may not view any one resource in it. The batch then
// falls back to reading its resources one by one, which is exactly the previous behaviour: the
// forbidden resource fails alone and the rest still enrich. A resource the batch leaves out does not
// exist, the same answer a single read gives. A failed read is recorded, not returned: enrichment has
// always been best effort per object type.
//
// A resource Vega refuses to the caller (403) is then read as the knowledge network's managed proxy
// account, see readRefusedResourcesByProxy.
func (ots *objectTypeService) fetchObjectTypeResources(ctx context.Context,
	objectTypes []*interfaces.ObjectType) map[string]vegaResourceLookup {

	var ids []string
	seen := map[string]struct{}{}
	for _, objectType := range objectTypes {
		if objectType == nil || objectType.DataSource == nil || objectType.DataSource.ID == "" ||
			objectType.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
			continue
		}
		if _, ok := seen[objectType.DataSource.ID]; ok {
			continue
		}
		seen[objectType.DataSource.ID] = struct{}{}
		ids = append(ids, objectType.DataSource.ID)
	}

	resources := make(map[string]vegaResourceLookup, len(ids))
	refused := map[string]struct{}{}
	for start := 0; start < len(ids); start += vegaResourceBatchSize {
		batch := ids[start:min(start+vegaResourceBatchSize, len(ids))]
		found, err := ots.vbs.GetResourcesByIDs(ctx, batch, false)
		if err != nil {
			otellog.LogWarn(ctx, fmt.Sprintf("Batch read of %d vega resources failed, reading them one by one, error: %v",
				len(batch), err))
			for _, id := range batch {
				res, err := ots.vbs.GetResourceByID(ctx, id)
				resources[id] = vegaResourceLookup{resource: res, err: err}
				if interfaces.IsVegaForbidden(err) {
					refused[id] = struct{}{}
				}
			}
			continue
		}
		for _, res := range found {
			if res != nil {
				resources[res.ID] = vegaResourceLookup{resource: res}
			}
		}
	}
	if len(refused) > 0 {
		ots.readRefusedResourcesByProxy(ctx, objectTypes, refused, resources)
	}
	return resources
}

// readRefusedResourcesByProxy reads, as the knowledge network's managed proxy account, the resources
// Vega refused to the caller, and records them for the object types allowed to use them.
//
// Knowledge-network authorization decides what a caller may see of a model: a caller who may view
// an object type must not also need a grant on the resource bound to it. Every object type reaching
// enrichment has passed the caller's view_detail check on the object type, so its bound resource
// is read with the knowledge network's proxy account instead of the caller's, through the same
// resource read, and Vega authorizes it against that account. Only bindings of the current
// published main model qualify, since those are the only grants the proxy holds. Whatever cannot be
// read this way (an editing branch, a proxy that is not synchronized, disabled or missing, a refused
// or failed read) keeps the caller's refusal, so the object type is returned without
// resource-derived details as before; the request itself never fails because of it.
func (ots *objectTypeService) readRefusedResourcesByProxy(ctx context.Context, objectTypes []*interfaces.ObjectType,
	refused map[string]struct{}, resources map[string]vegaResourceLookup) {
	resolver := ots.knProxyResolver()
	caller, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	if resolver == nil || caller.ID == "" || caller.Type == "" {
		return
	}

	covered := map[[2]string]bool{}
	covers := func(knID, branch string) bool {
		key := [2]string{knID, branch}
		if ok, known := covered[key]; known {
			return ok
		}
		covered[key] = logics.ProxyCoversBranch(ctx, knID, branch)
		return covered[key]
	}
	var knIDs []string
	bindingsByKN := map[string][]interfaces.KNProxyBinding{}
	seen := map[string]struct{}{}
	for _, objectType := range objectTypes {
		if objectType == nil || objectType.DataSource == nil ||
			objectType.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
			continue
		}
		resourceID := objectType.DataSource.ID
		if _, ok := refused[resourceID]; !ok {
			continue
		}
		// The proxy holds grants only for the published main model, which the running version
		// mirrors; an editing branch or a history version keeps the refusal.
		if objectType.KNID == "" || objectType.OTID == "" || !covers(objectType.KNID, objectType.Branch) {
			continue
		}
		binding := interfaces.KNProxyBinding{
			ChildType:  interfaces.MODULE_TYPE_OBJECT_TYPE,
			ChildID:    objectType.OTID,
			TargetType: proxyTargetTypeResource,
			TargetID:   resourceID,
			Operation:  interfaces.OPERATION_TYPE_VIEW_DETAIL,
		}
		key := objectType.KNID + "\x00" + proxyBindingKey(binding)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if _, ok := bindingsByKN[objectType.KNID]; !ok {
			knIDs = append(knIDs, objectType.KNID)
		}
		bindingsByKN[objectType.KNID] = append(bindingsByKN[objectType.KNID], binding)
	}

	for _, knID := range knIDs {
		requested := bindingsByKN[knID]
		mapping, answered, err := resolver.ResolveKNProxyBindings(ctx, knID, requested)
		if err != nil {
			otellog.LogWarn(ctx, fmt.Sprintf("Knowledge network [%s] proxy cannot read %d vega resources refused to the caller, error: %v",
				knID, len(requested), err))
			continue
		}
		if mapping == nil || mapping.KNID != knID || strings.TrimSpace(mapping.ProxyAccountID) == "" ||
			mapping.ProxyAccountType != interfaces.KNProxyAccountTypeApp {
			otellog.LogWarn(ctx, fmt.Sprintf("Knowledge network [%s] proxy resolution returned no usable proxy account", knID))
			continue
		}
		proxy := interfaces.AccountInfo{ID: mapping.ProxyAccountID, Type: mapping.ProxyAccountType}
		proxyCtx := interfaces.WithProxyAccount(ctx, proxy)

		// Only a binding this request asked about may be read, whatever the resolver answered.
		var resourceIDs []string
		childrenByResource := map[string][]string{}
		resolved := 0
		for _, binding := range answered {
			if _, ok := seen[knID+"\x00"+proxyBindingKey(binding)]; !ok {
				continue
			}
			resolved++
			if _, ok := childrenByResource[binding.TargetID]; !ok {
				resourceIDs = append(resourceIDs, binding.TargetID)
			}
			childrenByResource[binding.TargetID] = append(childrenByResource[binding.TargetID], binding.ChildID)
		}
		if resolved < len(requested) {
			otellog.LogWarn(ctx, fmt.Sprintf("Knowledge network [%s]: %d of %d refused object type bindings are not current published bindings",
				knID, len(requested)-resolved, len(requested)))
		}

		for start := 0; start < len(resourceIDs); start += vegaResourceBatchSize {
			batch := resourceIDs[start:min(start+vegaResourceBatchSize, len(resourceIDs))]
			found, err := ots.vbs.GetResourcesByIDs(proxyCtx, batch, true)
			if err != nil {
				logger.Infof("KN proxy resource read: caller_id=%s kn_id=%s proxy_account_id=%s resource_ids=%v result=failed error=%s",
					caller.ID, knID, proxy.ID, batch, common.SafeErrorSummary(err))
				continue
			}
			logger.Infof("KN proxy resource read: caller_id=%s kn_id=%s proxy_account_id=%s resource_ids=%v result=ok returned=%d",
				caller.ID, knID, proxy.ID, batch, len(found))

			byID := make(map[string]*interfaces.VegaResource, len(found))
			for _, res := range found {
				if res != nil {
					byID[res.ID] = res
				}
			}
			for _, resourceID := range batch {
				res, ok := byID[resourceID]
				if !ok {
					// Gone since the caller's read: the caller's refusal stands.
					continue
				}
				lookup := resources[resourceID]
				if lookup.proxyChildren == nil {
					lookup = vegaResourceLookup{resource: res, err: lookup.err, proxyChildren: map[string]struct{}{}}
				}
				for _, childID := range childrenByResource[resourceID] {
					// Proxy bindings are main-branch bindings by construction.
					lookup.proxyChildren[proxyChildKey(knID, interfaces.MAIN_BRANCH, childID)] = struct{}{}
				}
				resources[resourceID] = lookup
			}
		}
	}
}

func proxyBindingKey(binding interfaces.KNProxyBinding) string {
	return strings.Join([]string{binding.ChildType, binding.ChildID, binding.TargetType, binding.TargetID, binding.Operation}, "\x00")
}

// enrichObjectTypes fills in the resource-derived details of every object type, reading each bound
// resource once.
//
// Callers must pass only object types on which the caller holds view_detail: a resource the caller
// may not read directly is read as the knowledge network's proxy account on that basis.
func (ots *objectTypeService) enrichObjectTypes(ctx context.Context, objectTypes []*interfaces.ObjectType) error {
	resources := ots.fetchObjectTypeResources(ctx, objectTypes)
	for _, objectType := range objectTypes {
		if err := ots.processObjectTypeDetails(ctx, objectType, resources); err != nil {
			return err
		}
	}
	ots.enrichObjectTypeRowCounts(ctx, objectTypes, resources)
	return nil
}

// enrichObjectTypeRowCounts reuses the resource batch already read for the response.
// Missing measurements or policy decisions never trigger a count query or fail the model read.
func (ots *objectTypeService) enrichObjectTypeRowCounts(ctx context.Context,
	objectTypes []*interfaces.ObjectType, resources map[string]vegaResourceLookup) {
	candidates := make(map[string]*interfaces.ObjectType)
	var refs []string
	for _, ot := range objectTypes {
		if ot == nil {
			continue
		}
		ot.RowCount, ot.RowCountTime = nil, nil
		if ot.DataSource == nil || ot.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
			continue
		}
		resource, err := resources[ot.DataSource.ID].resourceFor(ot)
		if err != nil || resource == nil || resource.RowCount == nil || *resource.RowCount < 0 ||
			resource.RowCountTime == nil || *resource.RowCountTime <= 0 {
			continue
		}
		ref := interfaces.KNChildResourceID(ot.KNID, ot.OTID)
		candidates[ref] = ot
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return
	}
	operations, err := permission.FilterKNChildResourceIDsWithAnyOperation(ctx, ots.ps,
		interfaces.RESOURCE_TYPE_OBJECT_TYPE, refs)
	if err != nil {
		return
	}
	var decisions []interfaces.RowFilterDecisionEntry
	// The row-filter API accepts at most 100 object types per call.
	for batch := range slices.Chunk(refs, 100) {
		entries, err := ots.ps.ResolveRowFilters(ctx, batch)
		if err == nil {
			decisions = append(decisions, entries...)
		}
	}
	for _, decision := range decisions {
		ot := candidates[decision.ObjectTypeRef]
		if ot == nil || decision.Predicate.Kind != "true" ||
			!slices.Contains(operations[decision.ObjectTypeRef].Operations, interfaces.OPERATION_TYPE_QUERY_DATA) {
			continue
		}
		resource, _ := resources[ot.DataSource.ID].resourceFor(ot)
		ot.RowCount, ot.RowCountTime = resource.RowCount, resource.RowCountTime
	}
}

// enrichObjectTypeIndexStatuses projects only the response-time index state required by summary
// surfaces. It deliberately avoids the schema, property capability, and logical-property work done
// by enrichObjectTypes while retaining the same batched Vega read and managed-proxy authorization.
func (ots *objectTypeService) enrichObjectTypeIndexStatuses(ctx context.Context,
	objectTypes []*interfaces.ObjectType) {
	resources := ots.fetchObjectTypeResources(ctx, objectTypes)
	for _, objectType := range objectTypes {
		if objectType != nil {
			ots.projectObjectTypeIndexStatus(ctx, objectType, resources)
			// Read only to tell whether the object type is writable. Summaries do not carry the
			// primary keys, and they are not checked here against what properties the caller may see.
			objectType.PrimaryKeys = nil
		}
	}
	ots.enrichObjectTypeRowCounts(ctx, objectTypes, resources)
}

// projectObjectTypeIndexStatus applies the shared index-state and writability semantics and returns the readable
// resource for callers which also need detail enrichment. metadataUnavailable distinguishes a
// failed resource read from a resource which is known not to exist.
func (ots *objectTypeService) projectObjectTypeIndexStatus(ctx context.Context,
	objectType *interfaces.ObjectType, resources map[string]vegaResourceLookup) (
	resource *interfaces.VegaResource, metadataUnavailable bool) {
	defer func() { setObjectTypeWritable(objectType, resource, metadataUnavailable) }()
	objectType.IndexStatus = &interfaces.ObjectTypeIndexStatus{State: interfaces.ObjectTypeIndexStateNotApplicable}
	if objectType.DataSource == nil || objectType.DataSource.ID == "" ||
		objectType.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
		return nil, false
	}

	lookup, lookedUp := resources[objectType.DataSource.ID]
	resource, err := lookup.resourceFor(objectType)
	if err != nil {
		otellog.LogWarn(ctx, fmt.Sprintf("Object type [%s]'s vega Resource %s not found, error: %v",
			objectType.OTID, objectType.DataSource.ID, err))
		setObjectTypeIndexStatus(objectType, interfaces.ObjectTypeIndexStateUnknown, "")
		return nil, true
	}
	if !lookedUp || resource == nil {
		// A successful Vega batch response which omits the id means the resource was deleted.
		setObjectTypeIndexStatus(objectType, interfaces.ObjectTypeIndexStateResourceMissing, "")
		return nil, false
	}

	setObjectTypeIndexStatus(objectType, indexStateForVegaResource(resource), resource.LocalIndexStatus)
	return resource, false
}

// Extracted helper for processing object type details. resources holds the Vega resources read by
// fetchObjectTypeResources for this batch of object types.
func (ots *objectTypeService) processObjectTypeDetails(ctx context.Context, objectType *interfaces.ObjectType,
	resources map[string]vegaResourceLookup) error {

	// The marker describes this response only; a value decoded from a stored document means nothing.
	objectType.DataSourceMetadataUnavailable = false
	for _, prop := range objectType.DataProperties {
		if prop != nil {
			// The persisted definition has no response-time index feature projection.
			prop.IndexFeatures = nil
			prop.Filterable = nil
			prop.MappedFieldMissing = false
		}
	}
	resource, metadataUnavailable := ots.projectObjectTypeIndexStatus(ctx, objectType, resources)
	objectType.DataSourceMetadataUnavailable = metadataUnavailable

	// Retrieve views or Vega resources to assemble operations. Assembly is unnecessary because they are persisted on save.
	if objectType.DataSource != nil && objectType.DataSource.ID != "" {
		if resource != nil {
			objectType.DataSource.Name = resource.Name
			// A mapping saved before it was checked, or one the resource's fields changed
			// under since, is marked so the editor and agents can say to map it again.
			for _, prop := range logics.MissingMappedFields(objectType.DataProperties, logics.MappingFields(resource)) {
				prop.MappedFieldMissing = true
			}
			propertiesMap := logics.VegaResourceSchemaToPropertiesMap(resource)
			indexCaps := logics.VegaResourceIndexCaps(resource)
			featuresByField := configuredIndexFeatures(resource, objectType.IndexStatus.State)
			dslView := &interfaces.DataView{QueryType: interfaces.VIEW_QueryType_DSL}
			for j, prop := range objectType.DataProperties {
				if prop == nil {
					continue
				}
				fieldRefused := false
				if prop.MappedField != nil {
					if property, exists := propertiesMap[prop.MappedField.Name]; exists {
						objectType.DataProperties[j].MappedField.DisplayName = property.DisplayName
						objectType.DataProperties[j].MappedField.Type = property.Type
						if property.Filterable != nil {
							// The same judgement Cypher refuses a condition by, so the two agree.
							filterable := !logics.VegaPropertyRefusesConditions(resource, property)
							objectType.DataProperties[j].Filterable = &filterable
							fieldRefused = !*property.Filterable
						}
					}
					objectType.DataProperties[j].IndexFeatures = featuresByField[prop.MappedField.Name]
				}
				ops := ots.processConditionOperations(objectType, prop, dslView)
				if fieldRefused {
					// The type baseline is what the field itself is compared by, which the resource
					// refuses. Index operators read the index's own fields and stay, a text field's
					// keyword comparisons among them.
					ops = nil
				}
				if prop.MappedField != nil {
					ops = applyIndexCapOps(ops, indexCaps[prop.MappedField.Name])
				}
				objectType.DataProperties[j].ConditionOperations = ops
			}
		}

	}

	return nil
}

func setObjectTypeIndexStatus(objectType *interfaces.ObjectType, state, sourceStatus string) {
	objectType.IndexStatus = &interfaces.ObjectTypeIndexStatus{State: state, SourceStatus: sourceStatus}
}

// setObjectTypeWritable records whether the instances of the object type can be written, and why not.
// resource is the bound resource, nil when there is none; unreadable means there is one but it could
// not be read, which leaves the answer open unless the object type alone settles it.
func setObjectTypeWritable(objectType *interfaces.ObjectType, resource *interfaces.VegaResource, unreadable bool) {
	reason := ""
	switch source := objectType.DataSource; {
	case slices.Contains(objectType.Kinds, interfaces.ObjectTypeKindEvent):
		reason = interfaces.ObjectTypeReadOnlyPlatformData
	case source == nil || source.ID == "":
		reason = interfaces.ObjectTypeReadOnlyNoData
	case source.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE:
		reason = interfaces.ObjectTypeReadOnlySourceData
	case unreadable:
		objectType.Writable, objectType.ReadOnlyReason = nil, ""
		return
	case resource == nil:
		reason = interfaces.ObjectTypeReadOnlyResourceMissing
	case resource.Builtin:
		reason = interfaces.ObjectTypeReadOnlyPlatformData
	case resource.Category != interfaces.ResourceCategoryDataset:
		reason = interfaces.ObjectTypeReadOnlySourceData
	case len(objectType.PrimaryKeys) == 0:
		reason = interfaces.ObjectTypeReadOnlyNoPrimaryKey
	}
	writable := reason == ""
	objectType.Writable, objectType.ReadOnlyReason = &writable, reason
}

func indexStateForVegaResource(resource *interfaces.VegaResource) string {
	switch resource.LocalIndexStatus {
	case interfaces.ResourceLocalIndexStatusAvailable, interfaces.ResourceLocalIndexStatusReadOnly:
		return interfaces.ObjectTypeIndexStateAvailable
	case interfaces.ResourceLocalIndexStatusUnavailable, interfaces.ResourceLocalIndexStatusStale:
		return interfaces.ObjectTypeIndexStateUnavailable
	default:
		return interfaces.ObjectTypeIndexStateUnknown
	}
}

// configuredIndexFeatures also displays configured features while the local index is unavailable.
func configuredIndexFeatures(resource *interfaces.VegaResource, indexState string) map[string][]interfaces.ObjectTypeIndexFeature {
	featuresByField := make(map[string][]interfaces.ObjectTypeIndexFeature)
	if resource == nil {
		return featuresByField
	}

	var available *bool
	switch indexState {
	case interfaces.ObjectTypeIndexStateAvailable:
		value := true
		available = &value
	case interfaces.ObjectTypeIndexStateUnavailable:
		value := false
		available = &value
	}

	seen := make(map[string]map[string]struct{})
	for _, property := range resource.SchemaDefinition {
		if property == nil {
			continue
		}
		for _, feature := range property.Features {
			switch feature.FeatureType {
			case interfaces.FieldFeatureType_Keyword, interfaces.FieldFeatureType_Fulltext, interfaces.FieldFeatureType_Vector:
			default:
				continue
			}
			field := property.Name
			if feature.RefProperty != "" {
				field = feature.RefProperty
			}
			if field == "" {
				continue
			}
			if seen[field] == nil {
				seen[field] = map[string]struct{}{}
			}
			if _, duplicate := seen[field][feature.FeatureType]; duplicate {
				continue
			}
			seen[field][feature.FeatureType] = struct{}{}
			featuresByField[field] = append(featuresByField[field], interfaces.ObjectTypeIndexFeature{
				Type: feature.FeatureType, Configured: true, Available: available,
			})
		}
	}
	return featuresByField
}

func (ots *objectTypeService) GetTotal(ctx context.Context, filterCondition map[string]any) (*int64, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "logic layer: search object type total ")
	defer span.End()

	params := &interfaces.ResourceDataQueryParams{
		FilterCondition: filterCondition,
		Paging: interfaces.ResourceDataPagingRequest{
			Mode:  "single",
			Limit: 1, // Query one entry to obtain the total count.
		},
		NeedTotal: true,
	}
	datasetResp, err := ots.vbs.QueryConceptDatasetData(ctx, params)
	if err != nil {
		span.SetStatus(codes.Error, "Search total documents count failed")
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_ObjectType_InternalError).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	if datasetResp == nil {
		return nil, nil
	}
	return datasetResp.TotalCount, nil
}

// Internal call without permission checks.
func (ots *objectTypeService) GetObjectTypeIDsByKnID(ctx context.Context,
	knID string, branch string) ([]string, error) {
	// Get object types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("按kn_id[%s]获取对象类IDs", knID))
	defer span.End()

	// Get basic object type information.
	otIDs, err := ots.ota.GetObjectTypeIDsByKnID(ctx, knID, branch)
	if err != nil {
		logger.Errorf("GetObjectTypeIDsByKnID error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get object type ids by kn_id[%s] error: %v", knID, err))

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return otIDs, nil
}

func (ots *objectTypeService) GetAllObjectTypesByKnID(ctx context.Context,
	knID string, branch string) (map[string]*interfaces.ObjectType, error) {
	// Get object types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("按kn_id[%s]获取对象类基本信息", knID))
	defer span.End()

	// Get basic object type information.
	objectTypes, err := ots.ota.GetAllObjectTypesByKnID(ctx, knID, branch)
	if err != nil {
		logger.Errorf("GetAllObjectTypesByKnID error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get all object type by kn_id[%s] error: %v", knID, err))

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return objectTypes, nil
}

// Internal API without permission checks.
func (ots *objectTypeService) GetObjectTypeByID(ctx context.Context, tx *sql.Tx,
	knID string, branch string, otID string) (*interfaces.ObjectType, error) {
	// Get object types.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询对象类[%s]信息", otID))
	defer span.End()

	var err error
	// 0. Begin the transaction.
	if tx == nil {
		tx, err = ots.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return &interfaces.ObjectType{}, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		// 0.1 On failure.
		defer func() {
			switch err {
			case nil:
				// Commit the transaction.
				err = tx.Commit()
				if err != nil {
					otellog.LogError(ctx, "GetObjectTypeByID Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, "GetObjectTypeByID Transaction Commit Success")
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "GetObjectTypeByID Transaction Rollback Error", err)
				}
			}
		}()
	}

	// Get basic object type information.
	objectType, err := ots.ota.GetObjectTypeByID(ctx, tx, knID, branch, otID)
	if err != nil {
		span.SetStatus(codes.Error, fmt.Sprintf("Get object type by id[%s] error: %v", otID, err))
		// The access layer reports a missing row as a structured 404; keep it
		// instead of reclassifying a caller mistake as an internal failure.
		var httpErr *httperrors.HTTPError
		if errors.As(err, &httpErr) && httpErr.HTTPCode == http.StatusNotFound {
			return nil, httpErr
		}
		logger.Errorf("GetObjectTypeByID error: %s", err.Error())

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypeByIDFailed).WithErrorDetails(err.Error())
	}
	if objectType == nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.ObjectTypeNotFound", map[string]any{"objectTypeID": otID})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_ObjectType_ObjectTypeNotFound).
			WithErrorDetails(localizedText)
	}

	span.SetStatus(codes.Ok, "")
	return objectType, nil
}

// applyIndexCapOps adds search capabilities already present in resource-local indexes to property operators.
//
// Capabilities are added rather than replaced: property-type operators are the baseline even when an
// object type has no index. Resource indexes add available operators. Full-text indexes already support
// match and multi_match through BKN rewriting and Vega full-text field routing; this records that capability.
//
// Mapping vector capability to KNN requires index_config.vector_config with the physical vector field
// and resolved model ID. Table resources originate as strings and vectors are generated by build tasks.
// Callers reset Vector to false when model resolution fails, so this function only records available capability.
func applyIndexCapOps(ops []string, propCaps logics.PropertyIndexCaps) []string {
	if !propCaps.Keyword && !propCaps.Fulltext && !propCaps.Vector {
		return ops
	}

	merged := make([]string, len(ops), len(ops)+len(interfaces.DSL_KEYWORD_OPS)+len(interfaces.DSL_TEXT_OPS)+len(interfaces.DSL_VECTOR_OPS))
	copy(merged, ops)
	seen := make(map[string]struct{}, cap(merged))
	for _, op := range merged {
		seen[op] = struct{}{}
	}
	appendOps := func(candidates []string) {
		for _, op := range candidates {
			if _, exists := seen[op]; exists {
				continue
			}
			seen[op] = struct{}{}
			merged = append(merged, op)
		}
	}

	if propCaps.Keyword {
		appendOps(interfaces.DSL_KEYWORD_OPS)
	}
	if propCaps.Fulltext {
		appendOps(interfaces.DSL_TEXT_OPS)
	}
	if propCaps.Vector {
		appendOps(interfaces.DSL_VECTOR_OPS)
	}
	return merged
}

// processConditionOperations derives only the type baseline. Resource-local index
// capabilities are added by applyIndexCapOps after the Vega Resource is loaded.
func (ots *objectTypeService) processConditionOperations(_ *interfaces.ObjectType, prop *interfaces.DataProperty,
	dataView *interfaces.DataView) []string {
	var ops []string
	switch prop.Type {
	case "integer", "unsigned integer", "float", "decimal":
		// A numeric Dataset column executes comparisons such as >= even without a
		// keyword or vector index; leaving the baseline empty hid that capability
		// from BKN's object detail and blocked numeric Eval filters (#3286).
		ops = interfaces.NUMERIC_COMPARE_OPS
	case "keyword":
		ops = interfaces.DSL_KEYWORD_OPS
	case "varchar", "string":
		if dataView.QueryType == interfaces.VIEW_QueryType_DSL {
			ops = interfaces.DSL_KEYWORD_OPS
		} else {
			ops = interfaces.SQL_STRING_OPS
		}
	case "text":
		if dataView.QueryType == interfaces.VIEW_QueryType_DSL {
			ops = append(ops, interfaces.DSL_TEXT_OPS...)
			ops = append(ops, interfaces.DSL_KEYWORD_OPS...)
		} else {
			ops = interfaces.SQL_STRING_OPS
		}
	case "vector":
		if ots.appSetting.ServerSetting.DefaultSmallModelEnabled {
			ops = append(ops, cond.OperationKNN)
		}
	}
	return append([]string(nil), ops...)
}

// Process and persist object type-to-group relationships.
func (ots *objectTypeService) handleGroupRelations(ctx context.Context, tx *sql.Tx,
	objectType *interfaces.ObjectType, currentTime int64, strictMode bool) error {

	var err error
	cgIDs := []string{}
	for _, cg := range objectType.ConceptGroups {
		cgIDs = append(cgIDs, cg.CGID)
	}
	// De-duplicate IDs before querying.
	cgIDs = common.DuplicateSlice(cgIDs)

	// When strictMode is true, validate all concept groups exist
	if strictMode {
		conceptGroups, err := ots.cga.GetConceptGroupsByIDs(ctx, tx, objectType.KNID, objectType.Branch, cgIDs)
		if err != nil {
			errStr := fmt.Sprintf("GetConceptGroupsByIDs failed, the kn_id: [%s], branch: [%s], cg_ids: [%v], error: %s",
				objectType.KNID, objectType.Branch, cgIDs, err.Error())
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(errStr)
		}
		if len(conceptGroups) != len(cgIDs) {
			errStr := fmt.Sprintf("Exists any concept group not found, expect concept group nums is [%d], actual concept group num is [%d]",
				len(cgIDs), len(conceptGroups))
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(errStr)
		}
	}

	// Create.
	for _, cg := range objectType.ConceptGroups {
		cgRelationID := uuid.NewV7().String()
		err = ots.cga.CreateConceptGroupRelation(ctx, tx, &interfaces.ConceptGroupRelation{
			ID:          cgRelationID,
			KNID:        objectType.KNID,
			Branch:      objectType.Branch,
			CGID:        cg.CGID,
			ConceptType: interfaces.MODULE_TYPE_OBJECT_TYPE,
			ConceptID:   objectType.OTID,
			CreateTime:  currentTime,
		})
		if err != nil {
			errStr := fmt.Sprintf("CreateConceptGroupRelation failed, the concept group is [%s], knowledge network is [%s], branch is [%s], object type is [%s]",
				cg.CGID, objectType.KNID, objectType.Branch, objectType.OTID)
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_CreateConceptGroupRelationFailed).
				WithErrorDetails(err.Error())
		}
	}
	return nil
}

// syncObjectGroups synchronizes group relationships by full replacement during updates.
func (ots *objectTypeService) syncObjectGroups(ctx context.Context, tx *sql.Tx,
	objectType interfaces.ObjectType, currentTime int64, strictMode bool) error {

	cgIDs := []string{}
	for _, cg := range objectType.ConceptGroups {
		cgIDs = append(cgIDs, cg.CGID)
	}
	// De-duplicate IDs before querying.
	cgIDs = common.DuplicateSlice(cgIDs)

	// When strictMode is true and cgIDs not empty, validate all concept groups exist
	if strictMode && len(cgIDs) > 0 {
		conceptGroups, err := ots.cga.GetConceptGroupsByIDs(ctx, tx, objectType.KNID, objectType.Branch, cgIDs)
		if err != nil {
			errStr := fmt.Sprintf("GetConceptGroupsByIDs failed, the kn_id: [%s], branch: [%s], cg_ids: [%v], error: %s",
				objectType.KNID, objectType.Branch, cgIDs, err.Error())
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(errStr)
		}
		if len(conceptGroups) != len(cgIDs) {
			errStr := fmt.Sprintf("Exists any concept group not found, expect concept group nums is [%d], actual concept group num is [%d]",
				len(cgIDs), len(conceptGroups))
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(errStr)
		}
	}

	// 1. Get existing object type group relationships.
	existingRelation, err := ots.cga.GetConceptGroupsByOTIDs(ctx, tx, interfaces.ConceptGroupRelationsQueryParams{
		KNID:   objectType.KNID,
		Branch: objectType.Branch,
		OTIDs:  []string{objectType.OTID},
	})
	if err != nil {
		logger.Errorf(err.Error())
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
	}

	// 2. Compute groups to add and delete.
	existingGroupIDs := make(map[string]bool)
	if len(existingRelation) == 1 {
		// Existing object type relationships.
		for _, rel := range existingRelation[objectType.OTID] {
			existingGroupIDs[rel.CGID] = true
		}
	}

	newGroupIDs := make(map[string]bool)
	for _, ref := range objectType.ConceptGroups {
		newGroupIDs[ref.CGID] = true
	}

	// Compute differences.
	groupsToAdd := make([]string, 0)
	groupsToRemove := make([]string, 0)

	for groupID := range newGroupIDs {
		if !existingGroupIDs[groupID] {
			groupsToAdd = append(groupsToAdd, groupID)
		}
	}

	for groupID := range existingGroupIDs {
		if !newGroupIDs[groupID] {
			groupsToRemove = append(groupsToRemove, groupID)
		}
	}

	// 3. Add relationships.
	if len(groupsToAdd) > 0 {
		// Build records for new relationships.
		for _, cgID := range groupsToAdd {
			cgRelationID := uuid.NewV7().String()
			err = ots.cga.CreateConceptGroupRelation(ctx, tx, &interfaces.ConceptGroupRelation{
				ID:          cgRelationID,
				KNID:        objectType.KNID,
				Branch:      objectType.Branch,
				CGID:        cgID,
				ConceptType: interfaces.MODULE_TYPE_OBJECT_TYPE,
				ConceptID:   objectType.OTID,
				CreateTime:  currentTime,
			})
			if err != nil {
				errStr := fmt.Sprintf("CreateConceptGroupRelation failed, the concept group is [%s], knowledge network is [%s], branch is [%s], object type is [%s], error is [%s]",
					cgID, objectType.KNID, objectType.Branch, objectType.OTID, err.Error())
				logger.Errorf(errStr)

				return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
					berrors.BknBackend_ObjectType_InternalError_CreateConceptGroupRelationFailed).
					WithErrorDetails(errStr)
			}
		}
	}

	// 4. Delete relationships.
	if len(groupsToRemove) > 0 {
		// Delete object type-to-group bindings.
		rowsAffect, err := ots.cga.DeleteObjectTypesFromGroup(ctx, tx, interfaces.ConceptGroupRelationsQueryParams{
			KNID:        objectType.KNID,
			Branch:      objectType.Branch,
			CGIDs:       groupsToRemove,
			ConceptType: interfaces.MODULE_TYPE_OBJECT_TYPE,
			OTIDs:       []string{objectType.OTID},
		})
		if err != nil {
			errStr := fmt.Sprintf("DeleteObjectTypesFromGroup failed, the concept group is [%v], kn_id is [%s], branch is [%s], object type is [%s], error is [%s]",
				groupsToRemove, objectType.KNID, objectType.Branch, objectType.OTID, err.Error())
			logger.Errorf(errStr)

			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError).
				WithErrorDetails(errStr)
		}
		// Record the deleted count in an info log.
		logger.Infof("DeleteObjectTypesFromGroup success, the concept group is [%v], kn_id is [%s], branch is [%s], object type is [%s], rowsAffect is [%d]",
			groupsToRemove, objectType.KNID, objectType.Branch, objectType.OTID, rowsAffect)
	}

	return nil
}

// Query in batches.
func (ots *objectTypeService) GetTotalWithLargeOTIDs(ctx context.Context,
	filterCondition map[string]any,
	otIDs []string) (*int64, error) {

	total := int64(0)
	for i := 0; i < len(otIDs); i += interfaces.GET_TOTAL_CONCEPTID_BATCH_SIZE {
		end := i + interfaces.GET_TOTAL_CONCEPTID_BATCH_SIZE
		if end > len(otIDs) {
			end = len(otIDs)
		}

		batchIDs := otIDs[i:end]
		batchTotal, err := ots.GetTotalWithOTIDs(ctx, filterCondition, batchIDs)
		if err != nil || batchTotal == nil {
			return nil, err
		}

		total += *batchTotal
	}

	return &total, nil
}

// Query the total count for specified object type IDs.
func (ots *objectTypeService) GetTotalWithOTIDs(ctx context.Context,
	filterCondition map[string]any,
	otIDs []string) (*int64, error) {

	// Build a filter condition containing the object type ID filter.
	otIDCondition := map[string]any{
		"field":      "id",
		"operation":  "in",
		"value":      otIDs,
		"value_from": "const",
	}

	var combinedCondition map[string]any
	if filterCondition == nil {
		combinedCondition = otIDCondition
	} else {
		combinedCondition = map[string]any{
			"operation": "and",
			"sub_conditions": []map[string]any{
				filterCondition,
				otIDCondition,
			},
		}
	}

	return ots.GetTotal(ctx, combinedCondition)
}

// objectTypeUpdateError maps a failed object type UPDATE to its HTTP error: a row missing
// from the branch is not found, anything else is internal.
func objectTypeUpdateError(ctx context.Context, err error) error {
	if errors.Is(err, common.ErrRowNotFound) {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound,
			berrors.BknBackend_ObjectType_ObjectTypeNotFound).WithErrorDetails(err.Error())
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
		berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
}

// conceptIndexDeleteError normalizes a concept index delete failure to an HTTPError. Vega returns
// ordinary errors, and a handler's type assertion would otherwise panic before headers are written,
// which the gateway reports as 502.
func conceptIndexDeleteError(ctx context.Context, err error) error {
	var httpErr *httperrors.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
		berrors.BknBackend_ObjectType_InternalError).WithErrorDetails(err.Error())
}
