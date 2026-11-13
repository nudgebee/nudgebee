"""A scan stops early when its metrics source is not answering, and only then.

Seen on dev: an account whose metrics backend was unreachable had every workload's read
refused, quickly, and its scan ran to its 51-minute deadline every day. The early stop
counted only timeouts, and a refused read is not a timeout. Holding the one-at-a-time
consumer that long is what makes every other tenant's scan wait.

A failure is the source's when the read timed out or the metrics layer said so
(ApiServerMetricsError, MetricsReadError). Anything else is a bug of ours. It still marks
the workload unread, but it is not evidence that the source is down, so it never decides
the early stop on its own.

The batch loop and the per-workload classification run for real; only the per-workload
fetch is faked, as in test_rightsizing_scan_abort.py. The loader test goes through the
real Prometheus loader, which is where the default path's errors are typed.
"""

import asyncio
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest

from server.exception import MetricsReadError, describe_read_failure
from server.metrics.api_server_metrics import ApiServerMetricsError
from server.recommendation.vertical_rightsizing.metrics.base import PrometheusMetricData, QueryType
from server.recommendation.vertical_rightsizing.metrics.memory import MaxMemoryLoader
from server.recommendation.vertical_rightsizing.models.config import Config
from server.recommendation.vertical_rightsizing.models.result import ResourceType
from server.recommendation.vertical_rightsizing.services import service as service_module
from server.recommendation.vertical_rightsizing.services.service import RecommendationService, ScanAbortedError

CLUSTER_ENGINE = (
    "server.recommendation.vertical_rightsizing.services.nudgebee_cluster_service.DatabaseEngine.get_engine"
)
BATCH_SIZE = 2
REFUSED, INTERNAL, EMPTY, SCAN, TIMEOUT = "refused", "internal", "empty", "scan", "timeout"
PROVIDER_ERROR = "failed to call SigNoz: signoz login: failed to connect to SigNoz at http://signoz:8080"
RECOMMENDATION = {resource: SimpleNamespace(request=1, limit=None, info=None, config=None) for resource in ResourceType}


class _Workload(int):
    namespace, kind = "ns", "Deployment"
    recommended = SimpleNamespace(info={})

    @property
    def name(self) -> str:
        return f"workload-{int(self)}"

    def release_pods(self) -> None:
        pass


def _service(workload_count: int, outcome) -> tuple[RecommendationService, list]:
    config = Config(strategy="nudgebee", other_args={}, max_workers=BATCH_SIZE)
    with patch(CLUSTER_ENGINE, return_value=MagicMock()):
        svc = RecommendationService("acct", config, tenant_id="tenant-1")
    svc._k8s_loader.list_scannable_objects = AsyncMock(return_value=[_Workload(i) for i in range(workload_count)])
    fetched: list = []

    async def fake_fetch(k8s_object):
        fetched.append(k8s_object)
        result = outcome(k8s_object)
        if result == REFUSED:
            raise ApiServerMetricsError(f"['container_cpu_usage_by_pod'] refused for {k8s_object}: {PROVIDER_ERROR}")
        if result == INTERNAL:
            raise RuntimeError("<asyncio.locks.Semaphore [locked]> is bound to a different event loop")
        if result == TIMEOUT:
            raise asyncio.TimeoutError()
        return RECOMMENDATION if result == SCAN else None

    svc._calculate_object_recommendations = fake_fetch
    return svc, fetched


def _run(svc: RecommendationService):
    with patch.object(service_module, "ResourceAllocations", MagicMock()), patch.object(
        service_module.ResourceScan, "calculate", lambda obj, allocations: obj
    ), patch.object(service_module, "Result", lambda **kwargs: SimpleNamespace(**kwargs)):
        try:
            return asyncio.run(svc._collect_result())
        finally:
            svc.close()


def test_a_source_that_refuses_every_read_stops_the_scan_and_says_why():
    svc, fetched = _service(730, lambda i: REFUSED)

    with pytest.raises(ScanAbortedError, match="10 batches in a row") as raised:
        _run(svc)

    assert len(fetched) == 10 * BATCH_SIZE, "the scan kept going past the refused streak"
    assert "failed to connect to SigNoz" in str(raised.value)


def test_refused_reads_with_empty_siblings_count_like_timeouts_do():
    svc, fetched = _service(730, lambda i: REFUSED if i % BATCH_SIZE == 0 else EMPTY)

    with pytest.raises(ScanAbortedError, match="10 batches in a row"):
        _run(svc)

    assert len(fetched) == 10 * BATCH_SIZE


def test_a_bug_of_ours_on_every_workload_is_not_reported_as_the_source():
    svc, fetched = _service(40, lambda i: INTERNAL)

    with pytest.raises(ScanAbortedError, match="no workload could be read") as raised:
        _run(svc)

    assert len(fetched) == 40, "internal errors alone must not trigger the early stop"
    assert "bound to a different event loop" in str(raised.value)
    assert "did not answer" not in str(raised.value)


def test_a_bug_of_ours_in_the_batch_does_not_hide_a_dead_source():
    svc, _ = _service(730, lambda i: REFUSED if i % BATCH_SIZE == 0 else INTERNAL)

    with pytest.raises(ScanAbortedError, match="10 batches in a row"):
        _run(svc)


def test_one_recommendation_in_the_batch_resets_the_streak():
    def outcome(i):
        return SCAN if i == 9 * BATCH_SIZE + 1 else REFUSED

    svc, fetched = _service(19 * BATCH_SIZE, outcome)

    result = _run(svc)

    assert len(fetched) == 19 * BATCH_SIZE
    assert len(result.scans) == 1


def test_a_healthy_scan_with_scattered_failures_finishes():
    # About 3% unread, scattered: the shape of every healthy scan on test and dev.
    svc, fetched = _service(300, lambda i: TIMEOUT if i % 33 == 0 else REFUSED if i % 37 == 0 else SCAN)

    result = _run(svc)

    assert len(fetched) == 300
    assert len(result.scans) > 280


def test_the_default_prometheus_loader_reports_a_failed_query_as_a_read_failure():
    long_query = "max(container_memory_working_set_bytes{" + ",".join(f'pod="p{i}"' for i in range(80)) + "})"
    transport = ApiServerMetricsError(f"metrics_query failed with status 500: {PROVIDER_ERROR}")
    try:
        raise MetricsReadError(f"Fetch metrics failed :{transport}") from transport
    except MetricsReadError as e:
        fetch_failure = e
    prometheus = MagicMock()
    prometheus.custom_query.side_effect = fetch_failure
    loader = MaxMemoryLoader(prometheus, "svc")
    now = datetime.now()
    data = PrometheusMetricData(
        query=long_query, start_time=now - timedelta(days=7), end_time=now, step="5m", type=QueryType.Query
    )

    with pytest.raises(MetricsReadError) as raised:
        loader._query_prometheus_sync(data)

    reason = describe_read_failure(raised.value)
    assert "failed to connect to SigNoz" in reason
    assert len(reason) <= 300


def test_the_reason_drops_a_long_quoted_query_and_keeps_the_error():
    query = "sum(rate(" + "x" * 400 + "[5m]))"
    error = ApiServerMetricsError(f"metrics_query request failed for query '{query}': connection refused")

    reason = describe_read_failure(error)

    assert "connection refused" in reason
    assert "x" * 100 not in reason


# --- Through the real metrics services --------------------------------------------------
# The cases above fake the fetch. These run the real workload read, through the real
# metrics service, with only the transport and pod discovery faked, so a change in how
# either service reports a failed read shows up here as a misclassified workload.


def _workload():
    from server.recommendation.vertical_rightsizing.models.allocations import ResourceAllocations
    from server.recommendation.vertical_rightsizing.models.objects import K8sObjectData, PodData

    return K8sObjectData(
        cluster=None,
        name="app",
        container="app",
        namespace="ns",
        kind="Deployment",
        hpa=None,
        pods=[PodData(name="app-abc-1", deleted=False)],
        allocations=ResourceAllocations(requests={}, limits={}),
    )


def _read_one(metrics_service) -> RecommendationService:
    config = Config(strategy="nudgebee", other_args={}, max_workers=BATCH_SIZE)
    with patch(CLUSTER_ENGINE, return_value=MagicMock()):
        svc = RecommendationService("acct", config, tenant_id="tenant-1")
    # Pod discovery is not what is under test; the metrics read after it is.
    metrics_service.load_pods = AsyncMock(return_value=[])
    metrics_service.load_replica_stats = AsyncMock(return_value=None)
    svc._k8s_loader.list_pods = AsyncMock(return_value=[])
    svc._metrics_service_loaders = metrics_service
    try:
        assert asyncio.run(svc._gather_object_allocations(_workload())) is None
    finally:
        svc.close()
    return svc


def test_a_dead_source_on_the_default_prometheus_path_is_the_sources_failure():
    from server.recommendation.vertical_rightsizing.services.metrics_prometheus_service import PrometheusMetricsService

    config = Config(strategy="nudgebee", other_args={}, max_workers=BATCH_SIZE)
    metrics = PrometheusMetricsService(config, "acct", ThreadPoolExecutor(max_workers=2), tenant_id="tenant-1")
    transport = ApiServerMetricsError(f"metrics_query failed with status 500: {PROVIDER_ERROR}")

    def dead(*args, **kwargs):
        # What the strict client raises when api-server answers 500 (prometheus_metrics.fetch_metrics).
        raise MetricsReadError(f"Fetch metrics failed :{transport}") from transport

    metrics.prometheus = MagicMock(custom_query=dead, custom_query_range=dead)

    svc = _read_one(metrics)

    assert svc._source_failures == 1 and svc._internal_errors == 0
    assert "failed to connect to SigNoz" in svc._first_source_failure


def test_a_refused_required_key_on_the_utilisation_path_is_the_sources_failure():
    from server.recommendation.vertical_rightsizing.services.metrics_utilisation_service import (
        UtilisationMetricsService,
    )

    metrics = UtilisationMetricsService(config=None, account_id="acct", executor=None, tenant_id="tenant-1")

    async def refusing(object, keys, *, aggregate, start, end, pod_names, step=None, on_key_error=None):
        for key in keys:
            on_key_error(key, PROVIDER_ERROR)
        return {}

    metrics._fetch = refusing

    svc = _read_one(metrics)

    assert svc._source_failures == 1 and svc._internal_errors == 0
    assert "failed to connect to SigNoz" in svc._first_source_failure


def test_a_quoted_query_with_an_apostrophe_is_still_dropped():
    query = 'sum(rate(container_cpu{pod="o\'brien"}[5m])) by (pod) ' + "y" * 120
    error = ApiServerMetricsError(f"query '{query}' failed: connection refused")

    reason = describe_read_failure(error)

    assert "connection refused" in reason
    assert "y" * 60 not in reason


def test_a_batch_of_only_our_bugs_does_not_reset_the_streak():
    # Dead source, with every other batch failing on a bug of ours instead: the source
    # batches must still add up to the stop, since the bug batches say nothing either way.
    svc, fetched = _service(730, lambda i: INTERNAL if (i // BATCH_SIZE) % 2 else REFUSED)

    with pytest.raises(ScanAbortedError, match="10 batches in a row"):
        _run(svc)

    assert len(fetched) == 19 * BATCH_SIZE


def test_a_batch_where_the_source_answered_with_nothing_does_reset_the_streak():
    svc, fetched = _service(40, lambda i: EMPTY if (i // BATCH_SIZE) % 2 else REFUSED)

    with pytest.raises(ScanAbortedError, match="no workload could be read"):
        _run(svc)

    assert len(fetched) == 40


def test_a_colon_inside_the_quoted_query_does_not_end_the_redaction():
    query = "up{job='node:exporter', instance='10.0.0.1:9100'} " + "z" * 80
    error = ApiServerMetricsError(f"metrics_query request failed for query '{query}': connection refused")

    reason = describe_read_failure(error)

    assert reason.endswith("connection refused")
    assert "9100" not in reason and "z" * 20 not in reason


def test_the_reason_follows_an_implicit_chain_but_not_one_cut_with_from_none():
    try:
        try:
            raise ConnectionError("connection refused by signoz")
        except ConnectionError:
            raise ApiServerMetricsError("utilisation request failed")
    except ApiServerMetricsError as e:
        implicit = e
    try:
        try:
            raise KeyError("internal detail")
        except KeyError:
            raise ApiServerMetricsError("metrics_query failed with status 500: provider down") from None
    except ApiServerMetricsError as e:
        cut = e

    assert describe_read_failure(implicit) == "connection refused by signoz"
    assert describe_read_failure(cut) == "metrics_query failed with status 500: provider down"
