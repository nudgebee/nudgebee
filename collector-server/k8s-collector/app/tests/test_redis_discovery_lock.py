"""Unit tests for the discovery lock in db.redis_client.

A small in-memory Redis (FakeRedis) stands in for the server: it implements
SET NX EX, GET and the two Lua scripts the lock runs, with real expiry, so the
tests exercise ownership, renewal and release rather than call counts. Holders in
other pods are simulated by taking the Redis lock directly, without the
process-local lock every holder in this process also takes.
"""

import os
import sys
import threading
import time
import unittest
from unittest import mock

redis_mock = mock.MagicMock()


class RedisConnectionError(Exception):
    pass


class RedisTimeoutError(Exception):
    pass


redis_mock.ConnectionError = RedisConnectionError
redis_mock.TimeoutError = RedisTimeoutError
# Stub redis only where it is not installed: a stub left in sys.modules would
# replace the real client for every test module imported after this one.
try:
    import redis  # noqa: F401
except ImportError:
    sys.modules["redis"] = redis_mock

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

import db.redis_client as rc  # noqa: E402


class FakeRedis:
    """Just enough Redis for the lock: values expire, scripts run atomically."""

    def __init__(self):
        self._data = {}  # key -> (value, expires_at monotonic)
        self._mu = threading.Lock()
        self.fail = None  # exception class to raise from every call, or None
        self.renewals = 0

    def _live(self, key):
        item = self._data.get(key)
        if item is None:
            return None
        value, expires_at = item
        if time.monotonic() >= expires_at:
            del self._data[key]
            return None
        return value

    def set(self, key, value, nx=False, ex=None):
        with self._mu:
            if self.fail:
                raise self.fail("injected")
            if nx and self._live(key) is not None:
                return None
            self._data[key] = (value, time.monotonic() + ex)
            return True

    def get(self, key):
        with self._mu:
            if self.fail:
                raise self.fail("injected")
            value = self._live(key)
            return value.encode() if value is not None else None

    def eval(self, script, numkeys, key, token, *args):
        with self._mu:
            if self.fail:
                raise self.fail("injected")
            if self._live(key) != token:
                return 0
            if script == rc.RELEASE_SCRIPT:
                del self._data[key]
                return 1
            if script == rc.RENEW_SCRIPT:
                self.renewals += 1
                self._data[key] = (token, time.monotonic() + int(args[0]) / 1000)
                return 1
            raise AssertionError("unexpected script")

    def ttl(self, key):
        with self._mu:
            item = self._data.get(key)
            return None if item is None else item[1] - time.monotonic()

    def steal(self, key, value, ex):
        """Another worker takes the key after ours expired (or is deleted)."""
        with self._mu:
            self._data[key] = (value, time.monotonic() + ex)


class DiscoveryLockTest(unittest.TestCase):
    def setUp(self):
        for name, exc in (("ConnectionError", RedisConnectionError), ("TimeoutError", RedisTimeoutError)):
            patcher = mock.patch.object(rc.redis, name, exc)
            patcher.start()
            self.addCleanup(patcher.stop)

        self.redis = FakeRedis()
        patcher = mock.patch.object(rc, "get_redis_client", return_value=self.redis)
        patcher.start()
        self.addCleanup(patcher.stop)

        # Short lock times so renewal and expiry happen inside a test.
        self.config = mock.MagicMock()
        self.config.K8S_COLLECTOR_DISCOVERY_LOCK_TTL = 1
        self.config.K8S_COLLECTOR_DISCOVERY_LOCK_RENEW_INTERVAL = 0.2
        for name, value in (
            ("LOCK_POLL_INTERVAL", 0.01),
            ("RENEW_RETRY_INTERVAL", 0.05),
            ("REDIS_SOCKET_TIMEOUT", 0.5),
        ):
            patcher = mock.patch.object(rc, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def key(self, account):
        return rc.LOCK_PREFIX + account

    def other_pod_acquires(self, account, timeout=0.3):
        """Try the Redis lock as a worker in another pod would."""
        deadline = time.monotonic() + timeout
        return rc._acquire_redis_lock(self.redis, self.key(account), "pod-b", account, 1, deadline)

    def test_first_worker_acquires_and_releases(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            self.assertIsNotNone(self.redis.get(self.key("acct-1")))
        self.assertIsNone(self.redis.get(self.key("acct-1")))

    def test_second_worker_cannot_take_a_held_lock(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            with self.assertRaises(TimeoutError):
                self.other_pod_acquires("acct-1")

    def test_different_accounts_lock_independently(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            self.assertTrue(self.other_pod_acquires("acct-2"))

    def test_same_pod_waits_on_the_local_lock(self):
        entered = threading.Event()
        order = []

        def second():
            entered.set()
            with rc.acquire_discovery_lock("acct-1", self.config):
                order.append("second")

        with rc.acquire_discovery_lock("acct-1", self.config):
            t = threading.Thread(target=second)
            t.start()
            entered.wait(1)
            time.sleep(0.1)
            order.append("first")
        t.join(2)
        self.assertEqual(order, ["first", "second"])

    def test_renewal_keeps_a_long_job_exclusive(self):
        # Runs for 3x the TTL: without renewal the key would expire and pod B would get it.
        with rc.acquire_discovery_lock("acct-1", self.config):
            time.sleep(3)
            self.assertGreaterEqual(self.redis.renewals, 3)
            self.assertGreater(self.redis.ttl(self.key("acct-1")), 0)
            with self.assertRaises(TimeoutError):
                self.other_pod_acquires("acct-1", timeout=0.1)
            rc.ensure_discovery_lock_held()

    def test_renewal_stops_and_reports_loss_when_ownership_changes(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            self.redis.steal(self.key("acct-1"), "pod-b", ex=5)
            time.sleep(0.5)
            with self.assertRaises(rc.DiscoveryLockLost):
                rc.ensure_discovery_lock_held()
            renewals = self.redis.renewals
            time.sleep(0.5)
            self.assertEqual(self.redis.renewals, renewals, "renewed a lock it no longer owns")
        # Release must not delete pod B's lock.
        self.assertEqual(self.redis.get(self.key("acct-1")), b"pod-b")

    def test_old_worker_cannot_release_another_workers_lock(self):
        key = self.key("acct-1")
        self.redis.steal(key, "pod-b", ex=5)
        self.assertEqual(self.redis.eval(rc.RELEASE_SCRIPT, 1, key, "stale-token"), 0)
        self.assertEqual(self.redis.get(key), b"pod-b")

    def test_redis_outage_during_renewal_keeps_running_then_detects_loss(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            self.redis.fail = RedisConnectionError
            time.sleep(0.5)
            rc.ensure_discovery_lock_held()  # unreachable is not lost: the local lock still serializes this pod
            # Redis comes back after our key expired and another pod took it.
            self.redis.fail = None
            self.redis.steal(self.key("acct-1"), "pod-b", ex=5)
            time.sleep(0.3)
            with self.assertRaises(rc.DiscoveryLockLost):
                rc.ensure_discovery_lock_held()

    def test_renewal_thread_ends_with_the_lock(self):
        with rc.acquire_discovery_lock("acct-1", self.config):
            renewer = rc._held.renewer
            self.assertTrue(renewer._thread.is_alive())
        self.assertFalse(renewer._thread.is_alive())
        self.assertIsNone(rc._held.renewer)

    def test_lock_is_released_when_the_job_raises(self):
        with self.assertRaises(ValueError):
            with rc.acquire_discovery_lock("acct-1", self.config):
                raise ValueError("boom")
        self.assertIsNone(self.redis.get(self.key("acct-1")))
        self.assertTrue(rc._local_lock("acct-1").acquire(blocking=False))
        rc._local_lock("acct-1").release()

    def test_transient_errors_are_retried_until_acquired(self):
        real_set = self.redis.set
        calls = []

        def flaky_set(*args, **kwargs):
            calls.append(1)
            if len(calls) <= 2:
                raise RedisConnectionError("Loading dataset")
            return real_set(*args, **kwargs)

        with mock.patch.object(self.redis, "set", side_effect=flaky_set):
            with rc.acquire_discovery_lock("acct-1", self.config):
                self.assertIsNotNone(self.redis.get(self.key("acct-1")))
        self.assertEqual(len(calls), 3)

    def test_timed_out_set_that_was_applied_counts_as_acquired(self):
        real_set = self.redis.set

        def applied_then_timed_out(*args, **kwargs):
            real_set(*args, **kwargs)
            raise RedisTimeoutError("reply lost")

        with mock.patch.object(self.redis, "set", side_effect=applied_then_timed_out) as set_:
            with rc.acquire_discovery_lock("acct-1", self.config):
                rc.ensure_discovery_lock_held()
        # One SET: it asked whether the key was ours instead of waiting on its own lock.
        self.assertEqual(set_.call_count, 1)
        self.assertIsNone(self.redis.get(self.key("acct-1")))

    def test_applied_set_is_found_even_when_the_ownership_check_also_failed(self):
        # SET applied but its reply lost, the GET check fails too, then Redis recovers:
        # the next SET NX finds the key taken, and the key is ours.
        real_set, real_get = self.redis.set, self.redis.get
        calls = {"set": 0, "get": 0}

        def set_(*args, **kwargs):
            calls["set"] += 1
            result = real_set(*args, **kwargs)
            if calls["set"] == 1:
                raise RedisTimeoutError("reply lost")
            return result

        def get_(*args, **kwargs):
            calls["get"] += 1
            if calls["get"] == 1:
                raise RedisTimeoutError("still unreachable")
            return real_get(*args, **kwargs)

        with mock.patch.object(self.redis, "set", side_effect=set_), mock.patch.object(
            self.redis, "get", side_effect=get_
        ), mock.patch.object(rc, "LOCK_WAIT_TIMEOUT", 2):
            start = time.monotonic()
            with rc.acquire_discovery_lock("acct-1", self.config):
                self.assertIsNotNone(rc._held.renewer, "ran without the Redis lock")
            self.assertLess(time.monotonic() - start, 1, "waited on its own lock")
        self.assertEqual(calls["set"], 2)

    def test_local_lock_fallback_clears_a_possibly_applied_set(self):
        # Every SET is applied but its reply lost, and GET keeps failing, so the
        # caller falls back to the local lock; it must not leave its key behind.
        real_set = self.redis.set

        def applied_then_failed(*args, **kwargs):
            real_set(*args, **kwargs)
            raise RedisConnectionError("reply lost")

        with mock.patch.object(self.redis, "set", side_effect=applied_then_failed), mock.patch.object(
            self.redis, "get", side_effect=RedisConnectionError("down")
        ), mock.patch.object(rc, "REDIS_DOWN_GRACE", 0.05):
            with rc.acquire_discovery_lock("acct-1", self.config):
                self.assertIsNone(getattr(rc._held, "renewer", None))
                self.assertIsNone(self.redis.ttl(self.key("acct-1")), "left its key holding the account")

    def test_persistent_outage_falls_back_to_the_local_lock(self):
        self.redis.fail = RedisConnectionError
        with mock.patch.object(rc, "REDIS_DOWN_GRACE", 0.1):
            start = time.monotonic()
            with rc.acquire_discovery_lock("acct-1", self.config):
                self.assertIsNone(getattr(rc._held, "renewer", None))
                rc.ensure_discovery_lock_held()
            self.assertLess(time.monotonic() - start, 1, "waited on a Redis that is down")

    def test_no_redis_client_runs_under_the_local_lock(self):
        with mock.patch.object(rc, "get_redis_client", return_value=None):
            with rc.acquire_discovery_lock("acct-1", self.config):
                self.assertFalse(rc._local_lock("acct-1").acquire(blocking=False))


class SettingTest(unittest.TestCase):
    def test_unset_or_invalid_settings_use_the_default(self):
        cfg = mock.MagicMock()
        cfg.GOOD = 7
        cfg.ZERO = 0
        cfg.FLAG = True
        self.assertEqual(rc._setting(cfg, "GOOD", 1), 7)
        self.assertEqual(rc._setting(cfg, "ZERO", 1), 1)
        self.assertEqual(rc._setting(cfg, "FLAG", 1), 1)
        self.assertEqual(rc._setting(cfg, "MISSING", 1), 1)


if __name__ == "__main__":
    unittest.main()
