"""The metrics concurrency cap must work for every scan a process runs, not just the first.

Each scan runs in its own event loop (`asyncio.run` in the queue consumer), and one consumer
pod runs scans back to back. An asyncio.Semaphore belongs to the first loop that has to wait
on it, so a semaphore shared across scans made every later scan that waited on it fail its
reads with "is bound to a different event loop" -- seen on dev as 268 of 307 workloads
unread in a scan that still reported success.

The fake query blocks in the executor so the scan really waits on the semaphore: a scan
that never contends never binds it, and the old code passes.
"""

import asyncio
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import pytest

import server.recommendation.vertical_rightsizing.services.metrics_prometheus_service as prom
from server.recommendation.vertical_rightsizing.services.metrics_prometheus_service import PrometheusMetricsService

LIMIT = 2
QUERIES_PER_SCAN = 6


class _SlowPrometheus:
    """Answers after a short blocking wait and records how many queries ran at once."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.in_flight = 0
        self.max_in_flight = 0

    def custom_query(self, query: str) -> list:
        with self._lock:
            self.in_flight += 1
            self.max_in_flight = max(self.max_in_flight, self.in_flight)
        time.sleep(0.02)
        with self._lock:
            self.in_flight -= 1
        return [{"query": query}]


@pytest.fixture
def service(monkeypatch):
    monkeypatch.setattr(prom, "MAX_CONCURRENT_METRICS_REQUESTS", LIMIT)
    # A fresh cache, so another test's semaphores cannot decide this one.
    monkeypatch.setattr(prom, "_metrics_semaphores", type(prom._metrics_semaphores)())
    # Built without __init__: the constructor makes a real Prometheus client, and query()
    # only needs the executor and the client it calls.
    svc = PrometheusMetricsService.__new__(PrometheusMetricsService)
    svc.executor = ThreadPoolExecutor(max_workers=QUERIES_PER_SCAN)
    svc.prometheus = _SlowPrometheus()
    yield svc
    svc.executor.shutdown(wait=True)


def _scan(svc: PrometheusMetricsService) -> list:
    async def run() -> list:
        return await asyncio.gather(*(svc.query(f"q{i}") for i in range(QUERIES_PER_SCAN)))

    return asyncio.run(run())


def test_a_later_scan_in_the_same_process_still_reads(service):
    first = _scan(service)
    second = _scan(service)

    assert len(first) == QUERIES_PER_SCAN
    assert len(second) == QUERIES_PER_SCAN


def test_each_scan_is_still_capped(service):
    _scan(service)
    _scan(service)

    assert service.prometheus.max_in_flight == LIMIT


def test_finished_scans_do_not_pile_up(service):
    for _ in range(5):
        _scan(service)

    # Closed loops are dropped on the next lookup, so only the scan now running holds one.
    async def live_loops() -> int:
        prom._get_relay_semaphore()
        return len(prom._metrics_semaphores)

    assert asyncio.run(live_loops()) == 1
