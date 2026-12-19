"""A lost discovery lock stops the legacy full load and reaches the consumer.

Runs offline: heavy deps are stubbed before importing the handler, the same as
test_discovery_lock_order.py.
"""

import os
import sys
import threading
import unittest
from unittest import mock

_ENV_DEFAULTS = {
    "COLLECTOR_MODE": "worker",
    "COLLECTOR_DB_URL": "postgresql://u:p@localhost:5432/db?sslmode=disable",
    "NUDGEBEE_ENCRYPTION_KEY": "test-key",
    "ACTION_API_SERVER_TOKEN": "",
    "SERVICE_API_SERVER_URL": "http://localhost:8000",
    "RABBIT_MQ_HOST": "localhost",
    "RABBIT_MQ_PORT": "5672",
    "RABBIT_MQ_USERNAME": "guest",
    "RABBIT_MQ_PASSWORD": "guest",
    "REDIS_SERVER_HOST": "localhost",
    "REDIS_SERVER_PORT": "6379",
    "REDIS_USER_NAME": "",
    "REDIS_USER_PASSWORD": "",
    "CLICKHOUSE_ENABLED": "false",
    "CLICKHOUSE_HOST": "",
    "CLICKHOUSE_USER": "",
    "CLICKHOUSE_PASSWORD": "",
}
for _k, _v in _ENV_DEFAULTS.items():
    os.environ.setdefault(_k, _v)

for _mod in (
    "redis",
    "psycopg2",
    "psycopg2.extras",
    "psycopg2.pool",
    "clickhouse_driver",
    "clickhouse_connect",
    "clickhouse_connect.driver",
    "clickhouse_connect.driver.client",
    "clickhouse_connect.driver.query",
    "clickhouse_connect.driver.summary",
):
    sys.modules.setdefault(_mod, mock.MagicMock())

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

import db.redis_client as rc  # noqa: E402
import handlers.discovery_handler as dh  # noqa: E402

ACCOUNT = "11111111-1111-1111-1111-111111111111"
TENANT = "22222222-2222-2222-2222-222222222222"


class _LostRenewer:
    """Stands in for a renewer whose lock passed to another worker."""

    account_id = ACCOUNT

    def __init__(self):
        self.lost = threading.Event()
        self.lost.set()


class DiscoveryLockLostTest(unittest.TestCase):
    def setUp(self):
        rc._held.renewer = _LostRenewer()
        self.addCleanup(setattr, rc._held, "renewer", None)

    def test_reconcile_stops_and_is_not_reported_as_an_insert_failure(self):
        deletion = mock.patch.object(dh, "handle_active_resources_deletion")
        with deletion as delete, mock.patch.object(dh, "_safe_insert_cloud_resources"), mock.patch.object(
            dh, "process_deleted_resources"
        ), mock.patch.object(dh, "should_skip_cleanup", return_value=False), mock.patch.object(
            dh.logging, "exception"
        ) as logged_failure:
            with self.assertRaises(rc.DiscoveryLockLost):
                dh.update_resources(ACCOUNT, [], [], [], TENANT, [], should_cleanup=True, metadata={})
        delete.assert_not_called()
        logged_failure.assert_not_called()

    def test_legacy_first_batch_does_not_clear_after_losing_the_lock(self):
        with mock.patch.object(dh, "clear_active_resources") as clear, mock.patch.object(dh, "store_active_resources"):
            with self.assertRaises(rc.DiscoveryLockLost):
                dh.stage_batch_and_should_reconcile(
                    ACCOUNT, TENANT, "service", [("Pod", [])], None, 1, True, True, True
                )
        clear.assert_not_called()

    def test_lock_loss_is_logged_as_a_lock_loss(self):
        with self.assertLogs(rc.logger, level="ERROR") as logs:
            with self.assertRaises(rc.DiscoveryLockLost):
                rc.ensure_discovery_lock_held()
        self.assertIn(f"Discovery lock for {ACCOUNT} lost", logs.output[0])


if __name__ == "__main__":
    unittest.main()
