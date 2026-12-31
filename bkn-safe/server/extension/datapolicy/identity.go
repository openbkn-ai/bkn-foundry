// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package datapolicy

import (
	"context"
	"errors"
	"sort"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
)

const (
	maxMembershipNodes = 10000
	maxMembershipDepth = 64
)

type DepartmentIdentity struct {
	ID   string
	Code string
}

type LocalMembership struct {
	Department DepartmentIdentity
	Ancestors  []DepartmentIdentity // parent first, excluding the direct department
}

// LocalMemberships retains each real direct membership and its own ancestor
// chain. It fails on incomplete or cyclic directory data, and reads only the
// user's reachable ancestors in bounded batched queries.
func LocalMemberships(ctx context.Context, tx *gorm.DB, userID string) ([]LocalMembership, error) {
	var links []model.UserDepartment
	if err := tx.WithContext(ctx).Where("user_id = ?", userID).
		Order("department_id").Limit(maxMembershipNodes + 1).Find(&links).Error; err != nil {
		return nil, err
	}
	if len(links) > maxMembershipNodes {
		return nil, errors.New("department membership limit exceeded")
	}
	frontier := make([]string, 0, len(links))
	for _, link := range links {
		frontier = append(frontier, link.DepartmentID)
	}
	nodes := make(map[string]model.Department)
	for depth := 0; len(frontier) != 0; depth++ {
		if depth >= maxMembershipDepth || len(frontier)+len(nodes) > maxMembershipNodes {
			return nil, errors.New("department ancestry limit exceeded")
		}
		var departments []model.Department
		if err := tx.WithContext(ctx).Where("id IN ?", frontier).Find(&departments).Error; err != nil {
			return nil, err
		}
		if len(departments) != len(frontier) {
			return nil, errors.New("incomplete department ancestry")
		}
		for _, department := range departments {
			nodes[department.ID] = department
		}
		next := make(map[string]struct{})
		for _, department := range departments {
			if department.ParentID != "" {
				if _, loaded := nodes[department.ParentID]; !loaded {
					next[department.ParentID] = struct{}{}
				}
			}
		}
		frontier = frontier[:0]
		for parent := range next {
			frontier = append(frontier, parent)
		}
		sort.Strings(frontier)
	}
	result := make([]LocalMembership, 0, len(links))
	for _, link := range links {
		department := nodes[link.DepartmentID]
		membership := LocalMembership{Department: DepartmentIdentity{ID: department.ID, Code: department.Code}}
		seen := map[string]bool{department.ID: true}
		for parent := department.ParentID; parent != ""; {
			if seen[parent] {
				return nil, errors.New("cyclic department ancestry")
			}
			seen[parent] = true
			node := nodes[parent]
			membership.Ancestors = append(membership.Ancestors, DepartmentIdentity{ID: node.ID, Code: node.Code})
			parent = node.ParentID
		}
		result = append(result, membership)
	}
	return result, nil
}
