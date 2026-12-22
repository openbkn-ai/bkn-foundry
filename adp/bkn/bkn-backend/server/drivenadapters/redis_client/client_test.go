// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package redis_client

import (
	"context"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
)

func TestNewReachesTheMaster(t *testing.T) {
	master := miniredis.RunT(t)
	master.RequireUserAuth("service", "secret")
	masterPort, err := strconv.Atoi(master.Port())
	require.NoError(t, err)

	sentinel, err := server.NewServer("127.0.0.1:0")
	require.NoError(t, err)
	defer sentinel.Close()
	require.NoError(t, sentinel.Register("SENTINEL", func(c *server.Peer, _ string, args []string) {
		if args[0] == "get-master-addr-by-name" && args[1] == "main" {
			c.WriteStrings([]string{master.Host(), master.Port()})
			return
		}
		c.WriteLen(0)
	}))

	for connectType, info := range map[string]common.RedisConnectInfo{
		"standalone":   {Host: master.Host(), Port: masterPort},
		"master-slave": {MasterHost: master.Host(), MasterPort: masterPort},
		"sentinel":     {SentinelHost: "127.0.0.1", SentinelPort: sentinel.Addr().Port, MasterGroupName: "main"},
	} {
		t.Run(connectType, func(t *testing.T) {
			info.Username, info.Password = "service", "secret"
			client, err := New(&common.RedisSetting{ConnectType: connectType, ConnectInfo: info})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			assert.NoError(t, client.Ping(context.Background()).Err())
		})
	}
}

func TestNewRefusesAnUnknownConnectType(t *testing.T) {
	_, err := New(&common.RedisSetting{ConnectType: "cluster"})
	assert.ErrorContains(t, err, "cluster")
}
