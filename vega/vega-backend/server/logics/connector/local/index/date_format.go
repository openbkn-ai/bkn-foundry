// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package index

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

const defaultDateFormat = "strict_date_optional_time||" + EpochMillisFormat

// EpochMillisFormat 是 Vega 托管索引时间字段的物理格式。
const EpochMillisFormat = "epoch_millis"

// YearLikeEpochMillis marks integers that OpenSearch's default mapping can parse as a year.
type YearLikeEpochMillis int64

// ManagedTemporalDocumentValue marks dates that require an explicit epoch format on write.
func ManagedTemporalDocumentValue(fieldType string, instant time.Time) (any, error) {
	millis, err := ManagedTemporalMillis(fieldType, instant)
	if err != nil {
		return nil, err
	}
	if millis >= 1000 && millis <= 9999 || millis >= -999999999 && millis <= -1000 {
		return YearLikeEpochMillis(millis), nil
	}
	return millis, nil
}

// ManagedTemporalMillis converts a logical date or instant to a managed index value.
func ManagedTemporalMillis(fieldType string, instant time.Time) (int64, error) {
	if fieldType == interfaces.DataType_Date {
		year, month, day := instant.Date()
		calendarDate := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
		local, err := common.InterpretWallClock(calendarDate)
		if err != nil {
			return 0, err
		}
		return local.UnixMilli(), nil
	}
	if _, err := common.DateTimeInLocation(instant, instant.Location(), false); err != nil {
		return 0, err
	}
	return instant.UnixMilli(), nil
}

// ParseRFC3339DateTime parses a full date-time with an explicit time zone.
func ParseRFC3339DateTime(text string) (time.Time, bool) {
	if !indexRFC3339Date.MatchString(text) {
		return time.Time{}, false
	}
	instant, err := time.Parse(time.RFC3339Nano, text)
	return instant, err == nil
}

// FormatManagedDatetimeMillis 按声明的输入格式解析时间，并准备托管索引的毫秒精度值。
func FormatManagedDatetimeMillis(value any, format string) any {
	if items, ok := value.([]any); ok && items != nil {
		result := make([]any, len(items))
		for i, item := range items {
			result[i] = FormatManagedDatetimeMillis(item, format)
		}
		return result
	}
	if current, ok := value.(common.MillisTime); ok {
		return current
	}
	instant, valid := ParseDateValue(value, format)
	if !valid || instant.Year() < 1 || instant.Year() > 9999 {
		return value
	}
	return common.MillisTime{Time: instant}
}

// ParseDateValue 按声明的索引格式解析日期或日期时间值。
func ParseDateValue(value any, format string) (time.Time, bool) {
	switch current := value.(type) {
	case common.MillisTime:
		return current.Time, true
	case time.Time:
		return current, true
	case []byte:
		return ParseDateText(string(current), format)
	case string:
		return ParseDateText(current, format)
	case json.Number:
		return ParseDateText(current.String(), format)
	case float64:
		return ParseDateText(strconv.FormatFloat(current, 'f', -1, 64), format)
	case float32:
		return ParseDateText(strconv.FormatFloat(float64(current), 'f', -1, 32), format)
	}

	number, ok := common.NumberAsInt64(value)
	if !ok {
		return time.Time{}, false
	}
	// OpenSearch 按 mapping 的顺序解析数值文本。四位整数在默认格式下优先识别为年份。
	return ParseDateText(strconv.FormatInt(number, 10), format)
}

var (
	indexOptionalDate = regexp.MustCompile(`^[0-9]{4}(?:-[0-9]{2}(?:-[0-9]{2})?)?(?:T[0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]{1,9})?)?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])?)?$`)
	indexRFC3339Date  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])$`)
	indexCustomDate   = regexp.MustCompile(`^(?:yyyy|uuuu)(?:-MM-dd|/MM/dd|MMdd)(?:(?: |'T')HH:mm:ss(?:\.S{1,9})?(?:XXX|XX|Z)?)?$`)
	indexDateLayout   = strings.NewReplacer("yyyy", "2006", "uuuu", "2006", "MM", "01", "dd", "02", "'T'", "T",
		"HH", "15", "mm", "04", "ss", "05", "S", "0", "XXX", "Z07:00", "XX", "Z0700", "Z", "-0700")
)

// ParseDateText 按 mapping 中的格式顺序解析索引值，遇到不支持的格式时交由 OpenSearch 解释。
func ParseDateText(text, formats string) (time.Time, bool) {
	if formats == "" {
		formats = defaultDateFormat
	}
	for format := range strings.SplitSeq(formats, "||") {
		instant, valid, supported := parseIndexSourceDate(text, format)
		if !supported {
			break
		}
		if valid {
			return instant, true
		}
	}
	return time.Time{}, false
}

func parseIndexSourceDate(text, format string) (time.Time, bool, bool) {
	var layout string
	switch strings.TrimPrefix(format, "strict_") {
	case EpochMillisFormat:
		instant, valid := parseIndexEpochMillis(text)
		return instant, valid, true
	case "epoch_second":
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return time.Time{}, false, true
		}
		return time.Unix(value, 0).UTC(), true, true
	case "date_optional_time", "date_optional_time_nanos":
		if !indexOptionalDate.MatchString(text) {
			return time.Time{}, false, true
		}
		return parseIndexOptionalDate(text)
	case "date", "year_month_day":
		layout = time.DateOnly
	case "basic_date":
		layout = "20060102"
	case "date_time":
		if format == "strict_date_time" {
			instant, valid := ParseRFC3339DateTime(text)
			return instant, valid, true
		}
		layout = common.RFC3339FixedMillisLayout
	case "date_time_no_millis":
		layout = time.RFC3339
	default:
		if !indexCustomDate.MatchString(format) {
			return time.Time{}, false, false
		}
		layout = indexDateLayout.Replace(format)
	}
	instant, err := time.Parse(layout, text)
	if err != nil {
		return time.Time{}, false, true
	}
	rendered := instant.Format(layout)
	if rendered == text {
		return instant, true, true
	}
	// Go 会把零偏移写成 Z 或正零，其他部分仍按映射格式校验。
	_, offset := instant.Zone()
	return instant, offset == 0 && trimIndexZeroOffset(rendered) == trimIndexZeroOffset(text), true
}

// parseIndexEpochMillis 保留 OpenSearch 接受的至多六位小数毫秒。
func parseIndexEpochMillis(text string) (time.Time, bool) {
	whole, fraction, _ := strings.Cut(text, ".")
	millis, err := strconv.ParseInt(whole, 10, 64)
	const fractionalDigits = 6
	if err != nil || strings.HasPrefix(whole, "+") || len(fraction) > fractionalDigits {
		return time.Time{}, false
	}

	instant := time.UnixMilli(millis).UTC()
	if fraction == "" {
		return instant, true
	}
	nanos, err := strconv.ParseUint(fraction+strings.Repeat("0", fractionalDigits-len(fraction)), 10, 32)
	if err != nil {
		return time.Time{}, false
	}
	offset := time.Duration(nanos)
	if strings.HasPrefix(whole, "-") {
		offset = -offset
	}
	return instant.Add(offset), true
}

func trimIndexZeroOffset(text string) string {
	for _, suffix := range []string{"Z", "+00:00", "-00:00", "+0000", "-0000"} {
		if clock, ok := strings.CutSuffix(text, suffix); ok {
			return clock
		}
	}
	return text
}

func parseIndexOptionalDate(text string) (time.Time, bool, bool) {
	var layout string
	switch len(text) {
	case 4:
		layout = "2006"
	case 7:
		layout = "2006-01"
	case len(time.DateOnly):
		layout = time.DateOnly
	default:
		const minuteLayout = "2006-01-02T15:04"
		layout = minuteLayout
		clockEnd := len(text)
		if zone := strings.IndexAny(text[len(time.DateOnly):], "Z+-"); zone >= 0 {
			clockEnd = len(time.DateOnly) + zone
		}
		if clockEnd > len(minuteLayout) {
			layout += ":05"
		}
		if clockEnd < len(text) {
			layout += "Z07:00"
		}
	}
	// 索引使用 UTC 解释没有偏移的日期值。
	instant, err := time.Parse(layout, text)
	return instant, err == nil, true
}
