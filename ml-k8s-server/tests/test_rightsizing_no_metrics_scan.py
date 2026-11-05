"""What a rightsizing scan may do to stored rows when it could not read a workload's metrics.

Each scenario runs the real service, strategy, build and store, on both metrics paths: the
utilisation flag off (prod) and on (dev, test). Only the transport and the cluster listing
are faked. The tests that read rows back need a Postgres, because the archive and upsert
SQL is the behaviour under test:

    initdb -D $PGDATA -U postgres --auth=trust
    pg_ctl -D $PGDATA -o "-p 55432 -k /tmp" start
    RIGHTSIZING_TEST_DATABASE_URL=postgresql://postgres@localhost:55432/postgres pytest <this file>
"""

import asyncio
import json
import os
import re
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
from sqlalchemy import create_engine, text

from server.metrics.api_server_metrics import AgentNotConnectedError, PromQLQueryError
from server.recommendation import vertical_rightsizing as vertical
from server.recommendation.vertical_rightsizing import RecommendationData, finalize_workload_rows
from server.recommendation.vertical_rightsizing.models.allocations import ResourceAllocations
from server.recommendation.vertical_rightsizing.models.objects import K8sObjectData, PodData
from server.recommendation.vertical_rightsizing.models.result import ResourceType
from server.recommendation.vertical_rightsizing.services.metrics_prometheus_service import PrometheusMetricsService
from server.recommendation.vertical_rightsizing.services.nudgebee_cluster_service import ClusterService
from server.recommendation.vertical_rightsizing.services.service import RecommendationService, ScanAbortedError
from server.utils.utils import ApiServerMetricsConfigs

DB_URL = os.environ.get("RIGHTSIZING_TEST_DATABASE_URL")
needs_db = pytest.mark.skipif(not DB_URL, reason="RIGHTSIZING_TEST_DATABASE_URL is not set")

CLUSTER_ENGINE = (
    "server.recommendation.vertical_rightsizing.services.nudgebee_cluster_service.DatabaseEngine.get_engine"
)
UTILISATION_TRANSPORT = (
    "server.recommendation.vertical_rightsizing.services.metrics_utilisation_service.query_utilisation_via_api_server"
)
ACCOUNT, TENANT = "acct-1", "tenant-1"
GIB = 2**30

# Each namespace answers the scan one way.
GOOD = "good"  # the source has two weeks of samples
DOWN = "down"  # every query fails, as it does when the agent is gone
REJECTED = "rejected"  # the source refuses the queries
COUNT_REJECTED = "count-rejected"  # utilisation only: the sample-count request alone is refused
SIDECAR_DOWN = "sidecar-down"  # reads for one container of the workload fail
SILENT = "silent"  # the source answers, with no samples
YOUNG = "young"  # the source answers, with too few samples
YOUNG_NO_HISTORY = "young-no-history"  # too few samples, and only the live pods are known
NO_REQUESTS = "no-requests"  # answers with no samples, on a workload with no requests set
SLOW = "slow"  # the workload times out
GONE = "gone"  # never scanned: the workload was deleted

STORED = {"app": [{"resource": "cpu", "recommended": {"request": 0.2}, "allocated": {"request": 1.0}}]}


def _workload(namespace, container="app"):
    allocated = None if namespace == NO_REQUESTS else {ResourceType.CPU: 1.0, ResourceType.Memory: GIB}
    return K8sObjectData(
        cluster=ACCOUNT,
        name="web",
        container=container,
        hpa=None,
        namespace=namespace,
        kind="Deployment",
        allocations=ResourceAllocations(
            requests=allocated or {ResourceType.CPU: None, ResourceType.Memory: None},
            limits={ResourceType.CPU: None, ResourceType.Memory: None},
        ),
    )


def _sample_count(namespace):
    return 5 if namespace in (YOUNG, YOUNG_NO_HISTORY) else 2000


def _prometheus_answer(query_obj, query, account_id, tenant_id, start_time, end_time, step, instant):
    namespace = re.search(r'namespace="([^"]+)"', query).group(1)
    if namespace == DOWN or (namespace == SIDECAR_DOWN and 'container="sidecar"' in query):
        raise AgentNotConnectedError("agent not connected", 503)
    if namespace == REJECTED:
        raise PromQLQueryError("query failed: too many samples", 200)
    if namespace in (SILENT, NO_REQUESTS) or "oom" in query.lower():
        return []
    if "count_over_time" in query:
        value = _sample_count(namespace)
    elif "memory" in query:
        value = 500_000_000
    else:
        value = 0.2
    return [{"metric": {"pod": "web-1"}, "value": {"timestamp": 1000.0, "value": str(value)}}]


def _utilisation_answer(account_id, tenant_id, request, start_time, end_time, **kwargs):
    namespace = request["workload_namespace"]
    aggregate = kwargs.get("aggregate", "")
    if namespace == DOWN or (namespace == SIDECAR_DOWN and request.get("container_name") == "sidecar"):
        raise AgentNotConnectedError("agent not connected", 503)
    if namespace == REJECTED or (namespace == COUNT_REJECTED and aggregate == "count"):
        for key in request["metrics"]:
            kwargs["on_key_error"](key, "too many samples")
        return {}
    if namespace in (SILENT, NO_REQUESTS):
        return {}
    value = _sample_count(namespace) if aggregate == "count" else 500_000_000 if aggregate == "max" else 0.2
    series = {"metric": {"pod": "web-1"}, "timestamps": [1000.0], "values": [value]}
    return {key: [series] for key in request["metrics"] if "oom" not in key}


async def _known_pods(self, obj, period):
    return [] if obj.namespace in (YOUNG_NO_HISTORY, NO_REQUESTS) else [PodData(name="web-1", deleted=False)]


async def _live_pods(self, obj):
    return [PodData(name="web-1", deleted=False)]


def _resource_map(account_id, tenant_id, recommendations):
    return {
        f"{rec.kind}/{rec.namespace}/{rec.name}/{rec.container}": {
            "id": f"res-{rec.namespace}",
            "spot_pricing": None,
            "az": None,
            "node_type": None,
            "cpu_cost_per_unit": None,
            "memory_cost_per_gb": None,
            "cpu_virtual": None,
            "memory_gb": None,
        }
        for rec in recommendations
    }


@pytest.fixture(params=[False, True], ids=["utilisation-off", "utilisation-on"])
def via_utilisation(request):
    return request.param


@pytest.fixture
def engine():
    if not DB_URL:
        pytest.skip("RIGHTSIZING_TEST_DATABASE_URL is not set")
    test_engine = create_engine(DB_URL, connect_args={"options": "-csearch_path=rightsizing_no_metrics"})
    with test_engine.begin() as conn:
        conn.execute(text("""
            DROP SCHEMA IF EXISTS rightsizing_no_metrics CASCADE;
            CREATE SCHEMA rightsizing_no_metrics;
            CREATE TABLE recommendation (
                id serial PRIMARY KEY, cloud_account_id text, tenant_id text, resource_id text,
                recommendation jsonb, recommendation_action text, category text, rule_name text,
                severity text, estimated_savings double precision, status text, account_object_id text,
                UNIQUE (cloud_account_id, rule_name, resource_id, category, account_object_id)
            );
            CREATE TABLE cloud_account_score (
                score double precision, source text, cloud_account_id text, tenant text,
                UNIQUE (cloud_account_id, tenant, source)
            );
            INSERT INTO cloud_account_score VALUES (77, 'krr', 'acct-1', 'tenant-1');
            """))
    yield test_engine
    with test_engine.begin() as conn:
        conn.execute(text("DROP SCHEMA rightsizing_no_metrics CASCADE"))
    test_engine.dispose()


def _seed(engine, namespace, status="Open", category="RightSizing"):
    with engine.begin() as conn:
        conn.execute(
            text("""
                INSERT INTO recommendation (
                    cloud_account_id, tenant_id, resource_id, recommendation, recommendation_action,
                    category, rule_name, severity, estimated_savings, status, account_object_id
                ) VALUES (
                    :account, :tenant, :resource, :payload, 'Modify',
                    :category, 'pod_right_sizing', 'High', 42.5, :status, :object_id
                )
                """),
            {
                "account": ACCOUNT,
                "tenant": TENANT,
                "resource": f"res-{namespace}",
                "payload": json.dumps(STORED),
                "category": category,
                "status": status,
                "object_id": f"{namespace}/Deployment/web",
            },
        )


def _row(engine, namespace):
    with engine.connect() as conn:
        row = conn.execute(
            text("""
                SELECT status, category, severity, estimated_savings, recommendation
                FROM recommendation WHERE account_object_id = :object_id
                """),
            {"object_id": f"{namespace}/Deployment/web"},
        ).one()
    return row._asdict()


def _score(engine):
    with engine.connect() as conn:
        return conn.execute(text("SELECT score FROM cloud_account_score")).scalar_one()


def _assert_untouched(row, status="Open"):
    assert row["status"] == status
    assert row["severity"] == "High"
    assert row["estimated_savings"] == 42.5
    assert row["recommendation"] == STORED


def _scan(engine, workloads, via_utilisation, **kwargs):
    """Scan `workloads` and store the result, as the queue consumer does."""
    real_fetch = RecommendationService._calculate_object_recommendations

    async def fetch(self, obj):
        if obj.namespace == SLOW:
            raise asyncio.TimeoutError()
        return await real_fetch(self, obj)

    with (
        patch.object(ApiServerMetricsConfigs, "rightsizing_via_utilisation", via_utilisation),
        patch(CLUSTER_ENGINE, return_value=MagicMock()),
        patch.object(ClusterService, "list_scannable_objects", AsyncMock(return_value=workloads)),
        patch.object(ClusterService, "list_pods", _live_pods),
        patch.object(PrometheusMetricsService, "load_pods", _known_pods),
        patch.object(PrometheusMetricsService, "load_replica_stats", AsyncMock(return_value=None)),
        patch.object(RecommendationService, "_calculate_object_recommendations", fetch),
        patch("server.metrics.prometheus_metrics._entries_for", _prometheus_answer),
        patch(UTILISATION_TRANSPORT, _utilisation_answer),
        patch.object(vertical, "get_existing_resources", _resource_map),
        patch.object(vertical.DatabaseEngine, "get_engine", return_value=engine),
    ):
        return asyncio.run(
            vertical.generate_and_process_recommendation(
                account_id=ACCOUNT, tenant_id=TENANT, persist_recommendation=True, **kwargs
            )
        )


@pytest.mark.parametrize("namespace", [DOWN, REJECTED, SILENT])
def test_a_scan_that_read_nothing_stops_before_the_store(via_utilisation, namespace):
    with patch.object(vertical, "store_rightsizing_recommendations_to_db") as store:
        with pytest.raises(ScanAbortedError):
            _scan(MagicMock(), [_workload(namespace)], via_utilisation)

    store.assert_not_called()


@needs_db
@pytest.mark.parametrize("namespace", [DOWN, REJECTED, SILENT])
def test_a_scan_that_read_nothing_stores_nothing(engine, via_utilisation, namespace):
    _seed(engine, namespace)

    with pytest.raises(ScanAbortedError):
        _scan(engine, [_workload(namespace)], via_utilisation)

    _assert_untouched(_row(engine, namespace))
    assert _score(engine) == 77


@needs_db
@pytest.mark.parametrize("namespace", [DOWN, REJECTED, SLOW])
def test_a_workload_that_could_not_be_read_is_left_alone_while_the_rest_refresh(engine, via_utilisation, namespace):
    _seed(engine, namespace)
    _seed(engine, GOOD)

    result = _scan(engine, [_workload(GOOD), _workload(namespace)], via_utilisation)

    assert result.database_stored is True
    _assert_untouched(_row(engine, namespace))
    assert _row(engine, GOOD)["estimated_savings"] != 42.5


@needs_db
def test_a_refused_sample_count_is_a_failed_read_not_too_little_data(engine):
    _seed(engine, COUNT_REJECTED)

    _scan(engine, [_workload(GOOD), _workload(COUNT_REJECTED)], via_utilisation=True)

    _assert_untouched(_row(engine, COUNT_REJECTED))


@needs_db
def test_one_unread_container_leaves_the_whole_workload_alone(engine, via_utilisation):
    _seed(engine, SIDECAR_DOWN)

    workloads = [_workload(GOOD), _workload(SIDECAR_DOWN), _workload(SIDECAR_DOWN, container="sidecar")]
    _scan(engine, workloads, via_utilisation)

    _assert_untouched(_row(engine, SIDECAR_DOWN))


@needs_db
def test_a_targeted_scan_leaves_a_failed_workload_alone(engine, via_utilisation):
    _seed(engine, DOWN)

    _scan(engine, [_workload(GOOD), _workload(DOWN)], via_utilisation, resource_names=["web"])

    _assert_untouched(_row(engine, DOWN))


@needs_db
def test_a_deleted_workload_is_still_archived(engine, via_utilisation):
    _seed(engine, GONE)

    _scan(engine, [_workload(GOOD)], via_utilisation)

    assert _row(engine, GONE)["status"] == "Archive"


@needs_db
def test_a_deleted_workload_is_still_archived_beside_one_that_could_not_be_read(engine, via_utilisation):
    _seed(engine, GONE)
    _seed(engine, DOWN)

    _scan(engine, [_workload(GOOD), _workload(DOWN)], via_utilisation)

    assert _row(engine, GONE)["status"] == "Archive"
    _assert_untouched(_row(engine, DOWN))


@needs_db
@pytest.mark.parametrize("namespace", [SILENT, YOUNG])
def test_a_workload_the_source_has_no_metrics_for_is_retired(engine, via_utilisation, namespace):
    _seed(engine, namespace)

    _scan(engine, [_workload(GOOD), _workload(namespace)], via_utilisation)

    _assert_untouched(_row(engine, namespace), status="Archive")


@needs_db
def test_too_few_samples_proves_nothing_when_the_pod_history_is_missing(engine, via_utilisation):
    _seed(engine, YOUNG_NO_HISTORY)

    _scan(engine, [_workload(GOOD), _workload(YOUNG_NO_HISTORY)], via_utilisation)

    _assert_untouched(_row(engine, YOUNG_NO_HISTORY))


@needs_db
def test_a_triaged_row_keeps_its_status_when_the_workload_has_no_metrics(engine, via_utilisation):
    _seed(engine, SILENT, status="Dismissed")

    _scan(engine, [_workload(GOOD), _workload(SILENT)], via_utilisation)

    _assert_untouched(_row(engine, SILENT), status="Dismissed")


@needs_db
def test_a_missing_requests_finding_does_not_need_metrics(engine, via_utilisation):
    _scan(engine, [_workload(GOOD), _workload(NO_REQUESTS)], via_utilisation)

    row = _row(engine, NO_REQUESTS)
    assert row["status"] == "Open"
    assert row["category"] == "Configuration"


@needs_db
def test_a_cluster_too_young_to_rate_does_not_abort(engine, via_utilisation):
    result = _scan(engine, [_workload(YOUNG)], via_utilisation)

    assert result.database_stored is True
    assert _score(engine) != 77


def _entry(resource, info, recommended=None, allocated=1.0):
    return {
        "resource": resource,
        "info": info,
        "allocated": {"request": allocated},
        "recommended": {"request": recommended},
    }


@pytest.mark.parametrize(
    "name, payload, dropped",
    [
        ("no data", {"app": [_entry("cpu", "No data"), _entry("memory", "No data")]}, True),
        ("too little data", {"app": [_entry("cpu", "Not enough data"), _entry("memory", "No data")]}, True),
        ("every container", {"a": [_entry("cpu", "No data")], "b": [_entry("cpu", "Not enough data")]}, True),
        ("one resource read", {"app": [_entry("cpu", "No data"), _entry("memory", None, 0.5)]}, False),
        ("one container read", {"a": [_entry("cpu", "No data")], "b": [_entry("cpu", None, 0.5)]}, False),
        ("requests unset", {"app": [_entry("cpu", "No data", allocated=None)]}, False),
    ],
)
def test_finalize_drops_a_workload_only_when_nothing_was_read(name, payload, dropped):
    rows = {"res": {"estimated_savings": 0.0, "recommendation": json.dumps(payload)}}

    assert finalize_workload_rows(rows, {"res": [0]}) == int(dropped)
    assert ("res" in rows) is not dropped


def test_store_writes_nothing_for_an_unread_workload_and_keeps_it_from_the_archive():
    statements = []
    connection = MagicMock()
    connection.__enter__.return_value = connection
    connection.execute.side_effect = lambda query, params=None: statements.append((str(query), params)) or MagicMock()
    fake_engine = MagicMock()
    fake_engine.connect.return_value = connection
    content = [_entry("cpu", None, 0.2)]
    recommendations = [
        RecommendationData("read", "web", "Deployment", "app", 3, content, 1),
        RecommendationData("unread", "web", "Deployment", "app", 3, content, 1),
        RecommendationData("unread", "web", "Deployment", "sidecar", 3, content, 1),
    ]

    with (
        patch.object(vertical, "get_existing_resources", _resource_map),
        patch.object(vertical.DatabaseEngine, "get_engine", return_value=fake_engine),
    ):
        vertical.store_rightsizing_recommendations_to_db(
            recommendations, ACCOUNT, TENANT, "50", unread_object_ids=["unread/Deployment/web"]
        )

    archive = next(params for query, params in statements if "status = 'Archive'" in query and "ANY" in query)
    inserted = next(params for query, params in statements if "INSERT INTO recommendation" in query)
    assert "unread/Deployment/web" in archive["kept_object_ids"]
    assert [row["account_object_id"] for row in inserted] == ["read/Deployment/web"]
