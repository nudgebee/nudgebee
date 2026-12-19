"""Pod/workload/Job tombstones applied out of order, against a real, migrated Postgres.

Discovery messages for one account are applied concurrently and retried out of
order, so a deletion can reach the collector before or after state that the
agent sent around it. Each test replays one interleaving through the real
handler functions and checks that `is_active` ends up matching the cluster in
cloud_resourses and in k8s_pods / k8s_workloads. The churn tests generate a
random history of creates, updates, deletes and same-name recreations with
snapshots in between, apply every message the agent would send in a shuffled
order (sequentially and from concurrent workers), and compare the result with
the cluster's final state.

Skipped unless K8S_COLLECTOR_TEST_PG_URL points at a database migrated with
api-server/migrations. Run this file on its own, because the offline tests
replace psycopg2 with a mock:

    K8S_COLLECTOR_TEST_PG_URL=postgresql://postgres:pw@127.0.0.1:5432/nudgebee?sslmode=disable \\
        poetry run pytest tests/test_tombstone_ordering_pg.py
"""

import os
import random
import sys
import threading
import unittest
import uuid
from unittest import mock

PG_URL = os.environ.get("K8S_COLLECTOR_TEST_PG_URL")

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
    import handlers.discovery_handler as dh  # noqa: E402
    from db import database  # noqa: E402
    from tests.test_discovery_lock_order_pg import _lock_rows_above_sort  # noqa: E402

# A snapshot that started at 2026-11-05T14:00:51Z, before every message below.
SNAPSHOT_BATCH = "snap-service-1793887251275416000"
SEEN_MS = 1793887300000


def _pod(uid, rv, deleted=False, name="web-0", seen_ms=SEEN_MS):
    return {
        "service_key": f"ns/Pod/{name}",
        "type": "Pod",
        "deleted": deleted,
        "name": name,
        "namespace": "ns",
        "uid": uid,
        "resource_version": rv,
        "creation_time": "2026-11-05T14:00:00Z",
        "update_time": seen_ms,
        "status": "Running",
        "node_name": "node-1",
        "restart_count": {"app": 0},
        "config": {"labels": {"app": "web"}, "owner": [{"name": "web", "kind": "StatefulSet"}]},
    }


def _statefulset(rv, deleted=False):
    return {
        "service_key": "ns/StatefulSet/web",
        "type": "StatefulSet",
        "deleted": deleted,
        "name": "web",
        "namespace": "ns",
        "resource_version": rv,
        "creation_time": "2026-11-05T14:00:00Z",
        "update_time": SEEN_MS,
        "status": "Running",
        "total_pods": 1,
        "ready_pods": 1,
        "config": {"labels": {"app": "web"}, "owner": []},
    }


def _job(rv, deleted=False):
    return {
        "service_key": "ns/Job/backup",
        "type": "Job",
        "deleted": deleted,
        "name": "backup",
        "namespace": "ns",
        "resource_version": rv,
        "created_at": "2026-11-05T14:00:00Z",
        "updated_at": SEEN_MS,
        "job_data": {},
        "status": {},
        "config": {"labels": {}},
    }


@unittest.skipUnless(PG_URL, "K8S_COLLECTOR_TEST_PG_URL not set")
@unittest.skipUnless(_REAL_PSYCOPG2, "psycopg2 is mocked by another test module; run this file on its own")
class _AccountCase(unittest.TestCase):
    """One throwaway tenant and cloud account, emptied before each test."""

    @classmethod
    def setUpClass(cls):
        cls.account = str(uuid.uuid4())
        cls.tenant = str(uuid.uuid4())
        cls.user = str(uuid.uuid4())
        database.run_query(
            "INSERT INTO users (id, username, display_name) VALUES (%s, %s, 'tombstone test')",
            [cls.user, f"tombstone-{cls.user}"],
        )
        database.run_query(
            "INSERT INTO tenant (id, name, created_by, updated_by) VALUES (%s, %s, %s, %s)",
            [cls.tenant, f"tombstone-{cls.tenant}", cls.user, cls.user],
        )
        database.run_query(
            "INSERT INTO cloud_accounts (id, account_name, created_by, updated_by, tenant, account_type, "
            "cloud_provider) VALUES (%s, 'tombstone test', %s, %s, %s, 'k8s', 'K8s')",
            [cls.account, cls.user, cls.user, cls.tenant],
        )

    @classmethod
    def tearDownClass(cls):
        cls._delete_account_rows()
        database.run_query("DELETE FROM cloud_accounts WHERE id = %s", [cls.account])
        database.run_query("DELETE FROM tenant WHERE id = %s", [cls.tenant])
        database.run_query("DELETE FROM users WHERE id = %s", [cls.user])

    @classmethod
    def _delete_account_rows(cls):
        for table, column in (
            ("events", "cloud_account_id"),
            ("active_resources", "cloud_account_id"),
            ("discovery_batch_progress", "cloud_account_id"),
            ("k8s_pods", "cloud_account_id"),
            ("k8s_workloads", "cloud_account_id"),
            ("cloud_resourses", "account"),
        ):
            database.run_query(f"DELETE FROM {table} WHERE {column}::text = %s", [cls.account])

    def setUp(self):
        self._delete_account_rows()
        patches = [
            mock.patch.object(dh, "should_skip_cleanup", return_value=False),
            mock.patch.object(dh, "record_cleanup_done"),
            mock.patch("handlers.kg_update.publish_message"),
        ]
        for p in patches:
            p.start()
            self.addCleanup(p.stop)

    # ---- message replay ---------------------------------------------------

    def incremental(self, *items):
        dh.run_service_discovery(list(items), self.tenant, self.account, is_batch_operation=False)

    def snapshot(self, *items):
        """A complete one-batch snapshot, including its reconcile."""
        dh.run_service_discovery(
            list(items),
            self.tenant,
            self.account,
            is_batch_operation=True,
            is_first_batch=True,
            is_last_batch=True,
            batch_id=SNAPSHOT_BATCH,
            batch_sequence=1,
        )

    def jobs(self, *items):
        dh.run_job_discovery(list(items), self.tenant, self.account, is_batch_operation=False)

    def state(self, service_key, table):
        _id = dh.generate_uuid_from_string(service_key + self.account)
        column = "external_resource_id" if table == "cloud_resourses" else "cloud_resource_id"
        rows = database.run_query(
            f"SELECT is_active, meta->>'uid' FROM {table} WHERE {column}::text = %s",
            [_id],
        )
        self.assertEqual(len(rows), 1, f"{service_key} in {table}")
        return rows[0][0], rows[0][1]

    def assertPod(self, active, uid=None):
        for table in ("cloud_resourses", "k8s_pods"):
            is_active, stored_uid = self.state("ns/Pod/web-0", table)
            self.assertEqual(is_active, active, table)
            if uid is not None:
                self.assertEqual(stored_uid, uid, table)


@unittest.skipUnless(PG_URL, "K8S_COLLECTOR_TEST_PG_URL not set")
@unittest.skipUnless(_REAL_PSYCOPG2, "psycopg2 is mocked by another test module; run this file on its own")
class TombstoneOrderingPgTest(_AccountCase):
    # ---- the three interleavings from the bug report ----------------------

    def test_snapshot_listed_before_the_delete_does_not_resurrect_the_pod(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 100, deleted=True))
        self.snapshot(_pod("uid-1", 100))
        self.assertPod(active=False)

    def test_late_tombstone_of_the_old_pod_does_not_hide_the_recreated_one(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-2", 205))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.assertPod(active=True, uid="uid-2")

    def test_retried_tombstone_does_not_hide_the_recreated_pod(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.incremental(_pod("uid-2", 205))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.assertPod(active=True, uid="uid-2")

    # ---- what must keep working ------------------------------------------

    def test_tombstone_in_order_deactivates_the_pod(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.assertPod(active=False)

    def test_recreated_pod_after_its_predecessors_tombstone_is_active(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.incremental(_pod("uid-2", 205))
        self.assertPod(active=True, uid="uid-2")

    def test_later_change_of_the_same_pod_after_its_tombstone_is_stale(self):
        # The same uid never comes back once deleted.
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.incremental(_pod("uid-1", 150))
        self.assertPod(active=False)

    def test_tombstone_of_the_recreated_pod_before_its_own_upsert(self):
        # uid-2 is created and deleted; its tombstone overtakes its upsert, and
        # a snapshot listed before either is applied last.
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-2", 300, deleted=True))
        self.incremental(_pod("uid-2", 250))
        self.snapshot(_pod("uid-1", 100))
        self.assertPod(active=False)

    def test_tombstone_without_version_or_uid_still_applies(self):
        # Agents that send neither keep the previous behaviour.
        legacy = _pod(None, None)
        self.incremental(legacy)
        self.incremental({**legacy, "deleted": True})
        self.assertPod(active=False)
        self.incremental(legacy)
        self.assertPod(active=True)

    def test_unrelated_pod_in_the_snapshot_is_unaffected(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-1", 100, deleted=True))
        self.snapshot(_pod("uid-1", 100), _pod("uid-9", 101, name="other"))
        self.assertPod(active=False)
        self.assertEqual(self.state("ns/Pod/other", "k8s_pods")[0], True)

    def test_tombstone_before_the_first_upsert_leaves_the_pod_deleted(self):
        # A pod created and deleted within seconds: its deletion is applied
        # before its creation, which then must not insert it as active.
        self.incremental(_pod("uid-1", 200, deleted=True))
        self.assertPod(active=False)
        self.incremental(_pod("uid-1", 100))
        self.assertPod(active=False)

    def test_stale_tombstone_closes_no_events_of_the_recreated_pod(self):
        self.incremental(_pod("uid-1", 100))
        self.incremental(_pod("uid-2", 205))
        with mock.patch.object(dh, "close_events_with_history") as closer:
            self.incremental(_pod("uid-1", 200, deleted=True))
        closer.assert_not_called()

    def test_tombstone_statements_lock_rows_above_their_sort(self):
        self.incremental(_pod("uid-1", 100), _statefulset(100))
        statements = []
        real = database.run_query

        def record(query, values=None, **kwargs):
            if query.startswith("UPDATE") and "jsonb_to_recordset" in query:
                statements.append((query, values))
            return real(query, values, **kwargs)

        with mock.patch.object(database, "run_query", side_effect=record):
            self.incremental(_pod("uid-1", 200, deleted=True), _statefulset(200, deleted=True))
        self.assertGreaterEqual(len(statements), 4)
        for query, values in statements:
            plan = real("EXPLAIN (FORMAT JSON) " + query, values)[0][0]
            self.assertTrue(_lock_rows_above_sort(plan[0]["Plan"]), query[:60])

    # ---- workloads and Jobs share the rules -------------------------------

    def test_workload_deactivated_by_a_reconcile_still_records_the_tombstone(self):
        # Both tables must refuse the stale snapshot, not only cloud_resourses.
        self.incremental(_statefulset(100))
        _id = dh.generate_uuid_from_string("ns/StatefulSet/web" + self.account)
        database.run_query("UPDATE cloud_resourses SET is_active = false WHERE external_resource_id = %s", [_id])
        database.run_query("UPDATE k8s_workloads SET is_active = false WHERE cloud_resource_id = %s", [_id])
        self.incremental(_statefulset(100, deleted=True))
        self.snapshot(_statefulset(100))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertFalse(self.state("ns/StatefulSet/web", table)[0], table)

    def test_job_tombstone_before_the_first_upsert_leaves_the_job_deleted(self):
        self.jobs(_job(200, deleted=True))
        self.jobs(_job(100))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertFalse(self.state("ns/Job/backup", table)[0], table)

    def test_highest_job_tombstone_in_one_batch_wins(self):
        self.jobs(_job(150))
        self.jobs(_job(100, deleted=True), _job(200, deleted=True))
        self.jobs(_job(160))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertFalse(self.state("ns/Job/backup", table)[0], table)

    def test_snapshot_does_not_resurrect_a_deleted_workload(self):
        self.incremental(_statefulset(100))
        self.incremental(_statefulset(100, deleted=True))
        self.snapshot(_statefulset(100))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertFalse(self.state("ns/StatefulSet/web", table)[0], table)

    def test_late_job_tombstone_does_not_hide_the_recreated_job(self):
        self.jobs(_job(100))
        self.jobs(_job(205))
        self.jobs(_job(200, deleted=True))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertTrue(self.state("ns/Job/backup", table)[0], table)

    def test_stale_job_upsert_does_not_resurrect_a_deleted_job(self):
        self.jobs(_job(100))
        self.jobs(_job(100, deleted=True))
        self.jobs(_job(100))
        for table in ("cloud_resourses", "k8s_workloads"):
            self.assertFalse(self.state("ns/Job/backup", table)[0], table)


# ---- churn replay ------------------------------------------------------------

CHURN_BASE_MS = 1793887000000


def _churn(seed, names=6, steps=80):
    """A random cluster history and every message the agent sends for it.

    resource_version is a cluster-wide counter, as in etcd; the agent's clock
    reads CHURN_BASE_MS + rv. A deletion's tombstone carries either the
    deletion's own version (a watch DELETED event) or the last version the
    agent saw (a delete missed during a watch gap, DeletedFinalStateUnknown).
    Returns (messages, final) where final maps a pod name to its live uid or
    None, and each message is ("incremental" | "snapshot", items, snapshot_rv).
    """
    rnd = random.Random(seed)
    rv = 1000
    live = {}  # name -> (uid, rv of its last state)
    messages = []
    uids = 0

    def state(name, uid, at, deleted=False):
        return _pod(uid, at, deleted=deleted, name=name, seen_ms=CHURN_BASE_MS + rv)

    for _ in range(steps):
        rv += 1
        name = f"pod-{rnd.randrange(names)}"
        roll = rnd.random()
        if name not in live:
            uids += 1
            live[name] = (f"uid-{uids}", rv)
            messages.append(("incremental", [state(name, *live[name])], None))
        elif roll < 0.45:
            live[name] = (live[name][0], rv)
            messages.append(("incremental", [state(name, *live[name])], None))
        elif roll < 0.85:
            uid, last = live.pop(name)
            at = rv if rnd.random() < 0.7 else last
            messages.append(("incremental", [state(name, uid, at, deleted=True)], None))
            if roll >= 0.65:  # recreated under the same name (StatefulSet)
                rv += 1
                uids += 1
                live[name] = (f"uid-{uids}", rv)
                messages.append(("incremental", [state(name, *live[name])], None))
        else:
            items = [state(n, uid, at) for n, (uid, at) in sorted(live.items())]
            messages.append(("snapshot", items, rv))
    final = {f"pod-{i}": live.get(f"pod-{i}", (None,))[0] for i in range(names)}
    return messages, final


@unittest.skipUnless(PG_URL, "K8S_COLLECTOR_TEST_PG_URL not set")
@unittest.skipUnless(_REAL_PSYCOPG2, "psycopg2 is mocked by another test module; run this file on its own")
class ChurnReplayPgTest(_AccountCase):
    SEEDS = range(int(os.environ.get("K8S_COLLECTOR_TEST_CHURN_SEEDS", "25")))

    def apply(self, message):
        kind, items, snapshot_rv = message
        if kind == "incremental":
            self.incremental(*items)
            return
        nanos = (CHURN_BASE_MS + snapshot_rv) * 1_000_000
        dh.run_service_discovery(
            items,
            self.tenant,
            self.account,
            is_batch_operation=True,
            is_first_batch=True,
            is_last_batch=True,
            batch_id=f"snap-service-{nanos}",
            batch_sequence=1,
            metadata={"total_pods": len(items), "total_workloads": 0},
        )

    def assertMatchesCluster(self, final, context):
        rows = database.run_query(
            "SELECT p.name, p.is_active, p.meta->>'uid', c.is_active FROM k8s_pods p "
            "JOIN cloud_resourses c ON c.external_resource_id = p.cloud_resource_id::text "
            "WHERE p.cloud_account_id = %s",
            [self.account],
        )
        stored = {name: (pod_active, uid, resource_active) for name, pod_active, uid, resource_active in rows}
        for name, uid in final.items():
            if name not in stored:
                self.assertIsNone(uid, f"{context}: {name} is live but has no row")
                continue
            pod_active, stored_uid, resource_active = stored[name]
            self.assertEqual(pod_active, uid is not None, f"{context}: {name} k8s_pods ({stored_uid} vs {uid})")
            self.assertEqual(resource_active, uid is not None, f"{context}: {name} cloud_resourses")
            if uid is not None:
                self.assertEqual(stored_uid, uid, f"{context}: {name} uid")

    def test_shuffled_replay_matches_the_cluster(self):
        for seed in self.SEEDS:
            with self.subTest(seed=seed):
                self._delete_account_rows()
                messages, final = _churn(seed)
                random.Random(seed).shuffle(messages)
                for message in messages:
                    self.apply(message)
                self.assertMatchesCluster(final, f"seed {seed}")

    def test_concurrent_shuffled_replay_matches_the_cluster(self):
        for seed in self.SEEDS:
            with self.subTest(seed=seed):
                self._delete_account_rows()
                messages, final = _churn(seed)
                random.Random(seed).shuffle(messages)
                queue = list(reversed(messages))
                lock = threading.Lock()
                errors = []

                def worker():
                    while True:
                        with lock:
                            if not queue:
                                return
                            message = queue.pop()
                        try:
                            self.apply(message)
                        except Exception as e:  # pragma: no cover - reported below
                            errors.append(e)

                threads = [threading.Thread(target=worker) for _ in range(2)]
                for t in threads:
                    t.start()
                for t in threads:
                    t.join()
                self.assertEqual(errors, [])
                self.assertMatchesCluster(final, f"seed {seed} (2 workers)")


if __name__ == "__main__":
    unittest.main()
