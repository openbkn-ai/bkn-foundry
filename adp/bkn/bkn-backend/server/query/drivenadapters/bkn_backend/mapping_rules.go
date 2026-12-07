// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package bkn_backend

import (
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// decodeRelationTypeMappingRules types a relation type's mapping rules by its kind.
func decodeRelationTypeMappingRules(relationType *interfaces.RelationType) error {
	if relationType == nil || relationType.MappingRules == nil {
		return nil
	}
	jsonData, err := jsoncodec.Marshal(relationType.MappingRules)
	if err != nil {
		return fmt.Errorf("derived Config Marshal error: %s", err.Error())
	}
	switch relationType.Type {
	case interfaces.RELATION_TYPE_DIRECT:
		var directMapping []interfaces.Mapping
		if err := jsoncodec.Unmarshal(jsonData, &directMapping); err != nil {
			return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
		}
		relationType.MappingRules = directMapping
		return nil
	case interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN:
		var filteredCrossJoin interfaces.FilteredCrossJoinMapping
		if err := jsoncodec.Unmarshal(jsonData, &filteredCrossJoin); err != nil {
			return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
		}
		relationType.MappingRules = &filteredCrossJoin
		return nil
	}
	if _, typed := relationType.MappingRules.(*interfaces.InDirectMapping); typed {
		return nil
	}
	if _, typed := relationType.MappingRules.(interfaces.InDirectMapping); typed {
		return nil
	}
	raw, isMap := relationType.MappingRules.(map[string]any)
	if !isMap {
		return nil
	}
	if _, indirect := raw["backing_data_source"]; !indirect {
		return nil
	}
	var indirectMapping interfaces.InDirectMapping
	if err := jsoncodec.Unmarshal(jsonData, &indirectMapping); err != nil {
		return fmt.Errorf("derived Config Unmarshal error: %s", err.Error())
	}
	relationType.MappingRules = &indirectMapping
	return nil
}
