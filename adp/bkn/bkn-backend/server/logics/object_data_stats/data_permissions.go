// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_data_stats

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// Statistics compare model branches. A running branch can use the combined
// decision; a historical or draft branch deliberately has no valid mapping
// version, so Safe refuses a controlled object before any data is counted.
func (s *objectDataStatsService) combinedStats(ctx context.Context, req interfaces.ObjectDataStatsRequest, resolver queryinterfaces.DataPermissionsService) (*interfaces.ObjectDataStats, *interfaces.ObjectDataStats, error) {
	refs := []interfaces.ObjectTypeRef{req.Base, req.Target}
	objects := make([]*interfaces.ObjectType, len(refs))
	items := make([]queryinterfaces.DataPermissionsRequestItem, 0, len(refs))
	indexes := make([]int, len(refs))
	seen := map[string]int{}
	for i, ref := range refs {
		running, err := logics.ResolvePublishedBranch(ctx, ref.KNID, interfaces.KNBranchRequest{Branch: interfaces.MAIN_BRANCH})
		if err != nil {
			return nil, nil, err
		}
		branch := ref.Branch
		if branch == "" || branch == interfaces.MAIN_BRANCH {
			branch = running.Branch
		}
		actualRef := ref
		actualRef.Branch = branch
		object, err := s.loadSide(ctx, actualRef)
		if err != nil {
			return nil, nil, err
		}
		objects[i] = object
		names := make([]string, 0, len(object.DataProperties))
		for _, property := range object.DataProperties {
			if property != nil {
				names = append(names, property.Name)
			}
		}
		version := ""
		if branch == running.Branch {
			if enricher, ok := s.ots.(interfaces.DataPermissionModelEnricher); ok {
				if err := enricher.EnrichDataPermissionModels(ctx, []*interfaces.ObjectType{object}); err != nil {
					return nil, nil, err
				}
			}
			raw, err := json.Marshal(object)
			if err != nil {
				return nil, nil, err
			}
			var model queryinterfaces.ObjectType
			if err := json.Unmarshal(raw, &model); err != nil {
				return nil, nil, err
			}
			token := ""
			if running.Versioned {
				token = running.Branch
			}
			version, err = queryinterfaces.DataPolicyModelVersionForToken(token, model)
			if err != nil {
				return nil, nil, err
			}
		}
		key := interfaces.KNChildResourceID(ref.KNID, ref.OTID)
		if index, found := seen[key]; found {
			// The same logical object read from two different model versions
			// cannot be one combined decision. The guarded legacy endpoint
			// continues to support unmanaged comparisons.
			if items[index].ModelVersion != version {
				base, err := s.sideStats(ctx, req.Base)
				if err != nil {
					return nil, nil, err
				}
				target, err := s.sideStats(ctx, req.Target)
				return base, target, err
			}
			indexes[i] = index
			continue
		}
		indexes[i] = len(items)
		seen[key] = len(items)
		items = append(items, queryinterfaces.DataPermissionsRequestItem{
			PropertyLevelsRequestItem: queryinterfaces.PropertyLevelsRequestItem{ObjectTypeRef: key, Properties: names}, ModelVersion: version,
		})
	}
	response, err := resolver.ResolveDataPermissions(ctx, items, "")
	if err != nil {
		return nil, nil, err
	}
	if len(response.Entries) != len(items) {
		return nil, nil, fmt.Errorf("incomplete data statistics permission decision")
	}
	base, err := s.countSide(ctx, req.Base, objects[0], &response.Entries[indexes[0]])
	if err != nil {
		return nil, nil, err
	}
	target, err := s.countSide(ctx, req.Target, objects[1], &response.Entries[indexes[1]])
	return base, target, err
}
