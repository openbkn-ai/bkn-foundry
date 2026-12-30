// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knowledge_network

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	attr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/batchindex"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/concept_group"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/model_factory"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/relation_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/risk_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/user_mgmt"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/value_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

var (
	knServiceOnce sync.Once
	knService     interfaces.KNServiceWithProxyMutation
)

const exportLoaderConcurrency = 3

type exportLoader func(context.Context) error

type knowledgeNetworkService struct {
	appSetting *common.AppSetting
	db         *sql.DB
	ata        interfaces.ActionTypeAccess
	aoa        interfaces.AgentOperatorAccess
	cba        interfaces.CapabilityBindingAccess
	cbs        interfaces.CapabilityBindingService
	ats        interfaces.ActionTypeService
	cga        interfaces.ConceptGroupAccess
	cgs        interfaces.ConceptGroupService
	kna        interfaces.KNAccess
	nr         *logics.NetworkRelations
	kpa        interfaces.KNProxyAccess
	kpoa       interfaces.KNProxyOutboxAccess
	mpa        interfaces.ManagedProxyAccess
	mfs        interfaces.ModelFactoryService
	ota        interfaces.ObjectTypeAccess
	ots        interfaces.ObjectTypeService
	rta        interfaces.RelationTypeAccess
	riskTypeA  interfaces.RiskTypeAccess
	riskTypeS  interfaces.RiskTypeService
	ps         interfaces.PermissionService
	rts        interfaces.RelationTypeService
	ums        interfaces.UserMgmtService
	vbs        interfaces.VegaBackendService
	vts        interfaces.ValueTypeService
}

func NewKNService(appSetting *common.AppSetting) interfaces.KNServiceWithProxyMutation {
	knServiceOnce.Do(func() {
		knService = &knowledgeNetworkService{
			appSetting: appSetting,
			ata:        logics.ATA,
			aoa:        logics.AOA,
			cba:        logics.CBA,
			cbs:        logics.CBS,
			ats:        logics.ATS,
			cga:        logics.CGA,
			cgs:        concept_group.NewConceptGroupService(appSetting),
			db:         logics.DB,
			kna:        logics.KNA,
			nr:         logics.NewNetworkRelations(),
			kpa:        logics.KPA,
			kpoa:       logics.KPOA,
			mpa:        logics.MPA,
			mfs:        model_factory.NewModelFactoryService(appSetting, logics.MFA),
			ota:        logics.OTA,
			ots:        object_type.NewObjectTypeService(appSetting),
			ps:         permission.NewPermissionService(appSetting),
			rta:        logics.RTA,
			riskTypeA:  logics.RiskTypeAccess,
			riskTypeS:  risk_type.NewRiskTypeService(appSetting),
			rts:        relation_type.NewRelationTypeService(appSetting),
			ums:        user_mgmt.NewUserMgmtService(appSetting),
			vbs:        vega_backend.NewVegaBackendService(appSetting, logics.VBA),
			vts:        value_type.NewValueTypeService(appSetting),
		}
		// Object type enrichment reads resources through the managed proxy when
		// the caller may not read them directly. This service owns the proxy
		// mapping and depends on the object type package, so it registers itself
		// instead of being passed to that constructor.
		object_type.RegisterKNProxyBindingResolver(knService.(*knowledgeNetworkService))
	})
	return knService
}

func (kns *knowledgeNetworkService) CheckKNExistByID(ctx context.Context, KNID string, branch string) (string, bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("校验业务知识网络[%v]的存在性", KNID))
	defer span.End()

	otName, exist, err := kns.kna.CheckKNExistByID(ctx, KNID, branch)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("按ID[%v]获取业务知识网络失败", KNID), err)
		return "", exist, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_CheckKNIfExistFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return otName, exist, nil
}

func (kns *knowledgeNetworkService) CheckKNExistByName(ctx context.Context, knName string, branch string) (string, bool, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("校验业务知识网络[%v]的存在性", knName))
	defer span.End()

	KNID, exist, err := kns.kna.CheckKNExistByName(ctx, knName, branch)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("按名称[%v]获取业务知识网络失败", knName), err)
		return KNID, exist, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_CheckKNIfExistFailed).WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return KNID, exist, nil
}

func (kns *knowledgeNetworkService) CreateKN(ctx context.Context, kn *interfaces.KN, mode string, strictMode bool) (id string, err error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Create knowledge network")
	defer span.End()
	var transactionStart time.Time
	defer func() {
		if !transactionStart.IsZero() {
			span.SetAttributes(attr.Int64("transaction_duration_ms", time.Since(transactionStart).Milliseconds()))
		}
	}()
	modelCommitted := false
	ctx = vega_backend.WithDatasetWriteConcurrency(ctx, vega_backend.ImportDatasetWriteConcurrency)
	ctx, datasetWriteTracker := vega_backend.WithDatasetWriteTracker(ctx)
	var isCreate, isUpdate bool
	var overwriteSnapshot *interfaces.KN
	ctx, parentTracker, trackerOwner := permission.WithResourceParentTracker(ctx)
	defer func() {
		if trackerOwner && err != nil && !modelCommitted {
			_ = parentTracker.Cleanup(ctx, kns.ps)
		}
	}()
	ctx, policyTracker, policyTrackerOwner := permission.WithCreatedPolicyTracker(ctx)
	defer func() {
		if policyTrackerOwner && err != nil && !modelCommitted {
			_ = policyTracker.Cleanup(ctx, kns.ps)
		}
	}()
	defer func() {
		attemptedIDs := datasetWriteTracker.AttemptedDocumentIDs(interfaces.BKN_DATASET_ID)
		if err == nil || modelCommitted || len(attemptedIDs) == 0 {
			return
		}
		cleanupCtx := context.WithoutCancel(ctx)
		if cleanupErr := kns.compensateDatasetDocuments(cleanupCtx, attemptedIDs, overwriteSnapshot); cleanupErr != nil {
			otellog.LogError(cleanupCtx, "CreateKN dataset compensation failed", cleanupErr)
		}
	}()

	// Check whether the user ID can create business knowledge networks through policy evaluation.
	err = kns.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.RESOURCE_TYPE_KN,
		ID:   interfaces.RESOURCE_ID_ALL,
	}, []string{interfaces.OPERATION_TYPE_CREATE})
	if err != nil {
		return "", err
	}

	currentTime := time.Now().UnixMilli()
	// Generate a distributed ID when the submitted model ID is empty.
	if kn.KNID == "" {
		kn.KNID = uuid.NewV7().String()
	}
	if kn.Branch == "" {
		kn.Branch = interfaces.MAIN_BRANCH
	}
	// A network versioned from the start keeps what the request defines in its draft.
	versioned := kn.Versioning != nil && kn.Versioning.Requested
	if versioned {
		if !logics.KNVersioningAvailable() {
			return "", logics.KNVersionEditionError(ctx)
		}
		if kn.Branch != interfaces.MAIN_BRANCH && kn.Branch != interfaces.DRAFT_BRANCH {
			return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion).
				WithErrorDetails("a versioned knowledge network is created on its main and draft branches")
		}
		_, exists, err := kns.kna.CheckKNExistByID(ctx, kn.KNID, interfaces.MAIN_BRANCH)
		if err != nil {
			return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_CheckKNIfExistFailed).WithErrorDetails(err.Error())
		}
		if exists {
			return "", httperrors.NewHTTPError(ctx, http.StatusConflict, berrors.BknBackend_KnowledgeNetwork_KNIDExisted).
				WithErrorDetails("enable versioning on the existing network instead")
		}
		kn.Branch = interfaces.DRAFT_BRANCH
	}
	// Resolve ignore before inspecting child definitions: an existing network is a no-op.
	isCreate, isUpdate, err = kns.handleKNImportMode(ctx, mode, kn)
	if err != nil {
		return "", err
	}
	if versioned && !isCreate {
		return "", httperrors.NewHTTPError(ctx, http.StatusConflict, berrors.BknBackend_KnowledgeNetwork_KNIDExisted)
	}
	if !isCreate && !isUpdate {
		kn.ImportSkipped = true
		return kn.KNID, nil
	}
	importPlan, err := normalizeImportPlan(ctx, kn)
	if err != nil {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(err.Error())
	}
	importView := importPlan.knowledgeNetworkView(kn)
	importPlan.assignNetwork(kn.KNID, kn.Branch)
	if err = validateObjectMetricArchive(importPlan); err != nil {
		return "", httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).WithErrorDetails(err.Error())
	}
	if len(importPlan.ObjectMetrics) > 0 {
		if _, ok := logics.OMA.(interfaces.ObjectMetricArchiveAccessV1); !ok {
			return "", httperrors.NewHTTPError(ctx, http.StatusNotImplemented,
				berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails("object metric V1 archive import requires the enterprise capability")
		}
	}

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	kn.Creator = accountInfo
	kn.Updater = accountInfo

	kn.CreateTime = currentTime
	kn.UpdateTime = currentTime

	bknNetwork := logics.ToBKNNetWork(kn)
	kn.BKNRawContent = bknsdk.SerializeBknNetwork(bknNetwork)

	if kn.KeepDataBindings || kn.NewDatasets != nil {
		// Before the proxy grants are prepared: they cover what the object types are bound to.
		finishData, dataErr := kns.ots.PrepareImportData(ctx, kn, importPlan.ObjectTypes, isUpdate)
		if dataErr != nil {
			return "", dataErr
		}
		// Runs after the transaction is rolled back and the proxy lock released.
		defer func() {
			if err != nil && !modelCommitted {
				err = finishData(err)
			}
		}()
	}

	if isCreate {
		ctx = permission.WithKNImportPermissionPrechecked(ctx)
	}
	if isCreate || isUpdate {
		if err = kns.prepareNormalizedImportMembers(ctx, importPlan, isUpdate); err != nil {
			return "", err
		}
		span.SetAttributes(attr.Int("invalid_member_count", importPlan.InvalidMemberCount))
	}
	var proxyPlan *proxyPublishPlan
	if isCreate || isUpdate {
		proxyPlan, err = kns.prepareProxyImport(ctx, importView, isUpdate, mode)
		if err != nil {
			return "", err
		}
		defer kns.releaseProxyLock(context.WithoutCancel(ctx), proxyPlan)
		defer func() {
			if isCreate && err != nil && !modelCommitted {
				kns.abortCreatedProxy(context.WithoutCancel(ctx), proxyPlan)
			}
		}()
		if proxyPlan != nil {
			ctx = interfaces.WithVerifiedDependencySources(ctx, proxyPlan.resolvedSources)
		}
	}
	if isUpdate {
		// Capture committed definitions before any index write. Proxy preflight has
		// already loaded them when enabled, so reuse that lock-protected snapshot.
		if proxyPlan != nil {
			overwriteSnapshot = proxyPlan.baseline
		}
		if overwriteSnapshot == nil {
			overwriteSnapshot, err = kns.loadKNForDatasetSnapshot(ctx, kn.KNID, kn.Branch)
			if err != nil {
				otellog.LogError(ctx, "Load overwrite compensation snapshot failed", err)
				return "", logics.PreserveHTTPError(ctx, err,
					berrors.BknBackend_KnowledgeNetwork_InternalError_GetKNByIDFailed)
			}
		}
	}

	// A replace drops the definitions the package leaves out; their policies go after commit
	// unless another branch still defines them.
	ctx, orphans, orphansOwner := permission.WithAuthorizationCleanupTracker(ctx)
	transactionStart = time.Now()
	tx, err := kns.db.BeginTx(ctx, nil)
	if err != nil {
		otellog.LogError(ctx, "Begin transaction error", err)
		return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_BeginTransactionFailed).
			WithErrorDetails(err.Error())
	}
	defer func() { _ = tx.Rollback() }()
	// An update rewrites the network row, so it locks the network exclusively.
	if err = logics.GuardDefinitionWrite(ctx, tx, kn.KNID, kn.Branch, isUpdate); err != nil {
		return "", err
	}

	// Process creation.
	if isCreate {
		err = kns.kna.CreateKN(ctx, tx, kn)
		if err != nil {
			logger.Errorf("CreateKN error: %s", err.Error())
			span.SetStatus(codes.Error, "创建业务知识网络失败")

			return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_CreateKNFailed).
				WithErrorDetails(err.Error())
		}

		if err = kns.persistNormalizedImportPlan(ctx, tx, importPlan, mode, strictMode); err != nil {
			return "", err
		}
		if versioned {
			if err = initVersionedNetwork(ctx, tx, kn); err != nil {
				return "", err
			}
		}
	}

	// Process updates.
	if isUpdate {
		// TODO: increment the version when updating an existing submitted item.
		err = kns.UpdateKN(ctx, tx, kn, strictMode)
		if err != nil {
			logger.Errorf("UpdateKN error: %s", err.Error())
			span.SetStatus(codes.Error, "修改业务知识网络失败")
			return "", updateKNFailure(ctx, err)
		}

		if err = kns.persistNormalizedImportPlan(ctx, tx, importPlan, mode, strictMode); err != nil {
			return "", err
		}
		if kn.ReplaceContent {
			if err = pruneReplacedDefinitions(ctx, tx, kn); err != nil {
				return "", err
			}
		}
	}

	if isCreate || isUpdate {
		err = kns.InsertDatasetData(ctx, kn)
		if err != nil {
			logger.Errorf("InsertDatasetData error: %s", err.Error())
			span.SetStatus(codes.Error, "业务知识网络概念索引写入失败")

			return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_InsertOpenSearchDataFailed).
				WithErrorDetails(err.Error())
		}
	}

	// Register resource policies last and only during creation.
	if isCreate {
		resources := []interfaces.PermissionResource{{
			ID:   kn.KNID,
			Type: interfaces.RESOURCE_TYPE_KN,
			Name: kn.KNName,
		}}
		permission.TrackCreatedPolicies(ctx, resources)
		err = kns.ps.CreateResources(ctx, resources, interfaces.KN_CREATOR_OPERATIONS)
		if err != nil {
			logger.Errorf("CreateResources error: %s", err.Error())
			span.SetStatus(codes.Error, "创建业务知识网络资源失败")
			return "", httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_CreateResourcesFailed).
				WithErrorDetails(err.Error())
		}

	}

	if err = kns.markProxyPending(ctx, tx, proxyPlan); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		otellog.LogError(ctx, "CreateKN Transaction Commit Failed", err)
		return kn.KNID, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	span.SetAttributes(
		attr.Int64("transaction_duration_ms", time.Since(transactionStart).Milliseconds()),
		attr.Int("restored_member_count", importPlan.RestoredMemberCount),
		attr.Int("invalid_member_count", importPlan.InvalidMemberCount),
	)
	transactionStart = time.Time{}
	modelCommitted = true
	if isUpdate && kn.ReplaceContent {
		kns.deleteStaleConceptDocuments(context.WithoutCancel(ctx), overwriteSnapshot, kn)
	}
	if err = kns.finishProxyPublish(ctx, proxyPlan); err != nil {
		return kn.KNID, err
	}
	if orphansOwner {
		// The import committed; a failed cleanup is logged and leaves orphan policies only.
		_ = orphans.Cleanup(ctx, kns.ps)
	}

	span.SetStatus(codes.Ok, "")
	return kn.KNID, nil
}

// updateKNFailure is the answer of an import whose network update failed. A refusal of the request,
// such as a definition or value type that does not validate, keeps its own status and code; only a
// failure of the update itself is internal.
func updateKNFailure(ctx context.Context, err error) error {
	var refused *httperrors.HTTPError
	if errors.As(err, &refused) && refused.HTTPCode < http.StatusInternalServerError {
		return refused
	}
	return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
		berrors.BknBackend_KnowledgeNetwork_InternalError_UpdateKNFailed).
		WithErrorDetails(err.Error())
}

// ValidateKN checks whole-KN dependency existence only; does not write to the database.
func (kns *knowledgeNetworkService) ValidateKN(ctx context.Context, kn *interfaces.KN, strictMode bool, mode string) error {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "ValidateKN")
	defer span.End()

	if kn == nil {
		span.SetStatus(codes.Ok, "")
		return nil
	}

	knID := kn.KNID
	branch := kn.Branch
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	kn.Branch = branch

	// Process import mode.
	isCreate, isUpdate, err := kns.handleKNImportMode(ctx, mode, kn)
	if err != nil {
		return err
	}
	if !isCreate && !isUpdate {
		return nil
	}
	plan, err := normalizeImportPlan(ctx, kn)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(err.Error())
	}
	view := plan.knowledgeNetworkView(kn)
	for _, valueType := range plan.ValueTypes {
		valueType.KNID, valueType.Branch = knID, branch
	}
	if len(plan.ValueTypes) > 0 {
		if err := kns.vts.ValidateValueTypes(ctx, plan.ValueTypes); err != nil {
			return err
		}
		ctx = interfaces.WithPendingValueTypes(ctx, plan.ValueTypes)
	}

	batch, err := batchindex.CollectKNFromPayload(view)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(err.Error())
	}

	// An overwrite that would clear stored declarations is refused once, after every kind of
	// definition is checked, with all of them listed.
	ctx, cleared := interfaces.WithClearedDeclarationCollector(ctx)
	if len(plan.ConceptGroups) > 0 {
		if err := kns.cgs.ValidateConceptGroups(ctx, knID, branch, plan.ConceptGroups, strictMode, batch, mode); err != nil {
			return err
		}
	}
	// The definitions the import would write are checked together once every kind is validated.
	validateCtx, written := logics.WithDeferredNetworkRelations(ctx)
	if len(plan.ObjectTypes) > 0 {
		if err := kns.ots.ValidateObjectTypes(validateCtx, knID, branch, plan.ObjectTypes, strictMode, batch, mode); err != nil {
			return err
		}
	}
	if len(plan.RelationTypes) > 0 {
		if err := kns.rts.ValidateRelationTypes(validateCtx, knID, branch, plan.RelationTypes, strictMode, batch, mode); err != nil {
			return err
		}
	}
	if len(plan.ActionTypes) > 0 {
		if kns.ats == nil {
			return logics.DynamicModelEditionError(validateCtx)
		}
		if err := kns.ats.ValidateActionTypes(validateCtx, knID, branch, plan.ActionTypes, strictMode, batch, mode); err != nil {
			return err
		}
	}
	issues, err := kns.nr.CheckIssues(ctx, knID, branch, *written)
	if err != nil || len(cleared.Cleared()) == 0 {
		if err := kns.nr.Refusal(ctx, issues, err,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter, berrors.BknBackend_KnowledgeNetwork_InternalError); err != nil {
			return err
		}
		span.SetStatus(codes.Ok, "")
		return nil
	}
	return clearDeclarationsRefusal(ctx, cleared.Cleared(), logics.IssueMessages(issues))
}

// clearDeclarationsRefusal answers an overwrite that would clear stored declarations with the
// declarations of every kind of definition. The problems the overwritten network would still have
// are listed beside them: confirming does not make the import succeed while they remain, and they
// are better known before the caller confirms than after.
func clearDeclarationsRefusal(ctx context.Context, cleared []interfaces.ClearedDeclaration, problems []string) error {
	code := berrors.BknBackend_ObjectType_DeclarationsWouldBeCleared
	switch {
	case cleared[0].ObjectTypeID != "":
	case cleared[0].RelationTypeID != "":
		code = berrors.BknBackend_RelationType_DeclarationsWouldBeCleared
	default:
		code = berrors.BknBackend_ActionType_DeclarationsWouldBeCleared
	}
	details := map[string]any{
		"cleared":      cleared,
		"confirm_with": interfaces.QueryParam_ConfirmClearDeclarations + "=true",
	}
	if len(problems) > 0 {
		details["blocking"] = problems
	}
	return httperrors.NewHTTPError(ctx, http.StatusConflict, code).WithErrorDetails(details)
}

type knNavigationVisibility struct {
	operations       map[string]interfaces.PermissionResourceOps
	childVisibleKNs  map[string]struct{}
	visibleChildRows map[string]map[string]interfaces.PermissionResourceOps
}

func (kns *knowledgeNetworkService) resolveKNNavigationVisibility(ctx context.Context,
	knIDs []string, branch string) (*knNavigationVisibility, error) {
	visibility := &knNavigationVisibility{
		operations:       map[string]interfaces.PermissionResourceOps{},
		childVisibleKNs:  map[string]struct{}{},
		visibleChildRows: map[string]map[string]interfaces.PermissionResourceOps{},
	}
	if len(knIDs) == 0 {
		return visibility, nil
	}

	operations, err := kns.ps.FilterVisibleResourcesWithOperations(ctx, interfaces.RESOURCE_TYPE_KN, knIDs,
		[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})
	if err != nil {
		return nil, err
	}
	visibility.operations = operations

	restrictedKNIDs := make([]string, 0, len(knIDs))
	for _, knID := range knIDs {
		if _, ok := operations[knID]; !ok {
			restrictedKNIDs = append(restrictedKNIDs, knID)
		}
	}
	if len(restrictedKNIDs) == 0 {
		return visibility, nil
	}

	candidates, err := kns.kna.ListKNChildResourceCandidates(ctx, restrictedKNIDs, branch)
	if err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	resourceIDsByType := make(map[string][]string)
	for _, candidate := range candidates {
		if !interfaces.IsValidAuthorizationID(candidate.KNID) ||
			!interfaces.IsValidAuthorizationID(candidate.ResourceID) {
			continue
		}
		canonicalID := interfaces.KNChildResourceID(candidate.KNID, candidate.ResourceID)
		resourceIDsByType[candidate.Type] = append(resourceIDsByType[candidate.Type], canonicalID)
	}

	for resourceType, resourceIDs := range resourceIDsByType {
		candidateIDs, err := kns.narrowToGrantedChildren(ctx, resourceType, resourceIDs)
		if err != nil {
			return nil, err
		}
		matched := map[string]interfaces.PermissionResourceOps{}
		if len(candidateIDs) > 0 {
			matched, err = permission.FilterKNChildResourceIDsWithAnyOperation(ctx, kns.ps, resourceType,
				common.DuplicateSlice(candidateIDs))
			if err != nil {
				return nil, err
			}
		}
		visibility.visibleChildRows[resourceType] = matched
	}
	if err := kns.dropUnreadableReferenceRows(ctx, branch, candidates, visibility.visibleChildRows); err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		canonicalID := interfaces.KNChildResourceID(candidate.KNID, candidate.ResourceID)
		if _, ok := visibility.visibleChildRows[candidate.Type][canonicalID]; ok {
			visibility.childVisibleKNs[candidate.KNID] = struct{}{}
		}
	}
	return visibility, nil
}

// narrowToGrantedChildren keeps the child resources the caller may have been granted, so the
// per-resource filter runs on those alone. A caller who cannot see a network may still see it
// through a grant on one of its children; asking about every child of every such network costs a
// decision each and, with many networks, outlasts the filter's timeout. bkn-safe answers which
// children of a type carry a grant for the caller in one call: none means nothing to filter, a
// type-wide grant keeps them all, and a scope it cannot list falls back to filtering them all.
func (kns *knowledgeNetworkService) narrowToGrantedChildren(ctx context.Context, resourceType string,
	resourceIDs []string) ([]string, error) {
	scope, err := kns.ps.ListAccessibleResourcesWithAnyOperation(ctx, resourceType)
	if err != nil {
		return nil, err
	}
	if scope.Unrestricted || scope.RequiresCandidateFilter {
		return resourceIDs, nil
	}
	granted := make(map[string]struct{}, len(scope.ResourceIDs))
	for _, id := range scope.ResourceIDs {
		granted[id] = struct{}{}
	}
	narrowed := make([]string, 0, len(scope.ResourceIDs))
	for _, id := range resourceIDs {
		if _, ok := granted[id]; ok {
			narrowed = append(narrowed, id)
		}
	}
	return narrowed, nil
}

func (kns *knowledgeNetworkService) ResolveKNReadAccess(ctx context.Context,
	knID string, branch string) (interfaces.KNReadAccessMode, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Resolve knowledge network read access")
	defer span.End()

	visibility, err := kns.resolveKNNavigationVisibility(ctx, []string{knID}, branch)
	if err != nil {
		span.SetStatus(codes.Error, common.SafeErrorSummary(err))
		return "", err
	}
	if _, ok := visibility.operations[knID]; ok {
		span.SetStatus(codes.Ok, "")
		return interfaces.KN_READ_ACCESS_FULL, nil
	}
	if _, ok := visibility.childVisibleKNs[knID]; ok {
		span.SetStatus(codes.Ok, "")
		return interfaces.KN_READ_ACCESS_NAVIGATION_ONLY, nil
	}

	err = httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
	span.SetStatus(codes.Error, common.SafeErrorSummary(err))
	return "", err
}

func restrictKNToNavigation(kn *interfaces.KN) {
	kn.SkillContent = ""
	kn.ConceptGroups = nil
	kn.ObjectTypes = nil
	kn.RelationTypes = nil
	kn.ActionTypes = nil
	kn.RiskTypes = nil
	kn.ObjectMetrics = nil
	kn.Statistics = nil
	kn.Operations = nil
	kn.NavigationOnly = true
	kn.NavigationStatistics = nil
	kn.Creator = interfaces.AccountInfo{}
	kn.Updater = interfaces.AccountInfo{}
	kn.Vector = nil
	kn.Score = nil
}

func navigationStatistics(visibility *knNavigationVisibility) *interfaces.Statistics {
	return &interfaces.Statistics{
		CgTotal:       len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_CONCEPT_GROUP]),
		OtTotal:       len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_OBJECT_TYPE]),
		RtTotal:       len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_RELATION_TYPE]),
		AtTotal:       len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_ACTION_TYPE]),
		RiskTypeTotal: len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_RISK_TYPE]),
		MetricsTotal:  len(visibility.visibleChildRows[interfaces.RESOURCE_TYPE_METRIC]),
	}
}

func (kns *knowledgeNetworkService) ListKNs(ctx context.Context, parameter interfaces.KNsQueryParams) ([]*interfaces.KN, int, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "查询业务知识网络列表")
	defer span.End()

	candidateQuery := parameter
	candidateQuery.OnlyIDs = true
	candidateQuery.Limit = -1
	candidateQuery.Offset = 0
	KNArr, err := kns.kna.ListKNs(ctx, candidateQuery)
	if err != nil {
		logger.Errorf("ListKNs error: %s", err.Error())
		span.SetStatus(codes.Error, "List knowledge networks error")

		return []*interfaces.KN{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	if len(KNArr) == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.KN{}, 0, nil
	}

	// Process resource IDs.
	KNIDs := make([]string, 0)
	for _, m := range KNArr {
		KNIDs = append(KNIDs, m.KNID)
	}

	visibility, err := kns.resolveKNNavigationVisibility(ctx, KNIDs, parameter.Branch)
	if err != nil {
		span.SetStatus(codes.Error, "Filter resources error")
		return []*interfaces.KN{}, 0, err
	}

	visibleKNIDs := make([]string, 0, len(KNArr))
	for _, kn := range KNArr {
		_, directlyVisible := visibility.operations[kn.KNID]
		_, childVisible := visibility.childVisibleKNs[kn.KNID]
		if directlyVisible || childVisible {
			visibleKNIDs = append(visibleKNIDs, kn.KNID)
		}
	}
	total := len(visibleKNIDs)

	if total == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.KN{}, 0, nil
	}

	if parameter.Limit == 0 {
		span.SetStatus(codes.Ok, "")
		return []*interfaces.KN{}, total, nil
	}
	if parameter.Limit != -1 {
		if parameter.Offset < 0 || parameter.Offset >= total {
			span.SetStatus(codes.Ok, "")
			return []*interfaces.KN{}, total, nil
		}
		end := parameter.Offset + parameter.Limit
		if end > total {
			end = total
		}
		visibleKNIDs = visibleKNIDs[parameter.Offset:end]
	}

	detailQuery := parameter
	detailQuery.CandidateIDs = visibleKNIDs
	detailQuery.Limit = -1
	detailQuery.Offset = 0
	if parameter.Limit > 0 {
		detailQuery.Limit = len(visibleKNIDs)
	}
	KNs, err := kns.kna.ListKNs(ctx, detailQuery)
	if err != nil {
		logger.Errorf("ListKNs detail error: %s", err.Error())
		span.SetStatus(codes.Error, "List knowledge network details error")
		return []*interfaces.KN{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	for _, kn := range KNs {
		if resource, directlyVisible := visibility.operations[kn.KNID]; directlyVisible {
			kn.Operations = resource.Operations
		} else {
			restrictKNToNavigation(kn)
		}
	}

	accountInfos := make([]*interfaces.AccountInfo, 0, len(KNs)*2)
	for _, kn := range KNs {
		if _, directlyVisible := visibility.operations[kn.KNID]; directlyVisible {
			accountInfos = append(accountInfos, &kn.Creator, &kn.Updater)
		}
	}

	if len(accountInfos) > 0 {
		err = kns.ums.GetAccountNames(ctx, accountInfos)
		if err != nil {
			span.SetStatus(codes.Error, "GetAccountNames error")

			return []*interfaces.KN{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
		}
	}

	span.SetStatus(codes.Ok, "")
	return KNs, total, nil
}

func (kns *knowledgeNetworkService) ListAuthorizationResources(ctx context.Context,
	query interfaces.AuthorizationResourcesQuery) ([]*interfaces.AuthorizationResource, int, error) {
	resources, total, err := kns.kna.ListAuthorizationResources(ctx, query)
	if err != nil {
		return []*interfaces.AuthorizationResource{}, 0, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	return resources, total, nil
}

// GetKNNamesByIDs resolves knowledge network names in bulk for object-level authorization display.
// Do not use FilterResources here because authorization pages must display names referenced by objects even when users lack access.
// Perform only a lightweight name query. Skip missing IDs, return empty entries for empty input, and de-duplicate IDs.
func (kns *knowledgeNetworkService) GetKNNamesByIDs(ctx context.Context, ids []string) (*interfaces.KNBatchNamesResp, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "按ID批量查询业务知识网络名称")
	defer span.End()

	resp := &interfaces.KNBatchNamesResp{Entries: []*interfaces.KNNameEntry{}}

	// De-duplicate and filter empty strings.
	seen := make(map[string]struct{}, len(ids))
	uniqueIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		span.SetStatus(codes.Ok, "")
		return resp, nil
	}

	entries, err := kns.kna.GetKNNamesByIDs(ctx, uniqueIDs, interfaces.MAIN_BRANCH)
	if err != nil {
		logger.Errorf("GetKNNamesByIDs error: %s", err.Error())
		span.SetStatus(codes.Error, "按ID批量查询业务知识网络名称失败")
		return resp, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	resp.Entries = entries

	span.SetStatus(codes.Ok, "")
	return resp, nil
}

// GetKNMCPIgnoreLocalIndex reads the network's MCP index setting without authorization: the
// query routes call it for a query they have already authorized.
func (kns *knowledgeNetworkService) GetKNMCPIgnoreLocalIndex(ctx context.Context, knID string) (bool, error) {
	return kns.kna.GetKNMCPIgnoreLocalIndex(ctx, knID)
}

func (kns *knowledgeNetworkService) GetKNByID(ctx context.Context, knID string, branch string, mode string) (*interfaces.KN, error) {
	return kns.getKNByID(ctx, knID, branch, mode, true)
}

// ExportKNForProjection is deliberately separate from user-facing reads. The
// caller has already been authorized for this exact network by a signed grant,
// so it must not enter account-based resource filtering or identity enrichment.
func (kns *knowledgeNetworkService) ExportKNForProjection(ctx context.Context, knID string) (*interfaces.KN, error) {
	return kns.loadKNForDatasetSnapshot(ctx, knID, interfaces.MAIN_BRANCH)
}

func (kns *knowledgeNetworkService) loadKNForDatasetSnapshot(ctx context.Context,
	knID, branch string) (*interfaces.KN, error) {
	kn, err := kns.getKNByID(ctx, knID, branch, "", false)
	if err != nil {
		return nil, err
	}
	query := interfaces.PaginationQueryParameters{Limit: -1}
	kn.ConceptGroups, err = kns.cga.ListConceptGroups(ctx, interfaces.ConceptGroupsQueryParams{PaginationQueryParameters: query, KNID: kn.KNID, Branch: kn.Branch})
	if err != nil {
		return nil, err
	}
	kn.ObjectTypes, err = kns.ota.ListObjectTypes(ctx, nil, interfaces.ObjectTypesQueryParams{PaginationQueryParameters: query, KNID: kn.KNID, Branch: kn.Branch})
	if err != nil {
		return nil, err
	}
	kn.RelationTypes, err = kns.rta.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{PaginationQueryParameters: query, KNID: kn.KNID, Branch: kn.Branch})
	if err != nil {
		return nil, err
	}
	kn.ActionTypes, err = kns.ata.ListActionTypes(ctx, interfaces.ActionTypesQueryParams{PaginationQueryParameters: query, KNID: kn.KNID, Branch: kn.Branch})
	if err != nil {
		return nil, err
	}
	if archive, ok := logics.OMA.(interfaces.ObjectMetricArchiveAccessV1); ok {
		kn.ObjectMetrics, err = archive.ListObjectMetricArchive(ctx, kn.KNID, kn.Branch)
		if err != nil {
			return nil, err
		}
	}
	if kns.riskTypeA != nil {
		kn.RiskTypes, err = kns.riskTypeA.GetAllRiskTypesByKnID(ctx, kn.KNID, kn.Branch)
		if err != nil {
			return nil, err
		}
	}
	return kn, nil
}

func (kns *knowledgeNetworkService) getKNByID(ctx context.Context, knID string, branch string, mode string, enforceUserPermission bool) (*interfaces.KN, error) {

	// Get business knowledge networks.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询业务知识网络[%s]信息", knID))
	defer span.End()

	// Get basic model information.
	kn, err := kns.kna.GetKNByID(ctx, knID, branch)
	if err != nil {
		logger.Errorf("GetKNByID error: %s", err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Get knowledge network[%s] error: %v", knID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetKNByIDFailed).WithErrorDetails(err.Error())
	}

	if kn == nil {
		errStr := fmt.Sprintf("Knowledge network[%s] not found", knID)
		logger.Errorf(errStr)
		span.SetStatus(codes.Error, errStr)
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound).
			WithErrorDetails(errStr)
	}

	if enforceUserPermission {
		visibility, err := kns.resolveKNNavigationVisibility(ctx, []string{kn.KNID}, branch)
		if err != nil {
			span.SetStatus(codes.Error, "Filter resources error")
			return nil, err
		}

		if resource, directlyVisible := visibility.operations[kn.KNID]; directlyVisible {
			kn.Operations = resource.Operations
			if mode != interfaces.Mode_Export {
				accountInfos := []*interfaces.AccountInfo{&kn.Creator, &kn.Updater}
				if err = kns.ums.GetAccountNames(ctx, accountInfos); err != nil {
					span.SetStatus(codes.Error, "GetAccountNames error")
					return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
						berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
				}
			}
		} else if _, childVisible := visibility.childVisibleKNs[kn.KNID]; childVisible && mode == "" {
			restrictKNToNavigation(kn)
			// Detail visibility is resolved for this knowledge network only, so the
			// same result can safely serve include_statistics in the handler.
			kn.NavigationStatistics = navigationStatistics(visibility)
		} else {
			return nil, httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden)
		}
	}

	if mode == interfaces.Mode_Export {
		if err := kns.loadExportResources(ctx, kn); err != nil {
			return nil, err
		}
	}

	span.SetStatus(codes.Ok, "")
	return kn, nil
}

func (kns *knowledgeNetworkService) loadExportResources(ctx context.Context, kn *interfaces.KN) error {
	ctx = interfaces.WithDeferredExportEnrichment(ctx)
	var conceptGroups []*interfaces.ConceptGroup
	var objectTypes []*interfaces.ObjectType
	var relationTypes []*interfaces.RelationType
	var actionTypes []*interfaces.ActionType
	var riskTypes []*interfaces.RiskType
	var valueTypes []*interfaces.ValueType

	loaders := []exportLoader{
		func(ctx context.Context) error {
			var err error
			conceptGroups, _, err = kns.cgs.ListConceptGroups(ctx, interfaces.ConceptGroupsQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit: -1,
				},
				KNID:   kn.KNID,
				Branch: kn.Branch,
			})
			return err
		},
		func(ctx context.Context) error {
			var err error
			objectTypes, _, err = kns.ots.ListObjectTypes(ctx, nil, interfaces.ObjectTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit: -1,
				},
				KNID:   kn.KNID,
				Branch: kn.Branch,
			})
			return err
		},
		func(ctx context.Context) error {
			var err error
			relationTypes, _, err = kns.rts.ListRelationTypes(ctx, interfaces.RelationTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit: -1,
				},
				KNID:   kn.KNID,
				Branch: kn.Branch,
			})
			return err
		},
		func(ctx context.Context) error {
			var err error
			if kns.ats == nil {
				return nil
			}
			actionTypes, _, err = kns.ats.ListActionTypes(ctx, interfaces.ActionTypesQueryParams{
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Limit: -1,
				},
				KNID:   kn.KNID,
				Branch: kn.Branch,
			})
			return err
		},
	}
	if kns.riskTypeA != nil {
		loaders = append(loaders, func(ctx context.Context) error {
			var err error
			riskTypes, err = kns.riskTypeA.GetAllRiskTypesByKnID(ctx, kn.KNID, kn.Branch)
			return err
		})
	}
	// Value types belong to the network as a whole: reading the network is reading them.
	if kns.vts != nil {
		loaders = append(loaders, func(ctx context.Context) error {
			var err error
			valueTypes, err = kns.vts.GetAllValueTypesByKnID(ctx, kn.KNID, kn.Branch)
			return err
		})
	}
	if err := runExportLoaders(ctx, exportLoaderConcurrency, loaders...); err != nil {
		return err
	}

	kn.ConceptGroups = conceptGroups
	kn.ObjectTypes = objectTypes
	kn.RelationTypes = relationTypes
	kn.ActionTypes = actionTypes
	kn.RiskTypes = riskTypes
	kn.ValueTypes = valueTypes
	if err := kns.finalizeExportConceptGroups(ctx, kn); err != nil {
		return err
	}
	if err := kns.enrichExportObjectReferences(ctx, kn); err != nil {
		return err
	}
	if err := kns.ums.GetAccountNames(ctx, exportAccountInfos(kn)); err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	return nil
}

func (kns *knowledgeNetworkService) finalizeExportConceptGroups(ctx context.Context, kn *interfaces.KN) error {
	allMembers := make([]string, 0)
	for _, conceptGroup := range kn.ConceptGroups {
		if conceptGroup != nil {
			allMembers = append(allMembers, conceptGroup.ObjectTypeIDs...)
		}
	}
	visibleObjectTypes, err := permission.VisibleReferencedObjectTypes(ctx, kns.ps, kn.KNID, allMembers)
	if err != nil {
		return err
	}

	for _, conceptGroup := range kn.ConceptGroups {
		if conceptGroup == nil {
			continue
		}
		visibleMembers := make([]string, 0, len(conceptGroup.ObjectTypeIDs))
		members := make(map[string]struct{}, len(conceptGroup.ObjectTypeIDs))
		for _, objectTypeID := range conceptGroup.ObjectTypeIDs {
			if _, visible := visibleObjectTypes[objectTypeID]; visible {
				visibleMembers = append(visibleMembers, objectTypeID)
				members[objectTypeID] = struct{}{}
			}
		}

		statistics := &interfaces.Statistics{OtTotal: len(visibleMembers)}
		for _, relationType := range kn.RelationTypes {
			if relationType == nil {
				continue
			}
			_, sourceVisible := members[relationType.SourceObjectTypeID]
			_, targetVisible := members[relationType.TargetObjectTypeID]
			if sourceVisible && targetVisible {
				statistics.RtTotal++
			}
		}
		for _, actionType := range kn.ActionTypes {
			if actionType == nil {
				continue
			}
			if _, visible := members[actionType.ObjectTypeID]; visible {
				statistics.AtTotal++
			}
		}
		conceptGroup.ObjectTypeIDs = visibleMembers
		conceptGroup.Statistics = statistics
	}
	return nil
}

func (kns *knowledgeNetworkService) enrichExportObjectReferences(ctx context.Context, kn *interfaces.KN) error {
	objectTypeMap := make(map[string]*interfaces.ObjectType, len(kn.ObjectTypes))
	for _, objectType := range kn.ObjectTypes {
		if objectType != nil {
			objectTypeMap[objectType.OTID] = objectType
		}
	}

	missingObjectTypeIDs := make([]string, 0)
	addMissing := func(objectTypeID string) {
		if _, known := objectTypeMap[objectTypeID]; objectTypeID == "" || known {
			return
		}
		objectTypeMap[objectTypeID] = nil
		missingObjectTypeIDs = append(missingObjectTypeIDs, objectTypeID)
	}
	for _, relationType := range kn.RelationTypes {
		if relationType != nil {
			addMissing(relationType.SourceObjectTypeID)
			addMissing(relationType.TargetObjectTypeID)
		}
	}
	for _, actionType := range kn.ActionTypes {
		if actionType != nil {
			addMissing(actionType.ObjectTypeID)
		}
	}

	if len(missingObjectTypeIDs) > 0 {
		missingObjectTypes, err := kns.ots.GetObjectTypesMapByIDs(ctx, kn.KNID, kn.Branch,
			missingObjectTypeIDs, false)
		if err != nil {
			return err
		}
		for objectTypeID, objectType := range missingObjectTypes {
			objectTypeMap[objectTypeID] = objectType
		}
	}

	toSimpleObjectType := func(objectType *interfaces.ObjectType) interfaces.SimpleObjectType {
		if objectType == nil {
			return interfaces.SimpleObjectType{}
		}
		return interfaces.SimpleObjectType{
			OTID:   objectType.OTID,
			OTName: objectType.OTName,
			Icon:   objectType.Icon,
			Color:  objectType.Color,
		}
	}
	for _, relationType := range kn.RelationTypes {
		if relationType == nil {
			continue
		}
		relationType.SourceObjectType = toSimpleObjectType(objectTypeMap[relationType.SourceObjectTypeID])
		relationType.TargetObjectType = toSimpleObjectType(objectTypeMap[relationType.TargetObjectTypeID])
	}
	for _, actionType := range kn.ActionTypes {
		if actionType != nil {
			actionType.ObjectType = toSimpleObjectType(objectTypeMap[actionType.ObjectTypeID])
		}
	}
	return nil
}

func exportAccountInfos(kn *interfaces.KN) []*interfaces.AccountInfo {
	accountInfos := make([]*interfaces.AccountInfo, 0, 2*(1+len(kn.ConceptGroups)+len(kn.ObjectTypes)+
		len(kn.RelationTypes)+len(kn.ActionTypes)+len(kn.ObjectMetrics)))
	accountInfos = append(accountInfos, &kn.Creator, &kn.Updater)
	for _, conceptGroup := range kn.ConceptGroups {
		if conceptGroup != nil {
			accountInfos = append(accountInfos, &conceptGroup.Creator, &conceptGroup.Updater)
		}
	}
	for _, objectType := range kn.ObjectTypes {
		if objectType != nil {
			accountInfos = append(accountInfos, &objectType.Creator, &objectType.Updater)
		}
	}
	for _, relationType := range kn.RelationTypes {
		if relationType != nil {
			accountInfos = append(accountInfos, &relationType.Creator, &relationType.Updater)
		}
	}
	for _, actionType := range kn.ActionTypes {
		if actionType != nil {
			accountInfos = append(accountInfos, &actionType.Creator, &actionType.Updater)
		}
	}
	for _, metric := range kn.ObjectMetrics {
		if metric != nil {
			accountInfos = append(accountInfos, &metric.Creator, &metric.Updater)
		}
	}
	return accountInfos
}

func runExportLoaders(ctx context.Context, concurrency int, loaders ...exportLoader) error {
	if len(loaders) == 0 {
		return nil
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(loaders) {
		concurrency = len(loaders)
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan exportLoader)
	firstError := make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(concurrency)
	for range concurrency {
		go func() {
			defer workers.Done()
			for loader := range jobs {
				if workerCtx.Err() != nil {
					return
				}
				if err := loader(workerCtx); err != nil {
					select {
					case firstError <- err:
					default:
					}
					cancel()
					return
				}
			}
		}()
	}

	dispatching := true
	for _, loader := range loaders {
		if workerCtx.Err() != nil {
			break
		}
		select {
		case jobs <- loader:
		case <-workerCtx.Done():
			dispatching = false
		}
		if !dispatching {
			break
		}
	}
	close(jobs)
	workers.Wait()

	select {
	case err := <-firstError:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return exportRequestCanceledError(ctx, err)
		}
		return err
	default:
	}
	if err := ctx.Err(); err != nil {
		return exportRequestCanceledError(ctx, err)
	}
	return nil
}

func exportRequestCanceledError(ctx context.Context, cause error) *httperrors.HTTPError {
	return httperrors.NewHTTPError(ctx, http.StatusRequestTimeout,
		berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(cause.Error())
}

func (kns *knowledgeNetworkService) GetStatByKN(ctx context.Context, kn *interfaces.KN) (*interfaces.Statistics, error) {
	// Get business knowledge networks.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, fmt.Sprintf("查询业务知识网络[%s]信息", kn.KNID))
	defer span.End()

	// A navigation-only network has no network-level view_detail operation.
	// Return only counts of child resources that are actually visible to the
	// caller; capability bindings have no child authorization resource and must
	// not be disclosed through the restricted shell.
	if kn.NavigationOnly {
		if kn.NavigationStatistics != nil {
			span.SetStatus(codes.Ok, "")
			return kn.NavigationStatistics, nil
		}
		visibility, err := kns.resolveKNNavigationVisibility(ctx, []string{kn.KNID}, kn.Branch)
		if err != nil {
			return nil, err
		}
		span.SetStatus(codes.Ok, "")
		return navigationStatistics(visibility), nil
	}

	// Get counts of object, relation, and action types in the business knowledge network.
	otCnt, err := kns.ota.GetObjectTypesTotal(ctx, interfaces.ObjectTypesQueryParams{
		KNID:   kn.KNID,
		Branch: kn.Branch,
	})
	if err != nil {
		logger.Errorf("GetObjectTypesTotal in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetObjectTypesTotal in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetObjectTypesTotalFailed).WithErrorDetails(err.Error())
	}

	// Relation type count.
	rtCnt, err := kns.rta.GetRelationTypesTotal(ctx, interfaces.RelationTypesQueryParams{
		KNID:   kn.KNID,
		Branch: kn.Branch,
	})
	if err != nil {
		logger.Errorf("GetRelationTypesTotal in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetRelationTypesTotal in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed).WithErrorDetails(err.Error())
	}

	// Action type count, without the recognition actions of event classes: the action type list
	// leaves them out, and the event classes are counted on their own.
	atCnt, err := kns.ata.GetActionTypesTotal(ctx, interfaces.ActionTypesQueryParams{
		KNID:                 kn.KNID,
		Branch:               kn.Branch,
		ExcludeOperationKind: interfaces.ActionOperationEvent,
	})
	if err != nil {
		logger.Errorf("GetActionTypesTotal in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetActionTypesTotal in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed).WithErrorDetails(err.Error())
	}

	// Concept group count.
	cgCnt, err := kns.cga.GetConceptGroupsTotal(ctx, interfaces.ConceptGroupsQueryParams{
		KNID:   kn.KNID,
		Branch: kn.Branch,
	})
	if err != nil {
		logger.Errorf("GetConceptGroupsTotal in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetConceptGroupsTotal in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetRelationTypesTotalFailed).WithErrorDetails(err.Error())
	}

	// Risk type count.
	riskTypeCnt, err := kns.riskTypeA.GetRiskTypesTotal(ctx, interfaces.RiskTypesQueryParams{
		KNID:   kn.KNID,
		Branch: kn.Branch,
	})
	if err != nil {
		logger.Errorf("GetRiskTypesTotal in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetRiskTypesTotal in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetRiskTypesTotalFailed).WithErrorDetails(err.Error())
	}

	// Count V1 metric identities, not immutable versions.
	metricsCnt := 0
	if logics.OMA != nil {
		metricIDs, metricErr := logics.OMA.ListObjectMetricIDs(ctx, interfaces.ObjectMetricListQueryV1{
			KNID: kn.KNID, Branch: kn.Branch,
		})
		var hidden *httperrors.HTTPError
		if errors.As(metricErr, &hidden) && hidden.HTTPCode == http.StatusNotFound {
			metricIDs = nil // The enterprise capability is not entitled.
		} else if metricErr != nil {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_GetMetricsTotalFailed).WithErrorDetails(metricErr.Error())
		}
		metricsCnt = len(metricIDs)
	}

	// Capability binding counts. One grouped query covers every stored type; the service also
	// splits function bindings into functions and APIs, which needs the owning box's kind.
	var capabilityTotals map[string]int
	if kns.cbs != nil {
		capabilityTotals, err = kns.cbs.GetCapabilityTotalsByType(ctx, kn.KNID, kn.Branch)
	}
	if err != nil {
		logger.Errorf("GetBindingsTotalByType in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("GetBindingsTotalByType in knowledge network[%s], error: %v", kn.KNID, err))
		span.End()

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_CapabilityBinding_InternalError_GetBindingsTotalFailed).WithErrorDetails(err.Error())
	}

	statistics := &interfaces.Statistics{
		CgTotal:        cgCnt,
		OtTotal:        otCnt,
		RtTotal:        rtCnt,
		AtTotal:        atCnt,
		RiskTypeTotal:  riskTypeCnt,
		MetricsTotal:   metricsCnt,
		SkillsTotal:    capabilityTotals[interfaces.CAPABILITY_TYPE_SKILL],
		FunctionsTotal: capabilityTotals[interfaces.CAPABILITY_TYPE_FUNCTION],
		APIsTotal:      capabilityTotals[interfaces.CAPABILITY_TYPE_API],
		MCPToolsTotal:  capabilityTotals[interfaces.CAPABILITY_TYPE_MCP_TOOL],
	}

	// Event classes are object types too; the workspace lists them on a page of their own.
	eventClassCnt, err := kns.ota.GetObjectTypesTotal(ctx, interfaces.ObjectTypesQueryParams{
		KNID:   kn.KNID,
		Branch: kn.Branch,
		Kind:   interfaces.ObjectTypeKindEvent,
	})
	if err != nil {
		logger.Errorf("Count the event classes in knowledge network[%s] error: %s", kn.KNID, err.Error())
		span.SetStatus(codes.Error, fmt.Sprintf("Count the event classes in knowledge network[%s], error: %v", kn.KNID, err))

		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_GetObjectTypesTotalFailed).WithErrorDetails(err.Error())
	}
	statistics.EventClassesTotal = &eventClassCnt

	span.SetStatus(codes.Ok, "")
	return statistics, nil
}

// Update business knowledge networks.
func (kns *knowledgeNetworkService) UpdateKN(ctx context.Context, tx *sql.Tx, kn *interfaces.KN, strictMode bool) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Update knowledge network")
	defer span.End()

	// Check whether the user ID can create business knowledge networks through policy evaluation.
	err := kns.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.RESOURCE_TYPE_KN,
		ID:   kn.KNID,
	}, []string{interfaces.OPERATION_TYPE_MODIFY})
	if err != nil {
		return err
	}

	if strictMode {
		if err := kns.ValidateKN(ctx, kn, strictMode, interfaces.ImportMode_Overwrite); err != nil {
			return err
		}
	}

	accountInfo := interfaces.AccountInfo{}
	if ctx.Value(interfaces.ACCOUNT_INFO_KEY) != nil {
		accountInfo = ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	}
	kn.Updater = accountInfo

	currentTime := time.Now().UnixMilli() // Business knowledge network update_time uses an integer type.
	kn.UpdateTime = currentTime

	bknNetwork := logics.ToBKNNetWork(kn)
	kn.BKNRawContent = bknsdk.SerializeBknNetwork(bknNetwork)

	if tx == nil {
		// 0. Begin the transaction.
		tx, err = kns.db.Begin()
		if err != nil {
			otellog.LogError(ctx, "Begin transaction error", err)
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError_BeginTransactionFailed).
				WithErrorDetails(err.Error())
		}
		if kn.KeepSkillContent {
			err = logics.GuardNetworkMetadataWrite(ctx, tx, kn.KNID, kn.Branch)
		} else {
			err = logics.GuardDefinitionWrite(ctx, tx, kn.KNID, kn.Branch, true)
		}
		if err != nil {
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
					otellog.LogError(ctx, "UpdateKN Transaction Commit Failed", err)
					return
				}
				otellog.LogDebug(ctx, fmt.Sprintf("UpdateKN Transaction Commit Success: %s", kn.KNName))
			default:
				rollbackErr := tx.Rollback()
				if rollbackErr != nil {
					otellog.LogError(ctx, "UpdateKN Transaction Rollback Error", rollbackErr)
				}
			}
		}()
	}

	// Update model information.
	err = kns.kna.UpdateKN(ctx, tx, kn)
	if errors.Is(err, common.ErrRowNotFound) {
		span.SetStatus(codes.Error, "Knowledge network not found on the branch")
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
	}
	if err != nil {
		logger.Errorf("UpdateKN error: %s", err.Error())
		span.SetStatus(codes.Error, "修改业务知识网络失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).
			WithErrorDetails(err.Error())
	}

	kns.keepCreationInfo(ctx, kn)
	err = kns.InsertDatasetData(ctx, kn)
	if err != nil {
		logger.Errorf("InsertDatasetData error: %s", err.Error())
		span.SetStatus(codes.Error, "业务知识网络概念索引写入失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_InsertOpenSearchDataFailed).
			WithErrorDetails(err.Error())
	}
	kns.rewriteOtherBranchDocuments(ctx, kn)

	// Call the resource name update API.
	if kn.IfNameModify {
		err = kns.ps.UpdateResource(ctx, interfaces.PermissionResource{
			ID:   kn.KNID,
			Type: interfaces.RESOURCE_TYPE_KN,
			Name: kn.KNName,
		})
		if err != nil {
			return err
		}
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (kns *knowledgeNetworkService) DeleteKN(ctx context.Context, kn *interfaces.KN) (err error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "Delete knowledge network")
	defer span.End()

	// Deleting a network removes it on every branch. The request names main, or, for a network
	// whose main row is already gone, a branch it still has.
	branches, err := kns.kna.ListKNBranches(ctx, kn.KNID)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	if len(branches) == 0 {
		branches = []string{kn.Branch}
	}
	if kn.Branch != interfaces.MAIN_BRANCH && slices.Contains(branches, interfaces.MAIN_BRANCH) {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("only the main branch can be deleted")
	}

	// Check whether the user ID can delete business knowledge networks.
	err = kns.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.RESOURCE_TYPE_KN,
		ID:   kn.KNID,
	}, []string{interfaces.OPERATION_TYPE_DELETE})
	if err != nil {
		return err
	}

	proxyPlan, err := kns.prepareProxyDelete(ctx, kn.KNID, kn.Branch)
	if err != nil {
		return err
	}
	defer kns.releaseProxyLock(context.WithoutCancel(ctx), proxyPlan)
	ctx, stopProxyLockHeartbeat := kns.keepProxyLockAlive(ctx, proxyPlan)
	defer func() {
		if heartbeatErr := stopProxyLockHeartbeat(); heartbeatErr != nil {
			err = heartbeatErr
		}
	}()

	// Revoke proxy-derived grants before generic child authorization. Once the
	// proxy is archived it can no longer recreate grants while deletion runs.
	if err = kns.revokeProxyDelete(ctx, proxyPlan); err != nil {
		return err
	}

	// Safe cleanup is external to the BKN database transaction. Complete it
	// while the network and its own delete permission still exist so a failed
	// request can be retried through the normal DELETE endpoint.
	if err = kns.cleanupKNChildAuthorization(ctx, kn.KNID, branches...); err != nil {
		return err
	}

	// 0. Begin the transaction.
	tx, err := kns.db.BeginTx(ctx, nil)
	if err != nil {
		otellog.LogError(ctx, "Begin transaction error", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError_BeginTransactionFailed).
			WithErrorDetails(err.Error())
	}

	defer func() { _ = tx.Rollback() }()

	// Events and schedules belong to the network as a whole.
	if logics.KECA != nil {
		if err := logics.KECA.DeleteKnEvents(ctx, tx, kn.KNID); err != nil {
			return err
		}
	}
	if logics.ASA != nil {
		if err := logics.ASA.DeleteSchedulesByKnID(ctx, tx, kn.KNID); err != nil {
			logger.Errorf("DeleteSchedulesByKnID error: %s", err.Error())
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
		}
	}
	// So do its version state, versions and version events.
	if logics.KNVA != nil {
		if err := logics.KNVA.DeleteNetwork(ctx, tx, kn.KNID); err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
		}
	}

	for _, branch := range branches {
		if err = kns.deleteKNBranch(ctx, tx, kn.KNID, branch); err != nil {
			span.SetStatus(codes.Error, "delete knowledge network branch failed")
			return err
		}
	}

	if err = tx.Commit(); err != nil {
		otellog.LogError(ctx, "DeleteKN Transaction Commit Failed", err)
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}

	// The network's own permission is intentionally the final external cleanup.
	// Archive the durable mapping only after Safe confirms that the old parent
	// policy is gone, making the same kn_id safe to create or import again.
	if proxyPlan == nil {
		err = kns.ps.DeleteResources(ctx, interfaces.RESOURCE_TYPE_KN, []string{kn.KNID})
	} else {
		err = kns.finalizeProxyAuthorizationDelete(ctx, proxyPlan)
	}
	if err != nil {
		logger.Errorf("Finalize knowledge network authorization deletion error: %s", err.Error())
		span.SetStatus(codes.Error, "删除业务知识网络资源策略失败")
		return err
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// deleteKNBranch deletes one branch of a network in the caller's transaction: its definitions,
// capability bindings, network concept document and network row.
func (kns *knowledgeNetworkService) deleteKNBranch(ctx context.Context, tx *sql.Tx, knID, branch string) error {
	// Delete versioned object metrics in the same transaction as the network.
	if archive, ok := logics.OMA.(interfaces.ObjectMetricArchiveAccessV1); ok {
		if err := archive.DeleteObjectMetricArchive(ctx, tx, knID, branch); err != nil {
			return err
		}
	}

	// Delete all action types before the object types they can reference.
	var err error
	if kns.ats != nil {
		err = kns.ats.DeleteActionTypesByKnID(ctx, tx, knID, branch)
	} else if kns.ata != nil {
		var ids []string
		ids, err = kns.ata.GetActionTypeIDsByKnID(ctx, knID, branch)
		if err == nil {
			_, err = kns.ata.DeleteActionTypesByKnID(ctx, tx, knID, branch)
		}
		if err == nil {
			permission.TrackKNChildAuthorizationCleanup(ctx, interfaces.RESOURCE_TYPE_ACTION_TYPE, knID, branch, ids)
		} else {
			err = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_ActionType_InternalError).WithErrorDetails(err.Error())
		}
	}
	if err != nil {
		logger.Errorf("DeleteActionTypesByKnID error: %s", err.Error())
		return err
	}

	// Delete all relation types before their endpoint object types.
	err = kns.rts.DeleteRelationTypesByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteRelationTypesByKnID error: %s", err.Error())
		return err
	}

	// Delete all risk types under the business knowledge network.
	err = kns.riskTypeS.DeleteRiskTypesByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteRiskTypesByKnID error: %s", err.Error())
		return err
	}

	// Delete all concept groups under the business knowledge network.
	err = kns.cgs.DeleteConceptGroupsByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteConceptGroupsByKnID error: %s", err.Error())
		return err
	}

	// Object types are depended on by metrics, actions, relations, risks and
	// concept-group bindings, so delete them after those definitions.
	err = kns.ots.DeleteObjectTypesByKnID(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteObjectTypesByKnID error: %s", err.Error())
		return err
	}

	// Value types are referenced by object properties and are therefore the
	// last internal definitions removed.
	if err = kns.vts.DeleteValueTypesByKnID(ctx, tx, knID, branch); err != nil {
		logger.Errorf("DeleteValueTypesByKnID error: %s", err.Error())
		return err
	}

	// Delete the capability bindings of the business knowledge network. A knowledge network ID
	// can be supplied by the caller, so leaving the rows behind would let a network recreated
	// under the same ID inherit Skills and functions its owner never mounted.
	if kns.cbs != nil {
		err = kns.cbs.DeleteCapabilitiesByKnID(ctx, tx, knID, branch)
	} else if kns.cba != nil {
		_, err = kns.cba.DeleteBindingsByKnID(ctx, tx, knID, branch)
		if err != nil {
			err = httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_CapabilityBinding_InternalError_DeleteBindingsFailed).WithErrorDetails(err.Error())
		}
	}
	if err != nil {
		logger.Errorf("DeleteCapabilitiesByKnID error: %s", err.Error())
		return err
	}

	docid := interfaces.GenerateConceptDocuemtnID(knID,
		interfaces.MODULE_TYPE_KN, knID, branch)
	err = kns.vbs.DeleteConceptDatasetDocumentByID(ctx, docid)
	if err != nil {
		logger.Errorf("DeleteDatasetDocumentByID error: %s", err.Error())
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}

	// Delete all concepts of this branch by query condition.
	filterCondition := map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{"field": "kn_id", "operation": "==", "value": knID, "value_from": "const"},
			{"field": "branch", "operation": "==", "value": branch, "value_from": "const"},
		},
	}
	err = kns.vbs.DeleteConceptDatasetDocumentsByQuery(ctx, filterCondition)
	if err != nil {
		logger.Errorf("DeleteDatasetDocumentsByQuery error: %s", err.Error())
		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).
			WithErrorDetails(err.Error())
	}

	// Delete the network row only after every internal definition, binding and
	// external search document has been cleaned successfully.
	rowsAffect, err := kns.kna.DeleteKN(ctx, tx, knID, branch)
	if err != nil {
		logger.Errorf("DeleteKN error: %s", err.Error())

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	logger.Infof("DeleteKN: Rows affected is %v, request delete KNID is %s, branch %s!", rowsAffect, knID, branch)
	if rowsAffect != 1 {
		otellog.LogWarn(ctx, fmt.Sprintf("Delete kns number %v not equal 1!", rowsAffect))
	}
	return nil
}

var knChildAuthorizationCleanupOrder = []string{
	interfaces.RESOURCE_TYPE_METRIC,
	interfaces.RESOURCE_TYPE_ACTION_TYPE,
	interfaces.RESOURCE_TYPE_RELATION_TYPE,
	interfaces.RESOURCE_TYPE_RISK_TYPE,
	interfaces.RESOURCE_TYPE_CONCEPT_GROUP,
	interfaces.RESOURCE_TYPE_OBJECT_TYPE,
}

func (kns *knowledgeNetworkService) cleanupKNChildAuthorization(ctx context.Context, knID string, branches ...string) error {
	candidates := []interfaces.KNChildResourceCandidate{}
	for _, branch := range branches {
		onBranch, err := kns.kna.ListKNChildResourceCandidates(ctx, []string{knID}, branch)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
		}
		candidates = append(candidates, onBranch...)
	}

	childIDsByType := make(map[string][]string, len(knChildAuthorizationCleanupOrder))
	for _, candidate := range candidates {
		if candidate.KNID != knID || candidate.ResourceID == "" {
			continue
		}
		childIDsByType[candidate.Type] = append(childIDsByType[candidate.Type], candidate.ResourceID)
	}
	for _, resourceType := range knChildAuthorizationCleanupOrder {
		childIDs := childIDsByType[resourceType]
		sort.Strings(childIDs)
		childIDs = compactSortedStrings(childIDs)
		if err := permission.CleanupKNChildAuthorization(
			ctx, kns.ps, resourceType, knID, childIDs); err != nil {
			return err
		}
	}
	return nil
}

func compactSortedStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	result := values[:1]
	for _, value := range values[1:] {
		if value != result[len(result)-1] {
			result = append(result, value)
		}
	}
	return result
}

// Update knowledge network details.
func (kns *knowledgeNetworkService) UpdateKNDetail(ctx context.Context, knID string, branch string, detail string) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "UpdateKNDetail")
	defer span.End()

	// Update knowledge network details.
	err := kns.kna.UpdateKNDetail(ctx, nil, knID, branch, detail)
	if err != nil {
		logger.Errorf("UpdateKNDetail error: %s", err.Error())
		span.SetStatus(codes.Error, "修改知识网络详情失败")

		return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).
			WithErrorDetails(err.Error())
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (kns *knowledgeNetworkService) handleKNImportMode(ctx context.Context, mode string,
	kn *interfaces.KN) (isCreate bool, isUpdate bool, err error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "knowledge network import mode logic")
	defer span.End()

	isCreate = false
	isUpdate = false

	// Validate import mode for a single knowledge network.
	idExist := false
	_, idExist, err = kns.CheckKNExistByID(ctx, kn.KNID, kn.Branch)
	if err != nil {
		return false, false, err
	}

	// Validate conflicts between the request and existing model names.
	existID, nameExist, err := kns.CheckKNExistByName(ctx, kn.KNName, kn.Branch)
	if err != nil {
		return false, false, err
	}

	// Handle mode: ignore removes it from results, overwrite updates it, and normal returns an error.
	if idExist || nameExist {
		switch mode {
		case interfaces.ImportMode_Normal:
			if idExist {
				errDetails := fmt.Sprintf("The knowledge network with id [%s] already exists!", kn.KNID)
				logger.Error(errDetails)
				span.SetStatus(codes.Error, errDetails)
				return false, false, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_KnowledgeNetwork_KNIDExisted).
					WithErrorDetails(errDetails)
			}

			if nameExist {
				errDetails := fmt.Sprintf("knowledge network name '%s' already exists", kn.KNName)
				logger.Error(errDetails)
				span.SetStatus(codes.Error, errDetails)
				return false, false, httperrors.NewHTTPError(ctx, http.StatusForbidden,
					berrors.BknBackend_KnowledgeNetwork_KNNameExisted).
					WithErrorDetails(errDetails)
			}

		case interfaces.ImportMode_Ignore:
			// A name owned by another ID is not the same network. Silently redirecting
			// would let callers mutate that network's capability bindings after this no-op.
			if nameExist && existID != kn.KNID {
				errDetails := fmt.Sprintf("KN ID '%s' and name '%s' identify different knowledge networks; the existing name belongs to '%s'",
					kn.KNID, kn.KNName, existID)
				logger.Error(errDetails)
				span.SetStatus(codes.Error, errDetails)
				return false, false, httperrors.NewHTTPError(ctx, http.StatusForbidden,
					berrors.BknBackend_KnowledgeNetwork_KNNameExisted).
					WithErrorDetails(errDetails)
			}
			// Skip the existing network without creating or updating it.
			return false, false, nil
		case interfaces.ImportMode_Overwrite:
			if idExist && nameExist {
				// Return an error when both ID and name exist but the named view has a different ID.
				if existID != kn.KNID {
					errDetails := fmt.Sprintf("KN ID '%s' and name '%s' already exist, but the exist knowledge network id is '%s'",
						kn.KNID, kn.KNName, existID)
					logger.Error(errDetails)
					span.SetStatus(codes.Error, errDetails)
					return false, false, httperrors.NewHTTPError(ctx, http.StatusForbidden,
						berrors.BknBackend_KnowledgeNetwork_KNNameExisted).
						WithErrorDetails(errDetails)
				} else {
					// Overwrite when ID, name, and metric name exist and the named model ID matches the current model ID.
					isUpdate = true
					return isCreate, isUpdate, nil
				}
			}

			// Overwrite when the ID exists and the name does not.
			if idExist && !nameExist {
				isUpdate = true
				return isCreate, isUpdate, nil
			}

			// Return an error when the ID does not exist but the name exists.
			if !idExist && nameExist {
				errDetails := fmt.Sprintf("KN ID '%s' does not exist, but name '%s' already exists",
					kn.KNID, kn.KNName)
				logger.Error(errDetails)
				span.SetStatus(codes.Error, errDetails)
				return false, false, httperrors.NewHTTPError(ctx, http.StatusForbidden,
					berrors.BknBackend_KnowledgeNetwork_KNNameExisted).
					WithErrorDetails(errDetails)
			}

			// Create when ID, name, and metric name do not exist.
			// if !idExist && !nameExist {}
		}
	}

	// Default behavior is creation.
	isCreate = true
	return isCreate, isUpdate, nil
}

// rewriteOtherBranchDocuments writes the network's concept document again on every branch other
// than kn.Branch. An update writes the basic information to every branch, since it belongs to the
// network, but only the requested branch's document was written with it; the concept syncer leaves
// versioned networks alone, so the documents of main and the versions would keep the old name. A
// document takes the basic information from kn and the rest from its own branch's row. A branch
// whose basic information already matched is skipped, so a save does not embed every branch again.
// The documents are embedded in one request, since this runs under the network lock and a network
// gains a branch with every published version (#3104). Failures are only logged: the update stands,
// and the index can be rebuilt (#3096).
func (kns *knowledgeNetworkService) rewriteOtherBranchDocuments(ctx context.Context, kn *interfaces.KN) {
	branches, err := kns.kna.ListKNBranches(ctx, kn.KNID)
	if err != nil {
		otellog.LogError(ctx, "List the branches whose network concept document to rewrite failed", err)
		return
	}
	docs := make([]*interfaces.KN, 0, len(branches))
	for _, branch := range branches {
		if branch == kn.Branch {
			continue
		}
		row, err := kns.kna.GetKNByID(ctx, kn.KNID, branch)
		if err != nil {
			otellog.LogError(ctx, fmt.Sprintf("Read the network row on %s failed", branch), err)
			continue
		}
		if row == nil || sameBasicInfo(row, kn) {
			continue
		}
		row.KNName, row.Tags, row.Comment, row.Icon, row.Color = kn.KNName, kn.Tags, kn.Comment, kn.Icon, kn.Color
		row.Updater, row.UpdateTime = kn.Updater, kn.UpdateTime
		docs = append(docs, networkDocument(row))
	}
	if len(docs) == 0 {
		return
	}
	if err := kns.embedNetworkDocuments(ctx, docs); err != nil {
		otellog.LogError(ctx, "Embed the network concept documents of the other branches failed", err)
		return
	}
	for _, doc := range docs {
		if err := kns.writeNetworkDocument(ctx, doc); err != nil {
			otellog.LogError(ctx, fmt.Sprintf("Rewrite the network concept document on %s failed", doc.Branch), err)
		}
	}
}

// keepCreationInfo gives kn the creator and create time stored on its branch. An update does not
// change them and its request does not carry them, so the branch's concept document, built from
// the request, would otherwise lose them (#3433). The other branches' documents are built from
// their stored rows and keep them already.
func (kns *knowledgeNetworkService) keepCreationInfo(ctx context.Context, kn *interfaces.KN) {
	row, err := kns.kna.GetKNByID(ctx, kn.KNID, kn.Branch)
	if err != nil {
		otellog.LogError(ctx, fmt.Sprintf("Read the creation info of the network on %s failed", kn.Branch), err)
		return
	}
	if row != nil {
		kn.Creator, kn.CreateTime = row.Creator, row.CreateTime
	}
}

// sameBasicInfo reports whether row already has the basic information of kn that the network's
// concept document carries.
func sameBasicInfo(row, kn *interfaces.KN) bool {
	return row.KNName == kn.KNName && slices.Equal(row.Tags, kn.Tags) && row.Comment == kn.Comment &&
		row.Icon == kn.Icon && row.Color == kn.Color
}

func (kns *knowledgeNetworkService) InsertDatasetData(ctx context.Context, origKN *interfaces.KN) error {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "业务知识网络概念索引写入")
	defer span.End()

	kn := networkDocument(origKN)
	if err := kns.embedNetworkDocuments(ctx, []*interfaces.KN{kn}); err != nil {
		span.SetStatus(codes.Error, "获取业务知识网络向量失败")
		return err
	}
	if err := kns.writeNetworkDocument(ctx, kn); err != nil {
		span.SetStatus(codes.Error, "业务知识网络概念索引写入失败")
		return err
	}
	return nil
}

// networkDocument returns the fields of origKN that the network's concept document carries.
func networkDocument(origKN *interfaces.KN) *interfaces.KN {
	return &interfaces.KN{
		KNID:   origKN.KNID,
		KNName: origKN.KNName,
		CommonInfo: interfaces.CommonInfo{
			Tags:          origKN.Tags,
			Comment:       origKN.Comment,
			Icon:          origKN.Icon,
			Color:         origKN.Color,
			BKNRawContent: origKN.BKNRawContent,
		},
		Branch:     origKN.Branch,
		Creator:    origKN.Creator,
		CreateTime: origKN.CreateTime,
		Updater:    origKN.Updater,
		UpdateTime: origKN.UpdateTime,
		ModuleType: interfaces.MODULE_TYPE_KN,
	}
}

// embedNetworkDocuments sets the vector of each document from its own text, in one request to the
// default model. It does nothing when the default small model is disabled.
func (kns *knowledgeNetworkService) embedNetworkDocuments(ctx context.Context, docs []*interfaces.KN) error {
	if !kns.appSetting.ServerSetting.DefaultSmallModelEnabled {
		return nil
	}
	words := make([]string, 0, len(docs))
	for _, kn := range docs {
		parts := []string{kn.KNName}
		parts = append(parts, kn.Tags...)
		parts = append(parts, kn.Comment, kn.BKNRawContent)
		words = append(words, strings.Join(parts, "\n"))
	}

	defaultModel, err := kns.mfs.GetDefaultModel(ctx)
	if err != nil {
		logger.Errorf("GetDefaultModel error: %s", err.Error())
		return err
	}
	vectors, err := kns.mfs.GetVector(ctx, defaultModel, words)
	if err != nil {
		logger.Errorf("GetVector error: %s", err.Error())
		return err
	}
	if len(vectors) != len(docs) {
		return fmt.Errorf("GetVector error: expect vectors num is [%d], actual vectors num is [%d]",
			len(docs), len(vectors))
	}
	for i, kn := range docs {
		kn.Vector = vectors[i].Vector
	}
	return nil
}

// writeNetworkDocument writes kn as the network's concept document of its branch.
func (kns *knowledgeNetworkService) writeNetworkDocument(ctx context.Context, kn *interfaces.KN) error {
	docid := interfaces.GenerateConceptDocuemtnID(kn.KNID, interfaces.MODULE_TYPE_KN, kn.KNID, kn.Branch)
	document, err := vega_backend.NewDatasetDocument(docid, kn)
	if err != nil {
		return err
	}
	err = kns.vbs.WriteConceptDatasetDocuments(ctx, []interfaces.DatasetDocument{document})
	if err != nil {
		logger.Errorf("WriteDatasetDocument error: %s", err.Error())
		return err
	}
	return nil
}

// Intermediate state for batched queries.
type batchQueryState struct {
	visited   map[string]bool
	batchSize int
}

// Get paths by source object type, direction, and length.
func (kns *knowledgeNetworkService) GetRelationTypePaths(ctx context.Context,
	query interfaces.RelationTypePathsBaseOnSource) ([]interfaces.RelationTypePath, error) {
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "GetRelationTypePaths")
	defer span.End()

	// This endpoint returns the object/relation topology reachable from the
	// source object type. A caller with view_detail on the network searches the
	// whole model. A visible child must not open the full graph, so any other
	// caller searches only the part its child grants cover, as if nothing else
	// were in the network (#1553): path nodes carry object type definitions, so
	// each needs view_detail on its object type, and relation types follow the
	// relation type read rule (#1562). A caller without view_detail on the
	// source object type is refused as before.
	var scope *relationPathScope
	if err := kns.ps.CheckPermission(ctx, interfaces.PermissionResource{
		Type: interfaces.RESOURCE_TYPE_KN,
		ID:   query.KNID,
	}, []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}); err != nil {
		if !isForbidden(err) {
			return nil, err
		}
		if scope, err = kns.resolveRelationPathScope(ctx, query, err); err != nil {
			return nil, err
		}
	}

	// 1. Get the source object type.

	allPaths := []interfaces.RelationTypePath{}

	// Search paths with BFS.
	queue := []interfaces.RelationTypePath{
		{
			ObjectTypes: []interfaces.ObjectTypeWithKeyField{
				{
					OTID: query.SourceObjecTypeId,
				},
			},
			Length: 0,
		},
	}

	// Initialize state.
	state := &batchQueryState{
		visited: map[string]bool{}, // Prevent cyclic paths
		// objectTypeCache: map[string]interfaces.ObjectType{},
		batchSize: 50, // Number of nodes queried per batch
	}
	for len(queue) > 0 {
		currentLevelSize := len(queue)
		var nextLevelNodes []string
		currentLevelPaths := make([]interfaces.RelationTypePath, 0, currentLevelSize)

		// Process all paths at the current depth.
		for i := 0; i < currentLevelSize; i++ {
			currentPath := queue[i]
			currentNode := currentPath.ObjectTypes[len(currentPath.ObjectTypes)-1]
			// Retrieve current node information on demand.
			if currentNode.OTName == "" {
				// This function returns an object type not found error when currentNode.OTID does not exist.
				objectType, err := kns.ots.GetObjectTypeByID(ctx, nil, query.KNID, query.Branch, currentNode.OTID)
				if err != nil {
					otellog.LogError(ctx, "Get source object type failed", err)
					return nil, err
				}
				currentNode = interfaces.ObjectTypeWithKeyField{
					OTID:            objectType.OTID,
					OTName:          objectType.OTName,
					DataSource:      objectType.DataSource,
					DataProperties:  objectType.DataProperties,
					LogicProperties: objectType.LogicProperties,
					PrimaryKeys:     objectType.PrimaryKeys,
					DisplayKey:      objectType.DisplayKey,
					IncrementalKey:  objectType.IncrementalKey,
				}
				currentPath.ObjectTypes[len(currentPath.ObjectTypes)-1] = currentNode
			}

			// Save the path when maximum depth is reached.
			if currentPath.Length >= query.PathLength {
				allPaths = append(allPaths, currentPath)
				continue
			}

			// Collect node IDs whose neighbors must be queried.
			nextLevelNodes = append(nextLevelNodes, currentNode.OTID)
			currentLevelPaths = append(currentLevelPaths, currentPath)
		}

		// Query next-level neighbors in batches.
		if len(nextLevelNodes) > 0 {
			neighborPathsMap, err := kns.getNeighborsBatch(ctx, nextLevelNodes, query, state)
			if err != nil {
				otellog.LogError(ctx, "Get neighbor paths failed", err)
				return nil, err
			}
			if scope != nil {
				neighborPathsMap = scope.keep(neighborPathsMap)
			}

			// Extend every path at the current depth.
			for i, currentPath := range currentLevelPaths {

				currentNodeID := nextLevelNodes[i]
				neighborPaths := neighborPathsMap[currentNodeID]

				// Save the current path when no neighbor exists.
				if len(neighborPaths) == 0 {
					allPaths = append(allPaths, currentPath)
					continue
				}

				// Create a new path for each neighbor. Reset incomplete paths from the current source.
				for _, neighbor := range neighborPaths {
					// Build a path key to detect cycles.
					// In this one-hop path, the second object type is the target.
					pathKey := buildPathKey(currentPath, neighbor)
					if state.visited[pathKey] {
						continue // Skip an already visited path.
					}
					state.visited[pathKey] = true

					newPath := interfaces.RelationTypePath{
						ObjectTypes: make([]interfaces.ObjectTypeWithKeyField, len(currentPath.ObjectTypes)),
						TypeEdges:   make([]interfaces.TypeEdge, len(currentPath.TypeEdges)),
						Length:      currentPath.Length + 1,
					}
					copy(newPath.ObjectTypes, currentPath.ObjectTypes)
					copy(newPath.TypeEdges, currentPath.TypeEdges)
					newPath.ObjectTypes = append(newPath.ObjectTypes, neighbor.ObjectTypes[1])
					newPath.TypeEdges = append(newPath.TypeEdges, neighbor.TypeEdges...)

					queue = append(queue, newPath)
				}
			}
		}
		// Remove processed paths at the current depth.
		if currentLevelSize > 0 {
			queue = queue[currentLevelSize:]
		}
	}
	// Add remaining queued paths when the limit is not reached.
	for i := 0; i < len(queue); i++ {
		allPaths = append(allPaths, queue[i])
	}

	span.SetStatus(codes.Ok, "")
	return allPaths, nil
}

// Query neighboring nodes in batches as the core optimization.
func (kns *knowledgeNetworkService) getNeighborsBatch(ctx context.Context, objectClassIDs []string,
	query interfaces.RelationTypePathsBaseOnSource, state *batchQueryState) (map[string][]interfaces.RelationTypePath, error) {

	if len(objectClassIDs) == 0 {
		return nil, nil
	}

	// Process in batches to avoid too many SQL parameters.
	batchSize := state.batchSize
	neighborPathsMap := map[string][]interfaces.RelationTypePath{}

	for start := 0; start < len(objectClassIDs); start += batchSize {
		// Traverse neighbor paths of the current node.
		end := start + batchSize
		if end > len(objectClassIDs) {
			end = len(objectClassIDs)
		}

		batchIDs := objectClassIDs[start:end]
		batchNeighborPathsMap, err := kns.kna.GetNeighborPathsBatch(ctx, batchIDs, query)
		if err != nil {
			return nil, err
		}

		// Merge results.
		for k, v := range batchNeighborPathsMap {
			neighborPathsMap[k] = append(neighborPathsMap[k], v...)
		}
	}

	return neighborPathsMap, nil
}

// Build a path key for cycle detection.
func buildPathKey(path interfaces.RelationTypePath, neighborPath interfaces.RelationTypePath) string {

	key := ""
	for i := 1; i < len(path.ObjectTypes); i++ {
		key += fmt.Sprintf("%s:%s->%s", path.TypeEdges[i-1].RelationTypeId, path.ObjectTypes[i-1].OTID, path.ObjectTypes[i].OTID)
	}
	key += fmt.Sprintf("%s:%s->%s",
		neighborPath.TypeEdges[0].RelationTypeId, neighborPath.ObjectTypes[0].OTID, neighborPath.ObjectTypes[1].OTID)
	return key
}

// Get business knowledge network resource list.
func (kns *knowledgeNetworkService) ListKnSrcs(ctx context.Context,
	parameter interfaces.KNsQueryParams) ([]interfaces.PermissionResource, int, error) {

	listCtx, listSpan := oteltrace.StartNamedInternalSpan(ctx, "查询业务知识网络实例列表")
	defer listSpan.End()

	// Get all business knowledge networks without pagination.
	knList, err := kns.kna.ListKnSrcs(listCtx, parameter)
	emptyResources := []interfaces.PermissionResource{}
	if err != nil {
		logger.Errorf("ListSimpleKns error: %s", err.Error())
		listSpan.SetStatus(codes.Error, "List simple knowledge networks error")
		listSpan.End()
		return emptyResources, 0, httperrors.NewHTTPError(listCtx, http.StatusInternalServerError,
			berrors.BknBackend_KnowledgeNetwork_InternalError).WithErrorDetails(err.Error())
	}
	if len(knList) == 0 {
		return emptyResources, 0, nil
	}

	// Filter objects by view permission. The filtered length is the total, so no separate total query is needed.
	// Process resource IDs.
	resMids := make([]string, 0)
	for _, m := range knList {
		resMids = append(resMids, m.ID)
	}
	// Validate permission-management operations.
	matchResoucesMap, err := kns.ps.FilterVisibleResources(ctx, interfaces.RESOURCE_TYPE_KN, resMids,
		[]string{interfaces.OPERATION_TYPE_VIEW_DETAIL})
	if err != nil {
		return emptyResources, 0, err
	}

	// Traverse objects.
	results := make([]interfaces.PermissionResource, 0)
	for _, knSrc := range knList {
		if _, exist := matchResoucesMap[knSrc.ID]; exist {
			results = append(results, knSrc)
		}
	}

	// Return all entries when limit is -1.
	if parameter.Limit == -1 {
		return results, len(results), nil
	}

	// Paginate results.
	// Check whether the start offset is out of range.
	if parameter.Offset < 0 || parameter.Offset >= len(results) {
		return nil, len(results), nil
	}
	// Calculate the end offset.
	end := parameter.Offset + parameter.Limit
	if end > len(results) {
		end = len(results)
	}

	listSpan.SetStatus(codes.Ok, "")
	return results[parameter.Offset:end], len(results), nil
}
