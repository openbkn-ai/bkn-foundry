// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
)

const (
	PermissionResourceTypeKnowledgeNetwork = "knowledge_network"
	PermissionResourceTypeObjectType       = "object_type"
	PermissionResourceTypeRelationType     = "relation_type"
	PermissionResourceTypeActionType       = "action_type"
	PermissionResourceTypeMetric           = "metric"
	PermissionResourceTypeLogicProperty    = "logic_property"
	PermissionResourceTypeToolBox          = "tool_box"
	PermissionResourceTypeFunction         = "function"
	PermissionResourceTypeMCP              = "mcp"

	PermissionOperationViewDetail = "view_detail"
	PermissionOperationQueryData  = "query_data"
	PermissionOperationExecute    = "execute"
)

// PermissionResource identifies one concrete authorization resource.
type PermissionResource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// PermissionFilterRequest is the bkn-safe mixed-resource filter request.
type PermissionFilterRequest struct {
	AccessorID           string               `json:"accessor_id"`
	Resources            []PermissionResource `json:"resources"`
	VisibilityOperations []string             `json:"visibility_operations"`
	IncludeOperations    bool                 `json:"include_operations"`
}

// PermissionFilterResult describes one allowed resource returned by bkn-safe.
type PermissionFilterResult struct {
	ResourceType string   `json:"resource_type"`
	ResourceID   string   `json:"resource_id"`
	Operations   []string `json:"operations"`
}

// PermissionFilterResponse is the bkn-safe mixed-resource filter response.
type PermissionFilterResponse struct {
	Resources []PermissionFilterResult `json:"resources"`
}

// PermissionCheck is one exact resource-operation decision request.
type PermissionCheck struct {
	Resource  PermissionResource `json:"resource"`
	Operation string             `json:"operation"`
}

type PermissionChecksRequest struct {
	AccessorID      string            `json:"accessor_id"`
	Checks          []PermissionCheck `json:"checks"`
	EvaluationScope string            `json:"evaluation_scope,omitempty"`
}

type PermissionCheckResult struct {
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	Operation    string `json:"operation"`
	Allowed      bool   `json:"allowed"`
}

type PermissionChecksResponse struct {
	Allowed bool                    `json:"allowed"`
	Results []PermissionCheckResult `json:"results"`
}

// PropertyAccessLevel is the effective four-level property decision returned
// by bkn-safe. Keep this wire type local to ontology-query until a tagged
// comm-go release contains the shared propertyaccess package.
type PropertyAccessLevel string

const (
	PropertyAccessNone   PropertyAccessLevel = "none"
	PropertyAccessSchema PropertyAccessLevel = "schema"
	PropertyAccessMasked PropertyAccessLevel = "masked"
	PropertyAccessFull   PropertyAccessLevel = "full"
)

func (level PropertyAccessLevel) Valid() bool {
	switch level {
	case PropertyAccessNone, PropertyAccessSchema, PropertyAccessMasked, PropertyAccessFull:
		return true
	default:
		return false
	}
}

type PropertyLevelsRequest struct {
	AccessorID string                      `json:"accessor_id"`
	Items      []PropertyLevelsRequestItem `json:"items"`
}

type PropertyLevelsRequestItem struct {
	ObjectTypeRef string   `json:"object_type_ref"`
	Properties    []string `json:"properties"`
}

type PropertyLevelsResponse struct {
	Entries []PropertyLevelsDecisionEntry `json:"entries"`
}

type PropertyLevelsDecisionEntry struct {
	ObjectTypeRef string                   `json:"object_type_ref"`
	Properties    []PropertyAccessDecision `json:"properties"`
}

type PropertyAccessDecision struct {
	Name   string              `json:"name"`
	Level  PropertyAccessLevel `json:"level"`
	Source string              `json:"source"`
}

// RowFilterValue keeps the type chosen by bkn-safe intact while the decision
// crosses the ontology-query boundary. Row-filter predicates deliberately
// support only exact string, integer and boolean values.
type RowFilterValue struct {
	Type    string  `json:"type"`
	String  *string `json:"string,omitzero"`
	Integer *int64  `json:"integer,omitempty"`
	Boolean *bool   `json:"boolean,omitempty"`
}

type RowFilterPredicate struct {
	Kind       string                 `json:"kind"`
	Property   string                 `json:"property,omitempty"`
	Values     []RowFilterValue       `json:"values,omitempty"`
	Predicates []RowFilterPredicate   `json:"predicates,omitempty"`
	Relation   *relationfilter.Filter `json:"relation,omitempty"`
}

type RowFiltersRequest struct {
	AccessorID     string   `json:"accessor_id"`
	ObjectTypeRefs []string `json:"object_type_refs"`
}

type RowFilterDecisionEntry struct {
	ObjectTypeRef            string             `json:"object_type_ref"`
	Predicate                RowFilterPredicate `json:"predicate"`
	EffectiveRowFilterDigest string             `json:"effective_row_filter_digest"`
}

type RowFiltersResponse struct {
	Entries []RowFilterDecisionEntry `json:"entries"`
}

// PermissionRequirement is an immutable authorization fact captured for an
// action execution and checked again immediately before every external call.
type PermissionRequirement struct {
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	Operation    string `json:"operation"`
}

//go:generate mockgen -source ../interfaces/permission_service.go -destination ../interfaces/mock/mock_permission_service.go
type PermissionAccess interface {
	FilterResources(ctx context.Context, request PermissionFilterRequest) (PermissionFilterResponse, error)
	CheckPermissions(ctx context.Context, request PermissionChecksRequest) (PermissionChecksResponse, error)
	ResolvePropertyLevels(ctx context.Context, request PropertyLevelsRequest) (PropertyLevelsResponse, error)
	ResolveRowFilters(ctx context.Context, request RowFiltersRequest) (RowFiltersResponse, error)
}

type PermissionService interface {
	FilterQueryData(ctx context.Context, resources []PermissionResource) ([]PermissionResource, error)
	RequireQueryData(ctx context.Context, resources []PermissionResource) error
	RequirePermissions(ctx context.Context, requirements []PermissionRequirement) error
}

type PropertyAccessService interface {
	ResolvePropertyLevels(ctx context.Context, items []PropertyLevelsRequestItem) ([]PropertyLevelsDecisionEntry, error)
}

// RowFilterService resolves all object-type decisions needed by one query as
// the effective caller. Callers must batch refs; implementations do not fall
// back to a permissive result when bkn-safe is unavailable.
type RowFilterService interface {
	ResolveRowFilters(ctx context.Context, objectTypeRefs []string) ([]RowFilterDecisionEntry, error)
}

// ActionExecutionPermissionService checks the heterogeneous requirements of
// one action execution as the account stored in the request context.
type ActionExecutionPermissionService interface {
	RequirePermissions(ctx context.Context, requirements []PermissionRequirement) error
}

// KNChildPermissionResource builds the canonical Safe reference for a KN child.
func KNChildPermissionResource(resourceType, knID, childID string) PermissionResource {
	return PermissionResource{Type: resourceType, ID: knID + "/" + childID}
}
