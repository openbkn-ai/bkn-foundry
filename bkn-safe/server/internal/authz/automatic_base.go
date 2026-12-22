// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
)

const automaticTemplateSource PolicySource = "automatic_template"

// loadAutomaticBase adds request-local exact allows to the existing grant
// index. Manual denies, edition gates, hierarchy and proxy checks continue
// through the same decision path. No Casbin policy rows are written.
func (en *Enforcer) loadAutomaticBase(ctx context.Context, accessorID string, idx *grantIndex, refs []string) error {
	if idx.automaticLoaded || idx.superAdmin || en.db == nil || !datapolicy.BaseAvailable(ctx, en.DecisionEdition()) {
		return nil
	}
	all := refs == nil
	if idx.automaticLoadedRefs == nil {
		idx.automaticLoadedRefs = map[string]bool{}
	}
	if !all {
		missing := make([]string, 0, len(refs))
		for _, ref := range refs {
			if !idx.automaticLoadedRefs[ref] {
				missing = append(missing, ref)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		refs = missing
	}
	roles, err := en.ImplicitRolesForAccessor(accessorID)
	if err != nil {
		return err
	}
	grants, err := datapolicy.ResolveBase(ctx, en.db, en.DecisionEdition(), rowfilter.Caller{UserID: accessorID, RoleIDs: roles}, refs)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if idx.automaticLoadedRefs[grant.ObjectTypeRef] {
			continue
		}
		object := obj("object_type", grant.ObjectTypeRef)
		idx.exact[object] = append(idx.exact[object], grantRow{object: object, act: grant.Operation, effect: EffectAllow, source: automaticTemplateSource})
	}
	for _, grant := range grants {
		if !idx.automaticLoadedRefs[grant.ObjectTypeRef] {
			idx.automaticGrants = append(idx.automaticGrants, grant)
		}
	}
	for _, ref := range refs {
		idx.automaticLoadedRefs[ref] = true
	}
	idx.automaticLoaded = all
	return nil
}
