"""The discovery lock against a real Redis: its Lua scripts and expiry.

Skipped unless K8S_COLLECTOR_TEST_REDIS_URL points at a Redis that can be written
to, e.g. redis://localhost:6379/15 from `docker run --rm -p 6379:6379 redis:7`.
Run this file on its own: other test modules replace redis in sys.modules with a
stub, and once they have, these tests skip.
"""

import os
import sys
import time
import types
import unittest
import uuid
from unittest import mock

import pytest

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

REDIS_URL = os.environ.get("K8S_COLLECTOR_TEST_REDIS_URL")
pytestmark = pytest.mark.skipif(not REDIS_URL, reason="K8S_COLLECTOR_TEST_REDIS_URL not set")

if REDIS_URL:
    import redis

    import db.redis_client as rc

    if not isinstance(redis, types.ModuleType):
        pytestmark = pytest.mark.skip(reason="redis is stubbed by another test module; run this file on its own")


class RealRedisDiscoveryLockTest(unittest.TestCase):
    def setUp(self):
        self.redis = redis.Redis.from_url(REDIS_URL, socket_timeout=2)
        self.account = f"it-{uuid.uuid4()}"
        self.key = rc.LOCK_PREFIX + self.account
        self.addCleanup(self.redis.delete, self.key)

    def test_renew_extends_only_the_owners_ttl(self):
        self.redis.set(self.key, "mine", ex=1)
        self.assertEqual(self.redis.eval(rc.RENEW_SCRIPT, 1, self.key, "mine", 30000), 1)
        self.assertGreater(self.redis.pttl(self.key), 20000)
        self.assertEqual(self.redis.eval(rc.RENEW_SCRIPT, 1, self.key, "theirs", 60000), 0)
        self.assertLessEqual(self.redis.pttl(self.key), 30000)

    def test_release_deletes_only_the_owners_key(self):
        self.redis.set(self.key, "mine", ex=30)
        self.assertEqual(self.redis.eval(rc.RELEASE_SCRIPT, 1, self.key, "theirs"), 0)
        self.assertEqual(self.redis.get(self.key), b"mine")
        self.assertEqual(self.redis.eval(rc.RELEASE_SCRIPT, 1, self.key, "mine"), 1)
        self.assertIsNone(self.redis.get(self.key))

    def test_held_lock_outlives_its_ttl_and_is_released(self):
        cfg = mock.MagicMock()
        cfg.K8S_COLLECTOR_DISCOVERY_LOCK_TTL = 1
        cfg.K8S_COLLECTOR_DISCOVERY_LOCK_RENEW_INTERVAL = 0.3
        with mock.patch.object(rc, "get_redis_client", return_value=self.redis):
            with rc.acquire_discovery_lock(self.account, cfg):
                time.sleep(2.5)
                self.assertIsNotNone(self.redis.get(self.key), "lock expired while held")
                self.assertIsNone(self.redis.set(self.key, "pod-b", nx=True, ex=1))
                rc.ensure_discovery_lock_held()
        self.assertIsNone(self.redis.get(self.key))
