// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package datapolicy

import (
	"context"
	"net/http"

	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
)

type ManagementServices interface {
	ResolvePublishedObjectType(context.Context, string, string) (rowfilter.PublishedObjectType, error)
	GrantSubjectExists(context.Context, string, string) (bool, error)
	// Preview uses the trusted core identity and object permission in a read
	// snapshot. The paid resolver supplies the draft's row and column rules.
	Preview(context.Context, string, string, string, []string, Resolver) (Response, error)
}

type OperatorIDResolver func(*http.Request) string

type ManagementFactory func(ManagementServices, OperatorIDResolver) http.Handler

var managementFactory ManagementFactory

func RegisterManagement(factory ManagementFactory) {
	if factory == nil || managementFactory != nil || implementation.Load() == nil {
		panic("datapolicy: invalid management registration")
	}
	entitlement.MustBeAssembling("datapolicy management")
	managementFactory = factory
}

func ManagementHandler(services ManagementServices, operator OperatorIDResolver) http.Handler {
	if managementFactory == nil {
		return nil
	}
	return managementFactory(services, operator)
}

// ResolvePreview shares the validation and base clamp of the execution socket.
// The resolver receives no persisted controls because it evaluates a draft.
func ResolvePreview(ctx context.Context, tx *gorm.DB, request Request, resolver Resolver) (Response, error) {
	if !request.Edition.AtLeast(licverify.EditionEnterprise) {
		return Response{}, ErrResolverUnavailable
	}
	refs := make([]string, 0, len(request.Properties.Items))
	for _, item := range request.Properties.Items {
		refs = append(refs, item.ObjectTypeRef)
	}
	resolved, err := resolver.Resolve(ctx, tx, request, nil)
	if err != nil {
		return Response{}, err
	}
	rows, err := rowfilter.ValidateResolution(rowfilter.Request{Caller: request.Caller, ObjectTypeRefs: refs}, resolved.Rows)
	if err != nil {
		return Response{}, err
	}
	if err := clampBaseRows(request, &rows); err != nil {
		return Response{}, err
	}
	columns, err := permdata.ValidateResolution(request.Properties, resolved.Columns)
	if err != nil {
		return Response{}, err
	}
	return Response{Rows: rows, Columns: columns}, nil
}
