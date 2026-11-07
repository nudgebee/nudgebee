"""A RESOLVED finding must not close a firing that started after it ended.

Issue #43642: the "RESOLVED in title" path closed the latest open event of the
fingerprint, whenever it started. A resolve delivered late -- firing#1,
resolved#1, firing#2, then resolved#1 again -- closed firing#2, and an active
alert read as resolved. The lookup is now bounded by the resolve's end time.

Runs offline: heavy deps are stubbed before importing the handler, same as
test_resolved_event_notify.py. The SQL predicate itself is the same one the
api-server's live-Postgres test (TestLateResolveDoesNotCloseALaterFiring_Postgres)
exercises.
"""

import os
import sys
import unittest
from datetime import datetime, timezone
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

import handlers.event_handler as eh  # noqa: E402

_FINDING = {"fingerprint": "workload:KubePodCrashLooping", "title": "RESOLVED: KubePodCrashLooping"}


def _lookup(finding):
    with mock.patch.object(eh.database, "run_query", return_value=[]) as run_query:
        eh._latest_open_event_resolved_by("acct", "tenant", finding)
    run_query.assert_called_once()
    query, params = run_query.call_args.args
    return query, params


class LateResolveBoundTest(unittest.TestCase):
    def test_lookup_only_matches_firings_that_started_before_the_resolve(self):
        query, _ = _lookup(_FINDING)
        self.assertIn("(starts_at is null or starts_at <= %s)", query)
        self.assertIn("status != 'CLOSED'", query)

    def test_bound_is_the_reported_end_time_in_naive_utc(self):
        _, params = _lookup({**_FINDING, "ends_at": "2026-11-07T15:35:00+05:30"})
        self.assertEqual(params, ["acct", "tenant", _FINDING["fingerprint"], datetime(2026, 11, 7, 10, 5)])

    def test_without_an_end_time_the_bound_is_now(self):
        for ends_at in (None, "", "0001-01-01T00:00:00Z", "not-a-time"):
            with self.subTest(ends_at=ends_at):
                before = datetime.now(timezone.utc).replace(tzinfo=None)
                _, params = _lookup({**_FINDING, "ends_at": ends_at})
                after = datetime.now(timezone.utc).replace(tzinfo=None)
                self.assertTrue(before <= params[3] <= after, params[3])


if __name__ == "__main__":
    unittest.main()
