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

// DatasetDatetimeFormats 返回 Dataset 明细对应的托管索引格式。
func DatasetDatetimeFormats(schema []*interfaces.Property, output []string) map[string]string {
	var formats map[string]string
	for _, property := range schema {
		if property == nil || ManagedTemporalFormat(property.Type) != StrictDateTimeFormat {
			continue
		}
		if len(output) > 0 && !slices.ContainsFunc(output, func(name string) bool {
			return property.Name == name || strings.HasPrefix(property.Name, name+".")
		}) {
			continue
		}
		if formats == nil {
			formats = make(map[string]string)
		}
		// 新字段保存严格的托管格式。内部写入格式可以不同，旧索引沿用支持整数毫秒的缺省格式。
		format := defaultDateFormat
		if configured, _ := property.Attributes["format"].(string); configured == StrictDateTimeFormat {
			format = StrictDateTimeFormat
		}
		formats[property.Name] = format
	}
	return formats
}

// FormatResultDatetimeFields 原地转换索引响应中声明为日期时间的字段。
func FormatResultDatetimeFields(source map[string]any, formats map[string]string, location *time.Location) error {
	for name, format := range formats {
		if err := formatResultDatetimePath(source, name, format, location); err != nil {
			return fmt.Errorf("format date-time result field %q: %w", name, err)
		}
	}
	return nil
}

// formatResultDatetimePath 原地更新查询结果中的平铺键、嵌套对象和数组。
func formatResultDatetimePath(value any, path, format string, location *time.Location) error {
	switch node := value.(type) {
	case map[string]any:
		if cell, exists := node[path]; exists {
			formatted, err := FormatResultDatetime(cell, format, location)
			if err != nil {
				return err
			}
			node[path] = formatted
		}
		for split := strings.LastIndexByte(path, '.'); split > 0; split = strings.LastIndexByte(path[:split], '.') {
			if child, exists := node[path[:split]]; exists {
				if err := formatResultDatetimePath(child, path[split+1:], format, location); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range node {
			if err := formatResultDatetimePath(item, path, format, location); err != nil {
				return err
			}
		}
	}
	return nil
}

// FormatResultDatetime 按索引格式解码日期，转换到指定时区，并原地更新数组元素。
func FormatResultDatetime(value any, format string, location *time.Location) (any, error) {
	if items, ok := value.([]any); ok {
		for i, item := range items {
			formatted, err := FormatResultDatetime(item, format, location)
			if err != nil {
				return nil, err
			}
			items[i] = formatted
		}
		return value, nil
	}
	instant, valid := ParseDateValue(value, format)
	if !valid {
		return value, nil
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
