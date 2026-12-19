from __future__ import annotations

from typing import Literal, Optional

import pydantic as pd

from server.recommendation.vertical_rightsizing.models.allocations import ResourceAllocations
from server.recommendation.vertical_rightsizing.models.replicas import ReplicaStats
from server.recommendation.vertical_rightsizing.services.batched import batched

KindLiteral = Literal["Deployment", "DaemonSet", "StatefulSet", "Job", "CronJob", "Rollout", "DeploymentConfig"]


class PodData(pd.BaseModel):
    name: str
    deleted: bool

    def __hash__(self) -> int:
        return hash(self.name)


class HPAData(pd.BaseModel):
    name: Optional[str] = None
    min_replicas: Optional[int] = None
    max_replicas: Optional[int] = None
    current_replicas: Optional[int] = None
    desired_replicas: Optional[int] = None
    target_cpu_utilization_percentage: Optional[float] = None
    target_memory_utilization_percentage: Optional[float] = None
    metrics: list[dict] = []


def hpa_data_for_container(stored: Optional[dict], container: str) -> Optional[HPAData]:
    """The HPA as one container sees it, from a k8s_workloads.hpa value.

    A target percentage is set only for a resource this HPA holds on this container.
    Lowering a request moves the scaling point only for a Utilization target, which is
    a percentage of the request: a Resource metric sums every container's request, a
    ContainerResource metric reads one. Absolute targets and custom metrics hold
    nothing. Keep in sync with Hold.Held in api-server/services/hpa.
    """
    if not stored:
        return None
    targets: dict[str, float] = {}
    for metric in stored.get("metrics") or []:
        if metric.get("target_type") != "Utilization":
            continue
        kind = metric.get("type")
        if kind == "Resource" or (kind == "ContainerResource" and metric.get("container") == container):
            target = metric.get("target")
            targets[metric.get("resource")] = float(target) if isinstance(target, (int, float)) else 0.0
    return HPAData(
        name=stored.get("name"),
        min_replicas=stored.get("min"),
        max_replicas=stored.get("max"),
        target_cpu_utilization_percentage=targets.get("cpu"),
        target_memory_utilization_percentage=targets.get("memory"),
        metrics=stored.get("metrics") or [],
    )


PodWarning = Literal[
    "NoPrometheusPods",
    "NoPrometheusCPUMetrics",
    "NoPrometheusMemoryMetrics",
]


class K8sObjectData(pd.BaseModel):
    # NOTE: Here None means that we are running inside the cluster
    cluster: Optional[str]
    name: str
    container: str
    pods: list[PodData] = []
    hpa: Optional[HPAData]
    # unknown, present or absent, from fn_k8s_workload_hpa_status. None when the
    # object did not come from k8s_workloads.
    hpa_status: Optional[str] = None
    namespace: str
    kind: KindLiteral
    allocations: ResourceAllocations
    warnings: set[PodWarning] = set()
    selector: Optional[dict] = None
    # Time-weighted replica count over the observation window; None when the
    # metrics backend cannot supply it, in which case current_pods_count is used.
    replica_stats: Optional[ReplicaStats] = None

    _api_resource = pd.PrivateAttr(None)
    _live_pods_count: Optional[int] = pd.PrivateAttr(None)

    def __str__(self) -> str:
        return f"{self.kind} {self.namespace}/{self.name}/{self.container}"

    def __hash__(self) -> int:
        return hash(str(self))

    def add_warning(self, warning: PodWarning) -> None:
        self.warnings.add(warning)

    @property
    def current_pods_count(self) -> int:
        if self._live_pods_count is not None:
            return self._live_pods_count
        return len([pod for pod in self.pods if not pod.deleted])

    def release_pods(self) -> None:
        """Drop the pod list once the strategy has run, keeping only the live count.

        The list holds every pod the workload had over the history window, and a scan
        keeps every workload until it ends, so it is most of what a scan retains.
        """
        self._live_pods_count = self.current_pods_count
        self.pods = []

    @property
    def deleted_pods_count(self) -> int:
        return len([pod for pod in self.pods if pod.deleted])

    @property
    def pods_count(self) -> int:
        return len(self.pods)

    def split_into_batches(self, n: int) -> list[K8sObjectData]:
        """
        Batch this object into n objects, splitting the pods into batches of size n.
        """

        if self.pods_count <= n:
            return [self]

        return [
            K8sObjectData(
                cluster=self.cluster,
                name=self.name,
                container=self.container,
                pods=batch,
                hpa=self.hpa,
                hpa_status=self.hpa_status,
                namespace=self.namespace,
                kind=self.kind,
                allocations=self.allocations,
            )
            for batch in batched(self.pods, n)
        ]
