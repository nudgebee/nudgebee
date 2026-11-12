package common

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"nudgebee/collector/cloud/config"

	"github.com/alicebob/miniredis/v2"
)

// newSyncLockRedis points the sync lock at a fresh miniredis and shortens its
// timings so renewal and loss happen inside a test.
func newSyncLockRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	host, port, _ := splitHostPort(mr.Addr())

	prevHost, prevPort := config.Config.RedisServerHost, config.Config.RedisServerPort
	prevTTL, prevRenew, prevMargin := syncLockTTL, syncLockRenewInterval, syncLockLossMargin
	prevBackoff, prevMax := syncLockRetryBackoff, syncLockMaxBackoff
	config.Config.RedisServerHost, config.Config.RedisServerPort = host, port
	syncLockTTL, syncLockRenewInterval, syncLockLossMargin = time.Second, 100*time.Millisecond, 500*time.Millisecond
	syncLockRetryBackoff, syncLockMaxBackoff = 20*time.Millisecond, 50*time.Millisecond
	ResetRedisClient()
	t.Cleanup(func() {
		config.Config.RedisServerHost, config.Config.RedisServerPort = prevHost, prevPort
		syncLockTTL, syncLockRenewInterval, syncLockLossMargin = prevTTL, prevRenew, prevMargin
		syncLockRetryBackoff, syncLockMaxBackoff = prevBackoff, prevMax
		ResetRedisClient()
	})
	return mr
}

func splitHostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	return host, port, err
}

func mustSet(t *testing.T, mr *miniredis.Miniredis, key, value string) {
	t.Helper()
	if err := mr.Set(key, value); err != nil {
		t.Fatalf("miniredis set %s: %v", key, err)
	}
}

func closed(ch <-chan struct{}, within time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(within):
		return false
	}
}

func TestSyncLockIsExclusivePerAccount(t *testing.T) {
	newSyncLockRedis(t)
	ctx := context.Background()

	ok, release, err := TryAcquireSyncLock(ctx, "acct-1")
	if err != nil || !ok {
		t.Fatalf("first acquire = %v, %v; want acquired", ok, err)
	}
	if ok2, _, err := TryAcquireSyncLock(ctx, "acct-1"); err != nil || ok2 {
		t.Fatalf("second acquire of a held lock = %v, %v; want not acquired", ok2, err)
	}
	ok3, release3, err := TryAcquireSyncLock(ctx, "acct-2")
	if err != nil || !ok3 {
		t.Fatalf("other account = %v, %v; want acquired", ok3, err)
	}
	release3(ctx)

	release(ctx)
	ok4, release4, err := TryAcquireSyncLock(ctx, "acct-1")
	if err != nil || !ok4 {
		t.Fatalf("acquire after release = %v, %v; want acquired", ok4, err)
	}
	release4(ctx)
}

func TestSyncLockReleaseLeavesAnotherHoldersLock(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	_, release, err := TryAcquireSyncLock(ctx, "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	// Ours expired and another holder took the key.
	mustSet(t, mr, syncLockPrefix+"acct-1", "other-holder")
	release(ctx)
	if got, _ := mr.Get(syncLockPrefix + "acct-1"); got != "other-holder" {
		t.Fatalf("lock value after stale release = %q; want the other holder's", got)
	}
}

func TestSyncLockRenewalKeepsItPastItsTTL(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	release, lost, err := AcquireSyncLockWatching(ctx, "acct-1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release(ctx)

	for i := 0; i < 5; i++ {
		mr.FastForward(800 * time.Millisecond) // most of the 1s TTL
		time.Sleep(250 * time.Millisecond)     // a renewal resets it
		if !mr.Exists(syncLockPrefix + "acct-1") {
			t.Fatalf("lock expired while held (round %d)", i)
		}
	}
	if closed(lost, 0) {
		t.Fatal("lost closed while the lock was being renewed")
	}
}

func TestSyncLockLostWhenAnotherHolderTakesIt(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	release, lost, err := AcquireSyncLockWatching(ctx, "acct-1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release(ctx)

	mustSet(t, mr, syncLockPrefix+"acct-1", "other-holder")
	if !closed(lost, time.Second) {
		t.Fatal("lost not closed after the lock passed to another holder")
	}
	if got, _ := mr.Get(syncLockPrefix + "acct-1"); got != "other-holder" {
		t.Fatalf("lock value = %q; renewal must not take it back", got)
	}
}

func TestSyncLockLostWhenRedisStaysUnreachable(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	release, lost, err := AcquireSyncLockWatching(ctx, "acct-1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release(ctx)

	mr.SetError("LOADING Redis is loading the dataset in memory")
	// TTL 1s - margin 0.5s: renewals failing for 0.5s mean the key may expire.
	if closed(lost, 200*time.Millisecond) {
		t.Fatal("lost closed before the renewal deadline")
	}
	if !closed(lost, 2*time.Second) {
		t.Fatal("lost not closed while renewals kept failing")
	}
}

// With production ratios (scaled 1/100: TTL 1.2s, renew 0.3s, margin 0.15s) the
// margin is shorter than the tick, so lost must close on the last tick before
// the key would expire, not on the tick at which it already has.
func TestSyncLockLostBeforeExpiryWithProductionTimings(t *testing.T) {
	mr := newSyncLockRedis(t)
	syncLockTTL, syncLockRenewInterval, syncLockLossMargin = 1200*time.Millisecond, 300*time.Millisecond, 150*time.Millisecond
	ctx := context.Background()
	acquiredAt := time.Now()
	release, lost, err := AcquireSyncLockWatching(ctx, "acct-1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release(ctx)

	mr.SetError("LOADING Redis is loading the dataset in memory")
	select {
	case <-lost:
		if since := time.Since(acquiredAt); since >= syncLockTTL {
			t.Fatalf("lost closed %s after the last successful SET; the key had already expired", since)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lost not closed while renewals kept failing")
	}
}

func TestSyncLockBlockingRetriesRedisErrors(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	if _, err := GetRedisClient().Ping(ctx).Result(); err != nil {
		t.Fatal(err)
	}
	mr.SetError("LOADING Redis is loading the dataset in memory")
	go func() {
		time.Sleep(300 * time.Millisecond)
		mr.SetError("")
	}()

	release, err := AcquireSyncLockBlocking(ctx, "acct-1", 5*time.Second)
	if err != nil {
		t.Fatalf("acquire across a short outage = %v; want acquired", err)
	}
	release(ctx)
}

func TestSyncLockBlockingReturnsTheRedisErrorAfterTheWait(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	if _, err := GetRedisClient().Ping(ctx).Result(); err != nil {
		t.Fatal(err)
	}
	mr.SetError("LOADING Redis is loading the dataset in memory")

	_, err := AcquireSyncLockBlocking(ctx, "acct-1", 300*time.Millisecond)
	if err == nil || errors.Is(err, ErrLockTimeout) {
		t.Fatalf("err = %v; want the Redis error, not a timeout", err)
	}
}

func TestSyncLockBlockingTimesOutOnContention(t *testing.T) {
	newSyncLockRedis(t)
	ctx := context.Background()
	_, release, err := TryAcquireSyncLock(ctx, "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	defer release(ctx)

	if _, err := AcquireSyncLockBlocking(ctx, "acct-1", 200*time.Millisecond); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("err = %v; want ErrLockTimeout", err)
	}
}

func TestReleaseIfOwnedDeletesOnlyOurKey(t *testing.T) {
	mr := newSyncLockRedis(t)
	client := GetRedisClient()
	key := syncLockPrefix + "acct-1"

	mustSet(t, mr, key, "our-token")
	releaseIfOwned(context.Background(), client, key, "our-token", "acct-1")
	if mr.Exists(key) {
		t.Fatal("a SET that was applied before its reply timed out was not cleared")
	}

	mustSet(t, mr, key, "other-holder")
	releaseIfOwned(context.Background(), client, key, "our-token", "acct-1")
	if got, _ := mr.Get(key); got != "other-holder" {
		t.Fatalf("lock value = %q; must not clear another holder's lock", got)
	}
}

func TestSyncLockReleaseWithRedisDownDoesNotPanic(t *testing.T) {
	mr := newSyncLockRedis(t)
	ctx := context.Background()
	_, release, err := TryAcquireSyncLock(ctx, "acct-1")
	if err != nil {
		t.Fatal(err)
	}
	mr.SetError("ERR down")
	release(ctx) // logs and leaves the key to expire
	release(ctx) // a second release is a no-op
}
