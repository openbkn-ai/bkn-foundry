// Copyright openbkn.ai
// Copyright The kweaver-ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package bkn

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResourceIdentityBoundaries(t *testing.T) {
	t.Run("resource id", func(t *testing.T) {
		assert.Empty(t, validateIDString(strings.Repeat("a", 128)))
		assert.Contains(t, validateIDString(strings.Repeat("a", 129)), "must match")
		assert.Contains(t, validateIDString("_resource"), "must match")
		assert.Contains(t, validateIDString("resource@id"), "must match")
	})

	t.Run("resource name counts Unicode characters", func(t *testing.T) {
		assert.Empty(t, validateResourceName(strings.Repeat("名", 128)))
		assert.Contains(t, validateResourceName(strings.Repeat("名", 129)), "exceeds 128")
	})

	t.Run("property display names count Unicode characters", func(t *testing.T) {
		for _, name := range []string{
			strings.Repeat("a", 40),
			strings.Repeat("a", 41),
			strings.Repeat("名", 127),
			strings.Repeat("a名", 63) + "😀b",
		} {
			assert.Empty(t, validatePropertyDisplayName(name))
		}
		assert.Contains(t, validatePropertyDisplayName(strings.Repeat("😀", 129)), "exceeds 128")
		assert.Contains(t, validatePropertyDisplayName(""), "must not be empty")
	})

	t.Run("short non-property fields keep their existing limit", func(t *testing.T) {
		assert.Empty(t, validateFieldDisplayName(strings.Repeat("名", 40)))
		assert.Contains(t, validateFieldDisplayName(strings.Repeat("名", 41)), "exceeds 40")
		assert.NoError(t, validateTags([]string{strings.Repeat("名", 40)}))
		assert.Error(t, validateTags([]string{strings.Repeat("名", 41)}))
	})
}

func TestValidateNetwork_MissingID(t *testing.T) {
	net := &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "",
					Name: "X",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
			},
		},
	}
	res := ValidateNetwork(net)
	assert.False(t, res.OK())
	var found bool
	for _, e := range res.Errors {
		if e.Code == "missing_frontmatter_field" && e.Column == "id" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected missing_frontmatter_field on id, got %+v", res.Errors)
}

func TestValidateNetwork_InvalidIDFormat(t *testing.T) {
	net := &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "Bad_Upper",
					Name: "Bad",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
				DataProperties:           []*DataProperty{{Name: "k", Type: "string"}},
				PrimaryKeys:              []string{"k"},
				DisplayKey:               "k",
			},
		},
	}
	res := ValidateNetwork(net)
	assert.False(t, res.OK())
	var found bool
	for _, e := range res.Errors {
		if e.Code == "invalid_id" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected invalid_id, got %+v", res.Errors)
}

func TestValidateNetwork_InvalidEndpointRef(t *testing.T) {
	net := &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "a",
					Name: "A",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
			},
		},
		RelationTypes: []*BknRelationType{
			{
				BknRelationTypeFrontmatter: BknRelationTypeFrontmatter{
					Type: "relation_type",
					ID:   "r1",
					Name: "R",
				},
				Endpoint: Endpoint{
					Source: "a",
					Target: "missing_obj",
					Type:   "direct",
				},
			},
		},
	}
	res := ValidateNetwork(net)
	assert.False(t, res.OK())
	var found bool
	for _, e := range res.Errors {
		if e.Code == "invalid_endpoint_ref" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected invalid_endpoint_ref, got %+v", res.Errors)
}

func TestValidateRelationTypeDeep_DataViewRequiresResourceBacking(t *testing.T) {
	valid := &BknRelationType{
		Endpoint: Endpoint{Source: "source", Target: "target", Type: RELATION_MAPPING_TYPE_INDIRECT},
		MappingRules: &InDirectMappingRule{
			BackingDataSource:  &ResourceInfo{Type: DATA_SOURCE_TYPE_RESOURCE, ID: "resource-1"},
			SourceMappingRules: []MappingRule{{SourceProperty: "source_id", TargetProperty: "resource_source_id"}},
			TargetMappingRules: []MappingRule{{SourceProperty: "resource_target_id", TargetProperty: "target_id"}},
		},
	}
	result := &ValidationResult{}
	validateRelationTypeDeep(result, "relations/indirect.bkn", valid)
	assert.Empty(t, result.Errors)

	valid.MappingRules.(*InDirectMappingRule).BackingDataSource.Type = "data_view"
	result = &ValidationResult{}
	validateRelationTypeDeep(result, "relations/indirect.bkn", valid)
	assert.NotEmpty(t, result.Errors)
	assert.Equal(t, "backing_data_source", result.Errors[0].Column)
	assert.Contains(t, result.Errors[0].Message, `must be "resource"`)
}

func TestValidateNetwork_InvalidBoundObjectRef(t *testing.T) {
	net := &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "only_one",
					Name: "O",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
			},
		},
		ActionTypes: []*BknActionType{
			{
				BknActionTypeFrontmatter: BknActionTypeFrontmatter{
					Type: "action_type",
					ID:   "act1",
					Name: "Act",
				},
				BoundObject: "ghost",
			},
		},
	}
	res := ValidateNetwork(net)
	assert.False(t, res.OK())
	var found bool
	for _, e := range res.Errors {
		if e.Code == "invalid_bound_object_ref" {
			found = true
			break
		}
	}
	assert.True(t, found, "expected invalid_bound_object_ref, got %+v", res.Errors)
}

func TestValidateNetwork_RejectsRemovedMetricLogicProperty(t *testing.T) {
	net := &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "x",
					Name: "X",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
				DataProperties:           []*DataProperty{{Name: "k", DisplayName: "K", Type: "string"}},
				PrimaryKeys:              []string{"k"},
				DisplayKey:               "k",
				LogicProperties: []*LogicProperty{
					{
						Name:        "m1",
						DisplayName: "M",
						Type:        "metric",
						DataSource:  &ResourceInfo{Type: "metric", ID: "1", Name: "m"},
					},
				},
			},
		},
	}
	res := ValidateNetwork(net)
	assert.False(t, res.OK())
	assert.Contains(t, fmt.Sprintf("%+v", res.Errors), "type must be cypher")
	assert.Contains(t, fmt.Sprintf("%+v", res.Errors), "data_source.type must be cypher")
}

func TestValidateNetwork_PrimaryKeyTypes(t *testing.T) {
	for keyType, ok := range map[string]bool{"date": true, "Date": true, "datetime": true, "timestamp": true, "float": false, "time": false} {
		t.Run(keyType, func(t *testing.T) {
			net := networkWithLogicSource("cypher", &ResourceInfo{
				Type: "cypher", Statement: "MATCH (n:x {k: $id}) RETURN count(n)",
			})
			net.ObjectTypes[0].DataProperties[0].Type = keyType
			res := ValidateNetwork(net)
			assert.Equal(t, ok, !strings.Contains(fmt.Sprintf("%+v", res.Errors), `primary key "k" type`), "%+v", res.Errors)
		})
	}
}

// networkWithLogicSource builds a minimal valid network whose only logic property carries src.
func networkWithLogicSource(propType string, src *ResourceInfo) *BknNetwork {
	return &BknNetwork{
		BknNetworkFrontmatter: BknNetworkFrontmatter{
			Type: "knowledge_network",
			ID:   "net",
			Name: "Net",
		},
		ObjectTypes: []*BknObjectType{
			{
				BknObjectTypeFrontmatter: BknObjectTypeFrontmatter{
					Type: "object_type",
					ID:   "x",
					Name: "X",
				},
				HasDataPropertiesSection: true,
				HasKeysSection:           true,
				DataProperties:           []*DataProperty{{Name: "k", DisplayName: "K", Type: "string"}},
				PrimaryKeys:              []string{"k"},
				DisplayKey:               "k",
				LogicProperties: []*LogicProperty{
					{Name: "lp1", DisplayName: "LP1", Type: propType, DataSource: src},
				},
			},
		},
	}
}

func TestValidateNetwork_LogicPropertyCypherSourceOK(t *testing.T) {
	res := ValidateNetwork(networkWithLogicSource("cypher", &ResourceInfo{
		Type: "cypher", Statement: "MATCH (n:x {k: $id}) RETURN count(n)",
	}))
	assert.True(t, res.OK(), "expected valid cypher logic property, errors: %+v", res.Errors)
}

func TestValidateNetwork_LogicPropertyCypherNeedsStatement(t *testing.T) {
	res := ValidateNetwork(networkWithLogicSource("cypher", &ResourceInfo{Type: "cypher", Statement: "  "}))
	assert.False(t, res.OK())
	assert.Contains(t, fmt.Sprintf("%+v", res.Errors), "requires a statement")
}

func TestValidateNetwork_LogicPropertyCypherRejectsToolFields(t *testing.T) {
	res := ValidateNetwork(networkWithLogicSource("cypher", &ResourceInfo{
		Type: "cypher", Statement: "RETURN 1", BoxID: "box-1",
	}))
	assert.False(t, res.OK())
	assert.Contains(t, fmt.Sprintf("%+v", res.Errors), "are not used by a cypher data_source")
}

// The tool source is retired: a package that still carries one is refused with a message that
// says what to write instead.
func TestValidateNetwork_LogicPropertyToolSourceRetired(t *testing.T) {
	res := ValidateNetwork(networkWithLogicSource("tool", &ResourceInfo{
		Type: "tool", Name: "coupon_stats", BoxID: "box-1", ToolID: "tool-1", ResultPath: "$.result.rate_pct",
	}))
	assert.False(t, res.OK())
	assert.Contains(t, fmt.Sprintf("%+v", res.Errors), "the tool source is retired")
}

// The backend rejects the curly quotes ‘’“” in a tag; offline validation has to reject them too,
// or a network passes validate and then fails on push.
func TestValidateTags_RejectsCurlyQuotes(t *testing.T) {
	for _, tag := range []string{"“核心”", "‘核心’"} {
		assert.Error(t, validateTags([]string{tag}), tag)
	}
	assert.NoError(t, validateTags([]string{"核心", "主数据"}))
}
