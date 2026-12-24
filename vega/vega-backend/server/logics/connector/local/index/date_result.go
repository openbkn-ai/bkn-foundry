// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package index

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// TemporalResultFieldTypes 按物理字段名提取含日期部分的字段类型。
func TemporalResultFieldTypes(schema []*interfaces.Property) map[string]string {
	var fieldTypes map[string]string
	for _, property := range schema {
		if property == nil || !interfaces.DataType_HasDatePart(property.Type) {
			continue
		}
		if fieldTypes == nil {
			fieldTypes = make(map[string]string)
		}
		name := property.OriginalName
		if name == "" {
			name = property.Name
		}
		fieldTypes[name] = property.Type
	}
	return fieldTypes
}

// TemporalResultFormats 提取托管索引字段声明的日期格式，未声明时使用 epoch_millis。
func TemporalResultFormats(schema []*interfaces.Property, output []string) map[string]string {
	var formats map[string]string
	for _, property := range schema {
		if property == nil || !interfaces.DataType_HasDatePart(property.Type) {
			continue
		}
		if len(output) > 0 && !slices.ContainsFunc(output, func(name string) bool {
			return property.Name == name || strings.HasPrefix(property.Name, name+".")
		}) {
			continue
		}
		name := property.OriginalName
		if name == "" {
			name = property.Name
		}
		format, _ := property.Attributes["format"].(string)
		if format == "" {
			format = EpochMillisFormat
		}
		if formats == nil {
			formats = make(map[string]string)
		}
		formats[name] = format
	}
	return formats
}

// FormatTemporalResultFields 按各字段的读取规则原地转换索引响应。
func FormatTemporalResultFields(source map[string]any, fieldTypes, formats map[string]string, location *time.Location) error {
	for name, format := range formats {
		if err := formatTemporalResultPath(source, name, fieldTypes[name], format, location); err != nil {
			return fmt.Errorf("format temporal result field %q: %w", name, err)
		}
	}
	return nil
}

// formatTemporalResultPath 原地更新查询结果中的平铺键、嵌套对象和数组。
func formatTemporalResultPath(value any, path, fieldType, format string, location *time.Location) error {
	switch node := value.(type) {
	case map[string]any:
		if cell, exists := node[path]; exists {
			formatted, err := formatTemporalResultValue(cell, fieldType, format, location)
			if err != nil {
				return err
			}
			node[path] = formatted
		}
		for split := strings.LastIndexByte(path, '.'); split > 0; split = strings.LastIndexByte(path[:split], '.') {
			if child, exists := node[path[:split]]; exists {
				if err := formatTemporalResultPath(child, path[split+1:], fieldType, format, location); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range node {
			if err := formatTemporalResultPath(item, path, fieldType, format, location); err != nil {
				return err
			}
		}
	}
	return nil
}

// FormatResultDatetime 按索引格式解码日期，转换到指定时区，并原地更新数组元素。
func FormatResultDatetime(value any, format string, location *time.Location) (any, error) {
	return formatTemporalResultValue(value, "", format, location)
}

func formatTemporalResultValue(value any, fieldType, format string, location *time.Location) (any, error) {
	if items, ok := value.([]any); ok {
		for i, item := range items {
			formatted, err := formatTemporalResultValue(item, fieldType, format, location)
			if err != nil {
				return nil, err
			}
			items[i] = formatted
		}
		return value, nil
	}
	instant, valid := ParseDateValue(value, format)
	if text, ok := value.(string); ok {
		if fieldType == interfaces.DataType_Date && (valid || format == EpochMillisFormat) {
			if date, err := time.Parse(time.DateOnly, text); err == nil {
				// 0.2.2 的历史纯日期仍按原日历日返回。
				return common.OnlyDate{Time: date}, nil
			}
		}
		if !valid && format == EpochMillisFormat {
			instant, valid = ParseRFC3339DateTime(text)
		}
	}
	if !valid {
		return value, nil
	}
	if fieldType == interfaces.DataType_Date {
		return DateInLocation(instant, location)
	}
	formatted, err := common.DateTimeInLocation(instant, location, false)
	if _, ok := errors.AsType[*interfaces.ServerTimeZoneError](err); ok {
		return nil, err
	}
	if err == nil {
		return common.MillisTime{Time: formatted}, nil
	}
	// 保留超出 RFC3339 可表示年份范围的源值。
	return value, nil
}

// DateInLocation 返回索引时刻在指定时区的日历日期。
func DateInLocation(instant time.Time, location *time.Location) (common.OnlyDate, error) {
	if location == nil {
		return common.OnlyDate{}, interfaces.NewServerTimeZoneError()
	}
	local := instant.In(location)
	if local.Year() < 1 || local.Year() > 9999 {
		return common.OnlyDate{}, fmt.Errorf("date is outside the supported calendar year range")
	}
	return common.OnlyDate{Time: local}, nil
}
