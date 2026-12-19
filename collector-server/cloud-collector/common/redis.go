package common

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nudgebee/collector/cloud/config"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

var (
	redisClient *redis.Client
	redisMu     sync.Mutex
)

// ErrLockTimeout is returned by AcquireSyncLockBlocking when the lock cannot be
// acquired within the caller-supplied deadline. Callers should treat it as a
// transient failure (retry via MQ with a real backoff) rather than dropping work.
var ErrLockTimeout = errors.New("sync lock acquisition timed out")

// ErrLockLost is the cause AcquireSyncLockWatching's caller should cancel its
// work with when the lock's lost channel closes: the lock passed to another
// holder, or could not be renewed for so long that it may have.
var ErrLockLost = errors.New("sync lock lost while held")

// syncLockTTL, syncLockRenewInterval and syncLockLossMargin are variables so
// tests can shorten them.
var (
	// The holder renews the lock every syncLockRenewInterval for as long as it
	// runs (see TryAcquireSyncLock), so the TTL only bounds how long a holder
	// that died without releasing (pod killed) blocks the account.
	syncLockTTL           = 2 * time.Minute
	syncLockRenewInterval = 30 * time.Second
	// A holder that has not renewed for syncLockTTL - syncLockLossMargin treats
	// the lock as lost: its key may expire before the next renewal lands.
	syncLockLossMargin = 15 * time.Second
	// syncLockRetryBackoff is AcquireSyncLockBlocking's first wait between
	// attempts; it doubles up to syncLockMaxBackoff.
	syncLockRetryBackoff = 200 * time.Millisecond
	syncLockMaxBackoff   = 2 * time.Second
)

const (
	syncLockPrefix    = "cloud-collector:sync-lock:"
	redisInitRetries  = 3
	redisInitInterval = 2 * time.Second
)

// releaseLockScript atomically deletes the key only if the stored value matches
// the token. This prevents one process from releasing another's lock.
var releaseLockScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

// renewLockScript extends the TTL only if the stored value still matches the
// token, so a holder never revives a lock that expired and was taken by another.
var renewLockScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
`)

// GetRedisClient returns the Redis client, attempting to connect if not already connected.
// Uses lazy initialization with reconnection — if Redis was down at startup but recovers,
// subsequent calls will reconnect.
func GetRedisClient() *redis.Client {
	redisMu.Lock()
	defer redisMu.Unlock()

	if redisClient != nil {
		return redisClient
	}

	addr := fmt.Sprintf("%s:%d", config.Config.RedisServerHost, config.Config.RedisServerPort)

	for attempt := 1; attempt <= redisInitRetries; attempt++ {
		// Bounded so a Redis that hangs, rather than refusing connections,
		// cannot hold a sync for go-redis's defaults (5s per call). Only the
		// background sync locks use this client, and a lock error skips the
		// sync, so it is more tolerant than the request-path caches. #43455
		client := redis.NewClient(&redis.Options{
			Addr:                  addr,
			Username:              config.Config.RedisUserName,
			Password:              config.Config.RedisUserPassword,
			DialTimeout:           2 * time.Second,
			ReadTimeout:           2 * time.Second,
			WriteTimeout:          2 * time.Second,
			PoolTimeout:           3 * time.Second,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
		if err := client.Ping(context.Background()).Err(); err != nil {
			slog.Warn("redis: connection attempt failed", "addr", addr, "attempt", attempt, "max_attempts", redisInitRetries, "error", err)
			_ = client.Close()
			if attempt < redisInitRetries {
				time.Sleep(redisInitInterval)
			}
			continue
		}
		slog.Info("redis: connected", "addr", addr)
		redisClient = client
		return redisClient
	}

	slog.Error("redis: all connection attempts failed, distributed locks unavailable", "addr", addr)
	return nil
}

// ResetRedisClient clears the cached client so the next GetRedisClient call
// will attempt to reconnect. Called when a transient Redis error is detected.
func ResetRedisClient() {
	redisMu.Lock()
	defer redisMu.Unlock()
	if redisClient != nil {
		_ = redisClient.Close()
		redisClient = nil
	}
}

// TryAcquireSyncLock attempts to acquire a distributed lock for the given account.
// Returns:
//   - (true, releaseFn, nil) — lock acquired
//   - (false, nil, nil)      — lock held by another process (caller should skip)
//   - (false, nil, error)    — Redis unavailable (caller should treat as error)
func TryAcquireSyncLock(ctx context.Context, accountId string) (acquired bool, release func(context.Context), err error) {
	acquired, release, _, err = tryAcquireSyncLock(ctx, accountId)
	return acquired, release, err
}

// tryAcquireSyncLock is TryAcquireSyncLock that also returns a channel closed
// when the held lock is lost (see renewSyncLock).
func tryAcquireSyncLock(ctx context.Context, accountId string) (bool, func(context.Context), <-chan struct{}, error) {
	client := GetRedisClient()
	if client == nil {
		return false, nil, nil, fmt.Errorf("redis unavailable, cannot acquire sync lock for account %s", accountId)
	}

	key := syncLockPrefix + accountId
	token := uuid.New().String()
	timing := syncLockTiming{ttl: syncLockTTL, renewEvery: syncLockRenewInterval, lossMargin: syncLockLossMargin}

	res, err := client.SetArgs(ctx, key, token, redis.SetArgs{
		Mode: "NX",
		TTL:  timing.ttl,
	}).Result()
	if err == redis.Nil {
		// NX failed — key already exists, lock held by another instance
		return false, nil, nil, nil
	}
	if err != nil {
		slog.Error("redis: failed to acquire sync lock", "accountId", accountId, "error", err)
		// A SET whose reply timed out may still have been applied. Delete the
		// key if it holds our token, so it does not block the account for a TTL.
		releaseIfOwned(ctx, client, key, token, accountId)
		return false, nil, nil, fmt.Errorf("redis error acquiring sync lock: %w", err)
	}
	if res != "OK" {
		return false, nil, nil, nil
	}
	stopRenew := make(chan struct{})
	lost := make(chan struct{})
	go renewSyncLock(key, token, accountId, timing, stopRenew, lost)
	var releaseOnce sync.Once
	return true, func(ctx context.Context) {
		releaseOnce.Do(func() { close(stopRenew) })
		// Reacquire a live client for release — the original client may have been
		// reset by another goroutine's transient error handling.
		releaseClient := GetRedisClient()
		if releaseClient == nil {
			slog.Warn("redis: unavailable during lock release, lock will expire via TTL", "accountId", accountId)
			return
		}
		// Atomically delete only if we still own the lock (token matches).
		_, err := releaseLockScript.Run(ctx, releaseClient, []string{key}, token).Result()
		if err != nil {
			slog.Warn("redis: failed to release sync lock", "accountId", accountId, "error", err)
		}
	}, lost, nil
}

// syncLockTiming is the TTL and renewal timing one held lock uses, read once at
// acquire so its renewer never reads the package variables again.
type syncLockTiming struct {
	ttl, renewEvery, lossMargin time.Duration
}

// releaseIfOwned deletes key when it still holds token. Best effort: on error the
// key expires through its TTL. It runs even if ctx is already cancelled, keeping
// ctx's values (trace) for its logs.
func releaseIfOwned(ctx context.Context, client *redis.Client, key, token, accountId string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := releaseLockScript.Run(ctx, client, []string{key}, token).Result(); err != nil {
		slog.Warn("redis: could not clear a possibly applied sync lock, it will expire via TTL", "accountId", accountId, "error", err)
	}
}

// renewSyncLock keeps a held sync lock alive until stop is closed. A cost sync
// of a large bill runs longer than any fixed TTL; without renewal the lock
// expired mid-run and a second sync or the post-report job could run
// concurrently on the same account.
//
// It closes lost when the lock is no longer ours (a renewal found another
// token or none) and stops renewing. It also closes lost when renewals keep
// failing and the next tick would come after the TTL minus the loss margin
// (with the defaults: the 90s tick, before a 120s expiry); it keeps retrying
// then, so a holder that ignores lost (a cost sync) keeps its lock if Redis
// comes back in time.
func renewSyncLock(key, token, accountId string, timing syncLockTiming, stop <-chan struct{}, lost chan<- struct{}) {
	ticker := time.NewTicker(timing.renewEvery)
	defer ticker.Stop()
	lastRenewed := time.Now()
	var lostOnce sync.Once
	markLost := func() { lostOnce.Do(func() { close(lost) }) }
	// Staleness is only checked on a tick, so look one tick ahead: if the next
	// renewal would land after TTL - margin, the key may expire first.
	staleAfterFailure := func() {
		if time.Since(lastRenewed)+timing.renewEvery >= timing.ttl-timing.lossMargin {
			slog.Error("redis: sync lock not renewed in time, treating it as lost", "accountId", accountId, "since_last_renewal", time.Since(lastRenewed).String())
			markLost()
		}
	}
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		client := GetRedisClient()
		if client == nil {
			slog.Warn("redis: unavailable while renewing sync lock, retrying", "accountId", accountId)
			staleAfterFailure()
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		renewed, err := renewLockScript.Run(ctx, client, []string{key}, token, timing.ttl.Milliseconds()).Int()
		cancel()
		if err != nil {
			slog.Warn("redis: failed to renew sync lock, retrying", "accountId", accountId, "error", err)
			staleAfterFailure()
			continue
		}
		if renewed == 0 {
			slog.Warn("redis: sync lock lost before release, no longer renewing", "accountId", accountId)
			markLost()
			return
		}
		lastRenewed = time.Now()
	}
}

// AcquireSyncLockBlocking polls TryAcquireSyncLock until the lock is acquired,
// the caller's context is cancelled, or the timeout elapses. The poll interval
// uses bounded exponential backoff (200ms → 2s) so contention is resolved
// quickly without busy-looping Redis. A Redis error is retried the same way
// until the timeout, then returned, so a short outage does not fail the caller.
//
// Use this instead of TryAcquireSyncLock when the caller's correctness depends
// on running serially against another holder (e.g. an MQ consumer that would
// otherwise drop work after exhausting retry budget). Use TryAcquireSyncLock
// when "already running, skip" is the desired behavior (e.g. cron coalescing).
func AcquireSyncLockBlocking(ctx context.Context, accountId string, timeout time.Duration) (release func(context.Context), err error) {
	release, _, err = AcquireSyncLockWatching(ctx, accountId, timeout)
	return release, err
}

// AcquireSyncLockWatching is AcquireSyncLockBlocking that also returns a channel
// closed when the held lock is lost. A caller that must not run concurrently
// with another holder stops its work then, with ErrLockLost.
func AcquireSyncLockWatching(ctx context.Context, accountId string, timeout time.Duration) (release func(context.Context), lost <-chan struct{}, err error) {
	deadline := time.Now().Add(timeout)
	backoff := syncLockRetryBackoff
	warned := false
	for {
		acquired, releaseFn, lostCh, lockErr := tryAcquireSyncLock(ctx, accountId)
		if acquired {
			return releaseFn, lostCh, nil
		}
		if time.Now().After(deadline) {
			if lockErr != nil {
				return nil, nil, lockErr
			}
			return nil, nil, ErrLockTimeout
		}
		if lockErr != nil && !warned {
			slog.Warn("redis: sync lock unavailable, retrying until the wait ends", "accountId", accountId, "wait", timeout.String(), "error", lockErr)
			warned = true
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > syncLockMaxBackoff {
			backoff = syncLockMaxBackoff
		}
	}
}
