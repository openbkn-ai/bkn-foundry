// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package datapolicy

import (
	"context"
	"errors"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"
)

// BaseGrant is an exact object operation rule from a matched published template.
type BaseGrant struct {
	ObjectTypeRef string
	Operation     string
	BindingID     string
	Effect        string
}

const (
	BaseEffectAllow = "allow"
	BaseEffectDeny  = "deny"
)

// BaseResolver is an optional capability of the Enterprise datapolicy resolver.
// It reads identity and configuration through the Core-owned decision snapshot.
type BaseResolver interface {
	ResolveBase(context.Context, *gorm.DB, rowfilter.Caller, []string) ([]BaseGrant, error)
}

var baseOperations = []string{"view_detail", "query_data", "modify", "delete"}

func BaseOperations() []string                 { return slices.Clone(baseOperations) }
func ValidBaseOperation(operation string) bool { return slices.Contains(baseOperations, operation) }

type previewBaseKey struct{}

// WithPreviewBase is used only by the trusted draft preview service. Normal
// authorization always resolves the published configuration.
func WithPreviewBase(ctx context.Context, resolver Resolver) context.Context {
	if base, ok := resolver.(BaseResolver); ok {
		return context.WithValue(ctx, previewBaseKey{}, base)
	}
	return ctx
}

// BaseAvailable avoids directory and configuration work on Community builds and
// during startup before the Enterprise provider has been registered.
func BaseAvailable(ctx context.Context, edition licverify.Edition) bool {
	if !edition.AtLeast(licverify.EditionEnterprise) {
		return false
	}
	if _, ok := ctx.Value(previewBaseKey{}).(BaseResolver); ok {
		return true
	}
	if registered := implementation.Load(); registered != nil {
		_, ok := registered.resolver.(BaseResolver)
		return ok
	}
	return false
}

func ResolveBase(ctx context.Context, db *gorm.DB, edition licverify.Edition, caller rowfilter.Caller, refs []string) ([]BaseGrant, error) {
	if db == nil || !edition.AtLeast(licverify.EditionEnterprise) {
		return nil, nil
	}
	var resolver BaseResolver
	if preview, ok := ctx.Value(previewBaseKey{}).(BaseResolver); ok {
		resolver = preview
	} else if registered := implementation.Load(); registered != nil {
		resolver, _ = registered.resolver.(BaseResolver)
	}
	if resolver == nil {
		return nil, nil
	}
	var user model.User
	err := db.WithContext(ctx).Where("id = ? AND enabled = ?", caller.UserID, true).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if user.AccountType == model.AccountTypeApp || user.AccountType == model.AccountTypeContactor {
		return nil, nil
	}
	active, err := identity.AccountAccessAtEdition(db.WithContext(ctx), user.ID, edition)
	if err != nil || !active {
		return nil, err
	}
	grants, err := resolver.ResolveBase(ctx, db, caller, refs)
	if err != nil {
		return nil, err
	}
	grants = slices.Clone(grants)
	for i := range grants {
		grant := &grants[i]
		if grant.Effect == "" {
			grant.Effect = BaseEffectAllow
		}
		if grant.Effect != BaseEffectAllow && grant.Effect != BaseEffectDeny {
			return nil, errors.New("invalid automatic object operation effect")
		}
		if !rowfilter.ValidObjectTypeRef(grant.ObjectTypeRef) || !ValidBaseOperation(grant.Operation) || grant.BindingID == "" || (refs != nil && !slices.Contains(refs, grant.ObjectTypeRef)) {
			return nil, errors.New("invalid automatic object operation grant")
		}
	}
	return grants, nil
}
