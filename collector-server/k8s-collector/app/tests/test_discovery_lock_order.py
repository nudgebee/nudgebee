"""Discovery writes for one account run concurrently and must not deadlock.

Messages for one account used to be serialized by a per-account Redis lock: a
slow message held every later one for that account, and after 300s the waiting
messages went to the DLQ. They now run concurrently, and deadlocks are prevented
by lock order instead: every upsert is sorted by its ON CONFLICT target, and every
multi-row UPDATE/DELETE on the discovery tables locks its rows in that same order
(database.ordered_update / ordered_delete). These tests pin each piece; the drift
gate fails when a new raw UPDATE/DELETE on those tables bypasses the helpers.

Runs offline: heavy deps are stubbed before importing the handler, same as
test_cloud_resources_upsert_lock.py. test_discovery_lock_order_pg.py runs the same
statements against a real Postgres.
"""

import os
import re
import sys
import unittest
from datetime import datetime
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

import handlers.batch_reconcile as br  # noqa: E402
import handlers.discovery_handler as dh  # noqa: E402
from db import database  # noqa: E402

ACCOUNT = "11111111-1111-1111-1111-111111111111"
TENANT = "22222222-2222-2222-2222-222222222222"


class _Deadlock(Exception):
    pgcode = "40P01"


class _OtherDbError(Exception):
    pgcode = "23505"


class ConflictSortKeyTest(unittest.TestCase):
    def test_sorts_by_the_conflict_target_in_column_order(self):
        key = database.conflict_sort_key(dh.pods_on_conflict)
        rows = [
            {"cloud_account_id": ACCOUNT, "tenant_id": TENANT, "cloud_resource_id": "c"},
            {"cloud_account_id": ACCOUNT, "tenant_id": TENANT, "cloud_resource_id": "a"},
            {"cloud_account_id": ACCOUNT, "tenant_id": TENANT, "cloud_resource_id": "b"},
        ]
        self.assertEqual([r["cloud_resource_id"] for r in sorted(rows, key=key)], ["a", "b", "c"])

    def test_none_sorts_last_and_mixed_types_do_not_raise(self):
        key = database.conflict_sort_key("ON CONFLICT (id) DO NOTHING")
        rows = [{"id": None}, {"id": 2}, {"id": "1"}]
        self.assertEqual([r["id"] for r in sorted(rows, key=key)], ["1", 2, None])

    def test_matches_postgres_c_collation_not_case_folded(self):
        # COLLATE "C" orders uppercase before lowercase; folding case here would
        # lock in a different order than the ordered UPDATEs.
        key = database.conflict_sort_key("ON CONFLICT(tenant_id,name,cloud_account_id) DO NOTHING")
        rows = [{"tenant_id": "t", "name": n, "cloud_account_id": "a"} for n in ("b", "B", "a")]
        self.assertEqual([r["name"] for r in sorted(rows, key=key)], ["B", "a", "b"])

    def test_quoted_target_columns_are_matched(self):
        key = database.conflict_sort_key('ON CONFLICT ("id") DO NOTHING')
        self.assertEqual([r["id"] for r in sorted([{"id": "b"}, {"id": "a"}], key=key)], ["a", "b"])

    def test_no_conflict_target_means_no_sort(self):
        self.assertIsNone(database.conflict_sort_key(""))
        self.assertIsNone(database.conflict_sort_key("ON CONFLICT DO NOTHING"))

    def test_every_discovery_upsert_has_a_parsable_target(self):
        for clause in (
            dh.resources_on_conflict,
            dh.pods_on_conflict,
            dh.workload_on_conflict,
            dh.nodes_on_conflict,
            dh.namespace_on_conflict,
        ):
            self.assertIsNotNone(database.conflict_sort_key(clause), clause[:60])


class InsertDataSortsBeforeChunkingTest(unittest.TestCase):
    def _run(self, rows, batch_size):
        executed = []
        cur = mock.MagicMock()
        cur.__enter__.return_value = cur
        cur.execute.side_effect = lambda query, params: executed.append(params)
        conn = mock.MagicMock()
        conn.cursor.return_value = cur
        pool = mock.MagicMock()
        pool.getconn.return_value = conn
        with mock.patch.object(database, "create_db_connection_pool", return_value=pool):
            database.insert_data("k8s_pods", rows, batch_size=batch_size, on_conflict=dh.pods_on_conflict)
        return executed

    def test_rows_reach_postgres_in_key_order_across_chunks(self):
        ids = ["d", "b", "e", "a", "c"]
        rows = [{"cloud_account_id": ACCOUNT, "tenant_id": TENANT, "cloud_resource_id": i} for i in ids]
        executed = self._run(rows, batch_size=2)
        # Each chunk binds 3 params per row; cloud_resource_id is the third.
        sent = [params[i + 2] for params in executed for i in range(0, len(params), 3)]
        self.assertEqual(sent, ["a", "b", "c", "d", "e"])
        self.assertEqual(len(executed), 3)


class DeadlockRetryTest(unittest.TestCase):
    def setUp(self):
        sleeper = mock.patch.object(database.time, "sleep")
        sleeper.start()
        self.addCleanup(sleeper.stop)

    def test_deadlock_victim_is_rolled_back_and_run_again(self):
        conn = mock.MagicMock()
        attempt = mock.MagicMock(side_effect=[_Deadlock(), "ok"])
        with mock.patch.object(database.otel_metrics, "record_db_deadlock_retry") as recorded:
            self.assertEqual(database._run_with_deadlock_retry(conn, "k8s_pods", attempt), "ok")
        self.assertEqual(attempt.call_count, 2)
        conn.rollback.assert_called_once()
        self.assertEqual([c.args[1] for c in recorded.call_args_list], ["retried", "recovered"])

    def test_single_attempt_success_records_nothing(self):
        with mock.patch.object(database, "DEADLOCK_ATTEMPTS", 1), mock.patch.object(
            database.otel_metrics, "record_db_deadlock_retry"
        ) as recorded:
            self.assertEqual(database._run_with_deadlock_retry(mock.MagicMock(), "k8s_pods", lambda: "ok"), "ok")
        recorded.assert_not_called()

    def test_other_errors_are_not_retried(self):
        attempt = mock.MagicMock(side_effect=_OtherDbError())
        with self.assertRaises(_OtherDbError):
            database._run_with_deadlock_retry(mock.MagicMock(), "k8s_pods", attempt)
        self.assertEqual(attempt.call_count, 1)

    def test_gives_up_after_the_last_attempt(self):
        attempt = mock.MagicMock(side_effect=_Deadlock())
        with mock.patch.object(database.otel_metrics, "record_db_deadlock_retry") as recorded:
            with self.assertRaises(_Deadlock):
                database._run_with_deadlock_retry(mock.MagicMock(), "k8s_pods", attempt)
        self.assertEqual(attempt.call_count, database.DEADLOCK_ATTEMPTS)
        self.assertEqual(recorded.call_args_list[-1].args[1], "exhausted")


class OrderedStatementShapeTest(unittest.TestCase):
    def test_update_locks_in_key_order_and_joins_on_the_unique_key(self):
        query = database.ordered_update(
            "k8s_pods", "is_active = false", "cloud_account_id = %s AND is_active = true", returning="t.name"
        )
        self.assertIn("ORDER BY cloud_resource_id FOR NO KEY UPDATE", query)
        self.assertIn(
            "t.cloud_resource_id = l.cloud_resource_id AND t.tenant_id = l.tenant_id "
            "AND t.cloud_account_id = l.cloud_account_id",
            query,
        )
        self.assertTrue(query.endswith("RETURNING t.name"))

    def test_text_keys_order_byte_wise_and_uuid_keys_carry_no_collation(self):
        for table, (_, order_by) in database.LOCK_ORDER.items():
            if "external_resource_id" in order_by or order_by.startswith("name"):
                self.assertIn('COLLATE "C"', order_by, table)
            else:
                self.assertNotIn("COLLATE", order_by, table)

    def test_cloud_resourses_is_joined_on_id_not_the_per_account_key(self):
        # external_resource_id is unique only per account; joining on it would
        # touch other accounts' rows.
        query = database.ordered_update("cloud_resourses", "is_active = false", "account = %s")
        self.assertIn("WHERE t.id = l.id", query)

    def test_delete_takes_for_update(self):
        query = database.ordered_delete("active_resources", "cloud_account_id = %s")
        self.assertIn('ORDER BY external_resource_id COLLATE "C", resource_type COLLATE "C" FOR UPDATE', query)


class SnapshotTimeTest(unittest.TestCase):
    def test_parses_both_agent_batch_id_shapes_as_naive_utc(self):
        nanos = 1793887251275416000  # 2026-11-05 14:00:51.275416 UTC
        expected = datetime(2026, 11, 5, 14, 0, 51, 275416)
        self.assertEqual(br.snapshot_started_at(f"snap-service-{nanos}"), expected)
        self.assertEqual(br.snapshot_started_at(f"snap-{nanos}"), expected)

    def test_unknown_shapes_carry_no_time(self):
        for batch_id in (None, "", "legacy-1", "snap-service-12", "batch-1793887251275416000", "snap-x-" + "9" * 40):
            self.assertIsNone(br.snapshot_started_at(batch_id), batch_id)


class LockScopeTest(unittest.TestCase):
    def test_only_the_legacy_full_load_takes_the_account_lock(self):
        cases = [
            ({}, False),  # incremental
            ({"batch_id": "snap-service-1793887251275416000", "batch_sequence": 1}, False),
            ({"full_load": True, "batch_id": "snap-1793887251275416000"}, False),
            ({"full_load": True}, True),  # Python agent single full load
            ({"batch_sequence": 2, "total_batches": 3}, True),  # Python agent batched full load
            ({"is_first_batch": True}, True),
            # The Python agent sends batch keys on every message, incrementals
            # included, and never a batch_id, so all of its messages keep the lock.
            (
                {
                    "full_load": False,
                    "batch_sequence": 1,
                    "total_batches": 1,
                    "is_first_batch": False,
                    "is_last_batch": False,
                },
                True,
            ),
        ]
        for extra, expected in cases:
            data = {"type": "service", "data": [], "tenant": TENANT, "cloud_account_id": ACCOUNT, **extra}
            self.assertEqual(dh._needs_account_lock(data), expected, extra)

    def test_incremental_messages_do_not_wait_on_the_lock(self):
        data = {"type": "service", "data": [], "tenant": TENANT, "cloud_account_id": ACCOUNT}
        with mock.patch.object(dh, "acquire_discovery_lock") as lock, mock.patch.object(
            dh, "_process_discovery"
        ) as process:
            dh.run_async_discovery_handler(data)
        lock.assert_not_called()
        process.assert_called_once()


class GcKeepsNewerSnapshotsTest(unittest.TestCase):
    def test_only_older_snapshots_are_dropped(self):
        with mock.patch.object(br.database, "run_query") as run:
            br.gc_superseded_active_resources(ACCOUNT, TENANT, "Pod", "snap-service-1793887251275416000")
        query, params = run.call_args.args
        self.assertIn("::numeric < %s", query)
        self.assertEqual(params[-1], 1793887251275416000)

    def test_untimed_batch_ids_keep_the_old_rule(self):
        with mock.patch.object(br.database, "run_query") as run:
            br.gc_superseded_active_resources(ACCOUNT, TENANT, "Pod", "legacy-1")
        query, params = run.call_args.args
        self.assertNotIn("::numeric", query)
        self.assertEqual(params, [ACCOUNT, TENANT, "Pod", "legacy-1"])


class OrderedWriteDriftGateTest(unittest.TestCase):
    """Every multi-row UPDATE/DELETE on a LOCK_ORDER table must go through the helpers."""

    # (file, enclosing function) pairs allowed to keep a raw statement, with why.
    ALLOWED = {
        # Deletes at most one row (the secondary unique key), so it cannot take
        # locks out of order.
        ("discovery_handler.py", "_safe_insert_cloud_resources"),
        # No callers.
        ("discovery_handler.py", "handle_full_load_deleted_resources"),
    }

    def test_no_raw_writes_on_ordered_tables(self):
        tables = "|".join(database.LOCK_ORDER)
        raw = re.compile(rf'"(?:UPDATE|DELETE FROM) (?:{tables})\b')
        offenders = []
        for name in ("discovery_handler.py", "batch_reconcile.py"):
            path = os.path.join(_APP_DIR, "handlers", name)
            function = None
            with open(path) as source:
                for lineno, line in enumerate(source, 1):
                    defined = re.match(r"def (\w+)", line)
                    if defined:
                        function = defined.group(1)
                    if raw.search(line) and (name, function) not in self.ALLOWED:
                        offenders.append(f"{name}:{lineno} in {function}")
        self.assertEqual(offenders, [], "use database.ordered_update / ordered_delete")


if __name__ == "__main__":
    unittest.main()
