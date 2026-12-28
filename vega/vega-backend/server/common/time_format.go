// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const (
	// RFC3339MillisLayout 输出最多三位小数秒并保留时区偏移。
	RFC3339MillisLayout = "2006-01-02T15:04:05.999Z07:00"
	// RFC3339FixedMillisLayout 固定输出 3 位小数秒并保留时区偏移。
	RFC3339FixedMillisLayout = "2006-01-02T15:04:05.000Z07:00"
	// RFC3339FixedNanosLayout 固定输出 9 位小数秒，避免日期范围解析补齐缺失精度。
	RFC3339FixedNanosLayout = "2006-01-02T15:04:05.000000000Z07:00"
	// TimeLayout 保留最多 9 位小数秒，省略尾部零。
	TimeLayout = time.TimeOnly + ".999999999"
	// TimeFixedNanosLayout 固定输出 9 位小数秒，用于 keyword 时间范围的上边界。
	TimeFixedNanosLayout = time.TimeOnly + ".000000000"
	// DatetimeLayout 表示无时区日期时间，保留最多 9 位小数秒。
	DatetimeLayout = time.DateTime + ".999999999"
	// CalendarBucketHourLayout 输出日历小时桶的 YYYY-MM-DD HH 标签。
	CalendarBucketHourLayout = time.DateOnly + " 15"
	// CalendarBucketMinuteLayout 输出日历分钟桶的 YYYY-MM-DD HH:mm 标签。
	CalendarBucketMinuteLayout = CalendarBucketHourLayout + ":04"
	// ISO8601DatetimeLayout 表示 T 分隔的无时区日期时间，保留最多 9 位小数秒。
	ISO8601DatetimeLayout = "2006-01-02T15:04:05.999999999"
	// ISO8601OffsetDatetimeLayout 固定以数值偏移表示带时区日期时间。
	ISO8601OffsetDatetimeLayout = "2006-01-02T15:04:05.999999999-07:00"
	// Time100nsLayout 表示最多 7 位小数秒的日内时间。
	Time100nsLayout = time.TimeOnly + ".9999999"
	// ISO8601Datetime100nsLayout 表示 T 分隔的无时区日期时间，保留最多 7 位小数秒。
	ISO8601Datetime100nsLayout = "2006-01-02T15:04:05.9999999"
	iso8601WholeDatetimeLayout = "2006-01-02T15:04:05"
)

var (
	isoDatetimeFractionPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[ Tt]\d{1,2}:\d{2}:\d{2}[.,]([0-9]+)`)
	calendarInputPattern       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:[ T]\d{2}:\d{2}:\d{2}([.,]\d+)?(Z|[+-]\d{2}:\d{2})?)?$`)
	compactCalendarPattern     = regexp.MustCompile(`^[0-9]{8}$`)
	numericCalendarTextPattern = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
	errInvalidCalendar         = errors.New("invalid calendar value")
)

// MillisTime 保留时间值，序列化时截断到毫秒并省略小数秒尾零。
type MillisTime struct {
	time.Time
}

// OnlyDate 保留日历日期，序列化时只输出年月日。
type OnlyDate struct {
	time.Time
}

func (t MillisTime) MarshalJSON() ([]byte, error) {
	return []byte("\"" + t.Format(RFC3339MillisLayout) + "\""), nil
}

func (d OnlyDate) MarshalJSON() ([]byte, error) {
	return []byte("\"" + d.Format(time.DateOnly) + "\""), nil
}

// CalendarValue 保留部署时区的日历读数及输入的小数秒位数。
type CalendarValue struct {
	Time     time.Time
	DateOnly bool
	Absolute bool
	fraction int
}

// ISODatetimeFractionDigits 统计 ISO 日期时间的小数秒位数，保留尾零的计数。
func ISODatetimeFractionDigits(value string) int {
	if match := isoDatetimeFractionPattern.FindStringSubmatch(strings.TrimSpace(value)); match != nil {
		return len(match[1])
	}
	return 0
}

// ParseCalendarValue 使用部署时区解析日历常量。
// 方言专用字符串返回 false 和 nil，由 SQL 绑定交给源库。
// 时区配置错误返回 false 和 ServerTimeZoneError，已识别的非法值返回 true 和格式错误。
func ParseCalendarValue(value any) (CalendarValue, bool, error) {
	location, err := ServerLocation()
	if err != nil {
		return CalendarValue{}, false, interfaces.NewServerTimeZoneError()
	}
	return parseCalendarValue(value, location)
}

func parseCalendarValue(value any, location *time.Location) (CalendarValue, bool, error) {
	switch item := value.(type) {
	case string:
		text := strings.TrimSpace(item)
		if compactCalendarPattern.MatchString(text) || ISODatetimeFractionDigits(text) > 9 ||
			strings.ContainsAny(text, ".eE") && numericCalendarTextPattern.MatchString(text) {
			return CalendarValue{}, true, errInvalidCalendar
		}
		parts := calendarInputPattern.FindStringSubmatch(text)
		if parts == nil {
			return CalendarValue{}, false, nil
		}
		if strings.HasPrefix(parts[1], ",") {
			if parts[2] != "" {
				return CalendarValue{}, false, nil
			}
			return CalendarValue{}, true, errInvalidCalendar
		}
		fraction := max(len(parts[1])-1, 0)
		if parts[2] != "" {
			zone := parts[2]
			if zone != "Z" && (zone[1:3] > "23" || zone[4:] > "59") {
				return CalendarValue{}, true, errInvalidCalendar
			}
			instant, err := time.Parse(time.RFC3339Nano, strings.Replace(text, " ", "T", 1))
			if err != nil || instant.Year() == 0 {
				return CalendarValue{}, true, errInvalidCalendar
			}
			return calendarInstant(instant, location, fraction)
		}
		if len(text) == len(time.DateOnly) {
			date, err := time.Parse(time.DateOnly, text)
			if err != nil || date.Year() == 0 {
				return CalendarValue{}, true, errInvalidCalendar
			}
			return CalendarValue{Time: date, DateOnly: true}, true, nil
		}
		text = strings.Replace(text, " ", "T", 1)
		layout := iso8601WholeDatetimeLayout
		instant, err := time.ParseInLocation(layout, text, location)
		if err != nil || instant.Year() == 0 {
			return CalendarValue{}, true, errInvalidCalendar
		}
		return CalendarValue{Time: instant, fraction: fraction}, true, nil
	case time.Time:
		return calendarInstant(item, location, -1)
	default:
		if millis, ok := NumberAsInt64(value); ok {
			return calendarInstant(time.UnixMilli(millis), location, 3)
		}
		if _, number := value.(json.Number); number {
			return CalendarValue{}, true, errInvalidCalendar
		}
		return CalendarValue{}, false, nil
	}
}

func calendarInstant(value time.Time, location *time.Location, fraction int) (CalendarValue, bool, error) {
	local := value.In(location)
	if !validCalendarInstantYears(local) {
		return CalendarValue{}, true, errInvalidCalendar
	}
	if fraction < 0 {
		fraction = ISODatetimeFractionDigits(value.Format(time.RFC3339Nano))
	}
	return CalendarValue{Time: local, Absolute: true, fraction: fraction}, true, nil
}

func validCalendarInstantYears(value time.Time) bool {
	year, utcYear := value.Year(), value.UTC().Year()
	return year >= 1 && year <= 9999 && utcYear >= 1 && utcYear <= 9999
}

// ValidateTemporalLiteralYear 检查生成 SQL 所用日历值的年份，包括 CAST 舍入产生的进位。
func ValidateTemporalLiteralYear(literal *sb.TemporalLiteral) error {
	year := literal.Time.Year()
	if !literal.TimeOnly && (year < 1 || year > 9999) {
		return interfaces.NewTemporalFormatError(9)
	}
	return nil
}

// InterpretWallClock 在部署时区解释驱动承载的无时区日历读数。
func InterpretWallClock(value time.Time) (time.Time, error) {
	location, err := ServerLocation()
	if err != nil {
		return time.Time{}, interfaces.NewServerTimeZoneError()
	}
	return DateTimeInLocation(value, location, true)
}

// TimeInServerLocation 将绝对时刻换到部署时区并检查 RFC3339 年份范围。
func TimeInServerLocation(value time.Time) (time.Time, error) {
	location, err := ServerLocation()
	if err != nil {
		return time.Time{}, interfaces.NewServerTimeZoneError()
	}
	return DateTimeInLocation(value, location, false)
}

// DateTimeInLocation 按指定时区解释日历读数或转换绝对时刻，并检查年份范围。
func DateTimeInLocation(value time.Time, location *time.Location, wallClock bool) (time.Time, error) {
	if location == nil {
		return time.Time{}, interfaces.NewServerTimeZoneError()
	}
	if wallClock {
		year, month, day := value.Date()
		if year < 1 || year > 9999 {
			return time.Time{}, errInvalidCalendar
		}
		if value.Location() == location {
			return value, nil
		}
		hour, minute, second := value.Clock()
		return time.Date(year, month, day, hour, minute, second, value.Nanosecond(), location), nil
	}
	if value.Location() != location {
		value = value.In(location)
	}
	if !validCalendarInstantYears(value) {
		return time.Time{}, errInvalidCalendar
	}
	return value, nil
}

// WallClockText 用服务时区的日历读数表示日期或时间。
func (v CalendarValue) WallClockText() string {
	if v.DateOnly {
		return v.Time.Format(time.DateOnly)
	}
	return v.datetimeText(v.Time)
}

// FractionDigits 返回时间值中保留的小数秒位数。
func (v CalendarValue) FractionDigits() int {
	return v.fraction
}

func (v CalendarValue) datetimeText(t time.Time) string {
	text := t.Format(iso8601WholeDatetimeLayout)
	if v.fraction > 0 {
		text += t.Format(".000000000")[:v.fraction+1]
	}
	return text
}
