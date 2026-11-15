"""The collector's DB pool must identify itself as application_name=k8s-collector.

The default-provider audit trigger reads current_setting('application_name') to
attribute writes that carry no audit context; 'k8s-collector' maps to the
K8S_COLLECTOR_SERVICE actor. Without it those writes are recorded as UNKNOWN.

Runs offline: psycopg2 is stubbed before importing the module.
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

for _mod in ("psycopg2", "psycopg2.extras", "psycopg2.pool"):
    sys.modules.setdefault(_mod, mock.MagicMock())

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

import db.database as database  # noqa: E402


class DbPoolApplicationNameTest(unittest.TestCase):
    def test_pool_sets_application_name(self):
        with mock.patch.object(database, "DB_POOL", None), mock.patch.object(
            database.Configs, "COLLECTOR_DB_URL", "postgresql://u:p@db-host:5432/nudgebee?sslmode=disable"
        ), mock.patch.object(database.psycopg2.pool, "ThreadedConnectionPool") as pool_cls:
            database.create_db_connection_pool()

        pool_cls.assert_called_once()
        kwargs = pool_cls.call_args.kwargs
        self.assertEqual(kwargs["application_name"], "k8s-collector")
        self.assertEqual(kwargs["host"], "db-host")
        self.assertEqual(kwargs["database"], "nudgebee")
        self.assertEqual(kwargs["sslmode"], "disable")


if __name__ == "__main__":
    unittest.main()
