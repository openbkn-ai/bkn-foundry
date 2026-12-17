// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"regexp"
	"strings"
	"time"
)

const (
	// RFC3339FixedNanosLayout 固定输出 9 位小数秒，避免日期范围解析补齐缺失精度。
	RFC3339FixedNanosLayout = "2006-01-02T15:04:05.000000000Z07:00"
	// TimeLayout 保留最多 9 位小数秒，省略尾部零。
	TimeLayout = time.TimeOnly + ".999999999"
	// TimeFixedNanosLayout 固定输出 9 位小数秒，用于 keyword 时间范围的上边界。
	TimeFixedNanosLayout = time.TimeOnly + ".000000000"
	// DatetimeLayout 表示无时区日期时间，保留最多 9 位小数秒。
	DatetimeLayout = time.DateTime + ".999999999"
	// ISO8601DatetimeLayout 表示 T 分隔的无时区日期时间，保留最多 9 位小数秒。
	ISO8601DatetimeLayout = "2006-01-02T15:04:05.999999999"
	// Time100nsLayout 表示最多 7 位小数秒的日内时间。
	Time100nsLayout = time.TimeOnly + ".9999999"
	// ISO8601Datetime100nsLayout 表示 T 分隔的无时区日期时间，保留最多 7 位小数秒。
	ISO8601Datetime100nsLayout = "2006-01-02T15:04:05.9999999"
)

var isoDatetimeFractionPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[ T]\d{1,2}:\d{2}:\d{2}[.,]([0-9]+)`)

// ISODatetimeFractionDigits 统计 ISO 日期时间的小数秒位数，保留尾零的计数。
func ISODatetimeFractionDigits(value string) int {
	if match := isoDatetimeFractionPattern.FindStringSubmatch(strings.TrimSpace(value)); match != nil {
		return len(match[1])
	}
	return 0
}
