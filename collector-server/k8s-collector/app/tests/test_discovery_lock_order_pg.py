"""Discovery lock order against a real, migrated Postgres.

The handler catches and logs every exception in its reconcile path, so a bad
statement (a column that does not exist, a COLLATE on a uuid) would not fail a
mocked test: it would silently stop deactivating resources. These tests run the
real statements through the real handler functions, check that each ordered
statement locks above its sort, and race concurrent writers for one account
expecting zero deadlocks.

Skipped unless K8S_COLLECTOR_TEST_PG_URL points at a database migrated with
api-server/migrations (atlas). Run this file on its own, because the offline
tests replace psycopg2 with a mock:

    K8S_COLLECTOR_TEST_PG_URL=postgresql://postgres:pw@127.0.0.1:5432/nudgebee?sslmode=disable \
        poetry run pytest tests/test_discovery_lock_order_pg.py

K8S_COLLECTOR_TEST_ROUNDS sets the race rounds (default 30). With
K8S_COLLECTOR_TEST_CONTROL=1 the race also runs with the ordering switched off
and must deadlock at least once, which shows the race can catch a regression.
"""

import json
import logging
import os
import random
import sys
import threading
import unittest
import uuid
from datetime import datetime, timedelta
from unittest import mock

PG_URL = os.environ.get("K8S_COLLECTOR_TEST_PG_URL")
ROUNDS = int(os.environ.get("K8S_COLLECTOR_TEST_ROUNDS", "30"))
CONTROL = os.environ.get("K8S_COLLECTOR_TEST_CONTROL") == "1"

if PG_URL:
    os.environ["COLLECTOR_DB_URL"] = PG_URL
    for _k, _v in {
        "ENV": "DEV",
        "COLLECTOR_MODE": "worker",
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
    }.items():
        os.environ.setdefault(_k, _v)

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

_REAL_PSYCOPG2 = not isinstance(sys.modules.get("psycopg2"), mock.MagicMock)

if PG_URL and _REAL_PSYCOPG2:
    import handlers.batch_reconcile as br  # noqa: E402
    import handlers.discovery_handler as dh  # noqa: E402
    from db import database  # noqa: E402

PODS = 3000
SNAPSHOT_NANOS = 1793887251275416000
SNAPSHOT_AT = datetime(2026, 11, 5, 14, 0, 51)


def _uuid(name: str) -> str:
    return str(uuid.uuid5(uuid.NAMESPACE_URL, name))


@unittest.skipUnless(PG_URL, "K8S_COLLECTOR_TEST_PG_URL not set")
@unittest.skipUnless(_REAL_PSYCOPG2, "psycopg2 is mocked by another test module; run this file on its own")
class DiscoveryLockOrderPgTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.account = str(uuid.uuid4())
        cls.tenant = str(uuid.uuid4())
        user = str(uuid.uuid4())
        database.run_query(
            "INSERT INTO users (id, username, display_name) VALUES (%s, %s, 'lock order test')",
            [user, f"lock-order-{user}"],
        )
        database.run_query(
            "INSERT INTO tenant (id, name, created_by, updated_by) VALUES (%s, %s, %s, %s)",
            [cls.tenant, f"lock-order-{cls.tenant}", user, user],
        )
        database.run_query(
            "INSERT INTO cloud_accounts (id, account_name, created_by, updated_by, tenant, account_type, "
            "cloud_provider) VALUES (%s, 'lock order test', %s, %s, %s, 'k8s', 'K8s')",
            [cls.account, user, user, cls.tenant],
        )
        cls.user = user
        cls.pod_ids = [_uuid(f"{cls.account}/pod-{i}") for i in range(PODS)]

    @classmethod
    def tearDownClass(cls):
        cls._delete_account_rows(cls.account)
        database.run_query("DELETE FROM cloud_accounts WHERE id = %s", [cls.account])
        database.run_query("DELETE FROM tenant WHERE id = %s", [cls.tenant])
        database.run_query("DELETE FROM users WHERE id = %s", [cls.user])

    @staticmethod
    def _delete_account_rows(account):
        for table, column in (
            ("events", "cloud_account_id"),
            ("active_resources", "cloud_account_id"),
            ("discovery_batch_progress", "cloud_account_id"),
            ("k8s_pods", "cloud_account_id"),
            ("k8s_workloads", "cloud_account_id"),
            ("k8s_nodes", "cloud_account_id"),
            ("k8s_namespaces", "cloud_account_id"),
            ("cloud_resourses", "account"),
        ):
            database.run_query(f"DELETE FROM {table} WHERE {column}::text = %s", [account])

    def setUp(self):
        self._reset()

    # ---- fixtures -------------------------------------------------------

    def _pod_resource(self, pod_id, last_seen):
        return {
            "id": pod_id,
            "region": "global",
            "arn": "k8s://ns/Pod/" + pod_id,
            "tenant": self.tenant,
            "first_seen": "2026-11-01T00:00:00",
            "last_seen": last_seen.isoformat(),
            "resourse_id": "ns/Pod/" + pod_id,
            "name": pod_id,
            "account": self.account,
            "cloud_provider": "K8s",
            "type": "Pod",
            "service_name": "kubernetes",
            "external_resource_id": pod_id,
            "meta": json.dumps({"resource_version": None}),
            "tags": "[]",
            "is_active": True,
            "status": "Active",
        }

    def _pod_row(self, pod_id, last_seen):
        return {
            "tenant_id": self.tenant,
            "cloud_account_id": self.account,
            "cloud_resource_id": pod_id,
            "external_id": "ns/Pod/" + pod_id,
            "namespace": "ns",
            "is_active": True,
            "creation_time": "2026-11-01T00:00:00",
            "labels": {},
            "meta": {},
            "name": pod_id,
            "last_seen": last_seen.isoformat(),
            "node_name": "node-1",
            "restart_count": {"app": 0},
            "status": "Running",
        }

    def _reset(self):
        self._delete_account_rows(self.account)
        before = SNAPSHOT_AT - timedelta(hours=1)
        self._upsert_pods(self.pod_ids, before)

    def _upsert_pods(self, pod_ids, last_seen):
        dh._safe_insert_cloud_resources([self._pod_resource(p, last_seen) for p in pod_ids], dh.resources_on_conflict)
        dh.process_services_updates(self.account, [dh.PodDetails(**self._pod_row(p, last_seen)) for p in pod_ids], [])

    def _stage_snapshot(self, pod_ids, batch_id):
        dh.store_active_resources(
            self.account,
            self.tenant,
            [{"external_resource_id": p, "resourse_id": "ns/Pod/" + p} for p in pod_ids],
            "Pod",
            batch_id=batch_id,
        )

    def _active(self, table, column, ids):
        rows = database.run_query(
            f"SELECT {column}::text, is_active FROM {table} WHERE {column}::text = ANY(%s)", [list(ids)]
        )
        return {r[0]: r[1] for r in rows}

    # ---- every converted statement runs and does its job ------------------

    def test_reconcile_deactivates_absent_pods_but_not_ones_seen_after_the_snapshot(self):
        batch_id = f"snap-service-{SNAPSHOT_NANOS}"
        present, absent_old, absent_new = self.pod_ids[:100], self.pod_ids[100:110], self.pod_ids[110:120]
        self._upsert_pods(absent_new, SNAPSHOT_AT + timedelta(seconds=30))
        self._stage_snapshot(present, batch_id)

        with self.assertNoLogs(level=logging.ERROR):
            dh.handle_active_resources_deletion(self.account, self.tenant, "Pod", None, batch_id=batch_id)

        for table, column in (("cloud_resourses", "external_resource_id"), ("k8s_pods", "cloud_resource_id")):
            state = self._active(table, column, present + absent_old + absent_new)
            self.assertTrue(all(state[p] for p in present), table)
            self.assertFalse(any(state[p] for p in absent_old), table)
            self.assertTrue(all(state[p] for p in absent_new), table)

    def test_every_type_reconciles_without_sql_errors(self):
        batch_id = f"snap-x-{SNAPSHOT_NANOS}"
        self._stage_snapshot(self.pod_ids[:10], batch_id)
        for resource_type in ("Pod", "workload", "Job", "node", "Namespace", "service"):
            with self.subTest(resource_type=resource_type), self.assertNoLogs(level=logging.ERROR):
                dh.handle_active_resources_deletion(self.account, self.tenant, resource_type, None, batch_id)
                dh.handle_active_resources_deletion(self.account, self.tenant, resource_type, 0, "snap-empty-1")

    def test_tombstones_and_resolved_writes_run_without_sql_errors(self):
        pod = self.pod_ids[0]
        with self.assertNoLogs(level=logging.ERROR):
            dh.process_deleted_resources(self.account, {pod: "ns/Pod/" + pod}, self.tenant)
            dh.extract_disabled_nodes(self.account, {self.pod_ids[1]: "node"}, self.tenant)
            dh.delete_resources(self.account, {self.pod_ids[3]: "x"})
            dh.run_resolved_namespace(["ns"], self.tenant, self.account)
            dh.clear_active_resources(self.account, self.tenant, "Pod")
            dh.close_events_with_history(self.account, "cloud_resource_id = ANY(%s::uuid[])", [[pod]], "test")
        self.assertFalse(self._active("k8s_pods", "cloud_resource_id", [pod])[pod])

    def test_gc_keeps_rows_of_a_newer_snapshot(self):
        older, newer = f"snap-service-{SNAPSHOT_NANOS}", f"snap-service-{SNAPSHOT_NANOS + 10**12}"
        self._stage_snapshot(self.pod_ids[:5], older)
        self._stage_snapshot(self.pod_ids[5:10], newer)
        br.gc_superseded_active_resources(self.account, self.tenant, "Pod", older)
        remaining = database.run_query(
            "SELECT DISTINCT batch_id FROM active_resources WHERE cloud_account_id = %s", [self.account]
        )
        self.assertEqual({r[0] for r in remaining}, {older, newer})
        br.gc_superseded_active_resources(self.account, self.tenant, "Pod", newer)
        remaining = database.run_query(
            "SELECT DISTINCT batch_id FROM active_resources WHERE cloud_account_id = %s", [self.account]
        )
        self.assertEqual({r[0] for r in remaining}, {newer})

    def test_ordered_statements_lock_above_their_sort(self):
        for table in database.LOCK_ORDER:
            keys, _ = database.LOCK_ORDER[table]
            where = "true" if table != "cloud_resourses" else "account = %s"
            params = [self.account] if table == "cloud_resourses" else None
            for query in (
                database.ordered_update(table, f"{keys[0]} = t.{keys[0]}", where),
                database.ordered_delete(table, where),
            ):
                with self.subTest(table=table, query=query[:30]):
                    plan = database.run_query("EXPLAIN (FORMAT JSON) " + query, params)[0][0]
                    self.assertTrue(_lock_rows_above_sort(plan[0]["Plan"]), json.dumps(plan)[:400])

    # ---- concurrent writers for one account --------------------------------

    def _race(self, rounds):
        """Concurrent snapshot upserts, incremental upserts, reconciles and
        tombstones for one account. Returns how many deadlocks Postgres raised."""
        deadlocks = []
        record = mock.patch.object(
            database.otel_metrics,
            "record_db_deadlock_retry",
            side_effect=lambda op, outcome: deadlocks.append((op, outcome)) if outcome != "recovered" else None,
        )
        batch_id = f"snap-service-{SNAPSHOT_NANOS}"
        self._stage_snapshot(self.pod_ids[: PODS - 200], batch_id)
        writers = [
            lambda: self._upsert_pods(random.sample(self.pod_ids, PODS), SNAPSHOT_AT),
            lambda: self._upsert_pods(random.sample(self.pod_ids, 100), SNAPSHOT_AT),
            lambda: self._upsert_pods(random.sample(self.pod_ids, 100), SNAPSHOT_AT),
            lambda: dh.handle_active_resources_deletion(self.account, self.tenant, "Pod", None, batch_id),
            lambda: dh.process_deleted_resources(
                self.account, {p: "ns/Pod/" + p for p in random.sample(self.pod_ids, 50)}, self.tenant
            ),
        ]
        errors = []
        with record:
            for _ in range(rounds):
                pair = random.sample(writers, 2)

                def run(fn):
                    try:
                        fn()
                    except Exception as e:  # deadlock exhausted, or anything else
                        errors.append(e)

                threads = [threading.Thread(target=run, args=(fn,)) for fn in pair]
                for t in threads:
                    t.start()
                for t in threads:
                    t.join()
        return deadlocks, errors

    def test_concurrent_writers_for_one_account_do_not_deadlock(self):
        deadlocks, errors = self._race(ROUNDS)
        self.assertEqual(deadlocks, [])
        self.assertEqual(errors, [])

    @unittest.skipUnless(CONTROL, "K8S_COLLECTOR_TEST_CONTROL not set")
    def test_control_without_ordering_the_same_race_deadlocks(self):
        def unordered_update(table, set_clause, where, returning=""):
            query = f"UPDATE {table} AS t SET {set_clause} WHERE {where}"
            return query + (f" RETURNING {returning}" if returning else "")

        with mock.patch.object(database, "conflict_sort_key", return_value=None), mock.patch.object(
            database, "ordered_update", side_effect=unordered_update
        ):
            deadlocks, _ = self._race(ROUNDS)
        self.assertGreater(len(deadlocks), 0)


def _lock_rows_above_sort(node) -> bool:
    """LockRows must consume rows already in ORDER BY order: from a Sort, or from
    an index scan the planner chose because it yields that order (otherwise it
    would have put a Sort between the two)."""
    if node.get("Node Type") == "LockRows":
        child = node.get("Plans", [{}])[0]
        return child.get("Node Type") in ("Sort", "Incremental Sort", "Index Scan", "Index Only Scan")
    return any(_lock_rows_above_sort(child) for child in node.get("Plans", []))


if __name__ == "__main__":
    unittest.main()
