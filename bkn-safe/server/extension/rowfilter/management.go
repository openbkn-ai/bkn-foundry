// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package rowfilter

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permissionproposal"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

// PublishedDataProperty is the only model detail handed to the EE management
// extension. It exposes published data properties and their verified exact
// filter capability, never raw mappings or backend expressions.
type PublishedDataProperty struct {
	DisplayName     string    `json:"display_name"`
	Type            ValueType `json:"type"`
	ExactFilterable bool      `json:"exact_filterable"`
}

type PublishedProperty struct {
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Maskable    bool   `json:"maskable"`
}

type PublishedObjectType struct {
	ObjectTypeRef string                           `json:"object_type_ref"`
	Published     bool                             `json:"published"`
	ModelVersion  string                           `json:"model_version,omitempty"`
	AllProperties map[string]PublishedProperty     `json:"all_properties,omitempty"`
	Properties    map[string]PublishedDataProperty `json:"properties"`
}

// ManagementServices is Core-owned. All identity, platform administration
// authorization, caller expansion and published-model capability resolution
// happen here; the EE handler never accepts any of them from client input.
type ManagementServices interface {
	AuthorizeUserRead(ctx context.Context, operatorID, objectTypeRef string) (bool, error)
	AuthorizeUserWrite(ctx context.Context, operatorID, objectTypeRef string) (bool, error)
	AuthorizeRoleRead(ctx context.Context, operatorID, objectTypeRef string) (bool, error)
	AuthorizeRoleWrite(ctx context.Context, operatorID, objectTypeRef string) (bool, error)
	CanInspectRoleMembership(ctx context.Context, operatorID string) (bool, error)
	GrantSubjectExists(ctx context.Context, subjectType, subjectID string) (bool, error)
	ResolveCaller(context.Context, string) (Caller, error)
	ResolvePublishedObjectType(ctx context.Context, operatorID, objectTypeRef string) (PublishedObjectType, error)
}

type OperatorIDResolver func(*http.Request) (string, bool)

type ManagementAuditResult struct {
	Action        string
	SubjectType   string
	SubjectID     string
	ObjectTypeRef string
}

type ManagementAuditReporter func(*http.Request, ManagementAuditResult)
type ManagementHandlerFactory func(ManagementServices, OperatorIDResolver, ManagementAuditReporter) http.Handler
type PermissionProposalHandlerFactory func(ManagementServices) permissionproposal.Handler

var (
	managementFactory    ManagementHandlerFactory
	managementMinEdition licverify.Edition
	managementFrozen     bool
	proposalFactory      PermissionProposalHandlerFactory
)

func RegisterPermissionProposalHandler(factory PermissionProposalHandlerFactory) {
	if factory == nil || proposalFactory != nil {
		panic("rowfilter: invalid permission proposal handler registration")
	}
	proposalFactory = factory
}

func RegisterManagementHandler(min licverify.Edition, factory ManagementHandlerFactory) {
	if factory == nil {
		panic("rowfilter: RegisterManagementHandler(nil)")
	}
	if managementFrozen || managementFactory != nil {
		panic("rowfilter: management handler already registered or mounted")
	}
	if load() == nil {
		panic("rowfilter: management handler requires Enterprise resolver")
	}
	if min != licverify.EditionEnterprise {
		panic("rowfilter: management handler requires Enterprise edition")
	}
	entitlement.MustBeAssembling("rowfilter management")
	managementFactory = factory
	managementMinEdition = min
}

// ManagementGate runs before authentication so a below-Enterprise binary is
// externally indistinguishable from an unmounted Community route.
func ManagementGate() gin.HandlerFunc {
	min := managementMinEdition
	if min == "" {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		if entitlement.AtLeast(min) {
			c.Next()
			return
		}
		slog.Info("rowfilter: management route hidden, licence below Enterprise", "capability", Capability, "min_edition", string(min))
		c.Abort()
		c.Data(http.StatusNotFound, gin.MIMEPlain, []byte("404 page not found"))
	}
}

type managementOperatorContextKey struct{}
type managementAuditContextKey struct{}

type managementAuditHolder struct {
	result *ManagementAuditResult
}

func operatorIDFromRequest(request *http.Request) (string, bool) {
	operatorID, ok := request.Context().Value(managementOperatorContextKey{}).(string)
	return operatorID, ok && operatorID != ""
}

// ManagementOperatorID reads the authenticated operator attached by
// MountManagement. Core-to-EE adapters use it to preserve the operator's
// identity when a management request must consult another Core service.
func ManagementOperatorID(ctx context.Context) (string, bool) {
	operatorID, ok := ctx.Value(managementOperatorContextKey{}).(string)
	return operatorID, ok && operatorID != ""
}

func reportManagementAudit(request *http.Request, result ManagementAuditResult) {
	if request == nil {
		return
	}
	if holder, ok := request.Context().Value(managementAuditContextKey{}).(*managementAuditHolder); ok && holder != nil {
		copy := result
		holder.result = &copy
	}
}

// MountManagement returns false until the Enterprise implementation and the
// published-model resolver are both assembled. This is a fail-closed release
// gate: a management write surface without field validation is unsafe.
func MountManagement(group *gin.RouterGroup, services ManagementServices, resolveOperator func(*gin.Context) (string, bool), consumeAudit func(*gin.Context, ManagementAuditResult)) bool {
	managementFrozen = true
	if managementFactory == nil {
		return false
	}
	if group == nil || services == nil || resolveOperator == nil || consumeAudit == nil {
		panic("rowfilter: incomplete management route dependencies")
	}
	handler := managementFactory(services, operatorIDFromRequest, reportManagementAudit)
	if handler == nil {
		panic("rowfilter: management handler factory returned nil")
	}
	if proposalFactory != nil {
		permissionproposal.Register("row_filter", proposalFactory(services))
	}
	serve := func(c *gin.Context) {
		request := c.Request
		holder := &managementAuditHolder{}
		request = request.WithContext(context.WithValue(request.Context(), managementAuditContextKey{}, holder))
		if operatorID, ok := resolveOperator(c); ok {
			request = request.WithContext(context.WithValue(request.Context(), managementOperatorContextKey{}, operatorID))
		}
		handler.ServeHTTP(c.Writer, request)
		if holder.result != nil {
			consumeAudit(c, *holder.result)
		}
	}
	group.GET("/row-filter-policies", serve)
	group.PATCH("/row-filter-policies", serve)
	group.POST("/row-filter-policies/explain", serve)
	return true
}

func resetManagement() {
	managementFactory = nil
	managementMinEdition = ""
	managementFrozen = false
}
