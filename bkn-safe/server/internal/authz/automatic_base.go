// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

const automaticTemplateSource PolicySource = "automatic_template"

// loadAutomaticBase adds request-local exact allows and denies to the existing grant
// index. Manual rules, edition gates, hierarchy and proxy checks continue
// through the same decision path. No Casbin policy rows are written.
func (en *Enforcer) loadAutomaticBase(ctx context.Context, accessorID string, idx *grantIndex, refs []string) error {
	if idx.automaticLoaded || idx.superAdmin || en.db == nil {
		return nil
	}
	if err := en.loadDepartmentGrants(ctx, accessorID, idx); err != nil {
		return err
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
	var grants []datapolicy.BaseGrant
	if datapolicy.BaseAvailable(ctx, en.DecisionEdition()) {
		roles, err := en.ImplicitRolesForAccessor(accessorID)
		if err != nil {
			return err
		}
		grants, err = datapolicy.ResolveBase(ctx, en.db, en.DecisionEdition(), rowfilter.Caller{UserID: accessorID, RoleIDs: roles}, refs)
		if err != nil {
			return err
		}
	} else {
		// A published deny must not disappear when the Enterprise resolver
		// is unavailable. Restrict only objects with active deny templates.
		query := en.db.WithContext(ctx).Where("base_deny_managed = ? AND deleted = ?", true, false)
		if !all {
			query = query.Where("object_type_ref IN ?", refs)
		}
		var controls []model.ControlledObject
		if err := query.Find(&controls).Error; err != nil {
			return err
		}
		for _, control := range controls {
			for _, operation := range datapolicy.BaseOperations() {
				grants = append(grants, datapolicy.BaseGrant{ObjectTypeRef: control.ObjectTypeRef, Operation: operation, Effect: datapolicy.BaseEffectDeny})
			}
		}
	}
	for _, grant := range grants {
		if idx.automaticLoadedRefs[grant.ObjectTypeRef] {
			continue
		}
		object := obj("object_type", grant.ObjectTypeRef)
		idx.exact[object] = append(idx.exact[object], grantRow{object: object, act: grant.Operation, effect: grant.Effect, source: automaticTemplateSource})
	}
	for _, grant := range grants {
		if grant.BindingID != "" && !idx.automaticLoadedRefs[grant.ObjectTypeRef] {
			idx.automaticGrants = append(idx.automaticGrants, grant)
		}
	}
	for _, ref := range refs {
		idx.automaticLoadedRefs[ref] = true
	}
	idx.automaticLoaded = all
	return nil
}
