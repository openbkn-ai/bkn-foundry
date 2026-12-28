// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See LICENSE-OPENBKN.txt in the project root for details.

package resource

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// validateFeatureConfigs 校验客户端提交的配置，保留可原样回传的探查属性和历史配置。
func validateFeatureConfigs(ctx context.Context, category string, current, requested []*interfaces.Property) error {
	if len(requested) == 0 {
		return nil
	}
	isIndex := category == interfaces.ResourceCategoryIndex
	previous := make(map[string]*interfaces.Property, len(current))
	for _, property := range current {
		if property != nil {
			previous[property.Name] = property
		}
	}
	for _, property := range requested {
		if property == nil {
			continue
		}
		old := previous[property.Name]
		if isIndex && old != nil && old.OriginalName != property.OriginalName {
			old = nil
		}
		for i := range property.Features {
			feature := &property.Features[i]
			matchSourceText := isIndex && isTextFeatureType(feature.FeatureType)
			saved := savedFeatureForUpdate(old, *feature, matchSourceText)
			if matchSourceText {
				// 探查标记由已保存的字段绑定和特征名称决定。
				feature.IsNative = saved != nil && saved.IsNative
				if isNativeTextFeature(*feature) {
					ref := saved.RefProperty
					if ref == property.Name {
						ref = ""
					}
					if feature.RefProperty != ref {
						return unsupportedResourceUpdateError(ctx, fmt.Sprintf("field %q native feature %q cannot change ref_property", property.Name, feature.FeatureName))
					}
				}
			}
			var savedConfig map[string]any
			if saved != nil {
				savedConfig = saved.Config
			}
			if isIndex && IsPhysicalIndexVector(old) && feature.FeatureType == interfaces.PropertyFeatureType_Vector && feature.RefProperty == "" {
				if err := normalizeIndexVectorBinding(ctx, old, feature, savedConfig); err != nil {
					return err
				}
			}
			if err := validateFeatureConfig(ctx, category, property.Name, *feature, savedConfig); err != nil {
				return err
			}
		}
	}
	return nil
}

func savedFeatureForUpdate(property *interfaces.Property, feature interfaces.PropertyFeature, matchSourceText bool) *interfaces.PropertyFeature {
	if property == nil {
		return nil
	}
	name := schemaFeatureNameWithDefault(feature)
	var business *interfaces.PropertyFeature
	for i := range property.Features {
		candidate := &property.Features[i]
		if candidate.FeatureType != feature.FeatureType {
			continue
		}
		if !matchSourceText {
			return candidate
		}
		if candidate.IsNative {
			if candidate.FeatureName == name {
				return candidate
			}
		} else if business == nil {
			business = candidate
		}
	}
	return business
}

func isNativeTextFeature(feature interfaces.PropertyFeature) bool {
	return feature.IsNative && isTextFeatureType(feature.FeatureType)
}

func isTextFeatureType(featureType string) bool {
	return featureType == interfaces.PropertyFeatureType_Keyword || featureType == interfaces.PropertyFeatureType_Fulltext
}

// IsPhysicalIndexVector 标识源索引中直接探查为 knn_vector 的属性。
func IsPhysicalIndexVector(prop *interfaces.Property) bool {
	return prop != nil && prop.Type == interfaces.DataType_Vector && prop.OriginalType == "knn_vector"
}

func indexVectorDimension(prop *interfaces.Property) (int64, bool) {
	dimension, known := common.NumberAsInt64(prop.Attributes["dimension"])
	return dimension, known && dimension > 0
}

func normalizeIndexVectorBinding(ctx context.Context, prop *interfaces.Property, feature *interfaces.PropertyFeature, saved map[string]any) error {
	feature.IsNative = false
	supplied, exists := feature.Config["dimension"]
	if !exists {
		return nil
	}
	physical, known := indexVectorDimension(prop)
	requested, valid := common.NumberAsInt64(supplied)
	legacy, hasLegacy := saved["dimension"]
	matchesPhysical := known && valid && requested == physical
	matchesLegacy := hasLegacy && common.JSONNumbersEqual(legacy, supplied)
	if !matchesPhysical && !matchesLegacy {
		return featureConfigError(ctx, prop.Name, feature.FeatureType, "dimension", "cannot override the source index dimension")
	}
	// 历史客户端可以原样回传旧副本，后续仅以探查的属性维度为准。
	feature.Config = maps.Clone(feature.Config)
	delete(feature.Config, "dimension")
	return nil
}

// preserveIndexFeatureOrder 维持原生 Index 的查询子字段优先级，新特征排在已有特征之后。
func preserveIndexFeatureOrder(stored, next []interfaces.PropertyFeature) []interfaces.PropertyFeature {
	if len(stored) == 0 || len(next) < 2 {
		return next
	}
	type featureKey struct {
		kind string
		name string
	}
	positions := make(map[featureKey]int, len(next))
	for i, feature := range next {
		positions[featureKey{feature.FeatureType, feature.FeatureName}] = len(stored) + i
	}
	for i, feature := range stored {
		positions[featureKey{feature.FeatureType, feature.FeatureName}] = i
	}
	ordered := slices.Clone(next)
	slices.SortStableFunc(ordered, func(left, right interfaces.PropertyFeature) int {
		return cmp.Compare(positions[featureKey{left.FeatureType, left.FeatureName}],
			positions[featureKey{right.FeatureType, right.FeatureName}])
	})
	return ordered
}

func validateFeatureConfig(ctx context.Context, category, field string, feature interfaces.PropertyFeature, saved map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(saved)) {
		if feature.FeatureType == interfaces.PropertyFeatureType_Vector && key == "dimension" {
			// 模型派生维度在解析有效模型时校验和写入。
			continue
		}
		if _, supplied := feature.Config[key]; !supplied {
			return featureConfigError(ctx, field, feature.FeatureType, key, "must be included when updating an existing feature")
		}
	}
	for _, key := range slices.Sorted(maps.Keys(feature.Config)) {
		value := feature.Config[key]
		switch {
		case feature.FeatureType == interfaces.PropertyFeatureType_Keyword && key == "ignore_above" &&
			category != interfaces.ResourceCategoryIndex:
			if limit, ok := positiveIntegerConfigValue(value); !ok || limit > interfaces.MaxKeywordIgnoreAbove {
				return featureConfigError(ctx, field, feature.FeatureType, key,
					fmt.Sprintf("must be an integer between 1 and %d", interfaces.MaxKeywordIgnoreAbove))
			}
		case feature.FeatureType == interfaces.PropertyFeatureType_Fulltext && key == "analyzer" &&
			category != interfaces.ResourceCategoryIndex,
			feature.FeatureType == interfaces.PropertyFeatureType_Vector && key == "embedding_model":
			if _, ok := value.(string); !ok {
				return featureConfigError(ctx, field, feature.FeatureType, key, "must be a string")
			}
		case feature.FeatureType == interfaces.PropertyFeatureType_Vector && key == "dimension":
			if _, ok := positiveIntegerConfigValue(value); !ok {
				return featureConfigError(ctx, field, feature.FeatureType, key, "must be a positive integer")
			}
		default:
			if old, exists := saved[key]; !exists || !common.JSONNumbersEqual(old, value) {
				return featureConfigError(ctx, field, feature.FeatureType, key, "cannot be set or changed")
			}
		}
	}
	return nil
}

func featureConfigError(ctx context.Context, field, featureType, key, detail string) error {
	return unsupportedResourceUpdateError(ctx, fmt.Sprintf("field %q %s feature config key %q %s", field, featureType, key, detail))
}

// IsFeatureSupported reports whether a Property type can generate a Feature type.
func IsFeatureSupported(propertyType string, featureType string) bool {
	switch propertyType {
	case interfaces.DataType_LargeInteger:
		return featureType == interfaces.PropertyFeatureType_Keyword
	case interfaces.DataType_String:
		return featureType == interfaces.PropertyFeatureType_Keyword ||
			featureType == interfaces.PropertyFeatureType_Fulltext ||
			featureType == interfaces.PropertyFeatureType_Vector
	case interfaces.DataType_Text:
		return featureType == interfaces.PropertyFeatureType_Keyword ||
			featureType == interfaces.PropertyFeatureType_Fulltext ||
			featureType == interfaces.PropertyFeatureType_Vector
	case interfaces.DataType_Vector:
		return featureType == interfaces.PropertyFeatureType_Vector
	default:
		return false
	}
}

// NormalizeSelfReferencingFeatures removes ref_property values that point to their own property.
//
// ref_property means that a feature attached to property A acts on field B. Pointing it back to A
// is redundant: capability derivation already falls back to the property itself when ref_property
// is empty (see VegaResourceIndexCaps in bkn-backend), so both forms are equivalent.
//
// The platform historically persisted legacy resources in this form, so normalize them instead of
// rejecting them. Apply normalization to both request and stored schemas; normalizing only one side
// makes their Features unequal, causing validateMutableSchemaUpdate to classify an ordinary edit as
// a build-related change, clear LocalIndexName, and invalidate an existing index.
func NormalizeSelfReferencingFeatures(props []*interfaces.Property) {
	for _, prop := range props {
		if prop == nil {
			continue
		}
		for i := range prop.Features {
			if prop.Features[i].RefProperty == prop.Name {
				prop.Features[i].RefProperty = ""
			}
		}
	}
}

// AddDefaultStringAndTextFeatures 将新提交的本地索引 Schema 补齐为当前特征契约。
// 历史 Schema 在读取和构建时不会通过该函数自动修复。
func AddDefaultStringAndTextFeatures(props []*interfaces.Property, indexConfig *interfaces.ResourceIndexConfig) {
	ignoreAbove := interfaces.DefaultTextKeywordIgnoreAbove
	if indexConfig != nil && indexConfig.DefaultKeywordIgnoreAbove != nil {
		ignoreAbove = *indexConfig.DefaultKeywordIgnoreAbove
	}
	for _, prop := range props {
		if prop.Type != interfaces.DataType_String &&
			prop.Type != interfaces.DataType_Text &&
			prop.Type != interfaces.DataType_LargeInteger {
			continue
		}
		if prop.Type != interfaces.DataType_LargeInteger &&
			!hasFeature(prop.Features, interfaces.PropertyFeatureType_Keyword) {
			prop.Features = append(prop.Features, interfaces.PropertyFeature{
				FeatureName: interfaces.LocalIndexKeywordSubfieldName,
				FeatureType: interfaces.PropertyFeatureType_Keyword,
				IsDefault:   true,
				Config:      map[string]any{"ignore_above": ignoreAbove},
			})
		} else {
			for i := range prop.Features {
				feature := &prop.Features[i]
				if feature.FeatureType != interfaces.PropertyFeatureType_Keyword {
					continue
				}
				if feature.Config == nil {
					feature.Config = map[string]any{}
				}
				if _, exists := feature.Config["ignore_above"]; !exists {
					feature.Config["ignore_above"] = ignoreAbove
				}
			}
		}
		if prop.Type == interfaces.DataType_Text && !hasFeature(prop.Features, interfaces.PropertyFeatureType_Fulltext) {
			prop.Features = append(prop.Features, interfaces.PropertyFeature{
				FeatureName: interfaces.LocalIndexFulltextSubfieldName,
				FeatureType: interfaces.PropertyFeatureType_Fulltext,
				IsDefault:   true,
			})
		}
	}
}

// FieldsWithoutRequiredDefaultFeatures 返回仍使用旧特征契约的本地索引字段。
func FieldsWithoutRequiredDefaultFeatures(props []*interfaces.Property) []string {
	var fields []string
	for _, prop := range props {
		missing := make([]string, 0, 2)
		if prop.Type == interfaces.DataType_String || prop.Type == interfaces.DataType_Text {
			keywordIndex := -1
			for i := range prop.Features {
				if prop.Features[i].FeatureType == interfaces.PropertyFeatureType_Keyword {
					keywordIndex = i
					break
				}
			}
			if keywordIndex < 0 {
				missing = append(missing, interfaces.PropertyFeatureType_Keyword)
			} else {
				limit, valid := positiveIntegerConfigValue(prop.Features[keywordIndex].Config["ignore_above"])
				if !valid || limit > interfaces.MaxKeywordIgnoreAbove {
					missing = append(missing, "keyword config.ignore_above")
				}
			}
		}
		if prop.Type == interfaces.DataType_Text && !hasFeature(prop.Features, interfaces.PropertyFeatureType_Fulltext) {
			missing = append(missing, interfaces.PropertyFeatureType_Fulltext)
		}
		if len(missing) > 0 {
			fields = append(fields, fmt.Sprintf("%s (%s)", prop.Name, strings.Join(missing, ", ")))
		}
	}
	return fields
}

func hasFeature(features []interfaces.PropertyFeature, featureType string) bool {
	for _, feature := range features {
		if feature.FeatureType == featureType {
			return true
		}
	}
	return false
}

// IsFeatureRefPropertyTypeSupported reports whether a referenced result Property
// has the type produced by a Feature.
func IsFeatureRefPropertyTypeSupported(propertyType string, featureType string) bool {
	switch featureType {
	case interfaces.PropertyFeatureType_Keyword:
		return propertyType == interfaces.DataType_String
	case interfaces.PropertyFeatureType_Fulltext:
		return propertyType == interfaces.DataType_Text
	case interfaces.PropertyFeatureType_Vector:
		return propertyType == interfaces.DataType_Vector
	default:
		return false
	}
}

// ValidateVectorFeatureReferences 校验向量引用只声明目标字段，模型和维度由目标字段自身配置拥有。
func ValidateVectorFeatureReferences(props []*interfaces.Property) error {
	return validateVectorFeatureReferences(props, false)
}

func validateVectorFeatureReferences(props []*interfaces.Property, isIndex bool) error {
	propsByName := make(map[string]*interfaces.Property, len(props))
	for _, prop := range props {
		if prop != nil {
			propsByName[prop.Name] = prop
		}
	}

	for _, prop := range props {
		if prop == nil {
			continue
		}
		for _, feature := range prop.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector || feature.RefProperty == "" {
				continue
			}
			if feature.RefProperty == prop.Name {
				continue
			}

			if len(feature.Config) > 0 {
				return fmt.Errorf("vector feature on field %q that references %q must not define config", prop.Name, feature.RefProperty)
			}

			refProp, exists := propsByName[feature.RefProperty]
			if !exists || refProp.Type != interfaces.DataType_Vector {
				return fmt.Errorf("vector feature on field %q references invalid vector field %q", prop.Name, feature.RefProperty)
			}
			_, ok := ownVectorDimension(refProp, isIndex)
			if !ok {
				return fmt.Errorf("referenced vector field %q must define its own positive integer dimension", refProp.Name)
			}
		}
	}
	return nil
}

func ownVectorDimension(prop *interfaces.Property, isIndex bool) (int64, bool) {
	if isIndex && IsPhysicalIndexVector(prop) {
		return indexVectorDimension(prop)
	}
	for _, feature := range prop.Features {
		if feature.FeatureType == interfaces.PropertyFeatureType_Vector {
			return positiveIntegerConfigValue(feature.Config["dimension"])
		}
	}
	return 0, false
}

func positiveIntegerConfigValue(value any) (int64, bool) {
	var dimension int64
	switch value := value.(type) {
	case int:
		dimension = int64(value)
	case int8:
		dimension = int64(value)
	case int16:
		dimension = int64(value)
	case int32:
		dimension = int64(value)
	case int64:
		dimension = value
	case uint:
		if uint64(value) > math.MaxInt64 {
			return 0, false
		}
		dimension = int64(value)
	case uint8:
		dimension = int64(value)
	case uint16:
		dimension = int64(value)
	case uint32:
		dimension = int64(value)
	case uint64:
		if value > math.MaxInt64 {
			return 0, false
		}
		dimension = int64(value)
	case float32:
		floatValue := float64(value)
		if math.IsNaN(floatValue) || math.IsInf(floatValue, 0) || math.Trunc(floatValue) != floatValue || floatValue > math.MaxInt64 {
			return 0, false
		}
		dimension = int64(floatValue)
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value > math.MaxInt64 {
			return 0, false
		}
		dimension = int64(value)
	case json.Number:
		integer, err := value.Int64()
		if err == nil {
			dimension = integer
			break
		}
		floatValue, err := value.Float64()
		if err != nil || math.IsNaN(floatValue) || math.IsInf(floatValue, 0) || math.Trunc(floatValue) != floatValue || floatValue > math.MaxInt64 {
			return 0, false
		}
		dimension = int64(floatValue)
	default:
		return 0, false
	}
	return dimension, dimension > 0
}
