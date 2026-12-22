// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package common

import (
	"os"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetRedisSetting(t *testing.T) {
	old := appSetting
	defer func() { appSetting = old }()

	appSetting = &AppSetting{DepServices: map[string]map[string]any{}}
	SetRedisSetting()
	assert.Nil(t, appSetting.RedisSetting, "a deployment without Redis still starts")

	appSetting = &AppSetting{DepServices: map[string]map[string]any{"redis": {"connectinfo": "nothing"}}}
	SetRedisSetting()
	assert.Nil(t, appSetting.RedisSetting, "an unreadable entry does not stop the service")
}

// The shipped file has to hold what the code reads, under the names it reads.
func TestShippedConfigurationHasTheResultCacheOff(t *testing.T) {
	old := appSetting
	defer func() { appSetting = old }()

	file, err := os.Open("../config/bkn-backend-config.yaml")
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	vp := viper.New()
	vp.SetConfigType("yaml")
	require.NoError(t, vp.ReadConfig(file))
	appSetting = &AppSetting{}
	require.NoError(t, vp.Unmarshal(appSetting))
	SetRedisSetting()

	assert.Equal(t, ResultCacheSetting{MaxEntryBytes: 4 << 20, IdleTTL: 24 * time.Hour, MinGain: 3},
		appSetting.ServerSetting.ResultCache)
	assert.Equal(t, &RedisSetting{ConnectType: "sentinel", ConnectInfo: RedisConnectInfo{
		Username: "root", Port: 6379, MasterPort: 6379,
		SentinelHost: "redis-sentinel.resource.svc.cluster.local", SentinelPort: 26379, SentinelUsername: "root",
		MasterGroupName: "mymaster", PoolSize: 10,
	}}, appSetting.RedisSetting)
}
