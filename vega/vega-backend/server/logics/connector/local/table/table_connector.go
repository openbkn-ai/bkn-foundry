// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package table provides base implementation for relational database connectors.
package table

import (
	"fmt"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// ApplyResultField 用已确认的时间投影字段补充结果列类型和精度，列名沿用驱动返回值。
func ApplyResultField(column *interfaces.ColumnInfo, field *interfaces.Property) {
	if field.Type != "" {
		column.Type = field.Type
	}
	if field.OriginalType != "" && !strings.EqualFold(column.NativeType, field.OriginalType) {
		column.NativeType = field.OriginalType
	}
	fillResultDatetimePrecision(column, field)
}

func fillResultDatetimePrecision(column *interfaces.ColumnInfo, field *interfaces.Property) {
	if column.DatetimePrecision != nil || !interfaces.DataType_IsDate(column.Type) {
		return
	}
	if precision, ok := common.NumberAsInt64(field.Attributes["datetime_precision"]); ok && precision >= 0 && precision <= 9 {
		column.DatetimePrecision = new(int(precision))
	}
}

// PrepareQueryRowOptions 按最终投影准备列下标。sourceColumns 为投影覆盖前的驱动列，省略时沿用 columns。
func PrepareQueryRowOptions(columns, sourceColumns []interfaces.ColumnInfo, options interfaces.QueryRowOptions,
	binaryContentColumns map[string]bool) interfaces.QueryRowOptions {
	if sourceColumns == nil {
		sourceColumns = columns
	}
	contentMode := options.BinaryMode != nil && *options.BinaryMode == interfaces.BinaryModeContent
	useContentProjection := !options.RawSQL && contentMode && binaryContentColumns != nil
	indexes := &interfaces.QueryRowColumnIndexes{
		NormalColumns:         make([]int, 0, len(columns)),
		SourceColumnTypes:     make([]string, len(columns)),
		PreserveBinaryContent: options.RawSQL || contentMode,
	}
	for i, column := range columns {
		indexes.SourceColumnTypes[i] = sourceColumns[i].Type
		if interfaces.DataType_IsDate(column.Type) {
			indexes.TemporalColumns = append(indexes.TemporalColumns, i)
			continue
		}
		isBinary := column.Type == interfaces.DataType_Binary
		if useContentProjection {
			isBinary = binaryContentColumns[column.Name]
		}
		if isBinary {
			indexes.BinaryColumns = append(indexes.BinaryColumns, i)
		} else {
			indexes.NormalColumns = append(indexes.NormalColumns, i)
		}
	}
	options.QueryRowColumnIndexes = indexes
	return options
}

// NormalizeQueryResult 补充 JSON 列类型，处理明细 JSON 空值和未请求读取的 Binary。
func NormalizeQueryResult(result *interfaces.ResourceDataQueryResult,
	resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) {
	if result == nil || resource == nil || params == nil {
		return
	}
	fields := StructuredResultFields(resource, params)
	// 一些驱动通过文本类型传输 JSON，直接投影和分组列沿用资源的 JSON 类型。
	for i, column := range result.Columns {
		if field := fields[column.Name]; field != nil && field.Type == interfaces.DataType_Json {
			result.Columns[i].Type = field.Type
		}
	}
	if !isDetailQuery(params) {
		return
	}
	for _, field := range fields {
		if field.Type == interfaces.DataType_Json {
			for _, entry := range result.Entries {
				if value, exists := entry[field.Name]; exists {
					entry[field.Name] = common.JSONSourceValueText(value)
				}
			}
			continue
		}
		if field.Type != interfaces.DataType_Binary || params.BinaryMode != nil {
			continue
		}
		for _, entry := range result.Entries {
			if _, exists := entry[field.Name]; exists {
				entry[field.Name] = interfaces.ResourceValue{
					Mode:   interfaces.ResourceValueModeUnavailable,
					Reason: interfaces.ResourceValueReasonNotRequested,
				}
			}
		}
	}
}

// ValidateAggregateAlias 拒绝聚合列与同时输出的分组列重名，不限制未输出的源字段名。
func ValidateAggregateAlias(alias string, groups []*interfaces.GroupByItem) error {
	if alias == "" {
		return nil
	}
	for _, group := range groups {
		if group != nil && group.Property == alias {
			return interfaces.NewConditionBuildError("aggregate alias conflicts with a group field")
		}
	}
	return nil
}

// QuerySortFields 解析聚合值引用，并按分组顺序补齐并列排序；不修改调用方的排序参数。
func QuerySortFields(params *interfaces.ResourceDataQueryParams, aggregateAlias string) []*interfaces.SortField {
	fields := make([]*interfaces.SortField, 0, len(params.Sort)+len(params.GroupBy))
	covered := make(map[string]bool, len(params.Sort)+len(params.GroupBy))
	for _, field := range params.Sort {
		resolved := *field
		if aggregateAlias != "" && resolved.Field == "__value" {
			resolved.Field = aggregateAlias
		}
		fields = append(fields, &resolved)
		covered[resolved.Field] = true
	}
	for _, group := range params.GroupBy {
		if !covered[group.Property] {
			fields = append(fields, &interfaces.SortField{Field: group.Property, Direction: interfaces.ASC_DIRECTION})
			covered[group.Property] = true
		}
	}
	return fields
}

// QueryBinaryContentColumns 按实际投影确定需要保留二进制内容的结果列。
func QueryBinaryContentColumns(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) map[string]bool {
	columns := make(map[string]bool)
	if params.BinaryMode == nil || *params.BinaryMode != interfaces.BinaryModeContent {
		return columns
	}
	binaryFields := make(map[string]bool)
	for _, field := range resource.SchemaDefinition {
		if field != nil && field.Type == interfaces.DataType_Binary {
			binaryFields[field.Name] = true
		}
	}
	if params.Aggregation == nil && len(params.GroupBy) == 0 && params.Having == nil {
		return binaryFields
	}
	for _, group := range params.GroupBy {
		if group != nil && binaryFields[group.Property] {
			columns[group.Property] = true
		}
	}
	if agg := params.Aggregation; agg != nil && (agg.Aggr == "min" || agg.Aggr == "max") && binaryFields[agg.Property] {
		alias := agg.Alias
		if alias == "" {
			alias = "__value"
		}
		columns[alias] = true
	}
	return columns
}

// ValidateFilterability 使用外部解析的真实源列校验显式开启字段，缺列时返回错误。
func ValidateFilterability(resource *interfaces.Resource, connector interfaces.TableConnector, columns map[string]interfaces.TableColumnMeta) error {
	for _, property := range resource.SchemaDefinition {
		if property.Filterable == nil || !*property.Filterable {
			continue
		}
		name := property.OriginalName
		if name == "" {
			name = property.Name
		}
		column, exists := columns[name]
		if !exists {
			return interfaces.NewConditionBuildError("field %q does not exist in source column metadata", property.Name)
		}
		if column.Type == "" {
			return interfaces.NewConditionBuildError("cannot confirm filterability for field %q without source type metadata", property.Name)
		}
		if !connector.IsFilterable(&column) {
			return interfaces.NewConditionBuildError("field %q does not support filterable=true", property.Name)
		}
	}
	return nil
}

// ColumnMetadata 还原已加载资源中的源列元数据；缺失时返回 nil，损坏时返回错误。
func ColumnMetadata(r *interfaces.Resource) (map[string]interfaces.TableColumnMeta, error) {
	if r == nil || r.SourceMetadata == nil {
		return nil, nil //nolint:nilnil // 历史资源缺少列元数据是正常缺省状态。
	}
	raw, ok := r.SourceMetadata["columns"]
	if !ok {
		return nil, nil //nolint:nilnil // 历史资源缺少列元数据是正常缺省状态。
	}
	columns, ok := raw.([]interfaces.TableColumnMeta)
	if !ok {
		encoded, err := jsoncodec.Marshal(raw)
		if err != nil || jsoncodec.Unmarshal(encoded, &columns) != nil {
			return nil, fmt.Errorf("invalid stored source column metadata")
		}
	}
	if columns == nil {
		return nil, fmt.Errorf("invalid stored source column metadata")
	}
	result := make(map[string]interfaces.TableColumnMeta, len(columns))
	for _, column := range columns {
		result[column.Name] = column
	}
	return result, nil
}
