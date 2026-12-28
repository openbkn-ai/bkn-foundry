// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0. See the LICENSE file in the project root for details.

package local_index

import "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"

// GeneratedFields derives physical fields generated for a local index.
func (lim *localIndexManager) GeneratedFields(schemaDefinition []*interfaces.Property) (map[string]*interfaces.Property, error) {
	prepared, err := prepareIndexProperties(schemaDefinition)
	if err != nil {
		return nil, err
	}
	mappings, err := queryFieldMappings(prepared)
	if err != nil {
		return nil, err
	}
	return lim.generatedFields(prepared, mappings), nil
}

func (lim *localIndexManager) generatedFields(schema []*interfaces.Property, mappings map[string]any) map[string]*interfaces.Property {
	generated := map[string]*interfaces.Property{}
	for _, property := range schema {
		if property.Type != interfaces.DataType_String && property.Type != interfaces.DataType_Text {
			continue
		}
		for _, feature := range property.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector || feature.RefProperty != "" {
				continue
			}
			generatedName := feature.FeatureName
			mapping, _ := mappings[generatedName].(map[string]any)
			meta := indexFieldMeta(generatedName, mapping)
			filterable := lim.lic.IsFilterable(meta)
			generated[generatedName] = &interfaces.Property{
				Name:         generatedName,
				OriginalName: generatedName,
				OriginalType: meta.Type,
				Type:         interfaces.DataType_Vector,
				Filterable:   &filterable,
				Features: []interfaces.PropertyFeature{{
					FeatureType: interfaces.PropertyFeatureType_Vector,
					Config:      feature.Config,
				}},
			}
		}
	}
	return generated
}
