package common

import (
	"net"
	"nudgebee/services/config"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hungRedis accepts connections and never answers: a Redis that is stalled or
// behind a network drop, which is worse than one that refuses connections.
func hungRedis(t *testing.T) *net.TCPAddr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

// A cache read against a hung Redis must give up quickly and report a miss, so
// the caller reads the source. go-redis's defaults held it for 5s (#43455).
func TestCacheGetAgainstHungRedisMissesQuickly(t *testing.T) {
	addr := hungRedis(t)

	syncCacheManagers.Lock()
	oldManager, oldClient, oldManagers := cacheManager, cacheClient, cacheManagers
	oldProvider, oldHost, oldPort := config.Config.CacheProvider, config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort
	cacheManager, cacheClient, cacheManagers = nil, nil, map[string]cacheNamespaceOptions{}
	config.Config.CacheProvider = "redis"
	config.Config.CacheRedisServerHost = addr.IP.String()
	config.Config.CacheRedisServerPort = addr.Port
	syncCacheManagers.Unlock()
	t.Cleanup(func() {
		syncCacheManagers.Lock()
		defer syncCacheManagers.Unlock()
		cacheManager, cacheClient, cacheManagers = oldManager, oldClient, oldManagers
		config.Config.CacheProvider, config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort = oldProvider, oldHost, oldPort
	})

	CacheCreateNamespace("hung", CacheNamespaceWithExpiration(time.Minute))

	start := time.Now()
	_, ok := CacheGet("hung", "k")
	elapsed := time.Since(start)

	assert.False(t, ok, "a hung Redis must read as a miss")
	assert.Less(t, elapsed, 2*time.Second, "CacheGet waited %s on a hung Redis", elapsed)
}
