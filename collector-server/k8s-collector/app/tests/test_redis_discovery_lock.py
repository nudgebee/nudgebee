"""Unit tests for acquire_discovery_lock Redis retry behavior.

Verifies that transient connection or timeout errors during Redis lock acquisition
keep retrying up to the deadline rather than dropping immediately to local fallback.
"""

import os
import sys
import unittest
from unittest import mock

redis_mock = mock.MagicMock()


class RedisConnectionError(Exception):
    pass


class RedisTimeoutError(Exception):
    pass


redis_mock.ConnectionError = RedisConnectionError
redis_mock.TimeoutError = RedisTimeoutError
sys.modules.setdefault("redis", redis_mock)

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

import db.redis_client as rc  # noqa: E402


class RedisDiscoveryLockTest(unittest.TestCase):
    def setUp(self):
        for name, exc in (("ConnectionError", RedisConnectionError), ("TimeoutError", RedisTimeoutError)):
            patcher = mock.patch.object(rc.redis, name, exc)
            patcher.start()
            self.addCleanup(patcher.stop)

        self.redis_config = mock.MagicMock()
        self.redis_config.REDIS_SERVER_HOST = "localhost"
        self.redis_config.REDIS_SERVER_PORT = 6379
        self.redis_config.REDIS_USER_NAME = ""
        self.redis_config.REDIS_USER_PASSWORD = ""

    @mock.patch("db.redis_client._fallback_lock")
    @mock.patch("db.redis_client.get_redis_client")
    @mock.patch("time.sleep", return_value=None)
    def test_acquire_lock_retries_on_connection_error_and_succeeds(self, mock_sleep, mock_get_client, mock_fallback):
        mock_client = mock.MagicMock()
        mock_client.set.side_effect = [
            RedisConnectionError("Connection refused"),
            RedisConnectionError("Loading dataset"),
            True,
        ]
        mock_get_client.return_value = mock_client

        executed = False
        with rc.acquire_discovery_lock("account-1", self.redis_config):
            executed = True

        self.assertTrue(executed)
        self.assertEqual(mock_client.set.call_count, 3)
        mock_fallback.assert_not_called()
        mock_client.eval.assert_called_once()

    @mock.patch("db.redis_client._fallback_lock")
    @mock.patch("db.redis_client.get_redis_client")
    @mock.patch("time.sleep", return_value=None)
    def test_acquire_lock_times_out_at_deadline_on_persistent_connection_error(
        self, mock_sleep, mock_get_client, mock_fallback
    ):
        mock_client = mock.MagicMock()
        mock_client.set.side_effect = RedisConnectionError("Connection refused")
        mock_get_client.return_value = mock_client

        with mock.patch("time.monotonic", side_effect=[0, 0, 100, 200, 301]):
            with self.assertRaises(TimeoutError):
                with rc.acquire_discovery_lock("account-1", self.redis_config):
                    pass

        mock_fallback.assert_not_called()


if __name__ == "__main__":
    unittest.main()
