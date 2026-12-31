// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/decisionlog"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/managedproxy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

var threeAdminRoleIDs = []string{
	"d2bd2082-ad03-11e8-aa06-000c29358ad6", // admin
	"d8998f72-ad03-11e8-aa06-000c29358ad6", // security
	"def246f2-ad03-11e8-aa06-000c29358ad6", // audit
}

// resourceRef is the clean { type, id } object reference used across the authz API.
type resourceRef struct {
	Type string `json:"type" binding:"required"`
	ID   string `json:"id"`
}

// registerAuthz mounts bkn-safe's clean authorization API under /api/safe/v1/authz.
// This is a redesign — it deliberately drops the legacy service's quirks (GET-in-body,
// array-vs-map responses, policy-delete double form, public/private split).
func registerAuthz(r *gin.Engine, e *authz.Enforcer, db *gorm.DB, dir *directory.Service) {
	g := r.Group("/api/safe/v1/authz")
	registerAuthorizationRegistry(g, e.Registry())
	registerPropertyLevels(g, e, db)
	registerRowFilter(g, e, dir, db)
	registerDataPermissions(g, e)
	// Policy and hierarchy writes are internal consequences of a caller's
	// business operation. This tokenless face has no authenticated user actor,
	// so it must not emit a second, anonymous audit fact. The initiating
	// token-gated management operation owns the one business audit entry.
	writes := g.Group("")

	// POST /checks evaluates one or more explicit resource-operation checks in
	// one batched decision pass. Unlike resource-filter, this endpoint returns
	// decisions only; it never projects a resource's operation list.
	g.POST("/checks", func(c *gin.Context) {
		var req struct {
			AccessorID string `json:"accessor_id" binding:"required"`
			Checks     []struct {
				Resource  resourceRef `json:"resource" binding:"required"`
				Operation string      `json:"operation" binding:"required"`
			} `json:"checks" binding:"required"`
			EvaluationScope string `json:"evaluation_scope"`
		}
		if !bind(c, &req) {
			return
		}
		if len(req.Checks) == 0 {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		scope, err := authz.ParseEvaluationScope(req.EvaluationScope)
		if err != nil {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		checks := make([]authz.ResourceOperationCheck, 0, len(req.Checks))
		for _, check := range req.Checks {
			if check.Resource.Type == "" || check.Resource.ID == "" || check.Operation == "" {
				replyPublicError(c, http.StatusBadRequest)
				return
			}
			resource := authz.ResourceRef{Type: check.Resource.Type, ID: check.Resource.ID}
			if scope == authz.ScopeLocal && !validateLocalScope(c, []authz.ResourceRef{resource}, []string{check.Operation}) {
				return
			}
			checks = append(checks, authz.ResourceOperationCheck{Resource: resource, Operations: []string{check.Operation}})
		}
		active, err := activeAccount(c, db, req.AccessorID)
		if err != nil {
			unavailableError(c, err)
			return
		}
		if !active {
			results := make([]gin.H, 0, len(req.Checks))
			for _, check := range req.Checks {
				recordInactiveDeny(c, decisionSourceCheck, req.AccessorID, check.Resource.Type, check.Resource.ID, check.Operation)
				results = append(results, gin.H{
					"resource_type": check.Resource.Type,
					"resource_id":   check.Resource.ID,
					"operation":     check.Operation,
					"allowed":       false,
				})
			}
			c.JSON(http.StatusOK, gin.H{"allowed": false, "evaluation_scope": scope, "results": results})
			return
		}
		decided, err := e.CheckResourceOpsScoped(c.Request.Context(), req.AccessorID, checks, scope)
		if err != nil {
			serverError(c, err)
			return
		}
		byResource := make(map[authz.ResourceRef]map[string]authz.OperationDecision, len(decided))
		for _, resource := range decided {
			key := authz.ResourceRef{Type: resource.Type, ID: resource.ID}
			byResource[key] = make(map[string]authz.OperationDecision, len(resource.Decisions))
			for _, decision := range resource.Decisions {
				byResource[key][decision.Operation] = decision
			}
		}
		results := make([]gin.H, 0, len(req.Checks))
		allAllowed := true
		for _, check := range req.Checks {
			decision, ok := byResource[authz.ResourceRef{Type: check.Resource.Type, ID: check.Resource.ID}][check.Operation]
			if !ok {
				serverError(c, errors.New("batched authorization decision is missing"))
				return
			}
			evaluation := authz.Evaluation{
				Scope: scope, Decision: decision.Decision, Basis: decision.Basis,
				Requirements: decision.Requirements, DeniedRequirement: decision.DeniedRequirement,
				RequirementBasis: decision.RequirementBasis,
			}
			recordEvaluation(c, decisionSourceCheck, req.AccessorID, check.Resource.Type, check.Resource.ID, check.Operation, evaluation, "")
			entry := gin.H{
				"resource_type": check.Resource.Type,
				"resource_id":   check.Resource.ID,
				"operation":     check.Operation,
				"allowed":       evaluation.Allowed(),
				"decision":      evaluation.Decision,
				"basis":         evaluation.Basis,
			}
			if len(evaluation.Requirements) > 0 {
				entry["requires"] = evaluation.Requirements
			}
			if evaluation.DeniedRequirement != "" {
				entry["denied_requirement"] = evaluation.DeniedRequirement
				entry["requirement_basis"] = evaluation.RequirementBasis
			}
			if !evaluation.Allowed() {
				allAllowed = false
			}
			results = append(results, entry)
		}
		c.JSON(http.StatusOK, gin.H{"allowed": allAllowed, "evaluation_scope": scope, "results": results})
	})

	// POST /resource-filter filters a caller-supplied resource list. It either
	// returns resource identities only, or returns each visible resource with its
	// complete registry-backed effective operation set.
	//
	//	{ accessor_id, resources:[{type,id}], visibility_operations:[...], include_operations:true }
	//	-> { resources:[ {resource_type, resource_id, operations:[...]} ] }
	//
	// Resources may also be given as resource_type + resource_ids (the
	// single-type list-page form); both forms may be combined, and types may be
	// mixed within one request.
	//
	// visibility_operations filters: visibility_match selects all (the default)
	// or any. An empty list returns every requested resource.
	// include_operations selects whether the response omits operations entirely,
	// or returns every operation registered for that resource type that the
	// accessor effectively holds.
	//
	// Duplicate resources and operations are collapsed in first-seen order.
	// Errors: 400 on malformed input, 503 when account state cannot be read, and
	// 500 on an engine failure. An empty resource list is not an error, so
	// paginating callers need no special case.
	g.POST("/resource-filter", func(c *gin.Context) {
		var req struct {
			AccessorID           string        `json:"accessor_id" binding:"required"`
			Resources            []resourceRef `json:"resources"`
			ResourceType         string        `json:"resource_type"`
			ResourceIDs          []string      `json:"resource_ids"`
			VisibilityOperations []string      `json:"visibility_operations"`
			VisibilityMatch      string        `json:"visibility_match"`
			IncludeOperations    bool          `json:"include_operations"`
			EvaluationScope      string        `json:"evaluation_scope"`
		}
		if !bind(c, &req) {
			return
		}
		scope, err := authz.ParseEvaluationScope(req.EvaluationScope)
		if err != nil {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		req.VisibilityOperations = uniqueStrings(req.VisibilityOperations)
		visibilityMatch := authz.VisibilityMatch(req.VisibilityMatch)
		if visibilityMatch == "" {
			visibilityMatch = authz.VisibilityMatchAll
		}
		if visibilityMatch != authz.VisibilityMatchAll && visibilityMatch != authz.VisibilityMatchAny {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		includeOperations := req.IncludeOperations
		refs := make([]authz.ResourceRef, 0, len(req.Resources)+len(req.ResourceIDs))
		for _, r := range req.Resources {
			refs = append(refs, authz.ResourceRef{Type: r.Type, ID: r.ID})
		}
		if len(req.ResourceIDs) > 0 {
			if req.ResourceType == "" {
				replyPublicError(c, http.StatusBadRequest)
				return
			}
			for _, id := range req.ResourceIDs {
				refs = append(refs, authz.ResourceRef{Type: req.ResourceType, ID: id})
			}
		}
		refs = uniqueResourceRefs(refs)
		if scope == authz.ScopeLocal && !validateLocalScope(c, refs, req.VisibilityOperations) {
			return
		}
		active, err := activeAccount(c, db, req.AccessorID)
		if err != nil {
			unavailableError(c, err)
			return
		}
		if !active {
			recordInactiveDeny(c, decisionSourceFilter, req.AccessorID, filterResourceType(refs), "", strings.Join(req.VisibilityOperations, ","))
			c.JSON(http.StatusOK, gin.H{"resources": []gin.H{}})
			return
		}

		// Full operation projection is catalog-backed, so mixed resource types
		// are evaluated in type groups.
		out := make([]gin.H, 0, len(refs))
		appendResults := func(results []authz.FilteredResource) {
			for _, r := range results {
				entry := gin.H{
					"resource_type": r.Type,
					"resource_id":   r.ID,
				}
				if includeOperations {
					entry["operations"] = r.Operations
				}
				if includeOperations && scope == authz.ScopeLocal {
					decisions := make([]gin.H, 0, len(r.Decisions))
					for _, decision := range r.Decisions {
						item := gin.H{
							"operation": decision.Operation,
							"decision":  decision.Decision,
							"basis":     decision.Basis,
						}
						if len(decision.Requirements) > 0 {
							item["requires"] = decision.Requirements
						}
						if decision.DeniedRequirement != "" {
							item["denied_requirement"] = decision.DeniedRequirement
							item["requirement_basis"] = decision.RequirementBasis
						}
						decisions = append(decisions, item)
					}
					entry["decisions"] = decisions
				}
				out = append(out, entry)
			}
		}
		// A visibility-only caller must not trigger an operation projection.
		if !includeOperations {
			results, err := e.FilterResourceOpsScoped(c.Request.Context(), req.AccessorID,
				refs, req.VisibilityOperations, nil, visibilityMatch, scope)
			if err != nil {
				serverError(c, err)
				return
			}
			appendResults(results)
			recordFilterDecision(c, req.AccessorID, refs, req.VisibilityOperations, scope, len(out))
			c.JSON(http.StatusOK, gin.H{"resources": out})
			return
		}
		byType := map[string][]authz.ResourceRef{}
		order := make([]string, 0, 4)
		for _, r := range refs {
			if _, seen := byType[r.Type]; !seen {
				order = append(order, r.Type)
			}
			byType[r.Type] = append(byType[r.Type], r)
		}
		catalogCandidates := make(map[string][]string, len(order))
		for _, rtype := range order {
			candidates, err := catalogOps(c.Request.Context(), e.Registry(), rtype)
			if err != nil {
				serverError(c, err)
				return
			}
			candidates = uniqueStrings(candidates)
			if scope == authz.ScopeLocal {
				candidates = approvedVegaLocalOperations(rtype, candidates)
			}
			catalogCandidates[rtype] = candidates
		}
		resultsByResource := make(map[authz.ResourceRef]authz.FilteredResource, len(refs))
		for _, rtype := range order {
			results, err := e.FilterResourceOpsScoped(c.Request.Context(), req.AccessorID,
				byType[rtype], req.VisibilityOperations, catalogCandidates[rtype], visibilityMatch, scope)
			if err != nil {
				serverError(c, err)
				return
			}
			for _, result := range results {
				resultsByResource[authz.ResourceRef{Type: result.Type, ID: result.ID}] = result
			}
		}
		for _, ref := range refs {
			if result, ok := resultsByResource[ref]; ok {
				appendResults([]authz.FilteredResource{result})
			}
		}
		recordFilterDecision(c, req.AccessorID, refs, req.VisibilityOperations, scope, len(out))
		c.JSON(http.StatusOK, gin.H{"resources": out})
	})

	// POST /policies — grant an accessor concrete ops on one resource instance
	// (the create-resource pattern). { accessor_id, resource, operations:[...] }
	writes.POST("/policies", func(c *gin.Context) {
		var req struct {
			AccessorID string      `json:"accessor_id" binding:"required"`
			Resource   resourceRef `json:"resource" binding:"required"`
			Operations []string    `json:"operations" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		// Creator grants included: an under-licensed install cannot create the
		// resource, and kb-api withdraws a knowledge base whose grant failed.
		if rejectUnentitledType(c, req.Resource.Type) {
			return
		}
		managed, err := managedproxy.IsManaged(c.Request.Context(), db, req.AccessorID)
		if err != nil {
			serverError(c, err)
			return
		}
		if managed {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		// This route is tokenless by design (service-to-service, ClusterIP), so
		// input validation is the only thing standing between a caller and an
		// arbitrary policy row. It is staged deliberately — see policyGuard.
		if err := rejectWildcardGrant(req.Resource.Type, req.Operations); err != nil {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		if err := rejectTypeWideActionExecute(req.Resource.Type, req.Resource.ID, req.Operations); err != nil {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		// BKN creation requests use server-owned provenance. The caller selects
		// only the lifecycle shape; policy_source and authority_source never come
		// from the request body.
		if authz.HasRootCreatorContract(req.Resource.Type) &&
			slices.Contains(req.Operations, authz.ActFullBusinessAccess) {
			if !isConcreteResourceID(req.Resource.ID) ||
				!sameOperationSet(req.Operations, []string{authz.ActFullBusinessAccess, "authorize"}) {
				replyPublicError(c, http.StatusBadRequest)
				return
			}
			if err := e.GrantRootCreatorPermissions(c.Request.Context(), req.AccessorID, req.Resource.Type, req.Resource.ID); err != nil {
				serverError(c, err)
				return
			}
			c.Status(http.StatusNoContent)
			return
		}
		if req.Resource.Type == "action_type" && isConcreteResourceID(req.Resource.ID) &&
			sameOperationSet(req.Operations, []string{"execute"}) {
			if err := e.GrantActionTypeCreatorPermission(c.Request.Context(), req.AccessorID, req.Resource.ID); err != nil {
				serverError(c, err)
				return
			}
			c.Status(http.StatusNoContent)
			return
		}

		auditPolicyWriteShape(c, e, db, "POST", req.AccessorID, req.Resource, req.Operations)
		// Normalize direct requirements here too (#1121). This route is the one a service
		// calls directly, so leaving it out would keep the very bypass the rule
		// exists to close: a caller could still write catalog.resource_manage
		// alone and produce a grant that reaches nothing.
		ops, err := e.NormalizeOperations(c.Request.Context(), req.Resource.Type, req.Operations)
		if err != nil {
			serverError(c, err)
			return
		}
		if err := e.ValidateGrantableOperations(c.Request.Context(), req.Resource.Type, ops); err != nil {
			if errors.Is(err, authz.ErrOperationNotGrantable) {
				replyPublicError(c, http.StatusBadRequest)
				return
			}
			serverError(c, err)
			return
		}
		// Keep non-BKN lifecycle callers on the compatibility source. The
		// normalized set is one transaction, so target and requirements cannot
		// become partially visible.
		if err := e.GrantNormalizedObjectPermissions(c.Request.Context(), req.AccessorID,
			req.Resource.Type, req.Resource.ID, ops); err != nil {
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	// DELETE /policies — drop all policies targeting a resource instance
	// (used when the resource is deleted). { resource{type,id} }
	writes.DELETE("/policies", func(c *gin.Context) {
		var req struct {
			Resource resourceRef `json:"resource" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		// A wildcard type here would drop every policy in the system — an
		// authorization teardown, not a resource cleanup.
		if err := rejectWildcardGrant(req.Resource.Type, nil); err != nil {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		auditPolicyWriteShape(c, e, db, "DELETE", "", req.Resource, nil)
		if err := e.RemoveResourcePolicies(c.Request.Context(), req.Resource.Type, req.Resource.ID); err != nil {
			if errors.Is(err, authz.ErrManagedProxyPolicies) {
				replyPublicError(c, http.StatusConflict)
				return
			}
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	// GET /resources — enumerate the concrete resource-instance IDs of a type
	// that the accessor may perform op on (incl. role-inherited grants).
	// Query: ?accessor_id=u1&resource_type=agent&operation=use
	// -> { ids:[...] }. Type-wide ("*") grants are excluded; callers handle the
	// is-admin case separately. (Generic accessor→instances enumeration.)
	g.GET("/resources", func(c *gin.Context) {
		accessorID := c.Query("accessor_id")
		rtype := c.Query("resource_type")
		op := c.Query("operation")
		anyOperation := c.Query("any_operation") == "true"
		if accessorID == "" || rtype == "" || (!anyOperation && op == "") {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		active, err := activeAccount(c, db, accessorID)
		if err != nil {
			unavailableError(c, err)
			return
		}
		if !active {
			c.JSON(http.StatusOK, gin.H{"ids": []string{}, "requires_candidate_filter": false})
			return
		}
		var ids []string
		var unrestricted bool
		var requiresCandidateFilter bool
		if anyOperation {
			ids, unrestricted, requiresCandidateFilter, err = e.AccessibleResourceScopeAnyOperation(accessorID, rtype)
		} else {
			ids, unrestricted, requiresCandidateFilter, err = e.AccessibleResourceScope(accessorID, rtype, op)
		}
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ids": ids, "unrestricted": unrestricted,
			"requires_candidate_filter": requiresCandidateFilter,
		})
	})

	// GET /policies — list the per-accessor grants on a resource instance.
	// Query: ?resource_type=agent&resource_id=a1
	// -> { entries:[ { accessor_id, resource{type,id}, operations:[...] } ] }
	// Used by DA's ListPolicy/ListPolicyAll (who-can-do-what on a resource).
	g.GET("/policies", func(c *gin.Context) {
		rtype := c.Query("resource_type")
		rid := c.Query("resource_id")
		if rtype == "" {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		policies, err := e.ResourcePolicies(rtype, rid)
		if err != nil {
			serverError(c, err)
			return
		}
		entries := make([]gin.H, 0, len(policies))
		for _, p := range policies {
			entries = append(entries, gin.H{
				"accessor_id":       p.AccessorID,
				"resource":          gin.H{"type": rtype, "id": rid},
				"operations":        p.Operations,
				"denied_operations": p.DeniedOperations,
			})
		}
		c.JSON(http.StatusOK, gin.H{"entries": entries})
	})

	// Instance-level hierarchy (which catalog a table belongs to). Same tokenless
	// service face; see resourceparents.go for why the shape check is the guard.
	if db != nil {
		registerResourceParents(writes, e, db)
	}
}

// recordFilterDecision records one row for a POST /resource-filter call. A
// list page asks about tens or hundreds of resources at once; one row per
// resource would make the decision log larger than the data it describes, so
// the batch is summarised: how many were asked about, how many came back.
func recordFilterDecision(c *gin.Context, accessorID string, refs []authz.ResourceRef, visibility []string, scope authz.EvaluationScope, visible int) {
	decision := decisionlog.DecisionDeny
	switch {
	case len(refs) == 0:
		decision = decisionlog.DecisionNone
	case visible > 0:
		decision = decisionlog.DecisionAllow
	}
	recordDecision(c, decisionlog.Entry{
		AccessorID: accessorID, ResourceType: filterResourceType(refs), Operation: strings.Join(visibility, ","),
		Scope: string(scope), Decision: decision, Source: decisionSourceFilter,
		Detail: decisionDetail(map[string]any{
			"requested": len(refs), "visible": visible,
		}),
	})
}

// filterResourceType names a batch's resource type, or "mixed" when the
// request spans more than one.
func filterResourceType(refs []authz.ResourceRef) string {
	if len(refs) == 0 {
		return ""
	}
	first := refs[0].Type
	for _, r := range refs[1:] {
		if r.Type != first {
			return "mixed"
		}
	}
	return first
}

// registerAuthzExplain mounts the authenticated administrator-only diagnostic
// endpoint separately from the tokenless ClusterIP authorization surface.
func registerAuthzExplain(g *gin.RouterGroup, e *authz.Enforcer, db *gorm.DB) {
	g.POST("/explain", RequirePermission(e, "admin-authz", "view"), func(c *gin.Context) {
		var req struct {
			AccessorID string      `json:"accessor_id" binding:"required"`
			Resource   resourceRef `json:"resource" binding:"required"`
			Operation  string      `json:"operation" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		active, err := activeAccount(c, db, req.AccessorID)
		if err != nil {
			unavailableError(c, err)
			return
		}
		if !active {
			c.JSON(http.StatusOK, gin.H{
				"accessor_id": req.AccessorID, "resource_type": req.Resource.Type,
				"resource_id": req.Resource.ID, "operation": req.Operation,
				"evaluation": gin.H{
					"scope": authz.ScopeEffective, "decision": authz.DecisionDeny, "basis": authz.BasisDefault,
				},
				"steps": []authz.ExplanationStep{}, "requirements": []authz.RequirementExplanation{},
				"account_active": false,
			})
			return
		}
		explanation, err := e.ExplainOperation(c.Request.Context(), req.AccessorID,
			req.Resource.Type, req.Resource.ID, req.Operation)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, explanation)
	})
}

// registerRoleBindings mounts the accessor↔role binding endpoints (bind / list /
// unbind). Admin-only — mounted under the /admin group behind RequireAdmin.
func registerRoleBindings(g *gin.RouterGroup, e *authz.Enforcer, db *gorm.DB) {
	// POST /role-bindings — bind an accessor to a role. { accessor_id, role_id }
	// Both ids must reference existing rows: casbin stores the strings verbatim,
	// so a typo'd accessor (e.g. an account name instead of its ID) would 204
	// into a grant that never matches at enforce time.
	g.POST("/role-bindings", RequirePermission(e, "admin-role", "members"), func(c *gin.Context) {
		var req struct {
			AccessorID string `json:"accessor_id" binding:"required"`
			RoleID     string `json:"role_id" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		ok, err := accessorExists(c, db, req.AccessorID)
		if err != nil {
			serverError(c, err)
			return
		}
		if !ok {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		var n int64
		if err := db.WithContext(c.Request.Context()).Model(&model.Role{}).
			Where("id = ?", req.RoleID).Count(&n).Error; err != nil {
			serverError(c, err)
			return
		}
		if n == 0 {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		// Escalation guards. The permission gate on this route (admin-role:members)
		// is held by `security` as well as `admin`, and neither the three-admin
		// mutual-exclusion check below nor anything else stopped a holder from
		// naming ITSELF as the grantee of a strictly more privileged role. Two
		// narrow blocks close that without touching ordinary role assignment:
		//
		//  1. nobody may bind super_admin unless they already hold it — otherwise
		//     the wildcard grant is one request away for any role-manager;
		//  2. nobody may bind a seeded system role to themselves — self-promotion
		//     always goes through another administrator.
		//
		// Business/custom roles are untouched: assigning those to anyone,
		// including oneself, keeps working exactly as before.
		caller := c.GetString(ctxAccessorID)
		isSuper, err := isSuperAdminRoleID(c, db, req.RoleID)
		if err != nil {
			serverError(c, err)
			return
		}
		if isSuper {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		if caller != "" && caller == req.AccessorID {
			role, err := roleByID(c, db, req.RoleID)
			if err != nil {
				serverError(c, err)
				return
			}
			if role != nil && role.Source == model.RoleSourceSystem {
				replyPublicError(c, http.StatusForbidden)
				return
			}
		}
		if isThreeAdminRoleID(req.RoleID) {
			currentRoleIDs, err := e.RolesForAccessor(req.AccessorID)
			if err != nil {
				serverError(c, err)
				return
			}
			for _, currentRoleID := range currentRoleIDs {
				if currentRoleID != req.RoleID && isThreeAdminRoleID(currentRoleID) {
					replyPublicError(c, http.StatusConflict)
					return
				}
			}
		}
		err = e.Transaction(c.Request.Context(), func(tx *authz.PolicyTransaction) error {
			if err := tx.AssignRole(req.AccessorID, req.RoleID); err != nil {
				return err
			}
			return enqueueRoleAudit(c.Request.Context(), tx.DB(), roleBindingTargetID(req.AccessorID, req.RoleID), auditBindingTargetName(c.Request.Context(), tx.DB(), req.AccessorID, req.RoleID), http.StatusNoContent)
		})
		markRoleAuditHandledIfCommitted(c.Request.Context(), err)
		if err != nil {
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	// GET /role-bindings?accessor_id= — list the role ids bound to an accessor.
	// -> { role_ids:[...] }. Mirrors legacy accessor_roles (roles-of-user read).
	g.GET("/role-bindings", RequirePermission(e, "admin-role", "view"), func(c *gin.Context) {
		accessorID := c.Query("accessor_id")
		if accessorID == "" {
			replyPublicError(c, http.StatusBadRequest)
			return
		}
		roleIDs, err := e.RolesForAccessor(accessorID)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"role_ids": roleIDs})
	})

	// DELETE /role-bindings — unbind an accessor from a role (inverse of POST).
	// { accessor_id, role_id }
	g.DELETE("/role-bindings", RequirePermission(e, "admin-role", "members"), func(c *gin.Context) {
		var req struct {
			AccessorID string `json:"accessor_id" binding:"required"`
			RoleID     string `json:"role_id" binding:"required"`
		}
		if !bind(c, &req) {
			return
		}
		managed, err := managedproxy.IsManaged(c.Request.Context(), db, req.AccessorID)
		if err != nil {
			serverError(c, err)
			return
		}
		if managed {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		// Unbinding is blocked for the same reason binding is: with no API path
		// to grant the role back, a removal would strip the platform of its only
		// wildcard authority until a restart re-ran the seed.
		isSuper, err := isSuperAdminRoleID(c, db, req.RoleID)
		if err != nil {
			serverError(c, err)
			return
		}
		if isSuper {
			replyPublicError(c, http.StatusForbidden)
			return
		}
		err = e.Transaction(c.Request.Context(), func(tx *authz.PolicyTransaction) error {
			if err := tx.RemoveRole(req.AccessorID, req.RoleID); err != nil {
				return err
			}
			return enqueueRoleAudit(c.Request.Context(), tx.DB(), roleBindingTargetID(req.AccessorID, req.RoleID), auditBindingTargetName(c.Request.Context(), tx.DB(), req.AccessorID, req.RoleID), http.StatusNoContent)
		})
		markRoleAuditHandledIfCommitted(c.Request.Context(), err)
		if err != nil {
			serverError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
}

func isThreeAdminRoleID(roleID string) bool {
	return slices.Contains(threeAdminRoleIDs, roleID)
}

// superAdminRoleName is the seeded role holding the platform-wide wildcard
// grant (seed/data/roles.json). It is deliberately NOT part of
// threeAdminRoleIDs: the three-admin rule is a separation-of-duties constraint
// among admin/security/audit, while super_admin is a privilege ceiling. Adding
// it to that list would make it mutually exclusive with the three, which the
// seeded built-in admin (bound to super_admin) relies on not being the case.
const superAdminRoleName = "super_admin"

// policyGuard — why the tokenless /authz/policies validation is staged.
//
// The route writes casbin rows on behalf of every service that creates a
// resource (12 call sites across vega, bkn, the execution factory and the model
// factory), and bkn-safe ships independently of all of them, so there is no
// window in which a stricter contract could be turned on atomically. The
// staging is therefore:
//
//	stage 1 (here)  reject only the shapes no legitimate caller sends — a
//	                wildcard resource type or a wildcard operation, both of
//	                which produce a policy matching every object in the system.
//	                Everything else is recorded, not refused.
//	stage 2         require a service credential, accepted-but-logged at first,
//	                so the un-migrated callers can be enumerated (#333).
//	stage 3         flip both the credential and the shape findings below to
//	                hard failures once the log is quiet.
//
// Deliberately NOT rejected in stage 1, despite looking wrong:
//   - the all-zero "public" accessor — the execution factory grants built-in
//     components to it on purpose (CreateIntCompPolicyForAllUsers);
//   - a resource type absent from the seed catalog — vega owns two local-only
//     types (internal_catalog, internal_resource) that were never registered;
//   - an empty operation list — the execution factory sends one when a request
//     carries no allow set, and it is a harmless no-op today;
//   - a wildcard resource ID — bounded to one type, and cheap to keep working.
func auditPolicyWriteShape(c *gin.Context, e *authz.Enforcer, db *gorm.DB, verb, accessorID string, resource resourceRef, operations []string) {
	var findings []string
	if accessorID != "" {
		if ok, err := accessorExists(c, db, accessorID); err == nil && !ok && accessorID != authz.PublicAccessorID {
			findings = append(findings, "unknown accessor")
		}
	}
	if resource.ID == "*" {
		findings = append(findings, "wildcard resource id")
	}
	if valid, err := catalogOpSet(c.Request.Context(), e.Registry(), resource.Type); err == nil {
		if len(valid) == 0 {
			findings = append(findings, "resource type not in catalog")
		} else {
			for _, op := range operations {
				if !valid[op] {
					findings = append(findings, "operation not registered for type: "+op)
				}
			}
		}
	}
	if len(findings) == 0 {
		return
	}
	// Shadow only: this is the inventory that decides when stage 3 can land.
	slog.WarnContext(c.Request.Context(), "authz policy write with a shape that a stricter contract would reject",
		"verb", verb, "accessor_id", accessorID, "resource_type", resource.Type, "resource_id", resource.ID,
		"operations", operations, "findings", findings, "client_ip", c.ClientIP())
}

// adminConsoleResourceType is the resource type whose grant opens the admin
// surface (CanAdmin checks safe_admin:console:manage). It must only ever be
// conferred by binding an administrative role, never by a one-off object grant
// — otherwise the object-grant route becomes an admin-promotion route.
const adminConsoleResourceType = "safe_admin"

// rejectWildcardGrant blocks the two wildcard forms that make a policy match
// everything. Callers that legitimately grant a whole resource type pass a
// concrete type with id "*", which is unaffected.
func rejectWildcardGrant(resourceType string, operations []string) error {
	if resourceType == "*" {
		return errors.New(`resource.type must be a concrete type (not "*")`)
	}
	for _, op := range operations {
		if op == "*" {
			return errors.New(`operation must be a concrete operation (not "*")`)
		}
	}
	return nil
}

func sameOperationSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, operation := range want {
		if !slices.Contains(got, operation) {
			return false
		}
	}
	return true
}

// rejectTypeWideActionExecute keeps direct execution authority instance-scoped.
// Parent fallback is bounded by a concrete KN; an action_type wildcard would
// instead bypass that boundary for every Action Type, including future ones.
func rejectTypeWideActionExecute(resourceType, resourceID string, operations []string) error {
	if resourceType != "action_type" || !strings.Contains(resourceID, "*") {
		return nil
	}
	for _, operation := range operations {
		if operation == "execute" {
			return errors.New("action_type/execute requires a concrete resource id")
		}
	}
	return nil
}

// roleByID loads a role without writing an HTTP response; nil means not found.
// (loadRole is the handler-facing variant that answers 404 itself.)
func roleByID(c *gin.Context, db *gorm.DB, id string) (*model.Role, error) {
	var role model.Role
	err := db.WithContext(c.Request.Context()).First(&role, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &role, nil
}

// isSuperAdminRoleID reports whether roleID is the seeded super_admin role.
// Resolved by name against the roles table rather than hardcoded, so it stays
// correct if the seed UUID ever changes.
func isSuperAdminRoleID(c *gin.Context, db *gorm.DB, roleID string) (bool, error) {
	var n int64
	if err := db.WithContext(c.Request.Context()).Model(&model.Role{}).
		Where("id = ? AND name = ?", roleID, superAdminRoleName).Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// superAdminSeedOnlyMsg explains why the super_admin membership is closed to
// the API. The role is a singleton held by exactly one accessor, fixed by
// seed/data/role-bindings.json: no API caller may add a holder (not even the
// current one — there is no succession through this surface), and no API caller
// may remove one, because after a removal nothing could put it back and the
// platform would be left with no wildcard authority until a restart re-seeded
// it. Changing the holder is a deliberate, out-of-band operation.
//
//nolint:unused // Retained as the stable seed-only membership message.
const superAdminSeedOnlyMsg = "super_admin membership is fixed by the seed and cannot be changed through the API"

// registerRoles mounts the role catalog endpoints (admin-only, under /admin).
// Built-in (system/business) roles are read-only — their UUIDs are hardcoded in
// DA/flow-automation and their permission matrix is owned by the seed files.
// Custom roles (source=custom) are fully manageable at runtime.
func registerRoles(g *gin.RouterGroup, e *authz.Enforcer, db *gorm.DB) {
	// GET /roles?source= — list roles, optionally filtered by source.
	// -> { roles:[ {id,name,description,source} ] }
	g.GET("/roles", RequirePermission(e, "admin-role", "view"), func(c *gin.Context) {
		q := db.WithContext(c.Request.Context()).Model(&model.Role{})
		if src := c.Query("source"); src != "" {
			q = q.Where("source = ?", src)
		}
		var roles []model.Role
		if err := q.Order("created_at").Find(&roles).Error; err != nil {
			serverError(c, err)
			return
		}
		ids := make([]string, 0, len(roles))
		for _, role := range roles {
			ids = append(ids, role.ID)
		}
		sources, err := identity.RoleSources(db.WithContext(c.Request.Context()), ids)
		if err != nil {
			serverError(c, err)
			return
		}
		out := make([]gin.H, 0, len(roles))
		managed, err := identity.ManagedRoles(db.WithContext(c.Request.Context()), ids)
		if err != nil {
			serverError(c, err)
			return
		}
		for _, r := range roles {
			body := roleJSON(r)
			body["identity_managed"] = managed[r.ID]
			body["identity_source"] = "local"
			if source := sources[r.ID]; source != "" {
				body["identity_source"] = source
			}
			out = append(out, body)
		}
		c.JSON(http.StatusOK, gin.H{"roles": out})
	})

	// GET /roles/:id — role detail with its members and permission grants.
	g.GET("/roles/:id", RequirePermission(e, "admin-role", "view"), func(c *gin.Context) {
		role, err := loadRole(c, db, c.Param("id"))
		if role == nil {
			return // loadRole already wrote the response
		}
		_ = err
		members, err := e.RoleMembers(role.ID)
		if err != nil {
			serverError(c, err)
			return
		}
		grants, err := e.RolePermissions(role.ID)
		if err != nil {
			serverError(c, err)
			return
		}
		body := roleJSON(*role)
		managed, err := identity.ManagedRoles(db.WithContext(c.Request.Context()), []string{role.ID})
		if err != nil {
			serverError(c, err)
			return
		}
		body["identity_managed"] = managed[role.ID]
		body["members"] = members
		body["permissions"] = grantsJSON(grants)
		c.JSON(http.StatusOK, body)
	})

	// GET /roles/:id/permissions — the role's permission grants.
	// -> { permissions:[ { resource{type,id}, operations:[...] } ] }
	// The same list GET /roles/:id embeds, as a standalone read so the console's
	// role-permission editor (and an auditor reviewing one role) can pull it
	// without the members payload. Read point is admin-role:view; the write twins
	// live on the rbac_basic socket behind admin-role:permissions.
	g.GET("/roles/:id/permissions", RequirePermission(e, "admin-role", "view"), func(c *gin.Context) {
		role, _ := loadRole(c, db, c.Param("id"))
		if role == nil {
			return
		}
		grants, err := e.RolePermissions(role.ID)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"permissions": grantsJSON(grants)})
	})

	// GET /roles/:id/members — accessor ids bound to the role. -> { accessor_ids:[...] }
	g.GET("/roles/:id/members", RequirePermission(e, "admin-role", "view"), func(c *gin.Context) {
		role, _ := loadRole(c, db, c.Param("id"))
		if role == nil {
			return
		}
		members, err := e.RoleMembers(role.ID)
		if err != nil {
			serverError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"accessor_ids": members})
	})

	// Write routes (POST/PUT/DELETE /roles, POST/DELETE /roles/:id/permissions)
	// are the rbac_basic sample: they are mounted by the enterprise build via
	// the extension/adminwrite socket, not here. A community binary never mounts
	// them, so probing them returns 404 — the endpoint does not exist rather
	// than existing-but-refusing. See router.go's adminwrite.Mount and
	// adminwrite_svc.go for the guarded operations they call. (#277/#278)
}

// loadRole fetches a role by id, writing a 404 and returning nil when missing
// (the caller returns immediately on nil). The error return is the DB error for
// non-not-found failures (already surfaced as 500).
func loadRole(c *gin.Context, db *gorm.DB, id string) (*model.Role, error) {
	var role model.Role
	err := db.WithContext(c.Request.Context()).First(&role, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		replyPublicError(c, http.StatusNotFound)
		return nil, err
	}
	if err != nil {
		serverError(c, err)
		return nil, err
	}
	return &role, nil
}

// roleJSON is the standard role body.
func roleJSON(r model.Role) gin.H {
	return gin.H{
		"id": r.ID, "name": r.Name, "description": r.Description,
		"source": r.Source, "built_in": r.BuiltIn(), "created_at": r.CreatedAt,
	}
}

// grantsJSON splits each role grant's "type:id" object into a resource ref.
func grantsJSON(grants []authz.RoleGrant) []gin.H {
	out := make([]gin.H, 0, len(grants))
	for _, gr := range grants {
		rtype, rid := splitObject(gr.Object)
		row := gin.H{
			"resource":   gin.H{"type": rtype, "id": rid},
			"operations": gr.Operations,
		}
		// Only the scope=type read ever sets this, so the key stays absent from
		// every other response rather than showing up empty everywhere.
		if len(gr.InstanceOperations) > 0 {
			row["instance_operations"] = gr.InstanceOperations
		}
		if len(gr.DeniedOperations) > 0 {
			row["denied_operations"] = gr.DeniedOperations
		}
		out = append(out, row)
	}
	return out
}

// splitObject splits a casbin object key "type:id" on the FIRST colon (the id
// may itself contain colons). A bare "*" (super-admin everything) yields type
// "*", id "".
func splitObject(o string) (rtype, rid string) {
	for i := 0; i < len(o); i++ {
		if o[i] == ':' {
			return o[:i], o[i+1:]
		}
	}
	return o, ""
}

// accessorExists reports whether the id is a known binding subject: a user,
// department or group id.
func accessorExists(c *gin.Context, db *gorm.DB, id string) (bool, error) {
	ctx := c.Request.Context()
	var userCount int64
	if err := db.WithContext(ctx).Model(&model.User{}).Where("id = ?", id).Count(&userCount).Error; err != nil {
		return false, err
	}
	if userCount > 0 {
		managed, err := managedproxy.IsManaged(ctx, db, id)
		if err != nil {
			return false, err
		}
		return !managed, nil
	}
	for _, m := range []any{&model.Department{}, &model.Group{}} {
		var n int64
		if err := db.WithContext(ctx).Model(m).Where("id = ?", id).Count(&n).Error; err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// activeAccount reports whether id resolves to an enabled local account. Role,
// department and group subjects are valid policy holders, but they are not
// request actors and must not be accepted by decision endpoints as users.
func activeAccount(c *gin.Context, db *gorm.DB, id string) (bool, error) {
	return activeAccountContext(c.Request.Context(), db, id)
}

func activeAccountContext(ctx context.Context, db *gorm.DB, id string) (bool, error) {
	enabled, err := enabledAccount(ctx, db, id)
	if err != nil || !enabled {
		return enabled, err
	}
	return identity.AccountAccess(db.WithContext(ctx), id)
}

func enabledAccount(ctx context.Context, db *gorm.DB, id string) (bool, error) {
	var count int64
	if err := db.WithContext(ctx).Model(&model.User{}).
		Where("id = ? AND enabled = ?", id, true).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func uniqueStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func uniqueResourceRefs(refs []authz.ResourceRef) []authz.ResourceRef {
	out := make([]authz.ResourceRef, 0, len(refs))
	seen := make(map[authz.ResourceRef]bool, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// catalogOps returns the operation ids registered for a resource type.
func catalogOps(ctx context.Context, registry *authz.Registry, resourceType string) ([]string, error) {
	ops, err := registry.Operations(ctx, resourceType)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(ops))
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	return ids, nil
}

func bind(c *gin.Context, v any) bool {
	if err := c.ShouldBindJSON(v); err != nil {
		replyPublicError(c, http.StatusBadRequest)
		return false
	}
	return true
}

// serverError answers 500. The cause is never sent to the caller, so it is
// attached to the request for requestLogMiddleware to log.
func serverError(c *gin.Context, err error) {
	if err != nil {
		_ = c.Error(err)
	}
	replyInternalError(c)
}

// unavailableError answers 503 when a decision cannot be made, keeping the
// cause for requestLogMiddleware the way serverError does.
func unavailableError(c *gin.Context, err error) {
	if err != nil {
		_ = c.Error(err)
	}
	replyPublicError(c, http.StatusServiceUnavailable)
}
