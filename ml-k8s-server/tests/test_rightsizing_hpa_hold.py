"""What an HPA holds, and what a held resource does to a recommendation.

Lowering a request moves an HPA's scaling point only when the HPA's target is a
percentage of that request, so only Utilization targets hold anything. A held
resource keeps its value, costs nothing in savings, and leaves a workload with
nothing else to change out of the recommendations.
"""

import json
from types import SimpleNamespace

import numpy as np
import pytest

from server.recommendation.vertical_rightsizing import (
    GOOD_PRIORITY,
    build_recommendation_data_from_scans,
    calculate_container_savings,
    finalize_workload_rows,
    hpa_add_info,
    is_held_by_hpa,
    is_value_no_change_workload,
)
from server.recommendation.vertical_rightsizing.models.allocations import ResourceAllocations, ResourceType
from server.recommendation.vertical_rightsizing.models.objects import K8sObjectData, hpa_data_for_container
from server.recommendation.vertical_rightsizing.models.result import ResourceScan
from server.recommendation.vertical_rightsizing.strategy.strateggy_nudgebee import (
    NudgebeeStrategy,
    NudgebeeStrategySettings,
)


def stored(*metrics):
    return {"name": "web", "min": 2, "max": 10, "metrics": list(metrics)}


def metric(kind, resource, target_type, target, container=None):
    entry = {"type": kind, "resource": resource, "target_type": target_type, "target": target}
    if container:
        entry["container"] = container
    return entry


HOLD_CASES = [
    ("resource_cpu_utilization", [metric("Resource", "cpu", "Utilization", 70)], "app", 70, None),
    ("resource_memory_utilization", [metric("Resource", "memory", "Utilization", 80)], "app", None, 80),
    ("resource_holds_every_container", [metric("Resource", "cpu", "Utilization", 70)], "sidecar", 70, None),
    ("container_resource_named", [metric("ContainerResource", "cpu", "Utilization", 60, "app")], "app", 60, None),
    ("container_resource_other", [metric("ContainerResource", "cpu", "Utilization", 60, "app")], "sidecar", None, None),
    ("average_value", [metric("Resource", "cpu", "AverageValue", "500m")], "app", None, None),
    ("value", [metric("Resource", "memory", "Value", "1Gi")], "app", None, None),
    ("pods_metric", [metric("Pods", "http_requests", "AverageValue", "100")], "app", None, None),
    ("external_metric", [metric("External", "queue_depth", "Value", "30")], "app", None, None),
    (
        "both_resources",
        [metric("Resource", "cpu", "Utilization", 70), metric("Resource", "memory", "Utilization", 80)],
        "app",
        70,
        80,
    ),
]


@pytest.mark.parametrize("name,metrics,container,cpu,memory", HOLD_CASES, ids=[c[0] for c in HOLD_CASES])
def test_hold_rule(name, metrics, container, cpu, memory):
    hpa = hpa_data_for_container(stored(*metrics), container)
    assert hpa.target_cpu_utilization_percentage == cpu
    assert hpa.target_memory_utilization_percentage == memory


def test_a_target_that_is_not_a_number_still_holds():
    hpa = hpa_data_for_container(stored(metric("Resource", "cpu", "Utilization", "seventy")), "app")
    assert hpa.target_cpu_utilization_percentage == 0.0


def test_no_stored_hpa_is_no_hpa():
    assert hpa_data_for_container(None, "app") is None


def make_object(hpa=None, status="absent", container="app"):
    return K8sObjectData(
        cluster="c",
        name="web",
        container=container,
        hpa=hpa,
        hpa_status=status,
        namespace="shop",
        kind="Deployment",
        allocations=ResourceAllocations(
            requests={ResourceType.CPU: 1.0, ResourceType.Memory: 1024.0**3},
            limits={ResourceType.CPU: None, ResourceType.Memory: None},
        ),
    )


def history():
    samples = np.array([[0, 0.2], [1, 0.3]])
    counts = {"pod-1": np.array([[0, 5000.0]])}
    cpu = {f"cpu_percentile_{p}": {"pod-1": samples} for p in (92, 95, 97, 99)}
    memory = {
        "MaxMemoryLoader": {"pod-1": np.array([[0, 2.0e8]])},
        "MemoryAmountLoader": counts,
        "MaxOOMKilledMemoryLoader": {},
        "MaxUsageMemoryLoader": {},
    }
    return {**cpu, "CPUAmountLoader": counts, **memory}


def test_gate_says_which_hpa_and_leaves_the_other_resource_alone():
    settings = NudgebeeStrategySettings(allow_hpa=False, points_required=1)
    hpa = hpa_data_for_container(stored(metric("Resource", "cpu", "Utilization", 70)), "app")
    strategy = NudgebeeStrategy(settings)
    calculate = getattr(strategy, "_NudgebeeStrategy__calculate_cpu_proposal")
    result = calculate(history(), make_object(hpa, "present"))
    assert result.info == "Autoscaled by HPA web on CPU at 70%: left unchanged so its scaling point holds"
    assert result.config == {}


def test_add_info_summary():
    hpa = hpa_data_for_container(stored(metric("Resource", "cpu", "Utilization", 70)), "app")
    summary = hpa_add_info(make_object(hpa, "present"))
    assert summary["status"] == "present"
    assert (summary["name"], summary["min"], summary["max"]) == ("web", 2, 10)
    assert hpa_add_info(make_object(None, "unknown")) == {"status": "unknown"}
    assert hpa_add_info(make_object(None, "absent")) is None


def test_unknown_status_holds_nothing():
    assert not is_held_by_hpa(make_object(None, "unknown"), ResourceType.CPU)


def scan_for(obj, cpu, memory):
    recommendation = ResourceAllocations(
        requests={ResourceType.CPU: cpu, ResourceType.Memory: memory},
        limits={ResourceType.CPU: None, ResourceType.Memory: memory},
        info={ResourceType.CPU: "held" if cpu != cpu else None},
    )
    return ResourceScan.calculate(obj, recommendation)


def built(scans):
    result = SimpleNamespace(
        scans=scans, resources=[ResourceType.CPU, ResourceType.Memory], description="", strategy=None
    )
    return build_recommendation_data_from_scans(result, SimpleNamespace(error=print))


def test_held_entry_has_no_number_and_carries_the_marker():
    hpa = hpa_data_for_container(stored(metric("Resource", "cpu", "Utilization", 70)), "app")
    (rec,) = built([scan_for(make_object(hpa, "present"), float("nan"), 2.0 * 1024**3)])
    cpu, memory = rec.content
    assert cpu["recommended"]["request"] is None
    assert cpu["add_info"]["held_by_hpa"] is True
    assert "held_by_hpa" not in memory["add_info"]
    assert memory["add_info"]["hpa"]["name"] == "web"


def test_savings_cover_the_other_resource_only():
    hpa = hpa_data_for_container(stored(metric("Resource", "cpu", "Utilization", 70)), "app")
    (rec,) = built([scan_for(make_object(hpa, "present"), float("nan"), 0.5 * 1024**3)])
    saving = calculate_container_savings(rec.content, 1.0, 1.0, 1)
    assert saving == pytest.approx(0.5 * 24 * 30)
    assert "estimated_savings" not in rec.content[0]["add_info"]


def test_fully_held_container_scans_as_nothing_to_do():
    hpa = hpa_data_for_container(
        stored(metric("Resource", "cpu", "Utilization", 70), metric("Resource", "memory", "Utilization", 80)), "app"
    )
    (rec,) = built([scan_for(make_object(hpa, "present"), float("nan"), float("nan"))])
    assert rec.priority == GOOD_PRIORITY


def entry(resource, allocated, recommended, held=False):
    return {
        "resource": resource,
        "allocated": {"request": allocated},
        "recommended": {"request": recommended},
        "add_info": {"held_by_hpa": True} if held else {},
    }


def test_value_check_skips_held_entries():
    assert is_value_no_change_workload({"app": [entry("cpu", 1.0, None, held=True), entry("memory", 5.0, 5.0)]})
    assert not is_value_no_change_workload({"app": [entry("cpu", 1.0, None, held=True), entry("memory", 5.0, 4.0)]})
    assert is_value_no_change_workload({"app": [entry("cpu", 1.0, None, held=True)]})


def test_unmarked_entry_without_a_number_still_keeps_the_workload():
    assert not is_value_no_change_workload({"app": [entry("cpu", 1.0, None), entry("memory", 5.0, 5.0)]})


def row(content):
    return {"recommendation": json.dumps(content)}


def test_finalize_drops_a_held_workload_with_nothing_else_to_change():
    good, warning = GOOD_PRIORITY, 3
    rows = {
        "held_and_good": row({"app": [entry("cpu", 1.0, None, held=True), entry("memory", 5.0, 4.9)]}),
        "all_held": row({"app": [entry("cpu", 1.0, None, held=True), entry("memory", 5.0, None, held=True)]}),
        "held_and_changing": row({"app": [entry("cpu", 1.0, None, held=True), entry("memory", 5.0, 2.0)]}),
    }
    priorities = {"held_and_good": [good], "all_held": [good], "held_and_changing": [warning]}
    assert finalize_workload_rows(rows, priorities) == 2
    assert set(rows) == {"held_and_changing"}
