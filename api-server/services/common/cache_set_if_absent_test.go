package common

import (
	"context"
	"nudgebee/services/config"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useFreshCache points the package cache at a new provider for one test and
// restores the previous one afterwards.
func useFreshCache(t *testing.T, provider, host string, port int) {
	t.Helper()
	syncCacheManagers.Lock()
	oldManager, oldClient, oldManagers := cacheManager, cacheClient, cacheManagers
	oldProvider, oldHost, oldPort := config.Config.CacheProvider, config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort
	cacheManager, cacheClient, cacheManagers = nil, nil, map[string]cacheNamespaceOptions{}
	config.Config.CacheProvider, config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort = provider, host, port
	syncCacheManagers.Unlock()
	t.Cleanup(func() {
		syncCacheManagers.Lock()
		defer syncCacheManagers.Unlock()
		cacheManager, cacheClient, cacheManagers = oldManager, oldClient, oldManagers
		config.Config.CacheProvider, config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort = oldProvider, oldHost, oldPort
	})
}

// raceSetIfAbsent has n callers claim the same key at once and returns how
// many were told they stored it.
func raceSetIfAbsent(t *testing.T, namespace, key string, n int) int64 {
	t.Helper()
	var winners atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			set, err := CacheSetIfAbsent(namespace, key, []byte("1"))
			assert.NoError(t, err)
			if set {
				winners.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return winners.Load()
}

// Two copies of one GitHub webhook used to both pass a separate Get then Set.
// The in-memory store has no set-if-absent of its own, so this pins the
// process lock that stands in for it. #43464
func TestCacheSetIfAbsentInMemoryHasOneWinner(t *testing.T) {
	useFreshCache(t, "in_memory", "", 0)
	const ns = "test_set_if_absent_local"
	CacheCreateNamespace(ns, CacheNamespaceWithExpiration(time.Minute))

	assert.Equal(t, int64(1), raceSetIfAbsent(t, ns, "k", 50), "exactly one racing caller may store the key")

	set, err := CacheSetIfAbsent(ns, "k", []byte("2"))
	assert.NoError(t, err)
	assert.False(t, set, "a key that is already there must not be stored again")
	v, ok := CacheGet(ns, "k")
	assert.True(t, ok)
	assert.Equal(t, []byte("1"), v, "the losing call must not overwrite the value")

	assert.NoError(t, CacheClear(ns))
	_, ok = CacheGet(ns, "k")
	assert.False(t, ok, "CacheClear must remove an entry stored by CacheSetIfAbsent")

	_, err = CacheSetIfAbsent("test_set_if_absent_never_registered", "k", []byte("1"))
	assert.Error(t, err, "an unregistered namespace must be an error, like CacheSet")
}

// Under Redis the claim is SET NX, so it holds across api-server replicas.
// Needs a reachable Redis, like TestCachingRedis.
func TestCacheSetIfAbsentRedisHasOneWinner(t *testing.T) {
	host := os.Getenv("REDIS_SERVER_HOST")
	if host == "" {
		t.Skip("skipping: requires environment variable(s) REDIS_SERVER_HOST")
	}
	port := 6379
	if p := os.Getenv("REDIS_SERVER_PORT"); p != "" {
		var err error
		port, err = strconv.Atoi(p)
		require.NoError(t, err)
	}
	useFreshCache(t, "redis", host, port)
	ns := "test_set_if_absent_redis_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	CacheCreateNamespace(ns, CacheNamespaceWithExpiration(time.Minute))
	t.Cleanup(func() { _ = CacheClear(ns) })

	assert.Equal(t, int64(1), raceSetIfAbsent(t, ns, "k", 50), "exactly one racing caller may store the key")

	set, err := CacheSetIfAbsent(ns, "k", []byte("2"))
	assert.NoError(t, err)
	assert.False(t, set, "a key that is already there must not be stored again")
	v, ok := CacheGet(ns, "k")
	assert.True(t, ok)
	assert.Equal(t, []byte("1"), v, "the losing call must not overwrite the value")

	redisClient := cacheClient.(*redis.Client)
	ttl, err := redisClient.TTL(context.Background(), ns+":k").Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, time.Duration(0), "the entry must take the namespace TTL, not live forever")
	assert.LessOrEqual(t, ttl, time.Minute)

	assert.NoError(t, CacheClear(ns))
	_, ok = CacheGet(ns, "k")
	assert.False(t, ok, "CacheClear must remove an entry stored by CacheSetIfAbsent")
}
