// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package filter_condition

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

var timePattern = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}(\.\d{1,9})?$`)

// CalendarSQLValue 将已识别的日期操作数转成部署时区的日历读数。
// 调用方可继续用既有规则处理 NULL 和非标准格式。
func CalendarSQLValue(value any) (sb.SqlNode, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	parsed, ok := value.(common.CalendarValue)
	if !ok {
		var recognized bool
		var err error
		parsed, recognized, err = common.ParseCalendarValue(value)
		if !recognized {
			return nil, false, err
		}
		if err != nil {
			return nil, true, interfaces.NewTemporalFormatError(9)
		}
	}
	return &sb.TemporalLiteral{
		Time:           parsed.Time,
		DateOnly:       parsed.DateOnly,
		FractionDigits: parsed.FractionDigits(),
	}, true, nil
}

// ValidateTemporalPrecision 限制公开时间输入最多 9 位小数秒。
// 旧版 timestamp 的 epoch 毫秒值由连接器处理，time.Time 仅存在于服务内部。
func ValidateTemporalPrecision(fieldType string, value any) error {
	switch fieldType {
	case interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp, interfaces.DataType_Time:
	default:
		return nil
	}
	switch typed := value.(type) {
	case string:
		if fieldType == interfaces.DataType_Timestamp {
			// 旧版 TIMESTAMP 的 epoch 毫秒字符串也可能包含小数点。
			if common.ISODatetimeFractionDigits(typed) > 9 {
				return interfaces.NewTemporalFormatError(9)
			}
			return nil
		}
		dot := strings.IndexAny(typed, ".,")
		if dot < 0 {
			return nil
		}
		end := dot + 1
		for end < len(typed) && typed[end] >= '0' && typed[end] <= '9' {
			end++
		}
		if end-dot-1 <= 9 {
			return nil
		}
		return interfaces.NewTemporalFormatError(9)
	case []any:
		for _, item := range typed {
			if err := ValidateTemporalPrecision(fieldType, item); err != nil {
				return err
			}
		}
	case []string:
		for _, item := range typed {
			if err := ValidateTemporalPrecision(fieldType, item); err != nil {
				return err
			}
		}
	}
	return nil
}

// ParseTemporalValue 统一解析时间字面值与内部运行时值，保留最多 9 位小数秒。
// 日期和日内时间保留字符串，完整日期时间返回服务时区的 time.Time。
// time.Time 用于服务内部的源端值，HTTP JSON 输入不能表达此类型。
func ParseTemporalValue(fieldType string, value any) (any, error) {
	return parseTemporalValue(fieldType, value, false)
}

func parseTemporalValue(fieldType string, value any, keepFraction bool) (any, error) {
	if err := ValidateTemporalPrecision(fieldType, value); err != nil {
		return nil, err
	}
	switch fieldType {
	case interfaces.DataType_Date, interfaces.DataType_Datetime, interfaces.DataType_Timestamp:
		return parseCalendarOperand(fieldType, value, keepFraction)
	case interfaces.DataType_Time:
		if native, ok := value.(time.Time); ok {
			return native.Format(common.TimeLayout), nil
		}
		if text, ok := value.(string); ok && timePattern.MatchString(text) {
			if parsed, err := time.Parse(common.TimeLayout, text); err == nil {
				return parsed.Format(common.TimeLayout), nil
			}
		}
		return nil, interfaces.NewConditionBuildError("invalid time value %v; supported format: HH:mm:ss[.fraction]", value)
	default:
		return nil, fmt.Errorf("unsupported temporal type %q", fieldType)
	}
}

func parseCalendarOperand(fieldType string, value any, keepFraction bool) (any, error) {
	if parsed, ok := value.(common.CalendarValue); ok {
		if keepFraction {
			return parsed, nil
		}
		return parsed.Time, nil
	}
	text, isText := value.(string)
	// TIMESTAMP 的整数毫秒由连接器按各自的值域处理。
	if fieldType == interfaces.DataType_Timestamp && !isText {
		switch value.(type) {
		case nil, time.Time:
			return value, nil
		default:
			if _, ok := common.NumberAsInt64(value); ok {
				return value, nil
			}
			return nil, interfaces.NewTemporalFormatError(9)
		}
	}
	parsed, recognized, err := common.ParseCalendarValue(value)
	if !recognized && err == nil {
		switch fieldType {
		case interfaces.DataType_Timestamp:
			// 数值字符串使用与 JSON 整数相同的毫秒绑定。
			trimmed := strings.TrimSpace(text)
			if millis, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return millis, nil
			}
			if strings.Contains(trimmed, ",") {
				if _, parseErr := time.Parse(time.RFC3339Nano, trimmed); parseErr == nil {
					parsed, recognized, err = common.ParseCalendarValue(strings.Replace(trimmed, ",", ".", 1))
				}
			}
		case interfaces.DataType_Datetime:
			if isText {
				if millis, parseErr := strconv.ParseInt(text, 10, 64); parseErr == nil {
					parsed, recognized, err = common.ParseCalendarValue(millis)
				}
			}
		}
	}
	if !recognized && err != nil {
		return nil, err
	}
	if err != nil || !recognized {
		return nil, &interfaces.TemporalFormatError{
			ConditionBuildError: interfaces.NewConditionBuildError("invalid %s value %v; supported formats: YYYY-MM-DD, RFC3339, YYYY-MM-DD[ T]HH:mm:ss[.fraction], or integer epoch milliseconds", fieldType, value),
		}
	}
	if parsed.DateOnly {
		if fieldType == interfaces.DataType_Date {
			return parsed.WallClockText(), nil
		}
		location, err := common.ServerLocation()
		if err != nil {
			return nil, interfaces.NewServerTimeZoneError()
		}
		year, month, day := parsed.Time.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, location), nil
	}
	if keepFraction && common.ISODatetimeFractionDigits(text) > 0 {
		return parsed, nil
	}
	return parsed.Time, nil
}

func normalizeTemporalQueryValue(fieldType string, value any) (any, error) {
	// SQL 绑定使用原始小数秒位数，索引查询仍使用解析后的时刻。
	return parseTemporalValue(fieldType, value, true)
}

// normalizeTemporalCondition 创建运行时副本，原始配置及数组元素保持不变。
// before/current 使用相对日历参数，字段比较不包含时间字面值。
func normalizeTemporalCondition(cfg *interfaces.FilterCondCfg, fields map[string]*interfaces.Property) (*interfaces.FilterCondCfg, error) {
	field := fields[cfg.Field]
	if field == nil || !interfaces.DataType_IsDate(field.Type) || cfg.ValueFrom != interfaces.ValueFrom_Const {
		return cfg, nil
	}
	switch cfg.Operation {
	case OperationEqual, OperationEqual2, OperationNotEqual, OperationNotEqual2,
		OperationGt, OperationGt2, OperationGte, OperationGte2, OperationLt, OperationLt2, OperationLte, OperationLte2,
		OperationIn, OperationNotIn, OperationRange, OperationOutRange, OperationBetween:
	default:
		return cfg, nil
	}
	copy := *cfg
	values := []any{cfg.Value}
	array, isArray := cfg.Value.([]any)
	if isArray {
		values = array
	}

	location, err := common.ServerLocation()
	if err != nil {
		return nil, interfaces.NewServerTimeZoneError()
	}
	normalized := make([]any, len(values))
	for i, value := range values {
		if native, ok := value.(time.Time); ok && field.Type == interfaces.DataType_Datetime {
			nativeType := strings.ToLower(field.OriginalType)
			if nativeType != "" && nativeType != "timestamptz" && !strings.Contains(nativeType, "with time zone") && !strings.Contains(nativeType, "with local time zone") && !strings.Contains(nativeType, "datetimeoffset") {
				// 无时区源列的原生游标承载墙上时间，不把驱动附带的 UTC 载体误认成绝对时刻。
				value = time.Date(native.Year(), native.Month(), native.Day(), native.Hour(), native.Minute(), native.Second(), native.Nanosecond(), location)
			}
		}
		parsed, err := normalizeTemporalQueryValue(field.Type, value)
		if err != nil {
			return nil, fmt.Errorf("condition [%s] field %q: %w", cfg.Operation, cfg.Field, err)
		}
		normalized[i] = parsed
	}
	if isArray {
		copy.Value = normalized
	} else {
		copy.Value = normalized[0]
	}
	return &copy, nil
}

// HavingTemporalField 返回 min/max 保留的时间类型；计数等聚合结果仍为数值。
func HavingTemporalField(params *interfaces.ResourceDataQueryParams, fields map[string]*interfaces.Property) *interfaces.Property {
	if params.Having == nil || params.Aggregation == nil || params.Having.Field == "count(*)" {
		return nil
	}
	if params.Aggregation.Aggr != "min" && params.Aggregation.Aggr != "max" {
		return nil
	}
	field := fields[params.Aggregation.Property]
	if field == nil || !interfaces.DataType_IsDate(field.Type) {
		return nil
	}
	return field
}

// ValidateHavingTemporalValues 在查询前校验时间聚合条件的完整输入契约，不修改原始参数。
func ValidateHavingTemporalValues(params *interfaces.ResourceDataQueryParams, fields map[string]*interfaces.Property) error {
	_, err := NormalizeHavingTemporalValues(params, fields)
	return err
}

// NormalizeHavingTemporalValues 校验日期聚合条件，并返回供连接器执行的副本。
func NormalizeHavingTemporalValues(params *interfaces.ResourceDataQueryParams, fields map[string]*interfaces.Property) (*interfaces.ResourceDataQueryParams, error) {
	field := HavingTemporalField(params, fields)
	if field == nil {
		return params, nil
	}
	values := []any{params.Having.Value}
	var isArray bool
	switch array := params.Having.Value.(type) {
	case []any:
		values, isArray = array, true
	case []string:
		isArray = true
		values = make([]any, len(array))
		for i, value := range array {
			values[i] = value
		}
	}
	normalized := make([]any, len(values))
	for i, value := range values {
		parsed, err := normalizeTemporalQueryValue(field.Type, value)
		if err != nil {
			return nil, fmt.Errorf("HAVING field %q: %w", field.Name, err)
		}
		normalized[i] = parsed
	}
	result := *params
	having := *params.Having
	if isArray {
		having.Value = normalized
	} else {
		having.Value = normalized[0]
	}
	result.Having = &having
	return &result, nil
}
