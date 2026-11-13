package common

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/config"
	"sync"
	"time"

	bigcache_store "github.com/allegro/bigcache/v3"
	"github.com/eko/gocache/lib/v4/cache"
	"github.com/eko/gocache/lib/v4/store"
	"github.com/eko/gocache/store/bigcache/v4"
	redis_store "github.com/eko/gocache/store/redis/v4"
	"github.com/redis/go-redis/v9"
)

var cacheManager *cache.Cache[any]
var cacheClient any
var cacheManagers = make(map[string]cacheNamespaceOptions)

var syncCacheManagers sync.Mutex

type cacheNamespaceOptions struct {
	Expiration time.Duration
	MaxSizeMb  int
	MaxEntries int
}
type CacheNamespaceOption func(o *cacheNamespaceOptions)

func CacheNamespaceWithExpiration(expiration time.Duration) CacheNamespaceOption {
	return func(o *cacheNamespaceOptions) {
		o.Expiration = expiration
	}
}

func CacheNamespaceWithMaxEntries(size int) CacheNamespaceOption {
	return func(o *cacheNamespaceOptions) {
		o.MaxEntries = size
	}
}

func CacheCreateNamespace(namespace string, options ...CacheNamespaceOption) {
	syncCacheManagers.Lock()
	defer syncCacheManagers.Unlock()

	if _, ok := cacheManagers[namespace]; ok {
		return
	}

	cacheNamespaceOptions := cacheNamespaceOptions{
		Expiration: time.Duration(config.Config.CacheExpirationMinutes) * time.Minute,
		MaxSizeMb:  config.Config.CacheInMemorySizeMb,
		MaxEntries: config.Config.CacheInMemoryMaxEntries,
	}
	for _, option := range options {
		option(&cacheNamespaceOptions)
	}

	slog.Info("creating cache namespace", "namespace", namespace, "provider", config.Config.CacheProvider)

	if cacheManager == nil {
		if config.Config.CacheProvider == "redis" {
			_, _ = ensureRedisClientLocked()
		} else {
			defaultConfig := bigcache_store.DefaultConfig(time.Duration(config.Config.CacheExpirationMinutes) * time.Minute)
			if cacheNamespaceOptions.Expiration > 0 {
				defaultConfig.LifeWindow = cacheNamespaceOptions.Expiration
			}
			if cacheNamespaceOptions.MaxSizeMb > 0 {
				defaultConfig.HardMaxCacheSize = cacheNamespaceOptions.MaxSizeMb
			}
			if cacheNamespaceOptions.MaxEntries > 0 {
				defaultConfig.MaxEntriesInWindow = cacheNamespaceOptions.MaxEntries
			}
			cacheClientLocal, _ := bigcache_store.New(context.Background(), defaultConfig)
			bigcacheStore := bigcache.NewBigcache(cacheClientLocal)
			cacheManager = cache.New[any](bigcacheStore)
			cacheClient = cacheClientLocal
		}
	}
	cacheManagers[namespace] = cacheNamespaceOptions
}

// ensureRedisClientLocked returns the active *redis.Client, initializing cacheManager
// and cacheClient if they have not yet been instantiated. Caller must hold syncCacheManagers.
func ensureRedisClientLocked() (*redis.Client, error) {
	if config.Config.CacheProvider != "redis" {
		return nil, nil
	}
	if cacheClient == nil {
		// Bounded so a Redis that hangs, rather than refusing connections, costs a
		// request about a second instead of go-redis's defaults (5s per call, 25s
		// for a queued caller under load). A failed read is a cache miss, so the
		// caller falls back to the source. 500ms is 5x dev's p99. #43455
		redisClient := redis.NewClient(&redis.Options{
			Addr:                  fmt.Sprintf("%s:%d", config.Config.CacheRedisServerHost, config.Config.CacheRedisServerPort),
			Username:              config.Config.CacheRedisUserName,
			Password:              config.Config.CacheRedisUserPassword,
			DialTimeout:           time.Second,
			ReadTimeout:           500 * time.Millisecond,
			WriteTimeout:          500 * time.Millisecond,
			PoolTimeout:           time.Second,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
		redisStore := redis_store.NewRedis(redisClient)
		cacheManager = cache.New[any](redisStore)
		cacheClient = redisClient
		return redisClient, nil
	}
	rc, ok := cacheClient.(*redis.Client)
	if !ok {
		return nil, errors.New("cache: cacheClient is not *redis.Client")
	}
	return rc, nil
}

// RedisClient returns the shared Redis client when the cache provider is Redis. Used by events' pending-token
// registry, which lives outside this package.
func RedisClient() (*redis.Client, error) {
	return getRedisClient()
}

func getRedisClient() (*redis.Client, error) {
	syncCacheManagers.Lock()
	defer syncCacheManagers.Unlock()
	return ensureRedisClientLocked()
}

// cacheNamespaceExpiration returns the TTL a namespace was registered with, or
// 0 when the namespace is unknown.
func cacheNamespaceExpiration(namespace string) time.Duration {
	syncCacheManagers.Lock()
	defer syncCacheManagers.Unlock()
	if options, ok := cacheManagers[namespace]; ok {
		return options.Expiration
	}
	return 0
}

func cacheGetManager(namespace string) (*cache.Cache[any], error) {
	if _, ok := cacheManagers[namespace]; ok {
		return cacheManager, nil
	}
	return nil, fmt.Errorf("cache: namespace %s not found", namespace)
}

type CacheGetOption interface {
}

func CacheGet(namespace string, key string) ([]byte, bool) {
	cache, err := cacheGetManager(namespace)
	if err != nil {
		slog.Error("cache: unable to get cache manager", "error", err)
		return nil, false
	}
	data, err := cache.Get(context.Background(), namespace+":"+key)
	if err != nil || data == nil {
		return nil, false
	}

	switch v := data.(type) {
	case string:
		return []byte(v), true
	case []byte:
		return v, true
	}

	return nil, false
}

type cacheSetOptions struct {
	Expiration time.Duration
	Tags       []string
}
type CacheSetOption func(o *cacheSetOptions)

func CacheSetWithExpiration(expiration time.Duration) CacheSetOption {
	return func(o *cacheSetOptions) {
		o.Expiration = expiration
	}
}
func CacheSetWithTags(tags ...string) CacheSetOption {
	return func(o *cacheSetOptions) {
		o.Tags = tags
	}
}

func CacheSet(namespace string, key string, value []byte, options ...CacheSetOption) error {
	cache, err := cacheGetManager(namespace)
	if err != nil {
		return err
	}
	storeOptions := []store.Option{}
	cacheOption := cacheSetOptions{}
	for _, option := range options {
		option(&cacheOption)
	}
	if cacheOption.Expiration == 0 {
		// Fall back to the TTL the namespace was registered with. Without this
		// the redis provider stores entries with no expiry at all: gocache
		// passes the expiration straight through to SET, where 0 means "keep
		// forever", and CacheCreateNamespace's expiration only ever reaches the
		// in-memory store's LifeWindow. Every missed invalidation then became
		// permanent instead of bounded by the declared TTL.
		cacheOption.Expiration = cacheNamespaceExpiration(namespace)
	}
	if cacheOption.Expiration > 0 {
		storeOptions = append(storeOptions, store.WithExpiration(cacheOption.Expiration))
	}
	if cacheOption.Tags == nil {
		cacheOption.Tags = []string{}
	}
	cacheOption.Tags = append(cacheOption.Tags, "namespace:"+namespace)
	storeOptions = append(storeOptions, store.WithTags(cacheOption.Tags))
	return cache.Set(context.Background(), namespace+":"+key, string(value), storeOptions...)
}

// cacheDeleteTimeout bounds one delete. Deletes run inline on request paths
// and on the replica-broadcast subscriber, where a hung call would delay every
// message behind it.
const cacheDeleteTimeout = time.Second

func CacheDelete(namespace string, key string) error {
	cache, err := cacheGetManager(namespace)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cacheDeleteTimeout)
	defer cancel()
	return cache.Delete(ctx, namespace+":"+key)
}

func CacheDeleteWithTag(namespace string, tags ...string) error {
	cache, err := cacheGetManager(namespace)
	if err != nil {
		return err
	}
	if len(tags) == 0 {
		// No tags to invalidate — a no-op. Never fall through to Invalidate with
		// an empty tag set, whose behavior is store-dependent (could wipe all).
		return nil
	}
	// Do NOT append the namespace tag here. Every entry is tagged with
	// "namespace:<ns>" at set time, and gocache tag-invalidation is an OR over
	// the given tags — so including it would invalidate the whole namespace
	// (every user) on every call, not just the entries matching the caller's
	// tags. The namespace tag is reserved for CacheClear.
	ctx, cancel := context.WithTimeout(context.Background(), cacheDeleteTimeout)
	defer cancel()
	return cache.Invalidate(ctx, store.WithInvalidateTags(tags))
}

func CacheClear(namespace string) error {
	cache, err := cacheGetManager(namespace)
	if err != nil {
		return err
	}
	return cache.Invalidate(context.Background(), store.WithInvalidateTags([]string{"namespace:" + namespace}))
}

func CachePublish(channel string, message string) error {
	if config.Config.CacheProvider == "redis" {
		redisClient, err := getRedisClient()
		if err != nil {
			return err
		}
		if redisClient == nil {
			return errors.New("cache: redis client unavailable")
		}
		return redisClient.Publish(context.Background(), channel, message).Err()
	}
	return nil
}

// releaseLockScript releases a distributed lock only if the caller still owns it
// (compare-and-delete), so a slow holder whose lock already expired and was
// re-acquired by a peer can't delete the peer's lock.
const releaseLockScript = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) else return 0 end`

// CacheTryLock attempts a cross-replica lock on `key`, held for at most `ttl`,
// via Redis SETNX. It returns (token, true) when the lock was acquired; pass the
// token to CacheUnlock to release it.
//
// When the cache provider is not Redis (single-process bigcache) there are no
// peer replicas to coordinate with, so it always "acquires" with an empty token
// and CacheUnlock is a no-op. It also fails open (acquires) on a Redis error, so
// a transient Redis problem degrades to the in-process guard rather than
// blocking work.
func CacheTryLock(ctx context.Context, key string, ttl time.Duration) (string, bool) {
	rc, err := getRedisClient()
	if err != nil || rc == nil {
		return "", true
	}
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		slog.Warn("cache: failed to generate lock token; proceeding without cross-replica lock", "error", err)
		return "", true
	}
	token := hex.EncodeToString(tokenBytes)
	acquired, err := rc.SetNX(ctx, "lock:"+key, token, ttl).Result()
	if err != nil {
		slog.Warn("cache: distributed lock SETNX failed; proceeding without it", "error", err, "key", key)
		return "", true
	}
	return token, acquired
}

// CacheUnlock releases a lock acquired via CacheTryLock. A no-op for the empty
// token (non-Redis / fail-open case).
func CacheUnlock(ctx context.Context, key, token string) {
	if token == "" {
		return
	}
	rc, err := getRedisClient()
	if err != nil || rc == nil {
		return
	}
	if err := rc.Eval(ctx, releaseLockScript, []string{"lock:" + key}, token).Err(); err != nil {
		slog.Warn("cache: distributed lock release failed", "error", err, "key", key)
	}
}
