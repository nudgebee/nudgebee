"""The shared Postgres pool names its connections (application_name).

Without a name, pg_stat_activity cannot say which service holds connections,
so a max_connections outage cannot be attributed. libpq reads PGAPPNAME, which
the pool sets before connecting unless one is already set.
"""

import os
import sys
from unittest import mock

_ENV_DEFAULTS = {
    "ENV": "DEV",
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

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

import db.database as database  # noqa: E402


def _create(monkeypatch, mode=None, preset=None):
    monkeypatch.setattr(database, "DB_POOL", None)
    monkeypatch.delenv("PGAPPNAME", raising=False)
    if preset is not None:
        monkeypatch.setenv("PGAPPNAME", preset)
    if mode is None:
        monkeypatch.delenv("COLLECTOR_MODE", raising=False)
    else:
        monkeypatch.setenv("COLLECTOR_MODE", mode)
    with mock.patch.object(database.psycopg2.pool, "ThreadedConnectionPool") as pool:
        database.create_db_connection_pool()
    assert pool.called
    return os.environ.get("PGAPPNAME")


def test_names_connections_by_mode(monkeypatch):
    assert _create(monkeypatch) == "k8s-collector"
    assert _create(monkeypatch, mode="both") == "k8s-collector"
    assert _create(monkeypatch, mode="worker") == "k8s-collector-worker"


def test_keeps_a_name_already_set(monkeypatch):
    assert _create(monkeypatch, mode="worker", preset="custom") == "custom"
