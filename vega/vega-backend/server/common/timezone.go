// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"errors"
	"os"
	"strings"
	"time"
)

var errInvalidTimeZone = errors.New("invalid time zone")

// ValidateServerTimeZone 校验启动服务所需的部署时区。
func ValidateServerTimeZone() error {
	name := os.Getenv("TZ")
	if name == "" {
		return errors.New("TZ is required. Set it to a named time zone such as UTC")
	}
	if name != strings.TrimSpace(name) {
		return errors.New("TZ must not contain leading or trailing whitespace")
	}
	if name == "Local" || strings.HasPrefix(name, "/") || time.Local.String() != name {
		return errors.New("TZ must be a loadable named time zone matching Go's local time zone")
	}
	return nil
}

// ServerTimeZone 返回部署时区的名称，供数据库会话配置使用。
func ServerTimeZone() string {
	return time.Local.String()
}

// ParseTimeZone 解析明确的命名时区或 ±HH:MM 格式的固定偏移。
func ParseTimeZone(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "Local" {
		return nil, errInvalidTimeZone
	}
	if name[0] != '+' && name[0] != '-' {
		return time.LoadLocation(name)
	}
	// Go 的时间解析允许偏移小时为 24 或分钟为 60，固定偏移配置限定在 00:00 到 23:59。
	if len(name) != 6 || name[1:3] > "23" || name[4:] > "59" {
		return nil, errInvalidTimeZone
	}
	parsed, err := time.ParseInLocation("-07:00", name, time.UTC)
	if err != nil {
		return nil, err
	}
	_, offset := parsed.Zone()
	if offset == 0 {
		return time.UTC, nil
	}
	return time.FixedZone(name, offset), nil
}
