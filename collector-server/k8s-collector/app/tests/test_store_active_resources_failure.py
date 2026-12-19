"""A failed active_resources write must not count as a stored batch.

store_active_resources used to swallow DB errors, so the caller still recorded
batch progress and the snapshot completed with that batch's resources missing,
marking live resources inactive. The error must propagate (batch retried/DLQ'd,
no progress row, snapshot stays incomplete).

Runs offline: heavy deps are stubbed before importing the handler.
"""

import os
import sys
import unittest
from unittest import mock

_ENV_DEFAULTS = {
    "ENV": "DEV",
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

import handlers.discovery_handler as dh  # noqa: E402

RES = [{"external_resource_id": "e1", "resourse_id": "r1"}]


class StoreActiveResourcesFailureTest(unittest.TestCase):
    def test_store_propagates_db_error(self):
        with mock.patch.object(dh.database, "insert_data", side_effect=RuntimeError("db down")):
            with self.assertRaises(RuntimeError):
                dh.store_active_resources("acc", "ten", RES, "Pod", batch_id="b1")

    def test_failed_store_records_no_progress_and_no_reconcile(self):
        with mock.patch.object(dh.database, "insert_data", side_effect=RuntimeError("db down")), mock.patch.object(
            dh, "record_batch_progress"
        ) as progress, mock.patch.object(dh, "claim_reconcile") as claim:
            with self.assertRaises(RuntimeError):
                dh.stage_batch_and_should_reconcile("acc", "ten", "service", [("Pod", RES)], "b1", 1, True, True, True)
        progress.assert_not_called()
        claim.assert_not_called()


if __name__ == "__main__":
    unittest.main()
