// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"context"
	"strings"

	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/datapolicy"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// The two scopes are separate subjects so editing one never replaces the other.
// These reserved keys stay internal to the policy store.
const (
	departmentPrefix     = "dept:"
	departmentTreePrefix = "dept-tree:"
)

func DepartmentAccessorID(id string, descendants bool) string {
	if descendants {
		return departmentTreePrefix + id
	}
	return departmentPrefix + id
}

func ParseDepartmentAccessorID(key string) (id string, descendants, ok bool) {
	if id, ok := strings.CutPrefix(key, departmentTreePrefix); ok {
		return id, true, true
	}
	id, ok = strings.CutPrefix(key, departmentPrefix)
	return id, false, ok
}

// DepartmentAccessors resolves live platform membership, independently of the
// business directory used by data filters. Only direct members match dept:.
func (en *Enforcer) DepartmentAccessors(ctx context.Context, userID string) ([]string, error) {
	if en.db == nil || userID == "" || userID == PublicAccessorID {
		return nil, nil
	}
	memberships, err := datapolicy.LocalMemberships(ctx, en.db, userID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var keys []string
	add := func(key string) {
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	for _, membership := range memberships {
		add(DepartmentAccessorID(membership.Department.ID, false))
		add(DepartmentAccessorID(membership.Department.ID, true))
		for _, ancestor := range membership.Ancestors {
			add(DepartmentAccessorID(ancestor.ID, true))
		}
	}
	return keys, nil
}

// Load the matching managed rules once per decision index. Use the grant
// ledger in the current transaction and keep distinct authors for explanations.
func (en *Enforcer) departmentPolicies(ctx context.Context, userID string) ([][]string, error) {
	if en.db == nil || !policySourceActive(PolicySourceProfessionalRule, en.DecisionEdition()) {
		return nil, nil
	}
	if _, _, reserved := ParseDepartmentAccessorID(userID); reserved {
		return nil, nil
	}
	query := en.db.WithContext(ctx).Model(&model.AuthorizationGrant{}).
		Where("policy_source = ? AND object LIKE ?", PolicySourceProfessionalRule, "object_type:%")
	var matched []string
	if err := query.Session(&gorm.Session{}).Where("accessor_id LIKE ? OR accessor_id LIKE ?", departmentPrefix+"%", departmentTreePrefix+"%").
		Limit(1).Pluck("accessor_id", &matched).Error; err != nil || len(matched) == 0 {
		return nil, err
	}
	keys, err := en.DepartmentAccessors(ctx, userID)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	var rows [][]string
	for start := 0; start < len(keys); start += 500 {
		var grants []model.AuthorizationGrant
		if err := query.Session(&gorm.Session{}).Select("accessor_id", "object", "operation", "effect").Distinct().
			Where("accessor_id IN ?", keys[start:min(start+500, len(keys))]).Find(&grants).Error; err != nil {
			return nil, err
		}
		for _, grant := range grants {
			rows = append(rows, []string{grant.AccessorID, grant.Object, grant.Operation, grant.Effect, string(PolicySourceProfessionalRule)})
		}
	}
	return rows, nil
}

func (en *Enforcer) loadDepartmentGrants(ctx context.Context, userID string, idx *grantIndex) error {
	if idx.departmentLoaded || idx.primarySubjectKind == "role" {
		return nil
	}
	rows, err := en.departmentPolicies(ctx, userID)
	if err != nil {
		return err
	}
	idx.departmentLoaded = true
	seen := map[string]bool{}
	for _, row := range rows {
		if !seen[row[0]] {
			idx.departmentSubjects = append(idx.departmentSubjects, row[0])
			seen[row[0]] = true
		}
		rule := grantRow{object: row[1], act: row[2], effect: row[3], source: PolicySourceProfessionalRule}
		idx.exact[rule.object] = append(idx.exact[rule.object], rule)
		idx.departmentGrants = append(idx.departmentGrants, rule)
	}
	return nil
}
