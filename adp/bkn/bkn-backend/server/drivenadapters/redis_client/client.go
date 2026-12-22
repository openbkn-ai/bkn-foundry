// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package redis_client connects to the platform's Redis.
package redis_client

import (
	"crypto/tls"
	"fmt"
	"net"
	"strconv"

	"github.com/go-redis/redis/v8"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
)

// The connect types of depServices.redis.
const (
	connectTypeSentinel    = "sentinel"
	connectTypeMasterSlave = "master-slave"
	connectTypeStandalone  = "standalone"
)

// New returns a client that connects on first use. Everything goes to the master:
// a replica may not have a write yet that another instance has just made.
// With EnableSSL the server certificate is checked against the system's roots.
func New(setting *common.RedisSetting) (redis.UniversalClient, error) {
	info := setting.ConnectInfo
	var tlsConfig *tls.Config
	if setting.EnableSSL {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	options := &redis.Options{
		Username: info.Username, Password: info.Password, PoolSize: info.PoolSize, TLSConfig: tlsConfig,
	}
	switch setting.ConnectType {
	case connectTypeSentinel:
		return redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:       info.MasterGroupName,
			SentinelAddrs:    []string{address(info.SentinelHost, info.SentinelPort)},
			SentinelUsername: info.SentinelUsername,
			SentinelPassword: info.SentinelPassword,
			Username:         info.Username,
			Password:         info.Password,
			PoolSize:         info.PoolSize,
			TLSConfig:        tlsConfig,
		}), nil
	case connectTypeMasterSlave:
		options.Addr = address(info.MasterHost, info.MasterPort)
	case connectTypeStandalone:
		options.Addr = address(info.Host, info.Port)
	default:
		return nil, fmt.Errorf("unknown redis connect type %q", setting.ConnectType)
	}
	return redis.NewClient(options), nil
}

func address(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}
