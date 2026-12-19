"""Every exhaustive rightsizing scan a pod consumes leaves a row saying what happened to it.

The scans run for real through the queue handlers: the cluster's workload listing, the
per-workload metrics fetch, the resource lookup and the archive pass are faked at their
I/O edge, and the rows are written by the real SQL to a database built from the shipped
migration: SQLite, and Postgres too when ML_TEST_DATABASE_URL names one (each test then
runs in a throwaway schema).
"""

import os
import uuid
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import pytest
from sqlalchemy import create_engine, event, text
from sqlalchemy.pool import StaticPool

from server.message import VerticalRightsizingRequest, VolumeRightsizingRequest
from server.metrics.api_server_metrics import ApiServerMetricsError
from server.recommendation import scan_attempts
from server.recommendation.scan_attempts import ScanAttempt
from server.recommendation.vertical_rightsizing.models.allocations import ResourceAllocations, ResourceType
from server.recommendation.vertical_rightsizing.models.objects import K8sObjectData
from server.recommendation.vertical_rightsizing.models.result import NO_DATA
from server.recommendation.vertical_rightsizing.services import service as service_module
from server.recommendation.vertical_rightsizing.services.service import (
    CriticalRunnerException,
    RecommendationService,
    ScanAbortedError,
)
from server.recommendation.volume_rightsizing import VolumeRightsizingService
from server.utils import utils as utils_module
from server.utils.utils import DatabaseEngine

TENANT = "11111111-1111-1111-1111-111111111111"
OTHER_TENANT = "33333333-3333-3333-3333-333333333333"
ACCOUNT = "22222222-2222-2222-2222-222222222222"
INACTIVE_ACCOUNT = "44444444-4444-4444-4444-444444444444"
PROVIDER_ERROR = "failed to call SigNoz: signoz login: failed to connect to SigNoz at http://signoz:8080"
SEMAPHORE_BUG = "<asyncio.locks.Semaphore [locked]> is bound to a different event loop"
# The migration names public; the tests apply it to a throwaway schema (Postgres) or to
# SQLite, which has no public schema.
MIGRATION = next(
    (Path(__file__).resolve().parents[2] / "api-server/migrations/migrations/app").glob(
        "*_add_rightsizing_scan_attempts.up.sql"
    )
)

STUB_TABLES = [
    "CREATE TABLE tenant (id uuid PRIMARY KEY)",
    "CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid, status text)",
    """CREATE TABLE recommendation (
        id text, created_at text, updated_at text, cloud_account_id text, tenant_id text, resource_id text,
        recommendation text, recommendation_action text, category text, rule_name text, severity text,
        estimated_savings double precision, status text, account_object_id text, note text,
        dismissed_reason text, is_dismissed boolean,
        UNIQUE (cloud_account_id, rule_name, resource_id, category, account_object_id))""",
    """CREATE TABLE cloud_account_score (score double precision, source text, cloud_account_id text, tenant text,
        UNIQUE (cloud_account_id, tenant, source))""",
]


def _migration():
    return MIGRATION.read_text().replace("public.", "")


def _sqlite_engine():
    engine = create_engine("sqlite://", poolclass=StaticPool, connect_args={"check_same_thread": False})

    @event.listens_for(engine, "connect")
    def _postgres_functions(dbapi_connection, _record):
        dbapi_connection.create_function("gen_random_uuid", 0, lambda: str(uuid.uuid4()))
        dbapi_connection.create_function("now", 0, lambda: datetime.now().isoformat())

    raw = engine.raw_connection()
    try:
        raw.driver_connection.executescript(";\n".join(STUB_TABLES) + ";\n" + _migration())
    finally:
        raw.close()
    return engine, lambda: None


def _postgres_engine(url):
    schema = f"scan_attempts_test_{os.getpid()}_{uuid.uuid4().hex[:8]}"
    admin = create_engine(url, isolation_level="AUTOCOMMIT")
    with admin.connect() as conn:
        conn.execute(text(f"CREATE SCHEMA {schema}"))
    engine = create_engine(
        url, isolation_level="AUTOCOMMIT", connect_args={"options": f"-csearch_path={schema}"}, pool_size=2
    )
    with engine.connect() as conn:
        for statement in STUB_TABLES:
            conn.execute(text(statement))
        conn.exec_driver_sql(_migration())

    def drop():
        engine.dispose()
        with admin.connect() as conn:
            conn.execute(text(f"DROP SCHEMA IF EXISTS {schema} CASCADE"))
        admin.dispose()

    return engine, drop


@pytest.fixture(params=["sqlite", "postgres"])
def db(request):
    url = os.environ.get("ML_TEST_DATABASE_URL")
    if request.param == "postgres" and not url:
        pytest.skip("ML_TEST_DATABASE_URL is not set")
    engine, drop = _postgres_engine(url) if request.param == "postgres" else _sqlite_engine()
    with engine.connect() as conn:
        conn.execute(text("INSERT INTO tenant (id) VALUES (:t), (:o)"), {"t": TENANT, "o": OTHER_TENANT})
        conn.execute(
            text("INSERT INTO cloud_accounts (id, tenant, status) VALUES (:a, :t, 'active'), (:i, :t, 'disabled')"),
            {"a": ACCOUNT, "i": INACTIVE_ACCOUNT, "t": TENANT},
        )
        conn.commit()
    utils_module._tenant_id_cache.clear()
    with patch.object(DatabaseEngine, "_instance", engine), patch.object(scan_attempts, "_ENGINE", engine):
        yield engine
    utils_module._tenant_id_cache.clear()
    drop()


def _rows(engine):
    with engine.connect() as conn:
        result = conn.execute(text("SELECT * FROM rightsizing_scan_attempts ORDER BY started_at, attempt_id"))
        return [dict(row._mapping) for row in result]


def _row(engine):
    rows = _rows(engine)
    assert len(rows) == 1, rows
    row = rows[0]
    row["attempt_id"], row["tenant_id"], row["account_id"] = (
        str(row["attempt_id"]),
        str(row["tenant_id"]),
        str(row["account_id"]),
    )
    return row


def _when(value):
    return datetime.fromisoformat(value) if isinstance(value, str) else value


# --- vertical scans: the real handler, service and storage, faked at the I/O edge ---


def _workload(name, container="app", namespace="shop"):
    return K8sObjectData(
        cluster=None,
        name=name,
        container=container,
        hpa=None,
        namespace=namespace,
        kind="Deployment",
        allocations=ResourceAllocations(
            requests={ResourceType.CPU: 1.0, ResourceType.Memory: 1024.0**3},
            limits={ResourceType.CPU: None, ResourceType.Memory: None},
        ),
    )


def _read(cpu=0.2, memory=256 * 1024.0**2, info=None):
    values = {ResourceType.CPU: cpu, ResourceType.Memory: memory}
    return {r: SimpleNamespace(request=values[r], limit=None, info=info, config=None) for r in ResourceType}


def _resource_row(workload_name):
    return {
        "id": f"res-{workload_name}",
        "spot_pricing": None,
        "az": None,
        "node_type": None,
        "cpu_cost_per_unit": None,
        "memory_cost_per_gb": None,
        "cpu_virtual": None,
        "memory_gb": None,
    }


def _vertical(workloads, fetch, **request):
    """Run a queued vertical scan for ACCOUNT; `fetch(container)` is what reading a container gives."""

    async def read(_self, k8s_object):
        outcome = fetch(k8s_object)
        if isinstance(outcome, BaseException):
            raise outcome
        return outcome

    # One cloud resource per workload, whatever its containers.
    resources = {f"Deployment/{w.namespace}/{w.name}/{w.container}": _resource_row(w.name) for w in workloads}
    fields = {"account_id": ACCOUNT, "tenant_id": TENANT, "persist_recommendation": True, **request}
    cluster = "server.recommendation.vertical_rightsizing.services.nudgebee_cluster_service.ClusterService"
    vertical = "server.recommendation.vertical_rightsizing"
    with patch(f"{cluster}.list_scannable_objects", AsyncMock(return_value=workloads)), patch.object(
        RecommendationService, "_calculate_object_recommendations", read
    ), patch(f"{vertical}.get_existing_resources", return_value=resources), patch(
        f"{vertical}.archive_existing_rightsizing_recommendations"
    ):
        VerticalRightsizingRequest(**fields).process_message()


def test_a_scan_that_reads_most_workloads_finishes_with_counts_by_workload(db):
    workloads = [
        _workload("web", "app"),
        _workload("web", "sidecar"),
        _workload("api"),
        _workload("worker"),
        _workload("batch"),
        _workload("cache", "app"),
        _workload("cache", "exporter"),
    ]
    outcomes = {
        ("worker", "app"): ApiServerMetricsError(f"refused: {PROVIDER_ERROR}"),
        ("batch", "app"): RuntimeError(SEMAPHORE_BUG),
        ("cache", "app"): ApiServerMetricsError(f"refused: {PROVIDER_ERROR}"),
        ("cache", "exporter"): RuntimeError(SEMAPHORE_BUG),
    }

    _vertical(workloads, lambda o: outcomes.get((o.name, o.container)) or _read())

    row = _row(db)
    assert row["kind"] == "vertical" and row["scope"] == "" and row["outcome"] == "finished"
    assert row["tenant_id"] == TENANT
    # Containers are counted once per workload: web and cache have two. Cache failed both
    # ways and counts once, as the source's.
    assert (row["workloads_total"], row["workloads_read"]) == (5, 2)
    assert (row["source_failures"], row["internal_errors"]) == (2, 1)
    assert row["recommendations_saved"] == 2, "web's two containers are one row"
    # Our own bug is named before the source, so it is not blamed on the provider.
    assert row["reason_kind"] == "internal"
    assert SEMAPHORE_BUG in row["reason"]
    assert row["ended_at"] is not None


def test_a_source_that_refuses_every_read_stops_with_the_providers_reason_and_counts(db):
    workloads = [_workload(f"w{i}") for i in range(60)]

    with pytest.raises(ScanAbortedError):
        _vertical(workloads, lambda o: ApiServerMetricsError(f"refused: {PROVIDER_ERROR}"))

    row = _row(db)
    assert row["outcome"] == "stopped" and row["reason_kind"] == "source"
    assert "failed to connect to SigNoz" in row["reason"]
    assert row["workloads_total"] == 60 and row["workloads_read"] == 0
    assert row["source_failures"] == 40, "stopped after 10 batches of 4"
    assert row["internal_errors"] == 0
    assert row["recommendations_saved"] is None


def test_a_bug_of_ours_on_every_workload_is_internal_not_the_source(db):
    with pytest.raises(ScanAbortedError):
        _vertical([_workload(f"w{i}") for i in range(3)], lambda o: RuntimeError(SEMAPHORE_BUG))

    row = _row(db)
    assert (row["outcome"], row["reason_kind"]) == ("stopped", "internal")
    assert SEMAPHORE_BUG in row["reason"]
    assert (row["source_failures"], row["internal_errors"]) == (0, 3)


def test_no_samples_for_any_workload_is_no_data(db):
    with pytest.raises(ScanAbortedError):
        _vertical([_workload("web")], lambda o: _read(info=NO_DATA))

    row = _row(db)
    assert (row["outcome"], row["reason_kind"]) == ("stopped", "no_data")


def test_a_scan_past_its_deadline_says_so(db):
    ticks = iter(range(0, 10**6, 10**4))
    with patch.object(service_module, "time", SimpleNamespace(monotonic=lambda: next(ticks))):
        with pytest.raises(ScanAbortedError, match="deadline"):
            _vertical([_workload(f"w{i}") for i in range(12)], lambda o: _read())

    row = _row(db)
    assert (row["outcome"], row["reason_kind"]) == ("stopped", "deadline")


def test_a_scope_with_nothing_to_scan_finished(db):
    with pytest.raises(CriticalRunnerException):
        _vertical([], lambda o: _read(), namespace="empty")

    row = _row(db)
    assert (row["outcome"], row["scope"], row["workloads_total"]) == ("finished", "empty", 0)
    assert row["reason"] == "no workloads to scan"


def test_a_save_that_fails_after_the_upsert_says_how_many_rows_are_live(db):
    with db.connect() as conn:
        conn.execute(text("DROP TABLE cloud_account_score"))
        conn.commit()

    _vertical([_workload("web"), _workload("api")], lambda o: _read())

    row = _row(db)
    assert (row["outcome"], row["reason_kind"]) == ("stopped", "storage")
    assert row["recommendations_saved"] == 2
    assert row["workloads_read"] == 2


@pytest.mark.parametrize(
    "request_fields",
    [
        {"persist_recommendation": False},
        {"resource_names": ["web"]},
        {"max_recommendations": 1},
        {"account_id": INACTIVE_ACCOUNT},
    ],
    ids=["preview", "named workloads", "capped", "inactive account"],
)
def test_scans_that_are_not_exhaustive_or_do_not_run_leave_no_row(db, request_fields):
    _vertical([_workload("web")], lambda o: _read(), **request_fields)

    assert _rows(db) == []


def test_the_tenant_comes_from_the_account_not_the_message(db):
    _vertical([_workload("web")], lambda o: _read(), tenant_id=OTHER_TENANT)

    assert _row(db)["tenant_id"] == TENANT


def test_a_database_that_cannot_take_the_row_does_not_change_the_scan(db):
    broken = create_engine("sqlite://", poolclass=StaticPool)
    with patch.object(scan_attempts, "_ENGINE", broken):
        with pytest.raises(ScanAbortedError, match="failed to connect to SigNoz"):
            _vertical([_workload("w")], lambda o: ApiServerMetricsError(PROVIDER_ERROR))
        _vertical([_workload("web")], lambda o: _read())

    assert _rows(db) == []


# --- volume scans: the real handler and service, faked at the api-server and relay calls ---

GIB = 1024**3
CLAIM = {"name": "data-0", "namespace": "db", "pv_name": "pv-1", "storage_class": "gp3"}


def _claims_api(capacity_gb=100, used_gb=95, fail=""):
    def answer(*, request, aggregate="", **_):
        key = request["metrics"][0]
        reading = "capacity" if key == "pvc_capacity_by_claim" else "peak" if aggregate == "max" else "current"
        if reading == fail:
            raise ApiServerMetricsError(f"utilisation request failed: {PROVIDER_ERROR}")
        values = {"capacity": capacity_gb * GIB, "current": used_gb * GIB, "peak": used_gb * GIB}
        series = [{"metric": {"persistentvolumeclaim": "data-0", "namespace": "db"}, "values": [values[reading]]}]
        return {key: series}

    return answer


def _volume(api, claims=None, listing_error=None, **request):
    async def list_claims(svc, namespace_filter=None):
        if listing_error is not None:
            return svc._pvc_listing_failed(listing_error)
        return claims if claims is not None else {"data-0_db": CLAIM, "logs-0_db": {**CLAIM, "name": "logs-0"}}

    volume = "server.recommendation.volume_rightsizing"
    fields = {"account": ACCOUNT, "tenant": TENANT, "persist_recommendation": True, **request}
    with patch(f"{volume}.query_utilisation_via_api_server", side_effect=api), patch.object(
        VolumeRightsizingService, "_get_pvc_metadata", list_claims
    ), patch.object(VolumeRightsizingService, "_get_storage_classes", AsyncMock(return_value={})), patch.object(
        VolumeRightsizingService, "_archive_existing_recommendations", AsyncMock()
    ):
        VolumeRightsizingRequest(**fields).process_message()


def test_a_volume_scan_finishes_with_claim_counts(db):
    _volume(_claims_api())

    row = _row(db)
    assert (row["kind"], row["outcome"]) == ("volume", "finished")
    assert (row["workloads_total"], row["workloads_read"]) == (2, 1), "logs-0 has no usage series"
    assert row["recommendations_saved"] == 1
    assert row["source_failures"] is None and row["internal_errors"] is None


def test_a_volume_scan_of_a_cluster_without_claims_saved_none(db):
    _volume(_claims_api(), claims={})

    row = _row(db)
    assert (row["outcome"], row["workloads_total"], row["recommendations_saved"]) == ("finished", 0, 0)


def test_a_volume_scan_whose_usage_read_failed_stopped_at_the_source(db):
    with pytest.raises(Exception, match="failed to connect to SigNoz"):
        _volume(_claims_api(fail="current"))

    row = _row(db)
    assert (row["outcome"], row["reason_kind"]) == ("stopped", "source")
    assert "failed to connect to SigNoz" in row["reason"]


def test_a_volume_scan_that_could_not_list_claims_does_not_claim_zero(db):
    _volume(_claims_api(), listing_error=ValueError("Failed to fetch PVC metadata from relay server. status: 502"))

    row = _row(db)
    assert row["outcome"] == "finished"
    assert row["workloads_total"] is None and row["workloads_read"] is None
    assert row["reason_kind"] == "source"
    assert row["reason"].startswith("could not list the PVCs") and "502" in row["reason"]


# --- the attempt row itself ---


def _attempt(db, scope=""):
    return ScanAttempt.start(ACCOUNT, "vertical", scope)


def test_overlapping_attempts_each_end_their_own_row(db):
    first, second = _attempt(db), _attempt(db)

    first.end(ScanAbortedError("Scan aborted: exceeded its 1800s deadline", kind="deadline"))
    second.end()

    by_id = {str(row["attempt_id"]): row for row in _rows(db)}
    assert by_id[first.attempt_id]["outcome"] == "stopped"
    assert by_id[second.attempt_id]["outcome"] == "finished"


def _sweep(db, attempt):
    with db.connect() as conn:
        conn.execute(
            text("UPDATE rightsizing_scan_attempts SET outcome = 'lost', reason_kind = 'lost' WHERE attempt_id = :id"),
            {"id": attempt.attempt_id},
        )
        conn.commit()


def test_a_beat_brings_back_an_attempt_the_sweep_called_lost(db):
    attempt = _attempt(db)
    before = _when(_row(db)["progress_at"])
    _sweep(db, attempt)

    attempt.beat(force=True)

    row = _row(db)
    assert (row["outcome"], row["reason_kind"], row["reason"]) == ("running", None, None)
    assert _when(row["progress_at"]) >= before


def test_beats_are_throttled_but_phase_beats_are_not(db):
    attempt = _attempt(db)
    _sweep(db, attempt)

    attempt.beat()
    assert _row(db)["outcome"] == "lost", "a beat within a minute of the last one is not written"
    attempt.beat(force=True)
    assert _row(db)["outcome"] == "running"


def test_a_late_end_corrects_a_lost_attempt(db):
    attempt = _attempt(db)
    _sweep(db, attempt)

    attempt.end()

    assert _row(db)["outcome"] == "finished"


def test_a_long_reason_is_stored_cut_to_500_characters(db):
    attempt = _attempt(db)

    attempt.end(RuntimeError("x" * 600 + "\x00"))

    row = _row(db)
    assert row["reason_kind"] == "internal"
    assert len(row["reason"]) == 500 and "\x00" not in row["reason"]


def test_an_account_with_no_tenant_gets_no_row_and_still_ends_quietly(db):
    attempt = ScanAttempt.start("55555555-5555-5555-5555-555555555555", "volume", "")

    attempt.beat(force=True)
    attempt.end()

    assert _rows(db) == []
