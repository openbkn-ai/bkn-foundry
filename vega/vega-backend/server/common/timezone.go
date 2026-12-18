// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"os"
	"strings"
	"sync"
	"time"
)

var loadServerTimeZone = sync.OnceValues(
	func() (serverTimeZone, error) {
		name := strings.TrimSpace(os.Getenv("TZ"))
		if name == "" {
			name = "UTC"
		}
		location, err := time.LoadLocation(name)
		return serverTimeZone{name: name, location: location}, err
	},
)

type serverTimeZone struct {
	name     string
	location *time.Location
}

// ServerTimeZone 返回服务日历计算及无时区输入使用的时区；未配置时使用 UTC。
// 部署时区在首次访问时读取并解析一次。
func ServerTimeZone() string {
	zone, _ := loadServerTimeZone()
	return zone.name
}

// ServerLocation 返回缓存的部署时区；调用方负责处理配置错误。
func ServerLocation() (*time.Location, error) {
	zone, err := loadServerTimeZone()
	return zone.location, err
}
