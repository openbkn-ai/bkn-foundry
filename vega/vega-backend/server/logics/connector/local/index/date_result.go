// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package index

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// ErrDateYearOutOfRange identifies a date outside the calendar response format.
var ErrDateYearOutOfRange = errors.New("date is outside the supported calendar year range")

// TemporalResultProperties 按物理字段名提取托管索引的日期字段及其读取格式。
func TemporalResultProperties(schema []*interfaces.Property, output []string) map[string]*interfaces.Property {
	var properties map[string]*interfaces.Property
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
		resolved := *property
		resolved.Attributes = make(map[string]any, len(property.Attributes)+1)
		maps.Copy(resolved.Attributes, property.Attributes)
		format := defaultDateFormat
		if property.Type == interfaces.DataType_Date {
			format = DateOnlyFormat
		}
		resolved.Attributes["format"] = format
		if properties == nil {
			properties = make(map[string]*interfaces.Property)
		}
		properties[name] = &resolved
	}
	return properties
}

// FormatTemporalResultFields 按各字段的读取规则原地转换索引响应。
func FormatTemporalResultFields(source map[string]any, properties map[string]*interfaces.Property, location *time.Location) error {
	for name, property := range properties {
		if err := formatTemporalResultPath(source, name, property, location); err != nil {
			return fmt.Errorf("format temporal result field %q: %w", name, err)
		}
	}
	return nil
}

// formatTemporalResultPath 原地更新查询结果中的平铺键、嵌套对象和数组。
func formatTemporalResultPath(value any, path string, property *interfaces.Property, location *time.Location) error {
	switch node := value.(type) {
	case map[string]any:
		if cell, exists := node[path]; exists {
			formatted, err := FormatTemporalResultValue(cell, property, location)
			if err != nil {
				return err
			}
			node[path] = formatted
		}
		for split := strings.LastIndexByte(path, '.'); split > 0; split = strings.LastIndexByte(path[:split], '.') {
			if child, exists := node[path[:split]]; exists {
				if err := formatTemporalResultPath(child, path[split+1:], property, location); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range node {
			if err := formatTemporalResultPath(item, path, property, location); err != nil {
				return err
			}
		}
	}
	return nil
}

// FormatTemporalResultValue 按字段类型和格式转换一个索引结果值。
func FormatTemporalResultValue(value any, property *interfaces.Property, location *time.Location) (any, error) {
	if items, ok := value.([]any); ok {
		for i, item := range items {
			formatted, err := FormatTemporalResultValue(item, property, location)
			if err != nil {
				return nil, err
			}
			items[i] = formatted
		}
		return value, nil
	}
	format, _ := property.Attributes["format"].(string)
	fieldType := property.Type
	instant, valid := ParseDateValue(value, format)
	if text, ok := value.(string); !valid && ok && format == epochMillisFormat {
		if fieldType == interfaces.DataType_Date {
			instant, valid = ParseDateValue(text, DateOnlyFormat)
		}
		if !valid {
			instant, valid = ParseRFC3339DateTime(text)
		}
	}
	if !valid && fieldType == interfaces.DataType_Date && format == DateOnlyFormat {
		// 0.2.2 的默认 date mapping 优先解析日历值，再尝试毫秒时间戳。
		instant, valid = ParseDateValue(value, defaultDateFormat)
	}
	if !valid {
		return value, nil
	}
	if fieldType == interfaces.DataType_Date {
		date, err := DateInLocation(instant, time.UTC)
		if errors.Is(err, ErrDateYearOutOfRange) {
			return value, nil
		}
		return date, err
	}
	formatted, err := common.DateTimeInLocation(instant, location, false)
	if _, ok := errors.AsType[*interfaces.ServerTimeZoneError](err); ok {
		return nil, err
	}
	if err == nil {
		return formatted, nil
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
		return common.OnlyDate{}, ErrDateYearOutOfRange
	}
	return common.OnlyDate{Time: local}, nil
}
