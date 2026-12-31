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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	libCommon "github.com/openbkn-ai/bkn-foundry/comm-go/common"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/middleware"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/bkntrace"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/auth"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/concept_group"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/knowledge_network"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_data_stats"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/relation_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/risk_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/value_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/version"
)

type RestHandler interface {
	// RegisterPublic mounts every route the handler serves.
	RegisterPublic(engine *gin.Engine)
	// RegisterCommunity mounts the routes served below Professional: those of
	// RegisterPublic other than the action-type, capability and version
	// routes, which exist only when the paid image supplies their services and
	// only Professional or above serves.
	RegisterCommunity(engine *gin.Engine)
	// HasProfessionalRoutes reports whether the paid image supplied them.
	HasProfessionalRoutes() bool
}

type restHandler struct {
	appSetting              *common.AppSetting
	auditRecorder           operationAuditRecorder
	auditIdentityResolver   func(context.Context, string, hydra.Visitor) operationAuditActor
	auditAccessResolver     func(context.Context, string, string) (bkntrace.OperationAuditProfile, error)
	as                      interfaces.AuthService
	ass                     interfaces.ActionScheduleService
	ats                     interfaces.ActionTypeService
	cbs                     interfaces.CapabilityBindingService
	cgs                     interfaces.ConceptGroupService
	kns                     interfaces.KNService
	knProxyPublisher        interfaces.KNProxyMutationPublisher
	ots                     interfaces.ObjectTypeService
	rts                     interfaces.RelationTypeService
	rtsRisk                 interfaces.RiskTypeService
	vts                     interfaces.ValueTypeService
	oms                     interfaces.ObjectMetricServiceV1
	kes                     interfaces.KnEventServiceV1
	kvs                     interfaces.KNVersionService
	versioningEntitled      func() bool
	dynamicModelEntitled    func() bool
	bs                      interfaces.BKNService
	projectionGrantVerifier *bkntrace.ProjectionGrantVerifier
	cqs                     interfaces.CypherQueryService
	odss                    interfaces.ObjectDataStatsService
	versionOps              *knVersionOperations // nil uses the service-wide set
}

func NewRestHandler(appSetting *common.AppSetting, recorder operationAuditRecorder) RestHandler {
	var projectionVerifier *bkntrace.ProjectionGrantVerifier
	if projectionGrantVerifierEnabled() {
		verifier, err := bkntrace.NewProjectionGrantVerifierFromEnv()
		if err != nil {
			panic(fmt.Sprintf("invalid projection grant verifier configuration: %v", err))
		}
		projectionVerifier = &verifier
	}
	knService := knowledge_network.NewKNService(appSetting)
	r := &restHandler{
		appSetting:          appSetting,
		auditRecorder:       recorder,
		auditAccessResolver: bkntrace.ResolveOperationAuditProfile,
		auditIdentityResolver: func(ctx context.Context, authorization string, visitor hydra.Visitor) operationAuditActor {
			actor := basicOperationAuditActor(authorization, visitor)
			profile, err := bkntrace.ResolveOperationAuditIdentity(ctx, authorization, visitor.ID)
			if err == nil {
				actor.ActorName = profile.ActorName
			}
			return actor
		},
		as:                      auth.NewAuthService(appSetting),
		ats:                     logics.ATS,
		cbs:                     logics.CBS,
		cgs:                     concept_group.NewConceptGroupService(appSetting),
		kns:                     knService,
		knProxyPublisher:        knService,
		ots:                     object_type.NewObjectTypeService(appSetting),
		rts:                     relation_type.NewRelationTypeService(appSetting),
		rtsRisk:                 risk_type.NewRiskTypeService(appSetting),
		vts:                     value_type.NewValueTypeService(appSetting),
		bs:                      bkn.NewBKNService(appSetting),
		kvs:                     logics.KNVS,
		versioningEntitled:      logics.KNVersioningAvailable,
		dynamicModelEntitled:    logics.ProfessionalModelingLicensed,
		projectionGrantVerifier: projectionVerifier,
		cqs:                     cypher.NewCypherQueryService(appSetting),
		odss:                    object_data_stats.NewObjectDataStatsService(appSetting),
	}
	return r
}

func (r *restHandler) dynamicModelAvailable() bool {
	return r.dynamicModelEntitled == nil || r.dynamicModelEntitled()
}

func (r *restHandler) requireDynamicModel(c *gin.Context) {
	if !r.dynamicModelAvailable() {
		c.Writer.Header().Del("Cache-Control")
		c.Abort()
		c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
		return
	}
	c.Next()
}

func projectionGrantVerifierEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("BKN_TRACE_PROJECTION_GRANT_ENABLED")), "true")
}

func (r *restHandler) RegisterPublic(c *gin.Engine) { r.register(c, true) }

func (r *restHandler) RegisterCommunity(c *gin.Engine) { r.register(c, false) }

func (r *restHandler) HasProfessionalRoutes() bool {
	return r.ats != nil || r.cbs != nil || r.kvs != nil
}

func (r *restHandler) register(c *gin.Engine, professional bool) {
	// Before anything reads the query.
	c.Use(defaultBranchAlias())
	c.Use(r.AccessLog())
	c.Use(middleware.TracingMiddleware())
	c.Use(r.LanguageMiddleware())
	c.Use(r.OperationAudit())

	c.GET("/api/bkn-backend/v1/health", r.HealthCheck)

	apiV1 := c.Group("/api/bkn-backend/v1")
	bknApiV2 := c.Group("/api/bkn-backend/v2")
	apiV1.Use(rest.PrivateNoCacheMiddleware(), confirmClearDeclarations(), r.consistentReads(), r.finishDirectWrites())
	bknApiV2.Use(rest.PrivateNoCacheMiddleware(), confirmClearDeclarations(), r.consistentReads(), r.finishDirectWrites())
	apiV1.GET("/proxy-accounts", r.ListKNProxiesByEx)
	apiV1.GET("/knowledge-networks/:kn_id/proxy-account", r.GetKNProxyByEx)
	apiV1.GET("/knowledge-networks/:kn_id/proxy-account/plan", r.PlanKNProxySyncByEx)
	apiV1.POST("/knowledge-networks/:kn_id/proxy-account/sync", r.RetryKNProxySyncByEx)
	apiV1.POST("/proxy-accounts/reconcile", r.ReconcileKNProxiesByEx)

	// Knowledge networks.
	apiV1.POST("/knowledge-networks", r.verifyJsonContentType(), r.CreateKNByEx)
	// Resolve names by ID in batch for object-level authorization views; the names segment does not conflict with :kn_id.
	apiV1.POST("/knowledge-networks/names", r.verifyJsonContentType(), r.QueryKNNamesByIDs)
	apiV1.DELETE("/knowledge-networks/:kn_id", r.DeleteKN)
	apiV1.PUT("/knowledge-networks/:kn_id", r.verifyJsonContentType(), r.UpdateKNByEx)
	apiV1.GET("/knowledge-networks", r.ListKNsByEx)
	apiV1.GET("/knowledge-networks/:kn_id", r.GetKNByEx)
	apiV1.GET("/knowledge-networks/:kn_id/overview-graph", r.ListOverviewGraphByEx)
	if professional && r.kvs != nil {
		r.registerKNVersionRoutes(apiV1)
	}
	apiV1.POST("/knowledge-networks/:kn_id/validation", r.verifyJsonContentType(), r.ValidateKNByEx)
	apiV1.POST("/knowledge-networks/:kn_id/relation-type-paths", r.GetRelationTypePathsByEx)

	// Concept groups.
	apiV1.POST("/knowledge-networks/:kn_id/concept-groups", r.verifyJsonContentType(), r.CreateConceptGroupByEx)
	apiV1.POST("/knowledge-networks/:kn_id/concept-groups/validation", r.verifyJsonContentType(), r.ValidateConceptGroupsByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/concept-groups/:cg_id", r.DeleteConceptGroup) // Batch deletion is not supported.
	apiV1.PUT("/knowledge-networks/:kn_id/concept-groups/:cg_id", r.verifyJsonContentType(), r.UpdateConceptGroupByEx)
	apiV1.GET("/knowledge-networks/:kn_id/concept-groups", r.ListConceptGroupsByEx)
	apiV1.GET("/knowledge-networks/:kn_id/concept-groups/:cg_id", r.GetConceptGroupByEx)
	apiV1.POST("/knowledge-networks/:kn_id/concept-groups/:cg_id/object-types", r.AddObjectTypesToConceptGroupByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/concept-groups/:cg_id/object-types/:ot_ids", r.DeleteObjectTypesFromGroupByEx)

	// Object types.
	apiV1.POST("/knowledge-networks/:kn_id/object-types", r.verifyJsonContentType(), r.HandleObjectTypeGetOverrideByEx)
	apiV1.POST("/knowledge-networks/:kn_id/object-types/validation", r.verifyJsonContentType(), r.ValidateObjectTypesByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/object-types/:ot_ids", r.DeleteObjectTypes) // The path uses the plural parameter name but accepts one ID only.
	apiV1.PUT("/knowledge-networks/:kn_id/object-types/:ot_id", r.verifyJsonContentType(), r.UpdateObjectTypeByEx)
	apiV1.PUT("/knowledge-networks/:kn_id/object-types/:ot_id/data_properties/:property_names", r.verifyJsonContentType(), r.UpdateDataProperties)
	apiV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids/data_properties/:property_names/mask-rule", r.DataPropertyMaskRule)
	apiV1.PUT("/knowledge-networks/:kn_id/object-types/:ot_id/data_properties/:property_names/mask-rule", r.verifyJsonContentType(), r.DataPropertyMaskRule)
	apiV1.GET("/knowledge-networks/:kn_id/object-types", r.ListObjectTypesByEx) // The path uses the plural parameter name but accepts one ID only.
	apiV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids/sample-data", r.GetObjectTypeSampleDataByEx)
	apiV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids/mapping-schema", r.GetObjectTypeMappingSchema)
	apiV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids", r.GetObjectTypesByEx) // The path uses the plural parameter name but accepts one ID only.

	// Relation types.
	apiV1.POST("/knowledge-networks/:kn_id/relation-types", r.verifyJsonContentType(), r.HandleRelationTypeGetOverrideByEx)
	apiV1.POST("/knowledge-networks/:kn_id/relation-types/validation", r.verifyJsonContentType(), r.ValidateRelationTypesByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/relation-types/:rt_ids", r.DeleteRelationTypes)
	apiV1.PUT("/knowledge-networks/:kn_id/relation-types/:rt_id", r.verifyJsonContentType(), r.UpdateRelationTypeByEx)
	apiV1.GET("/knowledge-networks/:kn_id/relation-types", r.ListRelationTypesByEx)
	apiV1.GET("/knowledge-networks/:kn_id/relation-types/:rt_ids", r.GetRelationTypesByEx)

	// Action types.
	if professional && r.ats != nil {
		apiV1.POST("/knowledge-networks/:kn_id/action-types", r.requireDynamicModel, r.verifyJsonContentType(), r.HandleActionTypeGetOverrideByEx)
		apiV1.POST("/knowledge-networks/:kn_id/action-types/validation", r.requireDynamicModel, r.verifyJsonContentType(), r.ValidateActionTypesByEx)
		apiV1.DELETE("/knowledge-networks/:kn_id/action-types/:at_ids", r.requireDynamicModel, r.DeleteActionTypes)
		apiV1.PUT("/knowledge-networks/:kn_id/action-types/:at_id", r.requireDynamicModel, r.verifyJsonContentType(), r.UpdateActionTypeByEx)
		apiV1.GET("/knowledge-networks/:kn_id/action-types", r.requireDynamicModel, r.ListActionTypesByEx)
		apiV1.GET("/knowledge-networks/:kn_id/action-types/:at_ids", r.requireDynamicModel, r.GetActionTypesByEx)
	}

	// Capability bindings: which Skills and ToolBox tools belong to this knowledge network.
	if professional && r.cbs != nil {
		apiV1.POST("/knowledge-networks/:kn_id/capabilities", r.requireDynamicModel, r.verifyJsonContentType(), r.AttachCapabilitiesByEx)
		apiV1.DELETE("/knowledge-networks/:kn_id/capabilities/:binding_ids", r.requireDynamicModel, r.DetachCapabilitiesByEx)
		apiV1.GET("/knowledge-networks/:kn_id/capabilities", r.requireDynamicModel, r.ListCapabilitiesByEx)
	}

	// Risk types.
	apiV1.POST("/knowledge-networks/:kn_id/risk-types", r.verifyJsonContentType(), r.HandleRiskTypeGetOverrideByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/risk-types/:rt_ids", r.DeleteRiskTypes)
	apiV1.PUT("/knowledge-networks/:kn_id/risk-types/:rt_id", r.verifyJsonContentType(), r.UpdateRiskTypeByEx)
	apiV1.GET("/knowledge-networks/:kn_id/risk-types", r.ListRiskTypesByEx)
	apiV1.GET("/knowledge-networks/:kn_id/risk-types/:rt_ids", r.GetRiskTypesByEx)

	// Value types.
	apiV1.POST("/knowledge-networks/:kn_id/value-types", r.verifyJsonContentType(), r.CreateValueTypesByEx)
	apiV1.GET("/knowledge-networks/:kn_id/value-types", r.ListValueTypesByEx)
	apiV1.GET("/knowledge-networks/:kn_id/value-types/:vt_id", r.GetValueTypeByEx)
	apiV1.GET("/knowledge-networks/:kn_id/value-types/:vt_id/references", r.GetValueTypeReferencesByEx)
	apiV1.PUT("/knowledge-networks/:kn_id/value-types/:vt_id", r.verifyJsonContentType(), r.UpdateValueTypeByEx)
	apiV1.DELETE("/knowledge-networks/:kn_id/value-types/:vt_id", r.DeleteValueTypeByEx)

	// Cypher queries over instance data.
	apiV1.POST("/knowledge-networks/:kn_id/cypher-queries", r.verifyJsonContentType(), r.RunCypherQueryByEx)

	// Knowledge network resource example list.
	apiV1.GET("/resources", r.ListResources)

	// BKN import and export (RESTful design).
	apiV1.POST("/bkns", r.UploadBKNByEx)         // Upload a BKN tar archive for import.
	apiV1.GET("/bkns/:kn_id", r.DownloadBKNByEx) // Download a BKN tar archive for export.
	// Check the definitions of a network: read-only, any specification.
	apiV1.GET("/bkns/:kn_id/check", r.CheckBKN)

	// Compare two knowledge network branches. The two networks are named in the body rather
	// than in the path: neither of them is the resource being addressed, and putting one in
	// the path would suggest the comparison belongs to it.
	apiV1.POST("/bkns/diff", r.verifyJsonContentType(), r.DiffKNsByEx)

	// Count the data behind one object type on each side of a comparison. It is a separate
	// call because it queries the customer's own database: a comparison opens without paying
	// for it, and pays only for the object type someone actually opens.
	apiV1.POST("/bkns/diff/object-data-stats", r.verifyJsonContentType(), r.ObjectDataStatsByEx)

	apiInV1 := c.Group("/api/bkn-backend/in/v1")
	apiInV1.Use(rest.PrivateNoCacheMiddleware())
	apiInV1.POST("/data-permission-relations", r.verifyJsonContentType(), r.ResolveDataPermissionRelations)
	apiInV1.Use(confirmClearDeclarations(), r.consistentReads(), r.finishDirectWrites())
	apiInV1.GET("/trace/projection/knowledge-networks/:kn_id", r.GetKNByProjectionGrant)
	apiInV1.GET("/knowledge-networks/:kn_id/proxy-account", r.GetKNProxy)
	apiInV1.POST("/knowledge-networks/:kn_id/proxy-account/resolve", r.verifyJsonContentType(), r.ResolveKNProxyBinding)
	apiInV1.GET("/knowledge-networks/:kn_id/proxy-account/plan", r.PlanKNProxySync)
	apiInV1.POST("/knowledge-networks/:kn_id/proxy-account/sync", r.RetryKNProxySync)
	apiInV1.POST("/knowledge-networks/:kn_id/proxy-account/deletion/finalize", r.FinalizeKNProxyDeletion)
	apiInV1.POST("/proxy-accounts/reconcile", r.ReconcileKNProxies)
	apiInV1.GET("/authorization-resources", r.ListAuthorizationResources)
	if professional && r.kvs != nil {
		apiInV1.POST("/knowledge-networks/:kn_id/versioning/disable", r.requireKNVersioning, knEventInternal(r.disableKNVersioning))
		// Background runs still check view_detail after the caller's sign-in has lapsed.
		apiInV1.GET("/knowledge-networks/:kn_id/versioning", r.requireKNVersioning, knEventInternal(r.getKNVersioning))
		apiInV1.POST("/knowledge-networks/:kn_id/concept-index/rebuild", r.requireKNVersioning, knEventInternal(r.rebuildKNConceptIndex))
	}

	// Knowledge networks.
	apiInV1.POST("/knowledge-networks", r.verifyJsonContentType(), r.CreateKNByIn)
	// Resolve names by ID in batch for object-level authorization views; the names segment does not conflict with :kn_id.
	apiInV1.POST("/knowledge-networks/names", r.verifyJsonContentType(), r.QueryKNNamesByIDs)
	apiInV1.PUT("/knowledge-networks/:kn_id", r.verifyJsonContentType(), r.UpdateKNByIn)
	apiInV1.GET("/knowledge-networks", r.ListKNsByIn)
	apiInV1.GET("/knowledge-networks/:kn_id", r.GetKNByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/overview-graph", r.ListOverviewGraphByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/validation", r.verifyJsonContentType(), r.ValidateKNByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/relation-type-paths", r.GetRelationTypePathsByIn)

	// BKN import and export for background work that outlives the caller's sign-in.
	apiInV1.POST("/bkns", r.UploadBKNByIn)
	apiInV1.GET("/bkns/:kn_id", r.DownloadBKNByIn)

	// Concept groups.
	apiInV1.POST("/knowledge-networks/:kn_id/concept-groups", r.verifyJsonContentType(), r.CreateConceptGroupByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/concept-groups/validation", r.verifyJsonContentType(), r.ValidateConceptGroupsByIn)
	apiInV1.PUT("/knowledge-networks/:kn_id/concept-groups/:cg_id", r.verifyJsonContentType(), r.UpdateConceptGroupByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/concept-groups", r.ListConceptGroupsByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/concept-groups/:cg_id", r.GetConceptGroupByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/concept-groups/:cg_id/object-types", r.AddObjectTypesToConceptGroupByIn)
	apiInV1.DELETE("/knowledge-networks/:kn_id/concept-groups/:cg_id/object-types/:ot_ids", r.DeleteObjectTypesFromGroupByIn)

	// Object types.
	apiInV1.POST("/knowledge-networks/:kn_id/object-types", r.verifyJsonContentType(), r.HandleObjectTypeGetOverrideByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/object-types/validation", r.verifyJsonContentType(), r.ValidateObjectTypesByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/object-types/properties/search", r.verifyJsonContentType(), r.SearchObjectTypePropertiesByIn)
	apiInV1.PUT("/knowledge-networks/:kn_id/object-types/:ot_id", r.verifyJsonContentType(), r.UpdateObjectTypeByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/object-types", r.ListObjectTypesByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids/sample-data", r.GetObjectTypeSampleDataByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/object-types/:ot_ids", r.GetObjectTypesByIn) // The path uses the plural parameter name but accepts one ID only.

	// Relation types.
	apiInV1.POST("/knowledge-networks/:kn_id/relation-types", r.verifyJsonContentType(), r.HandleRelationTypeGetOverrideByIn)
	apiInV1.POST("/knowledge-networks/:kn_id/relation-types/validation", r.verifyJsonContentType(), r.ValidateRelationTypesByIn)
	apiInV1.PUT("/knowledge-networks/:kn_id/relation-types/:rt_id", r.verifyJsonContentType(), r.UpdateRelationTypeByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/relation-types", r.ListRelationTypesByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/relation-types/:rt_ids", r.GetRelationTypesByIn)

	// Action types.
	apiInV1.POST("/knowledge-networks/:kn_id/action-types", r.verifyJsonContentType(), r.actionTypesForInternalCaller)
	if professional && r.ats != nil {
		apiInV1.POST("/knowledge-networks/:kn_id/action-types/validation", r.requireDynamicModel, r.verifyJsonContentType(), r.ValidateActionTypesByIn)
		apiInV1.PUT("/knowledge-networks/:kn_id/action-types/:at_id", r.requireDynamicModel, r.verifyJsonContentType(), r.UpdateActionTypeByIn)
		apiInV1.GET("/knowledge-networks/:kn_id/action-types", r.requireDynamicModel, r.ListActionTypesByIn)
		apiInV1.GET("/knowledge-networks/:kn_id/action-types/:at_ids", r.requireDynamicModel, r.GetActionTypesByIn)
	}

	// Context Loader relies on an empty scope when mounts are unavailable.
	apiInV1.GET("/knowledge-networks/:kn_id/capabilities", r.capabilitiesForInternalCaller)
	if professional && r.cbs != nil {
		apiInV1.POST("/knowledge-networks/:kn_id/capabilities", r.requireDynamicModel, r.verifyJsonContentType(), r.AttachCapabilitiesByIn)
		apiInV1.DELETE("/knowledge-networks/:kn_id/capabilities/:binding_ids", r.requireDynamicModel, r.DetachCapabilitiesByIn)
	}
	// Risk types (internal); GetRiskTypesByIn supports the risk_type_ids query parameter.
	apiInV1.POST("/knowledge-networks/:kn_id/risk-types", r.verifyJsonContentType(), r.HandleRiskTypeGetOverrideByIn)
	apiInV1.PUT("/knowledge-networks/:kn_id/risk-types/:rt_id", r.verifyJsonContentType(), r.UpdateRiskTypeByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/risk-types", r.GetRiskTypesByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/risk-types/:rt_ids", r.GetRiskTypesByInWithPath)
	apiInV1.DELETE("/knowledge-networks/:kn_id/risk-types/:rt_ids", r.DeleteRiskTypes)

	// Value types (internal).
	apiInV1.POST("/knowledge-networks/:kn_id/value-types", r.verifyJsonContentType(), r.CreateValueTypesByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/value-types", r.ListValueTypesByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/value-types/:vt_id", r.GetValueTypeByIn)
	apiInV1.GET("/knowledge-networks/:kn_id/value-types/:vt_id/references", r.GetValueTypeReferencesByIn)
	apiInV1.PUT("/knowledge-networks/:kn_id/value-types/:vt_id", r.verifyJsonContentType(), r.UpdateValueTypeByIn)
	apiInV1.DELETE("/knowledge-networks/:kn_id/value-types/:vt_id", r.DeleteValueTypeByIn)

	// Cypher queries over instance data.
	apiInV1.POST("/knowledge-networks/:kn_id/cypher-queries", r.verifyJsonContentType(), r.RunCypherQueryByIn)

	logger.Info("RestHandler RegisterPublic")
}

// HealthCheck reports service health.
func (r *restHandler) HealthCheck(c *gin.Context) {
	// Return service information.
	rest.ReplyOK(c, http.StatusOK, gin.H{
		"ServerName":    version.ServerName,
		"ServerVersion": version.ServerVersion,
		"Language":      version.LanguageGo,
		"GoVersion":     version.GoVersion,
		"GoArch":        version.GoArch,
	})
}

// verifyJsonContentType middleware
func (r *restHandler) verifyJsonContentType() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Reject requests whose Content-Type is not application/json.
		if c.ContentType() != interfaces.CONTENT_TYPE_JSON {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(c.Request.Context()), "BknBackend.Validation.Detail.ContentTypeUnsupported", map[string]any{"contentType": c.ContentType()})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr := httperrors.NewHTTPError(c, http.StatusNotAcceptable, berrors.BknBackend_InvalidRequestHeader_ContentType).
				WithErrorDetails(localizedText)
			rest.ReplyError(c, httpErr)

			c.Abort()
			return
		}

		// Continue with the next handler.
		c.Next()
	}
}

// LanguageMiddleware resolves Accept-Language once and stores it in request context.
// Register this after TracingMiddleware so the language context is layered onto the trace context.
func (r *restHandler) LanguageMiddleware() gin.HandlerFunc {
	return rest.LanguageMiddleware()
}

// Gin middleware access log.
func (r *restHandler) AccessLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		beginTime := time.Now()
		c.Next()
		endTime := time.Now()
		durTime := endTime.Sub(beginTime).Seconds()

		logger.Debugf("access log: url: %s, method: %s, begin_time: %s, end_time: %s, subTime: %f",
			c.Request.URL.Path,
			c.Request.Method,
			beginTime.Format(libCommon.RFC3339Milli),
			endTime.Format(libCommon.RFC3339Milli),
			durTime,
		)
	}
}

// Verify OAuth credentials.
func (r *restHandler) verifyOAuth(ctx context.Context, c *gin.Context) (hydra.Visitor, error) {
	visitor, err := r.as.VerifyToken(ctx, c)
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.AuthenticationFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusUnauthorized, httperrors.PublicError_Unauthorized).
			WithErrorDetails(localizedText)
		rest.ReplyError(c, httpErr)
		return visitor, err
	}
	c.Set(operationAuditVisitorKey, visitor)

	return visitor, nil
}

// confirmClearDeclarations carries the confirm_clear_declarations=true query parameter into the
// request context. An overwrite that would clear stored property declarations is refused without
// it, whichever import endpoint the request came in through, so the parameter is read once here
// rather than by each of them.
func confirmClearDeclarations() gin.HandlerFunc {
	return func(c *gin.Context) {
		if confirmed, _ := strconv.ParseBool(c.Query(interfaces.QueryParam_ConfirmClearDeclarations)); confirmed {
			c.Request = c.Request.WithContext(interfaces.WithClearDeclarationsConfirmed(c.Request.Context()))
		}
		c.Next()
	}
}
