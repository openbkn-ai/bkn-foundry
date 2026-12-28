// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0. See the LICENSE file in the project root for details.

package local_index

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/index"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
)

const datetimePrecisionAttribute = "datetime_precision"

// renderNewIndexMappings 校验新建或更新 mapping 所需的完整 Decimal 声明。
func renderNewIndexMappings(schema []*interfaces.Property) (map[string]any, error) {
	if err := ValidateIndexDecimalPrecision(schema); err != nil {
		return nil, err
	}
	return renderFieldMappings(schema)
}

// renderFieldMappings 将已准备的主字段及其 feature 转为 OpenSearch mapping。
func renderFieldMappings(schemaDefinition []*interfaces.Property) (map[string]any, error) {
	properties := map[string]any{}
	declaredFields := make(map[string]struct{}, len(schemaDefinition))
	for _, prop := range schemaDefinition {
		declaredFields[prop.Name] = struct{}{}
	}

	for _, prop := range schemaDefinition {
		if prop.Type == interfaces.DataType_Other {
			return nil, fmt.Errorf("unsupported schema field %q: type %s (original_type: %s)", prop.Name, prop.Type, prop.OriginalType)
		}
		fieldProps := map[string]any{"type": prop.OriginalType}
		if interfaces.DataType_HasDatePart(prop.Type) {
			if format, exists := prop.Attributes["format"]; exists {
				fieldProps["format"] = format
			}
		}
		if prop.Type == interfaces.DataType_Decimal {
			for _, attribute := range []string{"coerce", "scaling_factor"} {
				if value, exists := prop.Attributes[attribute]; exists {
					fieldProps[attribute] = value
				}
			}
		}

		if prop.Type == interfaces.DataType_Json {
			// 仅透传 schema 中显式记录的策略，历史字段缺省时不补写 enabled。
			if enabled, exists := prop.Attributes["enabled"]; exists {
				fieldProps["enabled"] = enabled
			}
			properties[prop.Name] = fieldProps
			continue
		}

		for _, feature := range prop.Features {
			if feature.FeatureType == interfaces.PropertyFeatureType_Fulltext {
				applyFulltextFeature(fieldProps, prop, feature)
				continue
			}
			switch feature.FeatureType {
			case interfaces.PropertyFeatureType_Keyword:
				applyKeywordFeature(fieldProps, prop, feature)
			case interfaces.PropertyFeatureType_Vector:
				if feature.Config != nil && prop.Type == interfaces.DataType_Vector {
					if dimension, exists := feature.Config["dimension"]; exists {
						fieldProps["dimension"] = dimension
					}
				}
			default:
				if feature.Config != nil {
					return nil, fmt.Errorf("unsupported feature type: %s", feature.FeatureType)
				}
			}
		}

		if prop.Type == interfaces.DataType_Vector {
			fieldProps["method"] = defaultVectorMethod()
		}
		if prop.Type == interfaces.DataType_Decimal {
			// Feature 配置不能覆盖数值编码或跳过非法数值。
			coerce, hasCoerce := prop.Attributes["coerce"]
			scale, hasScale := prop.Attributes["scaling_factor"]
			_, mappingHasScale := fieldProps["scaling_factor"]
			invalidInteger := hasCoerce && (fieldProps["coerce"] != coerce || mappingHasScale)
			invalidScaled := hasScale && fieldProps["scaling_factor"] != scale
			if (hasCoerce || hasScale) && (fieldProps["type"] != prop.OriginalType ||
				invalidInteger || invalidScaled || fieldProps["ignore_malformed"] == true || fieldProps["null_value"] != nil) {
				return nil, interfaces.NewDecimalIndexError(prop.Name, "unsafe_mapping_override")
			}
		}
		properties[prop.Name] = fieldProps
	}

	for _, prop := range schemaDefinition {
		if prop.Type != interfaces.DataType_String && prop.Type != interfaces.DataType_Text {
			continue
		}
		for _, feature := range prop.Features {
			if feature.FeatureType != interfaces.PropertyFeatureType_Vector || feature.RefProperty != "" {
				continue
			}
			generatedName := feature.FeatureName
			if _, exists := declaredFields[generatedName]; exists {
				return nil, fmt.Errorf("generated vector field %q conflicts with declared field", generatedName)
			}
			dimension, ok := feature.Config["dimension"]
			if !ok {
				return nil, fmt.Errorf("vector feature for field %q has no resolved dimension", prop.Name)
			}
			fieldMapping := map[string]any{
				"type":      "knn_vector",
				"dimension": dimension,
			}
			for key, value := range feature.Config {
				if key != "embedding_model" && key != "method" {
					fieldMapping[key] = value
				}
			}
			fieldMapping["method"] = defaultVectorMethod()
			properties[generatedName] = fieldMapping
		}
	}

	return properties, nil
}

// PrepareIndexSchema 根据源字段准备本地索引的主字段和 feature 配置。
func PrepareIndexSchema(resource *interfaces.Resource) ([]*interfaces.Property, error) {
	schema, err := resourceIndexSchema(resource)
	if err != nil {
		return nil, err
	}
	return prepareIndexProperties(schema)
}

func resourceIndexSchema(resource *interfaces.Resource) ([]*interfaces.Property, error) {
	if resource.Category == interfaces.ResourceCategoryTable {
		return tableSchemaWithColumnPrecision(resource)
	}
	return resource.SchemaDefinition, nil
}

func prepareIndexProperties(schema []*interfaces.Property) ([]*interfaces.Property, error) {
	prepared := make([]*interfaces.Property, 0, len(schema))
	for _, property := range schema {
		if property == nil {
			continue
		}
		field := *property
		field.OriginalName = property.Name
		field.OriginalType = fieldMappingType(property.Type)
		if property.Type == interfaces.DataType_LargeInteger {
			field.Type = interfaces.DataType_String
		}
		switch {
		case property.Type == interfaces.DataType_Decimal:
			config, err := ResolveDecimalIndexConfig(property, interfaces.TableColumnMeta{})
			if err != nil {
				return nil, err
			}
			if config.Precision > 0 {
				if err := ValidateDecimalIndexConfig(property.Name, config); err != nil {
					return nil, err
				}
			}
			field.Attributes = maps.Clone(property.Attributes)
			delete(field.Attributes, "coerce")
			delete(field.Attributes, "scaling_factor")
			if config.Precision > 0 {
				if config.Scale <= 0 {
					field.OriginalType = "long"
					field.Attributes["coerce"] = false
				} else {
					field.Attributes["scaling_factor"] = math.Pow10(config.Scale)
				}
			}
		case interfaces.DataType_HasDatePart(property.Type):
			mappingType, format, err := ResolveDateMappingTypeAndFormat(property)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", property.Name, err)
			}
			field.OriginalType = mappingType
			if property.Attributes["format"] != format {
				field.Attributes = make(map[string]any, len(property.Attributes)+1)
				maps.Copy(field.Attributes, property.Attributes)
				field.Attributes["format"] = format
			}
		}
		field.Features = slices.Clone(field.Features)
		for i, feature := range field.Features {
			switch {
			case field.Type == interfaces.DataType_String && feature.FeatureType == interfaces.PropertyFeatureType_Fulltext:
				field.Features[i].FeatureName = indexSubfieldName(property.Name, feature.FeatureName, interfaces.LocalIndexFulltextSubfieldName)
			case property.Type == interfaces.DataType_Text && feature.FeatureType == interfaces.PropertyFeatureType_Keyword:
				field.Features[i].FeatureName = indexSubfieldName(property.Name, feature.FeatureName, interfaces.LocalIndexKeywordSubfieldName)
			case (field.Type == interfaces.DataType_String || field.Type == interfaces.DataType_Text) &&
				feature.FeatureType == interfaces.PropertyFeatureType_Vector && feature.RefProperty == "":
				field.Features[i].FeatureName = VectorFieldName(property.Name)
			case field.Type == interfaces.DataType_Text && feature.FeatureType == interfaces.PropertyFeatureType_Fulltext,
				field.Type != interfaces.DataType_Text && field.Type != interfaces.DataType_Decimal &&
					feature.FeatureType == interfaces.PropertyFeatureType_Keyword:
				if configuredType, exists := feature.Config["type"]; exists {
					field.OriginalType, _ = configuredType.(string)
				}
			}
		}
		prepared = append(prepared, &field)
	}
	return prepared, nil
}

func indexSubfieldName(field, featureName, defaultName string) string {
	name := strings.TrimSpace(featureName)
	if name == "" {
		name = defaultName
	}
	return field + "." + strings.TrimPrefix(name, field+".")
}

func tableSchemaWithColumnPrecision(resource *interfaces.Resource) ([]*interfaces.Property, error) {
	columns, err := table.ColumnMetadata(resource)
	if err != nil {
		return nil, err
	}
	schema := slices.Clone(resource.SchemaDefinition)
	for i, property := range schema {
		if property == nil {
			continue
		}
		sourceName := property.OriginalName
		if sourceName == "" {
			sourceName = property.Name
		}
		column, exists := columns[sourceName]
		if !exists {
			continue
		}

		var precisionAttributes map[string]any
		switch property.Type {
		case interfaces.DataType_Decimal:
			if column.NumPrecision <= 0 {
				continue
			}
			// Decimal 使用源列声明，与主键对账和聚合保持一致。
			precisionAttributes = map[string]any{
				"precision": column.NumPrecision,
				"scale":     column.NumScale,
			}
		case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
			if _, hasPrecision := property.Attributes[datetimePrecisionAttribute]; hasPrecision {
				continue
			}
			precisionAttributes = map[string]any{
				datetimePrecisionAttribute: column.DatetimePrecision,
			}
		default:
			continue
		}

		prepared := *property
		prepared.Attributes = make(map[string]any, len(property.Attributes)+len(precisionAttributes))
		maps.Copy(prepared.Attributes, property.Attributes)
		maps.Copy(prepared.Attributes, precisionAttributes)
		schema[i] = &prepared
	}
	return schema, nil
}

// ResolveDateMappingTypeAndFormat returns the OpenSearch mapping for a calendar date or the field's declared datetime precision.
func ResolveDateMappingTypeAndFormat(property *interfaces.Property) (mappingType, mappingFormat string, err error) {
	if property.Type == interfaces.DataType_Date {
		return "date", index.DateOnlyFormat, nil
	}
	precision := int64(3)
	if value, exists := property.Attributes[datetimePrecisionAttribute]; exists {
		var valid bool
		precision, valid = common.NumberAsInt64(value)
		if !valid || precision < 0 || precision > 9 {
			return "", "", fmt.Errorf("attributes.%s must be an integer between 0 and 9", datetimePrecisionAttribute)
		}
	}
	if precision > 3 {
		return index.DateNanosType, index.DateNanosFormat, nil
	}
	return "date", index.DatetimeFormat, nil
}

// VectorFieldName returns the physical vector field generated by the active local index manager.
func VectorFieldName(field string) string {
	return field + interfaces.LocalIndexVectorFieldSuffix
}

func applyFulltextFeature(fieldProps map[string]any, property *interfaces.Property, feature interfaces.PropertyFeature) {
	config := feature.Config
	if analyzer, ok := config["analyzer"].(string); ok && strings.TrimSpace(analyzer) == "" {
		// 保留资源中的显式空配置，物理 mapping 省略 analyzer 以继承索引默认值。
		config = maps.Clone(config)
		delete(config, "analyzer")
	}
	switch property.Type {
	case interfaces.DataType_String:
		fieldName := strings.TrimPrefix(feature.FeatureName, property.Name+".")
		subfield := map[string]any{"type": "text"}
		maps.Copy(subfield, config)
		fields, ok := fieldProps["fields"].(map[string]any)
		if !ok {
			fields = map[string]any{}
			fieldProps["fields"] = fields
		}
		fields[fieldName] = subfield
	case interfaces.DataType_Text:
		maps.Copy(fieldProps, config)
	}
}

func applyKeywordFeature(fieldProps map[string]any, property *interfaces.Property, feature interfaces.PropertyFeature) {
	if property.Type != interfaces.DataType_Text {
		for key, value := range feature.Config {
			fieldProps[key] = value
		}
		return
	}
	fieldName := strings.TrimPrefix(feature.FeatureName, property.Name+".")
	fields, ok := fieldProps["fields"].(map[string]any)
	if !ok {
		fields = map[string]any{}
		fieldProps["fields"] = fields
	}
	subfield := map[string]any{"type": "keyword"}
	for key, value := range feature.Config {
		subfield[key] = value
	}
	fields[fieldName] = subfield
}

func defaultVectorMethod() map[string]any {
	return map[string]any{
		"name":       "hnsw",
		"engine":     "lucene",
		"space_type": "cosinesimil",
		"parameters": map[string]any{"ef_construction": 256, "m": 48},
	}
}

// fieldMappingType 与创建索引共用逻辑类型到物理映射类型的转换。
func fieldMappingType(dataType string) string {
	switch dataType {
	case interfaces.DataType_Integer:
		return "long"
	case interfaces.DataType_UnsignedInteger:
		return "unsigned_long"
	case interfaces.DataType_Float:
		return "double"
	case interfaces.DataType_Decimal:
		return "scaled_float"
	case interfaces.DataType_String, interfaces.DataType_LargeInteger, interfaces.DataType_Time:
		return "keyword"
	case interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
		return "date"
	case interfaces.DataType_Json:
		return "object"
	case interfaces.DataType_Vector:
		return "knn_vector"
	case interfaces.DataType_Point:
		return "geo_point"
	case interfaces.DataType_Shape:
		return "geo_shape"
	default:
		return dataType
	}
}

// queryFieldMappings 复用创建索引的最终 mapping，不继承源字段的索引开关。
func queryFieldMappings(schema []*interfaces.Property) (map[string]any, error) {
	properties := make([]*interfaces.Property, 0, len(schema))
	for _, property := range schema {
		if isQueryableFieldType(property.Type) {
			properties = append(properties, property)
		}
	}
	return renderFieldMappings(properties)
}

// CursorPrimaryKeyFields 返回可参与本地索引游标排序的主键字段。
func CursorPrimaryKeyFields(resource *interfaces.Resource) []string {
	fields, _ := cursorPrimaryKeySort(resource)
	return fields
}

// HasUniqueCursorSort 判断请求排序及补充的主键能否唯一定位本地索引文档。
func HasUniqueCursorSort(resource *interfaces.Resource, sort []*interfaces.SortField) bool {
	if cursorSortIncludesDocumentID(resource, sort) {
		return true
	}
	_, unique := cursorPrimaryKeySort(resource)
	return unique
}

func cursorSortIncludesDocumentID(resource *interfaces.Resource, sort []*interfaces.SortField) bool {
	if !slices.ContainsFunc(sort, func(item *interfaces.SortField) bool {
		return item != nil && item.Field == interfaces.FieldID
	}) {
		return false
	}
	// schema 声明的同名字段由连接器按业务字段解析。
	return !slices.ContainsFunc(resource.SchemaDefinition, func(property *interfaces.Property) bool {
		return property != nil && property.Name == interfaces.FieldID
	})
}

func cursorPrimaryKeySort(resource *interfaces.Resource) ([]string, bool) {
	if resource.IndexConfig == nil || len(resource.IndexConfig.PrimaryKeyFields) == 0 {
		return nil, false
	}
	keys := resource.IndexConfig.PrimaryKeyFields
	fields := make([]string, 0, len(keys))
	unique := true
	for _, key := range keys {
		i := slices.IndexFunc(resource.SchemaDefinition, func(property *interfaces.Property) bool {
			return property != nil && property.Name == key
		})
		if i < 0 || !interfaces.IndexConfig_IsPrimaryKeyType(resource.SchemaDefinition[i].Type) {
			unique = false
			continue
		}
		property := resource.SchemaDefinition[i]
		// 自定义 keyword 配置可能改变物理字段的排序能力。
		if slices.ContainsFunc(property.Features, func(feature interfaces.PropertyFeature) bool {
			return feature.FeatureType == interfaces.PropertyFeatureType_Keyword && len(feature.Config) > 0
		}) {
			unique = false
			continue
		}
		fields = append(fields, key)
		// 毫秒值可以排序，但无法区分同一毫秒内的不同日期时间主键。
		if property.Type == interfaces.DataType_Datetime || property.Type == interfaces.DataType_Timestamp {
			unique = false
		}
	}
	return fields, unique
}

// indexFieldMeta 将最终物理 mapping 转为连接器使用的字段元数据。
func indexFieldMeta(name string, mapping map[string]any) *interfaces.IndexFieldMeta {
	meta := &interfaces.IndexFieldMeta{Name: name, Attributes: make(map[string]any)}
	meta.Type, _ = mapping["type"].(string)
	for key, value := range mapping {
		if key != "type" && key != "fields" && key != "properties" {
			meta.Attributes[key] = value
		}
	}
	fields, _ := mapping["fields"].(map[string]any)
	names := make([]string, 0, len(fields))
	for fieldName := range fields {
		names = append(names, fieldName)
	}
	sort.Strings(names)
	for _, fieldName := range names {
		fieldMapping, _ := fields[fieldName].(map[string]any)
		subfield := indexFieldMeta(fieldName, fieldMapping)
		meta.SubFields = append(meta.SubFields, interfaces.IndexSubFieldMeta{
			Name:       subfield.Name,
			Type:       subfield.Type,
			Attributes: subfield.Attributes,
		})
	}
	return meta
}
