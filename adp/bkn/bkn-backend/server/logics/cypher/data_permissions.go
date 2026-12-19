// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

func (s *cypherQueryService) loadCombinedPermissions(ctx context.Context, request interfaces.CypherQuery, schema *Schema, query *Query) error {
	resolver, ok := s.ps.(queryinterfaces.DataPermissionsService)
	if !ok {
		return nil
	}
	objects := map[string]*interfaces.ObjectType{}
	var collect func(*Query)
	collect = func(stage *Query) {
		for _, child := range stage.stages() {
			collect(child)
		}
		for _, node := range stage.Pattern.Nodes {
			object, err := schema.ResolveLabel(node.Label)
			if err == nil {
				objects[object.OTID] = object
			}
		}
		for _, object := range untypedNeighbourTypes(stage, schema) {
			objects[object.OTID] = object
		}
	}
	collect(query)
	if len(objects) == 0 || len(objects) > queryinterfaces.MaxDataPermissionObjects {
		return nil
	}
	ids := make([]string, 0, len(objects))
	for id := range objects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if enricher, ok := s.schema.(interfaces.DataPermissionModelEnricher); ok &&
		(request.Branch == interfaces.MAIN_BRANCH || request.RunningVersion) {
		models := make([]*interfaces.ObjectType, 0, len(ids))
		for _, id := range ids {
			models = append(models, objects[id])
		}
		if err := enricher.EnrichDataPermissionModels(ctx, models); err != nil {
			return err
		}
	}
	items := make([]queryinterfaces.DataPermissionsRequestItem, 0, len(ids))
	total := 0
	for _, id := range ids {
		object := objects[id]
		names := make([]string, 0, len(object.DataProperties))
		for _, property := range object.DataProperties {
			if property != nil {
				names = append(names, property.Name)
			}
		}
		total += len(names)
		if len(names) > queryinterfaces.MaxDataPermissionPropertiesPerObject || total > queryinterfaces.MaxDataPermissionProperties {
			return nil
		}
		var version string
		if request.Branch == interfaces.MAIN_BRANCH || request.RunningVersion {
			raw, err := json.Marshal(object)
			if err != nil {
				return err
			}
			var model queryinterfaces.ObjectType
			if err := json.Unmarshal(raw, &model); err != nil {
				return err
			}
			token := request.Branch
			if token == interfaces.MAIN_BRANCH {
				token = ""
			}
			version, err = queryinterfaces.DataPolicyModelVersionForToken(token, model)
			if err != nil {
				return err
			}
		}
		items = append(items, queryinterfaces.DataPermissionsRequestItem{
			PropertyLevelsRequestItem: queryinterfaces.PropertyLevelsRequestItem{ObjectTypeRef: interfaces.KNChildResourceID(request.KNID, id), Properties: names},
			ModelVersion:              version,
		})
	}
	response, err := resolver.ResolveDataPermissions(ctx, items, "")
	if err != nil {
		return err
	}
	if len(response.Entries) != len(items) {
		return fmt.Errorf("incomplete combined Cypher data permission decision")
	}
	schema.rowDecisions = make(map[string]interfaces.RowFilterDecisionEntry, len(items))
	for i, entry := range response.Entries {
		id := ids[i]
		if entry.ObjectTypeRef != items[i].ObjectTypeRef {
			return fmt.Errorf("combined Cypher data permission shape mismatch")
		}
		properties := make(map[string]string, len(entry.Properties))
		for _, property := range entry.Properties {
			properties[property.Name] = string(property.Level)
		}
		schema.SetPropertyLevels(id, properties)
		// Both consumers use the same typed predicate wire contract.
		raw, err := json.Marshal(entry.RowFilterDecisionEntry)
		if err != nil {
			return err
		}
		var row interfaces.RowFilterDecisionEntry
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		schema.rowDecisions[entry.ObjectTypeRef] = row
	}
	return nil
}
