"""A spend batch holding a single pod must store it.

The server-side spend sync posts pod allocations in batches. The resource
lookup used to build `IN {tuple(ids)}` into the SQL, and a one-element tuple
renders as ('x',), which Postgres rejects, so a batch with one pod failed and
the window was never marked synced.

Runs offline: heavy deps are stubbed before importing the module, same as
test_disabled_account_gate.py.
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

import handlers.spend_handler as spend_handler  # noqa: E402


class SinglePodBatchTest(unittest.TestCase):
    def test_lookup_passes_ids_as_a_parameter(self):
        pod = {
            "name": "ci/runner-1",
            "properties": {"namespace": "ci", "pod": "runner-1"},
            "window": {"start": "2026-10-28T00:00:00Z", "end": "2026-10-29T00:00:00Z"},
            "totalCost": 0.5,
        }
        with mock.patch.object(spend_handler.database, "run_query", return_value=[]) as run_query, mock.patch.object(
            spend_handler.database, "insert_data"
        ), mock.patch.object(spend_handler, "write_to_clickhouse"):
            spend_handler.process_service_spend([{"ci/runner-1": pod}], "tenant-1", "account-1")

        query = run_query.call_args.args[0]
        values = run_query.call_args.kwargs.get("values")
        self.assertIn("= ANY(%s)", query)
        self.assertNotIn("('", query, "ids must not be formatted into the SQL")
        self.assertEqual(len(values), 1)
        self.assertEqual(len(values[0]), 1)


if __name__ == "__main__":
    unittest.main()
