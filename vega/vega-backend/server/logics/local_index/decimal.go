// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package local_index

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
)

// TableColumnMetadata 为 Decimal 读取源列元数据。Dataset、API 和视图使用字段声明的精度。
func TableColumnMetadata(resource *interfaces.Resource) (map[string]interfaces.TableColumnMeta, error) {
	if resource != nil && (resource.Category == interfaces.ResourceCategoryDataset ||
		resource.Category == interfaces.ResourceCategoryAPI || resource.Category == interfaces.ResourceCategoryLogicalView) {
		return nil, nil //nolint:nilnil // 没有物理表列。
	}
	return table.ColumnMetadata(resource)
}

// NormalizeDecimalBuildKey converts an exact source value to the integer key format.
func NormalizeDecimalBuildKey(field string, value any) (int64, error) {
	switch typed := value.(type) {
	case string:
		value = json.Number(typed)
	case []byte:
		value = json.Number(typed)
	case float32, float64:
		return 0, interfaces.NewDecimalIndexError(field, "unsafe_integer_input")
	}
	if integer, ok := common.NumberAsInt64(value); ok {
		return integer, nil
	}
	text, ok := value.(json.Number)
	if !ok {
		return 0, interfaces.NewDecimalIndexError(field, "invalid_value")
	}
	number, err := parseDecimalText(field, text.String())
	if err != nil {
		return 0, err
	}
	if !number.IsInteger() {
		return 0, interfaces.NewDecimalIndexError(field, "value_out_of_range")
	}
	integer := number.BigInt()
	if !integer.IsInt64() {
		return 0, interfaces.NewDecimalIndexError(field, "value_out_of_range")
	}
	return integer.Int64(), nil
}

// NormalizeKeyValue normalizes request and checkpoint values for fields admitted as build keys.
func NormalizeKeyValue(field, dataType string, value any) (any, error) {
	if dataType == interfaces.DataType_Decimal {
		switch value.(type) {
		case json.Number, int64:
			return NormalizeDecimalBuildKey(field, value)
		default:
			return nil, interfaces.NewDecimalIndexError(field, "invalid_value")
		}
	}
	return interfaces.NormalizeIndexKeyValue(value, dataType)
}

// ResolveDecimalIndexConfig 解析元数据，不缩小源端可查询的 DECIMAL 类型范围。
// 源列元数据优先，其次是字段显式声明的 precision 和 scale。
// 未知精度返回 precision=0，只有实际创建/使用托管索引时才拒绝。
func ResolveDecimalIndexConfig(property *interfaces.Property, column interfaces.TableColumnMeta) (*interfaces.DecimalIndexConfig, error) {
	config := &interfaces.DecimalIndexConfig{}
	precision, hasPrecision := property.Attributes["precision"]
	scale, hasScale := property.Attributes["scale"]
	switch {
	case column.NumPrecision > 0:
		config.Precision, config.Scale = column.NumPrecision, column.NumScale
	case hasPrecision || hasScale:
		p, validPrecision := common.NumberAsInt64(precision)
		s, validScale := common.NumberAsInt64(scale)
		if !hasPrecision || !hasScale || !validPrecision || !validScale || p < 1 || p > math.MaxInt || s < math.MinInt32 {
			return nil, interfaces.NewDecimalIndexError(property.Name, "invalid_precision_scale")
		}
		config.Precision, config.Scale = int(p), int(s)
	}
	return config, nil
}

// ValidateDecimalIndexConfig 只校验声明和缩放因子，实际值的编码能力在写入时判断。
func ValidateDecimalIndexConfig(field string, config *interfaces.DecimalIndexConfig) error {
	if config.Precision == 0 {
		return interfaces.NewDecimalIndexError(field, "missing_precision_scale")
	}
	if config.Precision < 1 || config.Scale < math.MinInt32 {
		return interfaces.NewDecimalIndexError(field, "invalid_precision_scale")
	}
	factor := math.Pow10(max(config.Scale, 0))
	if math.IsInf(factor, 0) || factor <= 0 {
		return interfaces.NewDecimalIndexError(field, "unsupported_scaling_factor")
	}
	return nil
}

// ValidateIndexDecimalPrecision 在写入索引或安装 mapping 前校验准备好的 Decimal 字段。
func ValidateIndexDecimalPrecision(schema []*interfaces.Property) error {
	for _, property := range schema {
		if property.Type != interfaces.DataType_Decimal {
			continue
		}
		config, err := ResolveDecimalIndexConfig(property, interfaces.TableColumnMeta{})
		if err != nil {
			return err
		}
		if err := ValidateDecimalIndexConfig(property.Name, config); err != nil {
			return err
		}
	}
	return nil
}

// DecimalIndexSchema 在传入的 schema 中原地补齐 Decimal 字段的缩放元数据。
func DecimalIndexSchema(schema []*interfaces.Property, columns map[string]interfaces.TableColumnMeta) ([]*interfaces.Property, error) {
	for _, property := range schema {
		if property.Type != interfaces.DataType_Decimal {
			continue
		}
		if err := setDecimalIndexAttributes(property, columns[property.OriginalName]); err != nil {
			return nil, err
		}
	}
	return schema, nil
}

func setDecimalIndexAttributes(property *interfaces.Property, column interfaces.TableColumnMeta) error {
	config, err := ResolveDecimalIndexConfig(property, column)
	if err != nil {
		return err
	}
	if err := ValidateDecimalIndexConfig(property.Name, config); err != nil {
		return err
	}
	if property.Attributes == nil {
		property.Attributes = make(map[string]any, 2)
	}
	property.Attributes["precision"] = config.Precision
	property.Attributes["scale"] = config.Scale
	return nil
}

// ValidateDecimalDocument 校验声明和实际值，不修改调用方文档。
func ValidateDecimalDocument(resource *interfaces.Resource, document map[string]any) error {
	_, err := EncodeDecimalDocument(resource, document)
	return err
}

// EncodeDecimalDocument 在副本中将整数 Decimal 精确编码为 int64；正 scale 保留原值。
// 已校验的构建键必须是非空的精确整数来源。
// 任一字段失败时不返回部分文档，也不修改原始 map 或多值数组。
func EncodeDecimalDocument(resource *interfaces.Resource, document map[string]any, keyFields ...string) (map[string]any, error) {
	result := make(map[string]any, len(document))
	for name, value := range document {
		result[name] = value
	}
	columns, err := TableColumnMetadata(resource)
	if err != nil {
		return nil, err
	}
	for _, property := range resource.SchemaDefinition {
		if property.Type != interfaces.DataType_Decimal {
			continue
		}
		value := document[property.Name]
		switch typed := value.(type) {
		case nil, []any:
			if slices.Contains(keyFields, property.Name) {
				return nil, interfaces.NewDecimalIndexError(property.Name, "invalid_value")
			}
		case float32, float64:
			if slices.Contains(keyFields, property.Name) {
				return nil, interfaces.NewDecimalIndexError(property.Name, "unsafe_integer_input")
			}
		case []byte:
			if slices.Contains(keyFields, property.Name) {
				value = string(typed)
			}
		}
		if value == nil {
			continue
		}
		config, err := ResolveDecimalIndexConfig(property, columns[property.OriginalName])
		if err != nil {
			return nil, err
		}
		if err := ValidateDecimalIndexConfig(property.Name, config); err != nil {
			return nil, err
		}
		factor := math.Pow10(max(config.Scale, 0))
		if values, ok := value.([]any); ok {
			encoded := make([]any, len(values))
			for i, item := range values {
				if item != nil {
					encoded[i], err = encodeDecimalValue(property.Name, config, factor, item)
					if err != nil {
						return nil, err
					}
				}
			}
			result[property.Name] = encoded
		} else {
			result[property.Name], err = encodeDecimalValue(property.Name, config, factor, value)
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func encodeDecimalValue(field string, config *interfaces.DecimalIndexConfig, factor float64, value any) (any, error) {
	precision, scale := config.Precision, config.Scale
	if precision < 1 || scale < math.MinInt32 {
		return nil, interfaces.NewDecimalIndexError(field, "invalid_precision_scale")
	}
	if scale > 308 {
		return nil, interfaces.NewDecimalIndexError(field, "unsupported_scaling_factor")
	}
	var text string
	switch v := value.(type) {
	case string:
		text = v
	case json.Number:
		text = string(v)
	case float64:
		if scale <= 0 && math.Abs(v) > 0x1p53 {
			return nil, interfaces.NewDecimalIndexError(field, "unsafe_integer_input")
		}
		text = strconv.FormatFloat(v, 'g', -1, 64)
	case float32:
		if scale <= 0 && math.Abs(float64(v)) > 0x1p24 {
			return nil, interfaces.NewDecimalIndexError(field, "unsafe_integer_input")
		}
		text = strconv.FormatFloat(float64(v), 'g', -1, 32)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		text = fmt.Sprint(v)
	default:
		return nil, interfaces.NewDecimalIndexError(field, "invalid_value")
	}
	number, err := parseDecimalText(field, text)
	if err != nil {
		return nil, err
	}
	if scale < -19 {
		if !number.IsZero() {
			return nil, interfaces.NewDecimalIndexError(field, "value_out_of_range")
		}
		return int64(0), nil
	}
	scaled := number.Shift(int32(scale))
	encodedInteger := number.Shift(int32(max(scale, 0)))
	if !scaled.Equal(scaled.Truncate(0)) || encodedInteger.LessThan(decimal.NewFromInt(math.MinInt64)) || encodedInteger.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return nil, interfaces.NewDecimalIndexError(field, "value_out_of_range")
	}
	// long 最多 19 位；更大的声明精度无需构造可能极大的 10^precision。
	if precision < 19 && scaled.Abs().GreaterThanOrEqual(decimal.New(1, int32(precision))) {
		return nil, interfaces.NewDecimalIndexError(field, "value_out_of_range")
	}
	if scale <= 0 {
		// 已用 Decimal 验证整数、源端定标和 int64 范围，转换不能经过 double。
		return number.IntPart(), nil
	}
	floating, err := strconv.ParseFloat(text, 64)
	scaledFloat := floating * factor
	if err != nil || math.IsNaN(scaledFloat) || scaledFloat >= 0x1p63 || scaledFloat < -0x1p63 {
		return nil, interfaces.NewDecimalIndexError(field, "unsafe_scaled_value")
	}
	// OpenSearch 使用 Java Math.round：半值向正无穷方向舍入。
	rounded := math.Floor(scaledFloat)
	if scaledFloat-rounded >= 0.5 {
		rounded++
	}
	encoded := int64(rounded)
	if !scaled.Equal(decimal.NewFromInt(encoded)) {
		return nil, interfaces.NewDecimalIndexError(field, "unsafe_scaled_value")
	}
	// doc values 将 long 乘以缩放因子的倒数。按声明小数位恢复后也必须与原值一致。
	decoded := float64(encoded) * (1 / factor)
	if !decimal.NewFromFloat(decoded).Round(int32(scale)).Equal(number) {
		return nil, interfaces.NewDecimalIndexError(field, "unsafe_scaled_value")
	}
	return value, nil
}

func parseDecimalText(field, text string) (decimal.Decimal, error) {
	// Limit text length and exponent before performing any power-of-ten expansion.
	if len(text) == 0 || len(text) > 1024 || strings.TrimSpace(text) != text {
		return decimal.Zero, interfaces.NewDecimalIndexError(field, "invalid_value")
	}
	if index := strings.IndexAny(text, "eE"); index >= 0 {
		exponent, err := strconv.ParseInt(text[index+1:], 10, 32)
		if err != nil || exponent < -1024 || exponent > 1024 {
			return decimal.Zero, interfaces.NewDecimalIndexError(field, "invalid_value")
		}
	}
	number, err := decimal.NewFromString(text)
	if err != nil {
		return decimal.Zero, interfaces.NewDecimalIndexError(field, "invalid_value")
	}
	return number, nil
}

// decimalAggregateConfig 读取已准备的字段精度，用于按输入 scale 归一化聚合结果。
func decimalAggregateConfig(schema []*interfaces.Property, params *interfaces.ResourceDataQueryParams) (interfaces.DecimalIndexConfig, error) {
	if params == nil || params.Aggregation == nil {
		return interfaces.DecimalIndexConfig{}, nil
	}
	aggregation := params.Aggregation
	if aggregation.Aggr != "sum" && aggregation.Aggr != "min" && aggregation.Aggr != "max" {
		return interfaces.DecimalIndexConfig{}, nil
	}
	for _, property := range schema {
		if property.Name != aggregation.Property || property.Type != interfaces.DataType_Decimal {
			continue
		}
		config, err := ResolveDecimalIndexConfig(property, interfaces.TableColumnMeta{})
		if err != nil {
			return interfaces.DecimalIndexConfig{}, err
		}
		if err := ValidateDecimalIndexConfig(property.Name, config); err != nil {
			return interfaces.DecimalIndexConfig{}, err
		}
		config.Scale = max(config.Scale, 0)
		return *config, nil
	}
	return interfaces.DecimalIndexConfig{}, nil
}

// normalizeDecimalAggregate 与引擎内 Decimal HAVING 使用相同的 HALF_UP 和字段 scale。
func normalizeDecimalAggregate(config interfaces.DecimalIndexConfig, params *interfaces.ResourceDataQueryParams, result *interfaces.ResourceDataQueryResult) error {
	if config.Precision == 0 {
		return nil
	}
	scale := config.Scale
	if scale < 0 || scale > 308 {
		return interfaces.NewDecimalIndexError(params.Aggregation.Property, "unsupported_scaling_factor")
	}
	alias := params.Aggregation.Alias
	if alias == "" {
		alias = "__value"
	}
	for _, entry := range result.Entries {
		value := entry[alias]
		if value == nil {
			continue
		}
		number, err := decimal.NewFromString(fmt.Sprint(value))
		if err != nil {
			return interfaces.NewDecimalIndexError(params.Aggregation.Property, "invalid_aggregate_value")
		}
		entry[alias] = json.Number(number.Round(int32(scale)).String())
	}
	return nil
}
